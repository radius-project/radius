/*
Copyright 2023 The Radius Authors.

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

package azure

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/hostoptions"
	"github.com/radius-project/radius/pkg/armrpc/rpctest"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/components/secret"
	"github.com/radius-project/radius/pkg/components/secret/secretprovider"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/authorization/routetest"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	planes_ctrl "github.com/radius-project/radius/pkg/ucp/frontend/controller/planes"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
)

const pathBase = "/some-path-base"

func TestAzureExecutionProxyAdmission(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      authz.Mode
		method    string
		component string
		record    bool
		status    int
	}{
		{"engine put", authz.ModeEnforce, http.MethodPut, "bicep-de", false, http.StatusForbidden},
		{"engine delete", authz.ModeEnforce, http.MethodDelete, "bicep-de", false, http.StatusForbidden},
		{"engine post", authz.ModeEnforce, http.MethodPost, "bicep-de", false, http.StatusForbidden},
		{"engine get", authz.ModeEnforce, http.MethodGet, "bicep-de", false, http.StatusNoContent},
		{"user put", authz.ModeEnforce, http.MethodPut, "", false, http.StatusNoContent},
		{"other component put", authz.ModeEnforce, http.MethodPut, "dynamic-rp", false, http.StatusNoContent},
		{"dry run engine put", authz.ModeDryRun, http.MethodPut, "bicep-de", false, http.StatusNoContent},
		{"off engine put", authz.ModeOff, http.MethodPut, "bicep-de", false, http.StatusNoContent},
		{"named callback fails closed without adapters", authz.ModeEnforce, http.MethodPut, "bicep-de", true, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := &ucp.Options{Config: &ucp.Config{
				Server:        hostoptions.ServerOptions{PathBase: pathBase},
				Authorization: authz.Options{Mode: tc.mode, Namespace: "radius-system"},
			}}
			path := pathBase + "/planes/azure/azurecloud/subscriptions/sub/resourceGroups/dev/providers/Microsoft.Storage/storageAccounts/account"
			req := httptest.NewRequest(tc.method, path, nil)
			if tc.component != "" {
				req = req.WithContext(authz.WithIdentity(t.Context(), authz.Identity{Component: tc.component, Namespace: "radius-system"}))
			}
			req.Header.Set("X-Radius-Component", "bicep-de")
			if tc.record {
				req.Header.Set(execution.RecordHeader, "not-a-grant")
			}
			forwarded := false
			handler := executionProxyAdmission(options)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				forwarded = true
				require.Equal(t, path, r.URL.Path)
				w.WriteHeader(http.StatusNoContent)
			}))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Equal(t, tc.status == http.StatusNoContent, forwarded)
		})
	}
}

func Test_Routes(t *testing.T) {
	tests := []rpctest.HandlerTestSpec{
		{
			OperationType: v1.OperationType{Type: datamodel.AzurePlaneResourceType, Method: v1.OperationList},
			Method:        http.MethodGet,
			Path:          "/planes/azure",
		}, {
			OperationType: v1.OperationType{Type: datamodel.AzurePlaneResourceType, Method: v1.OperationGet},
			Method:        http.MethodGet,
			Path:          "/planes/azure/someName",
		}, {
			OperationType: v1.OperationType{Type: datamodel.AzurePlaneResourceType, Method: v1.OperationPut},
			Method:        http.MethodPut,
			Path:          "/planes/azure/someName",
		}, {
			OperationType: v1.OperationType{Type: datamodel.AzurePlaneResourceType, Method: v1.OperationDelete},
			Method:        http.MethodDelete,
			Path:          "/planes/azure/someName",
		}, {
			OperationType: v1.OperationType{Type: v20231001preview.AzureCredentialType, Method: v1.OperationList},
			Method:        http.MethodGet,
			Path:          "/planes/azure/azurecloud/providers/System.Azure/credentials",
		}, {
			OperationType: v1.OperationType{Type: v20231001preview.AzureCredentialType, Method: v1.OperationGet},
			Method:        http.MethodGet,
			Path:          "/planes/azure/azurecloud/providers/System.Azure/credentials/default",
		}, {
			OperationType: v1.OperationType{Type: v20231001preview.AzureCredentialType, Method: v1.OperationPut},
			Method:        http.MethodPut,
			Path:          "/planes/azure/azurecloud/providers/System.Azure/credentials/default",
		}, {
			OperationType: v1.OperationType{Type: v20231001preview.AzureCredentialType, Method: v1.OperationDelete},
			Method:        http.MethodDelete,
			Path:          "/planes/azure/azurecloud/providers/System.Azure/credentials/default",
		}, {
			OperationType:               v1.OperationType{Type: OperationTypeUCPAzureProxy, Method: v1.OperationProxy},
			Method:                      http.MethodGet,
			Path:                        "/planes/azure/azurecloud/subscriptions/00000000-0000-0000-0000-000000000000/resourcegroups/some-group/providers/Microsoft.Storage/storageAccounts/test-account",
			SkipOperationTypeValidation: true,
		}, {
			OperationType:               v1.OperationType{Type: OperationTypeUCPAzureProxy, Method: v1.OperationProxy},
			Method:                      http.MethodPut,
			Path:                        "/planes/azure/azurecloud/subscriptions/00000000-0000-0000-0000-000000000000/resourcegroups/some-group/providers/Microsoft.Storage/storageAccounts/test-account",
			SkipOperationTypeValidation: true,
		},
	}

	ctrl := gomock.NewController(t)

	secretClient := secret.NewMockClient(ctrl)
	secretProvider := secretprovider.NewSecretProvider(secretprovider.SecretProviderOptions{})
	secretProvider.SetClient(secretClient)

	options := &ucp.Options{
		Config: &ucp.Config{
			Server: hostoptions.ServerOptions{
				Host:     "localhost",
				Port:     8080,
				PathBase: pathBase,
			},
		},
		DatabaseProvider: databaseprovider.FromMemory(),
		SecretProvider:   secretProvider,
		StatusManager:    statusmanager.NewMockStatusManager(gomock.NewController(t)),
	}

	rpctest.AssertRouters(t, tests, pathBase, "", func(ctx context.Context) (chi.Router, error) {
		module := NewModule(options)
		handler, err := module.Initialize(ctx)
		if err != nil {
			return nil, err
		}

		router := handler.(chi.Router)
		routetest.AssertMapped(t, router, pathBase)
		return router, nil
	})
}

// Test_ComponentAllowListRouterContract checks the internal component allow list
// against the live Azure router, so the two cannot drift: admitted credential
// reads must select the local credential routes, and other credential spellings
// must be denied before they reach the proxy or any other handler.
func Test_ComponentAllowListRouterContract(t *testing.T) {
	const (
		plane           = "/planes/azure/azurecloud"
		credentialRoute = pathBase + "/planes/azure/{planeName}/providers/System.Azure/credentials/{credentialName}"
		proxyRoute      = pathBase + "/planes/azure/{planeName}/*"
		canonical       = plane + "/providers/System.Azure/credentials/default"
		resource        = plane + "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/a"
	)
	ctrl := gomock.NewController(t)
	secretProvider := secretprovider.NewSecretProvider(secretprovider.SecretProviderOptions{})
	secretProvider.SetClient(secret.NewMockClient(ctrl))
	handler, err := NewModule(&ucp.Options{
		Config:           &ucp.Config{Server: hostoptions.ServerOptions{Host: "localhost", Port: 8080, PathBase: pathBase}},
		DatabaseProvider: databaseprovider.FromMemory(),
		SecretProvider:   secretProvider,
		StatusManager:    statusmanager.NewMockStatusManager(ctrl),
	}).Initialize(t.Context())
	require.NoError(t, err)
	router := handler.(chi.Router)

	for _, tc := range []struct {
		name      string
		component string
		method    string
		path      string
		route     string
		allowed   bool
	}{
		{"engine canonical credential get", "bicep-de", http.MethodGet, canonical, credentialRoute, true},
		{"engine credential collection get", "bicep-de", http.MethodGet, plane + "/providers/System.Azure/credentials", pathBase + "/planes/azure/{planeName}/providers/System.Azure/credentials", true},
		{"engine credential put", "bicep-de", http.MethodPut, canonical, credentialRoute, false},
		{"engine encoded credential", "bicep-de", http.MethodGet, plane + "/providers/System%2EAzure/credentials/default", proxyRoute, false},
		{"engine mixed-case providers", "bicep-de", http.MethodGet, plane + "/Providers/System.Azure/credentials/default", proxyRoute, false},
		{"engine lower-case namespace", "bicep-de", http.MethodGet, plane + "/providers/system.azure/credentials/default", proxyRoute, false},
		// The credential subrouter owns this prefix, so the router matches nothing.
		{"engine extra suffix", "bicep-de", http.MethodGet, canonical + "/extra", "", false},
		{"engine proxy resource", "bicep-de", http.MethodPut, resource, proxyRoute, true},
		{"rp canonical credential get", "applications-rp", http.MethodGet, canonical, credentialRoute, true},
		{"rp proxy resource", "applications-rp", http.MethodGet, resource, proxyRoute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, pathBase+tc.path, nil)
			req = req.WithContext(authz.WithIdentity(req.Context(), authz.Identity{Component: tc.component, Namespace: "radius-system"}))

			// chi routes on the escaped path.
			rctx := chi.NewRouteContext()
			matched := router.Match(rctx, tc.method, req.URL.EscapedPath())
			require.Equal(t, tc.route != "", matched)
			if matched {
				require.Equal(t, tc.route, strings.ReplaceAll(rctx.RoutePattern(), "/*/", "/"))
			}

			reached := false
			rec := httptest.NewRecorder()
			authorization.ComponentAllowList(authz.ModeEnforce, pathBase, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				reached = true
				w.WriteHeader(http.StatusNoContent)
			})).ServeHTTP(rec, req)
			require.Equal(t, tc.allowed, reached, rec.Body.String())
			if !tc.allowed {
				require.Equal(t, http.StatusForbidden, rec.Code)
			}
		})
	}
}

// TestAzureExecutionProxyAdmissionForwardsTrailers covers the admission boundary in every
// authorization mode. A trailer's values only exist once the request body reaches EOF, which is
// long after this middleware runs, and Request.Clone deep-copies Trailer, so the clone that
// reaches the planes controller has to point back at the map the server fills in.
//
// Not parallel: the planes proxy sends through http.DefaultTransport, and httptest.Server.Close
// closes that transport's idle connections. For a response with no body the transport pools the
// connection just before handing the response back, so another test's Close can drop a request
// that is still in flight and the proxy answers 502.
func TestAzureExecutionProxyAdmissionForwardsTrailers(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			require.Equal(t, "v1", admissionTrailer(t, mode),
				"%s must forward the trailer value the client sent after its body", mode)
		})
	}
}

// admissionTrailer streams a chunked PUT through the real admission middleware and the real
// planes proxy controller, and returns the trailer value the downstream plane received.
func admissionTrailer(t *testing.T, mode authz.Mode) string {
	t.Helper()
	const planeID = "/planes/azure/azurecloud"
	const resourcePath = planeID + "/subscriptions/sub/resourceGroups/dev/providers/Microsoft.Storage/storageAccounts/account"

	received := make(chan string, 1)
	plane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A trailer's values exist only after the body reaches EOF.
		_, _ = io.Copy(io.Discard, r.Body)
		received <- r.Trailer.Get("X-Safe")
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(plane.Close)

	db := inmemory.NewClient()
	require.NoError(t, db.Save(t.Context(), &database.Object{
		Metadata: database.Metadata{ID: planeID},
		Data: &datamodel.AzurePlane{
			BaseResource: v1.BaseResource{ID: planeID, Type: datamodel.AzurePlaneResourceType},
			Properties:   datamodel.AzurePlaneProperties{URL: plane.URL},
		},
	}))

	proxyController, err := planes_ctrl.NewProxyController(controller.Options{DatabaseClient: db, PathBase: pathBase})
	require.NoError(t, err)

	options := &ucp.Options{Config: &ucp.Config{
		Server:        hostoptions.ServerOptions{PathBase: pathBase},
		Authorization: authz.Options{Mode: mode, Namespace: "radius-system"},
	}}
	handler := executionProxyAdmission(options)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// servicecontext.ARMRequestCtx builds the ARM context on the request's own context, so
		// anything the admission middleware put there is still reachable here.
		armctx, err := v1.FromARMRequest(r, pathBase, "West US")
		require.NoError(t, err)
		ctx := v1.WithARMRequestContext(r.Context(), armctx)
		_, err = proxyController.Run(ctx, w, r.WithContext(ctx))
		require.NoError(t, err)
	}))
	ucpServer := httptest.NewServer(handler)
	t.Cleanup(ucpServer.Close)

	// A real connection, so the body is streamed and the trailer arrives after it, as a client
	// sends it, rather than being set up front the way httptest.NewRequest does.
	trailer := http.Header{"X-Safe": nil}
	pipeReader, pipeWriter := io.Pipe()
	target := ucpServer.URL + pathBase + resourcePath + "?api-version=2023-10-01-preview"
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, target, pipeReader)
	require.NoError(t, err)
	req.Trailer = trailer

	go func() {
		_, _ = pipeWriter.Write([]byte("body"))
		trailer.Set("X-Safe", "v1")
		_ = pipeWriter.Close()
	}()

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	return <-received
}
