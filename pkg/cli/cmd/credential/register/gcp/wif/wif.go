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
	"context"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/cli"
	"github.com/radius-project/radius/pkg/cli/cmd/commonflags"
	"github.com/radius-project/radius/pkg/cli/cmd/credential/common"
	"github.com/radius-project/radius/pkg/cli/connections"
	cli_credential "github.com/radius-project/radius/pkg/cli/credential"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cli/workspaces"
	"github.com/radius-project/radius/pkg/to"
	ucp "github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/gcp/credentialconfig"
	"github.com/spf13/cobra"
)

// NewCommand creates an instance of the command and runner for the `rad credential register gcp wif` command.
func NewCommand(factory framework.Factory) (*cobra.Command, framework.Runner) {
	runner := NewRunner(factory)

	cmd := &cobra.Command{
		Use:   "wif",
		Short: "Register (Add or update) GCP cloud provider credential with Workload Identity Federation for a Radius installation.",
		Long: `Register (Add or update) GCP cloud provider credential with Workload Identity Federation for a Radius installation.

The file is the external_account credential configuration of a workload identity pool provider, as created by
'gcloud iam workload-identity-pools create-cred-config'. It holds no secret: Radius exchanges the projected
Kubernetes service account token that the file's credential_source names for a Google access token.

Radius will use the provided credential for all interactions with GCP.
` + common.LongDescriptionBlurb,
		Example: `
# Register (Add or update) cloud provider credential for GCP with Workload Identity Federation
rad credential register gcp wif --file ./external_account.json
`,
		Args: cobra.ExactArgs(0),
		RunE: framework.RunCommand(runner),
	}

	commonflags.AddOutputFlag(cmd)
	commonflags.AddWorkspaceFlag(cmd)

	cmd.Flags().String("file", "", "Path to the external_account credential configuration JSON file.")
	_ = cmd.MarkFlagRequired("file")

	return cmd, runner
}

// Runner is the runner implementation for the `rad credential register gcp wif` command.
type Runner struct {
	ConfigHolder      *framework.ConfigHolder
	ConnectionFactory connections.Factory
	Output            output.Interface
	Format            string
	Workspace         *workspaces.Workspace

	CredentialConfig string
}

// NewRunner creates a new instance of the `rad credential register gcp wif` runner.
func NewRunner(factory framework.Factory) *Runner {
	return &Runner{
		ConfigHolder:      factory.GetConfigHolder(),
		ConnectionFactory: factory.GetConnectionFactory(),
		Output:            factory.GetOutput(),
	}
}

// Validate checks the workspace and output format, and reads and checks the credential configuration file.
func (r *Runner) Validate(cmd *cobra.Command, args []string) error {
	workspace, err := cli.RequireWorkspace(cmd, r.ConfigHolder.Config)
	if err != nil {
		return err
	}
	r.Workspace = workspace

	format, err := cli.RequireOutput(cmd)
	if err != nil {
		return err
	}
	r.Format = format

	file, err := cmd.Flags().GetString("file")
	if err != nil {
		return err
	}
	r.CredentialConfig, err = common.ReadCredentialFile(file, credentialconfig.ValidateWorkloadIdentityFederationConfig)
	return err
}

// Run registers the GCP Workload Identity Federation credential.
func (r *Runner) Run(ctx context.Context) error {
	r.Output.LogInfo("Registering credential for %q cloud provider in Radius installation %q...", "gcp", r.Workspace.FmtConnection())
	client, err := r.ConnectionFactory.CreateCredentialManagementClient(ctx, *r.Workspace)
	if err != nil {
		return err
	}
	credential := ucp.GcpCredentialResource{
		Location: to.Ptr(v1.LocationGlobal),
		Type:     to.Ptr(cli_credential.GCPCredential),
		Properties: &ucp.GcpWorkloadIdentityFederationCredentialProperties{
			Kind: to.Ptr(ucp.GCPCredentialKindWorkloadIdentityFederation),
			Storage: &ucp.CredentialStorageProperties{
				Kind: to.Ptr(ucp.CredentialStorageKindInternal),
			},
			CredentialConfig: &r.CredentialConfig,
		},
	}

	err = client.PutGCP(ctx, credential)
	if err != nil {
		return err
	}

	r.Output.LogInfo("Successfully registered credential for %q cloud provider. Tokens may take up to 30 seconds to refresh.", "gcp")
	return nil
}
