/*
Copyright 2026 The Radius Authors.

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

package wif

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/cli/connections"
	cli_credential "github.com/radius-project/radius/pkg/cli/credential"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cli/workspaces"
	"github.com/radius-project/radius/pkg/to"
	ucp "github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/test/radcli"
)

func Test_CommandValidation(t *testing.T) {
	radcli.SharedCommandValidation(t, NewCommand)
}

func Test_Validate(t *testing.T) {
	configWithWorkspace := radcli.LoadConfigWithWorkspace(t)
	testcases := []radcli.ValidateInput{
		{
			Name:          "Valid GCP WIF command",
			Input:         []string{"--file", "testdata/external_account.json"},
			ExpectedValid: true,
			ConfigHolder:  framework.ConfigHolder{Config: configWithWorkspace},
		},
		{
			Name:          "GCP WIF command with too many positional args",
			Input:         []string{"extra", "--file", "testdata/external_account.json"},
			ExpectedValid: false,
			ConfigHolder:  framework.ConfigHolder{Config: configWithWorkspace},
		},
		{
			Name:          "GCP WIF command without file",
			Input:         []string{"--file", ""},
			ExpectedValid: false,
			ConfigHolder:  framework.ConfigHolder{Config: configWithWorkspace},
		},
		{
			Name:          "GCP WIF command with missing file",
			Input:         []string{"--file", "testdata/does-not-exist.json"},
			ExpectedValid: false,
			ConfigHolder:  framework.ConfigHolder{Config: configWithWorkspace},
		},
		{
			Name:          "GCP WIF command with a service account key",
			Input:         []string{"--file", "testdata/key.json"},
			ExpectedValid: false,
			ConfigHolder:  framework.ConfigHolder{Config: configWithWorkspace},
		},
	}
	radcli.SharedValidateValidation(t, NewCommand, testcases)
}

func Test_Run(t *testing.T) {
	ctrl := gomock.NewController(t)
	config := `{"type":"external_account"}`
	expectedPut := ucp.GcpCredentialResource{
		Location: to.Ptr(v1.LocationGlobal),
		Type:     to.Ptr(cli_credential.GCPCredential),
		Properties: &ucp.GcpWorkloadIdentityFederationCredentialProperties{
			Kind: to.Ptr(ucp.GCPCredentialKindWorkloadIdentityFederation),
			Storage: &ucp.CredentialStorageProperties{
				Kind: to.Ptr(ucp.CredentialStorageKindInternal),
			},
			CredentialConfig: new(config),
		},
	}

	client := cli_credential.NewMockCredentialManagementClient(ctrl)
	client.EXPECT().PutGCP(gomock.Any(), expectedPut).Return(nil).Times(1)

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
		Format:           "table",
		CredentialConfig: config,
	}
	require.NoError(t, runner.Run(t.Context()))

	expected := []any{
		output.LogOutput{
			Format: "Registering credential for %q cloud provider in Radius installation %q...",
			Params: []any{"gcp", "Kubernetes (context=my-context)"},
		},
		output.LogOutput{
			Format: "Successfully registered credential for %q cloud provider. Tokens may take up to 30 seconds to refresh.",
			Params: []any{"gcp"},
		},
	}
	require.Equal(t, expected, outputSink.Writes)
}
