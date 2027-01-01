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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"testing"

	"uuid"

	armpolicy "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm/policy"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/go-viper/mapstructure/v2"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	controllerfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/crypto/encryption"
	dynamicdm "github.com/radius-project/radius/pkg/dynamicrp/datamodel"
	"github.com/radius-project/radius/pkg/portableresources"
	"github.com/radius-project/radius/pkg/portableresources/datamodel"
	"github.com/radius-project/radius/pkg/portableresources/processors"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/recipes/configloader"
	"github.com/radius-project/radius/pkg/recipes/controllerconfig"
	"github.com/radius-project/radius/pkg/recipes/engine"
	recipeutil "github.com/radius-project/radius/pkg/recipes/util"
	"github.com/radius-project/radius/pkg/resourceutil"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview/fake"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

const (
	TestResourceType  = "Applications.Test/testResources"
	TestEnvironmentID = "/planes/radius/local/resourceGroups/radius-test-rg/providers/Applications.Core/environments/test-env"
	TestApplicationID = "/planes/radius/local/resourceGroups/radius-test-rg/providers/Applications.Core/applications/test-app"
	TestResourceID    = "/planes/radius/local/resourceGroups/radius-test-rg/providers/Applications.Test/testResources/tr"
)

type TestResource struct {
	v1.BaseResource

	// ResourceMetadata represents internal DataModel properties common to all portable resource types.
	datamodel.PortableResourceMetadata

	// Properties is the properties of the resource.
	Properties TestResourceProperties `json:"properties"`
}

// ApplyDeploymentOutput updates the status of the TestResource instance with the DeploymentOutput values.
func (r *TestResource) ApplyDeploymentOutput(do rpv1.DeploymentOutput) error {
	r.Properties.Status.OutputResources = do.DeployedOutputResources
	r.ComputedValues = do.ComputedValues
	r.SecretValues = do.SecretValues
	return nil
}

// OutputResources returns the OutputResources from the Status field of the Properties field of the TestResource instance.
func (r *TestResource) OutputResources() []rpv1.OutputResource {
	return r.Properties.Status.OutputResources
}

// ResourceMetadata returns an adapter that provides standardized access to BasicResourceProperties of the TestResource instance.
func (r *TestResource) ResourceMetadata() rpv1.BasicResourcePropertiesAdapter {
	return &r.Properties.BasicResourceProperties
}

// Recipe returns a pointer to the ResourceRecipe stored in the Properties field of the TestResource struct.
func (t *TestResource) GetRecipe() *portableresources.ResourceRecipe {
	return &t.Properties.Recipe
}

// SetRecipe allows updating the recipe in the resource.
func (t *TestResource) SetRecipe(r *portableresources.ResourceRecipe) {
	t.Properties.Recipe = *r
}

type TestResourceProperties struct {
	rpv1.BasicResourceProperties
	IsProcessed bool                             `json:"isProcessed"`
	Recipe      portableresources.ResourceRecipe `json:"recipe"`
	Secret      any                              `json:"secret,omitempty"`
	Credentials map[string]any                   `json:"credentials,omitempty"`
}

type SuccessProcessor struct {
}

// Process sets a computed value and adds an output resource to the TestResource object, and returns no error.
func (p *SuccessProcessor) Process(ctx context.Context, data *TestResource, options processors.Options) error {
	// Simulate setting a computed value and adding an output resource.
	data.Properties.IsProcessed = true
	data.Properties.Status.OutputResources = []rpv1.OutputResource{
		newOutputResource,
	}
	return nil
}

// Delete returns no error.
func (p *SuccessProcessor) Delete(ctx context.Context, data *TestResource, options processors.Options) error {
	return nil
}

var successProcessorReference = processors.ResourceProcessor[*TestResource, TestResource](&SuccessProcessor{})

type ErrorProcessor struct {
}

func TestBuildConnectedResource_ManagedSecretReferences(t *testing.T) {
	databaseClient := database.NewMockClient(gomock.NewController(t))
	resourceID := "/planes/radius/local/resourceGroups/test-group/providers/Applications.Test/resources/resource-name"
	secretID := "/planes/radius/local/resourceGroups/test-group/providers/Radius.Security/secrets/resource-name-secrets"
	data := map[string]any{
		"id":   resourceID,
		"name": "resource-name",
		"type": "Applications.Test/resources",
		"properties": map[string]any{
			"host":    "example.com",
			"secrets": map[string]any{"name": "resource-name-secrets"},
		},
	}
	databaseClient.EXPECT().Get(gomock.Any(), secretID).Return(&database.Object{Data: map[string]any{
		"properties": map[string]any{
			"data": map[string]any{
				"url":      map[string]any{"value": map[string]any{"encrypted": "ciphertext"}},
				"password": map[string]any{"value": map[string]any{"encrypted": "ciphertext"}},
			},
		},
	}}, nil)

	connected, err := buildConnectedResource(t.Context(), databaseClient, data)
	require.NoError(t, err)
	require.Equal(t, data["properties"], connected.Properties)
	require.Equal(t, map[string]rpv1.ManagedSecretReference{
		"url":      {Source: secretID, Key: "url"},
		"password": {Source: secretID, Key: "password"},
	}, connected.Secrets)
}

func TestBuildConnectedResource_NoManagedSecret(t *testing.T) {
	data := map[string]any{
		"id":   "resource-id",
		"name": "resource-name",
		"type": "Applications.Test/resources",
		"properties": map[string]any{
			"host":    "example.com",
			"secrets": map[string]any{"input": "user-authored-value"},
		},
	}

	connected, err := buildConnectedResource(t.Context(), nil, data)
	require.NoError(t, err)
	require.Empty(t, connected.Secrets)
}

func TestBuildConnectedResource_ManagedSecretErrors(t *testing.T) {
	resourceID := "/planes/radius/local/resourceGroups/test-group/providers/Applications.Test/resources/resource-name"
	secretID := "/planes/radius/local/resourceGroups/test-group/providers/Radius.Security/secrets/resource-name-secrets"

	t.Run("invalid secret name", func(t *testing.T) {
		data := map[string]any{
			"id":         resourceID,
			"properties": map[string]any{"secrets": map[string]any{"name": 123}},
		}

		_, err := buildConnectedResource(t.Context(), nil, data)
		require.ErrorContains(t, err, "invalid secrets.name reference")
	})

	t.Run("missing managed secret", func(t *testing.T) {
		databaseClient := database.NewMockClient(gomock.NewController(t))
		databaseClient.EXPECT().Get(gomock.Any(), secretID).Return(nil, &database.ErrNotFound{ID: secretID})
		data := map[string]any{
			"id":         resourceID,
			"properties": map[string]any{"secrets": map[string]any{"name": "resource-name-secrets"}},
		}

		_, err := buildConnectedResource(t.Context(), databaseClient, data)
		require.ErrorContains(t, err, "failed to get managed secret")
	})

	t.Run("invalid managed secret data", func(t *testing.T) {
		databaseClient := database.NewMockClient(gomock.NewController(t))
		databaseClient.EXPECT().Get(gomock.Any(), secretID).Return(&database.Object{Data: map[string]any{
			"properties": map[string]any{"data": "invalid"},
		}}, nil)
		data := map[string]any{
			"id":         resourceID,
			"properties": map[string]any{"secrets": map[string]any{"name": "resource-name-secrets"}},
		}

		_, err := buildConnectedResource(t.Context(), databaseClient, data)
		require.ErrorContains(t, err, "has invalid data")
	})
}

// Process always returns a processorErr.
func (p *ErrorProcessor) Process(ctx context.Context, data *TestResource, options processors.Options) error {
	return errProcessor
}

func (p *ErrorProcessor) Delete(ctx context.Context, data *TestResource, options processors.Options) error {
	return nil
}

var errorProcessorReference = processors.ResourceProcessor[*TestResource, TestResource](&ErrorProcessor{})
var errProcessor = errors.New("processor error")
var errConfiguration = errors.New("configuration error")

var oldOutputResourceResourceID = "/subscriptions/test-sub/resourceGroups/test-rg/providers/Systems.Test/testResources/test1"

var newOutputResourceResourceID = "/subscriptions/test-sub/resourceGroups/test-rg/providers/Systems.Test/testResources/test2"
var newOutputResource = rpv1.OutputResource{ID: resources.MustParse(newOutputResourceResourceID)}

func TestCreateOrUpdateResource_Run(t *testing.T) {
	setupTest := func() (*database.MockClient, *engine.MockEngine, *processors.MockResourceClient, *configloader.MockConfigurationLoader) {
		mctrl := gomock.NewController(t)

		msc := database.NewMockClient(mctrl)
		eng := engine.NewMockEngine(mctrl)
		cfg := configloader.NewMockConfigurationLoader(mctrl)
		client := processors.NewMockResourceClient(mctrl)
		return msc, eng, client, cfg
	}

	cases := []struct {
		description             string
		factory                 func(recipeCfg *controllerconfig.RecipeControllerConfig, options ctrl.Options) (ctrl.Controller, error)
		getErr                  error
		conversionFailure       bool
		recipeErr               error
		runtimeConfigurationErr error
		processorErr            error
		resourceClientErr       error
		saveErr                 error
		expectedErr             error
	}{
		{
			"get-not-found",
			func(recipeCfg *controllerconfig.RecipeControllerConfig, options ctrl.Options) (ctrl.Controller, error) {
				return NewCreateOrUpdateResource(options, errorProcessorReference, recipeCfg.Engine, recipeCfg.ConfigLoader)
			},
			&database.ErrNotFound{ID: TestResourceID},
			false,
			nil,
			nil,
			nil,
			nil,
			nil,
			&database.ErrNotFound{ID: TestResourceID},
		},
		{
			"get-error",
			func(recipeCfg *controllerconfig.RecipeControllerConfig, options ctrl.Options) (ctrl.Controller, error) {
				return NewCreateOrUpdateResource(options, errorProcessorReference, recipeCfg.Engine, recipeCfg.ConfigLoader)
			},
			&database.ErrInvalid{},
			false,
			nil,
			nil,
			nil,
			nil,
			nil,
			&database.ErrInvalid{},
		},
		{
			"conversion-failure",
			func(recipeCfg *controllerconfig.RecipeControllerConfig, options ctrl.Options) (ctrl.Controller, error) {
				return NewCreateOrUpdateResource(options, errorProcessorReference, recipeCfg.Engine, recipeCfg.ConfigLoader)
			},
			nil,
			true,
			nil,
			nil,
			nil,
			nil,
			nil,
			nil,
		},
		{
			"recipe-err",
			func(recipeCfg *controllerconfig.RecipeControllerConfig, options ctrl.Options) (ctrl.Controller, error) {
				return NewCreateOrUpdateResource(options, errorProcessorReference, recipeCfg.Engine, recipeCfg.ConfigLoader)
			},
			nil,
			false,
			fmt.Errorf("could not find recipe %q in environment %q", "test-recipe", TestEnvironmentID),
			nil,
			nil,
			nil,
			nil,
			fmt.Errorf("could not find recipe %q in environment %q", "test-recipe", TestEnvironmentID),
		},
		{
			"runtime-configuration-err",
			func(recipeCfg *controllerconfig.RecipeControllerConfig, options ctrl.Options) (ctrl.Controller, error) {
				return NewCreateOrUpdateResource(options, errorProcessorReference, recipeCfg.Engine, recipeCfg.ConfigLoader)
			},
			nil,
			false,
			nil,
			errConfiguration,
			nil,
			nil,
			nil,
			errConfiguration,
		},
		{
			"processor-err",
			func(recipeCfg *controllerconfig.RecipeControllerConfig, options ctrl.Options) (ctrl.Controller, error) {
				return NewCreateOrUpdateResource(options, errorProcessorReference, recipeCfg.Engine, recipeCfg.ConfigLoader)
			},
			nil,
			false,
			nil,
			nil,
			errProcessor,
			nil,
			nil,
			errProcessor,
		},
		{
			"save-err",
			func(recipeCfg *controllerconfig.RecipeControllerConfig, options ctrl.Options) (ctrl.Controller, error) {
				return NewCreateOrUpdateResource(options, successProcessorReference, recipeCfg.Engine, recipeCfg.ConfigLoader)
			},
			nil,
			false,
			nil,
			nil,
			nil,
			nil,
			errors.New("resource save failed"),
			errors.New("resource save failed"),
		},
		{
			"success",
			func(recipeCfg *controllerconfig.RecipeControllerConfig, options ctrl.Options) (ctrl.Controller, error) {
				return NewCreateOrUpdateResource(options, successProcessorReference, recipeCfg.Engine, recipeCfg.ConfigLoader)
			},
			nil,
			false,
			nil,
			nil,
			nil,
			nil,
			nil,
			nil,
		},
	}

	for _, tt := range cases {
		t.Run(tt.description, func(t *testing.T) {
			msc, eng, _, cfg := setupTest()

			req := &ctrl.Request{
				OperationID:      uuid.New(),
				OperationType:    "APPLICATIONS.TEST/TESTRESOURCES|PUT", // Operation does not affect the behavior of the controller.
				ResourceID:       TestResourceID,
				CorrelationID:    uuid.New().String(),
				OperationTimeout: &ctrl.DefaultAsyncOperationTimeout,
			}

			data := map[string]any{
				"name":     "tr",
				"type":     "Applications.Test/testResources",
				"id":       TestResourceID,
				"location": v1.LocationGlobal,
				"properties": map[string]any{
					"application":       TestApplicationID,
					"environment":       TestEnvironmentID,
					"provisioningState": "Accepted",
					"status": map[string]any{
						"outputResources": []map[string]any{
							{
								"id": oldOutputResourceResourceID,
							},
						},
					},
					"recipe": map[string]any{
						"name": "test-recipe",
						"parameters": map[string]any{
							"p1": "v1",
						},
					},
				},
			}

			// Note: this test walks through the mock setup in same order as the controller
			// performs these steps. That makes it easier to reason about what to configure
			// for the desired test case.
			//
			// This flag is used to track whether the "current" test will reach the current
			// control flow.
			stillPassing := true

			if stillPassing && tt.getErr != nil {
				stillPassing = false
				msc.EXPECT().
					Get(gomock.Any(), TestResourceID).
					Return(&database.Object{Data: nil}, tt.getErr).
					Times(1)
			} else if stillPassing {
				msc.EXPECT().
					Get(gomock.Any(), TestResourceID).
					Return(&database.Object{Data: data}, nil).
					Times(1)
			}

			if tt.conversionFailure {
				stillPassing = false
				data["type"] = 3 // This won't convert to our data model.
			}

			testResource := &TestResource{
				Properties: TestResourceProperties{
					BasicResourceProperties: rpv1.BasicResourceProperties{
						Application: TestApplicationID,
						Environment: TestEnvironmentID,
						Status: rpv1.ResourceStatus{
							OutputResources: []rpv1.OutputResource{
								{
									ID: resources.MustParse(oldOutputResourceResourceID),
								},
							},
						},
					},
					IsProcessed: false,
					Recipe: portableresources.ResourceRecipe{
						Name: "test-recipe",
						Parameters: map[string]any{
							"p1": "v1",
						},
					},
				},
			}

			properties, err := resourceutil.GetPropertiesFromResource(testResource)
			require.NoError(t, err)
			recipeMetadata := recipes.ResourceMetadata{
				Name:          "test-recipe",
				EnvironmentID: TestEnvironmentID,
				ApplicationID: TestApplicationID,
				ResourceID:    TestResourceID,
				Parameters: map[string]any{
					"p1": "v1",
				},
				Properties:                   properties,
				ConnectedResourcesProperties: map[string]recipes.ConnectedResource{},
			}

			prevState := []string{
				oldOutputResourceResourceID,
			}

			if stillPassing && tt.runtimeConfigurationErr != nil {
				stillPassing = false
				cfg.EXPECT().
					LoadConfiguration(gomock.Any(), recipes.ResourceMetadata{
						EnvironmentID: TestEnvironmentID,
						ApplicationID: TestApplicationID,
						ResourceID:    TestResourceID,
					}).
					Return(nil, tt.runtimeConfigurationErr).
					Times(1)
			} else if stillPassing {
				configuration := &recipes.Configuration{
					Runtime: recipes.RuntimeConfiguration{
						Kubernetes: &recipes.KubernetesRuntime{
							Namespace:            "test-namespace",
							EnvironmentNamespace: "test-env-namespace",
						},
					},
				}
				cfg.EXPECT().
					LoadConfiguration(gomock.Any(), recipes.ResourceMetadata{
						EnvironmentID: TestEnvironmentID,
						ApplicationID: TestApplicationID,
						ResourceID:    TestResourceID,
					}).
					Return(configuration, nil).
					Times(1)
			}

			if stillPassing && tt.recipeErr != nil {
				stillPassing = false
				eng.EXPECT().
					Execute(gomock.Any(), engine.ExecuteOptions{
						Recipe:        recipeMetadata,
						PreviousState: prevState,
					}).
					Return(&recipes.RecipeOutput{}, tt.recipeErr).
					Times(1)
			} else if stillPassing {
				eng.EXPECT().
					Execute(gomock.Any(), engine.ExecuteOptions{
						Recipe:        recipeMetadata,
						PreviousState: prevState,
					}).
					Return(&recipes.RecipeOutput{}, nil).
					Times(1)
			}

			// No mock for the processor. The recipe deployed, so its output resources are saved before the
			// processing error is returned.
			if stillPassing && tt.processorErr != nil {
				stillPassing = false
				msc.EXPECT().
					Save(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(nil).
					Times(1)
			}

			if stillPassing && tt.saveErr != nil {
				stillPassing = false
				msc.EXPECT().
					Save(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(tt.saveErr).
					Times(1)
			} else if stillPassing && tt.resourceClientErr == nil {
				msc.EXPECT().
					Save(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(nil).
					Times(1)
			}

			opts := ctrl.Options{
				DatabaseClient: msc,
			}

			recipeCfg := &controllerconfig.RecipeControllerConfig{
				Engine:       eng,
				ConfigLoader: cfg,
			}

			genCtrl, err := tt.factory(recipeCfg, opts)
			require.NoError(t, err)

			res, err := genCtrl.Run(t.Context(), req)
			switch {
			case tt.conversionFailure:
				require.False(t, stillPassing)
				// go-viper/mapstructure/v2 reports decode failures as typed errors
				// wrapped via errors.Join, so assert on the typed error with errors.As
				// rather than a brittle message string: the "type" field received the
				// int 3, which is not convertible to a string.
				var unconvertibleErr *mapstructure.UnconvertibleTypeError
				require.ErrorAs(t, err, &unconvertibleErr)
				require.Equal(t, 3, unconvertibleErr.Value)
			case tt.expectedErr != nil:
				require.False(t, stillPassing)
				require.Error(t, err)
				require.Equal(t, tt.expectedErr, err)
			default:
				require.True(t, stillPassing)
				require.NoError(t, err)
				require.Equal(t, ctrl.Result{}, res)
			}
		})
	}
}

func TestCreateOrUpdateResource_Run_RetainsFailedRecipeCleanupInventory(t *testing.T) {
	for _, laterSetupFailure := range []bool{false, true} {
		t.Run(fmt.Sprintf("later setup failure=%t", laterSetupFailure), func(t *testing.T) {
			t.Parallel()
			mctrl := gomock.NewController(t)
			db := database.NewMockClient(mctrl)
			eng := engine.NewMockEngine(mctrl)
			cfg := configloader.NewMockConfigurationLoader(mctrl)
			previous := rpv1.OutputResource{ID: resources.MustParse(oldOutputResourceResourceID), RadiusManaged: new(true)}
			resource := &TestResource{
				BaseResource: v1.BaseResource{ID: TestResourceID, Type: TestResourceType},
				Properties: TestResourceProperties{
					BasicResourceProperties: rpv1.BasicResourceProperties{
						Environment: TestEnvironmentID,
						Application: TestApplicationID,
						Status: rpv1.ResourceStatus{
							OutputResources:          []rpv1.OutputResource{previous},
							PendingRecipeDeployments: []string{"earlier-deployment"},
						},
					},
					Recipe: portableresources.ResourceRecipe{Name: "test-recipe"},
				},
			}
			deploymentErr := recipes.NewRecipeError(recipes.RecipeDeploymentFailed, "deployment failed", recipeutil.ExecutionError)
			partial := &recipes.RecipeOutput{
				Resources:           []string{oldOutputResourceResourceID, newOutputResourceResourceID},
				PendingDeploymentID: "latest-deployment",
				Secrets:             map[string]any{"password": "do-not-persist"},
				Values:              map[string]any{"host": "do-not-publish"},
			}
			db.EXPECT().Get(gomock.Any(), TestResourceID).Return(&database.Object{Data: resource, ETag: "etag"}, nil)
			cfg.EXPECT().LoadConfiguration(gomock.Any(), gomock.Any()).Return(&recipes.Configuration{}, nil).Times(2)
			eng.EXPECT().Execute(gomock.Any(), gomock.Any()).Return(partial, deploymentErr)
			var saved *TestResource
			db.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, object *database.Object, _ ...database.SaveOptions) error {
					saved = object.Data.(*TestResource)
					return nil
				})
			create, err := NewCreateOrUpdateResource(ctrl.Options{DatabaseClient: db}, successProcessorReference, eng, cfg)
			require.NoError(t, err)
			result, err := create.Run(t.Context(), &ctrl.Request{ResourceID: TestResourceID})
			require.NoError(t, err)
			require.Equal(t, v1.ProvisioningStateFailed, result.ProvisioningState())
			require.Equal(t, deploymentErr.ErrorDetails, *result.Error)
			require.NotNil(t, saved)
			require.False(t, saved.Properties.IsProcessed)
			require.Empty(t, saved.ComputedValues)
			require.Empty(t, saved.SecretValues)
			require.Equal(t, recipeutil.ExecutionError, saved.GetRecipe().DeploymentStatus)
			require.Equal(t, []string{"earlier-deployment", "latest-deployment"}, saved.Properties.Status.PendingRecipeDeployments)
			require.Len(t, saved.OutputResources(), 2)
			require.Equal(t, previous, saved.OutputResources()[0])
			require.True(t, saved.OutputResources()[1].IsRadiusManaged())

			if laterSetupFailure {
				saved.Properties.Recipe.DeploymentStatus = recipeutil.RecipeSetupError
			}
			db.EXPECT().Get(gomock.Any(), TestResourceID).Return(&database.Object{Metadata: database.Metadata{ETag: "incarnation-etag"}, Data: saved}, nil)
			eng.EXPECT().Delete(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, opts engine.DeleteOptions) error {
				require.Equal(t, saved.OutputResources(), opts.OutputResources)
				require.Equal(t, saved.Properties.Status.PendingRecipeDeployments, opts.PendingDeployments)
				return nil
			})
			db.EXPECT().Delete(gomock.Any(), TestResourceID, gomock.Any()).Return(nil)
			remove, err := NewDeleteResource(ctrl.Options{DatabaseClient: db}, successProcessorReference, eng, cfg)
			require.NoError(t, err)
			_, err = remove.Run(t.Context(), &ctrl.Request{ResourceID: TestResourceID})
			require.NoError(t, err)
		})
	}
}

func TestRetainFailedRecipeOutput_AWSNamesRemainCaseSensitive(t *testing.T) {
	const prefix = "/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/AWS.SNS/Topic/"
	resource := &dynamicdm.DynamicResource{Properties: map[string]any{}}
	for _, name := range []string{"orders", "Orders", "orders"} {
		require.NoError(t, retainFailedRecipeOutput(resource, &recipes.RecipeOutput{Resources: []string{prefix + name}}))
	}
	outputs := resource.OutputResources()
	require.Len(t, outputs, 2)
	require.Equal(t, prefix+"orders", outputs[0].ID.String())
	require.Equal(t, prefix+"Orders", outputs[1].ID.String())
}

func TestRetainFailedRecipeOutput_DynamicResource(t *testing.T) {
	resource := &dynamicdm.DynamicResource{Properties: map[string]any{}}
	output := &recipes.RecipeOutput{
		Resources:           []string{newOutputResourceResourceID},
		PendingDeploymentID: "pending-deployment",
		Values:              map[string]any{"host": "do-not-publish"},
		Secrets:             map[string]any{"password": "do-not-persist"},
	}
	require.NoError(t, retainFailedRecipeOutput(resource, output))
	require.NoError(t, retainFailedRecipeOutput(resource, output))
	raw, err := json.Marshal(resource)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "do-not-")
	var restored dynamicdm.DynamicResource
	require.NoError(t, json.Unmarshal(raw, &restored))
	require.Len(t, restored.OutputResources(), 1)
	require.True(t, restored.OutputResources()[0].IsRadiusManaged())
	require.Equal(t, []string{"pending-deployment"}, restored.ResourceMetadata().GetResourceStatus().PendingRecipeDeployments)
}

func TestCreateOrUpdateResource_Run_DynamicRecipeFailureStatus(t *testing.T) {
	mctrl := gomock.NewController(t)
	db := database.NewMockClient(mctrl)
	eng := engine.NewMockEngine(mctrl)
	cfg := configloader.NewMockConfigurationLoader(mctrl)
	resource := &dynamicdm.DynamicResource{
		BaseResource: v1.BaseResource{ID: TestResourceID, Type: TestResourceType},
		Properties: map[string]any{
			"environment": TestEnvironmentID,
			"application": TestApplicationID,
			"recipe":      map[string]any{"name": "test-recipe"},
		},
	}
	db.EXPECT().Get(gomock.Any(), TestResourceID).Return(&database.Object{Data: resource, ETag: "etag"}, nil)
	cfg.EXPECT().LoadConfiguration(gomock.Any(), gomock.Any()).Return(&recipes.Configuration{}, nil)
	deploymentErr := recipes.NewRecipeError(recipes.RecipeDeploymentFailed, "deployment failed", recipeutil.ExecutionError)
	eng.EXPECT().Execute(gomock.Any(), gomock.Any()).Return(&recipes.RecipeOutput{
		Resources: []string{newOutputResourceResourceID}, PendingDeploymentID: "pending-deployment",
	}, deploymentErr)
	db.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, object *database.Object, _ ...database.SaveOptions) error {
			var restored dynamicdm.DynamicResource
			require.NoError(t, object.As(&restored))
			require.Equal(t, recipeutil.ExecutionError, restored.GetRecipe().DeploymentStatus)
			require.Len(t, restored.OutputResources(), 1)
			require.Equal(t, []string{"pending-deployment"}, restored.ResourceMetadata().GetResourceStatus().PendingRecipeDeployments)
			return nil
		})
	create, err := NewCreateOrUpdateResource[*dynamicdm.DynamicResource, dynamicdm.DynamicResource](
		ctrl.Options{DatabaseClient: db}, nil, eng, cfg)
	require.NoError(t, err)
	result, err := create.Run(t.Context(), &ctrl.Request{ResourceID: TestResourceID})
	require.NoError(t, err)
	require.Equal(t, v1.ProvisioningStateFailed, result.ProvisioningState())
	require.Equal(t, deploymentErr.ErrorDetails, *result.Error)
}

func TestCreateOrUpdateResource_Run_ProcessorErrorSavesOutputResources(t *testing.T) {
	const (
		deletedID   = "/planes/kubernetes/local/namespaces/app/providers/core/ConfigMap/deleted"
		undeletedID = "/planes/kubernetes/local/namespaces/app/providers/core/ConfigMap/undeleted"
		recoveredID = "/planes/kubernetes/local/namespaces/app/providers/core/ConfigMap/recovered"
		newID       = "/planes/kubernetes/local/namespaces/app/providers/core/ConfigMap/new"
		awsID       = "/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/AWS.S3/Bucket/bucket"
		awsARN      = "arn:aws:s3:::bucket"
	)
	cleanupErr := recipes.NewRecipeError(recipes.RecipeGarbageCollectionFailed, "failed to delete", recipeutil.ExecutionError, nil)
	cases := []struct {
		name      string
		outputIDs []string
		undeleted []string
		recipeErr error
		saveErr   error
		wantIDs   []string
	}{
		{
			name:      "deployment succeeded",
			outputIDs: []string{newID},
			wantIDs:   []string{newID},
		},
		{
			name:      "cleanup failed for one previous output resource",
			outputIDs: []string{newID},
			undeleted: []string{undeletedID},
			recipeErr: cleanupErr,
			wantIDs:   []string{newID, undeletedID},
		},
		{
			name:      "cleanup failed for a resource recovered from a pending deployment",
			outputIDs: []string{newID},
			undeleted: []string{recoveredID},
			recipeErr: cleanupErr,
			wantIDs:   []string{newID, recoveredID},
		},
		{
			name:      "cleanup failed but reported no undeleted output resources",
			outputIDs: []string{newID},
			undeleted: []string{},
			recipeErr: cleanupErr,
			wantIDs:   []string{newID},
		},
		{
			name:      "save fails",
			outputIDs: []string{newID},
			saveErr:   &database.ErrConcurrency{},
			wantIDs:   []string{newID},
		},
		{
			name:      "one invalid output resource ID",
			outputIDs: []string{newID, "not-a-resource-id", awsID},
			wantIDs:   []string{newID, awsID},
		},
		{
			name:      "all output resource IDs invalid",
			outputIDs: []string{"not-a-resource-id"},
			wantIDs:   []string{},
		},
		{
			name:      "all output resource IDs invalid and cleanup failed",
			outputIDs: []string{"not-a-resource-id"},
			undeleted: []string{undeletedID},
			recipeErr: cleanupErr,
			wantIDs:   []string{undeletedID},
		},
		{
			name:      "no output resources",
			outputIDs: nil,
			wantIDs:   []string{},
		},
		{
			name:      "empty output resources",
			outputIDs: []string{},
			wantIDs:   []string{},
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			mctrl := gomock.NewController(t)
			msc := database.NewMockClient(mctrl)
			eng := engine.NewMockEngine(mctrl)
			cfg := configloader.NewMockConfigurationLoader(mctrl)

			data := map[string]any{
				"name":     "tr",
				"type":     TestResourceType,
				"id":       TestResourceID,
				"location": v1.LocationGlobal,
				"properties": map[string]any{
					"application":       TestApplicationID,
					"environment":       TestEnvironmentID,
					"provisioningState": "Accepted",
					"status": map[string]any{
						"outputResources": []map[string]any{
							{"id": deletedID, "radiusManaged": true},
							{"id": undeletedID, "radiusManaged": true},
						},
						"pendingRecipeDeployments": []string{"recovered-deployment"},
					},
					"recipe": map[string]any{"name": "test-recipe"},
				},
			}
			msc.EXPECT().Get(gomock.Any(), TestResourceID).Return(&database.Object{ID: TestResourceID, ETag: "etag-1", Data: data}, nil)
			cfg.EXPECT().LoadConfiguration(gomock.Any(), gomock.Any()).Return(&recipes.Configuration{}, nil)
			output := &recipes.RecipeOutput{Resources: tt.outputIDs, UndeletedResources: tt.undeleted, ResolvedPendingDeployments: []string{"recovered-deployment"}}
			output.SetProviderResourceID(awsID, awsARN)
			eng.EXPECT().Execute(gomock.Any(), gomock.Any()).Return(output, tt.recipeErr)

			var saved *TestResource
			msc.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, obj *database.Object, _ ...database.SaveOptions) error {
				saved = obj.Data.(*TestResource)
				return tt.saveErr
			})

			ctrlr, err := NewCreateOrUpdateResource(ctrl.Options{DatabaseClient: msc}, errorProcessorReference, eng, cfg)
			require.NoError(t, err)

			_, err = ctrlr.Run(t.Context(), &ctrl.Request{
				OperationID:      uuid.New(),
				OperationType:    "APPLICATIONS.TEST/TESTRESOURCES|PUT",
				ResourceID:       TestResourceID,
				CorrelationID:    uuid.New().String(),
				OperationTimeout: &ctrl.DefaultAsyncOperationTimeout,
			})
			// The processing error is returned whether or not the output resources were saved.
			require.ErrorIs(t, err, errProcessor)

			require.NotNil(t, saved)
			ids := []string{}
			for _, output := range saved.OutputResources() {
				ids = append(ids, output.ID.String())
				if output.ID.String() == awsID {
					require.Equal(t, awsARN, output.ProviderResourceID)
				}
			}
			require.Equal(t, tt.wantIDs, ids)
			require.Equal(t, recipeutil.ExecutionError, saved.Properties.Recipe.DeploymentStatus)
			require.Empty(t, saved.Properties.Status.PendingRecipeDeployments)
		})
	}
}

func TestCreateOrUpdateResource_Run_CleanupFailureKeepsOnlyUndeletedOutputResources(t *testing.T) {
	const (
		deletedID   = "/planes/kubernetes/local/namespaces/app/providers/core/ConfigMap/deleted"
		undeletedID = "/planes/kubernetes/local/namespaces/app/providers/core/ConfigMap/undeleted"
		newID       = "/planes/kubernetes/local/namespaces/app/providers/core/ConfigMap/new"
	)
	mctrl := gomock.NewController(t)
	msc := database.NewMockClient(mctrl)
	eng := engine.NewMockEngine(mctrl)
	cfg := configloader.NewMockConfigurationLoader(mctrl)

	data := map[string]any{
		"name":     "tr",
		"type":     TestResourceType,
		"id":       TestResourceID,
		"location": v1.LocationGlobal,
		"properties": map[string]any{
			"application":       TestApplicationID,
			"environment":       TestEnvironmentID,
			"provisioningState": "Accepted",
			"status": map[string]any{
				"outputResources": []map[string]any{
					{"id": deletedID, "radiusManaged": true},
					{"id": undeletedID, "radiusManaged": true},
				},
			},
			"recipe": map[string]any{"name": "test-recipe"},
		},
	}
	msc.EXPECT().Get(gomock.Any(), TestResourceID).Return(&database.Object{ID: TestResourceID, ETag: "etag-1", Data: data}, nil)
	cfg.EXPECT().LoadConfiguration(gomock.Any(), gomock.Any()).Return(&recipes.Configuration{}, nil)
	cleanupErr := recipes.NewRecipeError(recipes.RecipeGarbageCollectionFailed, "failed to delete", recipeutil.ExecutionError, nil)
	eng.EXPECT().Execute(gomock.Any(), gomock.Any()).Return(&recipes.RecipeOutput{Resources: []string{newID}, UndeletedResources: []string{undeletedID}}, cleanupErr)

	var saved *TestResource
	msc.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, obj *database.Object, _ ...database.SaveOptions) error {
		saved = obj.Data.(*TestResource)
		return nil
	})

	ctrlr, err := NewCreateOrUpdateResource(ctrl.Options{DatabaseClient: msc}, successProcessorReference, eng, cfg)
	require.NoError(t, err)

	res, err := ctrlr.Run(t.Context(), &ctrl.Request{
		OperationID:      uuid.New(),
		OperationType:    "APPLICATIONS.TEST/TESTRESOURCES|PUT",
		ResourceID:       TestResourceID,
		CorrelationID:    uuid.New().String(),
		OperationTimeout: &ctrl.DefaultAsyncOperationTimeout,
	})
	require.NoError(t, err)
	require.Equal(t, v1.ProvisioningStateFailed, res.ProvisioningState())

	require.NotNil(t, saved)
	ids := []string{}
	for _, output := range saved.OutputResources() {
		ids = append(ids, output.ID.String())
	}
	// SuccessProcessor records newOutputResource as the deployed output.
	require.Equal(t, []string{newOutputResourceResourceID, undeletedID}, ids)
}

func TestCreateOrUpdateResource_Run_RecipeErrorSurfacedWhenStatusSaveFails(t *testing.T) {
	// Regression test: when a recipe fails with a RecipeError and the best-effort
	// persistence of the failure status then also fails, the controller must surface
	// the real recipe error to the caller, not the save error. Previously the save
	// error (e.g. a spurious ErrConcurrency from the Postgres backend) masked the
	// actionable recipe failure, so users saw "the operation failed due to a
	// concurrency conflict" instead of the underlying recipe error.
	mctrl := gomock.NewController(t)
	msc := database.NewMockClient(mctrl)
	eng := engine.NewMockEngine(mctrl)
	cfg := configloader.NewMockConfigurationLoader(mctrl)

	// No updatedApiVersion => the sensitive-field detection path is skipped and no
	// UCP client/schema is required.
	data := map[string]any{
		"name":     "tr",
		"type":     TestResourceType,
		"id":       TestResourceID,
		"location": v1.LocationGlobal,
		"properties": map[string]any{
			"application":       TestApplicationID,
			"environment":       TestEnvironmentID,
			"provisioningState": "Accepted",
			"status": map[string]any{
				"outputResources": []map[string]any{},
			},
			"recipe": map[string]any{
				"name": "test-recipe",
			},
		},
	}

	msc.EXPECT().
		Get(gomock.Any(), TestResourceID).
		Return(&database.Object{ID: TestResourceID, ETag: "etag-1", Data: data}, nil).
		Times(1)

	configuration := &recipes.Configuration{
		Runtime: recipes.RuntimeConfiguration{
			Kubernetes: &recipes.KubernetesRuntime{
				Namespace:            "test-namespace",
				EnvironmentNamespace: "test-env-namespace",
			},
		},
	}
	cfg.EXPECT().LoadConfiguration(gomock.Any(), gomock.Any()).Return(configuration, nil).Times(1)

	recipeErr := &recipes.RecipeError{
		ErrorDetails: v1.ErrorDetails{
			Code:    "RecipeDeploymentFailed",
			Message: `terraform apply failure: secrets "dbsecret" already exists`,
		},
	}
	eng.EXPECT().Execute(gomock.Any(), gomock.Any()).Return(&recipes.RecipeOutput{}, recipeErr).Times(1)

	// The best-effort status-persistence save fails with a conflict; this must NOT
	// mask the recipe error.
	msc.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).Return(&database.ErrConcurrency{}).Times(1)

	opts := ctrl.Options{DatabaseClient: msc}
	recipeCfg := &controllerconfig.RecipeControllerConfig{Engine: eng, ConfigLoader: cfg}

	ctrlr, err := NewCreateOrUpdateResource(opts, successProcessorReference, recipeCfg.Engine, recipeCfg.ConfigLoader)
	require.NoError(t, err)

	res, err := ctrlr.Run(t.Context(), &ctrl.Request{
		OperationID:      uuid.New(),
		OperationType:    "APPLICATIONS.TEST/TESTRESOURCES|PUT",
		ResourceID:       TestResourceID,
		CorrelationID:    uuid.New().String(),
		OperationTimeout: &ctrl.DefaultAsyncOperationTimeout,
	})

	// The operation is terminal (no returned error to trigger a requeue), and the
	// surfaced error must be the recipe error, not the save conflict.
	require.NoError(t, err)
	require.Equal(t, v1.ProvisioningStateFailed, res.ProvisioningState())
	require.False(t, res.Requeue)
	require.NotNil(t, res.Error)
	require.Equal(t, recipeErr.ErrorDetails.Code, res.Error.Code)
	require.Equal(t, recipeErr.ErrorDetails.Message, res.Error.Message)
}

func TestCreateOrUpdateResource_Run_SensitiveRedaction(t *testing.T) {
	mctrl := gomock.NewController(t)
	msc := database.NewMockClient(mctrl)
	eng := engine.NewMockEngine(mctrl)
	cfg := configloader.NewMockConfigurationLoader(mctrl)

	key, err := encryption.GenerateKey()
	require.NoError(t, err)

	provider, err := encryption.NewInMemoryKeyProvider(key)
	require.NoError(t, err)

	handler, err := encryption.NewSensitiveDataHandlerFromProvider(t.Context(), provider)
	require.NoError(t, err)

	secretValue := "top-secret"
	properties := map[string]any{
		"application":       TestApplicationID,
		"environment":       TestEnvironmentID,
		"provisioningState": "Accepted",
		"secret":            secretValue,
		"recipe": map[string]any{
			"name": "test-recipe",
			"parameters": map[string]any{
				"p1": "v1",
			},
		},
		"status": map[string]any{
			"outputResources": []map[string]any{},
		},
	}

	err = handler.EncryptSensitiveFields(properties, []string{"secret"}, TestResourceID)
	require.NoError(t, err)

	data := map[string]any{
		"name":              "tr",
		"type":              TestResourceType,
		"id":                TestResourceID,
		"location":          v1.LocationGlobal,
		"updatedApiVersion": "2024-01-01",
		"properties":        properties,
	}

	msc.EXPECT().
		Get(gomock.Any(), TestResourceID).
		Return(&database.Object{ID: TestResourceID, ETag: "etag-1", Data: data}, nil).
		Times(1)

	ucpClient, err := testUCPClientFactory(map[string]any{
		"properties": map[string]any{
			"secret": map[string]any{
				"type":               "string",
				"x-radius-sensitive": true,
			},
		},
	})
	require.NoError(t, err)

	secret := &corev1.Secret{
		Name:      encryption.DefaultEncryptionKeySecretName,
		Namespace: encryption.RadiusNamespace,
		Data: map[string][]byte{
			encryption.DefaultEncryptionKeySecretKey: mustKeyStoreJSON(t, key),
		},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	k8sClient := controllerfake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()

	configuration := &recipes.Configuration{
		Runtime: recipes.RuntimeConfiguration{
			Kubernetes: &recipes.KubernetesRuntime{
				Namespace:            "test-namespace",
				EnvironmentNamespace: "test-env-namespace",
			},
		},
	}

	redactionSave := msc.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, obj *database.Object, _ ...database.SaveOptions) error {
			props, err := resourceutil.GetPropertiesFromResource(obj.Data)
			require.NoError(t, err)
			require.Nil(t, props["secret"])
			obj.Metadata.ETag = "etag-2"
			return nil
		},
	)

	finalSave := msc.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, obj *database.Object, _ ...database.SaveOptions) error {
			props, err := resourceutil.GetPropertiesFromResource(obj.Data)
			require.NoError(t, err)
			require.Nil(t, props["secret"])
			return nil
		},
	)

	engExecute := eng.EXPECT().Execute(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, opts engine.ExecuteOptions) (*recipes.RecipeOutput, error) {
			require.Equal(t, secretValue, opts.BaseOptions.Recipe.Properties["secret"])
			return &recipes.RecipeOutput{}, nil
		},
	)

	gomock.InOrder(
		redactionSave,
		cfg.EXPECT().LoadConfiguration(gomock.Any(), recipes.ResourceMetadata{EnvironmentID: TestEnvironmentID, ApplicationID: TestApplicationID, ResourceID: TestResourceID}).Return(configuration, nil),
		engExecute,
		finalSave,
	)

	opts := ctrl.Options{
		DatabaseClient: msc,
		UcpClient:      ucpClient,
		KubeClient:     k8sClient,
	}

	recipeCfg := &controllerconfig.RecipeControllerConfig{
		Engine:       eng,
		ConfigLoader: cfg,
	}

	ctrlr, err := NewCreateOrUpdateResource(opts, successProcessorReference, recipeCfg.Engine, recipeCfg.ConfigLoader)
	require.NoError(t, err)

	res, err := ctrlr.Run(t.Context(), &ctrl.Request{
		OperationID:      uuid.New(),
		OperationType:    "APPLICATIONS.TEST/TESTRESOURCES|PUT",
		ResourceID:       TestResourceID,
		CorrelationID:    uuid.New().String(),
		OperationTimeout: &ctrl.DefaultAsyncOperationTimeout,
	})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, res)
}

// sensitiveTestRun runs the create or update controller for a dynamic resource stored in an in-memory database.
type sensitiveTestRun struct {
	store   database.Client
	handler *encryption.SensitiveDataHandler
	kube    runtimeclient.Client
	engine  *engine.MockEngine
	loader  *configloader.MockConfigurationLoader
}

func newSensitiveTestRun(t *testing.T) *sensitiveTestRun {
	t.Helper()

	key, err := encryption.GenerateKey()
	require.NoError(t, err)
	provider, err := encryption.NewInMemoryKeyProvider(key)
	require.NoError(t, err)
	handler, err := encryption.NewSensitiveDataHandlerFromProvider(t.Context(), provider)
	require.NoError(t, err)

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	secret := &corev1.Secret{
		Name:      encryption.DefaultEncryptionKeySecretName,
		Namespace: encryption.RadiusNamespace,
		Data:      map[string][]byte{encryption.DefaultEncryptionKeySecretKey: mustKeyStoreJSON(t, key)},
	}

	mctrl := gomock.NewController(t)
	loader := configloader.NewMockConfigurationLoader(mctrl)
	loader.EXPECT().LoadConfiguration(gomock.Any(), gomock.Any()).Return(&recipes.Configuration{}, nil).AnyTimes()

	return &sensitiveTestRun{
		store:   inmemory.NewClient(),
		handler: handler,
		kube:    controllerfake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build(),
		engine:  engine.NewMockEngine(mctrl),
		loader:  loader,
	}
}

// save stores the resource the way the frontend does, with its password encrypted.
func (r *sensitiveTestRun) save(t *testing.T, state v1.SensitiveFieldsState, properties map[string]any) {
	t.Helper()

	properties["environment"] = TestEnvironmentID
	require.NoError(t, r.handler.EncryptSensitiveFields(properties, []string{"password", "token"}, TestResourceID))
	resource := &dynamicdm.DynamicResource{Properties: properties}
	resource.ID = TestResourceID
	resource.Type = TestResourceType
	resource.UpdatedAPIVersion = "2024-01-01"
	resource.SensitiveFieldsState = state
	require.NoError(t, r.store.Save(t.Context(), &database.Object{ID: TestResourceID, Data: resource}))
}

func (r *sensitiveTestRun) run(t *testing.T, sensitive bool) (ctrl.Result, error) {
	t.Helper()

	field := map[string]any{"type": "string", "nullable": true, "x-radius-sensitive": sensitive}
	ucpClient, err := testUCPClientFactory(map[string]any{"properties": map[string]any{"password": field, "token": field}})
	require.NoError(t, err)
	controller, err := NewCreateOrUpdateResource(
		ctrl.Options{DatabaseClient: r.store, UcpClient: ucpClient, KubeClient: r.kube},
		processors.ResourceProcessor[*dynamicdm.DynamicResource, dynamicdm.DynamicResource](&noopDynamicProcessor{}), r.engine, r.loader)
	require.NoError(t, err)
	return controller.Run(t.Context(), &ctrl.Request{OperationID: uuid.New(), ResourceID: TestResourceID})
}

type noopDynamicProcessor struct{}

func (*noopDynamicProcessor) Process(context.Context, *dynamicdm.DynamicResource, processors.Options) error {
	return nil
}

func (*noopDynamicProcessor) Delete(context.Context, *dynamicdm.DynamicResource, processors.Options) error {
	return nil
}

var sensitiveValuesRemoved = ctrl.NewFailedResult(v1.ErrorDetails{
	Code:    v1.CodeInternal,
	Message: ErrSensitiveValuesRemoved.Message,
})

// The process stops while the recipe runs, and the operation runs again from the same store.
func TestCreateOrUpdateResource_Run_InterruptedWithSensitiveFields(t *testing.T) {
	tests := []struct {
		name string
		// properties are the sensitive properties that the user set.
		properties map[string]any
		// unmarked reports that the schema no longer marks the fields as sensitive when the operation runs again.
		unmarked bool
		// rerun reports that the recipe runs again, with the same input as the first time.
		rerun bool
	}{
		{name: "value set", properties: map[string]any{"password": "p@ss"}},
		{name: "one of two values set", properties: map[string]any{"password": "p@ss", "token": nil}},
		{name: "empty value set", properties: map[string]any{"password": ""}},
		{name: "value set and field no longer sensitive", properties: map[string]any{"password": "p@ss"}, unmarked: true},
		{name: "no value set", properties: map[string]any{}, rerun: true},
		{name: "null set", properties: map[string]any{"password": nil}, rerun: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := newSensitiveTestRun(t)
			want := maps.Clone(tt.properties)
			want["environment"] = TestEnvironmentID
			run.save(t, v1.SensitiveFieldsStateEncrypted, tt.properties)

			const stopped = "the process stopped"
			run.engine.EXPECT().Execute(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, opts engine.ExecuteOptions) (*recipes.RecipeOutput, error) {
				require.Equal(t, want, opts.Recipe.Properties)
				panic(stopped)
			})
			require.PanicsWithValue(t, stopped, func() { _, _ = run.run(t, true) })

			if !tt.rerun {
				// The mock fails the test if the recipe runs again.
				result, err := run.run(t, !tt.unmarked)
				require.NoError(t, err)
				require.Equal(t, sensitiveValuesRemoved, result)
				return
			}

			run.engine.EXPECT().Execute(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, opts engine.ExecuteOptions) (*recipes.RecipeOutput, error) {
				require.Equal(t, want, opts.Recipe.Properties)
				return &recipes.RecipeOutput{}, nil
			})
			result, err := run.run(t, true)
			require.NoError(t, err)
			require.Equal(t, ctrl.Result{}, result)
		})
	}
}

// An older version saved the resource, without a sensitive fields state, and its operation runs after an upgrade.
func TestCreateOrUpdateResource_Run_SensitiveFieldsSavedByOlderVersion(t *testing.T) {
	t.Run("already redacted", func(t *testing.T) {
		run := newSensitiveTestRun(t)
		run.save(t, "", map[string]any{"password": nil})

		result, err := run.run(t, true)
		require.NoError(t, err)
		require.Equal(t, sensitiveValuesRemoved, result)
	})

	for name, properties := range map[string]map[string]any{
		"not redacted yet": {"password": "p@ss", "token": nil},
		"no value set":     {},
	} {
		t.Run(name, func(t *testing.T) {
			run := newSensitiveTestRun(t)
			want := maps.Clone(properties)
			want["environment"] = TestEnvironmentID
			run.save(t, "", properties)
			run.engine.EXPECT().Execute(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, opts engine.ExecuteOptions) (*recipes.RecipeOutput, error) {
				require.Equal(t, want, opts.Recipe.Properties)
				return &recipes.RecipeOutput{}, nil
			})

			result, err := run.run(t, true)
			require.NoError(t, err)
			require.Equal(t, ctrl.Result{}, result)
		})
	}
}

func TestCreateOrUpdateResource_Run_SensitiveMissingKey(t *testing.T) {
	mctrl := gomock.NewController(t)
	msc := database.NewMockClient(mctrl)
	eng := engine.NewMockEngine(mctrl)
	cfg := configloader.NewMockConfigurationLoader(mctrl)

	data := map[string]any{
		"name":              "tr",
		"type":              TestResourceType,
		"id":                TestResourceID,
		"location":          v1.LocationGlobal,
		"updatedApiVersion": "2024-01-01",
		"properties": map[string]any{
			"application":       TestApplicationID,
			"environment":       TestEnvironmentID,
			"provisioningState": "Accepted",
			"secret": map[string]any{
				"encrypted": "not-real",
				"nonce":     "not-real",
			},
			"recipe": map[string]any{
				"name": "test-recipe",
			},
		},
	}

	msc.EXPECT().
		Get(gomock.Any(), TestResourceID).
		Return(&database.Object{ID: TestResourceID, ETag: "etag-1", Data: data}, nil).
		Times(1)

	ucpClient, err := testUCPClientFactory(map[string]any{
		"properties": map[string]any{
			"secret": map[string]any{
				"type":               "string",
				"x-radius-sensitive": true,
			},
		},
	})
	require.NoError(t, err)

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	k8sClient := controllerfake.NewClientBuilder().WithScheme(scheme).Build()

	cfg.EXPECT().LoadConfiguration(gomock.Any(), gomock.Any()).Times(0)
	eng.EXPECT().Execute(gomock.Any(), gomock.Any()).Times(0)
	msc.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	opts := ctrl.Options{
		DatabaseClient: msc,
		UcpClient:      ucpClient,
		KubeClient:     k8sClient,
	}

	recipeCfg := &controllerconfig.RecipeControllerConfig{
		Engine:       eng,
		ConfigLoader: cfg,
	}

	ctrlr, err := NewCreateOrUpdateResource(opts, successProcessorReference, recipeCfg.Engine, recipeCfg.ConfigLoader)
	require.NoError(t, err)

	res, err := ctrlr.Run(t.Context(), &ctrl.Request{
		OperationID:      uuid.New(),
		OperationType:    "APPLICATIONS.TEST/TESTRESOURCES|PUT",
		ResourceID:       TestResourceID,
		CorrelationID:    uuid.New().String(),
		OperationTimeout: &ctrl.DefaultAsyncOperationTimeout,
	})
	require.Error(t, err)
	require.Equal(t, v1.ProvisioningStateFailed, res.ProvisioningState())
	require.False(t, res.Requeue)
}

func testUCPClientFactory(schema map[string]any) (*v20231001preview.ClientFactory, error) {
	apiVersionsServer := fake.APIVersionsServer{
		Get: func(ctx context.Context, planeName string, resourceProviderName string, resourceTypeName string, apiVersionName string, options *v20231001preview.APIVersionsClientGetOptions) (resp azfake.Responder[v20231001preview.APIVersionsClientGetResponse], errResp azfake.ErrorResponder) {
			response := v20231001preview.APIVersionsClientGetResponse{
				Properties: &v20231001preview.APIVersionProperties{
					Schema: schema,
				},
			}
			resp.SetResponse(http.StatusOK, response, nil)
			return
		},
	}

	return v20231001preview.NewClientFactory(&aztoken.AnonymousCredential{}, &armpolicy.ClientOptions{
		Transport: fake.NewAPIVersionsServerTransport(&apiVersionsServer),
	})
}

func mustKeyStoreJSON(t *testing.T, key []byte) []byte {
	keyStore := encryption.KeyStore{
		CurrentVersion: 1,
		Keys: map[string]encryption.KeyData{
			"1": {
				Key:       base64.StdEncoding.EncodeToString(key),
				Version:   1,
				CreatedAt: "2026-01-01T00:00:00Z",
				ExpiresAt: "2026-12-31T00:00:00Z",
			},
		},
	}

	bytes, err := json.Marshal(keyStore)
	require.NoError(t, err)
	return bytes
}

func TestCreateOrUpdateResource_Run_SensitiveNilKubeClient(t *testing.T) {
	// When sensitive fields are detected but KubeClient is nil, the controller
	// must fail immediately. Per design: no retry (Requeue: false), and recipe
	// execution must not proceed.
	mctrl := gomock.NewController(t)
	msc := database.NewMockClient(mctrl)
	eng := engine.NewMockEngine(mctrl)
	cfg := configloader.NewMockConfigurationLoader(mctrl)

	data := map[string]any{
		"name":              "tr",
		"type":              TestResourceType,
		"id":                TestResourceID,
		"location":          v1.LocationGlobal,
		"updatedApiVersion": "2024-01-01",
		"properties": map[string]any{
			"application":       TestApplicationID,
			"environment":       TestEnvironmentID,
			"provisioningState": "Accepted",
			"secret":            "value-does-not-matter",
			"recipe": map[string]any{
				"name": "test-recipe",
			},
		},
	}

	msc.EXPECT().
		Get(gomock.Any(), TestResourceID).
		Return(&database.Object{ID: TestResourceID, ETag: "etag-1", Data: data}, nil).
		Times(1)

	ucpClient, err := testUCPClientFactory(map[string]any{
		"properties": map[string]any{
			"secret": map[string]any{
				"type":               "string",
				"x-radius-sensitive": true,
			},
		},
	})
	require.NoError(t, err)

	// Nothing downstream should execute
	cfg.EXPECT().LoadConfiguration(gomock.Any(), gomock.Any()).Times(0)
	eng.EXPECT().Execute(gomock.Any(), gomock.Any()).Times(0)
	msc.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	opts := ctrl.Options{
		DatabaseClient: msc,
		UcpClient:      ucpClient,
		KubeClient:     nil, // deliberately nil
	}

	recipeCfg := &controllerconfig.RecipeControllerConfig{
		Engine:       eng,
		ConfigLoader: cfg,
	}

	ctrlr, err := NewCreateOrUpdateResource(opts, successProcessorReference, recipeCfg.Engine, recipeCfg.ConfigLoader)
	require.NoError(t, err)

	res, err := ctrlr.Run(t.Context(), &ctrl.Request{
		OperationID:      uuid.New(),
		OperationType:    "APPLICATIONS.TEST/TESTRESOURCES|PUT",
		ResourceID:       TestResourceID,
		CorrelationID:    uuid.New().String(),
		OperationTimeout: &ctrl.DefaultAsyncOperationTimeout,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "kubernetes client not configured")
	require.Equal(t, v1.ProvisioningStateFailed, res.ProvisioningState())
	require.False(t, res.Requeue)
}

func TestCreateOrUpdateResource_Run_SensitiveRedactionSaveFails(t *testing.T) {
	// When the redaction save fails, the controller must return a non-retryable
	// failed result and must NOT proceed to recipe execution.  Per design:
	// users must resubmit with fresh credentials.
	mctrl := gomock.NewController(t)
	msc := database.NewMockClient(mctrl)
	eng := engine.NewMockEngine(mctrl)
	cfg := configloader.NewMockConfigurationLoader(mctrl)

	key, err := encryption.GenerateKey()
	require.NoError(t, err)

	provider, err := encryption.NewInMemoryKeyProvider(key)
	require.NoError(t, err)

	handler, err := encryption.NewSensitiveDataHandlerFromProvider(t.Context(), provider)
	require.NoError(t, err)

	properties := map[string]any{
		"application":       TestApplicationID,
		"environment":       TestEnvironmentID,
		"provisioningState": "Accepted",
		"secret":            "save-failure-secret",
		"recipe": map[string]any{
			"name": "test-recipe",
		},
		"status": map[string]any{
			"outputResources": []map[string]any{},
		},
	}

	err = handler.EncryptSensitiveFields(properties, []string{"secret"}, TestResourceID)
	require.NoError(t, err)

	data := map[string]any{
		"name":              "tr",
		"type":              TestResourceType,
		"id":                TestResourceID,
		"location":          v1.LocationGlobal,
		"updatedApiVersion": "2024-01-01",
		"properties":        properties,
	}

	msc.EXPECT().
		Get(gomock.Any(), TestResourceID).
		Return(&database.Object{ID: TestResourceID, ETag: "etag-1", Data: data}, nil).
		Times(1)

	ucpClient, err := testUCPClientFactory(map[string]any{
		"properties": map[string]any{
			"secret": map[string]any{
				"type":               "string",
				"x-radius-sensitive": true,
			},
		},
	})
	require.NoError(t, err)

	secret := &corev1.Secret{
		Name:      encryption.DefaultEncryptionKeySecretName,
		Namespace: encryption.RadiusNamespace,
		Data: map[string][]byte{
			encryption.DefaultEncryptionKeySecretKey: mustKeyStoreJSON(t, key),
		},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	k8sClient := controllerfake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()

	saveErr := errors.New("database unavailable")
	// The single Save call is the redaction save — verify the payload has nil
	// for the sensitive field (no plaintext leaked) before returning the error.
	msc.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, obj *database.Object, _ ...database.SaveOptions) error {
			props, err := resourceutil.GetPropertiesFromResource(obj.Data)
			require.NoError(t, err)
			require.Nil(t, props["secret"], "plaintext must never appear in the save payload")
			return saveErr
		},
	).Times(1)

	// Recipe and config must never execute
	cfg.EXPECT().LoadConfiguration(gomock.Any(), gomock.Any()).Times(0)
	eng.EXPECT().Execute(gomock.Any(), gomock.Any()).Times(0)

	opts := ctrl.Options{
		DatabaseClient: msc,
		UcpClient:      ucpClient,
		KubeClient:     k8sClient,
	}

	recipeCfg := &controllerconfig.RecipeControllerConfig{
		Engine:       eng,
		ConfigLoader: cfg,
	}

	ctrlr, err := NewCreateOrUpdateResource(opts, successProcessorReference, recipeCfg.Engine, recipeCfg.ConfigLoader)
	require.NoError(t, err)

	res, err := ctrlr.Run(t.Context(), &ctrl.Request{
		OperationID:      uuid.New(),
		OperationType:    "APPLICATIONS.TEST/TESTRESOURCES|PUT",
		ResourceID:       TestResourceID,
		CorrelationID:    uuid.New().String(),
		OperationTimeout: &ctrl.DefaultAsyncOperationTimeout,
	})
	require.Error(t, err)
	require.Equal(t, v1.ProvisioningStateFailed, res.ProvisioningState())
	require.False(t, res.Requeue)
}

func TestCreateOrUpdateResource_Run_SensitiveMultipleFields(t *testing.T) {
	// Two sensitive fields at different nesting depths: a top-level "secret" and
	// a nested "credentials.password".  Validates:
	//   - Both fields are nil in both the redaction save and the final save
	//   - The recipe engine receives both decrypted values
	mctrl := gomock.NewController(t)
	msc := database.NewMockClient(mctrl)
	eng := engine.NewMockEngine(mctrl)
	cfg := configloader.NewMockConfigurationLoader(mctrl)

	key, err := encryption.GenerateKey()
	require.NoError(t, err)

	provider, err := encryption.NewInMemoryKeyProvider(key)
	require.NoError(t, err)

	handler, err := encryption.NewSensitiveDataHandlerFromProvider(t.Context(), provider)
	require.NoError(t, err)

	properties := map[string]any{
		"application":       TestApplicationID,
		"environment":       TestEnvironmentID,
		"provisioningState": "Accepted",
		"secret":            "secret-value",
		"credentials": map[string]any{
			"password": "password-value",
		},
		"recipe": map[string]any{
			"name": "test-recipe",
			"parameters": map[string]any{
				"p1": "v1",
			},
		},
		"status": map[string]any{
			"outputResources": []map[string]any{},
		},
	}

	err = handler.EncryptSensitiveFields(properties, []string{"secret", "credentials.password"}, TestResourceID)
	require.NoError(t, err)

	data := map[string]any{
		"name":              "tr",
		"type":              TestResourceType,
		"id":                TestResourceID,
		"location":          v1.LocationGlobal,
		"updatedApiVersion": "2024-01-01",
		"properties":        properties,
	}

	msc.EXPECT().
		Get(gomock.Any(), TestResourceID).
		Return(&database.Object{ID: TestResourceID, ETag: "etag-1", Data: data}, nil).
		Times(1)

	ucpClient, err := testUCPClientFactory(map[string]any{
		"properties": map[string]any{
			"secret": map[string]any{
				"type":               "string",
				"x-radius-sensitive": true,
			},
			"credentials": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"password": map[string]any{
						"type":               "string",
						"x-radius-sensitive": true,
					},
				},
			},
		},
	})
	require.NoError(t, err)

	secret := &corev1.Secret{
		Name:      encryption.DefaultEncryptionKeySecretName,
		Namespace: encryption.RadiusNamespace,
		Data: map[string][]byte{
			encryption.DefaultEncryptionKeySecretKey: mustKeyStoreJSON(t, key),
		},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	k8sClient := controllerfake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()

	configuration := &recipes.Configuration{
		Runtime: recipes.RuntimeConfiguration{
			Kubernetes: &recipes.KubernetesRuntime{
				Namespace:            "test-namespace",
				EnvironmentNamespace: "test-env-namespace",
			},
		},
	}

	assertBothFieldsRedacted := func(obj *database.Object) {
		props, err := resourceutil.GetPropertiesFromResource(obj.Data)
		require.NoError(t, err)
		require.Nil(t, props["secret"], "secret must be nil in DB")
		creds, ok := props["credentials"].(map[string]any)
		require.True(t, ok, "credentials must be a map")
		require.Nil(t, creds["password"], "credentials.password must be nil in DB")
	}

	redactionSave := msc.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, obj *database.Object, _ ...database.SaveOptions) error {
			assertBothFieldsRedacted(obj)
			obj.Metadata.ETag = "etag-2"
			return nil
		},
	)

	finalSave := msc.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, obj *database.Object, _ ...database.SaveOptions) error {
			assertBothFieldsRedacted(obj)
			return nil
		},
	)

	engExecute := eng.EXPECT().Execute(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, opts engine.ExecuteOptions) (*recipes.RecipeOutput, error) {
			// Recipe must receive ALL decrypted values
			require.Equal(t, "secret-value", opts.BaseOptions.Recipe.Properties["secret"])
			creds, ok := opts.BaseOptions.Recipe.Properties["credentials"].(map[string]any)
			require.True(t, ok, "recipe must receive credentials map")
			require.Equal(t, "password-value", creds["password"])
			return &recipes.RecipeOutput{}, nil
		},
	)

	gomock.InOrder(
		redactionSave,
		cfg.EXPECT().LoadConfiguration(gomock.Any(), recipes.ResourceMetadata{EnvironmentID: TestEnvironmentID, ApplicationID: TestApplicationID, ResourceID: TestResourceID}).Return(configuration, nil),
		engExecute,
		finalSave,
	)

	opts := ctrl.Options{
		DatabaseClient: msc,
		UcpClient:      ucpClient,
		KubeClient:     k8sClient,
	}

	recipeCfg := &controllerconfig.RecipeControllerConfig{
		Engine:       eng,
		ConfigLoader: cfg,
	}

	ctrlr, err := NewCreateOrUpdateResource(opts, successProcessorReference, recipeCfg.Engine, recipeCfg.ConfigLoader)
	require.NoError(t, err)

	res, err := ctrlr.Run(t.Context(), &ctrl.Request{
		OperationID:      uuid.New(),
		OperationType:    "APPLICATIONS.TEST/TESTRESOURCES|PUT",
		ResourceID:       TestResourceID,
		CorrelationID:    uuid.New().String(),
		OperationTimeout: &ctrl.DefaultAsyncOperationTimeout,
	})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, res)
}

func pendingTestResource(pending ...string) *TestResource {
	return &TestResource{
		BaseResource: v1.BaseResource{ID: TestResourceID, Type: TestResourceType},
		Properties: TestResourceProperties{
			BasicResourceProperties: rpv1.BasicResourceProperties{
				Environment: TestEnvironmentID,
				Application: TestApplicationID,
				Status:      rpv1.ResourceStatus{PendingRecipeDeployments: pending},
			},
			Recipe: portableresources.ResourceRecipe{Name: "test-recipe"},
		},
	}
}

// TestCreateOrUpdateResource_Run_RedeployClearsResolvedPendingDeployments covers a failed deployment followed by a
// successful redeploy and a delete: the delete must no longer depend on the failed deployment.
func TestCreateOrUpdateResource_Run_RedeployClearsResolvedPendingDeployments(t *testing.T) {
	mctrl := gomock.NewController(t)
	db := database.NewMockClient(mctrl)
	eng := engine.NewMockEngine(mctrl)
	cfg := configloader.NewMockConfigurationLoader(mctrl)
	resource := pendingTestResource("lost-deployment", "unreachable-deployment")

	db.EXPECT().Get(gomock.Any(), TestResourceID).Return(&database.Object{Data: resource, ETag: "etag"}, nil)
	cfg.EXPECT().LoadConfiguration(gomock.Any(), gomock.Any()).Return(&recipes.Configuration{}, nil).Times(2)
	eng.EXPECT().Execute(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, opts engine.ExecuteOptions) (*recipes.RecipeOutput, error) {
		require.Equal(t, []string{"lost-deployment", "unreachable-deployment"}, opts.PendingDeployments)
		return &recipes.RecipeOutput{Resources: []string{newOutputResourceResourceID}, ResolvedPendingDeployments: []string{"lost-deployment"}}, nil
	})
	var saved *TestResource
	db.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, object *database.Object, _ ...database.SaveOptions) error {
		saved = object.Data.(*TestResource)
		return nil
	})
	create, err := NewCreateOrUpdateResource(ctrl.Options{DatabaseClient: db}, successProcessorReference, eng, cfg)
	require.NoError(t, err)
	_, err = create.Run(t.Context(), &ctrl.Request{ResourceID: TestResourceID})
	require.NoError(t, err)
	require.Equal(t, []string{"unreachable-deployment"}, saved.Properties.Status.PendingRecipeDeployments)

	saved.Properties.Status.PendingRecipeDeployments = nil
	db.EXPECT().Get(gomock.Any(), TestResourceID).Return(&database.Object{Metadata: database.Metadata{ETag: "redeployed-etag"}, Data: saved}, nil)
	eng.EXPECT().Delete(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, opts engine.DeleteOptions) error {
		require.Empty(t, opts.PendingDeployments)
		return nil
	})
	db.EXPECT().Delete(gomock.Any(), TestResourceID, gomock.Any()).DoAndReturn(func(_ context.Context, _ string, opts ...database.DeleteOptions) error {
		require.Equal(t, "redeployed-etag", database.NewDeleteConfig(opts...).ETag)
		return nil
	})
	remove, err := NewDeleteResource(ctrl.Options{DatabaseClient: db}, successProcessorReference, eng, cfg)
	require.NoError(t, err)
	result, err := remove.Run(t.Context(), &ctrl.Request{ResourceID: TestResourceID})
	require.NoError(t, err)
	require.Nil(t, result.Properties)
}

func TestRetainFailedRecipeOutput_ClearsResolvedPendingDeployments(t *testing.T) {
	resource := pendingTestResource("recovered-deployment", "unreachable-deployment")
	require.NoError(t, retainFailedRecipeOutput(resource, &recipes.RecipeOutput{
		Resources:                  []string{newOutputResourceResourceID},
		PendingDeploymentID:        "latest-deployment",
		ResolvedPendingDeployments: []string{"recovered-deployment"},
	}))
	require.Equal(t, []string{"unreachable-deployment", "latest-deployment"}, resource.Properties.Status.PendingRecipeDeployments)
	require.Len(t, resource.OutputResources(), 1)
}

func TestKeepUndeletedOutputResources_KeepsRecoveredResources(t *testing.T) {
	resource := pendingTestResource()
	previous := rpv1.OutputResource{ID: resources.MustParse(oldOutputResourceResourceID), RadiusManaged: new(true)}
	keepUndeletedOutputResources(resource, []rpv1.OutputResource{previous}, []string{oldOutputResourceResourceID, newOutputResourceResourceID, "invalid"})
	outputs := resource.OutputResources()
	require.Len(t, outputs, 2)
	require.Equal(t, previous, outputs[0])
	require.Equal(t, newOutputResourceResourceID, outputs[1].ID.String())
	require.True(t, outputs[1].IsRadiusManaged())
}

func TestDeleteResource_Run_ReportsSkippedRecipeDeployments(t *testing.T) {
	for _, tt := range []struct {
		name    string
		force   bool
		persist []string
		skipped []string
	}{
		{name: "forced delete reports what the driver skipped", force: true, persist: []string{"lost-deployment"}, skipped: []string{"lost-deployment"}},
		{name: "forced delete that recovers nothing reports every pending deployment", force: true, skipped: []string{"lost-deployment", "recoverable-deployment"}},
		{name: "delete that recovers everything reports nothing", persist: []string{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mctrl := gomock.NewController(t)
			db := database.NewMockClient(mctrl)
			eng := engine.NewMockEngine(mctrl)
			cfg := configloader.NewMockConfigurationLoader(mctrl)
			db.EXPECT().Get(gomock.Any(), TestResourceID).Return(&database.Object{Data: pendingTestResource("lost-deployment", "recoverable-deployment"), ETag: "etag"}, nil)
			// A save replaces the ETag, so the final delete must use the latest one.
			latestETag := "etag"
			db.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, obj *database.Object, opts ...database.SaveOptions) error {
				require.Equal(t, latestETag, database.NewSaveConfig(opts...).ETag)
				latestETag = "etag-after-cleanup"
				obj.ETag = latestETag
				return nil
			}).AnyTimes()
			cfg.EXPECT().LoadConfiguration(gomock.Any(), gomock.Any()).Return(&recipes.Configuration{}, nil)
			eng.EXPECT().Delete(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, opts engine.DeleteOptions) error {
				require.Equal(t, tt.force, opts.Force)
				if tt.persist != nil {
					return opts.PersistCleanup(ctx, nil, tt.persist)
				}
				return nil
			})
			db.EXPECT().Delete(gomock.Any(), TestResourceID, gomock.Any()).DoAndReturn(func(_ context.Context, _ string, opts ...database.DeleteOptions) error {
				require.Equal(t, latestETag, database.NewDeleteConfig(opts...).ETag)
				return nil
			})
			processor := &forceRecordingProcessor{}
			remove, err := NewDeleteResource(ctrl.Options{DatabaseClient: db}, processors.ResourceProcessor[*TestResource, TestResource](processor), eng, cfg)
			require.NoError(t, err)

			result, err := remove.Run(t.Context(), &ctrl.Request{ResourceID: TestResourceID, Force: tt.force})
			require.Equal(t, []bool{tt.force}, processor.forced)
			require.NoError(t, err)
			require.Equal(t, v1.ProvisioningStateSucceeded, result.ProvisioningState())
			if tt.skipped == nil {
				require.Nil(t, result.Properties)
			} else {
				require.Equal(t, map[string]any{SkippedRecipeDeploymentsProperty: tt.skipped}, result.Properties)
			}
		})
	}
}

// forceRecordingProcessor records the Force option of each Delete call.
type forceRecordingProcessor struct {
	SuccessProcessor
	forced []bool
}

func (p *forceRecordingProcessor) Delete(_ context.Context, _ *TestResource, options processors.Options) error {
	p.forced = append(p.forced, options.Force)
	return nil
}
