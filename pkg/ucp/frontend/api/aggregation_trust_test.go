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
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/armrpc/hostoptions"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/secret/secretprovider"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/frontend/modules"
	"github.com/radius-project/radius/pkg/ucp/frontend/versions"
	"github.com/radius-project/radius/pkg/validator"
	"github.com/radius-project/radius/swagger"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestAggregationEndpoint_UnverifiedCallers(t *testing.T) {
	t.Parallel()

	const pathBase = "/apis/api.ucp.dev/v1alpha3"
	specLoader, err := validator.LoadSpec(t.Context(), "ucp", swagger.SpecFilesUCP, []string{pathBase}, "")
	require.NoError(t, err)

	for _, tt := range []struct {
		mode        authz.Mode
		observeOnly bool
		rejected    bool
	}{
		{mode: authz.ModeOff},
		{mode: authz.ModeOff, observeOnly: true},
		{mode: authz.ModeDryRun},
		{mode: authz.ModeEnforce, rejected: true},
		{mode: authz.ModeEnforce, observeOnly: true},
	} {
		t.Run(fmt.Sprintf("%s observeOnly=%t", tt.mode, tt.observeOnly), func(t *testing.T) {
			t.Parallel()
			service := NewService(&ucp.Options{
				Config: &ucp.Config{
					Authorization:   authz.Options{Mode: tt.mode},
					CallerAdmission: authorization.CallerAdmissionOptions{ObserveOnly: tt.observeOnly},
					Environment:     hostoptions.EnvironmentOptions{RoleLocation: "local"},
					Server: hostoptions.ServerOptions{
						PathBase: pathBase,
					},
				},
				DatabaseProvider: databaseprovider.FromMemory(),
				SecretProvider: secretprovider.NewSecretProvider(secretprovider.SecretProviderOptions{
					Provider: secretprovider.TypeInMemorySecret,
				}),
				StatusManager: statusmanager.NewMockStatusManager(gomock.NewController(t)),
				Modules:       []modules.Initializer{},
				SpecLoader:    specLoader,
			})
			aggregation, err := service.Initialize(t.Context())
			require.NoError(t, err)

			server := httptest.NewUnstartedServer(aggregation.Handler)
			server.TLS = aggregation.TLSConfig
			server.StartTLS()
			t.Cleanup(server.Close)
			client := server.Client()
			t.Cleanup(client.CloseIdleConnections)

			// Discovery, OpenAPI and version documents serve probes and API aggregation.
			for _, path := range []string{pathBase, pathBase + "/version", "/openapi/v2", "/openapi/v3"} {
				response, err := client.Get(server.URL + path)
				require.NoError(t, err)
				body, err := io.ReadAll(response.Body)
				require.NoError(t, response.Body.Close())
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, response.StatusCode, "%s: %s", path, body)
			}

			for _, method := range []string{http.MethodGet, http.MethodPut} {
				request, err := http.NewRequest(method, server.URL+pathBase+"/planes?api-version="+versions.DefaultAPIVersion, nil)
				require.NoError(t, err)
				response, err := client.Do(request)
				require.NoError(t, err)
				body, err := io.ReadAll(response.Body)
				require.NoError(t, response.Body.Close())
				require.NoError(t, err)
				if tt.rejected {
					require.Equal(t, http.StatusUnauthorized, response.StatusCode, string(body))
					require.Contains(t, string(body), "InvalidAuthenticationInfo")
				} else {
					require.NotEqual(t, http.StatusUnauthorized, response.StatusCode, string(body))
				}
			}

			// A verified component identity, established by the internal
			// listener's token middleware, passes caller admission in every
			// mode; per-component route policy still applies afterwards.
			request := httptest.NewRequest(http.MethodGet, pathBase+"/planes?api-version="+versions.DefaultAPIVersion, nil)
			request = request.WithContext(authz.WithIdentity(request.Context(), authz.Identity{
				Component: "applications-rp", Namespace: "radius-system",
			}))
			response := httptest.NewRecorder()
			aggregation.Handler.ServeHTTP(response, request)
			require.NotEqual(t, http.StatusUnauthorized, response.Code, response.Body.String())
			require.NotContains(t, response.Body.String(), "InvalidAuthenticationInfo")
		})
	}
}

func TestInternalServer_RejectsForwardedIdentity(t *testing.T) {
	t.Parallel()

	caFile, proxy := frontendProxyCertificate(t, "front-proxy-client")
	leaf, err := x509.ParseCertificate(proxy.Certificate[0])
	require.NoError(t, err)
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			config := &ucp.Config{
				Authorization: authz.Options{Mode: mode},
				CallerAuthentication: &authorization.RequestHeaderOptions{
					CAFile: caFile, AllowedNames: []string{"front-proxy-client"}, KubernetesIssuer: "kubernetes:test-cluster",
				},
				Server: hostoptions.ServerOptions{TLSCertificateDirectory: t.TempDir(), PathBase: "/apis/api.ucp.dev/v1alpha3"},
			}
			service := NewService(identityTestOptions(t, config, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, identified := authorization.IdentityFromContext(r.Context())
				if identified {
					w.WriteHeader(http.StatusOK)
				} else {
					w.WriteHeader(http.StatusNoContent)
				}
			})))
			aggregation, err := service.Initialize(t.Context())
			require.NoError(t, err)
			internal := service.internalServer(aggregation)
			for _, tt := range []struct {
				name    string
				headers bool
				trailer bool
				status  int
			}{
				{name: "headerless", status: http.StatusNoContent},
				{name: "forwarded user", headers: true, status: http.StatusUnauthorized},
				{name: "announced identity trailer", trailer: true, status: http.StatusUnauthorized},
			} {
				t.Run(tt.name, func(t *testing.T) {
					request := httptest.NewRequest(http.MethodGet, config.Server.PathBase+"/planes/identity/local", nil)
					request = request.WithContext(authz.WithIdentity(request.Context(), authz.Identity{
						Component: "ucp", Namespace: "radius-system",
					}))
					// Even a proxy-trusted peer must not establish user identity on
					// the component endpoint, which has a different trust boundary.
					request.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}}
					if tt.headers {
						request.Header.Set("X-Remote-User", "alice")
					}
					if tt.trailer {
						request.Trailer = http.Header{"X-Remote-User": nil}
					}
					response := httptest.NewRecorder()
					internal.Handler.ServeHTTP(response, request)
					status := tt.status
					if mode == authz.ModeEnforce && status == http.StatusNoContent {
						// The test plane is outside the ucp component's standing permissions.
						status = http.StatusForbidden
					}
					require.Equal(t, status, response.Code, response.Body.String())
					if tt.status == http.StatusUnauthorized {
						require.Contains(t, response.Body.String(), "InvalidAuthenticationInfo")
					}
					if tt.headers {
						// The aggregation port never carries a component identity.
						response = httptest.NewRecorder()
						aggregation.Handler.ServeHTTP(response, request.WithContext(authz.WithoutIdentity(request.Context())))
						require.Equal(t, http.StatusOK, response.Code, "aggregation must still accept its verified proxy")
					}
				})
			}
		})
	}
}

func TestInternalServer_DoesNotInheritAggregationTLSPolicy(t *testing.T) {
	t.Parallel()

	service := NewService(&ucp.Options{Config: &ucp.Config{
		Server: hostoptions.ServerOptions{Host: "127.0.0.1", InternalPort: 9444},
	}})
	type contextKey struct{}
	ctx := context.WithValue(t.Context(), contextKey{}, "shared routes")
	called := false
	proxyTLS := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ClientAuth: tls.RequestClientCert,
		ClientCAs:  x509.NewCertPool(),
	}
	aggregation := &http.Server{
		Addr:      "127.0.0.1:9443",
		TLSConfig: proxyTLS,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = true
			require.Equal(t, "shared routes", r.Context().Value(contextKey{}))
			w.WriteHeader(http.StatusNoContent)
		}),
		BaseContext: func(net.Listener) context.Context { return ctx },
	}

	internal := service.internalServer(aggregation)
	require.Equal(t, "127.0.0.1:9444", internal.Addr)
	// Internal server TLS and token verification are supplied by mtls.ListenAndServe.
	require.Nil(t, internal.TLSConfig)
	require.Same(t, proxyTLS, aggregation.TLSConfig)
	require.Equal(t, tls.RequestClientCert, aggregation.TLSConfig.ClientAuth)
	require.Equal(t, "127.0.0.1:9443", aggregation.Addr)

	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/version", nil)
	internal.Handler.ServeHTTP(response, request.WithContext(internal.BaseContext(nil)))
	require.True(t, called)
	require.Equal(t, http.StatusNoContent, response.Code)
}

func TestAggregationPodIdentityHeader(t *testing.T) {
	t.Parallel()
	const podUID = "9a27ad76-9b01-4646-a83a-817053216718"
	for _, status := range []int{http.StatusOK, http.StatusForbidden} {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/planes/radius/local", nil)
		request.Header.Set(mtls.AggregationPodUIDHeader, "caller-controlled")
		handler := withAggregationPodUID(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
		}), podUID)
		handler.ServeHTTP(response, request)
		require.Equal(t, status, response.Code)
		require.Equal(t, podUID, response.Header().Get(mtls.AggregationPodUIDHeader))
		require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	}
}
