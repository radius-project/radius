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

package list

import (
	"testing"

	"github.com/radius-project/radius/pkg/cli"
	"github.com/radius-project/radius/pkg/cli/cmd/workspace/common"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cli/workspaces"
	"github.com/radius-project/radius/test/radcli"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func Test_CommandValidation(t *testing.T) {
	radcli.SharedCommandValidation(t, NewCommand)
}

func Test_Validate(t *testing.T) {
	config := radcli.LoadConfigWithWorkspace(t)

	testcases := []radcli.ValidateInput{
		{
			Name:          "list workspaces valid",
			Input:         []string{},
			ExpectedValid: true,
			ConfigHolder:  framework.ConfigHolder{Config: config},
		},
		{
			Name:          "list workspaces with json format",
			Input:         []string{"-o", "json"},
			ExpectedValid: true,
			ConfigHolder:  framework.ConfigHolder{Config: config},
		},
		{
			Name:          "list workspaces with unsupported format",
			Input:         []string{"-o", "yaml"},
			ExpectedValid: false,
			ConfigHolder:  framework.ConfigHolder{Config: config},
		},
		{
			Name:          "list workspaces too-many-args invalid",
			Input:         []string{"another-arg"},
			ExpectedValid: false,
			ConfigHolder:  framework.ConfigHolder{Config: config},
		},
	}
	radcli.SharedValidateValidation(t, NewCommand, testcases)
}

func Test_Run(t *testing.T) {
	t.Run("List workspaces", func(t *testing.T) {
		config := viper.New()
		cli.UpdateWorkspaceSection(config, cli.WorkspaceSection{
			Default: "workspace-b",
			Items: map[string]workspaces.Workspace{
				// Intentionally NOT in alphabetical order
				"workspace-b": {
					Environment: "b",
					Scope:       "/planes/radius/local/resourceGroups/group-b",
					Source:      workspaces.SourceUserConfig,
					Connection:  map[string]any{},
				},
				"workspace-a": {
					Environment: "a",
					Scope:       "/planes/radius/local/resourceGroups/group-a",
					Source:      workspaces.SourceUserConfig,
					Connection:  map[string]any{},
				},
			},
		})

		outputSink := &output.MockOutput{}

		runner := &Runner{
			ConfigHolder: &framework.ConfigHolder{
				Config: config,
			},
			Output: outputSink,
		}

		err := runner.Run(t.Context())
		require.NoError(t, err)

		expected := []any{
			output.FormattedOutput{
				Format: "",
				Obj: []workspaces.Workspace{
					{
						Name:        "workspace-a",
						Environment: "a",
						Scope:       "/planes/radius/local/resourceGroups/group-a",
						Source:      workspaces.SourceUserConfig,
						Connection:  map[string]any{},
					},
					{
						Name:        "workspace-b",
						Environment: "b",
						Scope:       "/planes/radius/local/resourceGroups/group-b",
						Source:      workspaces.SourceUserConfig,
						Connection:  map[string]any{},
					},
				},
				Options: common.WorkspaceListFormat("workspace-b"),
			},
		}

		require.Equal(t, expected, outputSink.Writes)
	})
}
