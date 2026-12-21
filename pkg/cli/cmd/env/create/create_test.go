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

package create

import (
	"context"
	"errors"
	"net/http"
	"testing"

	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"go.uber.org/mock/gomock"

	"github.com/radius-project/radius/pkg/cli/clients"
	"github.com/radius-project/radius/pkg/cli/connections"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cli/recipepack"
	"github.com/radius-project/radius/pkg/cli/test_client_factory"
	"github.com/radius-project/radius/pkg/cli/workspaces"
	"github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	corerpfake "github.com/radius-project/radius/pkg/corerp/api/v20250801preview/fake"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/test/radcli"
	"github.com/stretchr/testify/require"
)

func Test_CommandValidation(t *testing.T) {
	radcli.SharedCommandValidation(t, NewCommand)
}

func Test_Validate(t *testing.T) {
	configWithWorkspace := radcli.LoadConfigWithWorkspace(t)

	testcases := []radcli.ValidateInput{
		{
			Name:          "Valid create command",
			Input:         []string{"testingenv"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "test-resource-group")
			},
			ValidateCallback: func(t *testing.T, runner framework.Runner) {
				r := runner.(*Runner)
				require.Equal(t, "testingenv", r.EnvironmentName)
				require.Equal(t, "test-resource-group", r.ResourceGroupName)
			},
		},
		{
			Name:          "Create command with explicit resource group",
			Input:         []string{"testingenv", "-g", "explicit-group"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "explicit-group")
			},
			ValidateCallback: func(t *testing.T, runner framework.Runner) {
				r := runner.(*Runner)
				require.Equal(t, "explicit-group", r.ResourceGroupName)
				require.Equal(t, "/planes/radius/local/resourceGroups/explicit-group", r.Workspace.Scope)
			},
		},
		{
			Name:          "Create command with invalid resource group",
			Input:         []string{"testingenv", "-g", "missing-group"},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupNotFound(mocks.ApplicationManagementClient, "missing-group")
			},
		},
		{
			Name:          "Create command with resource group lookup error",
			Input:         []string{"testingenv"},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupError(mocks.ApplicationManagementClient, "test-resource-group", errors.New("lookup failed"))
			},
		},
		{
			Name:          "Create command with fallback workspace",
			Input:         []string{"testingenv", "--group", "test-resource-group"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				Config: radcli.LoadEmptyConfig(t),
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "test-resource-group")
			},
		},
		{
			Name:          "Create command with fallback workspace - requires resource group",
			Input:         []string{"testingenv"},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				Config: radcli.LoadEmptyConfig(t),
			},
		},
		{
			Name:          "Create command with invalid environment",
			Input:         []string{"testingenv", "-e", "testingenv"},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
		},
		{
			Name:          "Create command with invalid workspace",
			Input:         []string{"testingenv", "-w", "invalidworkspace"},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
		},
		{
			Name:          "Create command with extra positional arg",
			Input:         []string{"a", "b"},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
		},
		{
			Name:          "Create command with --kubernetes-namespace flag",
			Input:         []string{"testingenv", "--kubernetes-namespace", "mynamespace"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "test-resource-group")
			},
			ValidateCallback: func(t *testing.T, runner framework.Runner) {
				r := runner.(*Runner)
				require.NotNil(t, r.providers)
				require.NotNil(t, r.providers.Kubernetes)
				require.NotNil(t, r.providers.Kubernetes.Namespace)
				require.Equal(t, "mynamespace", *r.providers.Kubernetes.Namespace)
			},
		},
		{
			Name:          "Create command with --namespace flag (legacy alias)",
			Input:         []string{"testingenv", "--namespace", "mynamespace"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "test-resource-group")
			},
			ValidateCallback: func(t *testing.T, runner framework.Runner) {
				r := runner.(*Runner)
				require.NotNil(t, r.providers)
				require.NotNil(t, r.providers.Kubernetes)
				require.NotNil(t, r.providers.Kubernetes.Namespace)
				require.Equal(t, "mynamespace", *r.providers.Kubernetes.Namespace)
			},
		},
		{
			Name:          "Create command with invalid Kubernetes namespace",
			Input:         []string{"testingenv", "--kubernetes-namespace", "BadNamespace"},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "test-resource-group")
			},
		},
		{
			Name:          "Create command with Azure provider flags",
			Input:         []string{"testingenv", "--azure-subscription-id", "00000000-0000-0000-0000-000000000000", "--azure-resource-group", "testResourceGroup"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "test-resource-group")
			},
			ValidateCallback: func(t *testing.T, runner framework.Runner) {
				r := runner.(*Runner)
				require.NotNil(t, r.providers)
				require.NotNil(t, r.providers.Azure)
				require.NotNil(t, r.providers.Azure.SubscriptionID)
				require.NotNil(t, r.providers.Azure.ResourceGroupName)
				require.Equal(t, "00000000-0000-0000-0000-000000000000", *r.providers.Azure.SubscriptionID)
				require.Equal(t, "testResourceGroup", *r.providers.Azure.ResourceGroupName)
			},
		},
		{
			Name:          "Create command with invalid Azure subscription ID",
			Input:         []string{"testingenv", "--azure-subscription-id", "not-a-guid", "--azure-resource-group", "testResourceGroup"},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "test-resource-group")
			},
		},
		{
			Name:          "Create command with AWS provider flags",
			Input:         []string{"testingenv", "--aws-region", "us-west-2", "--aws-account-id", "testAWSAccount"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "test-resource-group")
			},
			ValidateCallback: func(t *testing.T, runner framework.Runner) {
				r := runner.(*Runner)
				require.NotNil(t, r.providers)
				require.NotNil(t, r.providers.Aws)
				require.NotNil(t, r.providers.Aws.Region)
				require.NotNil(t, r.providers.Aws.AccountID)
				require.Equal(t, "us-west-2", *r.providers.Aws.Region)
				require.Equal(t, "testAWSAccount", *r.providers.Aws.AccountID)
			},
		},
		{
			Name:          "Create command with GCP provider flags does not default the Kubernetes namespace",
			Input:         []string{"testingenv", "--gcp-project", "my-project", "--gcp-region", "us-central1", "--gcp-project-number", "123456789012"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "test-resource-group")
			},
			ValidateCallback: func(t *testing.T, runner framework.Runner) {
				r := runner.(*Runner)
				require.Equal(t, &v20250801preview.ProvidersGcp{
					ProjectID:     to.Ptr("my-project"),
					ProjectNumber: to.Ptr("123456789012"),
					Region:        to.Ptr("us-central1"),
				}, r.providers.Gcp)
				require.Nil(t, r.providers.Kubernetes, "should not default Kubernetes namespace when GCP provider is configured")
			},
		},
		{
			Name:          "Create command with only --gcp-project-number",
			Input:         []string{"testingenv", "--gcp-project-number", "123456789012"},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "test-resource-group")
			},
		},
		{
			Name:          "Create command without --kubernetes-namespace defaults to \"default\"",
			Input:         []string{"testingenv"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "test-resource-group")
			},
			ValidateCallback: func(t *testing.T, runner framework.Runner) {
				r := runner.(*Runner)
				require.NotNil(t, r.providers)
				require.NotNil(t, r.providers.Kubernetes)
				require.NotNil(t, r.providers.Kubernetes.Namespace)
				require.Equal(t, "default", *r.providers.Kubernetes.Namespace)
			},
		},
		{
			Name:          "Create command with Azure provider does not default the Kubernetes namespace",
			Input:         []string{"testingenv", "--azure-subscription-id", "00000000-0000-0000-0000-000000000000", "--azure-resource-group", "testResourceGroup"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "test-resource-group")
			},
			ValidateCallback: func(t *testing.T, runner framework.Runner) {
				r := runner.(*Runner)
				require.NotNil(t, r.providers)
				require.NotNil(t, r.providers.Azure)
				require.Nil(t, r.providers.Kubernetes, "should not default Kubernetes namespace when Azure provider is configured")
			},
		},
		{
			Name:          "Create command with AWS provider does not default the Kubernetes namespace",
			Input:         []string{"testingenv", "--aws-region", "us-west-2", "--aws-account-id", "testAWSAccount"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "test-resource-group")
			},
			ValidateCallback: func(t *testing.T, runner framework.Runner) {
				r := runner.(*Runner)
				require.NotNil(t, r.providers)
				require.NotNil(t, r.providers.Aws)
				require.Nil(t, r.providers.Kubernetes, "should not default Kubernetes namespace when AWS provider is configured")
			},
		},
		{
			Name:          "Create command with --recipe-packs flag",
			Input:         []string{"testingenv", "--recipe-packs", "pack1, pack2 ,pack1"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "test-resource-group")
			},
			ValidateCallback: func(t *testing.T, runner framework.Runner) {
				r := runner.(*Runner)
				// Values are trimmed and de-duplicated, preserving first-seen order.
				require.Equal(t, []string{"pack1", "pack2"}, r.recipePacks)
			},
		},
		{
			Name:          "Create command with empty --recipe-packs value",
			Input:         []string{"testingenv", "--recipe-packs", " , "},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "test-resource-group")
			},
		},
		{
			Name:          "Create command with --recipe-pack-group flag",
			Input:         []string{"testingenv", "--recipe-packs", "pack1", "--recipe-pack-group", "other-group"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "test-resource-group")
			},
			ValidateCallback: func(t *testing.T, runner framework.Runner) {
				r := runner.(*Runner)
				require.Equal(t, "other-group", r.recipePackGroup)
			},
		},
		{
			Name:          "Create command with --recipe-pack-group flag but no --recipe-packs",
			Input:         []string{"testingenv", "--recipe-pack-group", "other-group"},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "test-resource-group")
			},
		},
		{
			Name:          "Create command with invalid --recipe-pack-group value",
			Input:         []string{"testingenv", "--recipe-packs", "pack1", "--recipe-pack-group", "invalid group name!"},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				Config: configWithWorkspace,
			},
			ConfigureMocks: func(mocks radcli.ValidateMocks) {
				expectResourceGroupSuccess(mocks.ApplicationManagementClient, "test-resource-group")
			},
		},
	}
	radcli.SharedValidateValidation(t, NewCommand, testcases)
}

func Test_Run(t *testing.T) {
	workspace := &workspaces.Workspace{
		Name:  "test-workspace",
		Scope: "/planes/radius/local/resourceGroups/test-resource-group",
		Connection: map[string]any{
			"kind":    "kubernetes",
			"context": "kind-kind",
		},
	}

	t.Run("creates environment with default recipe pack", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockAppClient := clients.NewMockApplicationsManagementClient(ctrl)
		mockAppClient.EXPECT().
			CreateOrUpdateResourceGroup(gomock.Any(), "local", "default", gomock.Any()).
			Return(nil).
			Times(1)

		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			test_client_factory.WithEnvironmentServer404OnGet,
			nil,
		)
		require.NoError(t, err)

		// Default recipe pack is created in the default scope.
		defaultScopeFactory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			recipepack.DefaultResourceGroupScope,
			nil,
			nil,
		)
		require.NoError(t, err)

		outputSink := &output.MockOutput{}
		runner := &Runner{
			RadiusCoreClientFactory:   factory,
			DefaultScopeClientFactory: defaultScopeFactory,
			ConnectionFactory:         &connections.MockFactory{ApplicationsManagementClient: mockAppClient},
			Output:                    outputSink,
			Workspace:                 workspace,
			EnvironmentName:           "testenv",
			ResourceGroupName:         "test-resource-group",
		}

		expectedOutput := []any{
			output.LogOutput{
				Format: "Radius.Core/environments/%s created",
				Params: []any{
					"testenv",
				},
			},
		}

		err = runner.Run(t.Context())
		require.NoError(t, err)

		require.Equal(t, expectedOutput, outputSink.Writes)
	})

	t.Run("creates default recipe pack when not found", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockAppClient := clients.NewMockApplicationsManagementClient(ctrl)
		mockAppClient.EXPECT().
			CreateOrUpdateResourceGroup(gomock.Any(), "local", "default", gomock.Any()).
			Return(nil).
			Times(1)

		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			test_client_factory.WithEnvironmentServer404OnGet,
			nil,
		)
		require.NoError(t, err)

		// Default scope factory returns 404 on GET, succeeds on CreateOrUpdate.
		defaultScopeFactory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			recipepack.DefaultResourceGroupScope,
			nil,
			test_client_factory.WithRecipePackServer404OnGet,
		)
		require.NoError(t, err)

		outputSink := &output.MockOutput{}
		runner := &Runner{
			RadiusCoreClientFactory:   factory,
			DefaultScopeClientFactory: defaultScopeFactory,
			ConnectionFactory:         &connections.MockFactory{ApplicationsManagementClient: mockAppClient},
			Output:                    outputSink,
			Workspace:                 workspace,
			EnvironmentName:           "testenv",
			ResourceGroupName:         "test-resource-group",
		}

		err = runner.Run(t.Context())
		require.NoError(t, err)
	})

	t.Run("returns error when default recipe pack GET fails with non-404", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockAppClient := clients.NewMockApplicationsManagementClient(ctrl)
		mockAppClient.EXPECT().
			CreateOrUpdateResourceGroup(gomock.Any(), "local", "default", gomock.Any()).
			Return(nil).
			Times(1)

		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			test_client_factory.WithEnvironmentServer404OnGet,
			nil,
		)
		require.NoError(t, err)

		// Default scope factory returns 500 on GET.
		defaultScopeFactory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			recipepack.DefaultResourceGroupScope,
			nil,
			test_client_factory.WithRecipePackServerInternalError,
		)
		require.NoError(t, err)

		outputSink := &output.MockOutput{}
		runner := &Runner{
			RadiusCoreClientFactory:   factory,
			DefaultScopeClientFactory: defaultScopeFactory,
			ConnectionFactory:         &connections.MockFactory{ApplicationsManagementClient: mockAppClient},
			Output:                    outputSink,
			Workspace:                 workspace,
			EnvironmentName:           "testenv",
			ResourceGroupName:         "test-resource-group",
		}

		err = runner.Run(t.Context())
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to get default recipe pack from default scope")
	})

	// Without this defaulting, recipes that deploy Kubernetes resources fail with
	// "Namespace parameter required." when the environment is created without one.
	t.Run("sends default Kubernetes namespace on the created environment", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockAppClient := clients.NewMockApplicationsManagementClient(ctrl)
		mockAppClient.EXPECT().
			CreateOrUpdateResourceGroup(gomock.Any(), "local", "default", gomock.Any()).
			Return(nil).
			Times(1)

		// Capture the resource sent on CreateOrUpdate so we can assert the namespace.
		var capturedResource v20250801preview.EnvironmentResource
		capturingServer := func() corerpfake.EnvironmentsServer {
			return corerpfake.EnvironmentsServer{
				Get: func(
					ctx context.Context,
					rootScope string,
					environmentName string,
					options *v20250801preview.EnvironmentsClientGetOptions,
				) (resp azfake.Responder[v20250801preview.EnvironmentsClientGetResponse], errResp azfake.ErrorResponder) {
					errResp.SetResponseError(http.StatusNotFound, "Not Found")
					return
				},
				CreateOrUpdate: func(
					ctx context.Context,
					rootScope string,
					environmentName string,
					resource v20250801preview.EnvironmentResource,
					options *v20250801preview.EnvironmentsClientCreateOrUpdateOptions,
				) (resp azfake.Responder[v20250801preview.EnvironmentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
					capturedResource = resource
					result := v20250801preview.EnvironmentsClientCreateOrUpdateResponse{
						EnvironmentResource: resource,
					}
					resp.SetResponse(http.StatusOK, result, nil)
					return
				},
			}
		}

		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			capturingServer,
			nil,
		)
		require.NoError(t, err)

		defaultScopeFactory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			recipepack.DefaultResourceGroupScope,
			nil,
			nil,
		)
		require.NoError(t, err)

		// Validate() would normally populate r.providers; mimic that here for the
		// no-flag case by passing the default namespace explicitly.
		runner := &Runner{
			RadiusCoreClientFactory:   factory,
			DefaultScopeClientFactory: defaultScopeFactory,
			ConnectionFactory:         &connections.MockFactory{ApplicationsManagementClient: mockAppClient},
			Output:                    &output.MockOutput{},
			Workspace:                 workspace,
			EnvironmentName:           "testenv",
			ResourceGroupName:         "test-resource-group",
			providers: &v20250801preview.Providers{
				Kubernetes: &v20250801preview.ProvidersKubernetes{
					Namespace: to.Ptr("default"),
				},
			},
		}

		err = runner.Run(t.Context())
		require.NoError(t, err)

		require.NotNil(t, capturedResource.Properties)
		require.NotNil(t, capturedResource.Properties.Providers)
		require.NotNil(t, capturedResource.Properties.Providers.Kubernetes)
		require.NotNil(t, capturedResource.Properties.Providers.Kubernetes.Namespace)
		require.Equal(t, "default", *capturedResource.Properties.Providers.Kubernetes.Namespace)
	})

	t.Run("creates environment with specified recipe packs", func(t *testing.T) {
		var capturedEnv v20250801preview.EnvironmentResource
		var referencedByUpdates [][]*string

		capturingEnvServer := func() corerpfake.EnvironmentsServer {
			return corerpfake.EnvironmentsServer{
				CreateOrUpdate: func(
					ctx context.Context,
					rootScope string,
					environmentName string,
					resource v20250801preview.EnvironmentResource,
					options *v20250801preview.EnvironmentsClientCreateOrUpdateOptions,
				) (resp azfake.Responder[v20250801preview.EnvironmentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
					capturedEnv = resource
					resp.SetResponse(http.StatusOK, v20250801preview.EnvironmentsClientCreateOrUpdateResponse{EnvironmentResource: resource}, nil)
					return
				},
			}
		}

		// Recipe pack server that succeeds on Get (validation) and records the
		// referencedBy list sent on CreateOrUpdate (referencedBy sync).
		capturingPackServer := func() corerpfake.RecipePacksServer {
			return corerpfake.RecipePacksServer{
				Get: test_client_factory.WithRecipePackServerNoError().Get,
				CreateOrUpdate: func(
					ctx context.Context,
					rootScope string,
					recipePackName string,
					resource v20250801preview.RecipePackResource,
					options *v20250801preview.RecipePacksClientCreateOrUpdateOptions,
				) (resp azfake.Responder[v20250801preview.RecipePacksClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
					referencedByUpdates = append(referencedByUpdates, resource.Properties.ReferencedBy)
					resp.SetResponse(http.StatusOK, v20250801preview.RecipePacksClientCreateOrUpdateResponse{RecipePackResource: resource}, nil)
					return
				},
			}
		}

		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			capturingEnvServer,
			capturingPackServer,
		)
		require.NoError(t, err)

		outputSink := &output.MockOutput{}
		runner := &Runner{
			RadiusCoreClientFactory: factory,
			Output:                  outputSink,
			Workspace:               workspace,
			EnvironmentName:         "testenv",
			ResourceGroupName:       "test-resource-group",
			recipePacks:             []string{"pack1", "pack2"},
		}

		err = runner.Run(t.Context())
		require.NoError(t, err)

		// The specified packs replace the default and are resolved to full IDs.
		require.Len(t, capturedEnv.Properties.RecipePacks, 2)
		packIDs := []string{*capturedEnv.Properties.RecipePacks[0], *capturedEnv.Properties.RecipePacks[1]}
		require.Contains(t, packIDs[0], "Radius.Core/recipePacks/pack1")
		require.Contains(t, packIDs[1], "Radius.Core/recipePacks/pack2")

		// Each specified pack has the environment added to its referencedBy list.
		require.Len(t, referencedByUpdates, 2)
		for _, refs := range referencedByUpdates {
			require.Len(t, refs, 1)
			require.Contains(t, *refs[0], "Radius.Core/environments/testenv")
		}
	})

	t.Run("resolves recipe pack specified as a full resource ID", func(t *testing.T) {
		var capturedEnv v20250801preview.EnvironmentResource
		var referencedByUpdate []*string
		fullPackID := "/planes/radius/local/resourceGroups/other-group/providers/Radius.Core/recipePacks/mypack"

		capturingEnvServer := func() corerpfake.EnvironmentsServer {
			return corerpfake.EnvironmentsServer{
				CreateOrUpdate: func(
					ctx context.Context,
					rootScope string,
					environmentName string,
					resource v20250801preview.EnvironmentResource,
					options *v20250801preview.EnvironmentsClientCreateOrUpdateOptions,
				) (resp azfake.Responder[v20250801preview.EnvironmentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
					capturedEnv = resource
					resp.SetResponse(http.StatusOK, v20250801preview.EnvironmentsClientCreateOrUpdateResponse{EnvironmentResource: resource}, nil)
					return
				},
			}
		}

		// Capture the referencedBy sync so we assert it targets the pack's own
		// scope (other-group), not the environment's workspace scope.
		capturingPackServer := func() corerpfake.RecipePacksServer {
			return corerpfake.RecipePacksServer{
				Get: test_client_factory.WithRecipePackServerNoError().Get,
				CreateOrUpdate: func(
					ctx context.Context,
					rootScope string,
					recipePackName string,
					resource v20250801preview.RecipePackResource,
					options *v20250801preview.RecipePacksClientCreateOrUpdateOptions,
				) (resp azfake.Responder[v20250801preview.RecipePacksClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
					referencedByUpdate = resource.Properties.ReferencedBy
					resp.SetResponse(http.StatusOK, v20250801preview.RecipePacksClientCreateOrUpdateResponse{RecipePackResource: resource}, nil)
					return
				},
			}
		}

		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			capturingEnvServer,
			capturingPackServer,
		)
		require.NoError(t, err)

		runner := &Runner{
			RadiusCoreClientFactory: factory,
			Output:                  &output.MockOutput{},
			Workspace:               workspace,
			EnvironmentName:         "testenv",
			ResourceGroupName:       "test-resource-group",
			recipePacks:             []string{fullPackID},
		}

		err = runner.Run(t.Context())
		require.NoError(t, err)

		require.Len(t, capturedEnv.Properties.RecipePacks, 1)
		require.Equal(t, fullPackID, *capturedEnv.Properties.RecipePacks[0])

		// The environment is added to the referencedBy list of the pack in its own scope.
		require.Len(t, referencedByUpdate, 1)
		require.Contains(t, *referencedByUpdate[0], "Radius.Core/environments/testenv")
	})

	t.Run("resolves a bare recipe pack name against recipePackGroup", func(t *testing.T) {
		var capturedEnv v20250801preview.EnvironmentResource

		capturingEnvServer := func() corerpfake.EnvironmentsServer {
			return corerpfake.EnvironmentsServer{
				CreateOrUpdate: func(
					ctx context.Context,
					rootScope string,
					environmentName string,
					resource v20250801preview.EnvironmentResource,
					options *v20250801preview.EnvironmentsClientCreateOrUpdateOptions,
				) (resp azfake.Responder[v20250801preview.EnvironmentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
					capturedEnv = resource
					resp.SetResponse(http.StatusOK, v20250801preview.EnvironmentsClientCreateOrUpdateResponse{EnvironmentResource: resource}, nil)
					return
				},
			}
		}

		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			capturingEnvServer,
			test_client_factory.WithRecipePackServerNoError,
		)
		require.NoError(t, err)

		runner := &Runner{
			RadiusCoreClientFactory: factory,
			Output:                  &output.MockOutput{},
			Workspace:               workspace,
			EnvironmentName:         "testenv",
			ResourceGroupName:       "test-resource-group",
			recipePacks:             []string{"mypack"},
			recipePackGroup:         "other-group",
		}

		err = runner.Run(t.Context())
		require.NoError(t, err)

		// The bare name is resolved against recipePackGroup, not the workspace's own resource group.
		require.Len(t, capturedEnv.Properties.RecipePacks, 1)
		require.Equal(t, "/planes/radius/local/resourceGroups/other-group/providers/Radius.Core/recipePacks/mypack", *capturedEnv.Properties.RecipePacks[0])
	})

	t.Run("returns error when specified recipe pack does not exist", func(t *testing.T) {
		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			nil,
			test_client_factory.WithRecipePackServer404OnGet,
		)
		require.NoError(t, err)

		runner := &Runner{
			RadiusCoreClientFactory: factory,
			Output:                  &output.MockOutput{},
			Workspace:               workspace,
			EnvironmentName:         "testenv",
			ResourceGroupName:       "test-resource-group",
			recipePacks:             []string{"missing-pack"},
		}

		err = runner.Run(t.Context())
		require.Error(t, err)
		require.Equal(t,
			`Recipe pack "missing-pack" does not exist in resource group "test-resource-group". To reference a recipe pack in another resource group, pass its full resource ID, for example: /planes/radius/local/resourceGroups/test-resource-group/providers/Radius.Core/recipePacks/missing-pack`,
			err.Error())
	})

	t.Run("returns error without cross-group hint when a full resource ID does not exist", func(t *testing.T) {
		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			nil,
			test_client_factory.WithRecipePackServer404OnGet,
		)
		require.NoError(t, err)

		packID := "/planes/radius/local/resourceGroups/other-group/providers/Radius.Core/recipePacks/missing-pack"
		runner := &Runner{
			RadiusCoreClientFactory: factory,
			Output:                  &output.MockOutput{},
			Workspace:               workspace,
			EnvironmentName:         "testenv",
			ResourceGroupName:       "test-resource-group",
			recipePacks:             []string{packID},
		}

		err = runner.Run(t.Context())
		require.Error(t, err)
		require.Equal(t,
			`Recipe pack "`+packID+`" does not exist. Please provide a valid recipe pack to set on the environment.`,
			err.Error())
	})

	t.Run("surfaces non-404 errors when validating a recipe pack", func(t *testing.T) {
		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			nil,
			test_client_factory.WithRecipePackServerInternalError,
		)
		require.NoError(t, err)

		runner := &Runner{
			RadiusCoreClientFactory: factory,
			Output:                  &output.MockOutput{},
			Workspace:               workspace,
			EnvironmentName:         "testenv",
			ResourceGroupName:       "test-resource-group",
			recipePacks:             []string{"some-pack"},
		}

		err = runner.Run(t.Context())
		require.Error(t, err)
		// A server-side failure must not be reported as "does not exist".
		require.NotContains(t, err.Error(), "does not exist")
	})
}

func expectResourceGroupSuccess(client *clients.MockApplicationsManagementClient, name string) {
	resource := radcli.CreateResourceGroup(name)
	client.EXPECT().
		GetResourceGroup(gomock.Any(), "local", name).
		Return(resource, nil).
		Times(1)
}

func expectResourceGroupNotFound(client *clients.MockApplicationsManagementClient, name string) {
	client.EXPECT().
		GetResourceGroup(gomock.Any(), "local", name).
		Return(v20231001preview.ResourceGroupResource{}, radcli.Create404Error()).
		Times(1)
}

func expectResourceGroupError(client *clients.MockApplicationsManagementClient, name string, err error) {
	client.EXPECT().
		GetResourceGroup(gomock.Any(), "local", name).
		Return(v20231001preview.ResourceGroupResource{}, err).
		Times(1)
}

func Test_FlagGroups(t *testing.T) {
	t.Run("--namespace and --kubernetes-namespace are mutually exclusive", func(t *testing.T) {
		cmd, _ := NewCommand(&framework.Impl{})
		require.NoError(t, cmd.ParseFlags([]string{"--namespace", "ns1", "--kubernetes-namespace", "ns2"}))
		require.Error(t, cmd.ValidateFlagGroups())
	})

	t.Run("--azure-subscription-id requires --azure-resource-group", func(t *testing.T) {
		cmd, _ := NewCommand(&framework.Impl{})
		require.NoError(t, cmd.ParseFlags([]string{"--azure-subscription-id", "00000000-0000-0000-0000-000000000000"}))
		require.Error(t, cmd.ValidateFlagGroups())
	})

	t.Run("--aws-region requires --aws-account-id", func(t *testing.T) {
		cmd, _ := NewCommand(&framework.Impl{})
		require.NoError(t, cmd.ParseFlags([]string{"--aws-region", "us-west-2"}))
		require.Error(t, cmd.ValidateFlagGroups())
	})

	t.Run("--gcp-project requires --gcp-region", func(t *testing.T) {
		cmd, _ := NewCommand(&framework.Impl{})
		require.NoError(t, cmd.ParseFlags([]string{"--gcp-project", "my-project"}))
		require.Error(t, cmd.ValidateFlagGroups())
	})
}
