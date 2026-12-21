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

package configloader

import (
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	model "github.com/radius-project/radius/pkg/corerp/api/v20231001preview"
	modelv20250801 "github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/to"
	"github.com/stretchr/testify/require"
)

const (
	kind            = "kubernetes"
	envNamespace    = "default"
	appNamespace    = "app-default"
	envResourceId   = "/subscriptions/test-sub/resourceGroups/test-group/providers/Applications.Core/environments/env0"
	appResourceId   = "/subscriptions/test-sub/resourceGroups/test-group/providers/Applications.Core/applications/app0"
	azureScope      = "/subscriptions/test-sub/resourceGroups/testRG"
	awsScope        = "/planes/aws/aws/accounts/000/regions/cool-region"
	mongoResourceID = "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Datastores/mongoDatabases/mongo-database-0"
	redisID         = "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Datastores/redisCaches/redis-0"

	recipeName      = "cosmosDB"
	terraformRecipe = "terraform-cosmosDB"
)

func TestGetConfiguration(t *testing.T) {
	configTests := []struct {
		name           string
		envResource    *model.EnvironmentResource
		appResource    *model.ApplicationResource
		expectedConfig *recipes.Configuration
		errString      string
	}{
		{
			name: "azure provider with env resource",
			envResource: &model.EnvironmentResource{
				Properties: &model.EnvironmentProperties{
					Compute: &model.KubernetesCompute{
						Kind:       new(kind),
						Namespace:  new(envNamespace),
						ResourceID: new(envResourceId),
					},
					Providers: &model.Providers{
						Azure: &model.ProvidersAzure{
							Scope: new(azureScope),
						},
					},
					RecipeConfig: &model.RecipeConfigProperties{
						Terraform: &model.TerraformConfigProperties{
							Authentication: &model.AuthConfig{
								Git: &model.GitAuthConfig{
									Pat: map[string]*model.SecretConfig{
										"dev.azure.com": {
											Secret: new("/planes/radius/local/resourceGroups/testGroup/providers/Applications.Core/secretStores/secret"),
										},
									},
								},
							},
						},
					},
				},
			},
			appResource: nil,
			expectedConfig: &recipes.Configuration{
				Runtime: recipes.RuntimeConfiguration{
					Kubernetes: &recipes.KubernetesRuntime{
						Namespace:            envNamespace,
						EnvironmentNamespace: envNamespace,
					},
				},
				Providers: createAzureProvider(),
				RecipeConfig: datamodel.RecipeConfigProperties{
					Terraform: datamodel.TerraformConfigProperties{
						Authentication: datamodel.AuthConfig{
							Git: datamodel.GitAuthConfig{
								PAT: map[string]datamodel.SecretConfig{
									"dev.azure.com": {
										Secret: "/planes/radius/local/resourceGroups/testGroup/providers/Applications.Core/secretStores/secret",
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "aws provider with env resource",
			envResource: &model.EnvironmentResource{
				Properties: &model.EnvironmentProperties{
					Compute: &model.KubernetesCompute{
						Kind:       new(kind),
						Namespace:  new(envNamespace),
						ResourceID: new(envResourceId),
					},
					RecipeConfig: &model.RecipeConfigProperties{
						Terraform: &model.TerraformConfigProperties{
							Authentication: &model.AuthConfig{
								Git: &model.GitAuthConfig{
									Pat: map[string]*model.SecretConfig{},
								},
							},
						},
					},
					Providers: &model.Providers{
						Aws: &model.ProvidersAws{
							Scope: new(awsScope),
						},
					},
				},
			},
			appResource: nil,
			expectedConfig: &recipes.Configuration{
				Runtime: recipes.RuntimeConfiguration{
					Kubernetes: &recipes.KubernetesRuntime{
						Namespace:            envNamespace,
						EnvironmentNamespace: envNamespace,
					},
				},
				RecipeConfig: datamodel.RecipeConfigProperties{
					Terraform: datamodel.TerraformConfigProperties{
						Authentication: datamodel.AuthConfig{
							Git: datamodel.GitAuthConfig{
								PAT: map[string]datamodel.SecretConfig{},
							},
						},
					},
				},
				Providers: createAWSProvider(),
			},
		},
		{
			name: "aws provider with env and app resource",
			envResource: &model.EnvironmentResource{
				Properties: &model.EnvironmentProperties{
					Compute: &model.KubernetesCompute{
						Kind:       new(kind),
						Namespace:  new(envNamespace),
						ResourceID: new(envResourceId),
					},
					Providers: &model.Providers{
						Aws: &model.ProvidersAws{
							Scope: new(awsScope),
						},
					},
				},
			},
			appResource: &model.ApplicationResource{
				Properties: &model.ApplicationProperties{
					Status: &model.ResourceStatus{
						Compute: &model.KubernetesCompute{
							Kind:       new(kind),
							Namespace:  new(appNamespace),
							ResourceID: new(appResourceId),
						},
					},
				},
			},
			expectedConfig: &recipes.Configuration{
				Runtime: recipes.RuntimeConfiguration{
					Kubernetes: &recipes.KubernetesRuntime{
						Namespace:            "app-default",
						EnvironmentNamespace: envNamespace,
					},
				},
				Providers: createAWSProvider(),
			},
		},
		{
			// Add test here for the simulated flag
			name: "simulated env",
			envResource: &model.EnvironmentResource{
				Properties: &model.EnvironmentProperties{
					Compute: &model.KubernetesCompute{
						Kind:       new(kind),
						Namespace:  new(envNamespace),
						ResourceID: new(envResourceId),
					},
					Simulated: new(true),
				},
			},
			appResource: nil,
			expectedConfig: &recipes.Configuration{
				Runtime: recipes.RuntimeConfiguration{
					Kubernetes: &recipes.KubernetesRuntime{
						Namespace:            "default",
						EnvironmentNamespace: envNamespace,
					},
				},
				Simulated: true,
			},
		},
		{
			name: "invalid app resource",
			envResource: &model.EnvironmentResource{
				Properties: &model.EnvironmentProperties{
					Compute: &model.KubernetesCompute{
						Kind:       new(kind),
						Namespace:  new(envNamespace),
						ResourceID: new(envResourceId),
					},
				},
			},
			appResource: &model.ApplicationResource{
				Properties: &model.ApplicationProperties{
					Status: &model.ResourceStatus{
						Compute: &model.EnvironmentCompute{},
					},
				},
			},
			errString: "invalid model conversion",
		},
		{
			name: "invalid env resource",
			envResource: &model.EnvironmentResource{
				Properties: &model.EnvironmentProperties{
					Compute: &model.EnvironmentCompute{
						Kind:       new(kind),
						ResourceID: new(envResourceId),
					},
					Providers: &model.Providers{
						Azure: &model.ProvidersAzure{
							Scope: new(azureScope),
						},
					},
				},
			},
			errString: ErrUnsupportedComputeKind.Error(),
		},
	}

	for _, tc := range configTests {
		t.Run(tc.name, func(t *testing.T) {
			result, err := getConfiguration(tc.envResource, tc.appResource)
			if tc.errString != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.errString)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.expectedConfig, result)
			}
		})
	}
}

func createAzureProvider() datamodel.Providers {
	return datamodel.Providers{
		Azure: datamodel.ProvidersAzure{
			Scope: azureScope,
		}}
}

func createAWSProvider() datamodel.Providers {
	return datamodel.Providers{
		AWS: datamodel.ProvidersAWS{
			Scope: awsScope,
		}}
}

func TestGetRecipeDefinition(t *testing.T) {
	envResource := model.EnvironmentResource{
		Properties: &model.EnvironmentProperties{
			Compute: &model.KubernetesCompute{
				Kind:       new(kind),
				Namespace:  new(envNamespace),
				ResourceID: new(envResourceId),
			},
			Providers: &model.Providers{
				Azure: &model.ProvidersAzure{
					Scope: new(azureScope),
				},
			},
			Recipes: map[string]map[string]model.RecipePropertiesClassification{
				"Applications.Datastores/mongoDatabases": {
					recipeName: &model.BicepRecipeProperties{
						TemplateKind: to.Ptr(recipes.TemplateKindBicep),
						TemplatePath: new("ghcr.io/radius-project/dev/recipes/mongodatabases/azure:1.0"),
						Parameters: map[string]any{
							"foo": "bar",
						},
					},
					"mongo": &model.BicepRecipeProperties{
						TemplateKind: to.Ptr(recipes.TemplateKindBicep),
						TemplatePath: new("localhost:8000/recipes/mongodatabases:1.0"),
						PlainHTTP:    new(true),
					},
					terraformRecipe: &model.TerraformRecipeProperties{
						TemplateKind:    to.Ptr(recipes.TemplateKindTerraform),
						TemplatePath:    new("Azure/cosmosdb/azurerm"),
						TemplateVersion: new("1.1.0"),
					},
				},
			},
		},
	}
	recipeMetadata := recipes.ResourceMetadata{
		Name:          recipeName,
		EnvironmentID: envResourceId,
		ResourceID:    mongoResourceID,
	}

	t.Run("invalid resource id", func(t *testing.T) {
		metadata := recipeMetadata
		metadata.ResourceID = "invalid-id"
		_, err := getRecipeDefinition(&envResource, &metadata)
		require.Error(t, err)
		require.Contains(t, err.Error(), "'invalid-id' is not a valid resource id")
	})

	t.Run("recipe not found for the resource type", func(t *testing.T) {
		metadata := recipeMetadata
		metadata.ResourceID = redisID
		_, err := getRecipeDefinition(&envResource, &metadata)
		require.Error(t, err)
		require.Contains(t, err.Error(), "could not find recipe")
	})

	t.Run("success-bicep", func(t *testing.T) {
		expected := recipes.EnvironmentDefinition{
			Name:         recipeName,
			Driver:       recipes.TemplateKindBicep,
			ResourceType: "Applications.Datastores/mongoDatabases",
			TemplatePath: "ghcr.io/radius-project/dev/recipes/mongodatabases/azure:1.0",
			Parameters: map[string]any{
				"foo": "bar",
			},
		}
		recipeDef, err := getRecipeDefinition(&envResource, &recipeMetadata)
		require.NoError(t, err)
		require.Equal(t, recipeDef, &expected)
	})

	t.Run("success-bicep-insecure-registry", func(t *testing.T) {
		metadata := recipes.ResourceMetadata{
			Name:          "mongo",
			EnvironmentID: envResourceId,
			ResourceID:    mongoResourceID,
		}
		expected := recipes.EnvironmentDefinition{
			Name:         "mongo",
			Driver:       recipes.TemplateKindBicep,
			ResourceType: "Applications.Datastores/mongoDatabases",
			TemplatePath: "localhost:8000/recipes/mongodatabases:1.0",
			PlainHTTP:    true,
		}
		recipeDef, err := getRecipeDefinition(&envResource, &metadata)
		require.NoError(t, err)
		require.Equal(t, recipeDef, &expected)
	})
	t.Run("success-terraform", func(t *testing.T) {
		recipeMetadata.Name = terraformRecipe
		expected := recipes.EnvironmentDefinition{
			Name:            terraformRecipe,
			Driver:          recipes.TemplateKindTerraform,
			ResourceType:    "Applications.Datastores/mongoDatabases",
			TemplatePath:    "Azure/cosmosdb/azurerm",
			TemplateVersion: "1.1.0",
		}
		recipeDef, err := getRecipeDefinition(&envResource, &recipeMetadata)
		require.NoError(t, err)
		require.Equal(t, recipeDef, &expected)
	})
	t.Run("no recipes registered to the environment", func(t *testing.T) {
		envResourceNilRecipe := envResource
		envResourceNilRecipe.Properties.Recipes = nil
		_, err := getRecipeDefinition(&envResourceNilRecipe, &recipeMetadata)
		require.Error(t, err)
		require.Contains(t, err.Error(), "could not find recipe")
	})
}

func TestGetConfigurationV20250801(t *testing.T) {
	configTests := []struct {
		name           string
		envResource    *modelv20250801.EnvironmentResource
		appResource    *model.ApplicationResource
		expectedConfig *recipes.Configuration
		errString      string
	}{
		{
			name: "azure provider without resource group v20250801",
			envResource: &modelv20250801.EnvironmentResource{
				Properties: &modelv20250801.EnvironmentProperties{
					Providers: &modelv20250801.Providers{
						Azure: &modelv20250801.ProvidersAzure{
							SubscriptionID: new("test-subscription-id"),
						},
						Kubernetes: &modelv20250801.ProvidersKubernetes{
							Namespace: new(envNamespace),
						},
					},
					Simulated: new(false),
				},
			},
			appResource: nil,
			errString:   "providers.azure.resourceGroupName is required when the Azure provider is configured",
		},
		{
			name: "azure provider without subscription id v20250801",
			envResource: &modelv20250801.EnvironmentResource{
				Properties: &modelv20250801.EnvironmentProperties{
					Providers: &modelv20250801.Providers{
						Azure: &modelv20250801.ProvidersAzure{
							ResourceGroupName: new("my-resource-group"),
						},
						Kubernetes: &modelv20250801.ProvidersKubernetes{
							Namespace: new(envNamespace),
						},
					},
					Simulated: new(false),
				},
			},
			appResource: nil,
			errString:   "providers.azure.subscriptionId is required when the Azure provider is configured",
		},
		{
			name: "azure provider with whitespace subscription id v20250801",
			envResource: &modelv20250801.EnvironmentResource{
				Properties: &modelv20250801.EnvironmentProperties{
					Providers: &modelv20250801.Providers{
						Azure: &modelv20250801.ProvidersAzure{
							SubscriptionID:    new("   "),
							ResourceGroupName: new("my-resource-group"),
						},
						Kubernetes: &modelv20250801.ProvidersKubernetes{
							Namespace: new(envNamespace),
						},
					},
					Simulated: new(false),
				},
			},
			appResource: nil,
			errString:   "providers.azure.subscriptionId is required when the Azure provider is configured",
		},
		{
			name: "azure provider with subscription and resource group v20250801",
			envResource: &modelv20250801.EnvironmentResource{
				Properties: &modelv20250801.EnvironmentProperties{
					Providers: &modelv20250801.Providers{
						Azure: &modelv20250801.ProvidersAzure{
							SubscriptionID:    new("85716382-aaaa-aaaa-aaaa-2126e459a123"),
							ResourceGroupName: new("my-resource-group"),
						},
						Kubernetes: &modelv20250801.ProvidersKubernetes{
							Namespace: new(envNamespace),
						},
					},
					Simulated: new(false),
				},
			},
			appResource: nil,
			expectedConfig: &recipes.Configuration{
				Runtime: recipes.RuntimeConfiguration{
					Kubernetes: &recipes.KubernetesRuntime{
						Namespace:            envNamespace,
						EnvironmentNamespace: envNamespace,
					},
				},
				Providers: datamodel.Providers{
					Azure: datamodel.ProvidersAzure{
						Scope: "/subscriptions/85716382-aaaa-aaaa-aaaa-2126e459a123/resourceGroups/my-resource-group",
					},
				},
				Simulated: false,
			},
		},
		{
			name: "aws provider with env resource v20250801",
			envResource: &modelv20250801.EnvironmentResource{
				Properties: &modelv20250801.EnvironmentProperties{
					Providers: &modelv20250801.Providers{
						Aws: &modelv20250801.ProvidersAws{
							AccountID: new("000"),
							Region:    new("cool-region"),
						},
						Kubernetes: &modelv20250801.ProvidersKubernetes{
							Namespace: new(envNamespace),
						},
					},
					Simulated: new(false),
				},
			},
			appResource: nil,
			expectedConfig: &recipes.Configuration{
				Runtime: recipes.RuntimeConfiguration{
					Kubernetes: &recipes.KubernetesRuntime{
						Namespace:            envNamespace,
						EnvironmentNamespace: envNamespace,
					},
				},
				Providers: datamodel.Providers{
					AWS: datamodel.ProvidersAWS{
						Scope: awsScope,
					},
				},
				Simulated: false,
			},
		},
		{
			name: "gcp provider with env resource v20250801",
			envResource: &modelv20250801.EnvironmentResource{
				Properties: &modelv20250801.EnvironmentProperties{
					Providers: &modelv20250801.Providers{
						Gcp: &modelv20250801.ProvidersGcp{
							ProjectID:     new("my-project"),
							ProjectNumber: new("123456789012"),
							Region:        new("us-central1"),
						},
						Kubernetes: &modelv20250801.ProvidersKubernetes{
							Namespace: new(envNamespace),
						},
					},
					Simulated: new(false),
				},
			},
			appResource: nil,
			expectedConfig: &recipes.Configuration{
				Runtime: recipes.RuntimeConfiguration{
					Kubernetes: &recipes.KubernetesRuntime{
						Namespace:            envNamespace,
						EnvironmentNamespace: envNamespace,
					},
				},
				Providers: datamodel.Providers{
					GCP: &datamodel.ProvidersGCP{
						Scope: "/planes/gcp/gcp/projects/my-project/locations/us-central1",
					},
				},
				Simulated: false,
			},
		},
		{
			name: "simulated env v20250801",
			envResource: &modelv20250801.EnvironmentResource{
				Properties: &modelv20250801.EnvironmentProperties{
					Providers: &modelv20250801.Providers{
						Kubernetes: &modelv20250801.ProvidersKubernetes{
							Namespace: new(envNamespace),
						},
					},
					Simulated: new(true),
				},
			},
			appResource: nil,
			expectedConfig: &recipes.Configuration{
				Runtime: recipes.RuntimeConfiguration{
					Kubernetes: &recipes.KubernetesRuntime{
						Namespace:            envNamespace,
						EnvironmentNamespace: envNamespace,
					},
				},
				Simulated: true,
			},
		},
		{
			name: "environment with recipe packs v20250801",
			envResource: &modelv20250801.EnvironmentResource{
				Properties: &modelv20250801.EnvironmentProperties{
					Providers: &modelv20250801.Providers{
						Kubernetes: &modelv20250801.ProvidersKubernetes{
							Namespace: new(envNamespace),
						},
					},
					RecipePacks: []*string{
						new("/planes/radius/local/providers/Radius.Core/recipePacks/kubernetes-pack"),
					},
				},
			},
			appResource: nil,
			expectedConfig: &recipes.Configuration{
				Runtime: recipes.RuntimeConfiguration{
					Kubernetes: &recipes.KubernetesRuntime{
						Namespace:            envNamespace,
						EnvironmentNamespace: envNamespace,
					},
				},
				Simulated: false,
			},
		},
	}

	for _, tc := range configTests {
		t.Run(tc.name, func(t *testing.T) {
			result, err := getConfigurationV20250801(t.Context(), tc.envResource, &arm.ClientOptions{})
			if tc.errString != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.errString)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.expectedConfig, result)
			}
		})
	}
}

func TestGetRecipeDefinitionFromEnvironmentV20250801(t *testing.T) {
	ctx := t.Context()
	armOptions := &arm.ClientOptions{}

	envResource := &modelv20250801.EnvironmentResource{
		Properties: &modelv20250801.EnvironmentProperties{
			Providers: &modelv20250801.Providers{
				Kubernetes: &modelv20250801.ProvidersKubernetes{
					Namespace: new(envNamespace),
				},
			},
			RecipePacks: []*string{
				new("/planes/radius/local/providers/Radius.Core/recipePacks/kubernetes-pack"),
			},
		},
	}

	recipeMetadata := recipes.ResourceMetadata{
		Name:          recipeName,
		EnvironmentID: envResourceId,
		ResourceID:    mongoResourceID,
	}

	t.Run("invalid resource id", func(t *testing.T) {
		metadata := recipeMetadata
		metadata.ResourceID = "invalid-id"
		_, err := getRecipeDefinitionFromEnvironmentV20250801(ctx, envResource, &metadata, armOptions)
		require.Error(t, err)
		require.Contains(t, err.Error(), "'invalid-id' is not a valid resource id")
	})
}

func Test_reconcileRecipeParameters(t *testing.T) {
	tests := []struct {
		name             string
		recipePackParams map[string]any
		envRecipeParams  map[string]map[string]any
		resourceType     string
		expected         map[string]any
	}{
		{
			name: "no environment parameters - returns recipe pack parameters",
			recipePackParams: map[string]any{
				"param1": "value1",
				"param2": 42,
			},
			envRecipeParams: nil,
			resourceType:    "Radius.Compute/containers",
			expected: map[string]any{
				"param1": "value1",
				"param2": 42,
			},
		},
		{
			name: "environment parameters override recipe pack parameters",
			recipePackParams: map[string]any{
				"param1": "originalValue",
				"param2": 42,
			},
			envRecipeParams: map[string]map[string]any{
				"Radius.Compute/containers": {
					"param1": "overriddenValue",
				},
			},
			resourceType: "Radius.Compute/containers",
			expected: map[string]any{
				"param1": "overriddenValue",
				"param2": 42,
			},
		},
		{
			name: "environment parameters add new parameters",
			recipePackParams: map[string]any{
				"param1": "value1",
			},
			envRecipeParams: map[string]map[string]any{
				"Radius.Compute/containers": {
					"param2": "value2",
					"param3": true,
				},
			},
			resourceType: "Radius.Compute/containers",
			expected: map[string]any{
				"param1": "value1",
				"param2": "value2",
				"param3": true,
			},
		},
		{
			name: "environment parameters for different resource type - no override",
			recipePackParams: map[string]any{
				"param1": "value1",
			},
			envRecipeParams: map[string]map[string]any{
				"Radius.Data/postgreSQL": {
					"param2": "value2",
				},
			},
			resourceType: "Radius.Compute/containers",
			expected: map[string]any{
				"param1": "value1",
			},
		},
		{
			name:             "empty recipe pack parameters with environment parameters",
			recipePackParams: map[string]any{},
			envRecipeParams: map[string]map[string]any{
				"Radius.Compute/containers": {
					"param1": "value1",
					"param2": 42,
				},
			},
			resourceType: "Radius.Compute/containers",
			expected: map[string]any{
				"param1": "value1",
				"param2": 42,
			},
		},
		{
			name:             "nil recipe pack parameters with environment parameters",
			recipePackParams: nil,
			envRecipeParams: map[string]map[string]any{
				"Radius.Compute/containers": {
					"param1": "value1",
				},
			},
			resourceType: "Radius.Compute/containers",
			expected: map[string]any{
				"param1": "value1",
			},
		},
		{
			name: "empty environment parameters map",
			recipePackParams: map[string]any{
				"param1": "value1",
			},
			envRecipeParams: map[string]map[string]any{},
			resourceType:    "Radius.Compute/containers",
			expected: map[string]any{
				"param1": "value1",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := reconcileRecipeParameters(tt.recipePackParams, tt.envRecipeParams, tt.resourceType)
			require.Equal(t, tt.expected, result)
		})
	}
}

func Test_parseTerraformModuleSource(t *testing.T) {
	tests := []struct {
		name            string
		location        string
		expectedSource  string
		expectedVersion string
	}{
		{
			name:            "public registry module with version",
			location:        "terraform-aws-modules/rds/aws:6.1.0",
			expectedSource:  "terraform-aws-modules/rds/aws",
			expectedVersion: "6.1.0",
		},
		{
			name:            "private registry module with host and version",
			location:        "app.terraform.io/example-corp/k8s-cluster/azurerm:1.0.0",
			expectedSource:  "app.terraform.io/example-corp/k8s-cluster/azurerm",
			expectedVersion: "1.0.0",
		},
		{
			name:            "private registry module with host port and version",
			location:        "my.registry.com:8443/myteam/securemodule/aws:1.0.0",
			expectedSource:  "my.registry.com:8443/myteam/securemodule/aws",
			expectedVersion: "1.0.0",
		},
		{
			name:            "private registry module with host port and no version is unchanged",
			location:        "my.registry.com:8443/myteam/securemodule/aws",
			expectedSource:  "my.registry.com:8443/myteam/securemodule/aws",
			expectedVersion: "",
		},
		{
			name:            "registry module with submodule path and version",
			location:        "terraform-aws-modules/rds/aws//modules/db_instance:6.1.0",
			expectedSource:  "terraform-aws-modules/rds/aws//modules/db_instance",
			expectedVersion: "6.1.0",
		},
		{
			name:            "registry module without version is unchanged",
			location:        "terraform-aws-modules/rds/aws",
			expectedSource:  "terraform-aws-modules/rds/aws",
			expectedVersion: "",
		},
		{
			name:            "http archive source is left untouched",
			location:        "http://localhost:8999/kubernetes-redis.zip//modules",
			expectedSource:  "http://localhost:8999/kubernetes-redis.zip//modules",
			expectedVersion: "",
		},
		{
			name:            "git ssh source with user component is left untouched",
			location:        "git::ssh://git@github.com/org/repo.git",
			expectedSource:  "git::ssh://git@github.com/org/repo.git",
			expectedVersion: "",
		},
		{
			name:            "git https source with ref is left untouched",
			location:        "git::https://github.com/org/repo.git?ref=v1.2.3",
			expectedSource:  "git::https://github.com/org/repo.git?ref=v1.2.3",
			expectedVersion: "",
		},
		{
			name:            "scp-style git host colon before final slash is not treated as version",
			location:        "git@github.com:org/repo",
			expectedSource:  "git@github.com:org/repo",
			expectedVersion: "",
		},
		{
			name:            "shorthand without slash is not treated as version",
			location:        "git@host:repo",
			expectedSource:  "git@host:repo",
			expectedVersion: "",
		},
		{
			name:            "trailing colon with empty version is unchanged",
			location:        "terraform-aws-modules/rds/aws:",
			expectedSource:  "terraform-aws-modules/rds/aws:",
			expectedVersion: "",
		},
		{
			name:            "local relative path is unchanged",
			location:        "./modules/redis",
			expectedSource:  "./modules/redis",
			expectedVersion: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			source, version := parseTerraformModuleSource(tt.location)
			require.Equal(t, tt.expectedSource, source)
			require.Equal(t, tt.expectedVersion, version)
		})
	}
}
