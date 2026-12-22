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

package radius

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/hostoptions"
	"github.com/radius-project/radius/pkg/armrpc/rpctest"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/secret"
	"github.com/radius-project/radius/pkg/components/secret/secretprovider"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/authorization/routetest"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

const pathBase = "/some-path-base"

func Test_Routes(t *testing.T) {
	tests := []rpctest.HandlerTestSpec{
		// Radius plane
		{
			OperationType: v1.OperationType{Type: datamodel.RadiusPlaneResourceType, Method: v1.OperationList},
			Method:        http.MethodGet,
			Path:          "/planes/radius",
		},
		{
			OperationType: v1.OperationType{Type: datamodel.RadiusPlaneResourceType, Method: v1.OperationGet},
			Method:        http.MethodGet,
			Path:          "/planes/radius/someName",
		},
		{
			OperationType: v1.OperationType{Type: datamodel.RadiusPlaneResourceType, Method: v1.OperationPut},
			Method:        http.MethodPut,
			Path:          "/planes/radius/someName",
		},
		{
			OperationType: v1.OperationType{Type: datamodel.RadiusPlaneResourceType, Method: v1.OperationDelete},
			Method:        http.MethodDelete,
			Path:          "/planes/radius/someName",
		},

		// Resource types
		{
			OperationType: v1.OperationType{Type: datamodel.ResourceProviderResourceType, Method: v1.OperationList},
			Method:        http.MethodGet,
			Path:          "/planes/radius/someName/providers/System.Resources/resourceproviders",
		},
		{
			OperationType: v1.OperationType{Type: datamodel.ResourceProviderResourceType, Method: v1.OperationGet},
			Method:        http.MethodGet,
			Path:          "/planes/radius/someName/providers/System.Resources/resourceproviders/Applications.Test",
		},
		{
			OperationType: v1.OperationType{Type: datamodel.ResourceProviderResourceType, Method: v1.OperationPut},
			Method:        http.MethodPut,
			Path:          "/planes/radius/someName/providers/System.Resources/resourceproviders/Applications.Test",
		},
		{
			OperationType: v1.OperationType{Type: datamodel.ResourceProviderResourceType, Method: v1.OperationDelete},
			Method:        http.MethodDelete,
			Path:          "/planes/radius/someName/providers/System.Resources/resourceproviders/Applications.Test",
		},
		{
			OperationType: v1.OperationType{Type: datamodel.LocationResourceType, Method: v1.OperationList},
			Method:        http.MethodGet,
			Path:          "/planes/radius/someName/providers/System.Resources/resourceproviders/Applications.Test/locations",
		},
		{
			OperationType: v1.OperationType{Type: datamodel.LocationResourceType, Method: v1.OperationGet},
			Method:        http.MethodGet,
			Path:          "/planes/radius/someName/providers/System.Resources/resourceproviders/Applications.Test/locations/east",
		},
		{
			OperationType: v1.OperationType{Type: datamodel.LocationResourceType, Method: v1.OperationPut},
			Method:        http.MethodPut,
			Path:          "/planes/radius/someName/providers/System.Resources/resourceproviders/Applications.Test/locations/east",
		},
		{
			OperationType: v1.OperationType{Type: datamodel.LocationResourceType, Method: v1.OperationDelete},
			Method:        http.MethodDelete,
			Path:          "/planes/radius/someName/providers/System.Resources/resourceproviders/Applications.Test/locations/east",
		},
		{
			OperationType: v1.OperationType{Type: datamodel.ResourceTypeResourceType, Method: v1.OperationList},
			Method:        http.MethodGet,
			Path:          "/planes/radius/someName/providers/System.Resources/resourceproviders/Applications.Test/resourcetypes",
		},
		{
			OperationType: v1.OperationType{Type: datamodel.ResourceTypeResourceType, Method: v1.OperationGet},
			Method:        http.MethodGet,
			Path:          "/planes/radius/someName/providers/System.Resources/resourceproviders/Applications.Test/resourcetypes/testResources",
		},
		{
			OperationType: v1.OperationType{Type: datamodel.ResourceTypeResourceType, Method: v1.OperationPut},
			Method:        http.MethodPut,
			Path:          "/planes/radius/someName/providers/System.Resources/resourceproviders/Applications.Test/resourcetypes/testResources",
		},
		{
			OperationType: v1.OperationType{Type: datamodel.ResourceTypeResourceType, Method: v1.OperationDelete},
			Method:        http.MethodDelete,
			Path:          "/planes/radius/someName/providers/System.Resources/resourceproviders/Applications.Test/resourcetypes/testResources",
		},
		{
			OperationType: v1.OperationType{Type: datamodel.APIVersionResourceType, Method: v1.OperationList},
			Method:        http.MethodGet,
			Path:          "/planes/radius/someName/providers/System.Resources/resourceproviders/Applications.Test/resourcetypes/testResources/apiversions",
		},
		{
			OperationType: v1.OperationType{Type: datamodel.APIVersionResourceType, Method: v1.OperationGet},
			Method:        http.MethodGet,
			Path:          "/planes/radius/someName/providers/System.Resources/resourceproviders/Applications.Test/resourcetypes/testResources/apiversions/2025-01-01",
		},
		{
			OperationType: v1.OperationType{Type: datamodel.APIVersionResourceType, Method: v1.OperationPut},
			Method:        http.MethodPut,
			Path:          "/planes/radius/someName/providers/System.Resources/resourceproviders/Applications.Test/resourcetypes/testResources/apiversions/2025-01-01",
		},
		{
			OperationType: v1.OperationType{Type: datamodel.APIVersionResourceType, Method: v1.OperationDelete},
			Method:        http.MethodDelete,
			Path:          "/planes/radius/someName/providers/System.Resources/resourceproviders/Applications.Test/resourcetypes/testResources/apiversions/2025-01-01",
		},

		// Resource groups
		{
			OperationType: v1.OperationType{Type: v20231001preview.ResourceGroupType, Method: v1.OperationList},
			Method:        http.MethodGet,
			Path:          "/planes/radius/local/resourcegroups",
		},
		{
			OperationType: v1.OperationType{Type: v20231001preview.ResourceGroupType, Method: v1.OperationGet},
			Method:        http.MethodGet,
			Path:          "/planes/radius/local/resourcegroups/test-rg",
		},
		{
			OperationType: v1.OperationType{Type: v20231001preview.ResourceGroupType, Method: v1.OperationPut},
			Method:        http.MethodPut,
			Path:          "/planes/radius/local/resourcegroups/test-rg",
		},
		{
			OperationType: v1.OperationType{Type: v20231001preview.ResourceGroupType, Method: v1.OperationDelete},
			Method:        http.MethodDelete,
			Path:          "/planes/radius/local/resourcegroups/test-rg",
		},
		{
			OperationType:               v1.OperationType{Type: OperationTypeUCPRadiusProxy, Method: v1.OperationProxy},
			Method:                      http.MethodGet,
			Path:                        "/planes/radius/local/providers/applications.core/applications/test-app",
			SkipOperationTypeValidation: true,
		},

		// Proxy
		{
			OperationType:               v1.OperationType{Type: OperationTypeUCPRadiusProxy, Method: v1.OperationProxy},
			Method:                      http.MethodGet,
			Path:                        "/planes/radius/local/resourcegroups/test-rg/providers/applications.core/applications/test-app",
			SkipOperationTypeValidation: true,
		}, {
			OperationType:               v1.OperationType{Type: OperationTypeUCPRadiusProxy, Method: v1.OperationProxy},
			Method:                      http.MethodPut,
			Path:                        "/planes/radius/local/resourcegroups/test-rg/providers/applications.core/applications/test-app",
			SkipOperationTypeValidation: true,
		},
	}

	ctrl := gomock.NewController(t)
	databaseProvider := databaseprovider.FromMemory()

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
		DatabaseProvider: databaseProvider,
		SecretProvider:   secretProvider,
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

func TestExecutionProxyOptions(t *testing.T) {
	for _, mode := range []authz.Mode{"", authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		options := &ucp.Options{Config: &ucp.Config{Authorization: authz.Options{Mode: mode, Namespace: "radius-system"}}}
		if mode == "" || mode == authz.ModeOff {
			require.Nil(t, executionProxyOptions(options), "off mode must not bind proxied requests")
			continue
		}

		require.Len(t, executionProxyOptions(options), 1, "mode %q without a runtime must still bind and fail closed", mode)
	}
}

func TestExecutionProxyOptionsFallbackRejectsUnanchoredSubmitter(t *testing.T) {
	options := &ucp.Options{Config: &ucp.Config{Authorization: authz.Options{Mode: authz.ModeEnforce, Namespace: "radius-system"}}}
	req := httptest.NewRequest(http.MethodPut, "/planes/radius/local/resourceGroups/dev/providers/Applications.Core/containers/web", nil)
	req = req.WithContext(authz.WithIdentity(t.Context(), authz.Identity{Component: "bicep-de", Namespace: "radius-system"}))
	out, response := ucp.ExecutionRuntimeOrFallback(options).BindProxyRequest(req, req.URL.EscapedPath())
	require.Nil(t, out)
	require.NotNil(t, response)
	rec := httptest.NewRecorder()
	require.NoError(t, response.Apply(req.Context(), rec, req))
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Contains(t, rec.Body.String(), "ExecutionRecordNotActive")
}
