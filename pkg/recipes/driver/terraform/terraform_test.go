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

package terraform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"uuid"

	tfjson "github.com/hashicorp/terraform-json"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/recipes"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
	gomock "go.uber.org/mock/gomock"

	"github.com/radius-project/radius/pkg/recipes/driver"
	"github.com/radius-project/radius/pkg/recipes/paramresolver"
	"github.com/radius-project/radius/pkg/recipes/terraform"
	recipes_util "github.com/radius-project/radius/pkg/recipes/util"
	"github.com/stretchr/testify/require"
)

func setup(t *testing.T) (terraform.MockTerraformExecutor, terraformDriver) {
	ctrl := gomock.NewController(t)
	tfExecutor := terraform.NewMockTerraformExecutor(ctrl)

	driver := terraformDriver{tfExecutor, TerraformOptions{Path: t.TempDir()}}

	return *tfExecutor, driver
}

func TestTerraformRecoveryDoesNotStartAnotherApply(t *testing.T) {
	t.Parallel()
	// A nil executor would panic if recovery accidentally attempted Deploy.
	d := &terraformDriver{}
	output, err := d.Execute(t.Context(), driver.ExecuteOptions{BaseOptions: driver.BaseOptions{
		Recipe: recipes.ResourceMetadata{ExecutionID: "interrupted", RecoverExecution: true},
	}})
	require.Nil(t, output)
	require.ErrorContains(t, err, "no operation-specific completion or process-quiescence proof")
}

func buildTestInputs() (recipes.Configuration, recipes.ResourceMetadata, recipes.EnvironmentDefinition) {
	envConfig := recipes.Configuration{
		Providers: datamodel.Providers{
			Azure: datamodel.ProvidersAzure{
				Scope: "scope",
			},
			AWS: datamodel.ProvidersAWS{
				Scope: "/planes/aws/aws/accounts/179022619019/regions/us-east-2",
			},
		},
	}

	recipeMetadata := recipes.ResourceMetadata{
		Name:          "redis-azure",
		ApplicationID: "/planes/radius/local/resourcegroups/test-rg/providers/applications.core/applications/app1",
		EnvironmentID: "/planes/radius/local/resourcegroups/test-rg/providers/applications.core/environments/env1",
		ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/applications.datastores/rediscaches/test-redis-recipe",
		Parameters: map[string]any{
			"redis_cache_name": "redis-test",
		},
	}

	envRecipe := recipes.EnvironmentDefinition{
		Name:            "redis-azure",
		Driver:          recipes.TemplateKindBicep,
		TemplatePath:    "Azure/redis/azurerm",
		ResourceType:    "Applications.Datastores/redisCaches",
		TemplateVersion: "1.0",
	}

	return envConfig, recipeMetadata, envRecipe
}

func verifyDirectoryCleanup(t *testing.T, tfRootDirPath string, armOperationID string) {
	directories, err := os.ReadDir(tfRootDirPath)
	require.NoError(t, err)
	for _, dir := range directories {
		if dir.IsDir() {
			require.False(t, strings.HasPrefix(dir.Name(), armOperationID), "Expected directory %s to be removed, but it still exists", dir.Name())
		}
	}
}

func Test_Terraform_Execute_Success(t *testing.T) {
	ctx := t.Context()
	armCtx := &v1.ARMRequestContext{
		OperationID: uuid.New(),
	}
	ctx = v1.WithARMRequestContext(ctx, armCtx)

	tfExecutor, tfDriver := setup(t)
	envConfig, recipeMetadata, envRecipe := buildTestInputs()

	expectedOutput := &recipes.RecipeOutput{
		Values: map[string]any{
			"host": "myrediscache.redis.cache.windows.net",
			"port": float64(6379),
		},
		Secrets:   map[string]any{},
		Resources: []string{},
		Status: &rpv1.RecipeStatus{
			TemplateKind:    recipes.TemplateKindTerraform,
			TemplatePath:    "Azure/redis/azurerm",
			TemplateVersion: "1.0",
		},
	}

	expectedTFState := &tfjson.State{
		Values: &tfjson.StateValues{
			Outputs: map[string]*tfjson.StateOutput{
				recipes.ResultPropertyName: {
					Value: map[string]any{
						"values": map[string]any{
							"host": "myrediscache.redis.cache.windows.net",
							"port": json.Number("6379"),
						},
					},
				},
			},
		},
	}

	tfExecutor.EXPECT().Deploy(ctx, gomock.Any()).Times(1).Return(expectedTFState, nil)

	recipeOutput, err := tfDriver.Execute(ctx, driver.ExecuteOptions{
		Configuration: envConfig,
		Recipe:        recipeMetadata,
		Definition:    envRecipe,
	})
	require.NoError(t, err)
	require.Equal(t, expectedOutput, recipeOutput)
	verifyDirectoryCleanup(t, tfDriver.options.Path, armCtx.OperationID.String())
}

func Test_Terraform_Execute_DeploymentFailure(t *testing.T) {
	ctx := t.Context()
	armCtx := &v1.ARMRequestContext{
		OperationID: uuid.New(),
	}
	ctx = v1.WithARMRequestContext(ctx, armCtx)

	tfExecutor, tfDriver := setup(t)
	envConfig, recipeMetadata, envRecipe := buildTestInputs()
	recipeError := recipes.RecipeError{
		ErrorDetails: v1.ErrorDetails{
			Code:    recipes.RecipeDeploymentFailed,
			Message: "Failed to deploy terraform module",
		},
		DeploymentStatus: "executionError",
	}
	tfExecutor.EXPECT().Deploy(ctx, gomock.Any()).Times(1).Return(nil, errors.New("Failed to deploy terraform module"))

	_, err := tfDriver.Execute(ctx, driver.ExecuteOptions{
		Configuration: envConfig,
		Recipe:        recipeMetadata,
		Definition:    envRecipe,
	})
	require.Error(t, err)
	require.Equal(t, err, &recipeError)
	verifyDirectoryCleanup(t, tfDriver.options.Path, armCtx.OperationID.String())
}

func Test_Terraform_Execute_InvalidOutputMapping(t *testing.T) {
	invalidMappingErr := recipes_util.ValidateOutputsMapping(
		"redis-azure",
		"Applications.Datastores/redisCaches",
		[]string{"endpoint"},
		map[string]string{"host": "missing"},
		nil)
	require.Error(t, invalidMappingErr)

	tests := []struct {
		name           string
		executionError error
		expectedCode   string
		expectedStatus recipes_util.RecipeDeploymentStatus
	}{
		{
			name:           "classifies OutputMappingError as setup error",
			executionError: invalidMappingErr,
			expectedCode:   recipes.InvalidRecipeOutputs,
			expectedStatus: recipes_util.RecipeSetupError,
		},
		{
			name:           "does not classify plain error with same message as setup error",
			executionError: errors.New(invalidMappingErr.Error()),
			expectedCode:   recipes.RecipeDeploymentFailed,
			expectedStatus: recipes_util.ExecutionError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			armCtx := &v1.ARMRequestContext{
				OperationID: uuid.New(),
			}
			ctx = v1.WithARMRequestContext(ctx, armCtx)

			tfExecutor, tfDriver := setup(t)
			envConfig, recipeMetadata, envRecipe := buildTestInputs()
			envRecipe.Outputs = map[string]string{"host": "missing"}

			tfExecutor.EXPECT().Deploy(ctx, gomock.Any()).Times(1).Return(nil, tt.executionError)

			output, err := tfDriver.Execute(ctx, driver.ExecuteOptions{
				Configuration: envConfig,
				Recipe:        recipeMetadata,
				Definition:    envRecipe,
			})

			require.Nil(t, output)
			require.Equal(t, &recipes.RecipeError{
				ErrorDetails: v1.ErrorDetails{
					Code:    tt.expectedCode,
					Message: invalidMappingErr.Error(),
				},
				DeploymentStatus: tt.expectedStatus,
			}, err)
			verifyDirectoryCleanup(t, tfDriver.options.Path, armCtx.OperationID.String())
		})
	}
}

func Test_Terraform_Execute_UnresolvedParameterExpression(t *testing.T) {
	ctx := t.Context()
	armCtx := &v1.ARMRequestContext{
		OperationID: uuid.New(),
	}
	ctx = v1.WithARMRequestContext(ctx, armCtx)

	tfExecutor, tfDriver := setup(t)
	envConfig, recipeMetadata, envRecipe := buildTestInputs()

	resolutionErr := &paramresolver.ResolutionError{Errors: []error{errors.New(`parameter "name": unresolved expression {{context.resource.unknown}}: unknown context path "context.resource.unknown"`)}}
	tfExecutor.EXPECT().Deploy(ctx, gomock.Any()).Times(1).Return(nil, fmt.Errorf("wrapped: %w", resolutionErr))

	output, err := tfDriver.Execute(ctx, driver.ExecuteOptions{
		Configuration: envConfig,
		Recipe:        recipeMetadata,
		Definition:    envRecipe,
	})

	require.Nil(t, output)
	require.Equal(t, &recipes.RecipeError{
		ErrorDetails: v1.ErrorDetails{
			Code:    recipes.RecipeDeploymentFailed,
			Message: "wrapped: " + resolutionErr.Error(),
		},
		DeploymentStatus: recipes_util.ExecutionError,
	}, err)
	verifyDirectoryCleanup(t, tfDriver.options.Path, armCtx.OperationID.String())
}

func Test_Terraform_Execute_OutputsFailure(t *testing.T) {
	ctx := t.Context()
	armCtx := &v1.ARMRequestContext{
		OperationID: uuid.New(),
	}
	ctx = v1.WithARMRequestContext(ctx, armCtx)

	tfExecutor, tfDriver := setup(t)
	envConfig, recipeMetadata, envRecipe := buildTestInputs()

	expectedTFState := &tfjson.State{
		Values: &tfjson.StateValues{
			Outputs: map[string]*tfjson.StateOutput{
				recipes.ResultPropertyName: {
					Value: map[string]any{
						"values": map[string]any{
							"host": "myrediscache.redis.cache.windows.net",
							"port": json.Number("6379"),
						},
						"invalid": "invalid field",
					},
				},
			},
		},
	}
	recipeError := recipes.RecipeError{
		ErrorDetails: v1.ErrorDetails{
			Code:    recipes.InvalidRecipeOutputs,
			Message: "failed to read the recipe output \"result\": json: unknown field \"invalid\"",
		},
		DeploymentStatus: "executionError",
	}
	tfExecutor.EXPECT().Deploy(ctx, gomock.Any()).Times(1).Return(expectedTFState, nil)

	_, err := tfDriver.Execute(ctx, driver.ExecuteOptions{
		Configuration: envConfig,
		Recipe:        recipeMetadata,
		Definition:    envRecipe,
	})
	require.Error(t, err)
	require.Equal(t, err, &recipeError)
	verifyDirectoryCleanup(t, tfDriver.options.Path, armCtx.OperationID.String())
}

func Test_Terraform_Execute_EmptyPath(t *testing.T) {
	_, tfDriver := setup(t)
	tfDriver.options.Path = ""
	envConfig, recipeMetadata, envRecipe := buildTestInputs()
	expErr := recipes.RecipeError{
		ErrorDetails: v1.ErrorDetails{
			Code:    recipes.RecipeDeploymentFailed,
			Message: "path is a required option for Terraform driver",
		},
		DeploymentStatus: "setupError",
	}

	_, err := tfDriver.Execute(t.Context(), driver.ExecuteOptions{
		Configuration: envConfig,
		Recipe:        recipeMetadata,
		Definition:    envRecipe,
	})
	require.Error(t, err)
	require.Equal(t, err, &expErr)
}

func Test_Terraform_Execute_EmptyOperationID_Success(t *testing.T) {
	ctx := t.Context()
	ctx = v1.WithARMRequestContext(ctx, &v1.ARMRequestContext{})

	tfExecutor, tfDriver := setup(t)
	envConfig, recipeMetadata, envRecipe := buildTestInputs()
	expectedOutput := &recipes.RecipeOutput{
		Values: map[string]any{
			"host": "myrediscache.redis.cache.windows.net",
			"port": float64(6379),
		},
		Secrets:   map[string]any{},
		Resources: []string{},
		Status: &rpv1.RecipeStatus{
			TemplateKind:    recipes.TemplateKindTerraform,
			TemplatePath:    "Azure/redis/azurerm",
			TemplateVersion: "1.0",
		},
	}

	expectedTFState := &tfjson.State{
		Values: &tfjson.StateValues{
			Outputs: map[string]*tfjson.StateOutput{
				recipes.ResultPropertyName: {
					Value: map[string]any{
						"values": map[string]any{
							"host": "myrediscache.redis.cache.windows.net",
							"port": json.Number("6379"),
						},
					},
				},
			},
		},
	}

	tfExecutor.EXPECT().
		Deploy(ctx, gomock.Any()).
		Times(1).
		Return(expectedTFState, nil)

	recipeOutput, err := tfDriver.Execute(ctx, driver.ExecuteOptions{
		Configuration: envConfig,
		Recipe:        recipeMetadata,
		Definition:    envRecipe,
	})
	require.NoError(t, err)
	require.Equal(t, expectedOutput, recipeOutput)
}

func Test_Terraform_Execute_MissingARMRequestContext_Panics(t *testing.T) {
	ctx := t.Context()
	// Do not add ARMRequestContext to the context

	_, tfDriver := setup(t)
	envConfig, recipeMetadata, envRecipe := buildTestInputs()

	require.Panics(t, func() {
		_, _ = tfDriver.Execute(ctx, driver.ExecuteOptions{
			Configuration: envConfig,
			Recipe:        recipeMetadata,
			Definition:    envRecipe,
		})
	})
}

func TestTerraformDriver_GetRecipeMetadata_Success(t *testing.T) {
	ctx := t.Context()
	armCtx := &v1.ARMRequestContext{
		OperationID: uuid.New(),
	}
	ctx = v1.WithARMRequestContext(ctx, armCtx)

	tfExecutor, tfDriver := setup(t)
	envConfig, _, envRecipe := buildTestInputs()

	expectedOutput := map[string]any{
		"parameters": map[string]any{
			"redis_cache_name": "redis-test",
		},
	}
	tfExecutor.EXPECT().GetRecipeMetadata(ctx, gomock.Any()).Times(1).DoAndReturn(
		func(_ context.Context, options terraform.Options) (map[string]any, error) {
			// The environment configuration is required to add provider alias placeholders before the module download.
			require.NotNil(t, options.EnvConfig)
			require.Equal(t, envConfig, *options.EnvConfig)
			require.Equal(t, envRecipe, *options.EnvRecipe)
			return expectedOutput, nil
		})

	recipeData, err := tfDriver.GetRecipeMetadata(ctx, driver.BaseOptions{
		Recipe:        recipes.ResourceMetadata{},
		Definition:    envRecipe,
		Configuration: envConfig,
	})
	require.NoError(t, err)
	require.Equal(t, expectedOutput, recipeData)
	verifyDirectoryCleanup(t, tfDriver.options.Path, armCtx.OperationID.String())
}

func Test_Terraform_GetRecipeMetadata_EmptyPath(t *testing.T) {
	_, tfDriver := setup(t)
	tfDriver.options.Path = ""
	_, _, envRecipe := buildTestInputs()

	expErr := recipes.RecipeError{
		ErrorDetails: v1.ErrorDetails{
			Code:    recipes.RecipeGetMetadataFailed,
			Message: "path is a required option for Terraform driver",
		},
	}

	_, err := tfDriver.GetRecipeMetadata(t.Context(), driver.BaseOptions{
		Recipe:     recipes.ResourceMetadata{},
		Definition: envRecipe,
	})
	require.Error(t, err)
	require.Equal(t, err, &expErr)
}

func TestTerraformDriver_GetRecipeMetadata_Failure(t *testing.T) {
	ctx := t.Context()
	armCtx := &v1.ARMRequestContext{
		OperationID: uuid.New(),
	}
	ctx = v1.WithARMRequestContext(ctx, armCtx)

	tfExecutor, tfDriver := setup(t)
	_, _, envRecipe := buildTestInputs()

	expErr := recipes.RecipeError{
		ErrorDetails: v1.ErrorDetails{
			Code:    recipes.RecipeGetMetadataFailed,
			Message: "Failed to download module",
		},
	}
	tfExecutor.EXPECT().GetRecipeMetadata(ctx, gomock.Any()).Times(1).Return(nil, errors.New("Failed to download module"))

	_, err := tfDriver.GetRecipeMetadata(ctx, driver.BaseOptions{
		Recipe:     recipes.ResourceMetadata{},
		Definition: envRecipe,
	})
	require.Error(t, err)
	require.Equal(t, &expErr, err)
	verifyDirectoryCleanup(t, tfDriver.options.Path, armCtx.OperationID.String())
}

func Test_Terraform_Delete_Success(t *testing.T) {
	ctx := t.Context()
	armCtx := &v1.ARMRequestContext{
		OperationID: uuid.New(),
	}
	ctx = v1.WithARMRequestContext(ctx, armCtx)

	tfExecutor, tfDriver := setup(t)
	envConfig, recipeMetadata, envRecipe := buildTestInputs()
	envConfig.RecipeConfig.Terraform.Providers = map[string][]datamodel.ProviderConfigProperties{
		"azurerm": {{
			AdditionalProperties: map[string]any{"alias": "custom"},
			Secrets:              map[string]datamodel.SecretReference{"tenant_id": {Source: "settings", Key: "tenant"}},
		}},
	}
	envConfig.RecipeConfig.EnvSecrets = map[string]datamodel.SecretReference{
		"ARM_CLIENT_ID": {Source: "settings", Key: "client"},
	}
	secrets := map[string]recipes.SecretData{
		"settings": {Data: map[string]string{"tenant": "test-tenant", "client": "test-client"}},
	}

	tfExecutor.EXPECT().Delete(ctx, gomock.Any()).DoAndReturn(func(_ context.Context, opts terraform.Options) error {
		require.Equal(t, &envConfig, opts.EnvConfig)
		require.Equal(t, secrets, opts.Secrets, "destroy needs provider and environment secrets")
		require.Equal(t, &recipeMetadata, opts.ResourceRecipe)
		require.Equal(t, &envRecipe, opts.EnvRecipe)
		return nil
	})

	err := tfDriver.Delete(ctx, driver.DeleteOptions{
		Configuration:   envConfig,
		Recipe:          recipeMetadata,
		Definition:      envRecipe,
		Secrets:         secrets,
		OutputResources: []rpv1.OutputResource{},
	})
	require.NoError(t, err)
	verifyDirectoryCleanup(t, tfDriver.options.Path, armCtx.OperationID.String())
}

func Test_Terraform_Delete_EmptyPath(t *testing.T) {
	_, tfDriver := setup(t)
	tfDriver.options.Path = ""
	envConfig, recipeMetadata, envRecipe := buildTestInputs()

	expErr := recipes.RecipeError{
		ErrorDetails: v1.ErrorDetails{
			Code:    recipes.RecipeDeletionFailed,
			Message: "path is a required option for Terraform driver",
		},
	}

	err := tfDriver.Delete(t.Context(), driver.DeleteOptions{
		Configuration:   envConfig,
		Recipe:          recipeMetadata,
		Definition:      envRecipe,
		OutputResources: []rpv1.OutputResource{},
	})
	require.Error(t, err)
	require.Equal(t, err, &expErr)
}

func Test_Terraform_Delete_Failure(t *testing.T) {
	ctx := t.Context()
	armCtx := &v1.ARMRequestContext{
		OperationID: uuid.New(),
	}
	ctx = v1.WithARMRequestContext(ctx, armCtx)

	tfExecutor, tfDriver := setup(t)
	envConfig, recipeMetadata, envRecipe := buildTestInputs()

	tfExecutor.EXPECT().Delete(ctx, gomock.Any()).Times(1).
		Return(errors.New("Failed to delete terraform module"))

	expErr := recipes.RecipeError{
		ErrorDetails: v1.ErrorDetails{
			Code:    recipes.RecipeDeletionFailed,
			Message: "Failed to delete terraform module",
		},
	}

	err := tfDriver.Delete(ctx, driver.DeleteOptions{
		Configuration:   envConfig,
		Recipe:          recipeMetadata,
		Definition:      envRecipe,
		OutputResources: []rpv1.OutputResource{},
	})
	require.Error(t, err)
	require.Equal(t, &expErr, err)
	verifyDirectoryCleanup(t, tfDriver.options.Path, armCtx.OperationID.String())
}

func Test_Terraform_Execute_MissingSecretOutput(t *testing.T) {
	ctx := t.Context()
	armCtx := &v1.ARMRequestContext{
		OperationID: uuid.New(),
	}
	ctx = v1.WithARMRequestContext(ctx, armCtx)

	tfExecutor, tfDriver := setup(t)
	envConfig, recipeMetadata, envRecipe := buildTestInputs()
	envRecipe.SecretOutputs = map[string]string{"connectionString": "primaryConnectionString"}

	tfExecutor.EXPECT().Deploy(ctx, gomock.Any()).Times(1).Return(&tfjson.State{
		Values: &tfjson.StateValues{
			Outputs: map[string]*tfjson.StateOutput{
				"name":                    {Value: "myhub"},
				"primaryConnectionString": {Value: nil},
			},
			RootModule: &tfjson.StateModule{},
		},
	}, nil)

	output, err := tfDriver.Execute(ctx, driver.ExecuteOptions{
		Configuration: envConfig,
		Recipe:        recipeMetadata,
		Definition:    envRecipe,
	})

	require.Nil(t, output)
	require.Equal(t, &recipes.RecipeError{
		ErrorDetails: v1.ErrorDetails{
			Code:    recipes.InvalidRecipeOutputs,
			Message: `recipe "redis-azure" for resource type "Applications.Datastores/redisCaches": invalid outputs mapping: missing deployment output values for secrets["connectionString"] -> "primaryConnectionString"; available deployment outputs: "name"`,
		},
		DeploymentStatus: recipes_util.ExecutionError,
	}, err)
	verifyDirectoryCleanup(t, tfDriver.options.Path, armCtx.OperationID.String())
}

func Test_Terraform_PrepareRecipeResponse(t *testing.T) {
	d := &terraformDriver{}
	tests := []struct {
		desc             string
		state            *tfjson.State
		expectedResponse *recipes.RecipeOutput
		expectedErr      error
	}{
		{
			desc: "valid state",
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					Outputs: map[string]*tfjson.StateOutput{
						recipes.ResultPropertyName: {
							Value: map[string]any{
								"values": map[string]any{
									"host": "testhost",
									"port": json.Number("6379"),
								},
								"secrets": map[string]any{
									"connectionString": "testConnectionString",
								},
								"resources": []any{"outputResourceId1", "/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/AWS.ec2/subnet/subnet-0ddfaa93733f98002"},
							},
						},
					},
					RootModule: &tfjson.StateModule{
						ChildModules: []*tfjson.StateModule{
							{
								Resources: []*tfjson.StateResource{
									{
										Mode:         tfjson.ManagedResourceMode,
										Type:         "aws_subnet",
										ProviderName: "registry.terraform.io/hashicorp/aws",
										AttributeValues: map[string]any{
											"arn": "arn:aws:ec2:us-east-2:179022619019:subnet/subnet-0ddfaa93733f98002",
										},
									},
									{
										Mode:         tfjson.ManagedResourceMode,
										Type:         "aws_subnet",
										ProviderName: "registry.terraform.io/hashicorp/aws",
										AttributeValues: map[string]any{
											"arn": "arn:aws:ec2:us-east-2:179022619019:Subnet/Subnet-0ddfaa93733f98002",
										},
									},
									{
										Mode:         tfjson.ManagedResourceMode,
										ProviderName: "registry.terraform.io/hashicorp/azurerm",
										AttributeValues: map[string]any{
											"id": "/subscriptions/66d1209e-1382-45d3-99bb-650e6bf63fc0/resourceGroups/vhiremath-dev/providers/Microsoft.DocumentDB/databaseAccounts/tf-test-cosmos",
										},
									},
									// resource with id value not in the ARM resource format
									{
										Mode:         tfjson.ManagedResourceMode,
										ProviderName: "registry.terraform.io/hashicorp/azurerm",
										AttributeValues: map[string]any{
											"id": "outputResourceId2",
										},
									},
									{
										Mode:         tfjson.ManagedResourceMode,
										Type:         "kubernetes_deployment",
										ProviderName: "registry.terraform.io/hashicorp/kubernetes",
										AttributeValues: map[string]any{
											"metadata": []any{
												map[string]any{
													"name":      "test-redis",
													"namespace": "default",
												},
											},
										},
									},
									{
										Mode:         tfjson.ManagedResourceMode,
										Type:         "kubernetes_service_account",
										ProviderName: "registry.terraform.io/hashicorp/kubernetes",
										AttributeValues: map[string]any{
											"metadata": []any{
												map[string]any{
													"name":      "test-service-account",
													"namespace": "default",
												},
											},
										},
									},
									{
										Mode:         tfjson.ManagedResourceMode,
										Type:         "kubernetes_manifest",
										ProviderName: "registry.terraform.io/hashicorp/kubernetes",
										AttributeValues: map[string]any{
											"manifest": map[string]any{
												"apiVersion": "dapr.io/v1alpha1",
												"kind":       "Component",
												"metadata": map[string]any{
													"name":      "test-dapr",
													"namespace": "test-namespace",
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			expectedResponse: &recipes.RecipeOutput{
				Values: map[string]any{
					"host": "testhost",
					"port": float64(6379),
				},
				Secrets: map[string]any{
					"connectionString": "testConnectionString",
				},
				Resources: []string{"outputResourceId1",
					"/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/AWS.ec2/subnet/subnet-0ddfaa93733f98002",
					"/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/Terraform.AWS/aws_subnet/subnet-0ddfaa93733f98002",
					"/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/Terraform.AWS/aws_subnet/Subnet-0ddfaa93733f98002",
					"/subscriptions/66d1209e-1382-45d3-99bb-650e6bf63fc0/resourceGroups/vhiremath-dev/providers/Microsoft.DocumentDB/databaseAccounts/tf-test-cosmos",
					"/planes/kubernetes/local/namespaces/default/providers/apps/Deployment/test-redis",
					"/planes/kubernetes/local/namespaces/default/providers/core/ServiceAccount/test-service-account",
					"/planes/kubernetes/local/namespaces/test-namespace/providers/dapr.io/Component/test-dapr",
				},
				ProviderResourceIDs: map[string]string{
					"/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/Terraform.AWS/aws_subnet/subnet-0ddfaa93733f98002": "arn:aws:ec2:us-east-2:179022619019:subnet/subnet-0ddfaa93733f98002",
					"/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/Terraform.AWS/aws_subnet/Subnet-0ddfaa93733f98002": "arn:aws:ec2:us-east-2:179022619019:Subnet/Subnet-0ddfaa93733f98002",
				},
				Status: &rpv1.RecipeStatus{
					TemplateKind:    recipes.TemplateKindTerraform,
					TemplatePath:    "radiusdev.azurecr.io/recipes/functionaltest/parameters/mongodatabases/azure:1.0",
					TemplateVersion: "1.0",
				},
			},
		},
		{
			desc: "data sources are not output resources",
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					RootModule: &tfjson.StateModule{
						Resources: []*tfjson.StateResource{
							{
								Mode:         tfjson.DataResourceMode,
								Type:         "kubernetes_config_map",
								ProviderName: "registry.terraform.io/hashicorp/kubernetes",
								AttributeValues: map[string]any{
									"metadata": []any{
										map[string]any{
											"name":      "sentinel",
											"namespace": "default",
										},
									},
								},
							},
							{
								Mode:         tfjson.DataResourceMode,
								Type:         "azurerm_key_vault",
								ProviderName: "registry.terraform.io/hashicorp/azurerm",
								AttributeValues: map[string]any{
									"id": "/subscriptions/66d1209e-1382-45d3-99bb-650e6bf63fc0/resourceGroups/shared/providers/Microsoft.KeyVault/vaults/shared-vault",
								},
							},
							{
								Mode:         tfjson.DataResourceMode,
								Type:         "aws_caller_identity",
								ProviderName: "registry.terraform.io/hashicorp/aws",
								AttributeValues: map[string]any{
									"id":  "179022619019",
									"arn": "arn:aws:iam::179022619019:user/deployer",
								},
							},
							{
								Mode:         tfjson.ManagedResourceMode,
								Type:         "kubernetes_config_map",
								ProviderName: "registry.terraform.io/hashicorp/kubernetes",
								AttributeValues: map[string]any{
									"metadata": []any{
										map[string]any{
											"name":      "owned-cache",
											"namespace": "default",
										},
									},
								},
							},
						},
						ChildModules: []*tfjson.StateModule{
							{
								Resources: []*tfjson.StateResource{
									{
										Mode:         tfjson.DataResourceMode,
										Type:         "aws_vpc",
										ProviderName: "registry.terraform.io/hashicorp/aws",
										AttributeValues: map[string]any{
											"id":  "vpc-0ddfaa93733f98002",
											"arn": "arn:aws:ec2:us-east-2:179022619019:vpc/vpc-0ddfaa93733f98002",
										},
									},
								},
							},
						},
					},
				},
			},
			expectedResponse: &recipes.RecipeOutput{
				Resources: []string{"/planes/kubernetes/local/namespaces/default/providers/core/configmap/owned-cache"},
				Status: &rpv1.RecipeStatus{
					TemplateKind:    recipes.TemplateKindTerraform,
					TemplatePath:    "radiusdev.azurecr.io/recipes/functionaltest/parameters/mongodatabases/azure:1.0",
					TemplateVersion: "1.0",
				},
			},
		},
		{
			desc: "invalid AWS ARN",
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					Outputs: map[string]*tfjson.StateOutput{
						recipes.ResultPropertyName: {
							Value: map[string]any{
								"resources": []any{"outputResourceId1", "/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/AWS.ec2/subnet/subnet-0ddfaa93733f98002"},
							},
						},
					},
					RootModule: &tfjson.StateModule{
						ChildModules: []*tfjson.StateModule{
							{
								Resources: []*tfjson.StateResource{
									{
										Mode:         tfjson.ManagedResourceMode,
										ProviderName: "registry.terraform.io/hashicorp/aws",
										AttributeValues: map[string]any{
											"arn": "arn:aws:ec2:us-east-2:179022619019",
										},
									},
								},
							},
						},
					},
				},
			},
			expectedResponse: &recipes.RecipeOutput{},
			expectedErr:      errors.New("\"arn:aws:ec2:us-east-2:179022619019\" is not a valid ARN"),
		},
		{
			desc: "AWS ARN is not moved to a result resource whose name differs by case",
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					Outputs: map[string]*tfjson.StateOutput{
						recipes.ResultPropertyName: {
							Value: map[string]any{
								"resources": []any{"/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/Terraform.AWS/aws_sns_topic/Orders"},
							},
						},
					},
					RootModule: &tfjson.StateModule{
						Resources: []*tfjson.StateResource{
							{
								Mode:         tfjson.ManagedResourceMode,
								Type:         "aws_sns_topic",
								ProviderName: "registry.terraform.io/hashicorp/aws",
								AttributeValues: map[string]any{
									"arn": "arn:aws:sns:us-east-2:179022619019:orders",
								},
							},
						},
					},
				},
			},
			expectedResponse: &recipes.RecipeOutput{
				Resources: []string{"/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/Terraform.AWS/aws_sns_topic/Orders"},
				// The deployed "orders" topic is a different topic, so its ARN is not stored for "Orders".
				ProviderResourceIDs: map[string]string{},
				Secrets:             map[string]any{},
				Values:              map[string]any{},
				Status: &rpv1.RecipeStatus{
					TemplateKind:    recipes.TemplateKindTerraform,
					TemplatePath:    "radiusdev.azurecr.io/recipes/functionaltest/parameters/mongodatabases/azure:1.0",
					TemplateVersion: "1.0",
				},
			},
		},
		{
			desc: "AWS log group ARN is stored without a trailing wildcard",
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					RootModule: &tfjson.StateModule{
						Resources: []*tfjson.StateResource{
							{
								Mode:         tfjson.ManagedResourceMode,
								Type:         "aws_cloudwatch_log_group",
								ProviderName: "registry.terraform.io/hashicorp/aws",
								AttributeValues: map[string]any{
									"id":  "orders",
									"arn": "arn:aws:logs:us-east-2:179022619019:log-group:orders:*",
								},
							},
						},
					},
				},
			},
			expectedResponse: &recipes.RecipeOutput{
				Resources: []string{"/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/Terraform.AWS/aws_cloudwatch_log_group/orders"},
				ProviderResourceIDs: map[string]string{
					"/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/Terraform.AWS/aws_cloudwatch_log_group/orders": "arn:aws:logs:us-east-2:179022619019:log-group:orders",
				},
				Status: &rpv1.RecipeStatus{
					TemplateKind:    recipes.TemplateKindTerraform,
					TemplatePath:    "radiusdev.azurecr.io/recipes/functionaltest/parameters/mongodatabases/azure:1.0",
					TemplateVersion: "1.0",
				},
			},
		},
		{
			desc: "AWS log group ARN from the Terraform AWS provider is stored unchanged",
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					RootModule: &tfjson.StateModule{
						Resources: []*tfjson.StateResource{
							{
								Mode:         tfjson.ManagedResourceMode,
								Type:         "aws_cloudwatch_log_group",
								ProviderName: "registry.terraform.io/hashicorp/aws",
								AttributeValues: map[string]any{
									"id":  "orders",
									"arn": "arn:aws:logs:us-east-2:179022619019:log-group:orders",
								},
							},
						},
					},
				},
			},
			expectedResponse: &recipes.RecipeOutput{
				Resources: []string{"/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/Terraform.AWS/aws_cloudwatch_log_group/orders"},
				ProviderResourceIDs: map[string]string{
					"/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/Terraform.AWS/aws_cloudwatch_log_group/orders": "arn:aws:logs:us-east-2:179022619019:log-group:orders",
				},
				Status: &rpv1.RecipeStatus{
					TemplateKind:    recipes.TemplateKindTerraform,
					TemplatePath:    "radiusdev.azurecr.io/recipes/functionaltest/parameters/mongodatabases/azure:1.0",
					TemplateVersion: "1.0",
				},
			},
		},
		{
			desc: "AWS ARN is kept under the result resource ID when it differs only by case",
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					Outputs: map[string]*tfjson.StateOutput{
						recipes.ResultPropertyName: {
							Value: map[string]any{
								"resources": []any{"/planes/aws/aws/accounts/179022619019/regions/global/providers/terraform.aws/aws_s3_bucket/my-bucket"},
							},
						},
					},
					RootModule: &tfjson.StateModule{
						Resources: []*tfjson.StateResource{
							{
								Mode:         tfjson.ManagedResourceMode,
								Type:         "aws_s3_bucket",
								ProviderName: "registry.terraform.io/hashicorp/aws",
								AttributeValues: map[string]any{
									"id":  "my-bucket",
									"arn": "arn:aws:s3:::my-bucket",
								},
							},
						},
					},
				},
			},
			expectedResponse: &recipes.RecipeOutput{
				Resources: []string{"/planes/aws/aws/accounts/179022619019/regions/global/providers/terraform.aws/aws_s3_bucket/my-bucket"},
				ProviderResourceIDs: map[string]string{
					"/planes/aws/aws/accounts/179022619019/regions/global/providers/terraform.aws/aws_s3_bucket/my-bucket": "arn:aws:s3:::my-bucket",
				},
				Secrets: map[string]any{},
				Values:  map[string]any{},
				Status: &rpv1.RecipeStatus{
					TemplateKind:    recipes.TemplateKindTerraform,
					TemplatePath:    "radiusdev.azurecr.io/recipes/functionaltest/parameters/mongodatabases/azure:1.0",
					TemplateVersion: "1.0",
				},
			},
		},
		{
			desc: "AWS S3 bucket ARN uses Terraform AWS output resource identity",
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					RootModule: &tfjson.StateModule{
						Resources: []*tfjson.StateResource{
							{
								Mode:         tfjson.ManagedResourceMode,
								Type:         "aws_s3_bucket",
								ProviderName: "registry.terraform.io/hashicorp/aws",
								AttributeValues: map[string]any{
									"id":  "my-bucket",
									"arn": "arn:aws:s3:::my-bucket",
								},
							},
						},
					},
				},
			},
			expectedResponse: &recipes.RecipeOutput{
				Resources: []string{"/planes/aws/aws/accounts/179022619019/regions/global/providers/Terraform.AWS/aws_s3_bucket/my-bucket"},
				ProviderResourceIDs: map[string]string{
					"/planes/aws/aws/accounts/179022619019/regions/global/providers/Terraform.AWS/aws_s3_bucket/my-bucket": "arn:aws:s3:::my-bucket",
				},
				Status: &rpv1.RecipeStatus{
					TemplateKind:    recipes.TemplateKindTerraform,
					TemplatePath:    "radiusdev.azurecr.io/recipes/functionaltest/parameters/mongodatabases/azure:1.0",
					TemplateVersion: "1.0",
				},
			},
		},
		{
			desc: "AWS resource name prefers Terraform ID",
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					RootModule: &tfjson.StateModule{
						Resources: []*tfjson.StateResource{
							{
								Mode:         tfjson.ManagedResourceMode,
								Type:         "aws_ecs_task_definition",
								ProviderName: "registry.terraform.io/hashicorp/aws",
								AttributeValues: map[string]any{
									"id":  "orders:42",
									"arn": "arn:aws:ecs:us-east-2:179022619019:task-definition/orders:42",
								},
							},
						},
					},
				},
			},
			expectedResponse: &recipes.RecipeOutput{
				Resources: []string{"/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/Terraform.AWS/aws_ecs_task_definition/orders:42"},
				ProviderResourceIDs: map[string]string{
					"/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/Terraform.AWS/aws_ecs_task_definition/orders:42": "arn:aws:ecs:us-east-2:179022619019:task-definition/orders:42",
				},
				Status: &rpv1.RecipeStatus{
					TemplateKind:    recipes.TemplateKindTerraform,
					TemplatePath:    "radiusdev.azurecr.io/recipes/functionaltest/parameters/mongodatabases/azure:1.0",
					TemplateVersion: "1.0",
				},
			},
		},
		{
			desc: "AWS resource name preserves colon in ARN path fallback",
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					RootModule: &tfjson.StateModule{
						Resources: []*tfjson.StateResource{
							{
								Mode:         tfjson.ManagedResourceMode,
								Type:         "aws_ecs_task_definition",
								ProviderName: "registry.terraform.io/hashicorp/aws",
								AttributeValues: map[string]any{
									"arn": "arn:aws:ecs:us-east-2:179022619019:task-definition/orders:42",
								},
							},
						},
					},
				},
			},
			expectedResponse: &recipes.RecipeOutput{
				Resources: []string{"/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/Terraform.AWS/aws_ecs_task_definition/orders:42"},
				ProviderResourceIDs: map[string]string{
					"/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/Terraform.AWS/aws_ecs_task_definition/orders:42": "arn:aws:ecs:us-east-2:179022619019:task-definition/orders:42",
				},
				Status: &rpv1.RecipeStatus{
					TemplateKind:    recipes.TemplateKindTerraform,
					TemplatePath:    "radiusdev.azurecr.io/recipes/functionaltest/parameters/mongodatabases/azure:1.0",
					TemplateVersion: "1.0",
				},
			},
		},
		{
			desc: "AWS resource missing Terraform type returns actionable error",
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					RootModule: &tfjson.StateModule{
						Resources: []*tfjson.StateResource{
							{
								Mode:         tfjson.ManagedResourceMode,
								ProviderName: "registry.terraform.io/hashicorp/aws",
								AttributeValues: map[string]any{
									"arn": "arn:aws:s3:::my-bucket",
								},
							},
						},
					},
				},
			},
			expectedResponse: &recipes.RecipeOutput{},
			expectedErr:      errors.New("terraform AWS resource type is empty for ARN \"arn:aws:s3:::my-bucket\""),
		},
		{
			desc: "kubernetes manifest type with no apiVersion information",
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					Outputs: map[string]*tfjson.StateOutput{
						recipes.ResultPropertyName: {
							Value: map[string]any{
								"resources": []any{"outputResourceId1", "/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/AWS.ec2/subnet/subnet-0ddfaa93733f98002"},
							},
						},
					},
					RootModule: &tfjson.StateModule{
						ChildModules: []*tfjson.StateModule{
							{
								Resources: []*tfjson.StateResource{
									{
										Mode:         tfjson.ManagedResourceMode,
										Type:         "kubernetes_manifest",
										ProviderName: "registry.terraform.io/hashicorp/kubernetes",
										AttributeValues: map[string]any{
											"manifest": map[string]any{
												"kind": "Component",
												"metadata": map[string]any{
													"name":      "test-dapr",
													"namespace": "test-namespace",
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			expectedResponse: &recipes.RecipeOutput{},
			expectedErr:      errors.New("unable to get apiVersion information from the resource"),
		},
		{
			desc: "kubernetes resource with no resource name",
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					Outputs: map[string]*tfjson.StateOutput{
						recipes.ResultPropertyName: {
							Value: map[string]any{
								"resources": []any{"outputResourceId1", "/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/AWS.ec2/subnet/subnet-0ddfaa93733f98002"},
							},
						},
					},
					RootModule: &tfjson.StateModule{
						ChildModules: []*tfjson.StateModule{
							{
								Resources: []*tfjson.StateResource{
									{
										Mode:         tfjson.ManagedResourceMode,
										Type:         "kubernetes_deployment",
										ProviderName: "registry.terraform.io/hashicorp/kubernetes",
										AttributeValues: map[string]any{
											"metadata": []any{
												map[string]any{
													"namespace": "default",
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			expectedResponse: &recipes.RecipeOutput{},
			expectedErr:      errors.New("resourceType or resourceName is empty"),
		},
		{
			desc: "invalid state",
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					Outputs: map[string]*tfjson.StateOutput{
						recipes.ResultPropertyName: {
							Value: map[string]any{
								"values": map[string]any{
									"host": "testhost",
									"port": json.Number("6379"),
								},
								"secrets": map[string]any{
									"connectionString": "testConnectionString",
								},
								"resources": []any{"outputResourceId1"},
								"outputs":   "invalidField",
							},
						},
					},
					RootModule: &tfjson.StateModule{
						ChildModules: []*tfjson.StateModule{
							{
								Resources: []*tfjson.StateResource{
									{
										AttributeValues: map[string]any{
											"id": "outputResourceId2",
										},
									},
								},
							},
						},
					},
				},
			},
			expectedResponse: &recipes.RecipeOutput{},
			expectedErr:      errors.New("json: unknown field \"outputs\""),
		},
		{
			desc:             "nil state",
			state:            nil,
			expectedResponse: &recipes.RecipeOutput{},
			expectedErr:      errors.New("terraform state is empty"),
		},
		{
			desc:             "empty state",
			state:            &tfjson.State{},
			expectedResponse: &recipes.RecipeOutput{},
			expectedErr:      errors.New("terraform state is empty"),
		},
		{
			desc: "Testing empty tfjson state with a check",
			state: &tfjson.State{
				Checks: []tfjson.CheckResultStatic{
					{
						Address: tfjson.CheckStaticAddress{
							ToDisplay: "module.test",
							Kind:      tfjson.CheckKindResource,
							Module:    "test",
							Mode:      tfjson.ManagedResourceMode,
							Type:      "test",
							Name:      "test",
						},
					},
				},
			},
			expectedResponse: &recipes.RecipeOutput{
				Status: &rpv1.RecipeStatus{
					TemplateKind:    recipes.TemplateKindTerraform,
					TemplatePath:    "radiusdev.azurecr.io/recipes/functionaltest/parameters/mongodatabases/azure:1.0",
					TemplateVersion: "1.0",
				},
			},
			expectedErr: nil,
		},
	}

	opts := driver.ExecuteOptions{
		Configuration: recipes.Configuration{
			Providers: datamodel.Providers{
				AWS: datamodel.ProvidersAWS{
					Scope: "/planes/aws/aws/accounts/179022619019/regions/us-east-2",
				},
			},
		},
		Definition: recipes.EnvironmentDefinition{
			Name:            "mongo-azure",
			Driver:          recipes.TemplateKindTerraform,
			TemplatePath:    "radiusdev.azurecr.io/recipes/functionaltest/parameters/mongodatabases/azure:1.0",
			ResourceType:    "Applications.Datastores/mongoDatabases",
			TemplateVersion: "1.0",
		},
		PrevState: []string{},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			recipeResponse, err := d.prepareRecipeResponse(t.Context(), opts.BaseOptions.Definition, opts.Configuration, tt.state)
			require.Equal(t, tt.expectedErr, err)
			require.Equal(t, tt.expectedResponse, recipeResponse)
		})
	}
}

func Test_Terraform_PrepareRecipeResponse_DirectModule(t *testing.T) {
	d := &terraformDriver{}
	tests := []struct {
		desc             string
		definition       recipes.EnvironmentDefinition
		state            *tfjson.State
		expectedResponse *recipes.RecipeOutput
		expectedErr      error
	}{
		{
			desc: "direct module with outputs mapping",
			definition: recipes.EnvironmentDefinition{
				Name:            "postgres",
				Driver:          recipes.TemplateKindTerraform,
				TemplatePath:    "ballj/postgresql/kubernetes",
				ResourceType:    "Applications.Datastores/sqlDatabases",
				TemplateVersion: "1.0",
				Outputs:         map[string]string{"host": "hostname", "port": "port_number"},
			},
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					Outputs: map[string]*tfjson.StateOutput{
						"hostname":    {Value: "pg.example.com"},
						"port_number": {Value: json.Number("5432")},
						"extra":       {Value: "ignored"},
					},
					RootModule: &tfjson.StateModule{},
				},
			},
			expectedResponse: &recipes.RecipeOutput{
				Values:  map[string]any{"host": "pg.example.com", "port": json.Number("5432")},
				Secrets: map[string]any{},
				Status: &rpv1.RecipeStatus{
					TemplateKind:    recipes.TemplateKindTerraform,
					TemplatePath:    "ballj/postgresql/kubernetes",
					TemplateVersion: "1.0",
				},
			},
		},
		{
			desc: "direct module with secretOutputs mapping - plain output forced to secret (AVM)",
			definition: recipes.EnvironmentDefinition{
				Name:            "eventhub",
				Driver:          recipes.TemplateKindTerraform,
				TemplatePath:    "Azure/eventhub/azurerm",
				ResourceType:    "Demo.Messaging/kafka",
				TemplateVersion: "1.0",
				Outputs:         map[string]string{"host": "name"},
				SecretOutputs:   map[string]string{"connectionString": "primary_connection_string"},
			},
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					Outputs: map[string]*tfjson.StateOutput{
						// The module declares primary_connection_string as a plain (non-sensitive) output.
						"name":                      {Value: "myhub"},
						"primary_connection_string": {Value: "Endpoint=sb://myhub/;SharedAccessKey=abc"},
					},
					RootModule: &tfjson.StateModule{},
				},
			},
			expectedResponse: &recipes.RecipeOutput{
				Values:  map[string]any{"host": "myhub"},
				Secrets: map[string]any{"connectionString": "Endpoint=sb://myhub/;SharedAccessKey=abc"},
				Status: &rpv1.RecipeStatus{
					TemplateKind:    recipes.TemplateKindTerraform,
					TemplatePath:    "Azure/eventhub/azurerm",
					TemplateVersion: "1.0",
				},
			},
		},
		{
			desc: "direct module without outputs mapping - pass through all",
			definition: recipes.EnvironmentDefinition{
				Name:            "postgres",
				Driver:          recipes.TemplateKindTerraform,
				TemplatePath:    "ballj/postgresql/kubernetes",
				ResourceType:    "Applications.Datastores/sqlDatabases",
				TemplateVersion: "1.0",
			},
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					Outputs: map[string]*tfjson.StateOutput{
						"hostname": {Value: "pg.example.com"},
						"password": {Value: "secret123", Sensitive: true},
					},
					RootModule: &tfjson.StateModule{},
				},
			},
			expectedResponse: &recipes.RecipeOutput{
				Values:  map[string]any{"hostname": "pg.example.com"},
				Secrets: map[string]any{"password": "secret123"},
				Status: &rpv1.RecipeStatus{
					TemplateKind:    recipes.TemplateKindTerraform,
					TemplatePath:    "ballj/postgresql/kubernetes",
					TemplateVersion: "1.0",
				},
			},
		},
		{
			desc: "module with result output and no outputs mapping - wrapped behavior",
			definition: recipes.EnvironmentDefinition{
				Name:            "mongo-azure",
				Driver:          recipes.TemplateKindTerraform,
				TemplatePath:    "radiusdev.azurecr.io/recipes/mongo:1.0",
				ResourceType:    "Applications.Datastores/mongoDatabases",
				TemplateVersion: "1.0",
			},
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					Outputs: map[string]*tfjson.StateOutput{
						recipes.ResultPropertyName: {
							Value: map[string]any{
								"values": map[string]any{
									"host": "mongohost",
								},
								"secrets": map[string]any{
									"connectionString": "mongodb://...",
								},
								"resources": []any{"resource1"},
							},
						},
					},
					RootModule: &tfjson.StateModule{},
				},
			},
			expectedResponse: &recipes.RecipeOutput{
				Values:    map[string]any{"host": "mongohost"},
				Secrets:   map[string]any{"connectionString": "mongodb://..."},
				Resources: []string{"resource1"},
				Status: &rpv1.RecipeStatus{
					TemplateKind:    recipes.TemplateKindTerraform,
					TemplatePath:    "radiusdev.azurecr.io/recipes/mongo:1.0",
					TemplateVersion: "1.0",
				},
			},
		},
		{
			desc: "module with both result and outputs mapping - outputs wins",
			definition: recipes.EnvironmentDefinition{
				Name:            "postgres",
				Driver:          recipes.TemplateKindTerraform,
				TemplatePath:    "mymodule/postgres:1.0",
				ResourceType:    "Applications.Datastores/sqlDatabases",
				TemplateVersion: "1.0",
				Outputs:         map[string]string{"host": "hostname"},
			},
			state: &tfjson.State{
				Values: &tfjson.StateValues{
					Outputs: map[string]*tfjson.StateOutput{
						recipes.ResultPropertyName: {
							Value: map[string]any{
								"values": map[string]any{"host": "from-result"},
							},
						},
						"hostname": {Value: "from-flat-output"},
					},
					RootModule: &tfjson.StateModule{},
				},
			},
			expectedResponse: &recipes.RecipeOutput{
				Values:  map[string]any{"host": "from-flat-output"},
				Secrets: map[string]any{},
				Status: &rpv1.RecipeStatus{
					TemplateKind:    recipes.TemplateKindTerraform,
					TemplatePath:    "mymodule/postgres:1.0",
					TemplateVersion: "1.0",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			recipeResponse, err := d.prepareRecipeResponse(t.Context(), tt.definition, recipes.Configuration{}, tt.state)
			require.Equal(t, tt.expectedErr, err)
			require.Equal(t, tt.expectedResponse, recipeResponse)
		})
	}
}

func Test_Terraform_PrepareRecipeResponse_MissingSecretOutput(t *testing.T) {
	d := &terraformDriver{}
	definition := recipes.EnvironmentDefinition{
		Name:          "eventhub",
		ResourceType:  "Demo.Messaging/kafka",
		SecretOutputs: map[string]string{"connectionString": "primaryConnectionString"},
	}
	state := &tfjson.State{
		Values: &tfjson.StateValues{
			Outputs: map[string]*tfjson.StateOutput{
				"name":                    {Value: "myhub"},
				"primaryConnectionString": {Value: nil},
			},
		},
	}

	response, err := d.prepareRecipeResponse(t.Context(), definition, recipes.Configuration{}, state)
	require.Equal(t, &recipes.RecipeOutput{}, response)
	require.EqualError(t, err, `recipe "eventhub" for resource type "Demo.Messaging/kafka": invalid outputs mapping: missing deployment output values for secrets["connectionString"] -> "primaryConnectionString"; available deployment outputs: "name"`)

	var missingOutputErr *recipes_util.MissingOutputValuesError
	require.ErrorAs(t, err, &missingOutputErr)
}

func Test_FindSecretIDs(t *testing.T) {
	ctx := t.Context()
	definition := recipes.EnvironmentDefinition{TemplatePath: "git::https://dev.azure.com/project/module"}
	_, driver := setup(t)

	testCases := []struct {
		name              string
		envConfig         recipes.Configuration
		definition        recipes.EnvironmentDefinition
		expectedError     bool
		expectedSecretIDs map[string][]string
	}{
		{
			name:          "Secrets in auth, provider and env config",
			envConfig:     createTerraformConfigWithAuthProviderEnvSecrets(),
			definition:    definition,
			expectedError: false,
			expectedSecretIDs: map[string][]string{
				"secret-store-id1":    {"secret-key1", "secret-key-env"},
				"secret-store-id2":    {"secret-key2"},
				"secret-store-id-env": {"secret-key-env"},
				"secret-store-auth":   {"pat", "username"},
			},
		},
		{
			name:          "Secrets in provider and env config",
			envConfig:     createTerraformConfigWithProviderEnvSecrets(),
			definition:    definition,
			expectedError: false,
			expectedSecretIDs: map[string][]string{
				"secret-store-id1":    {"secret-key1", "secret-key-env"},
				"secret-store-id2":    {"secret-key2"},
				"secret-store-id-env": {"secret-key-env"},
			},
		},
		{
			name:          "Secrets in provider config",
			envConfig:     createTerraformConfigWithProviderSecrets(),
			definition:    definition,
			expectedError: false,
			expectedSecretIDs: map[string][]string{
				"secret-store-id1": {"secret-key1"},
				"secret-store-id2": {"secret-key2"},
			},
		},
		{
			name:          "Secrets in env config",
			envConfig:     createTerraformConfigWithEnvSecrets(),
			definition:    definition,
			expectedError: false,
			expectedSecretIDs: map[string][]string{
				"secret-store-id1":    {"secret-key-env2"},
				"secret-store-id-env": {"secret-key-env1"},
			},
		},
		{
			name:          "GetPrivateGitRepoSecretStoreID returns error",
			definition:    recipes.EnvironmentDefinition{TemplatePath: "git::https://dev.azu  re.com/project/module"},
			envConfig:     createTerraformConfigWithAuthProviderEnvSecrets(),
			expectedError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			secretIDs, err := driver.FindSecretIDs(ctx, tc.envConfig, tc.definition)

			if tc.expectedError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.expectedSecretIDs, secretIDs)
			}
		})
	}
}

// createTerraformConfigWithAuthProviderEnvSecrets returns a test input configuration with secrets
// at auth, provider and environment variable.
func createTerraformConfigWithAuthProviderEnvSecrets() recipes.Configuration {
	return recipes.Configuration{
		RecipeConfig: datamodel.RecipeConfigProperties{
			Terraform: datamodel.TerraformConfigProperties{
				Authentication: datamodel.AuthConfig{
					Git: datamodel.GitAuthConfig{
						PAT: map[string]datamodel.SecretConfig{
							"dev.azure.com": {
								Secret: "secret-store-auth",
							},
						},
					},
				},
				Providers: map[string][]datamodel.ProviderConfigProperties{
					"azurerm": {
						{
							AdditionalProperties: map[string]any{
								"subscriptionid": 1234,
								"tenant_id":      "745fg88bf-86f1-41af-43ut",
							},
							Secrets: map[string]datamodel.SecretReference{
								"secret1": {
									Source: "secret-store-id1",
									Key:    "secret-key1",
								},
								"secret2": {
									Source: "secret-store-id2",
									Key:    "secret-key2",
								},
							},
						},
						{
							AdditionalProperties: map[string]any{
								"alias":          "az-paymentservice",
								"subscriptionid": 45678,
								"tenant_id":      "gfhf45345-5d73-gh34-wh84",
							},
						},
					},
				},
			},
			EnvSecrets: map[string]datamodel.SecretReference{
				"secret-env": {
					Source: "secret-store-id-env",
					Key:    "secret-key-env",
				},
				"secret1": {
					Source: "secret-store-id1",
					Key:    "secret-key-env",
				},
			},
		},
	}
}

// createTerraformConfigWithProviderEnvSecrets creates a test input configuration with provider and environment secrets.
func createTerraformConfigWithProviderEnvSecrets() recipes.Configuration {
	return recipes.Configuration{
		RecipeConfig: datamodel.RecipeConfigProperties{
			Terraform: datamodel.TerraformConfigProperties{
				Providers: map[string][]datamodel.ProviderConfigProperties{
					"azurerm": {
						{
							AdditionalProperties: map[string]any{
								"subscriptionid": 1234,
								"tenant_id":      "745fg88bf-86f1-41af-43ut",
							},
							Secrets: map[string]datamodel.SecretReference{
								"secret1": {
									Source: "secret-store-id1",
									Key:    "secret-key1",
								},
								"secret2": {
									Source: "secret-store-id2",
									Key:    "secret-key2",
								},
							},
						},
						{
							AdditionalProperties: map[string]any{
								"alias":          "az-paymentservice",
								"subscriptionid": 45678,
								"tenant_id":      "gfhf45345-5d73-gh34-wh84",
							},
						},
					},
				},
			},
			EnvSecrets: map[string]datamodel.SecretReference{
				"secret-env": {
					Source: "secret-store-id-env",
					Key:    "secret-key-env",
				},
				"secret1": {
					Source: "secret-store-id1",
					Key:    "secret-key-env",
				},
			},
		},
	}
}

// createTerraformConfigWithProviderEnvSecrets creates a input test configuration with provider secrets.
func createTerraformConfigWithProviderSecrets() recipes.Configuration {
	return recipes.Configuration{
		RecipeConfig: datamodel.RecipeConfigProperties{
			Terraform: datamodel.TerraformConfigProperties{
				Providers: map[string][]datamodel.ProviderConfigProperties{
					"azurerm": {
						{
							AdditionalProperties: map[string]any{
								"subscriptionid": 1234,
								"tenant_id":      "745fg88bf-86f1-41af-43ut",
							},
							Secrets: map[string]datamodel.SecretReference{
								"secret1": {
									Source: "secret-store-id1",
									Key:    "secret-key1",
								},
								"secret2": {
									Source: "secret-store-id2",
									Key:    "secret-key2",
								},
							},
						},
						{
							AdditionalProperties: map[string]any{
								"alias":          "az-paymentservice",
								"subscriptionid": 45678,
								"tenant_id":      "gfhf45345-5d73-gh34-wh84",
							},
						},
					},
				},
			},
		},
	}
}

// createTerraformConfigWithEnvSecrets creates a test input configuration with secrets in environment variables.
func createTerraformConfigWithEnvSecrets() recipes.Configuration {
	return recipes.Configuration{
		RecipeConfig: datamodel.RecipeConfigProperties{
			EnvSecrets: map[string]datamodel.SecretReference{
				"secret-env": {
					Source: "secret-store-id-env",
					Key:    "secret-key-env1",
				},
				"secret1": {
					Source: "secret-store-id1",
					Key:    "secret-key-env2",
				},
			},
		},
	}
}

func Test_SameResourceName(t *testing.T) {
	const prefix = "/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/"
	tests := []struct {
		name string
		x, y string
		want bool
	}{
		{name: "namespace case differs", x: prefix + "Terraform.AWS/aws_sns_topic/orders", y: "/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/terraform.aws/aws_sns_topic/orders", want: true},
		{name: "name case differs", x: prefix + "Terraform.AWS/aws_sns_topic/Orders", y: prefix + "Terraform.AWS/aws_sns_topic/orders", want: false},
		{name: "nested name case differs", x: prefix + "AWS.Example/Parent/p/Child/Orders", y: prefix + "AWS.Example/Parent/p/Child/orders", want: false},
		{name: "different nesting", x: prefix + "AWS.Example/Parent/p/Child/c", y: prefix + "AWS.Example/Parent/p", want: false},
		{name: "invalid first ID", x: "not-an-id", y: prefix + "Terraform.AWS/aws_sns_topic/orders", want: false},
		{name: "invalid second ID", x: prefix + "Terraform.AWS/aws_sns_topic/orders", y: "not-an-id", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, sameResourceName(tt.x, tt.y))
		})
	}
}
