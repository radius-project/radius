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
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cloudprovider/adapter"
	"github.com/radius-project/radius/pkg/cloudprovider/conformance"
	"github.com/radius-project/radius/pkg/cloudprovider/manifest"
	"github.com/radius-project/radius/pkg/cloudprovider/protocol"
	"github.com/radius-project/radius/pkg/cloudprovider/sdk"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// NewTestCommand creates rad cloud test.
func NewTestCommand(factory framework.Factory) (*cobra.Command, framework.Runner) {
	runner := &TestRunner{Output: factory.GetOutput()}
	cmd := &cobra.Command{
		Use:   "test",
		Short: "Run the conformance suite against a cloud provider and its fake",
		Long: `Run the conformance suite against a cloud provider and its fake. rad cloud test builds the provider and the
fake, starts both, connects to the provider over the Cloud Provider Protocol the way UCP does, and runs every case in
conformance/*.yaml: create, read, a duplicate create, list, update, delete, and the errors UCP relies on. Nothing
calls the cloud, so it costs nothing.`,
		Example: `
# Test the provider in the current directory against its fake
rad cloud test`,
		Args: cobra.ExactArgs(0),
		RunE: framework.RunCommand(runner),
	}
	cmd.Flags().StringVar(&runner.Dir, "dir", ".", "The provider repository.")
	cmd.Flags().StringVar(&runner.Endpoint, "endpoint", "", "Test against this endpoint instead of the fake, such as the cloud itself.")
	cmd.Flags().DurationVar(&runner.Timeout, "timeout", 2*time.Minute, "How long to wait for each operation.")
	return cmd, runner
}

// TestRunner runs rad cloud test.
type TestRunner struct {
	Output output.Interface

	Dir      string
	Endpoint string
	Timeout  time.Duration
	manifest *manifest.Manifest
}

// Validate reads the manifest.
func (r *TestRunner) Validate(cmd *cobra.Command, args []string) error {
	m, err := manifest.Load(r.Dir)
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to read the cloud provider's manifest")
	}
	r.manifest = m
	return nil
}

// Run builds and starts the fake and the provider, and runs the suites.
func (r *TestRunner) Run(ctx context.Context) error {
	dir := r.manifest.Dir()
	bin, err := os.MkdirTemp("", "rad-cloud-test-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(bin)

	r.Output.LogInfo("Building the %s provider and its fake...", r.manifest.DisplayName)
	if err := goBuild(ctx, dir, r.manifest.Provider.Main, filepath.Join(bin, "provider")); err != nil {
		return err
	}
	endpoint := r.Endpoint
	env := []string{}
	if endpoint == "" {
		if err := goBuild(ctx, dir, r.manifest.Provider.Fake, filepath.Join(bin, "fake")); err != nil {
			return err
		}
		port, err := freePort()
		if err != nil {
			return err
		}
		endpoint = "http://127.0.0.1:" + strconv.Itoa(port)
		stop, err := start(ctx, filepath.Join(bin, "fake"), dir, []string{"PORT=" + strconv.Itoa(port)})
		if err != nil {
			return err
		}
		defer stop()
		if err := waitHTTP(ctx, endpoint); err != nil {
			return clierrors.MessageWithCause(err, "The fake didn't start")
		}
		env = append(env, sdk.EnvTokenURL+"="+endpoint+"/token", sdk.EnvStaticToken+"=fake-token")
	}
	providerPort, err := freePort()
	if err != nil {
		return err
	}
	env = append(env, sdk.EnvEndpoint+"="+endpoint, sdk.EnvPort+"="+strconv.Itoa(providerPort))
	stop, err := start(ctx, filepath.Join(bin, "provider"), dir, env)
	if err != nil {
		return err
	}
	defer stop()

	client, err := protocol.Dial("127.0.0.1:" + strconv.Itoa(providerPort))
	if err != nil {
		return err
	}
	defer client.Close()
	var plugin *adapter.Plugin
	for deadline := time.Now().Add(30 * time.Second); ; {
		callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		plugin, err = adapter.Connect(callCtx, client)
		cancel()
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil {
		return clierrors.MessageWithCause(err, "The provider didn't answer Describe")
	}

	suites, err := filepath.Glob(filepath.Join(dir, "conformance", "*.yaml"))
	if err != nil {
		return err
	}
	failed, total := 0, 0
	for _, path := range suites {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		suite, err := conformance.ParseSuite(data)
		if err != nil {
			return clierrors.MessageWithCause(err, "Failed to read %s", path)
		}
		credential, err := suiteCredential(dir, suite.Credential)
		if err != nil {
			return err
		}
		plane, err := plugin.Plane(func(context.Context, cloudresource.Scope) (*protocol.Credential, error) { return credential, nil }, nil)
		if err != nil {
			return err
		}
		for _, result := range conformance.Run(ctx, plane, suite.Cases, conformance.Options{Timeout: r.Timeout}) {
			total++
			mark := "PASS"
			if result.Err != nil {
				failed++
				mark = "FAIL"
			}
			r.Output.LogInfo("%s  %s: %s", mark, result.Case, result.Check)
			if result.Err != nil {
				r.Output.LogInfo("      %v", result.Err)
			}
		}
	}
	if total == 0 {
		return clierrors.Message("conformance/ has no cases")
	}
	if failed > 0 {
		return clierrors.Message("%d of %d conformance checks failed", failed, total)
	}
	r.Output.LogInfo("All %d conformance checks passed against %s.", total, endpoint)
	return nil
}

func suiteCredential(dir string, c *conformance.Credential) (*protocol.Credential, error) {
	if c == nil {
		return nil, nil
	}
	credential := &protocol.Credential{Kind: c.Kind, Data: map[string]string{}}
	for k, v := range c.Data {
		credential.Data[k] = v
	}
	for k, path := range c.Files {
		data, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil {
			return nil, err
		}
		credential.Data[k] = string(data)
	}
	return credential, nil
}

func goBuild(ctx context.Context, dir, pkg, out string) error {
	cmd := exec.CommandContext(ctx, "go", "build", "-o", out, pkg)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return clierrors.MessageWithCause(err, "Failed to build %s", pkg)
	}
	return nil
}

// start runs a binary until stop is called. Its logs go to stderr.
func start(ctx context.Context, binary, dir string, env []string) (func(), error) {
	cmd := exec.CommandContext(ctx, binary)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}, nil
}

func freePort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

func waitHTTP(ctx context.Context, endpoint string) error {
	deadline := time.Now().Add(30 * time.Second)
	for {
		resp, err := http.Get(endpoint + "/")
		if err == nil {
			resp.Body.Close()
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("nothing listens on %s: %w", endpoint, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
