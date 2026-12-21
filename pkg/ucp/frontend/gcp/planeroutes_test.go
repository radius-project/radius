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

package gcp

import (
	"context"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/mock/gomock"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/armrpc/hostoptions"
	"github.com/radius-project/radius/pkg/armrpc/rpctest"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/secret"
	"github.com/radius-project/radius/pkg/components/secret/secretprovider"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/authorization/routetest"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
)

const planeTestPathBase = "/some-path-base"

func Test_PlaneRoutes(t *testing.T) {
	tests := []rpctest.HandlerTestSpec{
		{
			OperationType: v1.OperationType{Type: datamodel.GCPPlaneResourceType, Method: v1.OperationList},
			Method:        http.MethodGet,
			Path:          "/planes/gcp",
		}, {
			OperationType: v1.OperationType{Type: datamodel.GCPPlaneResourceType, Method: v1.OperationGet},
			Method:        http.MethodGet,
			Path:          "/planes/gcp/someName",
		}, {
			OperationType: v1.OperationType{Type: datamodel.GCPPlaneResourceType, Method: v1.OperationPut},
			Method:        http.MethodPut,
			Path:          "/planes/gcp/someName",
		}, {
			OperationType: v1.OperationType{Type: datamodel.GCPPlaneResourceType, Method: v1.OperationDelete},
			Method:        http.MethodDelete,
			Path:          "/planes/gcp/someName",
		}, {
			OperationType: v1.OperationType{Type: v20231001preview.GCPCredentialType, Method: v1.OperationList},
			Method:        http.MethodGet,
			Path:          "/planes/gcp/gcp/providers/System.GCP/credentials",
		}, {
			OperationType: v1.OperationType{Type: v20231001preview.GCPCredentialType, Method: v1.OperationGet},
			Method:        http.MethodGet,
			Path:          "/planes/gcp/gcp/providers/System.GCP/credentials/default",
		}, {
			OperationType: v1.OperationType{Type: v20231001preview.GCPCredentialType, Method: v1.OperationPut},
			Method:        http.MethodPut,
			Path:          "/planes/gcp/gcp/providers/System.GCP/credentials/default",
		}, {
			OperationType: v1.OperationType{Type: v20231001preview.GCPCredentialType, Method: v1.OperationDelete},
			Method:        http.MethodDelete,
			Path:          "/planes/gcp/gcp/providers/System.GCP/credentials/default",
		},
	}

	options := newPlaneTestOptions(t)

	rpctest.AssertRouters(t, tests, planeTestPathBase, "", func(ctx context.Context) (chi.Router, error) {
		handler, err := NewModule(options).Initialize(ctx)
		if err != nil {
			return nil, err
		}

		router := handler.(chi.Router)
		routetest.AssertMapped(t, router, planeTestPathBase)
		return router, nil
	})
}

func newPlaneTestOptions(t *testing.T) *ucp.Options {
	t.Helper()
	ctrl := gomock.NewController(t)

	secretProvider := secretprovider.NewSecretProvider(secretprovider.SecretProviderOptions{})
	secretProvider.SetClient(secret.NewMockClient(ctrl))

	return &ucp.Options{
		Config: &ucp.Config{
			Server: hostoptions.ServerOptions{
				Host:     "localhost",
				Port:     8080,
				PathBase: planeTestPathBase,
			},
		},
		DatabaseProvider: databaseprovider.FromMemory(),
		SecretProvider:   secretProvider,
		StatusManager:    statusmanager.NewMockStatusManager(ctrl),
	}
}
