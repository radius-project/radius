// Package gcp implements credential registration for the GCP plane.
package gcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"

	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	"github.com/radius-project/radius/pkg/cli"
	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/cmd/commonflags"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cli/workspaces"
	"github.com/radius-project/radius/pkg/sdk"
	ucpapi "github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/credentials"
	"github.com/spf13/cobra"
)

const maxCredentialSize = 48 << 10

// NewCommand registers the GCP key and workload identity subcommands.
func NewCommand(factory framework.Factory) *cobra.Command {
	cmd := &cobra.Command{Use: "gcp", Short: "Register a GCP credential"}
	for _, entry := range []struct {
		name  string
		kind  ucpapi.GcpCredentialKind
		short string
	}{
		{"key", ucpapi.GcpCredentialKindServiceAccountKey, "Register a GCP service account key"},
		{"wif", ucpapi.GcpCredentialKindWorkloadIdentityFederation, "Register GCP workload identity federation"},
	} {
		r := &runner{kind: entry.kind, configs: factory.GetConfigHolder(), output: factory.GetOutput()}
		sub := &cobra.Command{Use: entry.name, Short: entry.short, Args: cobra.NoArgs, RunE: framework.RunCommand(r)}
		commonflags.AddWorkspaceFlag(sub)
		sub.Flags().StringVar(&r.file, "file", "", "Path to the credential JSON file")
		if entry.name == "wif" {
			sub.Flags().StringVar(&r.projectNumber, "project-number", "", "GCP project number hosting the workload identity pool")
			sub.Flags().StringVar(&r.pool, "pool", "", "Workload identity pool ID")
			sub.Flags().StringVar(&r.provider, "provider", "", "Workload identity provider ID")
			sub.Flags().StringVar(&r.serviceAccount, "service-account", "", "Optional service account email to impersonate")
		}
		cmd.AddCommand(sub)
	}
	return cmd
}

type runner struct {
	kind                                                ucpapi.GcpCredentialKind
	configs                                             *framework.ConfigHolder
	output                                              output.Interface
	workspace                                           *workspaces.Workspace
	file, projectNumber, pool, provider, serviceAccount string
}

func (r *runner) Validate(cmd *cobra.Command, _ []string) error {
	if r.kind == ucpapi.GcpCredentialKindServiceAccountKey && r.file == "" {
		return clierrors.Message("Provide a service account key JSON file with --file.")
	}
	if r.kind == ucpapi.GcpCredentialKindWorkloadIdentityFederation {
		if r.file != "" && (r.projectNumber != "" || r.pool != "" || r.provider != "" || r.serviceAccount != "") {
			return clierrors.Message("Use --file or workload identity pool flags, not both.")
		}
		if r.file == "" && (r.projectNumber == "" || r.pool == "" || r.provider == "") {
			return clierrors.Message("Provide --file or all of --project-number, --pool, and --provider.")
		}
	}
	var err error
	r.workspace, err = cli.RequireWorkspace(cmd, r.configs.Config)
	return err
}

func (r *runner) Run(ctx context.Context) error {
	data, err := r.credentialJSON()
	if err != nil {
		return err
	}
	source := credentials.GCPCredential{Kind: r.kind, Config: data}
	if _, err := source.TokenSource(ctx, credentials.GCPProjectedTokenFile); err != nil {
		return clierrors.Message("%s", err)
	}
	connection, err := r.workspace.Connect(ctx)
	if err != nil {
		return err
	}
	client, err := ucpapi.NewGcpCredentialsClient(&aztoken.AnonymousCredential{}, sdk.NewClientOptions(connection))
	if err != nil {
		return err
	}
	encoded := string(data)
	var properties ucpapi.GcpCredentialPropertiesClassification
	switch r.kind {
	case ucpapi.GcpCredentialKindServiceAccountKey:
		properties = &ucpapi.GcpServiceAccountKeyCredentialProperties{ServiceAccountKey: &encoded}
	case ucpapi.GcpCredentialKindWorkloadIdentityFederation:
		properties = &ucpapi.GcpWorkloadIdentityFederationCredentialProperties{ExternalAccount: &encoded}
	}
	_, err = client.CreateOrUpdate(ctx, "gcp", "default", ucpapi.GcpCredentialResource{
		Location: new("global"), Properties: properties,
	}, nil)
	if err != nil {
		return err
	}
	r.output.LogInfo("Registered GCP credential for %q.", r.workspace.FmtConnection())
	return nil
}

func (r *runner) credentialJSON() ([]byte, error) {
	if r.file != "" {
		file, err := os.Open(r.file)
		if err != nil {
			return nil, fmt.Errorf("opening GCP credential file: %w", err)
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, maxCredentialSize+1))
		if err != nil {
			return nil, fmt.Errorf("reading GCP credential file: %w", err)
		}
		if len(data) > maxCredentialSize {
			return nil, clierrors.Message("The GCP credential file exceeds %d bytes.", maxCredentialSize)
		}
		return data, nil
	}
	config := map[string]any{
		"type":               "external_account",
		"audience":           "//iam.googleapis.com/projects/" + r.projectNumber + "/locations/global/workloadIdentityPools/" + r.pool + "/providers/" + r.provider,
		"subject_token_type": credentials.GCPSubjectTokenType,
		"token_url":          credentials.GCPSTSEndpoint,
		"credential_source":  map[string]string{"file": credentials.GCPProjectedTokenFile},
	}
	if r.serviceAccount != "" {
		config["service_account_impersonation_url"] = "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/" + r.serviceAccount + ":generateAccessToken"
	}
	return json.Marshal(config)
}
