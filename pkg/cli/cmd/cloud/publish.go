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
	"github.com/radius-project/radius/pkg/plugin/folder"
	"github.com/radius-project/radius/pkg/plugin/image"
	"github.com/radius-project/radius/pkg/plugin/plugintest"
)

// NewPublishCommand creates rad cloud publish.
func NewPublishCommand(factory framework.Factory) (*cobra.Command, framework.Runner) {
	runner := &PublishRunner{Output: factory.GetOutput()}
	cmd := &cobra.Command{
		Use:   "publish <image>",
		Short: "Build a plugin's image and push it",
		Long: `Build a plugin's image and push it. No Dockerfile is needed.

rad cloud publish runs the plugin's tests first, and stops if one fails. It then builds the plugin's binary for each
platform with the Go toolchain, against the Radius version this rad was built from, including any Go code in code/.
The image is a public distroless image plus the binary and the repo's cloud.yaml, spec/, fixes/, and tests/. For a
plugin with only files, --base names an image that already holds the binary, which skips the build. It signs in to the
registry as docker does.

With --canvas-file, it also writes the cloud's description, which tools such as the Radius Canvas read to offer the
cloud: cloud.yaml's settings, the image by digest, the types the plugin serves (those with a test), each credential
kind's field labels and which fields are secret, and the recipe pack from --recipe-pack. It never holds a credential's
values. Add it to the tool's repo in a pull request, such as extensions/radius/clouds/<name>.yaml in
radius-project/ai-extensions.`,
		Example: `
# Publish the GCP plugin in the current folder
rad cloud publish ghcr.io/contoso/plugin-gcp:0.1.0

# Publish for one platform, to a local registry over plain HTTP
rad cloud publish localhost:5000/plugin-gcp:dev --platform linux/arm64 --plain-http

# Publish, and write the description the Radius Canvas reads, with the recipe pack at a commit
rad cloud publish ghcr.io/contoso/plugin-gcp:0.1.0 --canvas-file ../ai-extensions/extensions/radius/clouds/gcp.yaml \
  --recipe-pack https://github.com/contoso/recipes//recipe-packs/gcp-kubernetes/gcp-kubernetes.bicep@<commit>`,
		Args: cobra.ExactArgs(1),
		RunE: framework.RunCommand(runner),
	}
	cmd.Flags().StringVar(&runner.Dir, "dir", ".", "The plugin's repo.")
	cmd.Flags().StringVar(&runner.Base, "base", "", "A plugin base image, which holds the binary of a plugin with only files. Default: build the binary.")
	cmd.Flags().StringSliceVar(&runner.Platforms, "platform", []string{"linux/amd64", "linux/arm64"}, "The platforms to build.")
	cmd.Flags().BoolVar(&runner.PlainHTTP, "plain-http", false, "Pull and push over plain HTTP, for a local registry.")
	cmd.Flags().StringVar(&runner.CanvasFile, "canvas-file", "", "Also write the cloud's description for the Radius Canvas to this file.")
	cmd.Flags().StringVar(&runner.RecipePack, "recipe-pack", "", "With --canvas-file, the cloud's recipe pack, <repository>//<path>@<commit>.")
	return cmd, runner
}

// PublishRunner runs rad cloud publish.
type PublishRunner struct {
	Output    output.Interface
	Dir       string
	Base      string
	Platforms []string
	PlainHTTP bool

	// CanvasFile is where to write the cloud's description, and RecipePack its recipe pack.
	CanvasFile string
	RecipePack string

	image string
	repo  *folder.Folder
	pack  recipePack
}

// Validate reads the repo.
func (r *PublishRunner) Validate(cmd *cobra.Command, args []string) error {
	r.image = args[0]
	loaded, err := folder.Load(r.Dir)
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to read the plugin's repo")
	}
	r.repo = loaded
	if r.RecipePack != "" {
		if r.CanvasFile == "" {
			return clierrors.Message("--recipe-pack goes in the file --canvas-file writes, so it needs --canvas-file.")
		}
		if r.pack, err = parseRecipePack(r.RecipePack); err != nil {
			return clierrors.Message("%s", err.Error())
		}
	}
	return nil
}

// Run tests the plugin, then builds and pushes its image.
func (r *PublishRunner) Run(ctx context.Context) error {
	r.Output.LogInfo("Testing the %s plugin...", r.repo.Cloud.DisplayName)
	report, err := plugintest.Run(ctx, r.repo, plugintest.Options{})
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to test the %s plugin", r.repo.Cloud.DisplayName)
	}
	printReport(r.Output, report)
	if report.Failed() > 0 {
		return clierrors.Message("%d of %d steps failed, so the plugin isn't published.", report.Failed(), len(report.Results))
	}
	r.Output.LogInfo("Building %s for %s...", r.image, strings.Join(r.Platforms, ", "))
	pushed, err := image.Publish(ctx, image.Options{
		Dir: r.Dir, Name: r.repo.Cloud.Name, Ref: r.image, Base: r.Base, Platforms: r.Platforms, Insecure: r.PlainHTTP,
	})
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to publish the %s plugin", r.repo.Cloud.DisplayName)
	}
	r.Output.LogInfo("Published %s.\nInstall it with:\n\n  rad cloud install %s", pushed, pushed)
	if r.CanvasFile != "" {
		if err := r.writeCanvasFile(pushed); err != nil {
			return clierrors.MessageWithCause(err, "Published the image, but failed to write %s", r.CanvasFile)
		}
		r.Output.LogInfo("\nWrote %s. Add it to the Radius Canvas's repo in a pull request.", r.CanvasFile)
		if r.pack.Commit == "" {
			r.Output.LogInfo("Fill in its recipePack first, or run publish again with --recipe-pack.")
		}
	}
	return nil
}

// writeCanvasFile writes the cloud's description, with the types the plugin serves: those with a test.
func (r *PublishRunner) writeCanvasFile(byDigest string) error {
	built, err := r.repo.Build()
	if err != nil {
		return err
	}
	tests, err := r.repo.Tests()
	if err != nil {
		return err
	}
	def, _ := built.WithoutUntested(tests)
	return writeCloudFile(r.CanvasFile, def, byDigest, r.image, r.pack)
}
