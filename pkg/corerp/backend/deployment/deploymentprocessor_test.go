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

package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/azure/clientv2"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/corerp/handlers"
	"github.com/radius-project/radius/pkg/corerp/model"
	"github.com/radius-project/radius/pkg/corerp/renderers"
	"github.com/radius-project/radius/pkg/corerp/renderers/container"
	dsrp_dm "github.com/radius-project/radius/pkg/datastoresrp/datamodel"
	dynamicrp_dm "github.com/radius-project/radius/pkg/dynamicrp/datamodel"
	"github.com/radius-project/radius/pkg/portableresources"
	pr_renderers "github.com/radius-project/radius/pkg/portableresources/renderers"
	"github.com/radius-project/radius/pkg/resourcemodel"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/resources"
	resources_azure "github.com/radius-project/radius/pkg/ucp/resources/azure"
	resources_kubernetes "github.com/radius-project/radius/pkg/ucp/resources/kubernetes"
	"github.com/radius-project/radius/test/testutil"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
)

type SharedMocks struct {
	model           model.ApplicationModel
	databaseClient  *database.MockClient
	resourceHandler *handlers.MockResourceHandler
	renderer        *renderers.MockRenderer
	mctrl           *gomock.Controller
	testApp         datamodel.Application
	testEnv         datamodel.Environment
}

func setup(t *testing.T) SharedMocks {
	ctrl := gomock.NewController(t)

	renderer := renderers.NewMockRenderer(ctrl)
	resourceHandler := handlers.NewMockResourceHandler(ctrl)

	model := model.NewModel(
		[]model.RadiusResourceModel{
			{
				ResourceType: container.ResourceType,
				Renderer:     renderer,
			},
		},
		[]model.OutputResourceModel{
			{
				ResourceType: resourcemodel.ResourceType{
					Type:     model.AnyResourceType,
					Provider: resourcemodel.ProviderKubernetes,
				},
				ResourceHandler: resourceHandler,
			},
			{
				ResourceType: resourcemodel.ResourceType{
					Type:     resources_azure.ResourceTypeAuthorizationRoleAssignment,
					Provider: resourcemodel.ProviderAzure,
				},
			},
			{
				ResourceType: resourcemodel.ResourceType{
					Type:     "Test.Namespace/testResources",
					Provider: "test",
				},
				ResourceHandler: resourceHandler,
			},
		},
		map[string]bool{
			resourcemodel.ProviderKubernetes: true,
			resourcemodel.ProviderAzure:      true,
		})

	app := datamodel.Application{
		ID: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/applications/test-application",
		Properties: datamodel.ApplicationProperties{
			BasicResourceProperties: rpv1.BasicResourceProperties{
				Environment: "/subscriptions/test-sub/resourceGroups/test-group/providers/Applications.Core/environments/test-env",
			},
		},
	}

	env := datamodel.Environment{
		ID:   "/subscriptions/test-sub/resourceGroups/test-group/providers/Applications.Core/environments/test-env",
		Name: "test-env",
		Properties: datamodel.EnvironmentProperties{
			Compute: rpv1.EnvironmentCompute{
				Kind: "kubernetes",
				KubernetesCompute: rpv1.KubernetesComputeProperties{
					ResourceID: "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/testGroup/providers/Microsoft.ContainerService/managedClusters/radiusTestCluster",
					Namespace:  "default",
				},
			},
		},
	}

	databaseClient := database.NewMockClient(ctrl)
	return SharedMocks{
		model:           model,
		databaseClient:  databaseClient,
		resourceHandler: resourceHandler,
		renderer:        renderer,
		mctrl:           ctrl,
		testApp:         app,
		testEnv:         env,
	}
}

func getTestResource() datamodel.ContainerResource {
	rawDataModel := testutil.ReadFixture("containerresourcedatamodel.json")
	testResource := &datamodel.ContainerResource{}
	_ = json.Unmarshal(rawDataModel, testResource)
	return *testResource
}

func getLowerCaseTestResource() datamodel.ContainerResource {
	rawDataModel := testutil.ReadFixture("containerresourcedatamodellowercase.json")
	testResource := &datamodel.ContainerResource{}
	_ = json.Unmarshal(rawDataModel, testResource)
	return *testResource
}

func getUpperCaseTestResource() datamodel.ContainerResource {
	rawDataModel := testutil.ReadFixture("containerresourcedatamodeluppercase.json")
	testResource := &datamodel.ContainerResource{}
	_ = json.Unmarshal(rawDataModel, testResource)
	return *testResource
}

func getTestRendererOutput() renderers.RendererOutput {
	testOutputResources := []rpv1.OutputResource{
		{
			LocalID: rpv1.LocalIDService,
			CreateResource: &rpv1.Resource{
				ResourceType: resourcemodel.ResourceType{
					Type:     resources_kubernetes.ResourceTypeService,
					Provider: resourcemodel.ProviderKubernetes,
				},
			},
		},
	}

	rendererOutput := renderers.RendererOutput{
		Resources: testOutputResources,
		ComputedValues: map[string]rpv1.ComputedValueReference{
			"url": {
				Value: "http://test-application/test-route:8080",
			},
		},
	}
	return rendererOutput
}

func getTestResourceID(id string) resources.ID {
	resourceID, err := resources.ParseResource(id)
	if err != nil {
		panic(err)
	}

	return resourceID
}

func buildDynamicResourceWithRecipe() dynamicrp_dm.DynamicResource {
	return dynamicrp_dm.DynamicResource{
		ID: "/planes/radius/local/resourcegroups/default/providers/Test.Datastores/postgres/postgresudt",
		Properties: map[string]any{
			"application": "/subscriptions/test-sub/resourceGroups/test-group/providers/Applications.Core/applications/testApplication",
			"environment": "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/environments/env0",
			"status": map[string]any{
				"outputResources": []map[string]any{
					{
						"id":            "/planes/kubernetes/local/namespaces/todoenvudt-todoappudt/providers/core/Service/postgres-4h4z6i5v7uqm2",
						"localID":       "",
						"radiusManaged": true,
					},
				},
				"binding": map[string]any{
					"connectionString": "Server=mydb;User=admin;",
					"databaseName":     "testdb",
				},
			},
		},
	}
}

func buildMongoDBWithRecipe() dsrp_dm.MongoDatabase {
	return dsrp_dm.MongoDatabase{
		ID: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Datastores/mongoDatabases/test-mongo",
		Properties: dsrp_dm.MongoDatabaseProperties{
			BasicResourceProperties: rpv1.BasicResourceProperties{
				Application: "/subscriptions/test-sub/resourceGroups/test-group/providers/Applications.Core/applications/testApplication",
				Environment: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/environments/env0",
			},
		},
		RecipeData: portableresources.RecipeData{
			RecipeProperties: portableresources.RecipeProperties{
				ResourceRecipe: portableresources.ResourceRecipe{
					Name: "mongoDB",
					Parameters: map[string]any{
						"ResourceGroup": "testRG",
						"Subscription":  "Radius-Test",
					},
				},
				TemplatePath: "ghcr.io/testpublicrecipe/bicep/modules/mongodatabases:v1",
			},
			APIVersion: clientv2.DocumentDBManagementClientAPIVersion,
			Resources: []string{"/subscriptions/test-sub/resourceGroups/test-group/providers/Microsoft.DocumentDB/databaseAccounts/test-account",
				"/subscriptions/test-sub/resourceGroups/test-group/providers/Microsoft.DocumentDB/databaseAccounts/test-account/mongodbDatabases/test-database"},
		},
	}
}

func buildMongoDBResourceDataWithRecipeAndSecrets() ResourceData {
	testResource := buildMongoDBWithRecipe()

	secretValues := map[string]rpv1.SecretValueReference{}
	secretValues[pr_renderers.ConnectionStringValue] = rpv1.SecretValueReference{
		Value: "test-connection-string",
	}

	computedValues := map[string]any{
		pr_renderers.DatabaseNameValue: "db",
	}

	testResource.ComputedValues = computedValues
	testResource.SecretValues = secretValues

	dbResourceType := resourcemodel.ResourceType{
		Type:     "Microsoft.DocumentDB/databaseAccounts/mongodbDatabases",
		Provider: resourcemodel.ProviderAzure,
	}
	outputResources := []rpv1.OutputResource{
		{
			LocalID:       rpv1.LocalIDAzureCosmosAccount,
			ID:            resources.MustParse("/subscriptions/test-sub/resourceGroups/test-group/providers/Microsoft.DocumentDB/databaseAccounts/test-account"),
			RadiusManaged: new(true),
		},
		{
			LocalID: rpv1.LocalIDAzureCosmosDBMongo,
			ID:      resources.MustParse("/subscriptions/test-sub/resourceGroups/test-group/providers/Microsoft.DocumentDB/databaseAccounts/test-account/mongodbDatabases/test-database"),
			CreateResource: &rpv1.Resource{
				ResourceType: dbResourceType,
				Data: map[string]any{
					"properties": map[string]any{
						"resource": map[string]string{
							"id": "test-database",
						},
					},
				},
				Dependencies: []string{rpv1.LocalIDAzureCosmosAccount},
			},
			RadiusManaged: new(true),
		},
	}

	return ResourceData{
		ID:              getTestResourceID(testResource.ID),
		OutputResources: outputResources,
		Resource:        &testResource,
		ComputedValues:  computedValues,
		SecretValues:    secretValues,
		RecipeData:      testResource.RecipeData}
}

func Test_Render(t *testing.T) {
	ctx := t.Context()

	env := datamodel.Environment{
		ID: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/environments/env0",
		Properties: datamodel.EnvironmentProperties{
			Compute: rpv1.EnvironmentCompute{
				Kind: rpv1.KubernetesComputeKind,
				KubernetesCompute: rpv1.KubernetesComputeProperties{
					Namespace: "radius-test",
				},
			},
		},
	}

	t.Run("verify render success", func(t *testing.T) {
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getTestResource()
		testRendererOutput := getTestRendererOutput()
		resourceID := getTestResourceID(testResource.ID)

		depId1, _ := resources.ParseResource("/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Datastores/mongoDatabases/test-mongo")
		requiredResources := []resources.ID{depId1}

		mocks.renderer.EXPECT().Render(gomock.Any(), gomock.Any(), gomock.Any()).Times(1).Return(testRendererOutput, nil)
		mocks.renderer.EXPECT().GetDependencyIDs(gomock.Any(), gomock.Any()).Times(1).Return(requiredResources, nil, nil)

		cr := database.Object{
			ID:   testResource.ID,
			Data: testResource,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&cr, nil)
		application := datamodel.Application{
			ID: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/applications/test-application",
			Properties: datamodel.ApplicationProperties{
				BasicResourceProperties: rpv1.BasicResourceProperties{
					Environment: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/environments/env0",
				},
			},
		}
		ar := database.Object{
			ID:   application.ID,
			Data: application,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&ar, nil)
		er := database.Object{
			ID:   env.ID,
			Data: env,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&er, nil)

		mongoResource := dsrp_dm.MongoDatabase{
			ID: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Datastores/mongoDatabases/test-mongo",
			Properties: dsrp_dm.MongoDatabaseProperties{
				BasicResourceProperties: rpv1.BasicResourceProperties{
					Environment: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/environments/env0",
				},
			},
		}
		mr := database.Object{
			ID:   mongoResource.ID,
			Data: mongoResource,
		}

		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&mr, nil)

		rendererOutput, err := dp.Render(ctx, resourceID, &testResource)
		require.NoError(t, err)
		require.Equal(t, len(testRendererOutput.Resources), len(rendererOutput.Resources))
	})

	t.Run("verify render success lowercase resourcetype", func(t *testing.T) {
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getLowerCaseTestResource()
		testRendererOutput := getTestRendererOutput()
		resourceID := getTestResourceID(testResource.ID)

		mocks.renderer.EXPECT().Render(gomock.Any(), gomock.Any(), gomock.Any()).Times(1).Return(testRendererOutput, nil)
		mocks.renderer.EXPECT().GetDependencyIDs(gomock.Any(), gomock.Any()).Times(1).Return([]resources.ID{}, nil, nil)

		cr := database.Object{
			ID:   testResource.ID,
			Data: testResource,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&cr, nil)
		application := datamodel.Application{
			ID: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/applications/test-application",
			Properties: datamodel.ApplicationProperties{
				BasicResourceProperties: rpv1.BasicResourceProperties{
					Environment: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/environments/env0",
				},
			},
		}
		ar := database.Object{
			ID:   application.ID,
			Data: application,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&ar, nil)
		er := database.Object{
			ID:   env.ID,
			Data: env,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&er, nil)

		rendererOutput, err := dp.Render(ctx, resourceID, &testResource)
		require.NoError(t, err)
		require.Equal(t, len(testRendererOutput.Resources), len(rendererOutput.Resources))
	})

	t.Run("verify render success uppercase resourcetype", func(t *testing.T) {
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getUpperCaseTestResource()
		testRendererOutput := getTestRendererOutput()
		resourceID := getTestResourceID(testResource.ID)

		mocks.renderer.EXPECT().Render(gomock.Any(), gomock.Any(), gomock.Any()).Times(1).Return(testRendererOutput, nil)
		mocks.renderer.EXPECT().GetDependencyIDs(gomock.Any(), gomock.Any()).Times(1).Return([]resources.ID{}, nil, nil)

		cr := database.Object{
			ID:   testResource.ID,
			Data: testResource,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&cr, nil)
		application := datamodel.Application{
			ID: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/applications/test-application",
			Properties: datamodel.ApplicationProperties{
				BasicResourceProperties: rpv1.BasicResourceProperties{
					Environment: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/environments/env0",
				},
			},
		}
		ar := database.Object{
			ID:   application.ID,
			Data: application,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&ar, nil)
		er := database.Object{
			ID:   env.ID,
			Data: env,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&er, nil)

		rendererOutput, err := dp.Render(ctx, resourceID, &testResource)
		require.NoError(t, err)
		require.Equal(t, len(testRendererOutput.Resources), len(rendererOutput.Resources))
	})

	t.Run("verify render error", func(t *testing.T) {
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getTestResource()
		resourceID := getTestResourceID(testResource.ID)

		mocks.renderer.EXPECT().GetDependencyIDs(gomock.Any(), gomock.Any()).Times(1).Return([]resources.ID{}, nil, nil)
		mocks.renderer.EXPECT().Render(gomock.Any(), gomock.Any(), gomock.Any()).Times(1).Return(renderers.RendererOutput{}, errors.New("failed to render the resource"))

		cr := database.Object{
			ID:   testResource.ID,
			Data: testResource,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&cr, nil)
		application := datamodel.Application{
			ID: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/applications/test-application",
			Properties: datamodel.ApplicationProperties{
				BasicResourceProperties: rpv1.BasicResourceProperties{
					Environment: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/environments/env0",
				},
			},
		}
		ar := database.Object{
			ID:   application.ID,
			Data: application,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&ar, nil)
		er := database.Object{
			ID:   env.ID,
			Data: env,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&er, nil)

		_, err := dp.Render(ctx, resourceID, &testResource)
		require.Error(t, err, "failed to render the resource")
	})

	t.Run("Resource not found in data store", func(t *testing.T) {
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getTestResource()
		resourceID := getTestResourceID(testResource.ID)

		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&database.Object{}, &database.ErrNotFound{ID: testResource.ID})

		_, err := dp.Render(ctx, resourceID, &testResource)
		require.Error(t, err)
		require.Equal(t, v1.CodeInvalid, err.(*v1.ErrClientRP).Code)
		require.Equal(t, "resource \"/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/containers/test-resource\" does not exist", err.(*v1.ErrClientRP).Message)
	})

	t.Run("Data store access error", func(t *testing.T) {
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getTestResource()
		resourceID := getTestResourceID(testResource.ID)

		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&database.Object{}, errors.New("failed to connect to data store"))

		_, err := dp.Render(ctx, resourceID, &testResource)
		require.Error(t, err)
		require.Equal(t, "failed to fetch the resource \"/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/containers/test-resource\". Err: failed to connect to data store", err.Error())
	})

	t.Run("Invalid resource type", func(t *testing.T) {
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testInvalidResourceID := "/subscriptions/test-sub/resourceGroups/test-group/providers/Applications.foo/foo/foo"
		testResource := getTestResource()
		resourceID := getTestResourceID(testInvalidResourceID)

		_, err := dp.Render(ctx, resourceID, &testResource)
		require.Error(t, err, "radius resource type 'Applications.foo/foo' is unsupported")
	})

	t.Run("Invalid application id", func(t *testing.T) {
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getTestResource()
		resourceID := getTestResourceID(testResource.ID)
		testResource.Properties.Application = "invalid-app-id"

		cr := database.Object{
			ID:   testResource.ID,
			Data: testResource,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&cr, nil)

		_, err := dp.Render(ctx, resourceID, &testResource)
		require.Error(t, err)
		require.Equal(t, v1.CodeInvalid, err.(*v1.ErrClientRP).Code)
		require.Equal(t, "application ID \"invalid-app-id\" for the resource \"/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/containers/test-resource\" is not a valid id. Error: 'invalid-app-id' is not a valid resource id", err.(*v1.ErrClientRP).Message)
	})

	t.Run("Missing application id", func(t *testing.T) {
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getTestResource()
		resourceID := getTestResourceID(testResource.ID)
		testResource.Properties.Application = ""

		cr := database.Object{
			ID:   testResource.ID,
			Data: testResource,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&cr, nil)

		_, err := dp.Render(ctx, resourceID, &testResource)
		require.Error(t, err)
		require.Equal(t, "application ID is not set for the resource \"/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/containers/test-resource\"", err.Error())
	})

	t.Run("Invalid application resource type", func(t *testing.T) {
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getTestResource()
		resourceID := getTestResourceID(testResource.ID)
		testResource.Properties.Application = "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/app/test-application"

		cr := database.Object{
			ID:   testResource.ID,
			Data: testResource,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&cr, nil)

		_, err := dp.Render(ctx, resourceID, &testResource)
		require.Error(t, err)
		require.Equal(t, v1.CodeInvalid, err.(*v1.ErrClientRP).Code)
		require.Equal(t, "linked \"/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/app/test-application\" has invalid Applications.Core/applications resource type.", err.(*v1.ErrClientRP).Message)
	})

	t.Run("Missing output resource provider", func(t *testing.T) {
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getTestResource()
		testRendererOutput := getTestRendererOutput()
		resourceID := getTestResourceID(testResource.ID)

		testRendererOutput.Resources[0].CreateResource.ResourceType.Provider = ""

		mocks.renderer.EXPECT().Render(gomock.Any(), gomock.Any(), gomock.Any()).Times(1).Return(testRendererOutput, nil)
		mocks.renderer.EXPECT().GetDependencyIDs(gomock.Any(), gomock.Any()).Times(1).Return([]resources.ID{}, nil, nil)

		cr := database.Object{
			ID:   testResource.ID,
			Data: testResource,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&cr, nil)
		application := datamodel.Application{
			ID: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/applications/test-application",
			Properties: datamodel.ApplicationProperties{
				BasicResourceProperties: rpv1.BasicResourceProperties{
					Environment: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/environments/env0",
				},
			},
		}
		ar := database.Object{
			ID:   application.ID,
			Data: application,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&ar, nil)
		er := database.Object{
			ID:   env.ID,
			Data: env,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&er, nil)

		_, err := dp.Render(ctx, resourceID, &testResource)
		require.Error(t, err, "output resource \"Deployment\" does not have a provider specified")
	})

	t.Run("Unsupported output resource provider", func(t *testing.T) {
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getTestResource()
		testRendererOutput := getTestRendererOutput()
		resourceID := getTestResourceID(testResource.ID)

		testRendererOutput.Resources[0].CreateResource.ResourceType.Provider = "unknown"

		mocks.renderer.EXPECT().GetDependencyIDs(gomock.Any(), gomock.Any()).Times(1).Return([]resources.ID{}, nil, nil)

		cr := database.Object{
			ID:   testResource.ID,
			Data: testResource,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&cr, nil)
		application := datamodel.Application{
			ID: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/applications/test-application",
			Properties: datamodel.ApplicationProperties{
				BasicResourceProperties: rpv1.BasicResourceProperties{
					Environment: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/environments/env0",
				},
			},
		}
		ar := database.Object{
			ID:   application.ID,
			Data: application,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&ar, nil)
		er := database.Object{
			ID:   env.ID,
			Data: env,
		}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&er, nil)

		mocks.renderer.EXPECT().Render(gomock.Any(), gomock.Any(), gomock.Any()).Times(1).Return(testRendererOutput, nil)

		_, err := dp.Render(ctx, resourceID, &testResource)
		require.Error(t, err, "provider unknown is not configured. Cannot support resource type azure.roleassignment")
	})
}

func setupDeployMocks(mocks SharedMocks, simulated bool) {
	testResource := getTestResource()
	cr := database.Object{
		ID:   testResource.ID,
		Data: testResource,
	}
	mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&cr, nil)

	app := datamodel.Application{
		ID: "/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Core/applications/test-application",
		Properties: datamodel.ApplicationProperties{
			BasicResourceProperties: rpv1.BasicResourceProperties{
				Environment: "/subscriptions/test-sub/resourceGroups/test-group/providers/Applications.Core/environments/test-env",
			},
		},
	}

	ar := database.Object{
		ID:   mocks.testApp.ID,
		Data: app,
	}
	mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&ar, nil)

	env := datamodel.Environment{
		ID:   "/subscriptions/test-sub/resourceGroups/test-group/providers/Applications.Core/environments/test-env",
		Name: "test-env",
		Properties: datamodel.EnvironmentProperties{
			Compute: rpv1.EnvironmentCompute{
				Kind: "kubernetes",
				KubernetesCompute: rpv1.KubernetesComputeProperties{
					ResourceID: "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/testGroup/providers/Microsoft.ContainerService/managedClusters/radiusTestCluster",
					Namespace:  "default",
				},
			},
		},
	}

	if simulated {
		env.Properties.Simulated = true
	}

	er := database.Object{
		ID:   mocks.testEnv.ID,
		Data: env,
	}
	mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&er, nil)
}

func Test_Deploy(t *testing.T) {
	t.Run("Verify deploy success", func(t *testing.T) {
		ctx := t.Context()
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getTestResource()
		testRendererOutput := getTestRendererOutput()
		resourceID := getTestResourceID(testResource.ID)
		kubeProp := map[string]string{
			handlers.KubernetesKindKey:       "Service",
			handlers.KubernetesAPIVersionKey: "v1",
			handlers.KubernetesNamespaceKey:  "test-namespace",
			handlers.ResourceName:            "test-deployment",
		}

		expectedID := resources_kubernetes.IDFromParts(
			resources_kubernetes.PlaneNameTODO,
			"",
			kubeProp[handlers.KubernetesKindKey],
			kubeProp[handlers.KubernetesNamespaceKey],
			kubeProp[handlers.ResourceName])

		setupDeployMocks(mocks, false)

		mocks.resourceHandler.
			EXPECT().
			Put(gomock.Any(), gomock.Any()).Times(1).
			DoAndReturn(func(ctx context.Context, options *handlers.PutOptions) (map[string]string, error) {
				options.Resource.ID = expectedID
				return kubeProp, nil
			})

		deploymentOutput, err := dp.Deploy(ctx, resourceID, testRendererOutput)

		require.NoError(t, err)
		require.Equal(t, len(testRendererOutput.Resources), len(deploymentOutput.DeployedOutputResources))
		require.NotEqual(t, resources.ID{}, deploymentOutput.DeployedOutputResources[0].ID)
		require.Equal(t, map[string]any{"url": testRendererOutput.ComputedValues["url"].Value}, deploymentOutput.ComputedValues)
	})

	t.Run("Verify deploy success with simulated env", func(t *testing.T) {
		ctx := t.Context()
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getTestResource()
		testRendererOutput := getTestRendererOutput()
		resourceID := getTestResourceID(testResource.ID)

		setupDeployMocks(mocks, true)

		// Note: No PUT call is made on the mocks to actually deploy the resource
		deploymentOutput, err := dp.Deploy(ctx, resourceID, testRendererOutput)

		require.NoError(t, err)
		require.Equal(t, len(testRendererOutput.Resources), len(deploymentOutput.DeployedOutputResources))
	})

	t.Run("Verify control-plane Secret reference is denied before apply", func(t *testing.T) {
		ctx := t.Context()
		mocks := setup(t)
		opts := authz.Options{Mode: authz.ModeEnforce, ControlPlaneSecrets: []string{"database-secret"}}
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: opts}

		testResource := getTestResource()
		testRendererOutput := getTestRendererOutput()
		testRendererOutput.Resources[0].CreateResource.Data = deploymentWith("radius-system", func(s *corev1.PodSpec) {
			s.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "database-secret"}}
		})
		resourceID := getTestResourceID(testResource.ID)

		setupDeployMocks(mocks, false)
		mocks.resourceHandler.EXPECT().Put(gomock.Any(), gomock.Any()).Times(0)

		_, err := dp.Deploy(ctx, resourceID, testRendererOutput)
		denied, ok := errors.AsType[*authz.DeniedError](err)
		require.True(t, ok, "expected a denial, got %v", err)
		require.Equal(t, authz.RuleControlPlaneSecret, denied.Rule)
	})

	t.Run("Verify deploy failure", func(t *testing.T) {
		ctx := t.Context()
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getTestResource()
		testRendererOutput := getTestRendererOutput()
		resourceID := getTestResourceID(testResource.ID)

		setupDeployMocks(mocks, false)

		mocks.resourceHandler.EXPECT().Put(gomock.Any(), gomock.Any()).Times(1).Return(nil, errors.New("failed to deploy the resource"))

		_, err := dp.Deploy(ctx, resourceID, testRendererOutput)
		require.Error(t, err)
	})

	t.Run("Output resource dependency missing local ID", func(t *testing.T) {
		ctx := t.Context()
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getTestResource()
		testRendererOutput := getTestRendererOutput()
		resourceID := getTestResourceID(testResource.ID)

		testRendererOutput.Resources[0].CreateResource.Dependencies = []string{""}

		setupDeployMocks(mocks, false)

		_, err := dp.Deploy(ctx, resourceID, testRendererOutput)

		require.ErrorContains(t, err, "missing localID for outputresource")
	})

	t.Run("Invalid output resource type", func(t *testing.T) {
		ctx := t.Context()
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getTestResource()
		testRendererOutput := getTestRendererOutput()
		resourceID := getTestResourceID(testResource.ID)

		testRendererOutput.Resources[0].CreateResource.ResourceType = resourcemodel.ResourceType{Provider: resourcemodel.ProviderAzure, Type: "foo"}

		setupDeployMocks(mocks, false)

		_, err := dp.Deploy(ctx, resourceID, testRendererOutput)

		require.ErrorContains(t, err, "output resource kind 'Provider: azure, Type: foo' is unsupported")
	})

	t.Run("Missing output resource identity", func(t *testing.T) {
		ctx := t.Context()
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getTestResource()
		testRendererOutput := getTestRendererOutput()
		resourceID := getTestResourceID(testResource.ID)

		mocks.resourceHandler.
			EXPECT().
			Put(gomock.Any(), gomock.Any()).Times(1).
			DoAndReturn(func(ctx context.Context, options *handlers.PutOptions) (map[string]string, error) {
				options.Resource.ID = resources.ID{}
				return map[string]string{}, nil
			})

		setupDeployMocks(mocks, false)
		_, err := dp.Deploy(ctx, resourceID, testRendererOutput)

		require.ErrorContains(t, err, `output resource "Service" does not have an id. This is a bug in the handler`)
	})
}

func Test_Delete(t *testing.T) {

	t.Run("Verify delete success", func(t *testing.T) {
		ctx := t.Context()
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getTestResource()
		resourceID := getTestResourceID(testResource.ID)

		mocks.resourceHandler.EXPECT().Delete(gomock.Any(), gomock.Any()).Times(1).Return(nil)

		err := dp.Delete(ctx, resourceID, testResource.Properties.Status.OutputResources)
		require.NoError(t, err)
	})

	t.Run("Verify delete failure", func(t *testing.T) {
		ctx := t.Context()
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getTestResource()
		resourceID := getTestResourceID(testResource.ID)

		mocks.resourceHandler.EXPECT().Delete(gomock.Any(), gomock.Any()).Times(1).Return(errors.New("failed to delete the resource"))

		err := dp.Delete(ctx, resourceID, testResource.Properties.Status.OutputResources)
		require.Error(t, err)
	})

	t.Run("Verify delete with no output resources", func(t *testing.T) {
		ctx := t.Context()
		mocks := setup(t)
		dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

		testResource := getTestResource()
		resourceID := getTestResourceID(testResource.ID)
		testResource.Properties.Status.OutputResources = []rpv1.OutputResource{}

		mocks.resourceHandler.EXPECT().Delete(gomock.Any(), gomock.Any()).Times(0).Return(nil)

		err := dp.Delete(ctx, resourceID, testResource.Properties.Status.OutputResources)
		require.NoError(t, err)
	})
}

func Test_getEnvOptions_PublicEndpointOverride(t *testing.T) {
	ctx := t.Context()
	mocks := setup(t)
	dp := deploymentProcessor{appmodel: mocks.model, databaseClient: nil, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

	env := &datamodel.Environment{
		ID:   "/subscriptions/test-sub/resourceGroups/test-group/providers/Applications.Core/environments/test-env",
		Name: "test-env",
		Properties: datamodel.EnvironmentProperties{
			Compute: rpv1.EnvironmentCompute{
				Kind: rpv1.KubernetesComputeKind,
				KubernetesCompute: rpv1.KubernetesComputeProperties{
					Namespace: "radius-system",
				},
				Identity: &rpv1.IdentitySettings{},
			},
			Providers: datamodel.Providers{
				Azure: datamodel.ProvidersAzure{
					Scope: "/subscriptions/subid/resourceGroups/rgName",
				},
			},
		},
	}

	t.Run("Verify getEnvOptions succeeds (host:port)", func(t *testing.T) {
		os.Setenv("RADIUS_PUBLIC_ENDPOINT_OVERRIDE", "localhost:8000")
		defer os.Unsetenv("RADIUS_PUBLIC_ENDPOINT_OVERRIDE")

		options, err := dp.getEnvOptions(ctx, env)
		require.NoError(t, err)

		require.True(t, options.Gateway.PublicEndpointOverride)
		require.Equal(t, options.Gateway.Hostname, "localhost")
		require.Equal(t, options.Gateway.Port, "8000")
		require.Equal(t, options.Gateway.ExternalIP, "")
	})

	t.Run("Verify getEnvOptions succeeds (host)", func(t *testing.T) {
		os.Setenv("RADIUS_PUBLIC_ENDPOINT_OVERRIDE", "www.contoso.com")
		defer os.Unsetenv("RADIUS_PUBLIC_ENDPOINT_OVERRIDE")

		options, err := dp.getEnvOptions(ctx, env)
		require.NoError(t, err)

		require.True(t, options.Gateway.PublicEndpointOverride)
		require.Equal(t, options.Gateway.Hostname, "www.contoso.com")
		require.Equal(t, options.Gateway.Port, "")
		require.Equal(t, options.Gateway.ExternalIP, "")
	})

	t.Run("Verify getEnvOptions fails (URL)", func(t *testing.T) {
		os.Setenv("RADIUS_PUBLIC_ENDPOINT_OVERRIDE", "http://localhost:8000")
		defer os.Unsetenv("RADIUS_PUBLIC_ENDPOINT_OVERRIDE")

		options, err := dp.getEnvOptions(ctx, env)
		require.Error(t, err)
		require.EqualError(t, err, "a URL is not accepted here. Please reinstall Radius with a valid public endpoint using rad install kubernetes --reinstall --public-endpoint-override <your-endpoint>")
		require.Equal(t, options, renderers.EnvironmentOptions{})
	})
}

func Test_getResourceDataByID(t *testing.T) {
	ctx := t.Context()
	mocks := setup(t)
	dp := deploymentProcessor{appmodel: mocks.model, databaseClient: mocks.databaseClient, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

	t.Run("Get recipe data from connected mongoDB resources", func(t *testing.T) {
		depId, _ := resources.ParseResource("/subscriptions/test-subscription/resourceGroups/test-resource-group/providers/Applications.Datastores/mongoDatabases/test-mongo")
		mongoResource := buildMongoDBWithRecipe()
		mongoResource.PortableResourceMetadata.RecipeData = portableresources.RecipeData{}
		mr := database.Object{
			ID:   mongoResource.ID,
			Data: mongoResource,
		}

		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&mr, nil)

		resourceData, err := dp.getResourceDataByID(ctx, depId)
		require.NoError(t, err)
		require.Equal(t, resourceData.RecipeData, mongoResource.RecipeData)
	})

	t.Run("Get outputresources from Dynamic Resource", func(t *testing.T) {
		depId, _ := resources.ParseResource("/planes/radius/local/resourcegroups/default/providers/Test.Datastores/postgres/postgresudt")
		postgresResource := buildDynamicResourceWithRecipe()

		mr := database.Object{
			ID:   postgresResource.ID,
			Data: postgresResource,
		}

		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&mr, nil)

		resourceData, err := dp.getResourceDataByID(ctx, depId)
		require.NoError(t, err)
		require.Equal(t, resourceData.OutputResources, postgresResource.OutputResources())

	})

	t.Run("Encrypted values of a Dynamic Resource are not used", func(t *testing.T) {
		resource := buildDynamicResourceWithRecipe()
		resource.Properties["username"] = "admin"
		resource.Properties["password"] = map[string]any{"version": float64(1), "encrypted": "Y2lwaGVydGV4dA==", "nonce": "MTIzNDU2Nzg5MDEy", "ad": "aGFzaA=="}
		mocks.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any()).Times(1).Return(&database.Object{ID: resource.ID, Data: resource}, nil)

		resourceData, err := dp.getResourceDataByID(ctx, resources.MustParse(resource.ID))
		require.NoError(t, err)
		properties := resourceData.Resource.(*dynamicrp_dm.DynamicResource).Properties
		require.Equal(t, "admin", properties["username"])
		require.Contains(t, properties, "password")
		require.Nil(t, properties["password"])
	})
}

func Test_fetchSecrets(t *testing.T) {
	ctx := t.Context()

	mocks := setup(t)
	dp := deploymentProcessor{appmodel: mocks.model, databaseClient: nil, k8sClient: nil, k8sClientSet: nil, authorization: authz.Options{}}

	t.Run("Get secrets from recipe data when resource has associated recipe", func(t *testing.T) {
		mongoResource := buildMongoDBResourceDataWithRecipeAndSecrets()

		secret := "mongodb://testUser:testPassword@testAccount1.mongo.cosmos.azure.com:10255/db?ssl=true"
		mongoResource.SecretValues[pr_renderers.ConnectionStringValue] = rpv1.SecretValueReference{Value: secret}
		secretValues, err := dp.FetchSecrets(ctx, mongoResource)
		require.NoError(t, err)
		require.Equal(t, 1, len(secretValues))
		require.Equal(t, secret, secretValues[pr_renderers.ConnectionStringValue])
	})
}

func Test_FailedDeploymentProcessor_AllMethodsReturnError(t *testing.T) {
	sentinel := errors.New("target cluster unavailable")
	p := NewFailedDeploymentProcessor(sentinel)
	ctx := t.Context()

	_, err := p.Render(ctx, resources.ID{}, nil)
	require.ErrorIs(t, err, sentinel)

	_, err = p.Deploy(ctx, resources.ID{}, renderers.RendererOutput{})
	require.ErrorIs(t, err, sentinel)

	err = p.Delete(ctx, resources.ID{}, nil)
	require.ErrorIs(t, err, sentinel)

	_, err = p.FetchSecrets(ctx, ResourceData{})
	require.ErrorIs(t, err, sentinel)
}

func Test_getResourceDataByID_RecordBound(t *testing.T) {
	depID := resources.MustParse("/planes/radius/local/resourceGroups/g/providers/Applications.Core/volumes/v")
	caller, err := testutil.NewRecordingCaller(t.Context(), map[string]any{depID.String(): map[string]any{"id": depID.String(), "properties": map[string]any{}}})
	require.NoError(t, err)
	// The direct store has no expectations: any call fails the test.
	direct := database.NewMockClient(gomock.NewController(t))
	resolver := &dataaccess.Resolver{Mode: authz.ModeEnforce, Client: caller, Direct: direct}
	dp := NewDeploymentProcessor(model.ApplicationModel{}, resolver, nil, nil, nil, authz.Options{}).(*deploymentProcessor)

	t.Run("no held operation is denied", func(t *testing.T) {
		_, err := dp.getResourceDataByID(t.Context(), depID)
		var denied *authz.DeniedError
		require.ErrorAs(t, err, &denied)
		require.Empty(t, caller.Reads)
	})

	t.Run("held operation reads through data access", func(t *testing.T) {
		op := testutil.HeldOperation(depID.String(), "PUT")
		_, err := dp.getResourceDataByID(dataaccess.WithOperation(t.Context(), op), depID)
		require.NoError(t, err)
		require.Len(t, caller.Reads, 1)
		require.Equal(t, depID.String(), caller.Reads[0].Target)
		require.Equal(t, &op, caller.Reads[0].Parent)
	})
}

// remoteNotFoundCaller reports a missing resource the way UCP data access does.
type remoteNotFoundCaller struct{ *testutil.RecordingCaller }

func (c remoteNotFoundCaller) Get(ctx context.Context, request dataaccess.Read) (*dataaccess.Object, error) {
	obj, err := c.RecordingCaller.Get(ctx, request)
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil, &dataaccess.RemoteError{Status: http.StatusNotFound, Details: v1.ErrorDetails{Code: v1.CodeNotFound, Message: "Resource not found"}}
	}
	return obj, err
}

func Test_RecordBoundMissingDependencyIsInvalidRequest(t *testing.T) {
	scope := "/planes/radius/local/resourceGroups/g/providers/Applications.Core/"
	depID, appID, envID := scope+"volumes/v", scope+"applications/a", scope+"environments/e"
	for _, tc := range []struct {
		name    string
		seed    map[string]any
		missing string
	}{
		{name: "dependency", seed: map[string]any{}, missing: depID},
		{name: "application", seed: map[string]any{depID: map[string]any{"id": depID, "properties": map[string]any{"application": appID}}}, missing: appID},
		{name: "environment", seed: map[string]any{
			depID: map[string]any{"id": depID, "properties": map[string]any{"application": appID}},
			appID: map[string]any{"id": appID, "properties": map[string]any{"environment": envID}},
		}, missing: envID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recording, err := testutil.NewRecordingCaller(t.Context(), tc.seed)
			require.NoError(t, err)
			resolver := &dataaccess.Resolver{Mode: authz.ModeEnforce, Client: remoteNotFoundCaller{recording}, Direct: database.NewMockClient(gomock.NewController(t))}
			dp := NewDeploymentProcessor(model.ApplicationModel{}, resolver, nil, nil, nil, authz.Options{}).(*deploymentProcessor)
			ctx := dataaccess.WithOperation(t.Context(), testutil.HeldOperation(depID, "PUT"))
			_, _, err = dp.getApplicationAndEnvironmentForResourceID(ctx, resources.MustParse(depID))
			var client *v1.ErrClientRP
			require.ErrorAs(t, err, &client)
			require.Equal(t, v1.CodeInvalid, client.Code)
			require.Contains(t, client.Message, tc.missing)
		})
	}
}
