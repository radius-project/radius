// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package api

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/hostoptions"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	"github.com/radius-project/radius/pkg/authz/token"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp"
	authapi "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/frontend/modules"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func newIngressTestService(t *testing.T, options *ucp.Options) *Service {
	t.Helper()
	service := NewService(options)
	if options.Config.Authorization.EffectiveMode() != authz.ModeOff {
		if options.Config.Authorization.Namespace == "" {
			options.Config.Authorization.Namespace = "radius-system"
		}
		if options.Config.Server.TLSCertificateDirectory == "" {
			options.Config.Server.TLSCertificateDirectory = t.TempDir()
		}
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		setIngressVerifier(t, service, engineTokenKeys{key: key}, true)
	}
	return service
}

func setIngressVerifier(t *testing.T, service *Service, keys engineTokenKeys, available bool) {
	t.Helper()
	var err error
	service.aggregationVerifier, err = token.New(token.Config{
		Namespace: service.options.Config.Authorization.Namespace, Audience: "ucp", Keys: keys,
	})
	require.NoError(t, err)
	if available {
		require.NoError(t, service.aggregationVerifier.Refresh(t.Context()))
	}
}

type ingressCredential struct {
	name      string
	cert      *x509.Certificate
	bearer    string
	forwarded bool
}

func ingressCredentials(bearer, wrongAudience string, proxy *x509.Certificate) []ingressCredential {
	return []ingressCredential{
		{name: "missing"},
		{name: "invalid", bearer: "invalid"},
		{name: "wrong audience", bearer: wrongAudience},
		{name: "forged user", forwarded: true},
		{name: "component", bearer: bearer},
		{name: "component cannot assert user", bearer: bearer, forwarded: true},
		{name: "proxy without user", cert: proxy},
		{name: "proxy user", cert: proxy, forwarded: true},
		{name: "proxy masks component token", cert: proxy, bearer: bearer, forwarded: true},
	}
}

func (c ingressCredential) apply(request *http.Request) {
	request.TLS = &tls.ConnectionState{}
	if c.cert != nil {
		request.TLS.PeerCertificates = []*x509.Certificate{c.cert}
	}
	if c.bearer != "" {
		request.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	if c.forwarded {
		request.Header.Set("X-Remote-User", "alice")
	}
}

func ingressFixture(t *testing.T) (string, *x509.Certificate, engineTokenKeys, string, string) {
	t.Helper()
	caFile, proxy := frontendProxyCertificate(t, "front-proxy-client")
	leaf, err := x509.ParseCertificate(proxy.Certificate[0])
	require.NoError(t, err)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	keys := engineTokenKeys{key: key}
	return caFile, leaf, keys, keys.mint(t, "radius-system", "bicep-de", "ucp"), keys.mint(t, "radius-system", "bicep-de", "applications-rp")
}

func TestAggregationProxyRequiresUser(t *testing.T) {
	t.Parallel()
	caFile, leaf, _, _, _ := ingressFixture(t)
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			var identifiedUser bool
			service := newIngressTestService(t, identityTestOptions(t, &ucp.Config{
				Authorization: authz.Options{Mode: mode, Namespace: "radius-system"},
				Server:        hostoptions.ServerOptions{TLSCertificateDirectory: t.TempDir()},
				CallerAuthentication: &authorization.RequestHeaderOptions{
					CAFile: caFile, AllowedNames: []string{"front-proxy-client"}, KubernetesIssuer: "kubernetes:test-cluster",
				},
			}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, identifiedUser = authorization.IdentityFromContext(r.Context())
				w.WriteHeader(http.StatusNoContent)
			})))
			core, logs := observer.New(zap.InfoLevel)
			ctx := logr.NewContext(t.Context(), zapr.NewLogger(zap.New(core)))
			server, err := service.Initialize(ctx)
			require.NoError(t, err)
			for _, test := range []struct {
				name  string
				users []string
			}{
				{name: "missing"},
				{name: "empty", users: []string{" "}},
				{name: "multiple", users: []string{"alice", "bob"}},
				{name: "invalid workload", users: []string{"system:serviceaccount:invalid"}},
				{name: "aggregator", users: []string{"system:kube-aggregator"}},
			} {
				t.Run(test.name, func(t *testing.T) {
					logs.TakeAll()
					identifiedUser = false
					request := httptest.NewRequest(http.MethodGet, "/planes/identity/local", nil)
					request = request.WithContext(ctx)
					ingressCredential{cert: leaf}.apply(request)
					if test.users != nil {
						request.Header["X-Remote-User"] = test.users
					}
					response := httptest.NewRecorder()
					server.Handler.ServeHTTP(response, request)
					if test.name == "aggregator" || mode != authz.ModeEnforce && test.name == "missing" {
						require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
					} else {
						require.Equal(t, http.StatusUnauthorized, response.Code, response.Body.String())
						require.Equal(t, v1.CodeInvalidAuthenticationInfo, errorCode(t, response))
					}
					require.Equal(t, test.name == "aggregator", identifiedUser)
					require.Equal(t, mode == authz.ModeDryRun && test.name == "missing", logs.FilterFieldKey(authz.LogFieldWouldDeny).Len() > 0)
				})
			}
		})
	}
}

func TestAggregationIngressUnavailableAndOrdering(t *testing.T) {
	t.Parallel()
	for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			var dispatched bool
			service := newIngressTestService(t, identityTestOptions(t, &ucp.Config{
				Authorization: authz.Options{Mode: mode, Namespace: "radius-system"},
			}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				dispatched = true
				_, identified := authz.IdentityFromContext(r.Context())
				require.False(t, identified)
			})))
			// A verifier that has never loaded keys is unavailable, not authenticated.
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			require.NoError(t, err)
			setIngressVerifier(t, service, engineTokenKeys{key: key}, false)
			core, logs := observer.New(zap.InfoLevel)
			ctx := logr.NewContext(t.Context(), zapr.NewLogger(zap.New(core)))
			server, err := service.Initialize(ctx)
			require.NoError(t, err)
			for _, path := range []string{"/planes/identity/local", "/providers/Radius.Core/authorizationSettings/default"} {
				request := httptest.NewRequest(http.MethodPut, path, nil)
				request = request.WithContext(ctx)
				request = request.WithContext(authz.WithIdentity(request.Context(), authz.Identity{Component: "ucp", Namespace: "radius-system"}))
				request.TLS = &tls.ConnectionState{}
				response := httptest.NewRecorder()
				server.Handler.ServeHTTP(response, request)
				if mode == authz.ModeEnforce {
					require.Equal(t, http.StatusServiceUnavailable, response.Code)
					require.Contains(t, response.Body.String(), "AuthorizationUnavailable")
					require.False(t, dispatched)
					require.Empty(t, logs.FilterMessage("User authorization request").All(), "ingress must precede observation")
				} else if path == "/planes/identity/local" {
					require.True(t, dispatched)
				}
			}
		})
	}
}

func TestAggregationIngressGeneralOptions(t *testing.T) {
	t.Parallel()
	service := newIngressTestService(t, identityTestOptions(t, &ucp.Config{
		Authorization: authz.Options{Mode: authz.ModeEnforce},
	}, http.NotFoundHandler()))
	server, err := service.Initialize(t.Context())
	require.NoError(t, err)
	listener := httptest.NewUnstartedServer(server.Handler)
	listener.Config.DisableGeneralOptionsHandler = server.DisableGeneralOptionsHandler
	listener.StartTLS()
	defer listener.Close()
	request, err := http.NewRequest(http.MethodOptions, listener.URL, nil)
	require.NoError(t, err)
	request.URL.Opaque = "*"
	response, err := listener.Client().Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusUnauthorized, response.StatusCode, "net/http must not answer OPTIONS * before the gate")
}

func TestInternalServerPreservesCommonHTTPMiddleware(t *testing.T) {
	t.Parallel()
	for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			dispatched := 0
			routes := chi.NewRouter()
			routes.Get("/planes/radius/local/resourcegroups/Team/providers/Example/widgets/CaseSensitive", func(w http.ResponseWriter, r *http.Request) {
				dispatched++
				require.Equal(t, "/planes/radius/local/resourcegroups/Team/providers/Example/widgets/CaseSensitive", r.URL.Path)
				require.Empty(t, r.RemoteAddr)
				id, ok := authz.IdentityFromContext(r.Context())
				require.True(t, ok)
				require.Equal(t, "bicep-de", id.Component)
				_, user := authorization.IdentityFromContext(r.Context())
				require.False(t, user)
				w.WriteHeader(http.StatusNoContent)
			})
			options := identityTestOptions(t, &ucp.Config{
				Authorization: authz.Options{Mode: mode, Namespace: "radius-system"},
			}, routes)
			options.Modules = []modules.Initializer{identityTestModule{handler: routes, planeType: "radius"}}
			service := newIngressTestService(t, options)
			aggregation, err := service.Initialize(t.Context())
			require.NoError(t, err)
			internal := service.internalServer(aggregation)
			for _, path := range []string{
				"/planes/radius/local/resourcegroups/Team/providers/Example/widgets/CaseSensitive",
				"/Planes/radius/local/resourceGroups/Team/providers/Example/widgets/CaseSensitive",
				"/%50lanes/radius/local/resource%47roups/Team/providers/Example/widgets/CaseSensitive",
			} {
				request := httptest.NewRequest(http.MethodGet, path, nil)
				request = request.WithContext(component(t.Context(), "bicep-de"))
				request.RemoteAddr = "192.0.2.1:12345"
				response := httptest.NewRecorder()
				internal.Handler.ServeHTTP(response, request)
				require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
			}
			require.Equal(t, 3, dispatched)
		})
	}
}

type ingressExecutionDB struct {
	database.Client
	reads            int
	fenceUnavailable bool
}

func (d *ingressExecutionDB) Get(ctx context.Context, key string, options ...database.GetOptions) (*database.Object, error) {
	d.reads++
	if d.fenceUnavailable && key == model.FenceKey() {
		return nil, errors.New("test fence storage unavailable")
	}
	return d.Client.Get(ctx, key, options...)
}

func TestAggregationIngressExecutionRoutesResponses(t *testing.T) {
	t.Parallel()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	keys := engineTokenKeys{key: key}
	for _, test := range []struct {
		name   string
		path   string
		status int
		code   string
	}{
		{name: "unconfirmed latch", path: "/leases/claim", status: http.StatusServiceUnavailable, code: execution.CodeExecutionModeFenced},
		{name: "unavailable fence", path: "/leases/claim", status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable},
		{name: "unavailable isolation", path: "/leases/claim", status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable},
		{name: "malformed envelope", path: "/leases/claim", status: http.StatusBadRequest, code: v1.CodeInvalid},
		{name: "invalid completion", path: "/leases/complete", status: http.StatusBadRequest, code: v1.CodeInvalid},
		{name: "scope denial", path: "/leases/claim", status: http.StatusForbidden, code: v1.CodeOperationNotAssigned},
		{name: "operation conflict", path: "/leases/extend", status: http.StatusConflict, code: v1.CodeConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := identityTestOptions(t, &ucp.Config{
				Authorization: authz.Options{Mode: authz.ModeEnforce, Namespace: "radius-system"},
				Server:        hostoptions.ServerOptions{PathBase: executionPathBase},
			}, http.NotFoundHandler())
			db, err := options.DatabaseProvider.GetClient(t.Context())
			require.NoError(t, err)
			observed := &ingressExecutionDB{Client: db}
			store := execution.NewStore(observed, time.Now)
			if test.name == "unconfirmed latch" {
				_, err = model.PublishNonEnforce(t.Context(), db)
			} else {
				_, err = store.ActivateEnforce(t.Context())
			}
			require.NoError(t, err)
			body := `{}`
			if test.name == "unconfirmed latch" || test.name == "unavailable fence" || test.name == "unavailable isolation" {
				body = `{"envelope":{"recordId":"00000000-0000-4000-8000-000000000001","operationId":"00000000-0000-4000-8000-000000000002"},"work":{"resourceId":"/resource","action":"write","input":{"method":"PUT","path":"/resource","apiVersion":"2023-10-01-preview","body":{}}}}`
			}
			if test.name == "invalid completion" || test.name == "scope denial" || test.name == "operation conflict" {
				record, etag, err := store.CreateRecord(t.Context(), model.Approval{
					Subject: "user", Submitter: "bicep-de.radius-system.svc",
					Application: "/app", Environment: "/env", Actions: []string{"write"}, Targets: []string{"/resource"},
					Bounds: []model.ActionTarget{{Action: "write", Target: "/resource"}}, TemplateDigest: "sha256:approved",
					Routes: []model.ActionTarget{{Action: "write", Target: "/resource"}},
				}, time.Time{})
				require.NoError(t, err)
				input := model.Input{Method: http.MethodPut, Path: "/resource", APIVersion: "2023-10-01-preview", Body: []byte(`{"properties":{}}`)}
				approval, err := model.BindInput("/resource", "write", "dynamic-rp.radius-system.svc", input)
				require.NoError(t, err)
				op, _, err := store.CreateOperation(t.Context(), record.ID, etag, approval)
				require.NoError(t, err)
				payload := map[string]any{
					"envelope": op.Envelope(),
					"work": map[string]any{
						"resourceId": "/resource", "action": "write",
						"input": map[string]any{"method": input.Method, "path": input.Path, "apiVersion": input.APIVersion, "body": json.RawMessage(input.Body)},
					},
				}
				if test.name == "invalid completion" {
					payload = map[string]any{"envelope": op.Envelope(), "status": "running"}
				}
				if test.name == "operation conflict" {
					claim, err := store.ClaimOperation(t.Context(), op.Envelope(), "dynamic-rp.radius-system.svc",
						model.RoutedWork{ResourceID: "/resource", Action: "write", Input: input}, execution.DefaultLeaseDuration)
					require.NoError(t, err)
					attempt := claim.Attempt()
					attempt.Generation++
					payload = map[string]any{"envelope": op.Envelope(), "attempt": attempt}
				}
				encoded, err := json.Marshal(payload)
				require.NoError(t, err)
				body = string(encoded)
			}
			observed.fenceUnavailable = test.name == "unavailable fence"
			isolationChecks := 0
			options.Execution = execution.NewRuntime(execution.RuntimeOptions{
				ComponentMode: authz.ModeEnforce, Store: store,
				IsolationReadiness: func(context.Context) error {
					isolationChecks++
					if test.name == "unavailable isolation" {
						return errors.New("test isolation unavailable")
					}
					return nil
				},
			})
			service := newIngressTestService(t, options)
			setIngressVerifier(t, service, keys, true)
			server, err := service.Initialize(t.Context())
			require.NoError(t, err)
			caller := "dynamic-rp"
			if test.name == "scope denial" {
				caller = "applications-rp"
			}
			valid := keys.mint(t, "radius-system", caller, "ucp")
			// Credential rejection precedes route state; exercise its no-read boundary once.
			if test.name == "unconfirmed latch" {
				for _, credential := range []ingressCredential{
					{name: "missing"},
					{name: "invalid", bearer: "invalid"},
					{name: "wrong audience", bearer: keys.mint(t, "radius-system", caller, "applications-rp")},
					{name: "forged user", bearer: valid, forwarded: true},
				} {
					t.Run(credential.name, func(t *testing.T) {
						request := executionRequest(component(t.Context(), caller), http.MethodPost, test.path, body)
						credential.apply(request)
						before, beforeIsolation := observed.reads, isolationChecks
						response := httptest.NewRecorder()
						server.Handler.ServeHTTP(response, request)
						require.Equal(t, http.StatusUnauthorized, response.Code, response.Body.String())
						require.Equal(t, v1.CodeInvalidAuthenticationInfo, errorCode(t, response))
						require.Equal(t, before, observed.reads, "ingress failure must not reach execution storage")
						require.Equal(t, beforeIsolation, isolationChecks, "ingress failure must not reach isolation checks")
					})
				}
			}
			request := executionRequest(component(t.Context(), caller), http.MethodPost, test.path, body)
			ingressCredential{bearer: valid}.apply(request)
			before := observed.reads
			beforeIsolation := isolationChecks
			response := httptest.NewRecorder()
			server.Handler.ServeHTTP(response, request)
			require.Equal(t, test.status, response.Code, response.Body.String())
			require.Equal(t, test.code, errorCode(t, response))
			require.Greater(t, isolationChecks, beforeIsolation)
			if test.name == "unavailable isolation" || test.status == http.StatusBadRequest {
				require.Equal(t, before, observed.reads, "isolation and input failures must precede the mode fence")
			} else {
				require.Greater(t, observed.reads, before, "authenticated execution must reach the real mode fence")
			}
			before = observed.reads
			status := executionRequest(t.Context(), http.MethodGet, "/status", "")
			status.Header.Set("Authorization", "Bearer "+valid)
			status.TLS = &tls.ConnectionState{}
			response = httptest.NewRecorder()
			server.Handler.ServeHTTP(response, status)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			require.Equal(t, before, observed.reads, "read-only adapter status must not activate or read the fence")
		})
	}
}

func TestAggregationIngressExecutionRoutes(t *testing.T) {
	t.Parallel()
	caFile, leaf, keys, bearer, wrongAudience := ingressFixture(t)
	_, wrongProxy := frontendProxyCertificate(t, "front-proxy-client")
	wrongLeaf, err := x509.ParseCertificate(wrongProxy.Certificate[0])
	require.NoError(t, err)
	controllerBearer := keys.mint(t, "radius-system", "controller", "ucp")
	source := execution.ControllerIssueSource{Namespace: "team-a", Name: "web", UID: "00000000-0000-4000-8000-000000000001"}
	issueBody, err := json.Marshal(execution.ControllerIssueRequest{
		Source: source,
		Request: execution.ControllerIssueInput{
			Method: http.MethodPut, Path: "/planes/radius/local/resourcegroups/dev/providers/Microsoft.Resources/deployments/" + kubeauthz.SourceDeploymentPrefix(source.UID) + "1",
			APIVersion: "2020-10-01", ContentType: "application/json", Body: []byte(`{"properties":{}}`),
		},
	})
	require.NoError(t, err)
	routes := []struct{ method, path string }{
		{http.MethodGet, "/planes/radius/local/resourceGroups/app/providers/System.Test/widgets/item"},
		{http.MethodPut, "/planes/radius/local/resourceGroups/app/providers/System.Test/widgets/item"},
		{http.MethodGet, "/status"},
		{http.MethodPost, "/records/00000000-0000-4000-8000-000000000001/nested"},
		{http.MethodPost, "/operations/children"},
		{http.MethodPost, "/leases/claim"},
		{http.MethodPost, "/leases/extend"},
		{http.MethodPost, "/leases/release"},
		{http.MethodPost, "/leases/complete"},
		{http.MethodPost, execution.ControllerIssuePath},
		{http.MethodPost, execution.ControllerDeletePath},
		{http.MethodPost, execution.ControllerPrunePath},
	}
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			for _, unavailable := range []bool{false, true} {
				if mode == authz.ModeOff && unavailable {
					continue
				}
				name := "loaded keys"
				if unavailable {
					name = "unavailable keys"
				}
				t.Run(name, func(t *testing.T) {
					config := &ucp.Config{
						Authorization: authz.Options{Mode: mode, Namespace: "radius-system"},
						CallerAuthentication: &authorization.RequestHeaderOptions{
							CAFile: caFile, AllowedNames: []string{"front-proxy-client"}, KubernetesIssuer: "kubernetes:test-cluster",
						},
						Server: hostoptions.ServerOptions{PathBase: executionPathBase, TLSCertificateDirectory: t.TempDir()},
					}
					var dispatched, gotComponent, gotUser bool
					handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						dispatched = true
						_, gotComponent = authz.IdentityFromContext(r.Context())
						_, gotUser = authorization.IdentityFromContext(r.Context())
						if mode != authz.ModeOff {
							require.Empty(t, r.Header.Get("Authorization"))
						}
						require.Empty(t, r.Header.Get("X-Remote-User"))
						w.WriteHeader(http.StatusNoContent)
					})
					options := identityTestOptions(t, config, handler)
					options.Modules = []modules.Initializer{identityTestModule{handler: handler, planeType: "radius"}}
					db, err := options.DatabaseProvider.GetClient(t.Context())
					require.NoError(t, err)
					_, options.UserAuthorization = frontendRequestPolicy(t, db, authapi.UserAuthorizationModeDryRun)
					service := newIngressTestService(t, options)
					if mode != authz.ModeOff {
						setIngressVerifier(t, service, keys, !unavailable)
					}
					server, err := service.Initialize(t.Context())
					require.NoError(t, err)

					for _, route := range routes {
						t.Run(route.method+route.path, func(t *testing.T) {
							general := strings.HasPrefix(route.path, "/planes/")
							caller, routeBearer, body := "bicep-de", bearer, "{}"
							controllerRoute := route.path == execution.ControllerIssuePath || route.path == execution.ControllerDeletePath || route.path == execution.ControllerPrunePath
							if controllerRoute {
								caller, routeBearer = "controller", controllerBearer
								body = `{"source":{"namespace":"team-a","name":"web","uid":"00000000-0000-4000-8000-000000000001"}}`
								if route.path == execution.ControllerIssuePath {
									body = string(issueBody)
								}
							}
							requestFor := func(ctx context.Context) *http.Request {
								if general {
									return httptest.NewRequest(route.method, executionPathBase+route.path, strings.NewReader(body)).WithContext(ctx)
								}
								return executionRequest(ctx, route.method, route.path, body)
							}
							// A gate bypass would expose status or the execution adapter
							// error through this inherited identity, not an ingress error.
							control := httptest.NewRecorder()
							service.applicationHandler.ServeHTTP(control, requestFor(component(t.Context(), caller)))
							if general {
								require.Equal(t, http.StatusNoContent, control.Code)
							} else if mode == authz.ModeOff {
								require.Equal(t, http.StatusNotFound, control.Code)
							} else if route.path == "/status" {
								require.Equal(t, http.StatusOK, control.Code)
							} else {
								require.Equal(t, http.StatusServiceUnavailable, control.Code)
								code := execution.CodeExecutionAdapterUnavailable
								if controllerRoute {
									code = "AuthorizationUnavailable"
								} else if mode == authz.ModeDryRun {
									code = execution.CodeExecutionEnforcementRequired
								}
								require.Equal(t, code, errorCode(t, control))
							}
							credentials := append(ingressCredentials(routeBearer, wrongAudience, leaf),
								ingressCredential{name: "wrong namespace", bearer: keys.mint(t, "other", caller, "ucp")},
								ingressCredential{name: "untrusted proxy", cert: wrongLeaf})
							for _, test := range credentials {
								t.Run(test.name, func(t *testing.T) {
									core, logs := observer.New(zap.InfoLevel)
									ctx := logr.NewContext(t.Context(), zapr.NewLogger(zap.New(core)))
									if !general || mode != authz.ModeOff {
										ctx = component(ctx, caller)
									}
									request := requestFor(ctx)
									test.apply(request)
									dispatched = false
									response := httptest.NewRecorder()
									server.Handler.ServeHTTP(response, request)

									proxy := test.cert == leaf
									invalidProxy := mode == authz.ModeEnforce && proxy && !test.forwarded
									forged := test.forwarded && !proxy
									validComponent := test.bearer == routeBearer && !unavailable && !proxy
									observed := !forged && !invalidProxy && (mode != authz.ModeEnforce || proxy || validComponent)
									observations := logs.FilterMessage("User authorization request").All()
									if observed {
										require.Len(t, observations, 1)
										require.Equal(t, proxy && test.forwarded, observations[0].ContextMap()["authenticated"],
											"only a verified proxy may establish forwarded-user identity")
									} else {
										require.Empty(t, observations, "ingress must reject before observation or execution dispatch")
									}
									if general {
										require.Equal(t, response.Code == http.StatusNoContent, dispatched)
										if dispatched {
											require.Equal(t, mode != authz.ModeOff && validComponent, gotComponent)
											require.Equal(t, proxy && test.forwarded, gotUser)
										}
									}
									if mode == authz.ModeOff {
										if forged {
											require.Equal(t, http.StatusUnauthorized, response.Code)
										} else {
											require.Equal(t, control.Code, response.Code, response.Body.String())
											if !general {
												require.Equal(t, errorCode(t, control), errorCode(t, response))
											}
										}
										return
									}
									identified := validComponent || proxy && test.forwarded
									expected := http.StatusUnauthorized
									if unavailable && !proxy && mode == authz.ModeEnforce {
										expected = http.StatusServiceUnavailable
									} else if identified && !forged {
										expected = control.Code
									}
									if general && !forged && !invalidProxy && (mode != authz.ModeEnforce || proxy || validComponent) {
										expected = http.StatusNoContent
									}
									require.Equal(t, expected, response.Code, response.Body.String())
									if invalidProxy {
										require.Equal(t, v1.CodeInvalidAuthenticationInfo, errorCode(t, response))
									}
									if expected == http.StatusOK {
										var status execution.Status
										require.NoError(t, json.Unmarshal(response.Body.Bytes(), &status))
										require.Equal(t, mode, status.Mode)
									} else if expected == http.StatusServiceUnavailable {
										code := "AuthorizationUnavailable"
										if identified && !forged {
											code = errorCode(t, control)
										}
										require.Equal(t, code, errorCode(t, response))
									}
									if !identified || forged {
										require.NotContains(t, response.Body.String(), execution.CodeExecutionAdapterUnavailable)
										require.NotContains(t, response.Body.String(), execution.CodeExecutionEnforcementRequired)
										require.NotContains(t, response.Body.String(), `"missing"`)
									}
									wouldDeny := mode == authz.ModeDryRun && ((!proxy && !validComponent) || (proxy && !test.forwarded))
									require.Equal(t, wouldDeny, logs.FilterFieldKey(authz.LogFieldWouldDeny).Len() > 0)
								})
							}
						})
					}
				})
			}
		})
	}
}
