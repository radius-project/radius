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

package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/cmd/radinit"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/statearchive/factory"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func Test_VersionWithoutArchiveConfiguration(t *testing.T) {
	const childEnv = "RADIUS_TEST_VERSION_WITHOUT_ARCHIVE"
	if os.Getenv(childEnv) == "1" {
		configPath := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(configPath, []byte("{}"), 0o600))
		var stdout, stderr bytes.Buffer
		RootCmd.SetOut(&stdout)
		RootCmd.SetErr(&stderr)
		RootCmd.SetArgs([]string{"version", "--cli", "--output", "json", "--config", configPath})
		require.NoError(t, RootCmd.ExecuteContext(t.Context()))
		var actual map[string]any
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &actual))
		require.Contains(t, actual, "version")
		require.Contains(t, actual, "bicep")
		require.Empty(t, stderr.String())
		return
	}

	executable, err := os.Executable()
	require.NoError(t, err)
	for _, backend := range []string{"", "oci", "git", "unknown"} {
		t.Run("backend="+backend, func(t *testing.T) {
			t.Setenv(childEnv, "1")
			t.Setenv(factory.BackendEnvVar, backend)
			t.Setenv(factory.StateRegistryEnvVar, "")
			t.Setenv(factory.GraphRegistryEnvVar, "")
			// A new process exercises root initialization with the environment
			// already set, rather than reusing this test process's global command.
			cmd := exec.CommandContext(t.Context(), executable, "-test.run=^Test_VersionWithoutArchiveConfiguration$")
			result, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", result)
		})
	}
}

func Test_HandlePanic(t *testing.T) {
	var stdout, stderr bytes.Buffer
	RootCmd.SetOut(&stdout)
	RootCmd.SetErr(&stderr)
	t.Cleanup(func() {
		RootCmd.SetOut(nil)
		RootCmd.SetErr(nil)
	})

	defer func() {
		if r := recover(); r != nil {
			t.Fatal("handlePanic should recover and not propagate panic")
		}
	}()

	func() {
		defer handlePanic()
		panic("test panic")
	}()
	require.Empty(t, stdout.String())
	require.Contains(t, stderr.String(), "test panic")
}

func TestAuthCommandsRegistered(t *testing.T) {
	for _, path := range [][]string{{"auth", "whoami"}, {"auth", "status"}, {"auth", "access", "check"}} {
		t.Run(strings.Join(path, "/"), func(t *testing.T) {
			command, remaining, err := RootCmd.Find(path)
			require.NoError(t, err)
			require.Empty(t, remaining)
			require.Equal(t, path[len(path)-1], command.Name())
			require.NotNil(t, command.RunE)
			require.NotNil(t, command.Flags().Lookup("output"))
			require.NotNil(t, command.InheritedFlags().Lookup("workspace"))
			if command.Name() == "check" {
				for _, flag := range []string{"scope", "action", "target", "principal", "issuer"} {
					require.NotNil(t, command.Flags().Lookup(flag))
				}
			}
		})
	}
}

func Test_ConfigureOutput(t *testing.T) {
	t.Cleanup(func() { output.SetLogWriter(nil) })
	for _, localFlag := range []bool{false, true} {
		for _, format := range []string{output.FormatJson, " JSON ", output.FormatTable, output.FormatPlainText} {
			t.Run(fmt.Sprintf("local=%t/format=%s", localFlag, format), func(t *testing.T) {
				for _, flagArgs := range [][]string{nil, {"--output", format}, {"-o", format}, {"--output=" + format}} {
					var stdout, stderr bytes.Buffer
					writer := &output.OutputWriter{}
					root := &cobra.Command{Use: "rad"}
					root.SetOut(&stdout)
					root.SetErr(&stderr)
					root.PersistentPreRun = func(cmd *cobra.Command, args []string) {
						configureOutput(cmd, writer)
					}
					command := &cobra.Command{
						Use: "show",
						RunE: func(cmd *cobra.Command, args []string) error {
							writer.LogInfo("Before")
							if err := writer.WriteFormatted(format, struct {
								Name string `json:"name"`
							}{Name: "example"}, output.FormatterOptions{
								Columns: []output.Column{{Heading: "NAME", JSONPath: "{ .Name }"}},
							}); err != nil {
								return err
							}
							writer.LogInfo("After")
							return nil
						},
					}
					if localFlag {
						command.Flags().StringP("output", "o", format, "")
					} else {
						root.PersistentFlags().StringP("output", "o", format, "")
					}
					root.AddCommand(command)
					root.SetArgs(append([]string{"show"}, flagArgs...))
					require.NoError(t, root.ExecuteContext(t.Context()))
					if strings.EqualFold(strings.TrimSpace(format), output.FormatJson) {
						output.LogInfo("Legacy")
						var actual map[string]string
						require.NoError(t, json.Unmarshal(stdout.Bytes(), &actual))
						require.Equal(t, map[string]string{"name": "example"}, actual)
						require.Equal(t, "Before\nAfter\nLegacy\n", stderr.String())
					} else {
						require.Same(t, os.Stdout, output.LogWriter())
						require.Contains(t, stdout.String(), "Before\nNAME")
						require.Contains(t, stdout.String(), "example\nAfter\n")
						require.Empty(t, stderr.String())
					}
				}
			})
		}
	}
}

func Test_ConfigureOutput_InitIgnoresFormat(t *testing.T) {
	t.Cleanup(func() { output.SetLogWriter(nil) })
	for _, alias := range []string{"init", "initialize"} {
		for _, format := range []string{"json", "table", "plain-text", "", " JSON ", "xml"} {
			for _, flagName := range []string{"--output", "-o"} {
				for _, before := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/before=%t", alias, format, flagName, before), func(t *testing.T) {
						var stdout, stderr bytes.Buffer
						writer := &output.OutputWriter{}
						root := &cobra.Command{Use: "rad"}
						root.PersistentFlags().StringP("output", "o", output.DefaultFormat, "output format")
						root.PersistentPreRun = func(cmd *cobra.Command, args []string) {
							configureOutput(cmd, writer)
						}
						command, _ := radinit.NewCommand(&framework.Impl{})
						command.RunE = func(cmd *cobra.Command, args []string) error {
							require.True(t, cmd.Flags().Changed("output"))
							actual, err := cmd.Flags().GetString("output")
							require.NoError(t, err)
							require.Equal(t, format, actual)
							writer.LogInfo("Human-readable status")
							return nil
						}
						root.AddCommand(command)
						root.SetOut(&stdout)
						root.SetErr(&stderr)
						args := []string{alias, flagName, format}
						if before {
							args = []string{flagName, format, alias}
						}
						root.SetArgs(args)

						require.NoError(t, root.ExecuteContext(t.Context()))
						require.Equal(t, "Human-readable status\n", stdout.String())
						require.Empty(t, stderr.String())
						require.Same(t, os.Stdout, output.LogWriter())
						require.False(t, root.PersistentFlags().Lookup("output").Hidden)
					})
				}
			}
		}
	}
}

func Test_Execute_ErrorsUseStderr(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("{}"), 0o600))
	originalRoot, originalConfig := RootCmd, *ConfigHolder
	t.Cleanup(func() {
		RootCmd = originalRoot
		*ConfigHolder = originalConfig
	})
	ConfigHolder.ConfigFilePath = configPath

	tests := map[string]struct {
		err  error
		hint string
	}{
		"friendly":                              {err: clierrors.Message("Expected failure.")},
		"unexpected":                            {err: errors.New("unexpected failure")},
		"friendly 503 without code":             {err: clierrors.MessageWithCause(&azcore.ResponseError{StatusCode: http.StatusServiceUnavailable}, "Friendly failure.")},
		"friendly AuthorizationUnavailable":     {err: clierrors.MessageWithCause(&azcore.ResponseError{StatusCode: http.StatusServiceUnavailable, ErrorCode: "AuthorizationUnavailable"}, "Friendly failure."), hint: authorizationUnavailableHint},
		"health check AuthorizationUnavailable": {err: healthCheckErr(t, authorizationUnavailableBody), hint: authorizationUnavailableHint},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			RootCmd = &cobra.Command{
				Use:           "rad",
				SilenceErrors: true,
				SilenceUsage:  true,
				RunE: func(cmd *cobra.Command, args []string) error {
					return tt.err
				},
			}
			RootCmd.SetArgs([]string{})
			RootCmd.SetOut(&stdout)
			RootCmd.SetErr(&stderr)

			require.ErrorIs(t, Execute(), tt.err)
			require.Empty(t, stdout.String())
			require.Contains(t, stderr.String(), tt.err.Error())
			if tt.hint != "" {
				require.Contains(t, stderr.String(), tt.hint)
			} else {
				require.NotContains(t, stderr.String(), "Hint:")
			}
		})
	}
}

func Test_Execute_ConfigErrorUsesStderr(t *testing.T) {
	const childEnv = "RADIUS_TEST_CONFIG_ERROR_STDERR"
	if os.Getenv(childEnv) == "1" {
		configPath := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(configPath, []byte("invalid: ["), 0o600))
		RootCmd.SetArgs([]string{"version", "--cli", "--output", "json", "--config", configPath})
		_ = Execute()
		return
	}

	executable, err := os.Executable()
	require.NoError(t, err)
	t.Setenv(childEnv, "1")
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^Test_Execute_ConfigErrorUsesStderr$")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	var exitError *exec.ExitError
	require.ErrorAs(t, err, &exitError)
	require.Equal(t, 1, exitError.ExitCode())
	require.Empty(t, stdout.String())
	require.Contains(t, stderr.String(), "Error: failed to load config:")
}

func Test_prettyPrintRPError(t *testing.T) {
	err := fmt.Errorf("test error message")
	result := prettyPrintRPError(err)
	require.Equal(t, err.Error(), result)

	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "kubernetes-status",
			body: `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"access to the Radius API is forbidden","reason":"Forbidden","code":403}`,
		},
		{
			name: "empty-arm-error",
			body: `{"error":{"code":"","message":""}}`,
		},
		{
			name: "invalid-json",
			body: `not JSON`,
		},
		{
			name: "arm-error",
			body: `{"error":{"code":"Forbidden","message":"access denied","details":[{"code":"AuthorizationFailed","message":"missing permission"}]}}`,
			want: "{\n  \"code\": \"Forbidden\",\n  \"message\": \"access denied\",\n  \"details\": [\n    {\n      \"code\": \"AuthorizationFailed\",\n      \"message\": \"missing permission\"\n    }\n  ]\n}",
		},
		{
			name: "code-only",
			body: `{"error":{"code":"Forbidden"}}`,
			want: "{\n  \"code\": \"Forbidden\",\n  \"message\": \"\"\n}",
		},
		{
			name: "message-only",
			body: `{"error":{"message":"access denied"}}`,
			want: "{\n  \"code\": \"\",\n  \"message\": \"access denied\"\n}",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requestURL, err := url.Parse("https://localhost/apis/api.ucp.dev/v1alpha3/planes/radius/local/resourcegroups?api-version=2023-10-01-preview")
			require.NoError(t, err)
			responseErr := runtime.NewResponseError(&http.Response{
				Status:     "403 Forbidden",
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(tt.body)),
				Request:    &http.Request{Method: http.MethodGet, URL: requestURL},
			})

			// Format before calling Error() so the fallback must preserve the body itself.
			actual := prettyPrintRPError(responseErr)
			if tt.want != "" {
				require.Equal(t, tt.want, actual)
				return
			}

			require.Equal(t, responseErr.Error(), actual)
			require.Contains(t, actual, "RESPONSE 403: 403 Forbidden")
			expectedBody := tt.body
			if json.Valid([]byte(tt.body)) {
				var formatted bytes.Buffer
				require.NoError(t, json.Indent(&formatted, []byte(tt.body), "", "  "))
				expectedBody = formatted.String()
			}
			require.Contains(t, actual, expectedBody)
		})
	}
}

func Test_prettyPrintJSON(t *testing.T) {
	t.Run("formats JSON correctly", func(t *testing.T) {
		obj := map[string]string{"key": "value"}
		result, err := prettyPrintJSON(obj)
		require.NoError(t, err)
		require.Contains(t, result, "key")
		require.Contains(t, result, "value")
		require.Contains(t, result, "\n")
	})

	t.Run("handles invalid JSON", func(t *testing.T) {
		invalidObj := make(chan int)
		_, err := prettyPrintJSON(invalidObj)
		require.Error(t, err)
	})

	t.Run("formats complex objects", func(t *testing.T) {
		obj := map[string]any{
			"nested": map[string]string{"inner": "value"},
			"array":  []string{"a", "b", "c"},
		}
		result, err := prettyPrintJSON(obj)
		require.NoError(t, err)
		require.Contains(t, result, "nested")
		require.Contains(t, result, "inner")
		require.Contains(t, result, "array")
	})
}

func Test_AppCommands_RegisteredWithoutPreview(t *testing.T) {
	testcases := []struct {
		command string
		flags   []string
	}{
		{command: "delete", flags: []string{"workspace", "group", "application", "yes", "force"}},
		{command: "graph", flags: []string{"workspace", "group", "application", "output", "include-icons"}},
		{command: "list", flags: []string{"workspace", "group", "output"}},
		{command: "show", flags: []string{"workspace", "group", "application", "output"}},
		{command: "status", flags: []string{"workspace", "group", "application", "output"}},
	}

	for _, tc := range testcases {
		t.Run(tc.command, func(t *testing.T) {
			cmd, _, err := RootCmd.Find([]string{"app", tc.command})
			require.NoError(t, err)
			require.Equal(t, tc.command, cmd.Name())

			require.Nil(t, cmd.Flags().Lookup("preview"), "rad app %s must not expose --preview", tc.command)
			for _, flag := range tc.flags {
				require.NotNilf(t, cmd.Flags().Lookup(flag), "rad app %s must expose --%s", tc.command, flag)
			}
		})
	}
}

func Test_EnvCommands_RegisteredWithoutPreview(t *testing.T) {
	testcases := []struct {
		command string
		flags   []string
	}{
		{command: "create", flags: []string{"workspace", "group", "kubernetes-namespace", "namespace", "recipe-packs", "recipe-pack-group", "azure-subscription-id", "azure-resource-group", "aws-region", "aws-account-id"}},
		{command: "delete", flags: []string{"workspace", "group", "environment", "yes", "force", "output"}},
		{command: "list", flags: []string{"workspace", "group", "output"}},
		{command: "show", flags: []string{"workspace", "group", "environment", "output"}},
		{command: "switch", flags: []string{"workspace", "environment"}},
		{command: "update", flags: []string{"workspace", "group", "environment", "kubernetes-namespace", "namespace", "clear-kubernetes", "recipe-packs", "recipe-pack-group", "azure-subscription-id", "azure-resource-group", "clear-azure", "aws-region", "aws-account-id", "clear-aws"}},
	}

	for _, tc := range testcases {
		t.Run(tc.command, func(t *testing.T) {
			cmd, _, err := RootCmd.Find([]string{"env", tc.command})
			require.NoError(t, err)
			require.Equal(t, tc.command, cmd.Name())

			require.Nil(t, cmd.Flags().Lookup("preview"), "rad env %s must not expose --preview", tc.command)
			for _, flag := range tc.flags {
				require.NotNilf(t, cmd.Flags().Lookup(flag), "rad env %s must expose --%s", tc.command, flag)
			}
		})
	}
}

// Test_InitAndWorkspaceCreate_RegisteredWithoutPreview checks that `rad init` and
// `rad workspace create` have no --preview flag and define every flag their runners read.
func Test_InitAndWorkspaceCreate_RegisteredWithoutPreview(t *testing.T) {
	testcases := []struct {
		args  []string
		name  string
		flags []string
	}{
		{args: []string{"init"}, name: "initialize", flags: []string{"full", "set", "set-file", "output"}},
		{args: []string{"workspace", "create"}, name: "create", flags: []string{"workspace", "group", "environment", "force", "context"}},
	}

	for _, tc := range testcases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			cmd, _, err := RootCmd.Find(tc.args)
			require.NoError(t, err)
			require.Equal(t, tc.name, cmd.Name())

			require.Nil(t, cmd.Flags().Lookup("preview"), "rad %s must not expose --preview", strings.Join(tc.args, " "))
			for _, flag := range tc.flags {
				require.NotNilf(t, cmd.Flags().Lookup(flag), "rad %s must expose --%s", strings.Join(tc.args, " "), flag)
			}
			if tc.name == "initialize" {
				require.True(t, cmd.Flags().Lookup("output").Hidden, "initialization only accepts output for compatibility")
			}
		})
	}
}

func Test_ResourceList_RegisteredWithoutPreview(t *testing.T) {
	listCmd, _, err := RootCmd.Find([]string{"resource", "list"})
	require.NoError(t, err)
	require.Equal(t, "list", listCmd.Name())
	require.Nil(t, listCmd.Flags().Lookup("preview"), "rad resource list must not expose --preview")
	for _, flag := range []string{"application", "environment", "group", "output", "workspace"} {
		require.NotNilf(t, listCmd.Flags().Lookup(flag), "rad resource list must expose --%s", flag)
	}
}

// Test_ResourceExposeAndLogs_RegisteredWithoutPreview checks that `rad resource expose` and
// `rad resource logs` have no --preview flag and define every flag their RunE reads.
func Test_ResourceExposeAndLogs_RegisteredWithoutPreview(t *testing.T) {
	testcases := []struct {
		command string
		flags   []string
	}{
		{command: "expose", flags: []string{"workspace", "group", "application", "type", "resource", "port", "remote-port", "replica"}},
		{command: "logs", flags: []string{"workspace", "group", "application", "follow", "container"}},
	}

	for _, tc := range testcases {
		t.Run(tc.command, func(t *testing.T) {
			cmd, _, err := RootCmd.Find([]string{"resource", tc.command})
			require.NoError(t, err)
			require.Equal(t, tc.command, cmd.Name())

			require.Nil(t, cmd.Flag("preview"), "rad resource %s must not expose --preview", tc.command)
			for _, flag := range tc.flags {
				require.NotNilf(t, cmd.Flag(flag), "rad resource %s must expose --%s", tc.command, flag)
			}
		})
	}
}

// Test_Deploy_RegisteredWithoutPreview checks that `rad deploy` has no --preview flag and defines
// every flag its runner reads.
func Test_Deploy_RegisteredWithoutPreview(t *testing.T) {
	deployCmd, _, err := RootCmd.Find([]string{"deploy"})
	require.NoError(t, err)
	require.Equal(t, "deploy", deployCmd.Name())
	require.Nil(t, deployCmd.Flags().Lookup("preview"), "rad deploy must not expose --preview")
	for _, flag := range []string{"workspace", "group", "environment", "application", "parameters"} {
		require.NotNilf(t, deployCmd.Flags().Lookup(flag), "rad deploy must expose --%s", flag)
	}
}

// authorizationUnavailableBody is the ARM error UCP returns while it cannot
// authorize a request.
const authorizationUnavailableBody = `{"error":{"code":"AuthorizationUnavailable","message":"execution isolation readiness is unavailable"}}`

// healthCheckErr returns the error sdk.TestConnection reports, which
// workspace.Connect returns unwrapped, for a server answering 503 with body.
func healthCheckErr(t *testing.T, body string) error {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	connection, err := sdk.NewDirectConnection(server.URL)
	require.NoError(t, err)
	return sdk.TestConnection(t.Context(), connection)
}

// Test_HealthCheckErrorText covers the text rad prints for a failed health
// check: an ARM error names its code and message, and only a code-less
// response keeps the generic description.
func Test_HealthCheckErrorText(t *testing.T) {
	t.Parallel()

	armErr := healthCheckErr(t, authorizationUnavailableBody)
	require.Equal(t, "The Radius API status check failed with status code 503 and error code AuthorizationUnavailable: execution isolation readiness is unavailable", prettyPrintRPError(armErr))

	codeless := prettyPrintRPError(healthCheckErr(t, `{"kind":"Status","code":503}`))
	require.True(t, strings.HasPrefix(codeless, "An unknown error was returned while testing Radius API status:\nStatus Code: 503\n"), codeless)
	require.True(t, strings.HasSuffix(codeless, "Response Body:\n{\"kind\":\"Status\",\"code\":503}\n"), codeless)
}

func Test_ErrorHint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "aggregator 503 without code", err: fmt.Errorf("delete: %w", &azcore.ResponseError{StatusCode: http.StatusServiceUnavailable})},
		{name: "health check 503 without code", err: healthCheckErr(t, `{"kind":"Status","code":503}`)},
		{name: "health check 503 AuthorizationUnavailable", err: healthCheckErr(t, authorizationUnavailableBody), want: authorizationUnavailableHint},
		{name: "wrapped 503 AuthorizationUnavailable", err: fmt.Errorf("deploy: %w", &azcore.ResponseError{StatusCode: http.StatusServiceUnavailable, ErrorCode: "AuthorizationUnavailable"}), want: authorizationUnavailableHint},
		{name: "health check 503 with other ARM code", err: healthCheckErr(t, `{"error":{"code":"ServiceUnavailable","message":"busy"}}`)},
		{name: "AuthorizationUnavailable with other status", err: &azcore.ResponseError{StatusCode: http.StatusForbidden, ErrorCode: "AuthorizationUnavailable"}},
		{name: "other status", err: &azcore.ResponseError{StatusCode: http.StatusInternalServerError}},
		{name: "not a response error", err: errors.New("boom")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, errorHint(tt.err))
		})
	}
}
