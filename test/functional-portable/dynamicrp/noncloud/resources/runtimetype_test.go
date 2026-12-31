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

package resource_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/radius-project/radius/pkg/cli/clients"
	"github.com/radius-project/radius/test"
	"github.com/radius-project/radius/test/radcli"
	"github.com/radius-project/radius/test/rp"
	"github.com/radius-project/radius/test/step"
	"github.com/radius-project/radius/test/validation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test_DynamicRP_RuntimeRegisteredType checks that a resource type created with
// `rad resource-type create` after install works without listing it in the Helm value
// dynamicrp.ownedResourceTypes. In enforce, Dynamic RP owns the type only because it is
// registered in UCP, so this covers runtime ownership. The test:
//
//  1. Registers Test.RuntimeTypes/widgets, a namespace no install setting names.
//  2. Deploys an environment and application, then creates, shows and lists a widget in them,
//     including the all-types application listing that `rad app delete` uses.
//  3. Deletes the application, which must delete the widget, then deletes the resource type.
func Test_DynamicRP_RuntimeRegisteredType(t *testing.T) {
	template := "testdata/runtimetype-app.bicep"
	manifest := "testdata/runtimetypes.yaml"
	appName := "udt-runtimetype-app"
	envName := "udt-runtimetype-env"
	resourceTypeName := "Test.RuntimeTypes/widgets"
	widgetName := "udt-runtimetype-widget"
	options := rp.NewRPTestOptions(t)
	cli := radcli.NewCLI(t, options.ConfigFilePath)

	scope := options.Workspace.Scope
	envID := fmt.Sprintf("%s/providers/Radius.Core/environments/%s", scope, envName)
	appID := fmt.Sprintf("%s/providers/Radius.Core/applications/%s", scope, appName)

	test := rp.NewRPTest(t, appName, []rp.TestStep{
		{
			Executor: step.NewFuncExecutor(func(ctx context.Context, t *testing.T, options test.TestOptions) {
				_, err := cli.ResourceTypeCreate(ctx, "widgets", manifest)
				require.NoError(t, err)
			}),
			SkipKubernetesOutputResourceValidation: true,
			SkipObjectValidation:                   true,
			SkipResourceDeletion:                   true,
		},
		{
			Executor: step.NewDeployExecutor(template),
			RPResources: &validation.RPResourceSet{
				Resources: []validation.RPResource{
					{Name: appName, Type: validation.CoreApplicationsResource},
					{Name: envName, Type: validation.CoreEnvironmentsResource},
				},
			},
			SkipKubernetesOutputResourceValidation: true,
			SkipObjectValidation:                   true,
			PostStepVerify: func(ctx context.Context, t *testing.T, ct rp.RPTest) {
				input, err := json.Marshal(map[string]any{
					"location": "global",
					"properties": map[string]any{
						"environment": envID,
						"application": appID,
						"size":        "large",
					},
				})
				require.NoError(t, err)
				inputPath := filepath.Join(t.TempDir(), "widget.json")
				require.NoError(t, os.WriteFile(inputPath, input, 0o600))

				_, err = cli.RunCommand(ctx, []string{"resource", "create", resourceTypeName, widgetName, "--from-file", inputPath})
				require.NoError(t, err)

				output, err := cli.ResourceShow(ctx, resourceTypeName, widgetName)
				require.NoError(t, err)
				require.Contains(t, output, widgetName)

				output, err = cli.ResourceList(ctx, resourceTypeName, appName)
				require.NoError(t, err)
				require.Contains(t, output, widgetName)

				output, err = cli.RunCommand(ctx, []string{"resource", "list", "-a", appName})
				require.NoError(t, err)
				require.Contains(t, output, widgetName)
			},
		},
	})

	// Cleanup deletes the application with `rad app delete`, which must find and delete the widget.
	// Fast cleanup would ignore deletion errors and skip PostDeleteVerify.
	test.FastCleanup = false
	test.PostDeleteVerify = func(ctx context.Context, t *testing.T, ct rp.RPTest) {
		_, err := ct.Options.ManagementClient.GetResource(ctx, resourceTypeName, widgetName)
		assert.Truef(t, clients.Is404Error(err), "the widget should be deleted with its application, got: %v", err)

		_, err = cli.RunCommand(ctx, []string{"resource-type", "delete", resourceTypeName, "--yes"})
		require.NoError(t, err)
	}

	// The template's environment claims the namespace RPTest creates for the test.
	test.PreSetup = rp.NewEnvironmentNamespacePreSetup(envName, appName)

	test.Test(t)
}
