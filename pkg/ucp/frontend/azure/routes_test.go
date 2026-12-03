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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/armrpc/hostoptions"
	"github.com/radius-project/radius/pkg/armrpc/rpctest"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/secret"
	"github.com/radius-project/radius/pkg/components/secret/secretprovider"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/authorization/routetest"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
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
		collectionRoute = pathBase + "/planes/azure/{planeName}/providers/System.Azure/credentials"
		proxyRoute      = pathBase + "/planes/azure/{planeName}/*"
		canonical       = plane + "/providers/System.Azure/credentials/default"
		resource        = plane + "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/a"
	)
	router := newAzureRouter(t)
	for _, tc := range []struct {
		name      string
		component string
		method    string
		path      string
		route     string
		allowed   bool
	}{
		{"engine canonical credential get", "bicep-de", http.MethodGet, canonical, credentialRoute, true},
		{"engine credential collection get", "bicep-de", http.MethodGet, plane + "/providers/System.Azure/credentials", collectionRoute, true},
		{"engine credential put", "bicep-de", http.MethodPut, canonical, credentialRoute, false},
		{"engine encoded credential", "bicep-de", http.MethodGet, plane + "/providers/System%2EAzure/credentials/default", proxyRoute, false},
		{"engine mixed-case providers", "bicep-de", http.MethodGet, plane + "/Providers/System.Azure/credentials/default", proxyRoute, false},
		{"engine lower-case namespace", "bicep-de", http.MethodGet, plane + "/providers/system.azure/credentials/default", proxyRoute, false},
		// The credential subrouter owns this prefix, so the router matches nothing.
		{"engine extra suffix", "bicep-de", http.MethodGet, canonical + "/extra", "", false},
		{"engine proxy resource", "bicep-de", http.MethodPut, resource, proxyRoute, true},
		{"rp canonical credential get", "applications-rp", http.MethodGet, canonical, credentialRoute, true},
		{"rp encoded credential", "applications-rp", http.MethodGet, plane + "/providers/System%2EAzure/credentials/default", proxyRoute, false},
		{"rp mixed-case providers", "dynamic-rp", http.MethodGet, plane + "/Providers/System.Azure/credentials/default", proxyRoute, false},
		{"rp extra suffix", "dynamic-rp", http.MethodGet, canonical + "/extra", "", false},
		{"rp proxy resource", "applications-rp", http.MethodGet, resource, proxyRoute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, pathBase+tc.path, nil)
			req = req.WithContext(authz.WithIdentity(req.Context(), authz.Identity{Component: tc.component, Namespace: "radius-system"}))

			// chi routes on RawPath when the request has one, otherwise Path.
			routePath := req.URL.RawPath
			if routePath == "" {
				routePath = req.URL.Path
			}
			rctx := chi.NewRouteContext()
			matched := router.Match(rctx, tc.method, routePath)
			require.Equal(t, tc.route != "", matched, "router match for %s", routePath)
			if matched {
				require.Equal(t, tc.route, strings.ReplaceAll(rctx.RoutePattern(), "/*/", "/"))
			}

			reached := false
			rec := httptest.NewRecorder()
			authorization.ComponentAllowList(authz.ModeEnforce, pathBase)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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

func newAzureRouter(t *testing.T) chi.Router {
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
	return handler.(chi.Router)
}
