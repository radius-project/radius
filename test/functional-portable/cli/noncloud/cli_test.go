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

package resource_test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-retryablehttp"
	"github.com/radius-project/radius/pkg/cli/bicep"
	"github.com/radius-project/radius/pkg/cli/clients"
	"github.com/radius-project/radius/pkg/cli/cmd"
	"github.com/radius-project/radius/pkg/cli/cmd/radinit"
	"github.com/radius-project/radius/pkg/cli/connections"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/kubernetes"
	"github.com/radius-project/radius/pkg/cli/objectformats"
	"github.com/radius-project/radius/pkg/cli/recipepack"
	"github.com/radius-project/radius/pkg/cli/workspaces"
	"github.com/radius-project/radius/pkg/ucp/resources"

	"github.com/radius-project/radius/test/radcli"
	"github.com/radius-project/radius/test/rp"
	"github.com/radius-project/radius/test/step"
	"github.com/radius-project/radius/test/testutil"
	"github.com/radius-project/radius/test/validation"
	"github.com/stretchr/testify/require"
)

const (
	retries = 10

	// healthRequestTimeout bounds one health request. A port taken by another process can
	// accept the connection and never answer.
	healthRequestTimeout = 30 * time.Second

	// exposeAttempts is how many free ports the expose test tries.
	exposeAttempts = 3
)

func verifyCLIBasics(ctx context.Context, t *testing.T, test rp.RPTest) {
	options := rp.NewRPTestOptions(t)
	cli := radcli.NewCLI(t, options.ConfigFilePath)
	appName := test.Name
	containerName := "containera"
	if strings.EqualFold(appName, "kubernetes-cli-json") {
		containerName = "containera-json"
	}

	scope, err := resources.ParseScope(options.Workspace.Scope)
	require.NoError(t, err)

	t.Run("Validate rad application show", func(t *testing.T) {
		actualOutput, err := cli.ApplicationShow(ctx, appName)
		require.NoError(t, err)

		lines := strings.Split(actualOutput, "\n")
		require.GreaterOrEqual(t, len(lines), 2, "Actual output should have 2 lines")

		headers := strings.Fields(lines[0])
		require.Equal(t, "RESOURCE", headers[0], "First header should be RESOURCE")
		require.Equal(t, "TYPE", headers[1], "Second header should be TYPE")
		require.Equal(t, "GROUP", headers[2], "Third header should be GROUP")
		require.Equal(t, "STATE", headers[3], "Fourth header should be STATE")

		values := strings.Fields(lines[1])
		require.Equal(t, appName, values[0], "First value should be %s", appName)
		require.Equal(t, "Radius.Core/applications", values[1], "Second value should be Radius.Core/applications")
		require.Equal(t, scope.Name(), values[2], "Third value should be %s", scope.Name())
		require.Equal(t, "Succeeded", values[3], "Fourth value should be Succeeded")
	})

	t.Run("Validate rad resource list", func(t *testing.T) {
		output, err := cli.ResourceList(ctx, "Radius.Compute/containers", "")
		require.NoError(t, err)

		// Resource ordering can vary so we don't assert exact output.
		if strings.EqualFold(appName, "kubernetes-cli") {
			require.Regexp(t, `containera`, output)
			require.Regexp(t, `containerb`, output)
		} else {
			require.Regexp(t, `containera-json`, output)
			require.Regexp(t, `containerb-json`, output)
		}
	})

	t.Run("Validate rad resource show", func(t *testing.T) {
		actualOutput, err := cli.ResourceShow(ctx, "Radius.Compute/containers", containerName)
		require.NoError(t, err)

		lines := strings.Split(actualOutput, "\n")
		require.GreaterOrEqual(t, len(lines), 2, "Actual output should have 2 lines")

		headers := strings.Fields(lines[0])
		require.Equal(t, "RESOURCE", headers[0], "First header should be RESOURCE")
		require.Equal(t, "TYPE", headers[1], "Second header should be TYPE")
		require.Equal(t, "GROUP", headers[2], "Third header should be GROUP")
		require.Equal(t, "STATE", headers[3], "Fourth header should be STATE")

		values := strings.Fields(lines[1])
		require.Equal(t, containerName, values[0], "First value should be %s", containerName)
		require.Equal(t, "Radius.Compute/containers", values[1], "Second value should be Radius.Compute/containers")
		require.Equal(t, scope.Name(), values[2], "Third value should be %s", scope.Name())
		require.Equal(t, "Succeeded", values[3], "Fourth value should be Succeeded")
	})

	t.Run("Validate rad resource logs containers", func(t *testing.T) {
		output, err := cli.ResourceLogs(ctx, "Radius.Compute/containers", appName, containerName)
		require.NoError(t, err)

		// We don't want to be too fragile so we're not validating the logs in depth
		require.Contains(t, output, "Server running at http://localhost:3000")
	})

	t.Run("Validate rad resource expose Container", func(t *testing.T) {
		// We open a local port-forward and then make a request to it.
		expose := func(ctx context.Context, port int) (string, error) {
			output, err := cli.ResourceExpose(ctx, "Radius.Compute/containers", appName, containerName, port, 3000)
			t.Logf("ResourceExpose - output: %s", output)
			return output, err
		}
		checkHealth := func(ctx context.Context, port int) error {
			return getHealthEndpointOnLocalPort(ctx, t, retries, port, healthRequestTimeout)
		}
		exposeAndCheckHealth(ctx, t, exposeAttempts, GetAvailablePort, expose, checkHealth)
	})
}

// exposeT is the part of *testing.T that exposeAndCheckHealth uses, so a test can record its failures.
type exposeT interface {
	require.TestingT
	Logf(format string, args ...any)
}

// exposeAndCheckHealth runs expose on a free local port and checks the health endpoint through
// it. Another process can take the port after getPort releases it. rad then exits because it
// cannot listen, so the check stops and the next attempt uses a new port.
func exposeAndCheckHealth(
	ctx context.Context,
	t exposeT,
	attempts int,
	getPort func() (int, error),
	expose func(ctx context.Context, port int) (string, error),
	checkHealth func(ctx context.Context, port int) error,
) {
	for attempt := 1; ; attempt++ {
		port, err := getPort()
		require.NoError(t, err)

		exposeCtx, stopExpose := context.WithCancel(ctx)
		healthCtx, stopHealth := context.WithCancel(ctx)
		var output string
		var exposeErr error
		exited := make(chan struct{})
		go func() {
			defer close(exited)
			output, exposeErr = expose(exposeCtx, port)
			// Stop waiting for the health endpoint once rad has exited.
			stopHealth()
		}()

		healthErr := checkHealth(healthCtx, port)
		stopExpose()
		<-exited
		stopHealth()

		// Check for a taken port first: the process holding it may answer the health check.
		if strings.Contains(output, "unable to listen on any of the requested ports") {
			require.Less(t, attempt, attempts, "port %d was taken on every attempt; rad output: %s", port, output)
			t.Logf("port %d was taken before rad could listen on it; retrying with a new port", port)
			continue
		}
		require.NoError(t, healthErr, "health check failed on port %d; rad output: %s", port, output)
		// The error should be due to cancellation (we canceled the command).
		require.Equal(t, context.Canceled, exposeErr)
		return
	}
}

// callHealthEndpointOnLocalPort calls the magpie health endpoint '/healthz' with retries. It will fail the
// test if the exceed the number of retries without success.
func callHealthEndpointOnLocalPort(t *testing.T, retries int, port int) {
	require.NoError(t, getHealthEndpointOnLocalPort(t.Context(), t, retries, port, healthRequestTimeout))
}

// getHealthEndpointOnLocalPort calls the magpie health endpoint '/healthz' with retries and requires a
// 2xx response. It stops when ctx is canceled, and gives up on a single request after requestTimeout.
func getHealthEndpointOnLocalPort(ctx context.Context, t *testing.T, retries int, port int, requestTimeout time.Duration) error {
	healthzURL := fmt.Sprintf("http://localhost:%d/healthz", port)

	retryClient := retryablehttp.NewClient()
	retryClient.HTTPClient.Timeout = requestTimeout
	retryClient.RetryMax = retries
	retryClient.RetryWaitMin = 5 * time.Second
	retryClient.RetryWaitMax = 20 * time.Second
	retryClient.Backoff = retryablehttp.LinearJitterBackoff
	retryClient.RequestLogHook = func(_ retryablehttp.Logger, req *http.Request, retry int) {
		t.Logf("retry calling healthz endpoint %s, retry: %d", healthzURL, retry)
	}

	req, err := retryablehttp.NewRequestWithContext(ctx, http.MethodGet, healthzURL, nil)
	if err != nil {
		return err
	}
	resp, err := retryClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to connect to resource after %d retries: %w", retries, err)
	}
	defer resp.Body.Close()
	content, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	t.Logf("[response] %s", string(content))
	// Another process holding the port can answer with an error page.
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("health endpoint %s returned HTTP %d", healthzURL, resp.StatusCode)
	}
	return nil
}

func Test_Run_Logger(t *testing.T) {
	// rad run tests share the dashboard's local port 7007.
	// Will be used to cancel `rad run`
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	options := rp.NewRPTestOptions(t)

	template := "testdata/corerp-kubernetes-cli-run.bicep"
	applicationName := "cli-run-logger"

	cwd, err := os.Getwd()
	require.NoError(t, err)

	cli := radcli.NewCLI(t, options.ConfigFilePath)

	args := []string{
		"run",
		filepath.Join(cwd, template),
		"--application",
		applicationName,
		"--parameters",
		testutil.GetMagpieImage(),
	}

	// 'rad run' streams logs until canceled by the user. This is why we can't 'just' run the command in
	// the test, because we have to decide when to shut down.
	//
	// The challenge with this command is that we want to stream the log output as it comes out so we can find
	// the output we expect and shut down the test. We don't want to use a fixed timeout and make a test
	// that takes forever to run even on the happy path.
	cmd, heartbeat, description := cli.CreateCommand(ctx, args)

	// Read from stdout to get the logs.
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)

	err = cmd.Start()
	require.NoError(t, err)

	// Start heartbeat to trigger logging
	done := make(chan struct{})
	go heartbeat(done)

	// Read the text line-by-line while the command is running, but store it so we can report failures.
	output := bytes.Buffer{}
	scanner := bufio.NewScanner(stdout)
	scanner.Split(bufio.ScanLines)
	for scanner.Scan() {
		line := scanner.Text()
		output.WriteString(line)
		output.WriteString("\n")
		if strings.Contains(line, "hello from the streaming logs!") {
			cancel() // Stop the command, but keep reading to drain all output.
		}
	}

	// It's only safe to call wait when we've read all of the output.
	err = cmd.Wait()
	err = cli.ReportCommandResult(ctx, output.String(), description, err)

	// Now we can delete the application (before we report pass/fail)
	t.Run("delete application", func(t *testing.T) {
		// Create a new context since we canceled the outer one.
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)

		_, err := options.ManagementClient.DeleteApplication(ctx, applicationName, false)
		if err != nil && !clients.Is404Error(err) {
			require.NoErrorf(t, err, "failed to delete %s", applicationName)
		}
	})

	// We should have an error, but only because we canceled the context.
	require.Errorf(t, err, "rad run should have been canceled")
	require.Equal(t, err, ctx.Err(), "rad run should have been canceled")
}

func Test_Run_Portforward(t *testing.T) {
	// Will be used to cancel `rad run`
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	options := rp.NewRPTestOptions(t)

	template := "testdata/corerp-kubernetes-cli-run-portforward.bicep"
	applicationName := "cli-run-portforward"

	cwd, err := os.Getwd()
	require.NoError(t, err)

	cli := radcli.NewCLI(t, options.ConfigFilePath)

	args := []string{
		"run",
		filepath.Join(cwd, template),
		"--application",
		applicationName,
		"--parameters",
		testutil.GetMagpieImage(),
	}

	// 'rad run' streams logs until canceled by the user. This is why we can't 'just' run the command in
	// the test, because we have to decide when to shut down.
	//
	// The challenge with this command is that we want to stream the log output as it comes out so we can find
	// the output we expect and shut down the test. We don't want to use a fixed timeout and make a test
	// that takes forever to run even on the happy path.
	cmd, heartbeat, description := cli.CreateCommand(ctx, args)

	// Read from stdout to get the logs.
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)

	err = cmd.Start()
	require.NoError(t, err)

	// Start heartbeat to trigger logging
	done := make(chan struct{})
	go heartbeat(done)

	// Read the text line-by-line while the command is running, but store it so we can report failures.
	output := bytes.Buffer{}
	scanner := bufio.NewScanner(stdout)
	scanner.Split(bufio.ScanLines)

	dashboardRegex := regexp.MustCompile(`.* dashboard \[port-forward\] .* from localhost:(.*) -> ::.*`)
	appRegex := regexp.MustCompile(`.* k8s-cli-run-portforward \[port-forward\] .* from localhost:(.*) -> ::.*`)

	for scanner.Scan() {
		line := scanner.Text()
		output.WriteString(line)
		output.WriteString("\n")

		dashboardMatches := dashboardRegex.FindSubmatch([]byte(line))
		if len(dashboardMatches) == 2 {
			t.Log("found matching output", line)

			// Found the portforward local port.
			port, err := strconv.Atoi(string(dashboardMatches[1]))
			require.NoErrorf(t, err, "port is not an integer")
			t.Logf("found local port %d", port)
			require.Equal(t, 7007, port, "dashboard port should be 7007")
		}

		matches := appRegex.FindSubmatch([]byte(line))
		if len(matches) == 2 {
			t.Log("found matching output", line)

			// Found the portforward local port.
			port, err := strconv.Atoi(string(matches[1]))
			require.NoErrorf(t, err, "port is not an integer")
			t.Logf("found local port %d", port)
			callHealthEndpointOnLocalPort(t, retries, port)

			cancel() // Stop the command, but keep reading to drain all output.
		}
	}

	// It's only safe to call wait when we've read all of the output.
	err = cmd.Wait()
	err = cli.ReportCommandResult(ctx, output.String(), description, err)

	// Now we can delete the application (before we report pass/fail)
	t.Run("delete application", func(t *testing.T) {
		// Create a new context since we canceled the outer one.
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)

		_, err := options.ManagementClient.DeleteApplication(ctx, applicationName, false)
		if err != nil && !clients.Is404Error(err) {
			require.NoErrorf(t, err, "failed to delete %s", applicationName)
		}
	})

	// We should have an error, but only because we canceled the context.
	require.Errorf(t, err, "rad run should have been canceled")
	require.Equal(t, err, ctx.Err(), "rad run should have been canceled")
}

func Test_CLI(t *testing.T) {
	template := "testdata/corerp-kubernetes-cli.bicep"
	name := "kubernetes-cli"

	test := rp.NewRPTest(t, name, []rp.TestStep{
		{
			RPResources: &validation.RPResourceSet{
				Resources: []validation.RPResource{
					{
						Name: "kubernetes-cli",
						Type: validation.CoreApplicationsResource,
					},
					{
						Name: "containera",
						Type: validation.ComputeContainersResource,
						App:  "kubernetes-cli",
					},
					{
						Name: "containerb",
						Type: validation.ComputeContainersResource,
						App:  "kubernetes-cli",
					},
				},
			},
			K8sObjects: &validation.K8sObjectSet{
				Namespaces: map[string][]validation.K8sObject{
					"kubernetes-cli": {
						validation.NewK8sPodForResource(name, "containera"),
						validation.NewK8sPodForResource(name, "containerb"),
					},
				},
			},
			PostStepVerify: verifyCLIBasics,
		},
	})

	preSetup, previewEnvID := rp.NewPreviewEnvPreSetup(name, test.Options.Workspace.Scope, name)
	test.PreSetup = preSetup
	test.Steps[0].Executor = step.NewDeployExecutor(template, testutil.GetMagpieImage(), fmt.Sprintf("environment=%s", previewEnvID))

	test.Test(t)
}

func Test_CLI_JSON(t *testing.T) {
	template := "testdata/corerp-kubernetes-cli.json"
	name := "kubernetes-cli-json"

	test := rp.NewRPTest(t, name, []rp.TestStep{
		{
			RPResources: &validation.RPResourceSet{
				Resources: []validation.RPResource{
					{
						Name: "kubernetes-cli-json",
						Type: validation.CoreApplicationsResource,
					},
					{
						Name: "containera-json",
						Type: validation.ComputeContainersResource,
						App:  "kubernetes-cli-json",
					},
					{
						Name: "containerb-json",
						Type: validation.ComputeContainersResource,
						App:  "kubernetes-cli-json",
					},
				},
			},
			K8sObjects: &validation.K8sObjectSet{
				Namespaces: map[string][]validation.K8sObject{
					"kubernetes-cli-json": {
						validation.NewK8sPodForResource(name, "containera-json"),
						validation.NewK8sPodForResource(name, "containerb-json"),
					},
				},
			},
			PostStepVerify: verifyCLIBasics,
		},
	})

	preSetup, previewEnvID := rp.NewPreviewEnvPreSetup(name, test.Options.Workspace.Scope, name)
	test.PreSetup = preSetup
	test.Steps[0].Executor = step.NewDeployExecutor(template, testutil.GetMagpieImage(), fmt.Sprintf("environment=%s", previewEnvID))

	test.Test(t)
}

func Test_CLI_Delete(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	options := rp.NewRPTestOptions(t)
	appName := "kubernetes-cli-with-resources"
	appNameUnassociatedResources := "kubernetes-cli-with-unassociated-resources"
	appNameEmptyResources := "kubernetes-cli-empty-resources"

	cwd, err := os.Getwd()
	require.NoError(t, err)

	templateWithResources := "testdata/corerp-kubernetes-cli-with-resources.bicep"
	templateFilePathWithResources := filepath.Join(cwd, templateWithResources)

	templateWithResourcesUnassociated := "testdata/corerp-kubernetes-cli-with-unassociated-resources.bicep"
	templateFilePathWithResourcesUnassociated := filepath.Join(cwd, templateWithResourcesUnassociated)

	templateEmptyResources := "testdata/corerp-kubernetes-cli-app-empty-resources.bicep"
	templateFilePathEmptyResources := filepath.Join(cwd, templateEmptyResources)

	cli := radcli.NewCLI(t, options.ConfigFilePath)

	// Set up a preview environment with a Kubernetes namespace so the recipe-based
	// Radius.Compute/containers resources have somewhere to deploy.
	namespace := "kubernetes-cli-delete"
	envName := namespace + "-env"
	envID := fmt.Sprintf("%s/providers/Radius.Core/environments/%s", options.Workspace.Scope, envName)

	require.NoError(t, kubernetes.EnsureNamespace(ctx, options.K8sClient, namespace), "failed to create namespace")
	_, err = cli.EnvironmentCreatePreview(ctx, envName, "", namespace)
	require.NoError(t, err, "failed to create preview environment")
	t.Cleanup(func() {
		_, err := cli.EnvironmentDeletePreview(ctx, envName, "")
		if err != nil {
			t.Logf("failed to delete preview environment %s: %v", envName, err)
		}
	})

	envParam := fmt.Sprintf("environment=%s", envID)

	t.Run("Validate rad app delete with non empty resources", func(t *testing.T) {
		t.Logf("deploying %s from file %s", appName, templateWithResources)

		err = cli.Deploy(ctx, templateFilePathWithResources, "", "", testutil.GetMagpieImage(), envParam)
		require.NoErrorf(t, err, "failed to deploy %s", appName)

		validation.ValidateObjectsRunning(ctx, t, options.K8sClient, options.DynamicClient, validation.K8sObjectSet{
			Namespaces: map[string][]validation.K8sObject{
				namespace: {
					validation.NewK8sPodForResource(appName, "containera-app-with-resources"),
					validation.NewK8sPodForResource(appName, "containerb-app-with-resources"),
				},
			},
		})

		_, err = cli.ApplicationDelete(ctx, appName, "")
		require.NoErrorf(t, err, "failed to delete %s", appName)
	})

	t.Run("Validate rad app delete with empty resources", func(t *testing.T) {
		t.Logf("deploying %s from file %s", appNameEmptyResources, templateEmptyResources)

		err = cli.Deploy(ctx, templateFilePathEmptyResources, "", "", envParam)
		require.NoErrorf(t, err, "failed to deploy %s", appNameEmptyResources)

		_, err = cli.ApplicationDelete(ctx, appNameEmptyResources, "")
		require.NoErrorf(t, err, "failed to delete %s", appNameEmptyResources)
	})

	t.Run("Validate rad app delete with non existent app", func(t *testing.T) {
		_, err = cli.ApplicationDelete(ctx, appName, "")
		require.NoErrorf(t, err, "failed to delete %s", appName)
	})

	t.Run("Validate rad app delete with resources not associated with any application", func(t *testing.T) {
		t.Logf("deploying from file %s", templateWithResourcesUnassociated)

		err := cli.Deploy(ctx, templateFilePathWithResourcesUnassociated, "", "", testutil.GetMagpieImage(), envParam)
		require.NoErrorf(t, err, "failed to deploy %s", appNameUnassociatedResources)

		validation.ValidateObjectsRunning(ctx, t, options.K8sClient, options.DynamicClient, validation.K8sObjectSet{
			Namespaces: map[string][]validation.K8sObject{
				namespace: {
					validation.NewK8sPodForResource(appNameUnassociatedResources, "containerx"),
					validation.NewK8sPodForResource(appNameUnassociatedResources, "containery"),
				},
			},
		})

		//ignore response for tests
		_, err = options.ManagementClient.DeleteResource(ctx, "Radius.Compute/containers", "containery", false)
		require.NoErrorf(t, err, "failed to delete resource containery")
		err = DeleteAppWithoutDeletingResources(t, ctx, options, appNameUnassociatedResources)
		require.NoErrorf(t, err, "failed to delete application %s", appNameUnassociatedResources)

		t.Logf("deploying from file %s", templateEmptyResources)
		err = cli.Deploy(ctx, templateFilePathEmptyResources, "", "", envParam)
		require.NoErrorf(t, err, "failed to deploy %s", appNameEmptyResources)

		_, err = cli.ApplicationDelete(ctx, appNameEmptyResources, "")
		require.NoErrorf(t, err, "failed to delete %s", appNameEmptyResources)

		//ignore response for tests
		_, err = options.ManagementClient.DeleteResource(ctx, "Radius.Compute/containers", "containerx", false)
		require.NoErrorf(t, err, "failed to delete resource containerx")

	})
}

func Test_CLI_DeploymentParameters(t *testing.T) {
	template := "testdata/corerp-kubernetes-cli-parameters.bicep"
	name := "kubernetes-cli-params"

	registry, _ := testutil.SetDefault()
	parameterFilePath := testutil.WriteBicepParameterFile(t, map[string]any{"registry": registry})

	// corerp-kubernetes-cli-parameters.parameters.json uses ghcr.io/radius-project/dev as a registry parameter.
	// Use the specified tag only if the test uses ghcr.io/radius-project/dev registry. Otherwise, use latest tag.

	test := rp.NewRPTest(t, name, []rp.TestStep{
		{
			RPResources: &validation.RPResourceSet{
				Resources: []validation.RPResource{
					{
						Name: "kubernetes-cli-params",
						Type: validation.CoreApplicationsResource,
					},
					{
						Name: "containerc",
						Type: validation.ComputeContainersResource,
						App:  "kubernetes-cli-params",
					},
					{
						Name: "containerd",
						Type: validation.ComputeContainersResource,
						App:  "kubernetes-cli-params",
					},
				},
			},
			K8sObjects: &validation.K8sObjectSet{
				Namespaces: map[string][]validation.K8sObject{
					"kubernetes-cli-params": {
						validation.NewK8sPodForResource(name, "containerc"),
						validation.NewK8sPodForResource(name, "containerd"),
					},
				},
			},
		},
	})

	preSetup, previewEnvID := rp.NewPreviewEnvPreSetup(name, test.Options.Workspace.Scope, name)
	test.PreSetup = preSetup
	test.Steps[0].Executor = step.NewDeployExecutor(template, "@"+parameterFilePath, testutil.GetMagpieTag(), fmt.Sprintf("environment=%s", previewEnvID))

	test.Test(t)
}

func Test_CLI_version(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	options := rp.NewTestOptions(t)
	cli := radcli.NewCLI(t, options.ConfigFilePath)

	output, err := cli.Version(ctx)
	require.NoError(t, err)

	// Matching logic:
	//
	// Release: any word or number characters or hyphen or dot
	// Version: any work or number characters or hyphen or dot
	// Bicep: Semver
	// Commit: any lowercase word or number characters
	matcher := fmt.Sprintf(`RELEASE\s+VERSION\s+BICEP\s+COMMIT\s*([a-zA-Z0-9-\.]+)\s+([a-zA-Z0-9-\.]+)\s+(%s)\s+([a-z0-9]+)`, bicep.SemanticVersionRegex)
	expected := regexp.MustCompile(matcher)
	require.Regexp(t, expected, objectformats.TrimSpaceMulti(output))
}

func Test_CLI_Only_version(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	options := rp.NewTestOptions(t)
	cli := radcli.NewCLI(t, options.ConfigFilePath)

	output, err := cli.CliVersion(ctx)
	require.NoError(t, err)

	// Matching logic:
	//
	// Version: any work or number characters or hyphen or dot
	matcher := `([a-zA-Z0-9-\.]+)`
	expected := regexp.MustCompile(matcher)
	require.Regexp(t, expected, objectformats.TrimSpaceMulti(output))
}

// Test_InitCreateEnvironment runs the `rad init` environment step and checks that it creates a
// Radius.Core environment linked to the default recipe pack.
func Test_InitCreateEnvironment(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	options := rp.NewRPTestOptions(t)
	cli := radcli.NewCLI(t, options.ConfigFilePath)

	suffix := time.Now().Unix()
	envName := fmt.Sprintf("test-init-env-%d", suffix)
	envNamespace := fmt.Sprintf("test-init-env-ns-%d", suffix)

	t.Cleanup(func() {
		// The resource group is named after the environment; deleting it also deletes the environment.
		// Use a fresh context because t.Context() is cancelled before cleanup runs.
		if err := cli.GroupDelete(context.Background(), envName, radcli.DeleteOptions{Confirm: true}); err != nil { //nolint:usetesting
			t.Logf("failed to delete resource group %q: %v", envName, err)
		}
		deleteKubernetesNamespace(context.Background(), t, options, envNamespace) //nolint:usetesting
	})

	// Radius.Core requires the environment's namespace to exist.
	createKubernetesNamespace(ctx, t, options, envNamespace)

	runner := radinit.NewRunner(&framework.Impl{ConnectionFactory: connections.DefaultFactory})
	runner.UpdateEnvironmentOptions(true, envName, envNamespace)
	runner.Workspace = &workspaces.Workspace{
		Name: envName,
		Connection: map[string]any{
			"kind": workspaces.KindKubernetes,
		},
		Environment: fmt.Sprintf("/planes/radius/local/resourceGroups/%s/providers/Radius.Core/environments/%s", envName, envName),
		Scope:       fmt.Sprintf("/planes/radius/local/resourceGroups/%s", envName),
	}

	err := runner.CreateEnvironment(ctx)
	require.NoError(t, err)

	clientFactory, err := cmd.InitializeRadiusCoreClientFactory(ctx, runner.Workspace)
	require.NoError(t, err)

	environment, err := clientFactory.NewEnvironmentsClient().Get(ctx, runner.Workspace.Scope, envName, nil)
	require.NoError(t, err)
	require.NotNil(t, environment.Properties)
	require.NotNil(t, environment.Properties.Providers)
	require.NotNil(t, environment.Properties.Providers.Kubernetes)
	require.Equal(t, envNamespace, *environment.Properties.Providers.Kubernetes.Namespace)

	recipePacks := []string{}
	for _, pack := range environment.Properties.RecipePacks {
		recipePacks = append(recipePacks, *pack)
	}
	require.Equal(t, []string{recipepack.DefaultRecipePackID()}, recipePacks)

	_, err = clientFactory.NewRecipePacksClient().Get(ctx, recipepack.DefaultResourceGroupScope, recipepack.DefaultRecipePackResourceName, nil)
	require.NoError(t, err, "the default recipe pack should exist")
}

// GetAvailablePort attempts to find an available port on the localhost and returns it, or returns an error if it fails.
func GetAvailablePort() (int, error) {
	address, err := net.ResolveTCPAddr("tcp", "localhost:0")
	if err != nil {
		return 0, err
	}

	l, err := net.ListenTCP("tcp", address)
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// DeleteAppWithoutDeletingResources deletes only the application resource (non-cascading) so its
// resources remain, returning an error if one occurs.
func DeleteAppWithoutDeletingResources(t *testing.T, ctx context.Context, options rp.RPTestOptions, applicationName string) error {
	// Deleting the Radius.Core/applications resource directly removes only the application,
	// leaving its associated resources in place (unlike "rad app delete", which cascades).
	_, err := options.ManagementClient.DeleteResource(ctx, "Radius.Core/applications", applicationName, false)
	return err
}

func generateUniqueTag() string {
	timestamp := time.Now().Unix()
	random := rand.Intn(1000)
	tag := fmt.Sprintf("test-%d-%d", timestamp, random)
	return tag
}

// Test_BicepPublish validates that `rad bicep publish` pushes a Bicep file to the given OCI target.
// This previously ran as a subtest of the recipe CLI verification, which was removed along with the
// `rad recipe` commands. `rad bicep publish` is unaffected by that removal, so the coverage is kept
// here as a standalone test.
func Test_BicepPublish(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	options := rp.NewRPTestOptions(t)
	cli := radcli.NewCLI(t, options.ConfigFilePath)

	registry := strings.TrimPrefix(testutil.GetBicepRecipeRegistry(), "registry=")
	file := "../../../testrecipes/test-bicep-recipes/corerp-redis-recipe.bicep"
	target := fmt.Sprintf("br:%s/dev/test-bicep-recipes/redis-recipe:%s", registry, generateUniqueTag())

	output, err := cli.BicepPublish(ctx, file, target)
	require.NoError(t, err)
	require.Contains(t, output, "Successfully published")
}

func Test_RecipePack(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	options := rp.NewRPTestOptions(t)
	cli := radcli.NewCLI(t, options.ConfigFilePath)

	packName := "computeRecipePack"
	templatePath := "./testdata/corerp-recipe-pack-test.bicep"

	t.Run("deploy recipe pack", func(t *testing.T) {
		err := cli.Deploy(ctx, templatePath, "", "")
		require.NoError(t, err)
	})

	t.Run("verify recipe pack listed", func(t *testing.T) {
		output, err := cli.RecipePackList(ctx, "")
		require.NoError(t, err)
		require.Contains(t, output, packName)
	})

	t.Run("verify recipe pack show", func(t *testing.T) {
		output, err := cli.RecipePackShow(ctx, packName, "")
		require.NoError(t, err)
		require.Contains(t, output, packName)
	})

	t.Run("delete recipe pack", func(t *testing.T) {
		err := cli.Deploy(ctx, templatePath, "", "")
		require.NoError(t, err)

		output, err := cli.RecipePackList(ctx, "")
		require.NoError(t, err)

		require.Contains(t, output, packName)
		err = cli.RecipePackDelete(ctx, packName, radcli.DeleteOptions{Confirm: true})
		require.NoError(t, err)

		output, err = cli.RecipePackList(ctx, "")
		require.NoError(t, err)
		require.NotContains(t, output, packName)
	})
}

func Test_RadiusCoreEnv(t *testing.T) {
	// Finish before Test_RecipePack starts: both use computeRecipePack.
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	options := rp.NewRPTestOptions(t)
	cli := radcli.NewCLI(t, options.ConfigFilePath)
	packName := "computeRecipePack"
	templatePath := "./testdata/corerp-recipe-pack-test.bicep"

	t.Run("verify environment create/list/update/show/delete", func(t *testing.T) {
		err := cli.Deploy(ctx, templatePath, "", "")
		require.NoError(t, err)

		err = cli.GroupCreate(ctx, "test-group")
		require.NoError(t, err)

		// The environment needs its own namespace: namespaces are unique across the plane, and
		// the default namespace is already claimed by the install-time environment. Radius
		// requires the namespace to exist on the cluster before the environment can claim it.
		envNamespace := "env-test-update"
		createKubernetesNamespace(ctx, t, options, envNamespace)

		// ctx is derived from the parent test's context, which outlives this subtest's cleanup.
		// t.Context() would be wrong here: it is canceled just before cleanup functions run.
		t.Cleanup(func() {
			deleteKubernetesNamespace(ctx, t, options, envNamespace)
		})

		_, err = cli.EnvironmentCreatePreview(ctx, "env-test-update", "test-group", envNamespace)
		require.NoError(t, err)

		output, err := cli.EnvironmentListPreview(ctx, "test-group")
		require.NoError(t, err)
		require.Contains(t, output, "env-test-update")

		_, err = cli.EnvironmentUpdatePreview(ctx, "env-test-update", "test-group", "/planes/radius/local/resourcegroups/kind-radius/providers/Radius.Core/recipePacks/computeRecipePack", "")
		require.NoError(t, err)

		output, err = cli.EnvironmentShowPreview(ctx, "env-test-update", "test-group")
		require.NoError(t, err)
		require.Contains(t, output, packName)

		_, err = cli.EnvironmentDeletePreview(ctx, "env-test-update", "test-group")
		require.NoError(t, err)

		output, err = cli.EnvironmentListPreview(ctx, "test-group")
		require.NoError(t, err)
		require.NotContains(t, output, "env-test-update")

		err = cli.GroupDelete(ctx, "test-group", radcli.DeleteOptions{Confirm: true})
		require.NoError(t, err)
	})
}
