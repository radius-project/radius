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

package sp

import (
	"fmt"
	"testing"

	"go.uber.org/mock/gomock"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/cli/cmd/credential/common"
	"github.com/radius-project/radius/pkg/cli/connections"
	cli_credential "github.com/radius-project/radius/pkg/cli/credential"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cli/workspaces"
	"github.com/radius-project/radius/pkg/to"
	ucp "github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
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
			Name: "Valid Azure command",
			Input: []string{
				"--client-id", "abcd",
				"--client-secret", "efgh",
				"--tenant-id", "ijkl",
			},
			ExpectedValid: true,
			ConfigHolder:  framework.ConfigHolder{Config: configWithWorkspace},
		},
		{
			Name: "Azure command with fallback workspace",
			Input: []string{
				"--client-id", "abcd",
				"--client-secret", "efgh",
				"--tenant-id", "ijkl",
			},
			ExpectedValid: true,
			ConfigHolder:  framework.ConfigHolder{Config: radcli.LoadEmptyConfig(t)},
		},
		{
			Name: "Azure command with too many positional args",
			Input: []string{
				"letsgoooooo",
				"--client-id", "abcd",
				"--client-secret", "efgh",
				"--tenant-id", "ijkl",
			},
			ExpectedValid: false,
			ConfigHolder:  framework.ConfigHolder{Config: configWithWorkspace},
		},
		{
			Name: "Azure command without client-id",
			Input: []string{
				"--client-secret", "efgh",
				"--tenant-id", "ijkl",
			},
			ExpectedValid: false,
			ConfigHolder:  framework.ConfigHolder{Config: configWithWorkspace},
		},
		{
			Name: "Azure command without client-secret",
			Input: []string{
				"--client-id", "abcd",
				"--tenant-id", "ijkl",
			},
			ExpectedValid: false,
			ConfigHolder:  framework.ConfigHolder{Config: configWithWorkspace},
		},
		{
			Name: "Azure command without tenant-id",
			Input: []string{
				"--client-id", "abcd",
				"--client-secret", "efgh",
			},
			ExpectedValid: false,
			ConfigHolder:  framework.ConfigHolder{Config: configWithWorkspace},
		},
		{
			Name: "Azure command with empty client-id",
			Input: []string{
				"--client-id", "",
				"--client-secret", "efgh",
				"--tenant-id", "ijkl",
			},
			ExpectedValid: false,
			ConfigHolder:  framework.ConfigHolder{Config: configWithWorkspace},
		},
		{
			Name: "Azure command with empty client-secret",
			Input: []string{
				"--client-id", "abcd",
				"--client-secret", "",
				"--tenant-id", "ijkl",
			},
			ExpectedValid: false,
			ConfigHolder:  framework.ConfigHolder{Config: configWithWorkspace},
		},
		{
			Name: "Azure command with empty tenant-id",
			Input: []string{
				"--client-id", "abcd",
				"--client-secret", "efgh",
				"--tenant-id", "",
			},
			ExpectedValid: false,
			ConfigHolder:  framework.ConfigHolder{Config: configWithWorkspace},
		},
		{
			Name: "Azure command with whitespace-only client-id",
			Input: []string{
				"--client-id", " ",
				"--client-secret", "efgh",
				"--tenant-id", "ijkl",
			},
			ExpectedValid: false,
			ConfigHolder:  framework.ConfigHolder{Config: configWithWorkspace},
		},
		{
			Name: "Azure command with whitespace-only client-secret",
			Input: []string{
				"--client-id", "abcd",
				"--client-secret", "\t",
				"--tenant-id", "ijkl",
			},
			ExpectedValid: false,
			ConfigHolder:  framework.ConfigHolder{Config: configWithWorkspace},
		},
		{
			Name: "Azure command with whitespace-only tenant-id",
			Input: []string{
				"--client-id", "abcd",
				"--client-secret", "efgh",
				"--tenant-id", "  ",
			},
			ExpectedValid: false,
			ConfigHolder:  framework.ConfigHolder{Config: configWithWorkspace},
		},
	}
	radcli.SharedValidateValidation(t, NewCommand, testcases)
}

func Test_Run(t *testing.T) {
	t.Run("Create azure provider", func(t *testing.T) {
		t.Run("Success", func(t *testing.T) {
			ctrl := gomock.NewController(t)

			expectedPut := ucp.AzureCredentialResource{
				Location: to.Ptr(v1.LocationGlobal),
				Type:     to.Ptr(cli_credential.AzureCredential),
				ID:       new(fmt.Sprintf(common.AzureCredentialID, "default")),
				Properties: &ucp.AzureServicePrincipalProperties{
					Storage: &ucp.CredentialStorageProperties{
						Kind: to.Ptr(ucp.CredentialStorageKindInternal),
					},
					ClientID:     new("cool-client-id"),
					ClientSecret: new("cool-client-secret"),
					TenantID:     new("cool-tenant-id"),
					Kind:         to.Ptr(ucp.AzureCredentialKindServicePrincipal),
				},
			}

			client := cli_credential.NewMockCredentialManagementClient(ctrl)
			client.EXPECT().
				PutAzure(gomock.Any(), expectedPut).
				Return(nil).
				Times(1)

			outputSink := &output.MockOutput{}

			runner := &Runner{
				ConnectionFactory: &connections.MockFactory{CredentialManagementClient: client},
				Output:            outputSink,
				Workspace: &workspaces.Workspace{
					Connection: map[string]any{
						"kind":    workspaces.KindKubernetes,
						"context": "my-context",
					},
					Source: workspaces.SourceUserConfig,
				},
				Format: "table",

				ClientID:     "cool-client-id",
				ClientSecret: "cool-client-secret",
				TenantID:     "cool-tenant-id",
				KubeContext:  "my-context",
			}

			err := runner.Run(t.Context())
			require.NoError(t, err)

			expected := []any{
				output.LogOutput{
					Format: "Registering credential for %q cloud provider in Radius installation %q...",
					Params: []any{"azure", "Kubernetes (context=my-context)"},
				},
				output.LogOutput{
					Format: "Successfully registered credential for %q cloud provider. Tokens may take up to 30 seconds to refresh.",
					Params: []any{"azure"},
				},
			}
			require.Equal(t, expected, outputSink.Writes)
		})
	})
}
