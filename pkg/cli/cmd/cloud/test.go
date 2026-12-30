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
	"time"

	"github.com/spf13/cobra"

	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/plugin/folder"
	"github.com/radius-project/radius/pkg/plugin/plugintest"
)

// NewTestCommand creates rad cloud test.
func NewTestCommand(factory framework.Factory) (*cobra.Command, framework.Runner) {
	runner := &TestRunner{Output: factory.GetOutput()}
	cmd := &cobra.Command{
		Use:   "test",
		Short: "Test a plugin against a fake that replays its examples",
		Long: `Test a plugin against a fake that replays its examples.

rad cloud test runs the plugin, and Radius's real engine in process, and deploys and deletes each tested type through
them over the plugin protocol. A fake answers each of the plugin's calls with the next example reply from tests/, and
a call the test doesn't list fails it. A plugin with Go code in code/ is built first, which needs the Go toolchain.
Nothing calls the cloud, so it costs nothing.`,
		Example: `
# Test the GCP plugin in the current folder
rad cloud test

# Test the AWS plugin in ./plugin-aws
rad cloud test --dir plugin-aws`,
		Args: cobra.ExactArgs(0),
		RunE: framework.RunCommand(runner),
	}
	cmd.Flags().StringVar(&runner.Dir, "dir", ".", "The plugin's repo.")
	cmd.Flags().DurationVar(&runner.Timeout, "timeout", time.Minute, "How long each step may take.")
	return cmd, runner
}

// TestRunner runs rad cloud test.
type TestRunner struct {
	Output  output.Interface
	Dir     string
	Timeout time.Duration
	folder  *folder.Folder
}

// Validate reads the folder.
func (r *TestRunner) Validate(cmd *cobra.Command, args []string) error {
	loaded, err := folder.Load(r.Dir)
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to read the plugin's repo")
	}
	r.folder = loaded
	return nil
}

// Run runs the tests.
func (r *TestRunner) Run(ctx context.Context) error {
	report, err := plugintest.Run(ctx, r.folder, plugintest.Options{Timeout: r.Timeout})
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to test the %s plugin", r.folder.Cloud.DisplayName)
	}
	printReport(r.Output, report)
	if report.Failed() > 0 {
		return clierrors.Message("%d of %d steps failed.", report.Failed(), len(report.Results))
	}
	if len(report.Results) == 0 {
		return clierrors.Message("No type has a test. Add examples from the cloud's documentation to tests/.")
	}
	r.Output.LogInfo("All %d steps passed.", len(report.Results))
	return nil
}

func printReport(out output.Interface, report *plugintest.Report) {
	for _, result := range report.Results {
		mark := "PASS"
		if result.Error != nil {
			mark = "FAIL"
		}
		out.LogInfo("%s  %s  %s: %s", mark, result.Type, result.Test, result.Step)
		if result.Error != nil {
			out.LogInfo("      %v", result.Error)
		}
	}
	if len(report.Untested) > 0 {
		out.LogInfo("No test (rad cloud install leaves these out): %d types", len(report.Untested))
		for _, t := range report.Untested {
			out.LogInfo("  %s", t)
		}
	}
}
