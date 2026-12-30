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
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/plugin/auth"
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
Nothing calls the cloud, so it costs nothing.

With --live, it runs the test files you name against the real cloud instead, which costs what the resources cost. It
deploys each file's setup and steps, checks that deploying the same template again changes nothing, deletes everything
it made, and checks that it is gone. With --save, it writes the real requests and replies to the file. The command in
RADIUS_CLOUD_TOKEN_COMMAND prints the access token, or the API key of a cloud that takes one, which only rad has: the
plugin never gets it.

A type whose Go code signs each request with the credential's fields, such as one that speaks the S3 protocol, needs
the real fields. Give a credential with --credential-kind and --credential-file, as for rad credential register cloud.
The plugin then signs in with it, as an installed one does, and RADIUS_CLOUD_TOKEN_COMMAND isn't needed. The fields
stay out of the output and the saved files.`,
		Example: `
# Test the GCP plugin in the current folder
rad cloud test

# Test the AWS plugin in ./plugin-aws
rad cloud test --dir plugin-aws

# Run one test against real GCP as a service account, and save the real replies
export RADIUS_CLOUD_TOKEN_COMMAND='gcloud auth print-access-token --impersonate-service-account=tester@my-project.iam.gserviceaccount.com'
rad cloud test --live --save --scope projects=my-project,locations=us-central1 tests/gcp-pubsub-topic.yaml

# Run one test against real AWS with a credential whose keys the plugin's Go code signs each request with
rad cloud test --live --scope accounts=123456789012,regions=us-east-1 --credential-kind accessKey --credential-file access_key_id=./key-id --credential-file secret_access_key=./secret tests/aws-s3-bucket.yaml`,
		Args: cobra.ArbitraryArgs,
		RunE: framework.RunCommand(runner),
	}
	cmd.Flags().StringVar(&runner.Dir, "dir", ".", "The plugin's repo.")
	cmd.Flags().DurationVar(&runner.Timeout, "timeout", 0, "How long each step may take. Default one minute, or 30 with --live.")
	cmd.Flags().BoolVar(&runner.Live, "live", false, "Run the test files against the real cloud. It costs what the resources cost.")
	cmd.Flags().BoolVar(&runner.Save, "save", false, "With --live, write the real requests and replies to the test files.")
	cmd.Flags().BoolVar(&runner.DropReplies, "drop-replies", false, "With --live, lose the reply of each test's first create, and check that Radius finds what it made.")
	cmd.Flags().DurationVar(&runner.Pause, "pause", 0, "With --live, how long to wait between steps, for an API whose reads show an old value for some time after a write.")
	cmd.Flags().BoolVar(&runner.AllowPermanent, "allow-permanent", false, "With --live, also run tests that make something that can't be undone, such as a setting the cloud has no way to clear.")
	cmd.Flags().StringToStringVar(&runner.Scope, "scope", nil, "With --live, the scope's values, such as projects=my-project,locations=us-central1.")
	cmd.Flags().StringVar(&runner.CredentialKind, "credential-kind", "", "With --live, the kind of a credential to sign in with, one of cloud.yaml's.")
	cmd.Flags().StringArrayVar(&runner.CredentialFiles, "credential-file", nil, "With --credential-kind, a field of the credential read from a file, FIELD=PATH.")
	cmd.Flags().StringToStringVar(&runner.Hide, "hide", nil, "With --save, values to leave out of the test files and what to write instead, such as a project number.")
	return cmd, runner
}

// TestRunner runs rad cloud test.
type TestRunner struct {
	Output  output.Interface
	Dir     string
	Timeout time.Duration
	folder  *folder.Folder

	// Live runs Files against the real cloud, in Scope.
	Live, Save, DropReplies, AllowPermanent bool
	Pause                                   time.Duration
	Scope, Hide                             map[string]string
	Files                                   []string

	// CredentialKind and CredentialFiles, FIELD=PATH, are a credential the live run registers.
	CredentialKind  string
	CredentialFiles []string
	credential      *plugintest.LiveCredential
}

// Validate reads the folder.
func (r *TestRunner) Validate(cmd *cobra.Command, args []string) error {
	loaded, err := folder.Load(r.Dir)
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to read the plugin's repo")
	}
	r.folder = loaded
	r.Files = args
	if !r.Live {
		if len(args) > 0 {
			return clierrors.Message("Naming test files needs --live. Without it, rad cloud test runs them all.")
		}
		return nil
	}
	if len(args) == 0 {
		return clierrors.Message("Name the test files to run against the real cloud.")
	}
	for _, segment := range loaded.Cloud.Scope {
		if r.Scope[segment] == "" {
			return clierrors.Message("Set %s in --scope.", segment)
		}
	}
	if r.CredentialKind == "" && len(r.CredentialFiles) > 0 {
		return clierrors.Message("--credential-file needs --credential-kind.")
	}
	if r.CredentialKind != "" {
		return r.readCredential()
	}
	if os.Getenv(tokenCommand) == "" {
		return clierrors.Message("Set %s to a command that prints an access token, or give a credential with --credential-kind.", tokenCommand)
	}
	return nil
}

// readCredential reads the credential of --credential-kind from its files.
func (r *TestRunner) readCredential() error {
	var kind *auth.Credential
	kinds := []string{}
	for i, c := range r.folder.Cloud.Credentials {
		kinds = append(kinds, c.Kind)
		if strings.EqualFold(c.Kind, r.CredentialKind) {
			kind = &r.folder.Cloud.Credentials[i]
		}
	}
	if kind == nil {
		return clierrors.Message("The credential kind %q is not one of cloud.yaml's: %s.", r.CredentialKind, strings.Join(kinds, ", "))
	}
	data := map[string]string{}
	for _, f := range r.CredentialFiles {
		field, path, ok := strings.Cut(f, "=")
		if !ok {
			return clierrors.Message("--credential-file takes FIELD=PATH.")
		}
		value, err := os.ReadFile(path)
		if err != nil {
			return clierrors.MessageWithCause(err, "Failed to read the %s field", field)
		}
		data[field] = strings.TrimSpace(string(value))
	}
	if missing := kind.Missing(data); len(missing) > 0 {
		return clierrors.Message("The %s credential needs --credential-file for %s.", kind.Kind, strings.Join(missing, ", "))
	}
	r.credential = &plugintest.LiveCredential{Kind: kind.Kind, Data: data}
	return nil
}

// tokenCommand is the environment variable with the command that prints the access token of a live run.
const tokenCommand = "RADIUS_CLOUD_TOKEN_COMMAND"

// token returns a function that runs the token command, and again every half an hour.
func token() func(ctx context.Context) (string, error) {
	var mu sync.Mutex
	value, at := "", time.Time{}
	return func(ctx context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if value != "" && time.Since(at) < 30*time.Minute {
			return value, nil
		}
		out, err := exec.CommandContext(ctx, "sh", "-c", os.Getenv(tokenCommand)).Output()
		if err != nil {
			return "", fmt.Errorf("the command in %s failed: %w", tokenCommand, err)
		}
		value, at = strings.TrimSpace(string(out)), time.Now()
		return value, nil
	}
}

func (r *TestRunner) runLive(ctx context.Context) error {
	report := &plugintest.Report{}
	options := plugintest.LiveOptions{
		Token: token(), Credential: r.credential, Scope: r.Scope, Timeout: r.Timeout, Hide: r.Hide, DropReplies: r.DropReplies, Pause: r.Pause, Save: r.Save, AllowPermanent: r.AllowPermanent,
		Logf: func(format string, args ...any) { r.Output.LogInfo("      "+format, args...) },
	}
	if r.credential == nil {
		for _, kind := range r.folder.Cloud.Credentials {
			if len(kind.Send) > 0 {
				r.Output.LogInfo("Warning: without --credential-kind, Go code that signs requests with %s gets fake values, and the cloud refuses its calls.", strings.Join(kind.Send, ", "))
				break
			}
		}
	}
	for _, file := range r.Files {
		r.Output.LogInfo("Running %s against %s", file, r.folder.Cloud.DisplayName)
		results, err := plugintest.RunLive(ctx, r.folder, file, options)
		if err != nil {
			return clierrors.MessageWithCause(err, "Failed to run %s", file)
		}
		report.Results = append(report.Results, results...)
	}
	return r.finish(report)
}

// Run runs the tests.
func (r *TestRunner) Run(ctx context.Context) error {
	if r.Live {
		return r.runLive(ctx)
	}
	report, err := plugintest.Run(ctx, r.folder, plugintest.Options{Timeout: r.Timeout})
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to test the %s plugin", r.folder.Cloud.DisplayName)
	}
	return r.finish(report)
}

func (r *TestRunner) finish(report *plugintest.Report) error {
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
	if len(report.Review) > 0 {
		out.LogInfo("Check these, which the tests and rules don't show: %d", len(report.Review))
		for _, r := range report.Review {
			out.LogInfo("  %s", r)
		}
	}
}
