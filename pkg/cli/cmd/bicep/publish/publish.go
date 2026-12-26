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

package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/radius-project/radius/pkg/cli/bicep"
	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/connections"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/spf13/cobra"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content/memory"
	oraserr "oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	credentials "oras.land/oras-go/v2/registry/remote/credentials"
	"oras.land/oras-go/v2/registry/remote/errcode"
	"oras.land/oras-go/v2/registry/remote/retry"
)

const (
	layerMediaType  = "application/vnd.ms.bicep.module.layer.v1+json"
	configMediaType = "application/vnd.ms.bicep.module.config.v1+json"
)

type destination struct {
	host string
	repo string
	tag  string
	// name is the registry and repository as written in the target. Unlike host, it
	// keeps docker.io, so it can be printed as part of a recipe URL.
	name string
}

// NewCommand creates an instance of the command and runner for the `rad bicep publish` command.
//

// "NewCommand" creates a new Cobra command and a Runner object, sets up the command's flags and usage information, and
// returns the command and the Runner.
func NewCommand(factory framework.Factory) (*cobra.Command, framework.Runner) {
	runner := NewRunner(factory)

	cmd := &cobra.Command{
		Use:   "publish",
		Short: "Publish a Bicep file to an OCI registry.",
		Long: `Publish a Bicep file to an OCI registry.
This command compiles and publishes a local Bicep file to a remote Open Container Initiative (OCI) registry, such as Azure Container Registry, Docker Hub, or GitHub Container Registry, to later be used as a Bicep registry or for Radius Recipes.
Before publishing, it is expected the user runs docker login (or similar command) and has the proper permission to push to the target OCI registry.
For more information on Bicep modules visit https://learn.microsoft.com/azure/azure-resource-manager/bicep/modules
		`,
		Example: `
# Publish a Bicep file to a container registry
rad bicep publish --file ./redis-test.bicep --target br:ghcr.io/myregistry/redis-test:v1
		`,
		Args: cobra.ExactArgs(0),
		RunE: framework.RunCommand(runner),
	}

	cmd.Flags().String("file", "", "path to the local Bicep file, relative to the current working directory.")
	_ = cmd.MarkFlagRequired("file")
	cmd.Flags().String("target", "", "remote OCI registry path, in the format 'br:HOST/PATH:TAG'.")
	_ = cmd.MarkFlagRequired("target")
	cmd.Flags().Bool("plain-http", false, "connect to the Bicep registry using HTTP (not-HTTPS). This should be used when the registry is known not to support HTTPS, for example in a locally-hosted registry. Defaults to false (use HTTPS/TLS).")

	return cmd, runner
}

// Runner is the runner implementation for the `rad bicep publish` command.
type Runner struct {
	Bicep             bicep.Interface
	ConfigHolder      *framework.ConfigHolder
	ConnectionFactory connections.Factory
	Output            output.Interface

	File          string
	Target        string
	PlainHTTP     bool
	Destination   *destination
	Template      map[string]any
	TemplateBytes []byte
}

// NewRunner creates a new instance of the `rad bicep publish` runner.
func NewRunner(factory framework.Factory) *Runner {
	return &Runner{
		Bicep:             factory.GetBicep(),
		ConfigHolder:      factory.GetConfigHolder(),
		ConnectionFactory: factory.GetConnectionFactory(),
		Output:            factory.GetOutput(),
	}
}

// Validate runs validation for the `rad bicep publish` command.
//

// Runner.Validate parses the command line flags and sets the File and Target fields of the Runner struct, returning an
// error if the target flag is not in the expected format.
func (r *Runner) Validate(cmd *cobra.Command, args []string) error {
	file, err := cmd.Flags().GetString("file")
	if err != nil {
		return err
	}
	r.File = file

	target, err := cmd.Flags().GetString("target")
	if err != nil {
		return err
	}
	if !strings.HasPrefix(target, "br:") {
		return clierrors.Message("Invalid target %q. The target must be in the format 'br:HOST/PATH:TAG'.", target)
	}

	r.Target = strings.TrimPrefix(target, "br:")

	plainHTTP, err := cmd.Flags().GetBool("plain-http")
	if err != nil {
		return err
	}
	r.PlainHTTP = plainHTTP

	return nil
}

// Run runs the `rad bicep publish` command.
//

// The Run function prepares a Bicep template, extracts the destination, publishes the template to the target, and logs
// a success message if no errors are encountered. An error is returned if any of the steps fail.
func (r *Runner) Run(ctx context.Context) error {
	// Redact any credentials embedded in a remote template URL before displaying it.
	displayFile := bicep.RedactTemplatePath(r.File)

	template, _, err := r.Bicep.PrepareTemplate(ctx, r.File)
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to prepare Bicep file %q.", displayFile)
	}
	r.Template = template

	jsonStr, err := json.Marshal(r.Template)
	if err != nil {
		return err
	}
	r.TemplateBytes = []byte(jsonStr)

	dest, err := r.extractDestination()
	if err != nil {
		return err
	}
	r.Destination = dest

	digest, err := r.publish(ctx)
	if httpErr, ok := errors.AsType[*errcode.ErrorResponse](err); ok {
		message := fmt.Sprintf("Failed to publish Bicep file %q to %q", displayFile, r.Target)
		return handleErrorResponse(httpErr, message)
	} else if err != nil {
		return clierrors.MessageWithCause(err, "Failed to publish Bicep file %q to %q", displayFile, r.Target)
	}

	r.Output.LogInfo("Successfully published Bicep file %q to %q", displayFile, r.Target)
	r.Output.LogInfo("To immutably pin the artifact, use the following Recipe url: %s@%s", r.Destination.name, digest)

	return nil
}

func handleErrorResponse(httpErr *errcode.ErrorResponse, message string) error {
	acrInfo := ""
	if strings.Contains(httpErr.URL.Host, "azurecr.io") {
		acrInfo = "For more details visit: https://learn.microsoft.com/en-us/azure/container-registry/container-registry-authentication?tabs=azure-cli"
	}

	switch httpErr.StatusCode {
	case http.StatusUnauthorized:
		if acrInfo == "" {
			return clierrors.MessageWithCause(httpErr, "%s\nUnauthorized: Please login to %q", message, httpErr.URL.Host)
		} else {
			return clierrors.MessageWithCause(httpErr, "%s\nUnauthorized: Please login to %q\n%s", message, httpErr.URL.Host, acrInfo)
		}
	case http.StatusForbidden:
		return clierrors.MessageWithCause(httpErr, "%s\nForbidden: You don't have permission to push to %q", message, httpErr.URL.Host)
	case http.StatusNotFound:
		return clierrors.MessageWithCause(httpErr, "%s\nNot Found: Unable to find registry %q", message, httpErr.URL.Host)
	default:
		return clierrors.MessageWithCause(httpErr, "%s\nSomething went wrong", message)
	}
}

func (r *Runner) publish(ctx context.Context) (digest.Digest, error) {
	// Prepare Source
	src, err := r.prepareSource(ctx)
	if err != nil {
		return "", err
	}

	// Prepare Destination
	dst, err := r.prepareDestination()
	if err != nil {
		return "", err
	}

	desc, err := oras.Copy(ctx, src, r.Destination.tag, dst, r.Destination.tag, oras.DefaultCopyOptions)
	if err != nil {
		return "", err
	}

	r.Output.LogInfo("Pushed to %s@%s\n", r.Destination.name, desc.Digest)
	return desc.Digest, nil
}

// prepareSource prepares the source for the publish operation
func (r *Runner) prepareSource(ctx context.Context) (*memory.Store, error) {
	src := memory.New()

	// Push layer blob
	layerDesc, err := pushBlob(ctx, layerMediaType, r.TemplateBytes, src)
	if err != nil {
		return nil, err
	}

	// Push config blob
	// Set blob content to an empty descriptor instead of nil as some registries that implement the OCI image manifest specification,
	// such as AWS ECR, do not support pushing empty content.
	// Ref: https://git.homegu.com/devcontainers/cli/issues/814
	configDesc, err := pushBlob(ctx, configMediaType, []byte("{}"), src)
	if err != nil {
		return nil, err
	}

	// Generate manifest blob
	manifestBlob, err := generateManifestContent(configDesc, layerDesc) // generate a image manifest
	if err != nil {
		return nil, err
	}

	// Push manifest blob
	manifestDesc, err := pushBlob(ctx, ocispec.MediaTypeImageManifest, manifestBlob, src) // push manifest blob
	if err != nil {
		return nil, err
	}

	// Tag manifest
	err = src.Tag(ctx, manifestDesc, r.Destination.tag)
	if err != nil {
		return nil, err
	}

	return src, nil
}

func (r *Runner) prepareDestination() (*remote.Repository, error) {
	// Create a new credential store from Docker to get local credentials
	ds, err := credentials.NewStoreFromDocker(credentials.StoreOptions{
		AllowPlaintextPut: true,
	})
	if err != nil {
		return nil, err
	}

	dst, err := remote.NewRepository(r.Destination.host + "/" + r.Destination.repo)
	if err != nil {
		return nil, err
	}

	dst.Client = &auth.Client{
		Client:     retry.DefaultClient,
		Cache:      auth.DefaultCache,
		Credential: ds.Get,
	}

	if r.PlainHTTP {
		dst.PlainHTTP = true
	}

	return dst, nil
}

// The 'br:' prefix indicates this is a Bicep OCI registry reference.
// The target parameter should be the OCI reference without the 'br:' prefix (as stored in Runner.Target).
func enhanceOCIError(target string, err error) error {
	const helpMessage = "The target must be a valid Bicep OCI registry reference in the form 'br:<OCI-registry-hostname>/<module-path>:<tag>'."

	// Display the target with the 'br:' prefix to match what the user provided
	displayTarget := "br:" + target

	// All OCI validation errors from oras-go (invalid repository, invalid tag,
	// invalid registry, missing registry or repository) wrap errdef.ErrInvalidReference.
	if errors.Is(err, oraserr.ErrInvalidReference) {
		message := "Invalid OCI reference in target %q.\n\n"
		// ORAS validates the registry before the repository, so only add the
		// lowercase hint when the repository itself was rejected.
		if strings.HasPrefix(err.Error(), "invalid reference: invalid repository") && repositoryPathHasUppercase(ociRepositoryPath(target)) {
			message += "The OCI repository path must be all lowercase. The local Bicep file name may contain uppercase characters.\n\n"
		}
		message += helpMessage
		return clierrors.MessageWithCause(err, message, displayTarget)
	}

	// Return the original error if we don't recognize it
	return err
}

// ociRepositoryPath returns the repository path from an OCI target without the
// "br:" prefix. The tag or digest is split at the first ':' or '@' after the
// registry host, matching ORAS reference parsing.
func ociRepositoryPath(target string) string {
	slash := strings.IndexByte(target, '/')
	if slash < 0 || slash == len(target)-1 {
		return ""
	}

	repository := target[slash+1:]
	if i := strings.IndexAny(repository, ":@"); i >= 0 {
		repository = repository[:i]
	}
	return repository
}

func repositoryPathHasUppercase(repository string) bool {
	for i := 0; i < len(repository); i++ {
		if repository[i] >= 'A' && repository[i] <= 'Z' {
			return true
		}
	}
	return false
}

// extractDestination extracts the host, repo, tag, and name from the target
func (r *Runner) extractDestination() (*destination, error) {
	ref, err := registry.ParseReference(r.Target)
	if err != nil {
		return nil, enhanceOCIError(r.Target, err)
	}

	host := ref.Host()
	// This check is needed because by default `docker.io` is redirected to `registry-1.docker.io` in oras client.
	// And we would like to use `index.docker.io` as the Host.
	// Please see: https://github.com/oras-project/oras-go/blob/main/registry/reference.go#L236
	if host == "docker.io" || host == "registry-1.docker.io" || host == "" {
		host = "index.docker.io"
	}

	repo := ref.Repository
	tag := ref.Reference

	if host == "" || repo == "" || tag == "" {
		return nil, fmt.Errorf("invalid target %q", r.Target)
	}

	return &destination{
		host: host,
		repo: repo,
		tag:  tag,
		name: ref.Registry + "/" + ref.Repository,
	}, nil
}

// pushBlob pushes a blob to the registry target
func pushBlob(ctx context.Context, mediaType string, blob []byte, target oras.Target) (desc ocispec.Descriptor, err error) {
	desc = ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}
	return desc, target.Push(ctx, desc, bytes.NewReader(blob))
}

// generateManifestContent generates a manifest content based on the config and layers descriptors
func generateManifestContent(config ocispec.Descriptor, layers ...ocispec.Descriptor) ([]byte, error) {
	content := ocispec.Manifest{
		Config:        config,
		Layers:        layers,
		SchemaVersion: 2,
	}
	return json.Marshal(content)
}
