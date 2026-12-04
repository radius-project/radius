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

package helm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/radius-project/radius/pkg/cli/clierrors"
	clikubernetes "github.com/radius-project/radius/pkg/cli/kubernetes"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/retry"
	goretry "github.com/sethvargo/go-retry"
	helm "helm.sh/helm/v4/pkg/action"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/cli"
	"helm.sh/helm/v4/pkg/registry"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote/errcode"
)

const (
	helmDriverSecret = "secret"

	// chartRepositoryPullRequests is the number of requests that one attempt to pull a chart from a chart
	// repository makes, one after the other: one for the repository index and one for the chart archive.
	chartRepositoryPullRequests = 2
)

// A chart pull retries transient failures, including requests that time out. Each request and each attempt
// has a timeout, and attempts start only within the retry window, so a pull ends within chartPullRetryWindow
// plus chartPullAttemptTimeout. Tests can shorten the timeouts and the window.
var (
	// chartPullRequestTimeout bounds each request of a chart pull, including redirects and reading the
	// response. It is much shorter than Helm's default of two minutes, so that the retry window fits several
	// attempts that end with a request timeout.
	chartPullRequestTimeout = 30 * time.Second

	// chartPullRetryWindow is how long after its first attempt a chart pull can start another attempt. It fits
	// three attempts that each take the whole attempt timeout.
	chartPullRetryWindow = 3 * time.Minute

	// helmChartPullBackoff returns the backoff for one chart pull. Tests can replace it.
	helmChartPullBackoff = newChartPullBackoff

	// logChartPull shows the user that a chart pull is retrying. Tests can replace it.
	logChartPull = output.LogInfo
)

// chartPullAttemptTimeout returns how long one attempt to pull a chart can take. An attempt to pull from a
// chart repository makes chartRepositoryPullRequests requests. An attempt to pull from an OCI registry makes
// a varying number of token, tag, manifest, and blob requests, so its requests share this deadline.
func chartPullAttemptTimeout() time.Duration {
	return chartRepositoryPullRequests * chartPullRequestTimeout
}

// newChartPullBackoff waits one second before the first retry and doubles the delay up to ten seconds, with
// 10% jitter. It allows at most ten retries. The pull's retryer limits them to chartPullRetryWindow.
func newChartPullBackoff() goretry.Backoff {
	b := goretry.NewExponential(time.Second)
	b = goretry.WithCappedDuration(10*time.Second, b)
	b = goretry.WithJitterPercent(10, b)
	return goretry.WithMaxRetries(10, b)
}

// Helm's HTTP getter returns status failures as plain errors, not typed errors.
var transientHelmHTTPError = regexp.MustCompile(`^failed to fetch (https?://\S+) : (408|429|500|502|503|504|618)( .*)?$`)

// ChartOptions describes the options for a Helm chart.
type ChartOptions struct {
	// Disabled specifies whether the chart should be disabled.
	// Setting this to true will skip the chart installation.
	Disabled bool

	// Target namespace for deployment
	Namespace string

	// ReleaseName specifies the release name for the helm chart.
	ReleaseName string

	// ChartRepo specifies the helm chart repository.
	ChartRepo string

	// Reinstall specifies whether to reinstall the chart (helm upgrade).
	Reinstall bool

	// ChartPath specifies an override for the chart location.
	ChartPath string

	// ChartVersion specifies the chart version.
	ChartVersion string

	// SetArgs specifies as set of additional "values" to pass to helm. These are specified using the command-line syntax accepted
	// by helm, in the order they appear on the command line (last one wins).
	SetArgs []string

	// SetFileArgs specifies as set of additional "values" from file to pass it to helm.
	SetFileArgs []string

	// Wait specifies whether to wait for the chart to be ready.
	Wait bool

	// Timeout specifies how long to wait for the chart's resources to become ready.
	// Only meaningful when Wait is true. The zero value means DefaultInstallTimeout.
	Timeout time.Duration
}

// HelmAction is an interface for performing actions on Helm charts.
type HelmAction interface {
	// HelmChartFromContainerRegistry downloads a helm chart (using helm pull) from a container registry and returns the chart object.
	HelmChartFromContainerRegistry(ctx context.Context, version string, config *helm.Configuration, repoUrl string, releaseName string) (*chart.Chart, error)

	// ApplyHelmChart checks if a Helm chart is already installed, and if not, installs it or upgrades it if the "Reinstall" option is set.
	// The vals map carries the user-supplied overrides to apply on top of the chart's defaults.
	ApplyHelmChart(kubeContext string, helmChart *chart.Chart, helmConf *helm.Configuration, options ChartOptions, vals map[string]any) error

	// QueryRelease checks to see if a release is deployed to a namespace for a given kubecontext.
	// Returns a bool indicating if the release is deployed, the version of the release, and an error if one occurs.
	QueryRelease(kubeContext, releaseName, namespace string) (bool, string, error)

	// GetPreviousReleaseVersion gets the version of the last deployed or superseded release.
	// This is useful during upgrades to get the actual running version rather than the pending upgrade version.
	GetPreviousReleaseVersion(kubeContext, releaseName, namespace string) (string, error)

	// LoadChart loads a helm chart from the specified path and returns the chart object.
	LoadChart(chartPath string) (*chart.Chart, error)
}

type HelmActionImpl struct {
	HelmClient HelmClient
}

var _ HelmAction = &HelmActionImpl{}

func NewHelmAction(helmClient HelmClient) *HelmActionImpl {
	return &HelmActionImpl{HelmClient: helmClient}
}

func (helmAction *HelmActionImpl) HelmChartFromContainerRegistry(ctx context.Context, version string, config *helm.Configuration, repoUrl string, releaseName string) (*chart.Chart, error) {
	root, err := createTempDir()
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)

	// The download directory must contain only the pulled chart (see locateChartFile), so the
	// pull's private Helm state lives in a sibling directory.
	dir := filepath.Join(root, "chart")
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, fmt.Errorf("error creating chart download dir: %w", err)
	}
	stateDir := filepath.Join(root, "helm")

	pullopts := []helm.PullOpt{
		helm.WithConfig(config),
		func(p *helm.Pull) {
			p.Settings = newChartPullSettings(stateDir)
			p.DestDir = dir
		},
	}

	// If version isn't set, it will use the latest version.
	if version != "" {
		pullopts = append(pullopts, func(p *helm.Pull) {
			p.Version = version
		})
	} else {
		// Support prerelease builds when the version is unspecified. We always specify
		// the version for a release build.
		pullopts = append(pullopts, func(p *helm.Pull) {
			p.Devel = true
		})
	}

	var chartRef string

	oci := registry.IsOCI(repoUrl)
	if !oci {
		// For non-OCI registries (like contour), we need to set the repo URL
		// to the registry URL. The chartRef is the release name.
		// ex.
		// pull.RepoURL = https://projectcontour.github.io/helm-charts
		// pull.Run("contour")
		pullopts = append(pullopts, func(p *helm.Pull) {
			p.RepoURL = repoUrl
		})
		chartRef = releaseName
	} else {
		// For OCI registries (like radius), we will use the
		// repo URL + the releaseName as the chartRef.
		// ex.
		// pull.Run("oci://ghcr.io/radius-project/helm-chart/radius")
		chartRef = fmt.Sprintf("%s/%s", repoUrl, releaseName)
	}

	// A pull can take minutes when it retries, so each retry tells the user why the previous attempt failed.
	var attempt int
	var attemptErr error
	backoff := reportRetries(helmChartPullBackoff(), func() {
		logChartPull("Downloading the %s chart failed (attempt %d), retrying: %v", releaseName, attempt, attemptErr)
	})
	retryer := retry.NewRetryer(&retry.RetryConfig{BackoffStrategy: backoff, MaxDuration: chartPullRetryWindow})
	err = retryer.RetryFunc(ctx, func(context.Context) error {
		attempt++
		attemptOpts := pullopts
		if oci {
			// Each attempt needs a registry client with its own deadline. The pull gets a configuration of
			// its own, so that config doesn't keep the client after its deadline.
			registryClient, err := newChartPullRegistryClient(chartPullRequestTimeout, time.Now().Add(chartPullAttemptTimeout()))
			if err != nil {
				return err
			}
			attemptOpts = append(slices.Clip(pullopts), helm.WithConfig(&helm.Configuration{RegistryClient: registryClient}))
		}

		_, err := helmAction.HelmClient.RunHelmPull(attemptOpts, chartRef)
		if err != nil && isTransientHelmChartError(err) {
			attemptErr = err
			return retry.RetryableError(err)
		}
		return err
	})
	if err != nil {
		// Error handling for a specific case where credentials are stale.
		// This happens for ghcr in particular because ghcr does not use
		// subdomains - the scope of a login is all of ghcr.io.
		// https://github.com/helm/helm/issues/12584
		if isHelmGHCR403Error(err) {
			return nil, clierrors.Message("received 403 unauthorized when downloading helm chart from the registry. you may want to perform a `docker logout ghcr.io` and re-try the command")
		}

		return nil, clierrors.MessageWithCause(err, "error downloading helm chart from the registry for version: %s, release name: %s", version, releaseName)
	}

	chartPath, err := locateChartFile(dir)
	if err != nil {
		return nil, err
	}

	return helmAction.LoadChart(chartPath)
}

func isTransientHelmChartError(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}

	if respErr, ok := errors.AsType[*errcode.ErrorResponse](err); ok {
		return isTransientHelmStatus(respErr.StatusCode)
	}

	if dnsErr, ok := errors.AsType[*net.DNSError](err); ok {
		return dnsErr.IsTimeout || dnsErr.IsTemporary
	}

	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return true
	}

	if isTransientHelmSocketError(err) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}

	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		match := transientHelmHTTPError.FindStringSubmatch(cause.Error())
		if match != nil && (match[2] != "618" || githubReleaseAssetURL.MatchString(match[1])) {
			return true
		}
	}
	return false
}

func isTransientHelmStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func (helmAction *HelmActionImpl) ApplyHelmChart(kubeContext string, helmChart *chart.Chart, helmConf *helm.Configuration, options ChartOptions, vals map[string]any) error {
	_, _, err := helmAction.applyHelmChartRelease(context.Background(), kubeContext, helmChart, helmConf, options, vals)
	return err
}

// applyHelmChartRelease is ApplyHelmChart that also reports whether Helm applied the chart, which it does not when
// the chart is installed and Reinstall is not set, and returns the release Helm applied, or nil when it applied none.
func (helmAction *HelmActionImpl) applyHelmChartRelease(ctx context.Context, kubeContext string, helmChart *chart.Chart, helmConf *helm.Configuration, options ChartOptions, vals map[string]any) (bool, *releasev1.Release, error) {
	chartInstalled, _, err := helmAction.QueryRelease(kubeContext, options.ReleaseName, options.Namespace)
	if err != nil {
		return false, nil, fmt.Errorf("failed to query Helm release, err: %w", err)
	}
	// Helm does not take the caller's context, so stop here when it was canceled during the lookup.
	if err := ctx.Err(); err != nil {
		return false, nil, err
	}

	if !chartInstalled {
		rel, err := helmAction.HelmClient.RunHelmInstall(helmConf, helmChart, vals, options.ReleaseName, options.Namespace, options.Wait, options.Timeout, nil)
		if err != nil {
			return false, nil, fmt.Errorf("failed to run Helm install, err: %w", err)
		}
		return true, rel, nil
	}
	if !options.Reinstall {
		return false, nil, nil
	}
	// Reinstall path is used during `rad install kubernetes --reinstall`. Preserve the
	// previously-stored user values by default (ResetThenReuseValues) so that re-runs
	// don't silently revert non-default settings.
	rel, err := helmAction.HelmClient.RunHelmUpgrade(helmConf, helmChart, vals, options.ReleaseName, options.Namespace, options.Wait, true, options.Timeout)
	if err != nil {
		return false, nil, fmt.Errorf("failed to run Helm upgrade, err: %w", err)
	}
	return true, rel, nil
}

func (helmAction *HelmActionImpl) QueryRelease(kubeContext, releaseName, namespace string) (bool, string, error) {
	release, err := helmAction.getRelease(kubeContext, releaseName, namespace)
	if err != nil || release == nil {
		return false, "", err
	}
	version, err := releaseAppVersion(release)
	return err == nil, version, err
}

// queryReleaseValues is QueryRelease that also returns the user-supplied values Helm upgrade will reuse.
func (helmAction *HelmActionImpl) queryReleaseValues(kubeContext, releaseName, namespace string) (bool, string, map[string]any, error) {
	installed, version, baseline, err := helmAction.queryReleaseBaseline(kubeContext, releaseName, namespace)
	if baseline == nil {
		return installed, version, nil, err
	}
	return installed, version, baseline.Config, err
}

// queryReleaseBaseline returns the chart and Config from the same revision Helm reuses.
func (helmAction *HelmActionImpl) queryReleaseBaseline(kubeContext, releaseName, namespace string) (bool, string, *releasev1.Release, error) {
	release, err := helmAction.getRelease(kubeContext, releaseName, namespace)
	if err != nil || release == nil {
		return false, "", nil, err
	}
	version, err := releaseAppVersion(release)
	if err != nil {
		return false, "", nil, err
	}

	// Helm upgrade reuses the latest revision's values when it is deployed. Otherwise it reuses the latest
	// deployed revision, falling back to the latest revision when none is deployed. A nil Info is treated as
	// deployed so the history lookup only happens after a failed or pending revision.
	if release.Info == nil || release.Info.Status == releasecommon.StatusDeployed {
		return true, version, release, nil
	}
	helmConf, err := initHelmConfig(&genericclioptions.ConfigFlags{Namespace: &namespace, Context: &kubeContext})
	if err != nil {
		return false, "", nil, fmt.Errorf("failed to get helm config, err: %w", err)
	}
	history, err := helmAction.HelmClient.RunHelmHistory(helmConf, releaseName)
	if err != nil {
		return false, "", nil, fmt.Errorf("failed to get helm history for release %s in namespace %s (context: %s): %w", releaseName, namespace, clikubernetes.KubeContextName(kubeContext), err)
	}
	return true, version, reusedRelease(release, history), nil
}

// reusedRelease applies Helm upgrade's release selection to history, which is in ascending revision order.
func reusedRelease(latest *releasev1.Release, history []*releasev1.Release) *releasev1.Release {
	for _, rel := range slices.Backward(history) {
		if rel.Info != nil && rel.Info.Status == releasecommon.StatusDeployed {
			return rel
		}
	}
	return latest
}

func releaseAppVersion(release *releasev1.Release) (string, error) {
	if release.Chart == nil || release.Chart.Metadata == nil {
		return "", fmt.Errorf("failed to get chart version for release: %s (chart or metadata is nil)", release.Name)
	}
	return release.Chart.Metadata.AppVersion, nil
}

// getRelease returns the named release, or nil when it is not installed.
func (helmAction *HelmActionImpl) getRelease(kubeContext, releaseName, namespace string) (*releasev1.Release, error) {
	flags := genericclioptions.ConfigFlags{
		Namespace: &namespace,
		Context:   &kubeContext,
	}

	helmConf, err := initHelmConfig(&flags)
	if err != nil {
		return nil, fmt.Errorf("failed to get helm config, err: %w", err)
	}

	release, err := helmAction.HelmClient.RunHelmGet(helmConf, releaseName)
	if errors.Is(err, driver.ErrReleaseNotFound) {
		// Release not found is not an error - it just means it's not installed
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("failed to run helm get for release %s in namespace %s (context: %s): %w", releaseName, namespace, clikubernetes.KubeContextName(kubeContext), err)
	}

	return release, nil
}

// loadChart initializes Helm for the chart's namespace and loads the chart from ChartPath or its repository.
func loadChart(ctx context.Context, helmAction HelmAction, options ChartOptions, kubeContext string) (*chart.Chart, *helm.Configuration, error) {
	flags := genericclioptions.ConfigFlags{
		Namespace: &options.Namespace,
		Context:   &kubeContext,
	}

	helmConf, err := initHelmConfig(&flags)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get Helm config, err: %w", err)
	}

	var helmChart *chart.Chart
	if options.ChartPath == "" {
		helmChart, err = helmAction.HelmChartFromContainerRegistry(ctx, options.ChartVersion, helmConf, options.ChartRepo, options.ReleaseName)
	} else {
		helmChart, err = helmAction.LoadChart(options.ChartPath)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load Helm chart, err: %w", err)
	}

	return helmChart, helmConf, nil
}

func (helmAction *HelmActionImpl) GetPreviousReleaseVersion(kubeContext, releaseName, namespace string) (string, error) {
	flags := genericclioptions.ConfigFlags{
		Namespace: &namespace,
		Context:   &kubeContext,
	}

	helmConf, err := initHelmConfig(&flags)
	if err != nil {
		return "", fmt.Errorf("failed to get helm config, err: %w", err)
	}

	// Get release history
	releases, err := helmAction.HelmClient.RunHelmHistory(helmConf, releaseName)
	if err != nil {
		return "", fmt.Errorf("failed to get helm history for release %s in namespace %s (context: %s): %w", releaseName, namespace, clikubernetes.KubeContextName(kubeContext), err)
	}

	// Find the most recent deployed or superseded release
	// We iterate from the end (newest) to find the last stable release
	for _, rel := range slices.Backward(releases) {

		if rel.Info != nil && (rel.Info.Status == releasecommon.StatusDeployed || rel.Info.Status == releasecommon.StatusSuperseded) {
			if rel.Chart != nil && rel.Chart.Metadata != nil {
				version := rel.Chart.Metadata.AppVersion

				return version, nil
			}
		}
	}

	return "", fmt.Errorf("no deployed or superseded release found for %s", releaseName)
}

func (helmAction *HelmActionImpl) LoadChart(chartPath string) (*chart.Chart, error) {
	return helmAction.HelmClient.LoadChart(chartPath)
}

// initHelmConfig initializes a helm configuration object and sets the backend storage driver to use kubernetes secrets,
// returning the configuration object and an error if one occurs.
func initHelmConfig(flags *genericclioptions.ConfigFlags) (*helm.Configuration, error) {
	// An unnamed context lets Helm detect in-cluster config.
	if flags.Context != nil && clikubernetes.IsUnnamedKubeContext(*flags.Context) {
		if _, err := clikubernetes.SelectKubeContext(*flags.Context); err != nil {
			return nil, err
		}
		flags.Context = nil
	}

	hc := helm.Configuration{}
	// helmDriver is "secret" to make the backend storage driver
	// use kubernetes secrets.
	err := hc.Init(flags, *flags.Namespace, helmDriverSecret)

	return &hc, err
}

// newChartPullSettings returns Helm settings for a single chart pull. They keep the other cli.New()
// defaults, such as the plugins directory, but point repository registrations, the repository index
// cache, and the content cache at the private stateDir. Helm may read all of them while downloading a
// chart, so an unrelated repository the user registered with a missing or corrupt cached index would
// otherwise fail the pull. RunHelmPull also downloads repository indexes to the repository cache. The
// repository file is never created, so the pull sees no registered repositories. The content cache
// starts empty, but Helm v4 requires it to be set.
func newChartPullSettings(stateDir string) *cli.EnvSettings {
	settings := cli.New()
	settings.RepositoryConfig = filepath.Join(stateDir, "repositories.yaml")
	settings.RepositoryCache = filepath.Join(stateDir, "repository")
	settings.ContentCache = filepath.Join(stateDir, "content")
	return settings
}

// reportRetries returns a backoff that calls report before each retry. A retryer asks its backoff for a delay only
// after an attempt fails with a retryable error, and it retries unless the backoff stops it.
func reportRetries(b goretry.Backoff, report func()) goretry.Backoff {
	return func(attempt uint64) (time.Duration, bool) {
		delay, stop := b(attempt)
		if !stop {
			report()
		}
		return delay, stop
	}
}

// newChartPullTransport returns Helm's default registry transport for one chart pull attempt. Tests replace it to send
// requests to a fake registry.
var newChartPullTransport = func() http.RoundTripper { return registry.NewTransport(false) }

// newChartPullRegistryClient returns a registry client for one attempt to pull a chart from an OCI registry.
// Each of its requests times out after requestTimeout, and all of them end at the attempt's deadline.
// It keeps Helm's default transport, which retries some failed requests, and Helm's credential handling. Like
// Helm's CLI, it caches registry tokens, so an attempt fetches a token once rather than for each request.
func newChartPullRegistryClient(requestTimeout time.Duration, deadline time.Time) (*registry.Client, error) {
	return registry.NewClient(
		registry.ClientOptEnableCache(true),
		registry.ClientOptHTTPClient(&http.Client{
			Transport: &deadlineTransport{
				next:     newChartPullTransport(),
				deadline: deadline,
			},
			Timeout: requestTimeout,
		}),
	)
}

// deadlineTransport ends requests, including reading their responses, at a deadline.
type deadlineTransport struct {
	next     http.RoundTripper
	deadline time.Time
}

func (t *deadlineTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithDeadline(req.Context(), t.deadline)
	resp, err := t.next.RoundTrip(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}

	// The caller reads the response body after RoundTrip returns, so the request must stay open until the body is
	// closed or the deadline passes. Closing the body ends the request and releases its timer.
	resp.Body = &cancelOnCloseBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

// createTempDir creates a temporary directory for the helm chart and returns the path to the directory.
func createTempDir() (string, error) {
	dir, err := os.MkdirTemp("", radiusReleaseName)
	if err != nil {
		return "", fmt.Errorf("error creating temp dir: %s", err)
	}
	return dir, nil
}

// locateChartFile locates the chart file in the specified directory and returns the path to the chart file.
func locateChartFile(dirPath string) (string, error) {
	files, err := os.ReadDir(dirPath)
	if err != nil {
		return "", err
	}

	if len(files) == 0 {
		return "", errors.New("radius helm chart not found")
	}

	if len(files) > 1 {
		return "", errors.New("unexpected files found when downloading helm chart")
	}

	return filepath.Join(dirPath, files[0].Name()), nil
}

// isChartVersionNotFound reports whether a chart pull failed because the registry has no such chart version.
// Only a "not found" answer counts. Any other failure leaves the question open.
func isChartVersionNotFound(err error) bool {
	if errors.Is(err, errdef.ErrNotFound) {
		return true
	}
	respErr, ok := errors.AsType[*errcode.ErrorResponse](err)
	return ok && respErr.StatusCode == http.StatusNotFound
}

// isHelmGHCR403Error is a helper function to determine if an error is a specific helm error
// (403 unauthorized when downloading a helm chart from ghcr.io) from a chain of errors.
// Helm v4 performs OCI registry operations via oras-go, which surfaces HTTP failures as
// *errcode.ErrorResponse.
func isHelmGHCR403Error(err error) bool {
	if respErr, ok := errors.AsType[*errcode.ErrorResponse](err); ok {
		if respErr.StatusCode == http.StatusForbidden && respErr.URL != nil && strings.Contains(respErr.URL.Host, "ghcr.io") {
			return true
		}
	}

	return false
}
