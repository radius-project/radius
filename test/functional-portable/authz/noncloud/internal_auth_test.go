/*
Copyright 2026 The Radius Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package authz

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	k8s "k8s.io/client-go/kubernetes"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/to"
	wire "github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/test"
	"github.com/radius-project/radius/test/rogue"
	"github.com/radius-project/radius/test/rogue/rogueclient"
	"github.com/radius-project/radius/test/testutil"
)

const (
	// applicationsRPOperationsPath stays on Applications.Core: Radius.Core registers no
	// available-operations route on applications-rp, so it has no equivalent authenticated GET.
	applicationsRPOperationsPath = "/planes/radius/local/providers/Applications.Core/operations"
	applicationsRPOperationsURL  = "https://applications-rp.radius-system.svc:5443" + applicationsRPOperationsPath + "?api-version=2023-10-01-preview"
	// applicationsRPExternalURL is the operations route when the external TLS provider serves
	// components over HTTP under operator-provided encryption.
	applicationsRPExternalURL = "http://applications-rp.radius-system.svc:5443" + applicationsRPOperationsPath + "?api-version=2023-10-01-preview"
	// ucpPlanesURL is UCP's aggregated API endpoint, which accepts Kubernetes request-header identity.
	ucpPlanesURL          = "https://ucp.radius-system.svc/apis/api.ucp.dev/v1alpha3/planes?api-version=2023-10-01-preview"
	dynamicRPURL          = "https://dynamic-rp.radius-system.svc:8082/"
	ucpAPIVersion         = "2023-10-01-preview"
	ucpAggregatedPrefix   = "/apis/api.ucp.dev/v1alpha3"
	ucpResourceGroupsPath = ucpAggregatedPrefix + "/planes/radius/local/resourceGroups"
	// ucpAggregatedURL is UCP's aggregated API listener (service port 443, container port 9443),
	// which the Kubernetes aggregation proxy calls for rad.
	ucpAggregatedURL = "https://ucp.radius-system.svc"
	logTimeout       = time.Minute
	// healthzPath is served by the applications-rp API listener and by the controller's health
	// probe listener.
	healthzPath        = "/healthz"
	applicationsRPPort = "5443"
	dynamicRPPort      = "8082"
	// controllerHealthPort is the controller's health probe port (containerPort healthz in
	// deploy/Chart/templates/controller/deployment.yaml).
	controllerHealthPort = "3000"
)

// applicationsRPCaller is a negative case for applications-rp's receiver. The cases share one
// rogue pod that holds every token below and calls applications-rp like UCP does.
type applicationsRPCaller struct {
	name string
	run  func(t *testing.T, mode authz.Mode, options test.TestOptions, client *verifiedClient)
}

const (
	// wrongCallerTokenDir holds dynamic-rp's token for applications-rp: the audience is right,
	// but applications-rp only accepts calls from UCP.
	wrongCallerTokenDir = "wrong-caller"
	// replayedTokenDir holds UCP's token for dynamic-rp: the caller is allowed, but the
	// audience is wrong.
	replayedTokenDir = "replayed"
)

var applicationsRPCallers = []applicationsRPCaller{
	{
		// No token: InvalidAuthenticationInfo (401). No token is sent, so -k is safe; only the
		// receiver is tested.
		name: "UnauthenticatedCall",
		run: rejectedAsUnauthenticated(func(client *verifiedClient) rogue.Request {
			return rogue.Request{URL: client.applicationsRPURL(), Insecure: client.tlsProvider != authz.TLSProviderExternal}
		}, "missing bearer token"),
	},
	{
		// A valid token from a caller that applications-rp does not allow: AuthorizationFailed (403).
		name: "DisallowedCaller",
		run: func(t *testing.T, mode authz.Mode, options test.TestOptions, client *verifiedClient) {
			logs := newDenialLogs(t, options.K8sClient, mode, "dynamic-rp."+radiusNamespace+".svc")
			resp, err := client.Do(t.Context(), client.request(client.applicationsRPURL(), wrongCallerTokenDir))
			require.NoError(t, err)
			requireRejected(t, mode, resp, http.StatusForbidden, authz.CodeAuthorizationFailed)
			logs.requireNew(t)
		},
	},
	{
		// A token issued for another receiver: InvalidAuthenticationInfo (401).
		name: "TokenReplay",
		run: rejectedAsUnauthenticated(func(client *verifiedClient) rogue.Request {
			return client.request(client.applicationsRPURL(), replayedTokenDir)
		}, "token is not valid"),
	},
	{
		// dynamic-rp has a valid server certificate from the Radius CA, but its SPIFFE ID is not
		// applications-rp's, so the client fails the handshake with PeerCertificateInvalid before
		// sending the token. The external provider has no Radius server identity; its client
		// sends a receiver's token only to that receiver's configured address, so it refuses
		// dynamic-rp before sending applications-rp's token.
		name: "WrongServerSPIFFEID",
		run: func(t *testing.T, _ authz.Mode, _ test.TestOptions, client *verifiedClient) {
			if client.tlsProvider == authz.TLSProviderExternal {
				req := client.request(componentURL("http", "dynamic-rp", dynamicRPPort, "/"), allowedTokenDir)
				req.Authority = net.JoinHostPort("applications-rp."+radiusNamespace+".svc", applicationsRPPort)
				resp, err := client.Do(t.Context(), req)
				require.NoError(t, err)
				require.Equalf(t, rogueclient.ExitTransport, resp.ExitCode, "expected the client to refuse dynamic-rp: %+v", resp)
				require.Equal(t, 0, resp.StatusCode)
				require.Contains(t, resp.Stderr, "external token transport refuses unconfigured destination")
				return
			}
			resp, err := client.Do(t.Context(), client.request(dynamicRPURL, allowedTokenDir))
			require.NoError(t, err)
			require.Equalf(t, rogueclient.ExitTransport, resp.ExitCode, "expected the client to refuse dynamic-rp: %+v", resp)
			require.Equal(t, 0, resp.StatusCode)
			require.Contains(t, resp.Stderr, authz.CodePeerCertificateInvalid)
			require.Contains(t, resp.Stderr, mtls.SPIFFEID(client.trustDomain, radiusNamespace, "dynamic-rp"))
		},
	},
}

// rejectedAsUnauthenticated returns a case that sends request and expects enforce to reject it
// with InvalidAuthenticationInfo (401), and applications-rp to log a denial or would-deny for the
// rogue pod whose reason contains reason.
func rejectedAsUnauthenticated(request func(*verifiedClient) rogue.Request, reason string) func(*testing.T, authz.Mode, test.TestOptions, *verifiedClient) {
	return func(t *testing.T, mode authz.Mode, options test.TestOptions, client *verifiedClient) {
		resp, err := client.Do(t.Context(), request(client))
		require.NoError(t, err)
		requireRejected(t, mode, resp, http.StatusUnauthorized, v1.CodeInvalidAuthenticationInfo)
		requireAuthFailureLogged(t, options.K8sClient, mode, client.Pod().Status.PodIP, reason)
	}
}

// testApplicationsRPCallers runs the applicationsRPCallers cases named in only, or every case
// when only is empty, against one verified client.
func testApplicationsRPCallers(t *testing.T, only ...string) {
	mode := requireInternalAuthMode(t)
	options := test.NewTestOptions(t)

	client := newVerifiedClient(t, options, map[string]string{
		allowedTokenDir:     serviceAccountToken(t, options.K8sClient, "ucp", "applications-rp"),
		wrongCallerTokenDir: serviceAccountToken(t, options.K8sClient, "dynamic-rp", "applications-rp"),
		replayedTokenDir:    serviceAccountToken(t, options.K8sClient, "ucp", "dynamic-rp"),
	})

	// Positive control: the same pod is served with UCP's token, and applications-rp presents
	// the expected SPIFFE ID, so each failure below has the single cause its case names.
	client.requireAllowed(t)

	for _, tc := range applicationsRPCallers {
		if len(only) > 0 && !slices.Contains(only, tc.name) {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, mode, options, client)
		})
	}
}

// testExternalModeTokenReplay runs the token replay case over the external TLS provider's
// HTTP transport. It runs only where the installed release selects that provider.
func testExternalModeTokenReplay(t *testing.T) {
	if provider := installedTLSProvider(installedValues(t)); provider != authz.TLSProviderExternal {
		t.Skipf("requires an install with global.rbac.tls.provider=external (rad install --tls-provider external); the installed provider is %q", provider)
	}
	testApplicationsRPCallers(t, "TokenReplay")
}

func testForgedRemoteUserHeader(t *testing.T) {
	options := test.NewTestOptions(t)
	ctx := t.Context()

	// The rogue pod has no Kubernetes proxy certificate, so the only identity it can claim is
	// the forged header. -k is safe because the request carries no credential.
	client := rogue.New(t, options.K8sClient, options.K8sConfig, rogue.Options{Namespace: createNamespace(t, options.K8sClient)})

	// Positive control: UCP is reachable from the pod, so the rejection below is a response.
	resp, err := client.Do(ctx, rogue.Request{URL: ucpPlanesURL, Insecure: true})
	require.NoError(t, err)
	require.Equalf(t, rogueclient.ExitOK, resp.ExitCode, "expected UCP to answer: %+v", resp)

	// The request-header authenticator rejects unverified x-remote-* headers in every mode.
	resp, err = client.Do(ctx, rogue.Request{URL: ucpPlanesURL, Insecure: true, Headers: map[string]string{
		"X-Remote-User":  "system:admin",
		"X-Remote-Group": "system:masters",
	}})
	require.NoError(t, err)
	requireRejected(t, authz.ModeEnforce, resp, http.StatusUnauthorized, v1.CodeInvalidAuthenticationInfo)
}

func testUnassignedDataAccessWrite(t *testing.T) {
	if mode := requireInternalAuthMode(t); mode != authz.ModeEnforce {
		t.Skip("UCP serves the data-access routes only in enforce")
	}
	options := test.NewTestOptions(t)
	ctx := t.Context()

	// applications-rp's token for UCP: a verified provider, as the data-access client uses it.
	client := newReceiverClient(t, options, "ucp", map[string]string{
		allowedTokenDir: serviceAccountToken(t, options.K8sClient, "applications-rp", "ucp"),
	})

	// Positive control: an unknown route is answered with NotFound only after the caller is
	// authenticated as a Radius component, so the 403 below is the assignment check.
	resp, err := client.Do(ctx, client.dataAccessRequest(t, "unknown", struct{}{}))
	require.NoError(t, err)
	requireRejected(t, authz.ModeEnforce, resp, http.StatusNotFound, v1.CodeNotFound)

	// A well-formed save for a record and operation that UCP never assigned to the caller.
	save := wire.Save{
		Operation: wire.Operation{
			Envelope: execution.Envelope{RecordID: uuid.NewString(), OperationID: uuid.NewString()},
			Attempt:  execution.Attempt{ID: uuid.NewString(), Generation: 1},
			Work: execution.RoutedWork{
				ResourceID: unassignedResourceID,
				Action:     "Radius.Core/applications/write",
				Input: execution.Input{
					Method: http.MethodPut, Path: unassignedResourceID, APIVersion: "2025-08-01-preview",
					ContentType: "application/json", Body: []byte(`{"properties":{}}`),
				},
			},
		},
		Object:     wire.Object{ID: unassignedResourceID, Data: json.RawMessage(`{"properties":{}}`)},
		CreateOnly: true,
	}
	resp, err = client.Do(ctx, client.dataAccessRequest(t, "save", save))
	require.NoError(t, err)
	requireRejected(t, authz.ModeEnforce, resp, http.StatusForbidden, v1.CodeOperationNotAssigned)
}

// unassignedResourceID is the target of a data-access write no operation was assigned.
const unassignedResourceID = "/planes/radius/local/resourceGroups/authz-boundary/providers/Radius.Core/applications/unassigned"

// dataAccessRequest returns a POST of body to UCP's data-access operation.
func (c *verifiedClient) dataAccessRequest(t *testing.T, operation string, body any) rogue.Request {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	scheme := "https"
	if c.tlsProvider == authz.TLSProviderExternal {
		scheme = "http"
	}
	req := c.request(scheme+"://ucp.radius-system.svc:9444"+wire.Path+"/"+operation, allowedTokenDir)
	req.Method = http.MethodPost
	req.Headers = map[string]string{"Content-Type": "application/json"}
	req.Body = string(data)
	return req
}

// internalCaller is a legitimate internal caller with a positive case that shows its path is
// served and a negative case that shows the same path cannot be used without its credentials.
type internalCaller struct {
	name               string
	positive, negative func(t *testing.T, c *internalCallerEnv)
}

// internalCallerEnv is shared by the internalCaller cases of one test.
type internalCallerEnv struct {
	mode        authz.Mode
	tlsProvider authz.TLSProvider
	options     test.TestOptions
	// rogue is a pod with no Radius credentials.
	rogue *rogue.Client
}

// internalCallers are rad through the Kubernetes aggregation proxy, async operation polling,
// and health and metrics scrapes. The positive cases run in every mode; the negative cases
// expect enforce to reject and off and dryRun to serve, as before internal authentication.
var internalCallers = []internalCaller{
	{
		name: "AggregatedAPI",
		positive: func(t *testing.T, c *internalCallerEnv) {
			requireAggregatedStatus(t, c.options, ucpResourceGroupsPath, http.StatusOK)
		},
		negative: func(t *testing.T, c *internalCallerEnv) {
			resp, err := c.rogue.Do(t.Context(), credentialFreeAggregatedRequest(ucpResourceGroupsPath))
			require.NoError(t, err)
			requireRejected(t, c.mode, resp, http.StatusUnauthorized, v1.CodeInvalidAuthenticationInfo)
		},
	},
	{
		// rad polls the operationStatuses URL that UCP proxies to the resource provider. An
		// unknown operation is NotFound naming it, which only applications-rp's operation status
		// handler returns, so the poll passed UCP's ingress and UCP's call to applications-rp.
		name: "AsyncOperationPolling",
		positive: func(t *testing.T, c *internalCallerEnv) {
			id := unknownOperationStatusID()
			body := requireAggregatedStatus(t, c.options, ucpAggregatedPrefix+id, http.StatusNotFound)
			testutil.RequireDispatchedNotFound(t, body, id)
		},
		negative: func(t *testing.T, c *internalCallerEnv) {
			id := unknownOperationStatusID()
			resp, err := c.rogue.Do(t.Context(), credentialFreeAggregatedRequest(ucpAggregatedPrefix+id))
			require.NoError(t, err)
			requireRejectedOrServed(t, c.mode, resp, http.StatusNotFound, http.StatusUnauthorized, v1.CodeInvalidAuthenticationInfo)
			if c.mode != authz.ModeEnforce {
				testutil.RequireDispatchedNotFound(t, []byte(resp.Body), id)
			}
		},
	},
	{
		// Each component serves metrics on a plain HTTP listener that Prometheus scrapes
		// without credentials in every mode, so that listener must not serve the API.
		name: "MetricsScrape",
		positive: func(t *testing.T, c *internalCallerEnv) {
			for _, comp := range components {
				resp, err := c.rogue.Do(t.Context(), rogue.Request{URL: metricsURL(t, c.options.K8sClient, comp.deployment)})
				require.NoError(t, err)
				require.Equalf(t, http.StatusOK, resp.StatusCode, "%s metrics scrape failed: %+v", comp.deployment, resp)
				require.Containsf(t, resp.Body, "# TYPE", "%s did not serve Prometheus metrics", comp.deployment)
				route, ok := componentAPIRoutes[comp.deployment]
				require.Truef(t, ok, "no API route for %s", comp.deployment)
				route.served(t, c)
			}
		},
		negative: func(t *testing.T, c *internalCallerEnv) {
			for _, comp := range components {
				route, ok := componentAPIRoutes[comp.deployment]
				require.Truef(t, ok, "no API route for %s", comp.deployment)
				metrics, err := url.Parse(metricsURL(t, c.options.K8sClient, comp.deployment))
				require.NoError(t, err)
				metrics.Path, metrics.RawQuery = route.path, route.query
				resp, err := c.rogue.Do(t.Context(), rogue.Request{URL: metrics.String()})
				require.NoError(t, err)
				require.Equalf(t, http.StatusNotFound, resp.StatusCode, "%s metrics listener served its API route %s: %+v", comp.deployment, route.path, resp)
				require.Errorf(t, testutil.CheckDispatchedNotFound([]byte(resp.Body), route.path), "%s metrics listener dispatched its API route %s: %+v", comp.deployment, route.path, resp)
			}
		},
	},
	{
		// The kubelet's probes keep every component Ready, and UCP's authenticated call to
		// applications-rp's health endpoint is served. Without a token, enforce rejects it.
		name: "HealthCheck",
		positive: func(t *testing.T, c *internalCallerEnv) {
			for _, comp := range components {
				requireDeploymentReady(t.Context(), t, c.options.K8sClient, comp.deployment)
			}
			if c.mode == authz.ModeOff {
				resp, err := c.rogue.Do(t.Context(), rogue.Request{URL: applicationsRPHealthURL(c.mode, c.tlsProvider)})
				require.NoError(t, err)
				require.Equalf(t, http.StatusOK, resp.StatusCode, "applications-rp health check failed: %+v", resp)
				return
			}
			client := newVerifiedClient(t, c.options, map[string]string{
				allowedTokenDir: serviceAccountToken(t, c.options.K8sClient, "ucp", "applications-rp"),
			})
			resp, err := client.Do(t.Context(), client.request(applicationsRPHealthURL(c.mode, c.tlsProvider), allowedTokenDir))
			require.NoError(t, err)
			require.Equalf(t, http.StatusOK, resp.StatusCode, "UCP's token was not accepted for the health check: %+v", resp)
		},
		negative: func(t *testing.T, c *internalCallerEnv) {
			resp, err := c.rogue.Do(t.Context(), rogue.Request{URL: applicationsRPHealthURL(c.mode, c.tlsProvider), Insecure: componentScheme(c.mode, c.tlsProvider) == "https"})
			require.NoError(t, err)
			requireRejected(t, c.mode, resp, http.StatusUnauthorized, v1.CodeInvalidAuthenticationInfo)
		},
	},
}

// apiRoute is a route that a component serves on its API listener and that its metrics listener
// must not serve.
type apiRoute struct {
	path, query string
	// served checks that the component's API listener serves the route to a legitimate caller,
	// so a 404 from the metrics listener shows that listener does not route to the API.
	served func(t *testing.T, c *internalCallerEnv)
}

// componentAPIRoutes has an apiRoute for each of components.
var componentAPIRoutes = map[string]apiRoute{
	"ucp": {
		path:  ucpResourceGroupsPath,
		query: "api-version=" + ucpAPIVersion,
		served: func(t *testing.T, c *internalCallerEnv) {
			requireAggregatedStatus(t, c.options, ucpResourceGroupsPath, http.StatusOK)
		},
	},
	"applications-rp": {
		path: healthzPath,
		served: func(t *testing.T, c *internalCallerEnv) {
			resp := requireServedToUCP(t, c, "applications-rp", applicationsRPPort, healthzPath)
			require.Equalf(t, http.StatusOK, resp.StatusCode, "applications-rp did not serve %s: %+v", healthzPath, resp)
		},
	},
	// Dynamic RP's router serves only ARM routes, so its route is an unknown operation status,
	// which its operation status handler answers with NotFound naming the operation.
	"dynamic-rp": {
		path:  dynamicRPOperationStatusID,
		query: "api-version=" + ucpAPIVersion,
		served: func(t *testing.T, c *internalCallerEnv) {
			resp := requireServedToUCP(t, c, "dynamic-rp", dynamicRPPort, dynamicRPOperationStatusID+"?api-version="+ucpAPIVersion)
			require.Equalf(t, http.StatusNotFound, resp.StatusCode, "dynamic-rp did not dispatch its operation status route: %+v", resp)
			testutil.RequireDispatchedNotFound(t, []byte(resp.Body), dynamicRPOperationStatusID)
		},
	},
	// The controller serves no Radius API; its other listener is controller-runtime's health
	// probe server, which the kubelet calls without credentials.
	"controller": {
		path: healthzPath,
		served: func(t *testing.T, c *internalCallerEnv) {
			health, err := url.Parse(metricsURL(t, c.options.K8sClient, "controller"))
			require.NoError(t, err)
			health.Host, health.Path = net.JoinHostPort(health.Hostname(), controllerHealthPort), healthzPath
			resp, err := c.rogue.Do(t.Context(), rogue.Request{URL: health.String()})
			require.NoError(t, err)
			require.Equalf(t, http.StatusOK, resp.StatusCode, "controller health probe listener did not serve %s: %+v", healthzPath, resp)
		},
	},
}

// dynamicRPOperationStatusID is an unknown operation status that dynamic-rp dispatches. Its
// namespace is one the chart gives dynamic-rp, so UCP's data access lets dynamic-rp read it in
// enforce without any resource type being registered.
var dynamicRPOperationStatusID = "/planes/radius/local/providers/Radius.Compute/locations/global/operationStatuses/" + uuid.NewString()

// requireServedToUCP calls pathAndQuery on receiver's API listener with UCP's token, or without
// credentials when the authorization mode is off, and returns the response.
func requireServedToUCP(t *testing.T, c *internalCallerEnv, receiver, port, pathAndQuery string) rogue.Response {
	t.Helper()
	if c.mode == authz.ModeOff {
		resp, err := c.rogue.Do(t.Context(), rogue.Request{URL: componentURL("http", receiver, port, pathAndQuery)})
		require.NoError(t, err)
		return resp
	}
	client := newReceiverClient(t, c.options, receiver, map[string]string{
		allowedTokenDir: serviceAccountToken(t, c.options.K8sClient, "ucp", receiver),
	})
	scheme := "https"
	if client.tlsProvider == authz.TLSProviderExternal {
		scheme = "http"
	}
	resp, err := client.Do(t.Context(), client.request(componentURL(scheme, receiver, port, pathAndQuery), allowedTokenDir))
	require.NoError(t, err)
	return resp
}

// componentURL returns the URL of path on a Radius component's in-cluster service.
func componentURL(scheme, component, port, path string) string {
	return scheme + "://" + net.JoinHostPort(component+"."+radiusNamespace+".svc", port) + path
}

func testInternalCallers(t *testing.T) {
	options := test.NewTestOptions(t)
	c := &internalCallerEnv{mode: expectedInstalledMode(t), tlsProvider: installedTLSProvider(installedValues(t)), options: options}
	c.rogue = rogue.New(t, options.K8sClient, options.K8sConfig, rogue.Options{Namespace: createNamespace(t, options.K8sClient)})
	for _, caller := range internalCallers {
		t.Run(caller.name, func(t *testing.T) {
			t.Run("Positive", func(t *testing.T) { caller.positive(t, c) })
			t.Run("Negative", func(t *testing.T) { caller.negative(t, c) })
		})
	}
}

// requireAggregatedStatus calls UCP through the Kubernetes aggregation proxy, as rad does, checks
// the HTTP status, and returns the body.
func requireAggregatedStatus(t *testing.T, options test.TestOptions, absPath string, status int) []byte {
	t.Helper()
	var got int
	result := options.K8sClient.CoreV1().RESTClient().Get().AbsPath(absPath).Param("api-version", ucpAPIVersion).Do(t.Context())
	result.StatusCode(&got)
	body, _ := result.Raw()
	require.Equalf(t, status, got, "unexpected status through the aggregation proxy for %s: %s", absPath, body)
	return body
}

// credentialFreeAggregatedRequest calls absPath on UCP's aggregated listener directly, without
// the aggregation proxy's client certificate or a component token, so -k is safe.
func credentialFreeAggregatedRequest(absPath string) rogue.Request {
	return rogue.Request{URL: ucpAggregatedURL + absPath + "?api-version=" + ucpAPIVersion, Insecure: true}
}

// unknownOperationStatusID returns the ID of an unknown applications-rp operation.
func unknownOperationStatusID() string {
	return "/planes/radius/local/providers/Radius.Core/locations/global/operationStatuses/" + uuid.NewString()
}

// applicationsRPHealthURL returns applications-rp's health endpoint for the installed mode and
// TLS provider.
func applicationsRPHealthURL(mode authz.Mode, provider authz.TLSProvider) string {
	return componentURL(componentScheme(mode, provider), "applications-rp", applicationsRPPort, healthzPath)
}

// componentScheme is the scheme of the components' API listeners: plain HTTP when the
// authorization mode is off or the external TLS provider supplies encryption, and Radius mTLS
// otherwise.
func componentScheme(mode authz.Mode, provider authz.TLSProvider) string {
	if mode == authz.ModeOff || provider == authz.TLSProviderExternal {
		return "http"
	}
	return "https"
}

// metricsURL returns the URL Prometheus scrapes for a running pod of deployment, from the pod's
// prometheus.io annotations.
func metricsURL(t *testing.T, client k8s.Interface, deployment string) string {
	t.Helper()
	pods, err := client.CoreV1().Pods(radiusNamespace).List(t.Context(), metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=" + deployment})
	require.NoError(t, err)
	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodRunning || pod.Status.PodIP == "" {
			continue
		}
		require.Equalf(t, "true", pod.Annotations["prometheus.io/scrape"], "pod %s is not annotated for scraping", pod.Name)
		return "http://" + net.JoinHostPort(pod.Status.PodIP, pod.Annotations["prometheus.io/port"]) + pod.Annotations["prometheus.io/path"]
	}
	require.Failf(t, "no running pod", "no running pod for %s", deployment)
	return ""
}

// allowedTokenDir holds the caller's token for the receiver in a verifiedClient pod.
const allowedTokenDir = "allowed"

// verifiedClient is a rogue pod that calls a Radius component like another component does:
// it verifies the server against the Radius CA bundle and the receiver's SPIFFE ID in the
// installed trust domain, and only then sends a token read from a mounted file. With the
// external TLS provider it sends the token over HTTP instead. Tokens never appear on the
// rogue-client command line, which is sent in the pods/exec URL.
type verifiedClient struct {
	*rogue.Client
	receiver    string
	trustDomain string
	tlsProvider authz.TLSProvider
}

// newVerifiedClient starts a verifiedClient for applications-rp.
func newVerifiedClient(t *testing.T, options test.TestOptions, tokens map[string]string) *verifiedClient {
	t.Helper()
	return newReceiverClient(t, options, "applications-rp", tokens)
}

// newReceiverClient starts a verifiedClient whose pod mounts each token in tokens under
// rogue.TLSMountPath/<directory>/<receiver>/token, where directory is the map key.
func newReceiverClient(t *testing.T, options test.TestOptions, receiver string, tokens map[string]string) *verifiedClient {
	t.Helper()
	ctx := t.Context()
	values := installedValues(t)
	provider := installedTLSProvider(values)

	data := map[string][]byte{}
	items := []corev1.KeyToPath{}
	// The external provider has no Radius CA; operator-provided encryption protects the token.
	if provider != authz.TLSProviderExternal {
		ca, err := options.K8sClient.CoreV1().Secrets(radiusNamespace).Get(ctx, "radius-ca", metav1.GetOptions{})
		require.NoError(t, err)
		data["ca.crt"] = ca.Data["ca.crt"]
		items = append(items, corev1.KeyToPath{Key: "ca.crt", Path: "ca.crt"})
	}
	for dir, token := range tokens {
		key := dir + "-token"
		data[key] = []byte(token)
		items = append(items, corev1.KeyToPath{Key: key, Path: path.Join(dir, receiver, "token")})
	}

	namespace := createNamespace(t, options.K8sClient)
	secret, err := options.K8sClient.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "rogue-identity"},
		Data:       data,
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	return &verifiedClient{
		Client: rogue.New(t, options.K8sClient, options.K8sConfig, rogue.Options{
			Namespace:      namespace,
			TLSSecretName:  secret.Name,
			TLSSecretItems: items,
		}),
		receiver:    receiver,
		trustDomain: installedTrustDomain(values),
		tlsProvider: provider,
	}
}

// request returns a request to url that expects the receiver's SPIFFE ID and sends the
// token mounted under tokenDir.
func (c *verifiedClient) request(url, tokenDir string) rogue.Request {
	req := rogue.Request{
		URL:               url,
		Receiver:          c.receiver,
		ReceiverNamespace: radiusNamespace,
		TrustDomain:       c.trustDomain,
		TokenDirectory:    tokenDir,
	}
	if c.tlsProvider == authz.TLSProviderExternal {
		req.TLSProvider = string(c.tlsProvider)
	}
	return req
}

// applicationsRPURL returns the applications-rp operations route for the installed TLS provider.
func (c *verifiedClient) applicationsRPURL() string {
	if c.tlsProvider == authz.TLSProviderExternal {
		return applicationsRPExternalURL
	}
	return applicationsRPOperationsURL
}

// requireAllowed checks that applications-rp accepts the operations route with UCP's token
// after the client verified applications-rp's identity.
func (c *verifiedClient) requireAllowed(t *testing.T) {
	t.Helper()
	resp, err := c.Do(t.Context(), c.request(c.applicationsRPURL(), allowedTokenDir))
	require.NoError(t, err)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "UCP's token was not accepted: %+v", resp)
}

// serviceAccountToken requests a 10-minute token for a ServiceAccount in the Radius namespace
// with the given audience, bound to a running pod of that ServiceAccount, as the kubelet does
// for the projected token volumes. Components reject tokens that are not bound to a live pod.
func serviceAccountToken(t *testing.T, client k8s.Interface, account, audience string) string {
	t.Helper()
	pod := serviceAccountPod(t, client, account)
	request, err := client.CoreV1().ServiceAccounts(radiusNamespace).CreateToken(t.Context(), account, &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{
			Audiences:         []string{audience},
			ExpirationSeconds: to.Ptr(int64(600)),
			BoundObjectRef: &authenticationv1.BoundObjectReference{
				Kind:       "Pod",
				APIVersion: "v1",
				Name:       pod.Name,
				UID:        pod.UID,
			},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	return request.Status.Token
}

// serviceAccountPod returns a running pod in the Radius namespace that runs as account.
func serviceAccountPod(t *testing.T, client k8s.Interface, account string) corev1.Pod {
	t.Helper()
	var found corev1.Pod
	require.EventuallyWithTf(t, func(c *assert.CollectT) {
		pods, err := client.CoreV1().Pods(radiusNamespace).List(t.Context(), metav1.ListOptions{})
		require.NoError(c, err)
		for _, pod := range pods.Items {
			if pod.Spec.ServiceAccountName == account && pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil {
				found = pod
				return
			}
		}
		require.Failf(c, "no running pod", "no running pod in %s runs as ServiceAccount %s", radiusNamespace, account)
	}, time.Minute, 2*time.Second, "no running pod for ServiceAccount %s", account)
	return found
}

// requireRejected checks that enforce rejected the request with status and an ARM error
// code, and that dryRun served it.
func requireRejected(t *testing.T, mode authz.Mode, resp rogue.Response, status int, code string) {
	t.Helper()
	requireRejectedOrServed(t, mode, resp, http.StatusOK, status, code)
}

// requireRejectedOrServed checks that enforce rejected the request with status and an ARM error
// code, and that other modes served it with served.
func requireRejectedOrServed(t *testing.T, mode authz.Mode, resp rogue.Response, served, status int, code string) {
	t.Helper()
	if mode != authz.ModeEnforce {
		require.Equalf(t, rogueclient.ExitOK, resp.ExitCode, "expected an HTTP response: %+v", resp)
		require.Equalf(t, served, resp.StatusCode, "%s must not reject the request: %+v", mode, resp)
		return
	}
	requireARMError(t, resp, status, code)
}

// requireARMError checks that the request was rejected with status and an ARM error code.
func requireARMError(t *testing.T, resp rogue.Response, status int, code string) {
	t.Helper()
	require.Equalf(t, rogueclient.ExitOK, resp.ExitCode, "expected an HTTP response: %+v", resp)
	require.Equalf(t, status, resp.StatusCode, "expected the request to be rejected: %+v", resp)
	var body v1.ErrorResponse
	require.NoErrorf(t, json.Unmarshal([]byte(resp.Body), &body), "expected an ARM error body: %+v", resp)
	require.NotNilf(t, body.Error, "expected an ARM error body: %+v", resp)
	require.Equal(t, code, body.Error.Code)
}

// denialLogs finds a component's denial (enforce) or would-deny (dryRun) lines that match. The
// applications-rp caller check log has no peer address, so a match is tied to a test by requiring
// more matching lines in a pod than that pod had before the request. Logs are not filtered by
// time: SinceTime is compared with the node clock, and host clock skew could exclude the denial
// line.
type denialLogs struct {
	client    k8s.Interface
	marker    string
	component string
	// subject names what the denial is for in failure messages.
	subject  string
	match    func(entry map[string]any) bool
	baseline map[string]int
}

// applicationsRPDenial matches applications-rp AuthorizationFailed lines for caller on the
// operations route.
func applicationsRPDenial(mode authz.Mode, caller string) *denialLogs {
	return &denialLogs{marker: denialMarker(mode), component: "applications-rp", subject: "caller " + caller,
		match: func(entry map[string]any) bool {
			return entry[authz.LogFieldCode] == authz.CodeAuthorizationFailed &&
				entry[mtls.LogFieldCaller] == caller &&
				entry[authz.LogFieldAction] == http.MethodGet &&
				entry[authz.LogFieldTarget] == applicationsRPOperationsPath
		}}
}

func newDenialLogs(t *testing.T, client k8s.Interface, mode authz.Mode, caller string) *denialLogs {
	t.Helper()
	return applicationsRPDenial(mode, caller).start(t, client)
}

// start records how many lines already match before the request.
func (d *denialLogs) start(t *testing.T, client k8s.Interface) *denialLogs {
	t.Helper()
	d.client = client
	var last string
	d.baseline, last = d.count(t.Context(), t)
	t.Logf("%s %s lines for %s before the request: %v; last logs:\n%s", d.component, d.marker, d.subject, d.baseline, tail(last, 5))
	return d
}

// denialMarker returns the log field that marks a denial in mode.
func denialMarker(mode authz.Mode) string {
	if mode == authz.ModeDryRun {
		return authz.LogFieldWouldDeny
	}
	return authz.LogFieldDenied
}

func (d *denialLogs) requireNew(t *testing.T) {
	t.Helper()
	var last string
	err := wait.PollUntilContextTimeout(t.Context(), 2*time.Second, logTimeout, true, func(ctx context.Context) (bool, error) {
		var counts map[string]int
		counts, last = d.count(ctx, t)
		for pod, n := range counts {
			if n > d.baseline[pod] {
				return true, nil
			}
		}
		return false, nil
	})
	require.NoErrorf(t, err, "%s did not log %s with %s=%s for %s after the request; last logs:\n%s",
		d.component, d.marker, authz.LogFieldCode, authz.CodeAuthorizationFailed, d.subject, tail(last, 20))
}

func (d *denialLogs) count(ctx context.Context, t *testing.T) (map[string]int, string) {
	t.Helper()
	pods, err := d.client.CoreV1().Pods(radiusNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=" + d.component})
	require.NoError(t, err)

	counts := map[string]int{}
	var last string
	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodRunning {
			continue
		}
		stream, err := d.client.CoreV1().Pods(radiusNamespace).GetLogs(pod.Name, &corev1.PodLogOptions{Container: d.component}).Stream(ctx)
		require.NoError(t, err, "failed to read logs for %s", pod.Name)
		data, err := io.ReadAll(stream)
		stream.Close()
		require.NoError(t, err)

		last = string(data)
		for _, line := range strings.Split(last, "\n") {
			if d.matches(line) {
				counts[pod.Name]++
			}
		}
	}
	return counts, last
}

func (d *denialLogs) matches(line string) bool {
	entry, ok := jsonLogEntry(line)
	return ok && entry[d.marker] == true && d.match(entry)
}

// requireInternalAuthMode returns the installed authorization mode, skipping the test when it
// is off because servers do not authenticate callers then.
func requireInternalAuthMode(t *testing.T) authz.Mode {
	t.Helper()
	mode := expectedInstalledMode(t)
	if mode == authz.ModeOff {
		t.Skip("servers authenticate callers only when the authorization mode is dryRun or enforce")
	}
	return mode
}

func createNamespace(t *testing.T, client k8s.Interface) string {
	t.Helper()
	ns, err := client.CoreV1().Namespaces().Create(t.Context(), &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "authz-boundary-"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) //nolint:usetesting // t.Context() is canceled before cleanup runs.
		defer cancel()
		if err := client.CoreV1().Namespaces().Delete(ctx, ns.Name, metav1.DeleteOptions{}); err != nil {
			t.Logf("failed to delete namespace %s: %v", ns.Name, err)
		}
	})
	return ns.Name
}

// requireAuthFailureLogged waits for applications-rp to log an InvalidAuthenticationInfo denial
// (enforce) or would-deny (dryRun) for a request from podIP whose reason contains reason.
func requireAuthFailureLogged(t *testing.T, client k8s.Interface, mode authz.Mode, podIP, reason string) {
	t.Helper()
	require.NotEmpty(t, podIP)

	marker := authz.LogFieldDenied
	if mode == authz.ModeDryRun {
		marker = authz.LogFieldWouldDeny
	}

	var last string
	err := wait.PollUntilContextTimeout(t.Context(), 2*time.Second, logTimeout, true, func(ctx context.Context) (bool, error) {
		pods, err := client.CoreV1().Pods(radiusNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=applications-rp"})
		if err != nil {
			return false, err
		}
		for _, pod := range pods.Items {
			logs := podLogs(ctx, t, client, pod.Name, "applications-rp")
			last = logs
			for _, line := range strings.Split(logs, "\n") {
				if authFailureLine(line, marker, podIP, reason) {
					return true, nil
				}
			}
		}
		return false, nil
	})
	require.NoErrorf(t, err, "applications-rp did not log %s=%s for %s with reason %q; last logs:\n%s",
		authz.LogFieldCode, v1.CodeInvalidAuthenticationInfo, podIP, reason, tail(last, 20))
}

// jsonLogEntry parses the JSON object in a log line, ignoring any prefix before it.
func jsonLogEntry(line string) (map[string]any, bool) {
	start := strings.IndexByte(line, '{')
	if start < 0 {
		return nil, false
	}
	var entry map[string]any
	if err := json.Unmarshal([]byte(line[start:]), &entry); err != nil {
		return nil, false
	}
	return entry, true
}

func authFailureLine(line, marker, podIP, reason string) bool {
	entry, ok := jsonLogEntry(line)
	if !ok {
		return false
	}
	address, _ := entry[mtls.LogFieldPeerAddress].(string)
	got, _ := entry[mtls.LogFieldReason].(string)
	return entry[marker] == true &&
		entry[authz.LogFieldCode] == v1.CodeInvalidAuthenticationInfo &&
		peerIsPod(address, podIP) &&
		strings.Contains(got, reason)
}

// peerIsPod reports whether address, a host:port peer address that brackets IPv6 hosts,
// comes from podIP.
func peerIsPod(address, podIP string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	ip, want := net.ParseIP(host), net.ParseIP(podIP)
	return ip != nil && want != nil && ip.Equal(want)
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func Test_DenialLogsMatches(t *testing.T) {
	t.Parallel()

	caller := "dynamic-rp.radius-system.svc"
	line := func(marker, code, gotCaller, action, target string) string {
		data, err := json.Marshal(map[string]any{
			marker: true, authz.LogFieldCode: code, mtls.LogFieldCaller: gotCaller,
			authz.LogFieldAction: action, authz.LogFieldTarget: target,
		})
		require.NoError(t, err)
		return "2026-11-06T00:00:00Z " + string(data)
	}
	ok := line(authz.LogFieldWouldDeny, authz.CodeAuthorizationFailed, caller, http.MethodGet, applicationsRPOperationsPath)

	tests := []struct {
		name string
		mode authz.Mode
		line string
		want bool
	}{
		{name: "dryRun match", mode: authz.ModeDryRun, line: ok, want: true},
		{name: "enforce match", mode: authz.ModeEnforce, line: line(authz.LogFieldDenied, authz.CodeAuthorizationFailed, caller, http.MethodGet, applicationsRPOperationsPath), want: true},
		{name: "wrong marker for enforce", mode: authz.ModeEnforce, line: ok},
		{name: "other code", mode: authz.ModeDryRun, line: line(authz.LogFieldWouldDeny, authz.CodePeerCertificateInvalid, caller, http.MethodGet, applicationsRPOperationsPath)},
		{name: "other caller", mode: authz.ModeDryRun, line: line(authz.LogFieldWouldDeny, authz.CodeAuthorizationFailed, "controller.radius-system.svc", http.MethodGet, applicationsRPOperationsPath)},
		{name: "other target", mode: authz.ModeDryRun, line: line(authz.LogFieldWouldDeny, authz.CodeAuthorizationFailed, caller, http.MethodGet, applicationsRPOperationsPath+"/x")},
		{name: "not JSON", mode: authz.ModeDryRun, line: "authorization check would deny request"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, applicationsRPDenial(tt.mode, caller).matches(tt.line))
		})
	}
}
