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

// sourceLabel is the OCI label that names the source repo of an image.
const sourceLabel = "org.opencontainers.image.source"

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

It also builds the Bicep extension of the types the image serves, those with a test, and pushes it next to the image
with the same tag, such as ghcr.io/contoso/plugin-gcp/bicep:0.1.0 for ghcr.io/contoso/plugin-gcp:0.1.0. People who
write apps name it in bicepconfig.json to use the cloud's types directly, without installing the plugin. The image's
io.radapp.plugin.bicep label says where it is. When the folder's git origin is on GitHub, the image and the extension
get that repo as their org.opencontainers.image.source, which links a GHCR package to the repo; --label can set another.

With --canvas-file, it also writes the cloud's description, which tools such as the Radius Canvas read to offer the
cloud: cloud.yaml's settings, the image by digest, the types the plugin serves (those with a test), the Bicep
extension, each credential kind's field labels and which fields are secret, and the recipe pack from --recipe-pack. It never holds a credential's
values. Add it to the tool's repo in a pull request, such as extensions/radius/clouds/<name>.yaml in
radius-project/ai-extensions.`,
		Example: `
# Publish the GCP plugin in the current folder
rad cloud publish ghcr.io/contoso/plugin-gcp:0.1.0

# Publish for one platform, to a local registry over plain HTTP
rad cloud publish localhost:5000/plugin-gcp:dev --platform linux/arm64 --plain-http

# Publish, and let the GitHub repo contoso/plugin-gcp's workflows read the package
rad cloud publish ghcr.io/contoso/plugin-gcp:0.1.0 --label org.opencontainers.image.source=https://github.com/contoso/plugin-gcp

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
	cmd.Flags().StringArrayVar(&runner.Labels, "label", nil, "A label of the image, and an annotation of the Bicep extension, KEY=VALUE. Repeat for more.")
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

	// Labels are more labels of the image, KEY=VALUE.
	Labels []string

	// CanvasFile is where to write the cloud's description, and RecipePack its recipe pack.
	CanvasFile string
	RecipePack string

	image string
	repo  *folder.Folder
	pack  recipePack

	labels map[string]string
	bicep  string
}

// Validate reads the repo.
func (r *PublishRunner) Validate(cmd *cobra.Command, args []string) error {
	r.image = args[0]
	loaded, err := folder.Load(r.Dir)
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to read the plugin's repo")
	}
	r.repo = loaded
	r.bicep = image.BicepExtensionRef(r.image)
	if r.bicep == "" {
		return clierrors.Message("Give the image a tag, such as %s:0.1.0. Its Bicep extension gets the same tag.", r.image)
	}
	r.labels = map[string]string{}
	for _, l := range r.Labels {
		key, value, ok := strings.Cut(l, "=")
		if !ok || key == "" {
			return clierrors.Message("--label takes KEY=VALUE, not %q.", l)
		}
		r.labels[key] = value
	}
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
	// The image and its Bicep extension both have the types with a test, which the plugin serves.
	built, err := r.repo.Build()
	if err != nil {
		return err
	}
	tests, err := r.repo.Tests()
	if err != nil {
		return err
	}
	def, _ := built.WithoutUntested(tests)
	bicepFiles, err := def.BicepFiles()
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to make the Bicep types of the %s plugin", r.repo.Cloud.DisplayName)
	}

	r.Output.LogInfo("Building %s for %s...", r.image, strings.Join(r.Platforms, ", "))
	// GHCR links a package to the repo its source label names, and gives that repo's workflows access.
	if _, ok := r.labels[sourceLabel]; !ok {
		if source := gitHubSource(ctx, r.Dir); source != "" {
			r.labels[sourceLabel] = source
		}
	}
	labels := map[string]string{image.LabelBicep: "br:" + r.bicep}
	for k, v := range r.labels {
		labels[k] = v
	}
	pushed, err := image.Publish(ctx, image.Options{
		Dir: r.Dir, Name: r.repo.Cloud.Name, Ref: r.image, Base: r.Base, Platforms: r.Platforms, Insecure: r.PlainHTTP, Labels: labels,
	})
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to publish the %s plugin", r.repo.Cloud.DisplayName)
	}
	r.Output.LogInfo("Published %s.", pushed)
	r.Output.LogInfo("Pushing the Bicep extension of its %d types to %s...", len(def.Types), r.bicep)
	if _, err := image.PublishBicepExtension(ctx, r.bicep, bicepFiles, r.PlainHTTP, r.labels); err != nil {
		return clierrors.MessageWithCause(err, "Published the image, but failed to push its Bicep extension")
	}
	r.Output.LogInfo("Published the Bicep extension. Apps that use the cloud's types directly name it in bicepconfig.json:\n\n  \"extensions\": { \"%s\": \"br:%s\" }\n\nInstall the plugin in Radius with:\n\n  rad cloud install %s", r.repo.Cloud.Name, r.bicep, pushed)
	if r.CanvasFile != "" {
		if err := writeCloudFile(r.CanvasFile, def, pushed, "br:"+r.bicep, r.image, r.pack); err != nil {
			return clierrors.MessageWithCause(err, "Published the image, but failed to write %s", r.CanvasFile)
		}
		r.Output.LogInfo("\nWrote %s. Add it to the Radius Canvas's repo in a pull request.", r.CanvasFile)
		if r.pack.Commit == "" {
			r.Output.LogInfo("Fill in its recipePack first, or run publish again with --recipe-pack.")
		}
	}
	return nil
}
