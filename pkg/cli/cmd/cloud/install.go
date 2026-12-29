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

package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/radius-project/radius/pkg/cli"
	"github.com/radius-project/radius/pkg/cli/bicep"
	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/cmd/commonflags"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cli/workspaces"
	"github.com/radius-project/radius/pkg/cloud/cloudtest"
	"github.com/radius-project/radius/pkg/cloud/definition"
	"github.com/radius-project/radius/pkg/process"
	"github.com/radius-project/radius/pkg/ucp/frontend/cloudplane"
)

// NewInstallCommand creates rad cloud install.
func NewInstallCommand(factory framework.Factory) (*cobra.Command, framework.Runner) {
	runner := &InstallRunner{Output: factory.GetOutput(), ConfigHolder: factory.GetConfigHolder()}
	cmd := &cobra.Command{
		Use:   "install <dir>",
		Short: "Add a cloud to Radius from its definition",
		Long: `Add a cloud to Radius from its definition, and create its Bicep extension.

rad cloud install builds the types from the folder, runs its tests, and stores the types whose tests pass in Radius,
which serves them at once. It leaves out a type with no test or a failing one. Radius refuses a definition that
asks for something it doesn't support, a name or namespace already in use, and a change or removal while the cloud's
resources exist.`,
		Example: `
# Add GCP to the Radius installation of the current workspace
rad cloud install ./gcp

# Write the Bicep extension somewhere else
rad cloud install ./gcp --extension ./bicep/gcp.tgz`,
		Args: cobra.ExactArgs(1),
		RunE: framework.RunCommand(runner),
	}
	commonflags.AddWorkspaceFlag(cmd)
	cmd.Flags().StringVar(&runner.Extension, "extension", "", "Where to write the Bicep extension, a file or br:<registry>/<path>:<tag>. Default <dir>/<name>.tgz.")
	return cmd, runner
}

// InstallRunner runs rad cloud install.
type InstallRunner struct {
	Output       output.Interface
	ConfigHolder *framework.ConfigHolder
	Workspace    *workspaces.Workspace

	Extension string
	folder    *definition.Folder
}

// Validate reads the folder and the workspace.
func (r *InstallRunner) Validate(cmd *cobra.Command, args []string) error {
	folder, err := definition.Load(args[0])
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to read the cloud definition")
	}
	r.folder = folder
	if r.Extension == "" {
		r.Extension = filepath.Join(folder.Dir, folder.Cloud.Name+".tgz")
	}
	r.Workspace, err = cli.RequireWorkspace(cmd, r.ConfigHolder.Config)
	return err
}

// Run tests the definition, stores what passes, and creates the Bicep extension.
func (r *InstallRunner) Run(ctx context.Context) error {
	def, err := r.folder.Build()
	if err != nil {
		return clierrors.MessageWithCause(err, "The %s definition isn't valid", r.folder.Cloud.DisplayName)
	}
	r.Output.LogInfo("Testing the %s definition...", def.DisplayName)
	report, err := cloudtest.Run(ctx, r.folder, cloudtest.Options{})
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to test the %s definition", def.DisplayName)
	}
	printReport(r.Output, report)
	passed := map[string]bool{}
	failed := map[string]bool{}
	for _, result := range report.Results {
		key := strings.ToLower(result.Type)
		if result.Error != nil {
			failed[key] = true
		} else {
			passed[key] = true
		}
	}
	installed := *def
	installed.Types = nil
	for _, t := range def.Types {
		key := strings.ToLower(t.TypeName)
		if passed[key] && !failed[key] {
			installed.Types = append(installed.Types, t)
		} else if failed[key] {
			r.Output.LogInfo("Leaving out %s: its test fails.", t.TypeName)
		}
	}
	if len(installed.Types) == 0 {
		return clierrors.Message("No type of the %s definition passes a test, so there is nothing to install.", def.DisplayName)
	}

	r.Output.LogInfo("Installing %d %s types in Radius...", len(installed.Types), def.DisplayName)
	connection, err := r.Workspace.Connect(ctx)
	if err != nil {
		return err
	}
	body, err := json.Marshal(cloudplane.CloudResource{Properties: cloudplane.CloudProperties{Definition: &installed}})
	if err != nil {
		return err
	}
	url := strings.TrimSuffix(connection.Endpoint(), "/") + cloudplane.CloudID(def.Name) + "?api-version=2023-10-01-preview"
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
	answer, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return clierrors.Message("Radius refused the %s definition: %s", def.DisplayName, errorMessage(answer))
	}

	if err := r.writeExtension(ctx, &installed); err != nil {
		return err
	}
	r.Output.LogInfo(`Installed %[1]s. Add its Bicep extension to bicepconfig.json:

  "extensions": { "%[2]s": "%[3]s" }

then give an environment a scope, and register a credential:

  rad env update <env> --cloud-scope %[2]s=%[4]s
  rad credential register cloud %[2]s --kind <kind> --file <field>=<file>`, def.DisplayName, def.Name, r.Extension, scopePattern(def.Scope))
	return nil
}

func errorMessage(body []byte) string {
	parsed := struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}{}
	if json.Unmarshal(body, &parsed) == nil && parsed.Error.Message != "" {
		return parsed.Error.Message
	}
	return strings.TrimSpace(string(body))
}

// writeExtension publishes the Bicep extension of the installed types.
func (r *InstallRunner) writeExtension(ctx context.Context, def *definition.Definition) error {
	files, err := def.BicepFiles()
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "rad-cloud-extension-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	for path, data := range files {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			return err
		}
	}
	bicepPath, err := bicep.GetBicepFilePath()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := process.CommandContext(ctx, bicepPath, "publish-extension", filepath.Join(dir, "index.json"), "--target", r.Extension, "--force")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return clierrors.MessageWithCause(err, "Failed to create the Bicep extension: %s", strings.TrimSpace(stderr.String()))
	}
	return nil
}
