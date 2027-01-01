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

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/components/database"
	corerpdm "github.com/radius-project/radius/pkg/corerp/datamodel"
	extprocessor "github.com/radius-project/radius/pkg/corerp/processors/extenders"
	"github.com/radius-project/radius/pkg/portableresources/processors"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/recipes/configloader"
	"github.com/radius-project/radius/pkg/recipes/engine"
	"github.com/radius-project/radius/pkg/resourceutil"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

var outputResourceResourceID = "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.DocumentDB/databaseAccounts/mongoDatabases"
var outputResource = rpv1.OutputResource{
	ID:            resources.MustParse(outputResourceResourceID),
	RadiusManaged: new(true),
}

func TestDeleteResourceRun_20231001Preview(t *testing.T) {
	resourceID := "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/radius-test-rg/providers/Applications.Datastores/mongoDatabases/mongo0"
	setupTest := func() (func(tb testing.TB), *database.MockClient, *ctrl.Request, *engine.MockEngine, *configloader.MockConfigurationLoader) {
		mctrl := gomock.NewController(t)
		msc := database.NewMockClient(mctrl)
		eng := engine.NewMockEngine(mctrl)
		cfg := configloader.NewMockConfigurationLoader(mctrl)

		req := &ctrl.Request{
			OperationID:      uuid.New(),
			OperationType:    "APPLICATIONS.DATASTORES/MONGODATABASES|DELETE",
			ResourceID:       resourceID,
			CorrelationID:    uuid.New().String(),
			OperationTimeout: &ctrl.DefaultAsyncOperationTimeout,
		}

		return func(tb testing.TB) {
			mctrl.Finish()
		}, msc, req, eng, cfg
	}

	t.Parallel()

	deleteCases := []struct {
		desc      string
		getErr    error
		engDelErr error
		scDelErr  error
	}{
		{"delete-existing-resource", nil, nil, nil},
		{"delete-non-existing-resource", &database.ErrNotFound{ID: resourceID}, nil, nil},
		{"delete-resource-engine-delete-error", nil, errors.New("engine delete error"), nil},
		{"delete-resource-delete-from-db-error", nil, nil, errors.New("delete from db error")},
	}

	for _, tt := range deleteCases {
		t.Run(tt.desc, func(t *testing.T) {
			teardownTest, msc, req, eng, configLoader := setupTest()
			defer teardownTest(t)

			status := rpv1.ResourceStatus{
				OutputResources: []rpv1.OutputResource{
					outputResource,
				},
			}
			sb, err := json.Marshal(&status)
			require.NoError(t, err)

			sm := map[string]any{}
			err = json.Unmarshal(sb, &sm)
			require.NoError(t, err)

			data := map[string]any{
				"name":     "tr",
				"type":     "Applications.Test/testResources",
				"id":       TestResourceID,
				"location": v1.LocationGlobal,
				"properties": map[string]any{
					"application":       TestApplicationID,
					"environment":       TestEnvironmentID,
					"provisioningState": "Accepted",
					"status":            sm,
				},
			}

			testResource := &TestResource{
				Properties: TestResourceProperties{
					BasicResourceProperties: rpv1.BasicResourceProperties{
						Application: TestApplicationID,
						Environment: TestEnvironmentID,
						Status:      status,
					},
				},
			}
			properties, err := resourceutil.GetPropertiesFromResource(testResource)
			require.NoError(t, err)

			recipeData := recipes.ResourceMetadata{
				Name:          "",
				EnvironmentID: TestEnvironmentID,
				ApplicationID: TestApplicationID,
				Parameters:    nil,
				ResourceID:    TestResourceID,
				Properties:    properties,
			}

			msc.EXPECT().
				Get(gomock.Any(), gomock.Any()).
				Return(&database.Object{Metadata: database.Metadata{ETag: "incarnation-etag"}, Data: data}, tt.getErr).
				Times(1)

			if tt.getErr == nil {
				eng.EXPECT().
					Delete(gomock.Any(), engine.DeleteOptions{
						Recipe:          recipeData,
						OutputResources: status.OutputResources,
					}).
					Return(tt.engDelErr).
					Times(1)
				if tt.engDelErr == nil {
					configLoader.EXPECT().
						LoadConfiguration(gomock.Any(), gomock.Any()).
						Return(
							&recipes.Configuration{
								Runtime: recipes.RuntimeConfiguration{
									Kubernetes: &recipes.KubernetesRuntime{
										Namespace:            "test-namespace",
										EnvironmentNamespace: "test-env-namespace",
									},
								},
							},
							nil,
						).
						Times(1)

					msc.EXPECT().
						Delete(gomock.Any(), gomock.Any(), gomock.Any()).
						DoAndReturn(func(_ context.Context, _ string, opts ...database.DeleteOptions) error {
							require.Equal(t, "incarnation-etag", database.NewDeleteConfig(opts...).ETag)
							return tt.scDelErr
						}).
						Times(1)
				}
			}
			opts := ctrl.Options{
				DatabaseClient: msc,
			}

			ctrl, err := NewDeleteResource(opts, successProcessorReference, eng, configLoader)
			require.NoError(t, err)

			_, err = ctrl.Run(t.Context(), req)

			if tt.getErr != nil || tt.engDelErr != nil || tt.scDelErr != nil {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// A Bicep recipe can create a Radius resource whose application isn't a resource ID. Its create fails, and since the
// recipe's cleanup inventory is kept, deleting the recipe's resource deletes it too. That delete must succeed.
func TestDeleteResource_Run_InvalidApplicationID(t *testing.T) {
	const invalidApplicationID = "not an id, just deal with it"
	const failedExtenderID = "/planes/radius/local/resourceGroups/radius-test-rg/providers/Applications.Core/extenders/tr-failure"

	for name, application := range map[string]string{
		"manually provisioned extender":                     invalidApplicationID,
		"manually provisioned extender with no application": "",
	} {
		t.Run(name, func(t *testing.T) {
			mctrl := gomock.NewController(t)
			db := database.NewMockClient(mctrl)
			db.EXPECT().Get(gomock.Any(), failedExtenderID).Return(&database.Object{Data: map[string]any{
				"id":       failedExtenderID,
				"name":     "tr-failure",
				"type":     corerpdm.ExtenderResourceType,
				"location": v1.LocationGlobal,
				"properties": map[string]any{
					"application":          application,
					"environment":          TestEnvironmentID,
					"resourceProvisioning": "manual",
					"provisioningState":    "Failed",
				},
			}}, nil)
			db.EXPECT().Delete(gomock.Any(), failedExtenderID, gomock.Any()).Return(nil)

			remove, err := NewDeleteResource(ctrl.Options{DatabaseClient: db},
				processors.ResourceProcessor[*corerpdm.Extender, corerpdm.Extender](&extprocessor.Processor{}),
				engine.NewMockEngine(mctrl), newEnvironmentOnlyLoader(t))
			require.NoError(t, err)

			result, err := remove.Run(t.Context(), &ctrl.Request{ResourceID: failedExtenderID})
			require.NoError(t, err)
			require.Equal(t, v1.ProvisioningStateSucceeded, result.ProvisioningState())
		})
	}

	t.Run("recipe engine gets the stored application ID", func(t *testing.T) {
		mctrl := gomock.NewController(t)
		db := database.NewMockClient(mctrl)
		db.EXPECT().Get(gomock.Any(), TestResourceID).Return(&database.Object{Data: map[string]any{
			"id":       TestResourceID,
			"name":     "tr",
			"type":     TestResourceType,
			"location": v1.LocationGlobal,
			"properties": map[string]any{
				"application": invalidApplicationID,
				"environment": TestEnvironmentID,
				"recipe":      map[string]any{"name": "default"},
			},
		}}, nil)
		db.EXPECT().Delete(gomock.Any(), TestResourceID, gomock.Any()).Return(nil)
		eng := engine.NewMockEngine(mctrl)
		eng.EXPECT().Delete(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, opts engine.DeleteOptions) error {
			// Terraform recipe state is keyed by the application name, so the engine must see the stored ID.
			require.Equal(t, invalidApplicationID, opts.Recipe.ApplicationID)
			return nil
		})
		processor := &runtimeRecordingProcessor{}

		remove, err := NewDeleteResource(ctrl.Options{DatabaseClient: db},
			processors.ResourceProcessor[*TestResource, TestResource](processor), eng, newEnvironmentOnlyLoader(t))
		require.NoError(t, err)

		result, err := remove.Run(t.Context(), &ctrl.Request{ResourceID: TestResourceID})
		require.NoError(t, err)
		require.Equal(t, v1.ProvisioningStateSucceeded, result.ProvisioningState())
		require.Equal(t, []string{"test-env-namespace"}, processor.namespaces)
	})

	t.Run("recipe engine gets the stored resource ID for a lowercase request", func(t *testing.T) {
		// A controller source deletes its inventoried outputs by their lowercase IDs, but the environment
		// registers recipes by the resource type's own casing.
		lower := strings.ToLower(TestResourceID)
		mctrl := gomock.NewController(t)
		db := database.NewMockClient(mctrl)
		db.EXPECT().Get(gomock.Any(), lower).Return(&database.Object{Data: map[string]any{
			"id":       TestResourceID,
			"name":     "tr",
			"type":     TestResourceType,
			"location": v1.LocationGlobal,
			"properties": map[string]any{
				"application": TestApplicationID,
				"environment": TestEnvironmentID,
				"recipe":      map[string]any{"name": "default"},
			},
		}}, nil)
		db.EXPECT().Delete(gomock.Any(), lower, gomock.Any()).Return(nil)
		eng := engine.NewMockEngine(mctrl)
		eng.EXPECT().Delete(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, opts engine.DeleteOptions) error {
			require.Equal(t, TestResourceID, opts.Recipe.ResourceID)
			return nil
		})

		remove, err := NewDeleteResource(ctrl.Options{DatabaseClient: db},
			processors.ResourceProcessor[*TestResource, TestResource](&runtimeRecordingProcessor{}), eng,
			newUCPLoader(t, map[string]ucpResponse{TestEnvironmentID: testEnvironmentResponse, TestApplicationID: testApplicationResponse}))
		require.NoError(t, err)

		result, err := remove.Run(t.Context(), &ctrl.Request{ResourceID: lower})
		require.NoError(t, err)
		require.Equal(t, v1.ProvisioningStateSucceeded, result.ProvisioningState())
	})
}

// newEnvironmentOnlyLoader returns the real configuration loader backed by a UCP server that serves only the
// TestEnvironmentID environment. Any other request, such as fetching an application, fails the test.
func newEnvironmentOnlyLoader(t *testing.T) configloader.ConfigurationLoader {
	t.Helper()
	return newUCPLoader(t, map[string]ucpResponse{TestEnvironmentID: testEnvironmentResponse})
}

// ucpResponse is the status and JSON body the fake UCP server returns for a GET of one resource.
type ucpResponse struct {
	status int
	body   any
}

var testEnvironmentResponse = ucpResponse{status: http.StatusOK, body: map[string]any{
	"id":       TestEnvironmentID,
	"name":     "test-env",
	"type":     "Applications.Core/environments",
	"location": v1.LocationGlobal,
	"properties": map[string]any{
		"compute": map[string]any{"kind": "kubernetes", "namespace": "test-env-namespace"},
	},
}}

var testApplicationResponse = ucpResponse{status: http.StatusOK, body: map[string]any{
	"id":       TestApplicationID,
	"name":     "test-app",
	"type":     "Applications.Core/applications",
	"location": v1.LocationGlobal,
	"properties": map[string]any{
		"environment": TestEnvironmentID,
		"status": map[string]any{
			"compute": map[string]any{"kind": "kubernetes", "namespace": "test-app-namespace"},
		},
	},
}}

func notFoundResponse(id string) ucpResponse {
	return ucpResponse{status: http.StatusNotFound, body: map[string]any{
		"error": map[string]any{"code": v1.CodeNotFound, "message": fmt.Sprintf("the resource with id '%s' was not found", id)},
	}}
}

// newUCPLoader returns the real configuration loader backed by a UCP server that answers a GET of each resource ID in
// responses. Any other request fails the test.
func newUCPLoader(t *testing.T, responses map[string]ucpResponse) configloader.ConfigurationLoader {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response, ok := responses[r.URL.Path]
		if r.Method != http.MethodGet || !ok {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(response.status)
		_ = json.NewEncoder(w).Encode(response.body)
	}))
	t.Cleanup(server.Close)

	return configloader.NewEnvironmentLoader(&arm.ClientOptions{
		Transport: server.Client(),
		Cloud: cloud.Configuration{
			Services: map[cloud.ServiceName]cloud.ServiceConfiguration{
				cloud.ResourceManager: {Endpoint: server.URL, Audience: "https://management.core.windows.net"},
			},
		},
		InsecureAllowCredentialWithHTTP: true,
	})
}

// The fallback for a malformed application ID must not change the paths that load configuration as before: a valid
// application still selects its own namespace, and a failed lookup stops the delete before the processor runs and
// before the resource is removed from the database.
// A resource whose deployment failed before its recipe ran still has its encrypted value.
func TestDeleteResource_Run_EncryptedValueIsNotPassedToRecipe(t *testing.T) {
	mctrl := gomock.NewController(t)
	db := database.NewMockClient(mctrl)
	eng := engine.NewMockEngine(mctrl)
	cfg := configloader.NewMockConfigurationLoader(mctrl)
	resource := &TestResource{ID: TestResourceID, Type: TestResourceType}
	resource.Properties.Environment = TestEnvironmentID
	encrypted := map[string]any{"version": float64(1), "encrypted": "Y2lwaGVydGV4dA==", "nonce": "MTIzNDU2Nzg5MDEy", "ad": "aGFzaA=="}
	resource.Properties.Credentials = map[string]any{"username": "admin", "password": encrypted}
	resource.Properties.Recipe.Parameters = map[string]any{"size": "small", "login": map[string]any{"token": encrypted}}
	db.EXPECT().Get(gomock.Any(), TestResourceID).Return(&database.Object{Data: resource, ETag: "etag"}, nil)
	db.EXPECT().Delete(gomock.Any(), TestResourceID, gomock.Any()).Return(nil)
	cfg.EXPECT().LoadConfiguration(gomock.Any(), gomock.Any()).Return(&recipes.Configuration{}, nil)
	eng.EXPECT().Delete(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, opts engine.DeleteOptions) error {
		require.Equal(t, map[string]any{"username": "admin", "password": nil}, opts.Recipe.Properties["credentials"])
		require.Equal(t, map[string]any{"size": "small", "login": map[string]any{"token": nil}}, opts.Recipe.Parameters)
		// The resource can be saved again during the delete, so it keeps its values.
		require.Equal(t, map[string]any{"token": encrypted}, resource.Properties.Recipe.Parameters["login"])
		return nil
	})

	controller, err := NewDeleteResource(ctrl.Options{DatabaseClient: db}, successProcessorReference, eng, cfg)
	require.NoError(t, err)
	result, err := controller.Run(t.Context(), &ctrl.Request{ResourceID: TestResourceID})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)
}

func TestDeleteResource_Run_RuntimeConfiguration(t *testing.T) {
	for _, tt := range []struct {
		name          string
		application   string
		environment   string
		responses     map[string]ucpResponse
		wantNamespace string
	}{
		{
			name:          "valid application selects its own namespace",
			application:   TestApplicationID,
			environment:   TestEnvironmentID,
			responses:     map[string]ucpResponse{TestEnvironmentID: testEnvironmentResponse, TestApplicationID: testApplicationResponse},
			wantNamespace: "test-app-namespace",
		},
		{
			name:        "environment lookup fails",
			application: TestApplicationID,
			environment: TestEnvironmentID,
			responses:   map[string]ucpResponse{TestEnvironmentID: notFoundResponse(TestEnvironmentID)},
		},
		{
			name:        "valid application ID whose lookup fails",
			application: TestApplicationID,
			environment: TestEnvironmentID,
			responses:   map[string]ucpResponse{TestEnvironmentID: testEnvironmentResponse, TestApplicationID: notFoundResponse(TestApplicationID)},
		},
		{
			name:        "valid application with no environment",
			application: TestApplicationID,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mctrl := gomock.NewController(t)
			db := database.NewMockClient(mctrl)
			db.EXPECT().Get(gomock.Any(), TestResourceID).Return(&database.Object{Data: map[string]any{
				"id":       TestResourceID,
				"name":     "tr",
				"type":     TestResourceType,
				"location": v1.LocationGlobal,
				"properties": map[string]any{
					"application": tt.application,
					"environment": tt.environment,
					"recipe":      map[string]any{"name": "default"},
				},
			}}, nil)
			eng := engine.NewMockEngine(mctrl)
			eng.EXPECT().Delete(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, opts engine.DeleteOptions) error {
				require.Equal(t, tt.application, opts.Recipe.ApplicationID)
				return nil
			})
			if tt.wantNamespace != "" {
				db.EXPECT().Delete(gomock.Any(), TestResourceID, gomock.Any()).Return(nil)
			}
			processor := &runtimeRecordingProcessor{}

			remove, err := NewDeleteResource(ctrl.Options{DatabaseClient: db},
				processors.ResourceProcessor[*TestResource, TestResource](processor), eng, newUCPLoader(t, tt.responses))
			require.NoError(t, err)

			_, err = remove.Run(t.Context(), &ctrl.Request{ResourceID: TestResourceID})
			if tt.wantNamespace == "" {
				require.Error(t, err)
				require.Empty(t, processor.namespaces)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{tt.wantNamespace}, processor.namespaces)
		})
	}
}

// runtimeRecordingProcessor records the Kubernetes namespace of each Delete call.
type runtimeRecordingProcessor struct {
	SuccessProcessor
	namespaces []string
}

func (p *runtimeRecordingProcessor) Delete(_ context.Context, _ *TestResource, options processors.Options) error {
	p.namespaces = append(p.namespaces, options.RuntimeConfiguration.Kubernetes.Namespace)
	return nil
}
