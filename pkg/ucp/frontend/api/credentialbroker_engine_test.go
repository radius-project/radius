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

package api

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/internal/broker"
	"github.com/radius-project/radius/pkg/ucp/internal/dataaccess"
	executionstore "github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/stretchr/testify/require"
)

const (
	engineBrokerNamespace   = "radius-test"
	engineBrokerEnvironment = "/planes/radius/local/resourceGroups/team/providers/Applications.Core/environments/env"
	engineBrokerDeployment  = "/planes/radius/local/resourcegroups/team/providers/microsoft.resources/deployments/app"
	engineBrokerAction      = "Microsoft.Resources/deployments/write"
)

type engineKubernetesIssuer struct {
	mu       sync.Mutex
	requests []broker.KubernetesIssueRequest
}

func (f *engineKubernetesIssuer) IssueKubernetes(_ context.Context, request broker.KubernetesIssueRequest) (broker.KubernetesIssuedToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, request)
	return broker.KubernetesIssuedToken{
		Token: "k8s-token", ExpirationTimestamp: time.Now().Add(request.Duration).UTC().Truncate(time.Second),
		ServiceAccount: "radius-template", Namespace: request.Namespace,
	}, nil
}

func (f *engineKubernetesIssuer) issued() []broker.KubernetesIssueRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]broker.KubernetesIssueRequest(nil), f.requests...)
}

type engineAzureCredential struct{ count atomic.Int32 }

func (f *engineAzureCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	f.count.Add(1)
	return azcore.AccessToken{Token: "arm-token", ExpiresOn: time.Now().Add(time.Hour).UTC().Truncate(time.Second)}, nil
}

func (f *engineAzureCredential) calls() int { return int(f.count.Load()) }

// engineGrant is the grant the Deployment Engine holds for its deployment operation.
type engineGrant struct {
	envelope model.Envelope
	attempt  model.Attempt
	work     model.RoutedWork
}

// engineRequest writes the body the Deployment Engine's CredentialBrokerClient.WriteRequest
// sends, field for field, so the test fails if UCP stops accepting that exact shape.
func engineRequest(grant engineGrant, scope string) []byte {
	body := ""
	if len(grant.work.Input.Body) > 0 {
		body = fmt.Sprintf(`,"body":%q`, base64.StdEncoding.EncodeToString(grant.work.Input.Body))
	}
	// The engine forwards the lease proof it was handed with the claim; UCP stores only its digest.
	request := fmt.Sprintf(`{"grant":{"envelope":{"recordId":%q,"operationId":%q},"attempt":{"attemptId":%q,"generation":%d,"proof":%q},`+
		`"work":{"resourceId":%q,"action":%q,"input":{"method":%q,"path":%q,"apiVersion":%q%s}}}`,
		grant.envelope.RecordID, grant.envelope.OperationID, grant.attempt.ID, grant.attempt.Generation, grant.attempt.Proof,
		grant.work.ResourceID, grant.work.Action, grant.work.Input.Method, grant.work.Input.Path, grant.work.Input.APIVersion, body)
	if scope != "" {
		request += fmt.Sprintf(`,"scope":%q`, scope)
	}
	return []byte(request + "}")
}

// engineBrokerFixture is an execution store with one record submitted by the
// Deployment Engine and its deployment operation claimed by the engine.
type engineBrokerFixture struct {
	store *executionstore.Store
	grant engineGrant
}

func newEngineBrokerFixture(t *testing.T) (*engineBrokerFixture, database.Client) {
	t.Helper()
	return newEngineBrokerFixtureIn(t, []string{"team-app"})
}

// newEngineBrokerFixtureIn holds a deployment whose approval names the
// Kubernetes namespaces its expansion was approved in.
func newEngineBrokerFixtureIn(t *testing.T, namespaces []string) (*engineBrokerFixture, database.Client) {
	t.Helper()
	engine := "bicep-de." + engineBrokerNamespace + ".svc"
	environments := inmemory.NewClient()
	require.NoError(t, environments.Save(t.Context(), &database.Object{
		Metadata: database.Metadata{ID: engineBrokerEnvironment},
		Data: map[string]any{"properties": map[string]any{
			"compute":   map[string]any{"kind": "kubernetes", "kubernetes": map[string]any{"namespace": "team-app"}},
			"providers": map[string]any{"azure": map[string]any{"scope": "/planes/azure/azurecloud/subscriptions/sub/resourceGroups/rg"}},
		}},
	}))
	store := executionstore.NewStore(inmemory.NewClient(), time.Now)
	_, err := store.ActivateEnforce(t.Context())
	require.NoError(t, err)

	work := model.RoutedWork{ResourceID: engineBrokerDeployment, Action: engineBrokerAction, Input: model.Input{
		Method: http.MethodPut, Path: engineBrokerDeployment, APIVersion: "2020-10-01",
		Body: []byte(`{"properties":{"mode":"Incremental","template":{}}}`),
	}}
	record, etag, err := store.CreateRecord(t.Context(), model.Approval{
		Subject: "user", Submitter: engine, Application: "/app", Environment: engineBrokerEnvironment,
		TemplateDigest: "sha256:engine", Actions: []string{engineBrokerAction}, Targets: []string{engineBrokerDeployment},
		Bounds: []model.ActionTarget{{Action: engineBrokerAction, Target: engineBrokerDeployment}}, Routes: []model.ActionTarget{{Action: engineBrokerAction, Target: engineBrokerDeployment}},
		KubernetesNamespaces: namespaces,
	}, time.Now().Add(2*time.Hour))
	require.NoError(t, err)
	approval, err := model.BindInput(engineBrokerDeployment, engineBrokerAction, engine, work.Input)
	require.NoError(t, err)
	op, _, err := store.CreateOperation(t.Context(), record.ID, etag, approval)
	require.NoError(t, err)
	claim, err := store.ClaimOperation(t.Context(), op.Envelope(), engine, work, time.Minute)
	require.NoError(t, err)
	return &engineBrokerFixture{store: store, grant: engineGrant{envelope: op.Envelope(), attempt: claim.Attempt(), work: work}}, environments
}

func (f *engineBrokerFixture) revoke(t *testing.T) {
	t.Helper()
	_, etag, err := f.store.GetRecord(t.Context(), f.grant.envelope.RecordID)
	require.NoError(t, err)
	_, err = f.store.EndRecord(t.Context(), f.grant.envelope.RecordID, etag, model.RecordRevoked)
	require.NoError(t, err)
}

type engineBrokerServer struct {
	baseURL string
	keys    engineTokenKeys
	options authz.Options
	address string
}

// client presents a projected token for account, the way a component's
// mtls.NewClientTransport does.
func (s engineBrokerServer) client(t *testing.T, account string) *http.Client {
	t.Helper()
	return s.clientWithToken(t, s.keys.mint(t, engineBrokerNamespace, account, "ucp"))
}

func (s engineBrokerServer) clientWithToken(t *testing.T, token string) *http.Client {
	t.Helper()
	options := s.options
	options.TokenDirectory = engineTokenDirectory(t, "ucp", token)
	options.CertificateDirectory = filepath.Join(t.TempDir(), "no-client-certificate")
	transport, err := mtls.NewClientTransport(options, "ucp", s.address)
	require.NoError(t, err)
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	return client
}

// serveEngineBroker serves UCP's internal listener with brokerHandler mounted,
// behind the same internal identity verification a deployed UCP uses.
func serveEngineBroker(t *testing.T, mode authz.Mode, brokerHandler http.Handler) engineBrokerServer {
	t.Helper()
	ca, caKey, caPEM := engineTestCertificate(t, "", nil, nil)
	serverDir, _ := engineTestMaterial(t, "ucp."+engineBrokerNamespace+".svc", ca, caKey, caPEM)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	keys := engineTokenKeys{key: key}
	options := authz.Options{Mode: mode, TLSProvider: authz.TLSProviderRadius, CertificateDirectory: serverDir, Namespace: engineBrokerNamespace}

	service := NewService(&ucp.Options{Config: &ucp.Config{Authorization: options}})
	service.credentialBroker = brokerHandler
	internal := service.internalServer(&http.Server{Handler: http.NotFoundHandler()})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		done <- mtls.Serve(t.Context(), internal, listener, options, mtls.Receiver{Name: "ucp", KeySource: keys})
	}()
	t.Cleanup(func() {
		require.NoError(t, internal.Close())
		require.ErrorIs(t, <-done, http.ErrServerClosed)
	})
	clientOptions := options
	clientOptions.CADirectory = serverDir
	return engineBrokerServer{baseURL: "https://" + listener.Addr().String(), keys: keys, options: clientOptions, address: listener.Addr().String()}
}

type engineBrokerResponse struct {
	status int
	header http.Header
	body   map[string]any
	code   string
}

func postEngineBroker(t *testing.T, client *http.Client, url string, body []byte) engineBrokerResponse {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(string(body)))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	result := engineBrokerResponse{status: response.StatusCode, header: response.Header}
	if json.Unmarshal(data, &result.body) == nil {
		if errorBody, ok := result.body["error"].(map[string]any); ok {
			result.code, _ = errorBody["code"].(string)
		}
	}
	return result
}

func newEngineBroker(t *testing.T, mode authz.Mode, fixture *engineBrokerFixture, environments database.Client) (*engineKubernetesIssuer, *engineAzureCredential, http.Handler) {
	t.Helper()
	identity, err := dataaccess.NewContextIdentity(engineBrokerNamespace)
	require.NoError(t, err)
	kubernetes, azure := &engineKubernetesIssuer{}, &engineAzureCredential{}
	b, err := broker.New(broker.Options{
		Database: environments, Reader: fixture.store.Reader, Identity: identity, Azure: azure,
		Authorization: authz.Options{Mode: mode, Namespace: engineBrokerNamespace},
		ControlPlane:  kubernetes, Now: time.Now,
	})
	require.NoError(t, err)
	return kubernetes, azure, broker.NewHandler(b)
}

// The engine gets the template identity's token only for an environment
// namespace UCP approved the deployment's Kubernetes extension operations in.
func TestCredentialBrokerDeniesUnapprovedKubernetesNamespace(t *testing.T) {
	for name, namespaces := range map[string][]string{"none": nil, "another": {"other-app"}} {
		t.Run(name, func(t *testing.T) {
			fixture, environments := newEngineBrokerFixtureIn(t, namespaces)
			kubernetes, _, handler := newEngineBroker(t, authz.ModeEnforce, fixture, environments)
			server := serveEngineBroker(t, authz.ModeEnforce, handler)
			response := postEngineBroker(t, server.client(t, "bicep-de"), server.baseURL+credentialbroker.KubernetesTokenPath, engineRequest(fixture.grant, ""))
			require.Equal(t, http.StatusForbidden, response.status, response.body)
			require.Equal(t, v1.CodeCredentialIssuanceDenied, response.code)
			require.Empty(t, kubernetes.issued())
		})
	}
}

// The Deployment Engine reaches the broker at RADIUS_CREDENTIAL_BROKER_URL, which is UCP's
// internal origin. This drives the engine's exact request bytes through the internal listener's
// token authentication and Stack B's holder check, and checks the response fields the engine parses.
func TestCredentialBrokerServesDeploymentEngine(t *testing.T) {
	fixture, environments := newEngineBrokerFixture(t)
	kubernetes, azure, handler := newEngineBroker(t, authz.ModeEnforce, fixture, environments)
	server := serveEngineBroker(t, authz.ModeEnforce, handler)
	engine := server.client(t, "bicep-de")
	kubernetesURL := server.baseURL + credentialbroker.KubernetesTokenPath
	azureURL := server.baseURL + credentialbroker.AzureTokenPath

	t.Run("kubernetes token for the bound environment namespace", func(t *testing.T) {
		response := postEngineBroker(t, engine, kubernetesURL, engineRequest(fixture.grant, ""))
		require.Equal(t, http.StatusOK, response.status, response.body)
		require.Equal(t, "no-store", response.header.Get("Cache-Control"))
		require.Equal(t, "k8s-token", response.body["token"])
		require.Equal(t, "team-app", response.body["namespace"])
		require.Equal(t, "radius-template", response.body["serviceAccount"])
		expires, err := time.Parse(time.RFC3339, response.body["expirationTimestamp"].(string))
		require.NoError(t, err)
		require.True(t, expires.After(time.Now()))
		// The engine reads an endpoint with no server as the in-cluster API server.
		require.Equal(t, map[string]any{}, response.body["endpoint"])

		issued := kubernetes.issued()
		require.Len(t, issued, 1)
		require.Equal(t, broker.KubernetesTemplateIdentity, issued[0].Identity)
		require.Equal(t, "team-app", issued[0].Namespace)
	})

	t.Run("azure token for the resource manager scope", func(t *testing.T) {
		response := postEngineBroker(t, engine, azureURL, engineRequest(fixture.grant, credentialbroker.AzureResourceManagerScope))
		require.Equal(t, http.StatusOK, response.status, response.body)
		require.Equal(t, "no-store", response.header.Get("Cache-Control"))
		require.Equal(t, "arm-token", response.body["token"])
		_, err := time.Parse(time.RFC3339, response.body["expiresOn"].(string))
		require.NoError(t, err)
	})

	unauthenticated := func(token string) *http.Client { return server.clientWithToken(t, token) }
	stale := func(g engineGrant) engineGrant { g.attempt.Generation++; return g }
	unproven := func(g engineGrant) engineGrant { g.attempt.Proof = ""; return g }
	outside := func(g engineGrant) engineGrant {
		g.work.Input.Body = []byte(`{"properties":{"mode":"Complete"}}`)
		return g
	}
	denials := []struct {
		name   string
		client *http.Client
		path   string
		grant  func(engineGrant) engineGrant
		status int
		code   string
	}{
		{"another component cannot use the engine's lease", server.client(t, "applications-rp"), credentialbroker.KubernetesTokenPath, nil, http.StatusForbidden, "OperationNotAssigned"},
		{"stale attempt generation", engine, credentialbroker.KubernetesTokenPath, stale, http.StatusForbidden, "OperationNotAssigned"},
		{"attempt without its lease proof", engine, credentialbroker.KubernetesTokenPath, unproven, http.StatusForbidden, "OperationNotAssigned"},
		{"work outside the operation", engine, credentialbroker.AzureTokenPath, outside, http.StatusConflict, "OperationInputMismatch"},
		{"unauthenticated/forged token", unauthenticated("not-a-token"), credentialbroker.KubernetesTokenPath, nil, http.StatusUnauthorized, ""},
		{"unauthenticated/wrong audience", unauthenticated(server.keys.mint(t, engineBrokerNamespace, "bicep-de", "bicep-de")), credentialbroker.KubernetesTokenPath, nil, http.StatusUnauthorized, ""},
		{"unauthenticated/other namespace", unauthenticated(server.keys.mint(t, "other", "bicep-de", "ucp")), credentialbroker.KubernetesTokenPath, nil, http.StatusUnauthorized, ""},
		{"unauthenticated/unknown service name", unauthenticated(server.keys.mint(t, engineBrokerNamespace, "unknown", "ucp")), credentialbroker.KubernetesTokenPath, nil, http.StatusUnauthorized, ""},
	}
	for _, tc := range denials {
		t.Run(tc.name, func(t *testing.T) {
			before, beforeAzure := len(kubernetes.issued()), azure.calls()
			grant := fixture.grant
			if tc.grant != nil {
				grant = tc.grant(grant)
			}
			scope := ""
			if tc.path == credentialbroker.AzureTokenPath {
				scope = credentialbroker.AzureResourceManagerScope
			}
			response := postEngineBroker(t, tc.client, server.baseURL+tc.path, engineRequest(grant, scope))
			require.Equal(t, tc.status, response.status, response.body)
			if tc.code != "" {
				require.Equal(t, tc.code, response.code)
				require.Equal(t, "no-store", response.header.Get("Cache-Control"))
			}
			require.Len(t, kubernetes.issued(), before)
			require.Equal(t, beforeAzure, azure.calls())
		})
	}

	t.Run("dryRun issues nothing for a held lease", func(t *testing.T) {
		// A lease can outlive a switch from enforce to dryRun; dryRun must still not mint.
		dryRunKubernetes, dryRunAzure, dryRunHandler := newEngineBroker(t, authz.ModeDryRun, fixture, environments)
		dryRun := serveEngineBroker(t, authz.ModeDryRun, dryRunHandler)
		dryRunEngine := dryRun.client(t, "bicep-de")
		for path, scope := range map[string]string{
			credentialbroker.KubernetesTokenPath: "",
			credentialbroker.AzureTokenPath:      credentialbroker.AzureResourceManagerScope,
		} {
			response := postEngineBroker(t, dryRunEngine, dryRun.baseURL+path, engineRequest(fixture.grant, scope))
			require.Equal(t, http.StatusServiceUnavailable, response.status, response.body)
			require.Equal(t, "ExecutionEnforcementRequired", response.code)
			require.Equal(t, "no-store", response.header.Get("Cache-Control"))
		}
		require.Empty(t, dryRunKubernetes.issued())
		require.Zero(t, dryRunAzure.calls())
	})

	t.Run("revoked record", func(t *testing.T) {
		fixture.revoke(t)
		before := len(kubernetes.issued())
		response := postEngineBroker(t, engine, kubernetesURL, engineRequest(fixture.grant, ""))
		require.Equal(t, http.StatusForbidden, response.status, response.body)
		// The engine revokes its lease on this code.
		require.Equal(t, "ExecutionRecordNotActive", response.code)
		require.Len(t, kubernetes.issued(), before)
	})
}
