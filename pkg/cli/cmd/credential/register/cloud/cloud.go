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

// Package cloud is rad credential register cloud: the credential Radius sends to a cloud installed with rad cloud
// install.
package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/radius-project/radius/pkg/cli"
	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/cmd/commonflags"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cli/workspaces"
)

// credentialAPIVersion is the API version of UCP's routes, which the cloud plane's credential route accepts.
const credentialAPIVersion = "2023-10-01-preview"

// NewCommand creates rad credential register cloud.
func NewCommand(factory framework.Factory) (*cobra.Command, framework.Runner) {
	runner := &Runner{Output: factory.GetOutput(), ConfigHolder: factory.GetConfigHolder()}
	cmd := &cobra.Command{
		Use:   "cloud <name>",
		Short: "Register the credential Radius sends to a cloud installed with rad cloud install",
		Long: `Register the credential Radius sends to a cloud installed with rad cloud install, on every call. Radius keeps it
in its secret store and never returns it. The kind is one the cloud's definition lists, and each field comes from a
file or a value.`,
		Example: `
# Register a GCP service account key
rad credential register cloud gcp --kind serviceAccountKey --file key=./key.json`,
		Args: cobra.ExactArgs(1),
		RunE: framework.RunCommand(runner),
	}
	commonflags.AddWorkspaceFlag(cmd)
	cmd.Flags().StringVar(&runner.Kind, "kind", "", "The credential kind, such as serviceAccountKey.")
	_ = cmd.MarkFlagRequired("kind")
	cmd.Flags().StringArrayVar(&runner.Files, "file", nil, "A field read from a file, FIELD=PATH.")
	cmd.Flags().StringArrayVar(&runner.Values, "value", nil, "A field given as a value, FIELD=VALUE.")
	cmd.Flags().StringVar(&runner.PlaneName, "plane", "", "The plane name. Default the cloud's name.")
	return cmd, runner
}

// Runner runs rad credential register cloud.
type Runner struct {
	Output       output.Interface
	ConfigHolder *framework.ConfigHolder
	Workspace    *workspaces.Workspace

	Cloud     string
	PlaneName string
	Kind      string
	Files     []string
	Values    []string
	data      map[string]string
}

// Validate reads the fields.
func (r *Runner) Validate(cmd *cobra.Command, args []string) error {
	workspace, err := cli.RequireWorkspace(cmd, r.ConfigHolder.Config)
	if err != nil {
		return err
	}
	r.Workspace = workspace
	r.Cloud = args[0]
	if r.PlaneName == "" {
		r.PlaneName = r.Cloud
	}
	r.data = map[string]string{}
	for _, f := range r.Files {
		field, path, ok := strings.Cut(f, "=")
		if !ok {
			return clierrors.Message("--file takes FIELD=PATH, not %q", f)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return clierrors.MessageWithCause(err, "Failed to read %s", path)
		}
		r.data[field] = string(content)
	}
	for _, v := range r.Values {
		field, value, ok := strings.Cut(v, "=")
		if !ok {
			return clierrors.Message("--value takes FIELD=VALUE")
		}
		r.data[field] = value
	}
	return nil
}

// Run sends the credential to UCP.
func (r *Runner) Run(ctx context.Context) error {
	connection, err := r.Workspace.Connect(ctx)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]any{"properties": map[string]any{"kind": r.Kind, "data": r.data}})
	url := fmt.Sprintf("%s/planes/%s/%s/providers/System.Cloud/credentials/default?api-version=%s",
		strings.TrimSuffix(connection.Endpoint(), "/"), r.Cloud, r.PlaneName, credentialAPIVersion)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := connection.Client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		message, _ := io.ReadAll(resp.Body)
		return clierrors.Message("Radius refused the credential: %d %s", resp.StatusCode, strings.TrimSpace(string(message)))
	}
	r.Output.LogInfo("Registered the %s credential for the %s cloud.", r.Kind, r.Cloud)
	return nil
}
