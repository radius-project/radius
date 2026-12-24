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
	"context"
	"strings"

	"github.com/spf13/cobra"

	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cloudprovider/generate"
	"github.com/radius-project/radius/pkg/cloudprovider/manifest"
)

// NewGenerateCommand creates rad cloud generate.
func NewGenerateCommand(factory framework.Factory) (*cobra.Command, framework.Runner) {
	runner := &GenerateRunner{Output: factory.GetOutput()}
	cmd := &cobra.Command{
		Use:   "generate",
		Short: "Build a cloud provider's type schemas and Bicep extension from OpenAPI",
		Long: `Build a cloud provider's type schemas (types/) and Bicep extension (bicep/) from the OpenAPI documents and
overrides its cloud.yaml names. Review what it writes: the generator proposes, and overrides say what the documents
don't.`,
		Example: `
# Generate the provider in the current directory
rad cloud generate

# Fail when the generated files are out of date, such as in CI
rad cloud generate --check`,
		Args: cobra.ExactArgs(0),
		RunE: framework.RunCommand(runner),
	}
	cmd.Flags().StringVar(&runner.Dir, "dir", ".", "The provider repository.")
	cmd.Flags().BoolVar(&runner.Check, "check", false, "Fail when the generated files differ from what is checked in, and write nothing.")
	return cmd, runner
}

// GenerateRunner runs rad cloud generate.
type GenerateRunner struct {
	Output output.Interface

	Dir      string
	Check    bool
	manifest *manifest.Manifest
}

// Validate reads the manifest.
func (r *GenerateRunner) Validate(cmd *cobra.Command, args []string) error {
	m, err := manifest.Load(r.Dir)
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to read the cloud provider's manifest")
	}
	r.manifest = m
	return nil
}

// Run generates the files.
func (r *GenerateRunner) Run(ctx context.Context) error {
	files, err := generate.Generate(r.manifest)
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to generate the %s types", r.manifest.DisplayName)
	}
	if r.Check {
		if changed := files.Diff(r.manifest.Dir()); len(changed) > 0 {
			return clierrors.Message("The generated files are out of date: %s. Run rad cloud generate.", strings.Join(changed, ", "))
		}
		r.Output.LogInfo("The generated files are up to date.")
		return nil
	}
	if err := files.Write(r.manifest.Dir()); err != nil {
		return err
	}
	for _, path := range files.Paths() {
		r.Output.LogInfo("wrote %s", path)
	}
	return nil
}
