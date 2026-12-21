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

package update

import (
	"context"
	"net/http"
	"strings"
	"testing"

	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/cmd/commonflags"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cli/test_client_factory"
	"github.com/radius-project/radius/pkg/cli/workspaces"
	"github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	"github.com/radius-project/radius/pkg/corerp/api/v20250801preview/fake"
	corerpfake "github.com/radius-project/radius/pkg/corerp/api/v20250801preview/fake"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/test/radcli"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func Test_CommandValidation(t *testing.T) {
	radcli.SharedCommandValidation(t, NewCommand)
}

// Test_NamespaceFlagsMutuallyExclusive verifies that the deprecated --namespace alias cannot be
// combined with --kubernetes-namespace or --clear-kubernetes. Cobra enforces flag groups only
// during Execute, so this is checked directly rather than through radcli.SharedValidateValidation.
// Test_GCPFlagGroups verifies the GCP flag groups, which Cobra enforces only during Execute.
func Test_GCPFlagGroups(t *testing.T) {
	testcases := []struct {
		args []string
		err  string
	}{
		{args: []string{"default", "--gcp-project", "p"}, err: "must all be set"},
		{args: []string{"default", "--gcp-region", "r"}, err: "must all be set"},
		{args: []string{"default", "--gcp-project", "p", "--gcp-region", "r", "--clear-gcp"}, err: "were all set"},
		{args: []string{"default", "--gcp-project-number", "1", "--clear-gcp"}, err: "were all set"},
	}
	for _, tc := range testcases {
		t.Run(strings.Join(tc.args[1:], " "), func(t *testing.T) {
			cmd, _ := NewCommand(&framework.Impl{})
			require.NoError(t, cmd.ParseFlags(tc.args))
			require.ErrorContains(t, cmd.ValidateFlagGroups(), tc.err)
		})
	}
}

func Test_mergeGCPProvider(t *testing.T) {
	existing := &v20250801preview.ProvidersGcp{
		ProjectID:     to.Ptr("my-project"),
		ProjectNumber: to.Ptr("123"),
		Region:        to.Ptr("us-central1"),
	}

	testcases := []struct {
		name     string
		current  *v20250801preview.ProvidersGcp
		flags    commonflags.GCPFlags
		expected *v20250801preview.ProvidersGcp
		err      string
	}{
		{
			name:     "add provider",
			flags:    commonflags.GCPFlags{ProjectID: to.Ptr("p"), Region: to.Ptr("r")},
			expected: &v20250801preview.ProvidersGcp{ProjectID: to.Ptr("p"), Region: to.Ptr("r")},
		},
		{
			name:  "add provider with only the project number",
			flags: commonflags.GCPFlags{ProjectNumber: to.Ptr("1")},
			err:   "--gcp-project and --gcp-region are required",
		},
		{
			name:  "project without region",
			flags: commonflags.GCPFlags{ProjectID: to.Ptr("p")},
			err:   "must be set together",
		},
		{
			name:     "set the project number on an existing provider",
			current:  existing,
			flags:    commonflags.GCPFlags{ProjectNumber: to.Ptr("456")},
			expected: &v20250801preview.ProvidersGcp{ProjectID: to.Ptr("my-project"), ProjectNumber: to.Ptr("456"), Region: to.Ptr("us-central1")},
		},
		{
			name:     "remove the project number",
			current:  existing,
			flags:    commonflags.GCPFlags{ProjectNumber: to.Ptr("")},
			expected: &v20250801preview.ProvidersGcp{ProjectID: to.Ptr("my-project"), Region: to.Ptr("us-central1")},
		},
		{
			name:     "change the region keeps the project number",
			current:  existing,
			flags:    commonflags.GCPFlags{ProjectID: to.Ptr("my-project"), Region: to.Ptr("europe-west1")},
			expected: &v20250801preview.ProvidersGcp{ProjectID: to.Ptr("my-project"), ProjectNumber: to.Ptr("123"), Region: to.Ptr("europe-west1")},
		},
		{
			name:     "change the project drops the project number",
			current:  existing,
			flags:    commonflags.GCPFlags{ProjectID: to.Ptr("other-project"), Region: to.Ptr("us-central1")},
			expected: &v20250801preview.ProvidersGcp{ProjectID: to.Ptr("other-project"), Region: to.Ptr("us-central1")},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			actual, err := mergeGCPProvider(tc.current, tc.flags)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.expected, actual)
		})
	}

	require.Equal(t, to.Ptr("123"), existing.ProjectNumber, "the current provider must not be modified")
}

func Test_NamespaceFlagsMutuallyExclusive(t *testing.T) {
	testcases := [][]string{
		{"default", "--namespace", "a", "--kubernetes-namespace", "b"},
		{"default", "--namespace", "a", "--clear-kubernetes"},
	}
	for _, args := range testcases {
		t.Run(strings.Join(args[1:], " "), func(t *testing.T) {
			cmd, _ := NewCommand(&framework.Impl{})
			require.NoError(t, cmd.ParseFlags(args))
			require.ErrorContains(t, cmd.ValidateFlagGroups(), "were all set")
		})
	}
}

func Test_Validate(t *testing.T) {
	configWithWorkspace := radcli.LoadConfigWithWorkspace(t)

	testcases := []radcli.ValidateInput{
		{
			Name:          "Update Env Command without any flags",
			Input:         []string{"default"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				ConfigFilePath: "",
				Config:         configWithWorkspace,
			},
		},
		{
			Name:          "Update Env Command without env arg",
			Input:         []string{},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				ConfigFilePath: "",
				Config:         configWithWorkspace,
			},
		},
		{
			Name:          "Update Env Command with invalid Azure subscriptionId arg",
			Input:         []string{"default", "--azure-subscription-id", "subscriptionName", "--azure-resource-group", "testResourceGroup"},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				ConfigFilePath: "",
				Config:         configWithWorkspace,
			},
		},
		{
			Name:          "Update Env Command with single provider set",
			Input:         []string{"default", "--azure-subscription-id", "00000000-0000-0000-0000-000000000000", "--azure-resource-group", "testResourceGroup"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				ConfigFilePath: "",
				Config:         configWithWorkspace,
			},
		},
		{
			Name: "Update Env Command with all providers set",
			Input: []string{"default", "--azure-subscription-id", "00000000-0000-0000-0000-000000000000", "--azure-resource-group", "testResourceGroup",
				"--aws-region", "us-west-2", "--aws-account-id", "testAWSAccount", "--kubernetes-namespace", "testNamespace",
			},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				ConfigFilePath: "",
				Config:         configWithWorkspace,
			},
		},
		{
			Name:          "Update Env Command with GCP provider set",
			Input:         []string{"default", "--gcp-project", "my-project", "--gcp-region", "us-central1", "--gcp-project-number", "123456789012"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				ConfigFilePath: "",
				Config:         configWithWorkspace,
			},
			ValidateCallback: func(t *testing.T, runner framework.Runner) {
				r := runner.(*Runner)
				require.Equal(t, commonflags.GCPFlags{
					ProjectID:     to.Ptr("my-project"),
					ProjectNumber: to.Ptr("123456789012"),
					Region:        to.Ptr("us-central1"),
				}, r.gcp)
			},
		},
		{
			Name:          "Update Env Command with --clear-gcp",
			Input:         []string{"default", "--clear-gcp"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				ConfigFilePath: "",
				Config:         configWithWorkspace,
			},
			ValidateCallback: func(t *testing.T, runner framework.Runner) {
				r := runner.(*Runner)
				require.True(t, r.clearEnvGcp)
				require.False(t, r.gcp.IsSet())
			},
		},
		{
			Name:          "Update Env Command with deprecated --namespace alias",
			Input:         []string{"default", "-n", "testNamespace"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				ConfigFilePath: "",
				Config:         configWithWorkspace,
			},
			ValidateCallback: func(t *testing.T, runner framework.Runner) {
				r := runner.(*Runner)
				require.Equal(t, "testNamespace", *r.providers.Kubernetes.Namespace)
			},
		},
		{
			Name:          "Update Env Command with --recipe-pack-group and --recipe-packs",
			Input:         []string{"default", "--recipe-packs", "pack1", "--recipe-pack-group", "other-group"},
			ExpectedValid: true,
			ConfigHolder: framework.ConfigHolder{
				ConfigFilePath: "",
				Config:         configWithWorkspace,
			},
			ValidateCallback: func(t *testing.T, runner framework.Runner) {
				r := runner.(*Runner)
				require.Equal(t, "other-group", r.recipePackGroup)
			},
		},
		{
			Name:          "Update Env Command with --recipe-pack-group but no --recipe-packs",
			Input:         []string{"default", "--recipe-pack-group", "other-group"},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				ConfigFilePath: "",
				Config:         configWithWorkspace,
			},
		},
		{
			Name:          "Update Env Command with empty --recipe-packs value",
			Input:         []string{"default", "--recipe-packs", " , "},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				ConfigFilePath: "",
				Config:         configWithWorkspace,
			},
		},
		{
			Name:          "Update Env Command with invalid --recipe-pack-group value",
			Input:         []string{"default", "--recipe-packs", "pack1", "--recipe-pack-group", "invalid group name!"},
			ExpectedValid: false,
			ConfigHolder: framework.ConfigHolder{
				ConfigFilePath: "",
				Config:         configWithWorkspace,
			},
		},
	}

	radcli.SharedValidateValidation(t, NewCommand, testcases)
}

func Test_ValidateRecipePackParsing(t *testing.T) {
	configWithWorkspace := radcli.LoadConfigWithWorkspace(t)
	workspace := &workspaces.Workspace{
		Name:  "test-workspace",
		Scope: "/planes/radius/local/resourceGroups/test-group",
	}

	testcases := []struct {
		name          string
		input         []string
		expectedPacks []string
	}{
		{
			name:          "single recipe pack",
			input:         []string{"test-env", "--recipe-packs", "pack1"},
			expectedPacks: []string{"pack1"},
		},
		{
			name:          "comma-separated recipe packs",
			input:         []string{"test-env", "--recipe-packs", "pack1,pack2"},
			expectedPacks: []string{"pack1", "pack2"},
		},
		{
			name:          "comma-separated with spaces",
			input:         []string{"test-env", "--recipe-packs", "pack1, pack2 , pack3"},
			expectedPacks: []string{"pack1", "pack2", "pack3"},
		},
		{
			name:          "mixed simple names and full resource IDs",
			input:         []string{"test-env", "--recipe-packs", "demorecipepack,/planes/radius/local/resourcegroups/kind-radius/providers/Radius.Core/recipePacks/kuberecipepack2"},
			expectedPacks: []string{"demorecipepack", "/planes/radius/local/resourcegroups/kind-radius/providers/Radius.Core/recipePacks/kuberecipepack2"},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			// Create command
			cmd := &cobra.Command{}
			// Validate uses cli.RequireWorkspace / RequireScope,
			// which expect these flags to be defined on the command.
			commonflags.AddWorkspaceFlag(cmd)
			commonflags.AddResourceGroupFlag(cmd)
			commonflags.AddEnvironmentNameFlag(cmd)
			cmd.Flags().Bool(commonflags.ClearEnvAzureFlag, false, "")
			cmd.Flags().Bool(commonflags.ClearEnvAWSFlag, false, "")
			cmd.Flags().Bool(commonflags.ClearEnvGCPFlag, false, "")
			cmd.Flags().Bool(commonflags.ClearEnvKubernetesFlag, false, "")
			cmd.Flags().StringSliceP("recipe-packs", "", []string{}, "Specify recipe packs to be added to the environment")
			cmd.Flags().StringP("recipe-pack-group", "", "", "Specify the resource group containing the recipe packs")

			// Parse flags
			err := cmd.Flags().Parse(tc.input)
			require.NoError(t, err)

			// Create and validate runner
			runner := &Runner{
				ConfigHolder: &framework.ConfigHolder{
					ConfigFilePath: "",
					Config:         configWithWorkspace,
				},
				Output:    &output.MockOutput{},
				Workspace: workspace,
			}

			err = runner.Validate(cmd, []string{"test-env"})
			require.NoError(t, err)

			require.Equal(t, tc.expectedPacks, runner.recipePacks, "recipe packs mismatch for test: %s", tc.name)
		})
	}
}

func Test_Run(t *testing.T) {
	workspace := &workspaces.Workspace{
		Name:  "test-workspace",
		Scope: "/planes/radius/local/resourceGroups/test-group",
	}

	// envServerWithID returns an environment that includes the full resource ID,
	// which is required for the referencedBy sync in env update.
	envServerWithID := func() corerpfake.EnvironmentsServer {
		return corerpfake.EnvironmentsServer{
			CreateOrUpdate: test_client_factory.WithEnvironmentServerNoError().CreateOrUpdate,
			Get: func(
				ctx context.Context,
				rootScope string,
				environmentName string,
				options *v20250801preview.EnvironmentsClientGetOptions,
			) (resp azfake.Responder[v20250801preview.EnvironmentsClientGetResponse], errResp azfake.ErrorResponder) {
				result := v20250801preview.EnvironmentsClientGetResponse{
					ID:   to.Ptr(workspace.Scope + "/providers/Radius.Core/environments/" + environmentName),
					Name: to.Ptr(environmentName),
					Properties: &v20250801preview.EnvironmentProperties{
						Providers: &v20250801preview.Providers{
							Azure: &v20250801preview.ProvidersAzure{
								SubscriptionID:    to.Ptr("test-subscription-id"),
								ResourceGroupName: to.Ptr("test-resource-group"),
							},
							Aws: &v20250801preview.ProvidersAws{
								AccountID: to.Ptr("test-account-id"),
								Region:    to.Ptr("test-region"),
							},
							Kubernetes: &v20250801preview.ProvidersKubernetes{
								Namespace: to.Ptr("test-namespace"),
							},
						},
						RecipePacks: []*string{
							to.Ptr(workspace.Scope + "/providers/Radius.Core/recipePacks/old-pack"),
						},
					},
				}
				resp.SetResponse(http.StatusOK, result, nil)
				return
			},
		}
	}

	// recipePackServerWithCreateOrUpdate handles both Get (validation) and
	// CreateOrUpdate (referencedBy sync) calls made during env update.
	recipePackServerWithCreateOrUpdate := func() corerpfake.RecipePacksServer {
		return corerpfake.RecipePacksServer{
			Get:            test_client_factory.WithRecipePackServerNoError().Get,
			CreateOrUpdate: recipePackCreateOrUpdateNoError(),
		}
	}

	testcases := []struct {
		name           string
		envName        string
		expectedOutput []any
	}{
		{
			name:    "update environment with azure provider and recipe packs",
			envName: "test-env",
			expectedOutput: []any{
				output.LogOutput{
					Format: "WARNING: The existing recipe pack list will be replaced with the specified packs.",
				},
				output.LogOutput{
					Format: "Radius.Core/environments/%s updated",
					Params: []any{"test-env"},
				},
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
				workspace.Scope,
				envServerWithID,
				recipePackServerWithCreateOrUpdate,
			)
			require.NoError(t, err)

			outputSink := &output.MockOutput{}
			runner := &Runner{
				ConfigHolder:            &framework.ConfigHolder{},
				Output:                  outputSink,
				Workspace:               workspace,
				EnvironmentName:         tc.envName,
				RadiusCoreClientFactory: factory,
				recipePacks:             []string{"rp1", "rp2"},
				providers: &v20250801preview.Providers{
					Azure: &v20250801preview.ProvidersAzure{
						SubscriptionID:    to.Ptr("00000000-0000-0000-0000-000000000000"),
						ResourceGroupName: to.Ptr("testResourceGroup"),
					},
					Aws: &v20250801preview.ProvidersAws{
						Region:    to.Ptr("us-west-2"),
						AccountID: to.Ptr("testAWSAccount"),
					},
					Kubernetes: &v20250801preview.ProvidersKubernetes{
						Namespace: to.Ptr("test-namespace"),
					},
				},
			}

			err = runner.Run(t.Context())
			require.NoError(t, err)
			require.Equal(t, tc.expectedOutput, outputSink.Writes)
		})
	}
}

func Test_Run_RecipePacksReplaced(t *testing.T) {
	workspace := &workspaces.Workspace{
		Name:  "test-workspace",
		Scope: "/planes/radius/local/resourceGroups/test-group",
	}

	// Track the resource sent to CreateOrUpdate so we can assert on its recipe packs.
	var capturedEnv v20250801preview.EnvironmentResource

	existingPackID := "/planes/radius/local/resourceGroups/test-group/providers/Radius.Core/recipePacks/old-pack"

	envServer := func() fake.EnvironmentsServer {
		return fake.EnvironmentsServer{
			Get: func(
				_ context.Context,
				_ string,
				environmentName string,
				_ *v20250801preview.EnvironmentsClientGetOptions,
			) (resp azfake.Responder[v20250801preview.EnvironmentsClientGetResponse], errResp azfake.ErrorResponder) {
				result := v20250801preview.EnvironmentsClientGetResponse{
					ID:   to.Ptr(workspace.Scope + "/providers/Radius.Core/environments/" + environmentName),
					Name: to.Ptr(environmentName),
					Properties: &v20250801preview.EnvironmentProperties{
						RecipePacks: []*string{to.Ptr(existingPackID)},
					},
				}
				resp.SetResponse(http.StatusOK, result, nil)
				return
			},
			CreateOrUpdate: func(
				_ context.Context,
				_ string,
				_ string,
				resource v20250801preview.EnvironmentResource,
				_ *v20250801preview.EnvironmentsClientCreateOrUpdateOptions,
			) (resp azfake.Responder[v20250801preview.EnvironmentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
				capturedEnv = resource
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
		envServer,
		nil, // uses default RecipePacksServer (accepts any name)
	)
	require.NoError(t, err)

	outputSink := &output.MockOutput{}
	runner := &Runner{
		ConfigHolder:            &framework.ConfigHolder{},
		Output:                  outputSink,
		Workspace:               workspace,
		EnvironmentName:         "test-env",
		RadiusCoreClientFactory: factory,
		recipePacks:             []string{"new-pack-a", "new-pack-b"},
		providers:               &v20250801preview.Providers{},
	}

	err = runner.Run(t.Context())
	require.NoError(t, err)

	// The old pack should be gone — only the two new packs should remain.
	require.Len(t, capturedEnv.Properties.RecipePacks, 2, "recipe packs list should be replaced, not appended")
	packIDs := []string{*capturedEnv.Properties.RecipePacks[0], *capturedEnv.Properties.RecipePacks[1]}
	require.NotContains(t, packIDs, existingPackID, "old pack should not be in the updated list")

	// Verify the replacement warning was emitted.
	foundWarning := false
	for _, w := range outputSink.Writes {
		if logOut, ok := w.(output.LogOutput); ok && logOut.Format == "WARNING: The existing recipe pack list will be replaced with the specified packs." {
			foundWarning = true
			break
		}
	}
	require.True(t, foundWarning, "expected replacement warning in output")
}

// Test_Run_RecipePackNotFound verifies that a missing recipe pack fails the update
// before the replacement warning is printed, and that the error names the resource
// group that was searched along with the full resource ID form.
func Test_Run_RecipePackNotFound(t *testing.T) {
	workspace := &workspaces.Workspace{
		Name:  "test-workspace",
		Scope: "/planes/radius/local/resourceGroups/test-group",
	}

	existingPackID := "/planes/radius/local/resourceGroups/test-group/providers/Radius.Core/recipePacks/old-pack"

	envServer := func() fake.EnvironmentsServer {
		return fake.EnvironmentsServer{
			Get: func(
				_ context.Context,
				_ string,
				environmentName string,
				_ *v20250801preview.EnvironmentsClientGetOptions,
			) (resp azfake.Responder[v20250801preview.EnvironmentsClientGetResponse], errResp azfake.ErrorResponder) {
				result := v20250801preview.EnvironmentsClientGetResponse{
					ID:   to.Ptr(workspace.Scope + "/providers/Radius.Core/environments/" + environmentName),
					Name: to.Ptr(environmentName),
					Properties: &v20250801preview.EnvironmentProperties{
						RecipePacks: []*string{to.Ptr(existingPackID)},
					},
				}
				resp.SetResponse(http.StatusOK, result, nil)
				return
			},
			CreateOrUpdate: func(
				_ context.Context,
				_ string,
				_ string,
				_ v20250801preview.EnvironmentResource,
				_ *v20250801preview.EnvironmentsClientCreateOrUpdateOptions,
			) (resp azfake.Responder[v20250801preview.EnvironmentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
				require.Fail(t, "environment should not be updated when a recipe pack does not exist")
				return
			},
		}
	}

	factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
		workspace.Scope,
		envServer,
		func() corerpfake.RecipePacksServer { return test_client_factory.WithRecipePackServer404OnGet() },
	)
	require.NoError(t, err)

	outputSink := &output.MockOutput{}
	runner := &Runner{
		ConfigHolder:            &framework.ConfigHolder{},
		Output:                  outputSink,
		Workspace:               workspace,
		EnvironmentName:         "test-env",
		RadiusCoreClientFactory: factory,
		recipePacks:             []string{"missing-pack"},
		providers:               &v20250801preview.Providers{},
	}

	err = runner.Run(t.Context())
	require.Error(t, err)
	require.True(t, clierrors.IsFriendlyError(err))
	require.Equal(t,
		`Recipe pack "missing-pack" does not exist in resource group "test-group". To reference a recipe pack in another resource group, pass its full resource ID, for example: /planes/radius/local/resourceGroups/test-group/providers/Radius.Core/recipePacks/missing-pack`,
		err.Error())

	for _, w := range outputSink.Writes {
		if logOut, ok := w.(output.LogOutput); ok {
			require.NotEqual(t, "WARNING: The existing recipe pack list will be replaced with the specified packs.", logOut.Format,
				"replacement warning should not be printed when validation fails")
		}
	}
}

// Test_Run_RecipePacksWithGroup verifies that a bare recipe pack name is
// resolved against recipePackGroup, not the environment's own resource group,
// when --recipe-pack-group is specified.
//
// The environment is seeded with the exact recipe pack ID that "mypack" combined
// with recipePackGroup "other-group" should resolve to, so the resolved list is
// unchanged and referencedBy sync (which requires a live connection for a pack
// outside the workspace's own scope) is a no-op. This isolates the scope
// resolution behavior under test from that unrelated, pre-existing code path.
func Test_Run_RecipePacksWithGroup(t *testing.T) {
	workspace := &workspaces.Workspace{
		Name:  "test-workspace",
		Scope: "/planes/radius/local/resourceGroups/test-group",
	}

	expectedPackID := "/planes/radius/local/resourceGroups/other-group/providers/Radius.Core/recipePacks/mypack"

	var capturedEnv v20250801preview.EnvironmentResource

	envServer := func() fake.EnvironmentsServer {
		return fake.EnvironmentsServer{
			Get: func(
				_ context.Context,
				_ string,
				environmentName string,
				_ *v20250801preview.EnvironmentsClientGetOptions,
			) (resp azfake.Responder[v20250801preview.EnvironmentsClientGetResponse], errResp azfake.ErrorResponder) {
				result := v20250801preview.EnvironmentsClientGetResponse{
					ID:   to.Ptr(workspace.Scope + "/providers/Radius.Core/environments/" + environmentName),
					Name: to.Ptr(environmentName),
					Properties: &v20250801preview.EnvironmentProperties{
						RecipePacks: []*string{to.Ptr(expectedPackID)},
					},
				}
				resp.SetResponse(http.StatusOK, result, nil)
				return
			},
			CreateOrUpdate: func(
				_ context.Context,
				_ string,
				_ string,
				resource v20250801preview.EnvironmentResource,
				_ *v20250801preview.EnvironmentsClientCreateOrUpdateOptions,
			) (resp azfake.Responder[v20250801preview.EnvironmentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
				capturedEnv = resource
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
		envServer,
		nil, // uses default RecipePacksServer (accepts any name)
	)
	require.NoError(t, err)

	runner := &Runner{
		ConfigHolder:            &framework.ConfigHolder{},
		Output:                  &output.MockOutput{},
		Workspace:               workspace,
		EnvironmentName:         "test-env",
		RadiusCoreClientFactory: factory,
		recipePacks:             []string{"mypack"},
		recipePackGroup:         "other-group",
		providers:               &v20250801preview.Providers{},
	}

	err = runner.Run(t.Context())
	require.NoError(t, err)

	require.Len(t, capturedEnv.Properties.RecipePacks, 1)
	require.Equal(t, expectedPackID, *capturedEnv.Properties.RecipePacks[0])
}

// Test_Run_RecipePackFullResourceID verifies that a recipe pack referenced by full
// resource ID is validated and stored as-is rather than being re-scoped.
func Test_Run_RecipePackFullResourceID(t *testing.T) {
	workspace := &workspaces.Workspace{
		Name:  "test-workspace",
		Scope: "/planes/radius/local/resourceGroups/test-group",
	}

	var capturedEnv v20250801preview.EnvironmentResource

	packID := workspace.Scope + "/providers/Radius.Core/recipePacks/shared-pack"

	envServer := func() fake.EnvironmentsServer {
		return fake.EnvironmentsServer{
			Get: func(
				_ context.Context,
				_ string,
				environmentName string,
				_ *v20250801preview.EnvironmentsClientGetOptions,
			) (resp azfake.Responder[v20250801preview.EnvironmentsClientGetResponse], errResp azfake.ErrorResponder) {
				result := v20250801preview.EnvironmentsClientGetResponse{
					ID:         to.Ptr(workspace.Scope + "/providers/Radius.Core/environments/" + environmentName),
					Name:       to.Ptr(environmentName),
					Properties: &v20250801preview.EnvironmentProperties{},
				}
				resp.SetResponse(http.StatusOK, result, nil)
				return
			},
			CreateOrUpdate: func(
				_ context.Context,
				_ string,
				_ string,
				resource v20250801preview.EnvironmentResource,
				_ *v20250801preview.EnvironmentsClientCreateOrUpdateOptions,
			) (resp azfake.Responder[v20250801preview.EnvironmentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
				capturedEnv = resource
				result := v20250801preview.EnvironmentsClientCreateOrUpdateResponse{EnvironmentResource: resource}
				resp.SetResponse(http.StatusOK, result, nil)
				return
			},
		}
	}

	factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
		workspace.Scope,
		envServer,
		func() corerpfake.RecipePacksServer {
			return corerpfake.RecipePacksServer{
				Get:            test_client_factory.WithRecipePackServerNoError().Get,
				CreateOrUpdate: recipePackCreateOrUpdateNoError(),
			}
		},
	)
	require.NoError(t, err)

	runner := &Runner{
		ConfigHolder:            &framework.ConfigHolder{},
		Output:                  &output.MockOutput{},
		Workspace:               workspace,
		EnvironmentName:         "test-env",
		RadiusCoreClientFactory: factory,
		recipePacks:             []string{packID},
		providers:               &v20250801preview.Providers{},
	}

	err = runner.Run(t.Context())
	require.NoError(t, err)

	require.Len(t, capturedEnv.Properties.RecipePacks, 1)
	require.Equal(t, packID, *capturedEnv.Properties.RecipePacks[0])
}

// Test_Run_DefaultsKubernetesNamespace verifies the namespace defaulting that
// happens at the end of Run() when the user did not pass --kubernetes-namespace
// or --clear-kubernetes.
func Test_Run_DefaultsKubernetesNamespace(t *testing.T) {
	workspace := &workspaces.Workspace{
		Name:  "test-workspace",
		Scope: "/planes/radius/local/resourceGroups/test-group",
	}

	// existingPackID is returned by the fake Get so the update path isn't gated on recipe packs.
	existingPackID := "/planes/radius/local/resourceGroups/test-group/providers/Radius.Core/recipePacks/old-pack"

	// makeServer returns a fake server that returns existingProviders on Get
	// and captures the CreateOrUpdate resource into captured.
	makeServer := func(existingProviders *v20250801preview.Providers, captured *v20250801preview.EnvironmentResource) func() fake.EnvironmentsServer {
		return func() fake.EnvironmentsServer {
			return fake.EnvironmentsServer{
				Get: func(
					_ context.Context,
					_ string,
					environmentName string,
					_ *v20250801preview.EnvironmentsClientGetOptions,
				) (resp azfake.Responder[v20250801preview.EnvironmentsClientGetResponse], errResp azfake.ErrorResponder) {
					props := &v20250801preview.EnvironmentProperties{
						RecipePacks: []*string{to.Ptr(existingPackID)},
					}
					if existingProviders != nil {
						props.Providers = existingProviders
					}
					result := v20250801preview.EnvironmentsClientGetResponse{
						ID:         to.Ptr(workspace.Scope + "/providers/Radius.Core/environments/" + environmentName),
						Name:       to.Ptr(environmentName),
						Properties: props,
					}
					resp.SetResponse(http.StatusOK, result, nil)
					return
				},
				CreateOrUpdate: func(
					_ context.Context,
					_ string,
					_ string,
					resource v20250801preview.EnvironmentResource,
					_ *v20250801preview.EnvironmentsClientCreateOrUpdateOptions,
				) (resp azfake.Responder[v20250801preview.EnvironmentsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
					*captured = resource
					result := v20250801preview.EnvironmentsClientCreateOrUpdateResponse{
						EnvironmentResource: resource,
					}
					resp.SetResponse(http.StatusOK, result, nil)
					return
				},
			}
		}
	}

	// kubernetesOnly is a small constructor for an existing-providers value with
	// only the Kubernetes namespace populated.
	kubernetesOnly := func(ns string) *v20250801preview.Providers {
		return &v20250801preview.Providers{
			Kubernetes: &v20250801preview.ProvidersKubernetes{Namespace: to.Ptr(ns)},
		}
	}

	t.Run("env without namespace gets default when user does not provide one", func(t *testing.T) {
		var captured v20250801preview.EnvironmentResource
		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			makeServer(nil, &captured),
			nil,
		)
		require.NoError(t, err)

		runner := &Runner{
			ConfigHolder:            &framework.ConfigHolder{},
			Output:                  &output.MockOutput{},
			Workspace:               workspace,
			EnvironmentName:         "test-env",
			RadiusCoreClientFactory: factory,
			providers:               &v20250801preview.Providers{},
		}

		err = runner.Run(t.Context())
		require.NoError(t, err)

		require.NotNil(t, captured.Properties)
		require.NotNil(t, captured.Properties.Providers)
		require.NotNil(t, captured.Properties.Providers.Kubernetes)
		require.NotNil(t, captured.Properties.Providers.Kubernetes.Namespace)
		require.Equal(t, "default", *captured.Properties.Providers.Kubernetes.Namespace)
	})

	t.Run("env with existing namespace is preserved when user does not provide one", func(t *testing.T) {
		var captured v20250801preview.EnvironmentResource
		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			makeServer(kubernetesOnly("existing-ns"), &captured),
			nil,
		)
		require.NoError(t, err)

		runner := &Runner{
			ConfigHolder:            &framework.ConfigHolder{},
			Output:                  &output.MockOutput{},
			Workspace:               workspace,
			EnvironmentName:         "test-env",
			RadiusCoreClientFactory: factory,
			providers:               &v20250801preview.Providers{},
		}

		err = runner.Run(t.Context())
		require.NoError(t, err)

		require.NotNil(t, captured.Properties.Providers.Kubernetes)
		require.Equal(t, "existing-ns", *captured.Properties.Providers.Kubernetes.Namespace)
	})

	t.Run("user-provided namespace overrides default", func(t *testing.T) {
		var captured v20250801preview.EnvironmentResource
		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			makeServer(nil, &captured),
			nil,
		)
		require.NoError(t, err)

		runner := &Runner{
			ConfigHolder:            &framework.ConfigHolder{},
			Output:                  &output.MockOutput{},
			Workspace:               workspace,
			EnvironmentName:         "test-env",
			RadiusCoreClientFactory: factory,
			providers: &v20250801preview.Providers{
				Kubernetes: &v20250801preview.ProvidersKubernetes{
					Namespace: to.Ptr("user-ns"),
				},
			},
		}

		err = runner.Run(t.Context())
		require.NoError(t, err)

		require.NotNil(t, captured.Properties.Providers.Kubernetes)
		require.Equal(t, "user-ns", *captured.Properties.Providers.Kubernetes.Namespace)
	})

	t.Run("--clear-kubernetes is rejected once a namespace is established", func(t *testing.T) {
		var captured v20250801preview.EnvironmentResource
		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			makeServer(kubernetesOnly("existing-ns"), &captured),
			nil,
		)
		require.NoError(t, err)

		runner := &Runner{
			ConfigHolder:            &framework.ConfigHolder{},
			Output:                  &output.MockOutput{},
			Workspace:               workspace,
			EnvironmentName:         "test-env",
			RadiusCoreClientFactory: factory,
			clearEnvKubernetes:      true,
			providers:               &v20250801preview.Providers{},
		}

		err = runner.Run(t.Context())

		// Clearing the provider would release a namespace claim that other environments were
		// validated against, and orphan anything already deployed into it.
		require.Error(t, err)
		require.Contains(t, err.Error(), "existing-ns")
		require.Nil(t, captured.Properties, "the environment must not be updated")
	})

	t.Run("changing an established namespace is rejected", func(t *testing.T) {
		var captured v20250801preview.EnvironmentResource
		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			makeServer(kubernetesOnly("existing-ns"), &captured),
			nil,
		)
		require.NoError(t, err)

		runner := &Runner{
			ConfigHolder:            &framework.ConfigHolder{},
			Output:                  &output.MockOutput{},
			Workspace:               workspace,
			EnvironmentName:         "test-env",
			RadiusCoreClientFactory: factory,
			providers: &v20250801preview.Providers{
				Kubernetes: &v20250801preview.ProvidersKubernetes{
					Namespace: to.Ptr("new-ns"),
				},
			},
		}

		err = runner.Run(t.Context())

		require.Error(t, err)
		require.Contains(t, err.Error(), "existing-ns")
		require.Contains(t, err.Error(), "new-ns")
		require.Nil(t, captured.Properties, "the environment must not be updated")
	})

	t.Run("re-specifying the same namespace is allowed", func(t *testing.T) {
		var captured v20250801preview.EnvironmentResource
		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			makeServer(kubernetesOnly("existing-ns"), &captured),
			nil,
		)
		require.NoError(t, err)

		runner := &Runner{
			ConfigHolder:            &framework.ConfigHolder{},
			Output:                  &output.MockOutput{},
			Workspace:               workspace,
			EnvironmentName:         "test-env",
			RadiusCoreClientFactory: factory,
			providers: &v20250801preview.Providers{
				Kubernetes: &v20250801preview.ProvidersKubernetes{
					Namespace: to.Ptr("existing-ns"),
				},
			},
		}

		err = runner.Run(t.Context())
		require.NoError(t, err)
		require.Equal(t, "existing-ns", *captured.Properties.Providers.Kubernetes.Namespace)
	})

	t.Run("adding the GCP provider does not default the namespace", func(t *testing.T) {
		var captured v20250801preview.EnvironmentResource
		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			makeServer(nil, &captured),
			nil,
		)
		require.NoError(t, err)

		runner := &Runner{
			ConfigHolder:            &framework.ConfigHolder{},
			Output:                  &output.MockOutput{},
			Workspace:               workspace,
			EnvironmentName:         "test-env",
			RadiusCoreClientFactory: factory,
			providers:               &v20250801preview.Providers{},
			gcp:                     commonflags.GCPFlags{ProjectID: to.Ptr("my-project"), Region: to.Ptr("us-central1")},
		}

		err = runner.Run(t.Context())
		require.NoError(t, err)

		require.Equal(t, &v20250801preview.ProvidersGcp{ProjectID: to.Ptr("my-project"), Region: to.Ptr("us-central1")}, captured.Properties.Providers.Gcp)
		require.Nil(t, captured.Properties.Providers.Kubernetes, "Kubernetes namespace must not be defaulted when GCP is configured")
	})

	t.Run("--clear-gcp removes the GCP provider", func(t *testing.T) {
		var captured v20250801preview.EnvironmentResource
		existing := kubernetesOnly("existing-ns")
		existing.Gcp = &v20250801preview.ProvidersGcp{ProjectID: to.Ptr("my-project"), Region: to.Ptr("us-central1")}
		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			makeServer(existing, &captured),
			nil,
		)
		require.NoError(t, err)

		runner := &Runner{
			ConfigHolder:            &framework.ConfigHolder{},
			Output:                  &output.MockOutput{},
			Workspace:               workspace,
			EnvironmentName:         "test-env",
			RadiusCoreClientFactory: factory,
			providers:               &v20250801preview.Providers{},
			clearEnvGcp:             true,
		}

		err = runner.Run(t.Context())
		require.NoError(t, err)

		require.Nil(t, captured.Properties.Providers.Gcp)
		require.Equal(t, "existing-ns", *captured.Properties.Providers.Kubernetes.Namespace)
	})

	t.Run("adding only the GCP project number is rejected", func(t *testing.T) {
		var captured v20250801preview.EnvironmentResource
		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			makeServer(nil, &captured),
			nil,
		)
		require.NoError(t, err)

		runner := &Runner{
			ConfigHolder:            &framework.ConfigHolder{},
			Output:                  &output.MockOutput{},
			Workspace:               workspace,
			EnvironmentName:         "test-env",
			RadiusCoreClientFactory: factory,
			providers:               &v20250801preview.Providers{},
			gcp:                     commonflags.GCPFlags{ProjectNumber: to.Ptr("123")},
		}

		err = runner.Run(t.Context())
		require.ErrorContains(t, err, "--gcp-project and --gcp-region are required")
		require.Nil(t, captured.Properties, "the environment must not be updated")
	})

	t.Run("env with Azure provider does not get default namespace", func(t *testing.T) {
		var captured v20250801preview.EnvironmentResource
		azureOnly := &v20250801preview.Providers{
			Azure: &v20250801preview.ProvidersAzure{
				SubscriptionID:    to.Ptr("test-sub-id"),
				ResourceGroupName: to.Ptr("test-rg"),
			},
		}
		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(
			workspace.Scope,
			makeServer(azureOnly, &captured),
			nil,
		)
		require.NoError(t, err)

		runner := &Runner{
			ConfigHolder:            &framework.ConfigHolder{},
			Output:                  &output.MockOutput{},
			Workspace:               workspace,
			EnvironmentName:         "test-env",
			RadiusCoreClientFactory: factory,
			providers:               &v20250801preview.Providers{},
		}

		err = runner.Run(t.Context())
		require.NoError(t, err)

		require.NotNil(t, captured.Properties.Providers)
		require.NotNil(t, captured.Properties.Providers.Azure, "Azure provider must be preserved")
		require.Equal(t, "test-sub-id", *captured.Properties.Providers.Azure.SubscriptionID)
		require.Nil(t, captured.Properties.Providers.Kubernetes, "Kubernetes namespace must not be defaulted when Azure is configured")
	})
}

func Test_syncRecipePackReferences(t *testing.T) {
	scope := "/planes/radius/local/resourceGroups/test-group"
	workspace := &workspaces.Workspace{
		Name:  "test-workspace",
		Scope: scope,
	}
	envID := scope + "/providers/Radius.Core/environments/test-env"

	pack1FullID := scope + "/providers/Radius.Core/recipePacks/pack1"
	pack2FullID := scope + "/providers/Radius.Core/recipePacks/pack2"
	pack3FullID := scope + "/providers/Radius.Core/recipePacks/pack3"

	t.Run("newly added packs get env added to referencedBy", func(t *testing.T) {
		var capturedReferencedBy []*string

		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(scope, nil, func() corerpfake.RecipePacksServer {
			return corerpfake.RecipePacksServer{
				Get: test_client_factory.WithRecipePackServerNoError().Get,
				CreateOrUpdate: func(
					ctx context.Context, rootScope string, name string,
					resource v20250801preview.RecipePackResource,
					_ *v20250801preview.RecipePacksClientCreateOrUpdateOptions,
				) (resp azfake.Responder[v20250801preview.RecipePacksClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
					capturedReferencedBy = resource.Properties.ReferencedBy
					resp.SetResponse(http.StatusOK, v20250801preview.RecipePacksClientCreateOrUpdateResponse{RecipePackResource: resource}, nil)
					return
				},
			}
		})
		require.NoError(t, err)

		newPackIDs := []*string{to.Ptr(pack1FullID)}

		err = syncRecipePackReferences(t.Context(), envID, nil, newPackIDs, workspace, factory)
		require.NoError(t, err)
		require.Len(t, capturedReferencedBy, 1)
		require.Equal(t, envID, *capturedReferencedBy[0])
	})

	t.Run("dropped packs get env removed from referencedBy", func(t *testing.T) {
		var capturedReferencedBy []*string

		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(scope, nil, func() corerpfake.RecipePacksServer {
			return corerpfake.RecipePacksServer{
				Get: func(
					ctx context.Context, rootScope string, name string,
					_ *v20250801preview.RecipePacksClientGetOptions,
				) (resp azfake.Responder[v20250801preview.RecipePacksClientGetResponse], errResp azfake.ErrorResponder) {
					// Pack has both this env and another env in referencedBy.
					result := v20250801preview.RecipePacksClientGetResponse{
						Name: to.Ptr(name),
						Properties: &v20250801preview.RecipePackProperties{
							Recipes:      map[string]*v20250801preview.RecipeDefinition{},
							ReferencedBy: []*string{to.Ptr("some-other-env"), to.Ptr(envID)},
						},
					}
					resp.SetResponse(http.StatusOK, result, nil)
					return
				},
				CreateOrUpdate: func(
					ctx context.Context, rootScope string, name string,
					resource v20250801preview.RecipePackResource,
					_ *v20250801preview.RecipePacksClientCreateOrUpdateOptions,
				) (resp azfake.Responder[v20250801preview.RecipePacksClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
					capturedReferencedBy = resource.Properties.ReferencedBy
					resp.SetResponse(http.StatusOK, v20250801preview.RecipePacksClientCreateOrUpdateResponse{RecipePackResource: resource}, nil)
					return
				},
			}
		})
		require.NoError(t, err)

		oldPackIDs := []*string{to.Ptr(pack1FullID)}

		err = syncRecipePackReferences(t.Context(), envID, oldPackIDs, nil, workspace, factory)
		require.NoError(t, err)
		// This env is removed; the other env remains.
		require.Len(t, capturedReferencedBy, 1)
		require.Equal(t, "some-other-env", *capturedReferencedBy[0])
	})

	t.Run("unchanged packs are not updated", func(t *testing.T) {
		createOrUpdateCalled := map[string]bool{}

		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(scope, nil, func() corerpfake.RecipePacksServer {
			return corerpfake.RecipePacksServer{
				Get: func(
					ctx context.Context, rootScope string, name string,
					_ *v20250801preview.RecipePacksClientGetOptions,
				) (resp azfake.Responder[v20250801preview.RecipePacksClientGetResponse], errResp azfake.ErrorResponder) {
					result := v20250801preview.RecipePacksClientGetResponse{
						Name: to.Ptr(name),
						Properties: &v20250801preview.RecipePackProperties{
							Recipes:      map[string]*v20250801preview.RecipeDefinition{},
							ReferencedBy: []*string{to.Ptr(envID)},
						},
					}
					resp.SetResponse(http.StatusOK, result, nil)
					return
				},
				CreateOrUpdate: func(
					ctx context.Context, rootScope string, name string,
					resource v20250801preview.RecipePackResource,
					_ *v20250801preview.RecipePacksClientCreateOrUpdateOptions,
				) (resp azfake.Responder[v20250801preview.RecipePacksClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
					createOrUpdateCalled[name] = true
					resp.SetResponse(http.StatusOK, v20250801preview.RecipePacksClientCreateOrUpdateResponse{RecipePackResource: resource}, nil)
					return
				},
			}
		})
		require.NoError(t, err)

		// old: [pack1, pack2], new: [pack1, pack3]
		// pack1 unchanged — no update; pack2 dropped — updated; pack3 added — updated.
		oldPackIDs := []*string{to.Ptr(pack1FullID), to.Ptr(pack2FullID)}
		newPackIDs := []*string{to.Ptr(pack1FullID), to.Ptr(pack3FullID)}

		err = syncRecipePackReferences(t.Context(), envID, oldPackIDs, newPackIDs, workspace, factory)
		require.NoError(t, err)

		require.False(t, createOrUpdateCalled["pack1"], "unchanged pack should not be updated")
		require.True(t, createOrUpdateCalled["pack2"], "dropped pack should be updated")
		require.True(t, createOrUpdateCalled["pack3"], "newly added pack should be updated")
	})

	t.Run("dropped pack already deleted is skipped without error", func(t *testing.T) {
		factory, err := test_client_factory.NewRadiusCoreTestClientFactory(scope, nil, func() corerpfake.RecipePacksServer {
			return corerpfake.RecipePacksServer{
				Get: func(
					ctx context.Context, rootScope string, name string,
					_ *v20250801preview.RecipePacksClientGetOptions,
				) (resp azfake.Responder[v20250801preview.RecipePacksClientGetResponse], errResp azfake.ErrorResponder) {
					errResp.SetResponseError(404, "Not Found")
					return
				},
			}
		})
		require.NoError(t, err)

		oldPackIDs := []*string{to.Ptr(pack1FullID)}

		err = syncRecipePackReferences(t.Context(), envID, oldPackIDs, nil, workspace, factory)
		require.NoError(t, err)
	})
}

// recipePackCreateOrUpdateNoError returns a CreateOrUpdate handler that echoes the resource back.
func recipePackCreateOrUpdateNoError() func(
	ctx context.Context,
	rootScope string,
	recipePackName string,
	resource v20250801preview.RecipePackResource,
	options *v20250801preview.RecipePacksClientCreateOrUpdateOptions,
) (azfake.Responder[v20250801preview.RecipePacksClientCreateOrUpdateResponse], azfake.ErrorResponder) {
	return func(
		ctx context.Context,
		rootScope string,
		recipePackName string,
		resource v20250801preview.RecipePackResource,
		options *v20250801preview.RecipePacksClientCreateOrUpdateOptions,
	) (resp azfake.Responder[v20250801preview.RecipePacksClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
		resp.SetResponse(http.StatusOK, v20250801preview.RecipePacksClientCreateOrUpdateResponse{RecipePackResource: resource}, nil)
		return
	}
}
