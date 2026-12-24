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
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"embed"
	"encoding/json"
	"encoding/pem"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"text/template"

	"github.com/spf13/cobra"

	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cloudprovider/manifest"
)

//go:embed all:templates/init
var initTemplates embed.FS

// NewInitCommand creates rad cloud init.
func NewInitCommand(factory framework.Factory) (*cobra.Command, framework.Runner) {
	runner := &InitRunner{Output: factory.GetOutput()}
	cmd := &cobra.Command{
		Use:   "init <name>",
		Short: "Scaffold a cloud provider repository",
		Long: `Scaffold a cloud provider repository: the manifest, the provider's main package, a fake to fill in, the
conformance cases, and a Dockerfile.`,
		Example: `
# Scaffold the STACKIT provider in ./radius-cloud-stackit
rad cloud init stackit --display-name STACKIT --scope projects,regions --module github.com/radius-project/radius-cloud-stackit`,
		Args: cobra.ExactArgs(1),
		RunE: framework.RunCommand(runner),
	}
	cmd.Flags().StringVar(&runner.Dir, "dir", "", "The directory to create. Default ./radius-cloud-<name>.")
	cmd.Flags().StringVar(&runner.DisplayName, "display-name", "", "How messages name the cloud. Default the name in upper case.")
	cmd.Flags().StringVar(&runner.Namespace, "namespace", "", "The type namespace. Default the display name.")
	cmd.Flags().StringSliceVar(&runner.Scope, "scope", []string{"projects", "regions"}, "The scope segment types after the plane, in order.")
	cmd.Flags().StringVar(&runner.Module, "module", "", "The Go module path. Default github.com/radius-project/radius-cloud-<name>.")
	cmd.Flags().StringVar(&runner.RadiusSource, "radius-source", "", "A Radius checkout to build against with a replace directive.")
	return cmd, runner
}

// InitRunner runs rad cloud init.
type InitRunner struct {
	Output output.Interface

	Name         string
	Dir          string
	DisplayName  string
	Namespace    string
	Scope        []string
	Module       string
	RadiusSource string
}

// Validate checks the name and fills the defaults.
func (r *InitRunner) Validate(cmd *cobra.Command, args []string) error {
	r.Name = args[0]
	if r.Dir == "" {
		r.Dir = "radius-cloud-" + r.Name
	}
	if r.DisplayName == "" {
		r.DisplayName = strings.ToUpper(r.Name)
	}
	if r.Namespace == "" {
		r.Namespace = r.DisplayName
	}
	if r.Module == "" {
		r.Module = "github.com/radius-project/radius-cloud-" + r.Name
	}
	if r.RadiusSource != "" {
		abs, err := filepath.Abs(r.RadiusSource)
		if err != nil {
			return err
		}
		r.RadiusSource = abs
	}
	// The manifest's own checks decide what a name and scope may be.
	m := &manifest.Manifest{Name: r.Name, Scope: r.Scope}
	if err := m.Validate(); err != nil {
		return clierrors.Message("%s", err.Error())
	}
	if _, err := os.Stat(r.Dir); err == nil {
		return clierrors.Message("%s already exists", r.Dir)
	}
	return nil
}

// Run writes the repository.
func (r *InitRunner) Run(ctx context.Context) error {
	singulars := []string{}
	for _, s := range r.Scope {
		singulars = append(singulars, manifest.Singular(s))
	}
	data := map[string]any{
		"Name": r.Name, "DisplayName": r.DisplayName, "Namespace": r.Namespace, "Scope": r.Scope, "Singulars": singulars,
		"Module": r.Module, "RadiusSource": r.RadiusSource,
	}
	root := "templates/init"
	err := fs.WalkDir(initTemplates, root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel := strings.TrimSuffix(strings.TrimPrefix(path, root+"/"), ".tmpl")
		if rel == "gitignore" {
			rel = ".gitignore"
		}
		content, err := fs.ReadFile(initTemplates, path)
		if err != nil {
			return err
		}
		t, err := template.New(rel).Parse(string(content))
		if err != nil {
			return err
		}
		var out bytes.Buffer
		if err := t.Execute(&out, data); err != nil {
			return err
		}
		target := filepath.Join(r.Dir, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, out.Bytes(), 0o644)
	})
	if err != nil {
		return err
	}
	for _, dir := range []string{"types", "bicep"} {
		if err := os.MkdirAll(filepath.Join(r.Dir, dir), 0o755); err != nil {
			return err
		}
	}
	if err := writeFakeKey(filepath.Join(r.Dir, "testdata", "fake-key.json")); err != nil {
		return err
	}
	r.Output.LogInfo("Created the %s cloud provider in %s. Next:", r.DisplayName, r.Dir)
	r.Output.LogInfo("  1. Add OpenAPI documents to spec/ and types to cloud.yaml, then run: rad cloud generate --dir %s", r.Dir)
	r.Output.LogInfo("  2. Write the fake in cmd/fake and cases in conformance/, then run: rad cloud test --dir %s", r.Dir)
	r.Output.LogInfo("  3. Build the image, then run: rad cloud install %s --image <image>", r.Dir)
	return nil
}

// writeFakeKey writes a service account key for the fake: a new RSA key in the scaffold's key format. It is for
// the fake only, and grants nothing in any cloud.
func writeFakeKey(path string) error {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	document, err := json.MarshalIndent(map[string]string{
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"private_key_id": "fake-key",
		"client_email":   "fake@example.com",
	}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(document, '\n'), 0o600)
}
