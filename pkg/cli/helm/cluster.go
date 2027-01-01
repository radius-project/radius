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
	context "context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"helm.sh/helm/v4/pkg/chart/common"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/engine"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/Masterminds/semver/v3"
	clikubernetes "github.com/radius-project/radius/pkg/cli/kubernetes"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/version"
)

type CLIClusterOptions struct {
	TLS          TLSProviderOptions
	Certificates CertificateOptions
	Radius       ChartOptions
	Contour      ChartOptions

	// ResetValues, when true, instructs `UpgradeRadius` to discard the user-supplied
	// values stored on the previous Helm release and use only the current invocation's
	// `--set` / `--set-file` overrides (merged over the new chart defaults). When false
	// (the default), upgrade uses Helm's ResetThenReuseValues semantics so previously
	// stored user overrides are preserved across upgrades.
	ResetValues bool
}

type ClusterOptions struct {
	// Purge requests an uninstall whose certificate cleanup must permit namespace deletion.
	Purge              bool
	TLS                TLSProviderOptions
	Certificates       CertificateOptions
	RadiusInstalled    bool
	RadiusReleaseChart *chart.Chart
	Radius             RadiusChartOptions
	Contour            ContourChartOptions
	CertManager        CertManagerChartOptions

	// ResetValues mirrors CLIClusterOptions.ResetValues. See its documentation.
	ResetValues bool

	// RadiusReleaseValues are the user-supplied values stored on the installed Radius release, if any.
	// Install (with Reinstall) and upgrade (without ResetValues) reuse them, so they count toward the
	// authorization mode that decides whether cert-manager is required.
	RadiusReleaseValues map[string]any
}

// NewDefaultClusterOptions sets the default values for the ClusterOptions struct, using the chart version that matches
// the channel of the CLI (major.minor) or the latest available version if it is an edge build.
func NewDefaultClusterOptions() ClusterOptions {
	// By default we use the chart version that matches the channel of the CLI (major.minor)
	// If this is an edge build, we'll use the latest available.
	chartVersion := version.ChartVersion()
	if !version.IsEdgeChannel() {
		// When the chart version is the final release, we should use the ~ operator to ensure we fetch the latest patch version.
		// For the pre release, we should use the exact version.
		ver, _ := semver.NewVersion(chartVersion)
		preRelease := ver.Prerelease()
		if preRelease == "" {
			chartVersion = fmt.Sprintf("~%s", version.ChartVersion())
		}
	}

	return ClusterOptions{
		Radius: RadiusChartOptions{
			ChartOptions: ChartOptions{
				ChartVersion: chartVersion,
				Namespace:    RadiusSystemNamespace,
				ReleaseName:  radiusReleaseName,
				ChartRepo:    radiusHelmRepo,
				Wait:         true,
				Timeout:      DefaultInstallTimeout,
			},
		},
		Contour: ContourChartOptions{
			ChartOptions: ChartOptions{
				ChartVersion: ContourChartDefaultVersion,
				Namespace:    RadiusSystemNamespace,
				ReleaseName:  contourReleaseName,
				ChartRepo:    contourHelmRepo,
				Wait:         false,
			},
			HostNetwork: false,
		},
		CertManager: CertManagerChartOptions{
			ChartOptions: ChartOptions{
				ChartVersion: CertManagerChartDefaultVersion,
				Namespace:    CertManagerNamespace,
				ReleaseName:  certManagerReleaseName,
				ChartRepo:    certManagerHelmRepo,
				Wait:         true,
				Timeout:      DefaultInstallTimeout,
			},
		},
	}
}

// PopulateDefaultClusterOptions compares the CLI options provided by the user to the default options and returns a
// ClusterOptions object with the CLI options overriding the default options if they are provided.
func PopulateDefaultClusterOptions(cliOptions CLIClusterOptions) ClusterOptions {
	options := NewDefaultClusterOptions()
	options.Certificates = cliOptions.Certificates
	options.TLS = cliOptions.TLS

	// If any of the Radius CLI options are provided, override the default options.
	if cliOptions.Radius.Reinstall {
		options.Radius.Reinstall = cliOptions.Radius.Reinstall
	}

	if cliOptions.Radius.ChartPath != "" {
		options.Radius.ChartPath = cliOptions.Radius.ChartPath
	}

	if cliOptions.Radius.ChartRepo != "" {
		options.Radius.ChartRepo = cliOptions.Radius.ChartRepo
	}

	if len(cliOptions.Radius.SetArgs) > 0 {
		options.Radius.SetArgs = cliOptions.Radius.SetArgs
	}

	if len(cliOptions.Radius.SetFileArgs) > 0 {
		options.Radius.SetFileArgs = cliOptions.Radius.SetFileArgs
	}

	if cliOptions.Radius.ChartVersion != "" {
		options.Radius.ChartVersion = cliOptions.Radius.ChartVersion
	}

	// A non-positive timeout means the user did not supply --timeout, so keep the default.
	if cliOptions.Radius.Timeout > 0 {
		options.Radius.Timeout = cliOptions.Radius.Timeout
	}

	if cliOptions.Radius.ChartRepo != "" {
		options.Radius.ChartRepo = cliOptions.Radius.ChartRepo
	}

	// Apply Contour overrides
	if cliOptions.Contour.Disabled {
		options.Contour.Disabled = cliOptions.Contour.Disabled
	}

	if cliOptions.Contour.ChartVersion != "" {
		options.Contour.ChartVersion = cliOptions.Contour.ChartVersion
	}

	if cliOptions.Contour.ChartRepo != "" {
		options.Contour.ChartRepo = cliOptions.Contour.ChartRepo
	}

	if cliOptions.Contour.ChartPath != "" {
		options.Contour.ChartPath = cliOptions.Contour.ChartPath
	}

	if len(cliOptions.Contour.SetArgs) > 0 {
		options.Contour.SetArgs = cliOptions.Contour.SetArgs
	}

	if len(cliOptions.Contour.SetFileArgs) > 0 {
		options.Contour.SetFileArgs = cliOptions.Contour.SetFileArgs
	}

	options.ResetValues = cliOptions.ResetValues

	return options
}

// InstallState represents the state of the Radius installation on a Kubernetes cluster.
type InstallState struct {
	// RadiusInstalled denotes whether the Radius helm chart is installed on the cluster.
	RadiusInstalled bool

	// RadiusBootstrapPending means Helm has a release but certificate bootstrap
	// has not yet finished verification. The release is not an install no-op.
	RadiusBootstrapPending bool

	// RadiusVersion is the version of the Radius helm chart installed on the cluster. Will be blank if Radius is not installed.
	RadiusVersion string

	// ContourInstalled denotes whether the Contour helm chart is installed on the cluster.
	ContourInstalled bool

	// ContourVersion is the version of the Contour helm chart installed on the cluster. Will be blank if Contour is not installed.
	ContourVersion string

	// RadiusValues are the user-supplied values stored on the Radius release. Will be nil if Radius is not installed.
	RadiusValues map[string]any
	RadiusChart  *chart.Chart

	// ContourStatus is the status of the latest revision of the Contour helm chart, such as deployed or failed. Will be
	// blank if Contour is not installed.
	ContourStatus string
}

// ContourNeedsRepair reports whether the latest revision of the Contour release failed or still has an operation in
// progress, for example because an earlier install stopped partway. rad install kubernetes --reinstall repairs a failed
// release and explains how to recover the other.
func (s InstallState) ContourNeedsRepair() bool {
	status := releasecommon.Status(s.ContourStatus)
	return s.ContourInstalled && (status == releasecommon.StatusFailed || status.IsPending())
}

// RevisionInfo contains information about a specific Helm release revision.
type RevisionInfo struct {
	// Revision is the revision number of the release.
	Revision int

	// ChartVersion is the version of the chart used in this revision.
	ChartVersion string

	// UpdatedAt is when this revision was deployed.
	UpdatedAt string

	// Status is the current status of the revision (e.g., deployed, superseded).
	Status string

	// Description provides additional information about the revision.
	Description string
}

//go:generate go tool mockgen -typed -destination=./mock_cluster.go -package=helm -self_package github.com/radius-project/radius/pkg/cli/helm github.com/radius-project/radius/pkg/cli/helm Interface

// Interface provides an abstraction over Helm operations for installing Radius.
type Interface interface {
	// CheckRadiusCertificates validates the selected certificates against an upgrade dry run without applying changes.
	CheckRadiusCertificates(ctx context.Context, clusterOptions ClusterOptions, kubeContext string) error

	// InstallRadius installs Radius on the cluster, based on the specified Kubernetes context.
	InstallRadius(ctx context.Context, clusterOptions ClusterOptions, kubeContext string) error

	// CheckRadiusUninstall runs the read-only guards that UninstallRadius runs before it changes the cluster. Callers
	// run it after confirmation and before any destructive step of their own, such as deleting environments.
	// confirmed is the cert-manager release that the user confirmed, as for UninstallRadius.
	CheckRadiusUninstall(ctx context.Context, clusterOptions ClusterOptions, kubeContext string, confirmed CertManagerRelease) error
	// CheckRadiusLifecycle runs only the Radius guards of CheckRadiusUninstall, such as the unfinished certificate
	// bootstrap and CA rotation checks, and ignores the state of cert-manager.
	CheckRadiusLifecycle(ctx context.Context, clusterOptions ClusterOptions, kubeContext string) error
	// UninstallRadius uninstalls Radius and its dependencies. A missing Radius release is not an error.
	// certManager is the rad-owned cert-manager release that the user confirmed, as returned by
	// CertManagerInstalledByRad; the zero value keeps cert-manager. UninstallRadius refuses to remove any other
	// revision or installation.
	UninstallRadius(ctx context.Context, clusterOptions ClusterOptions, kubeContext string, certManager CertManagerRelease) error

	// UpgradeRadius upgrades the Radius installation on the cluster, based on the specified Kubernetes context.
	UpgradeRadius(ctx context.Context, clusterOptions ClusterOptions, kubeContext string) error

	// CheckContourUpgrade runs the Contour checks of UpgradeRadius without changing the cluster. It reports whether
	// UpgradeRadius would upgrade Contour, which it does only when Contour is installed and not disabled.
	CheckContourUpgrade(ctx context.Context, clusterOptions ClusterOptions, kubeContext string) (bool, error)

	// CheckRadiusInstall checks whether Radius is installed on the cluster, based on the specified Kubernetes context.
	CheckRadiusInstall(kubeContext string) (InstallState, error)

	// GetLatestRadiusVersion gets the latest available version of the Radius chart from the Helm repository.
	GetLatestRadiusVersion(ctx context.Context) (string, error)

	// CertManagerInstalledByRad returns the settled cert-manager release that rad installed, or the zero value when
	// rad does not own one. It reports an error for an owned pending release.
	CertManagerInstalledByRad(kubeContext string) (CertManagerRelease, error)

	// UninstallCertManager uninstalls cert-manager only when rad installed it, no other workload uses it, and it is
	// still certManager, as returned by CertManagerInstalledByRad. The zero value removes nothing.
	UninstallCertManager(ctx context.Context, clusterOptions ClusterOptions, kubeContext string, certManager CertManagerRelease) error

	// RadiusUninstallLeftovers lists the objects that UninstallRadius deletes after Helm uninstalls Radius and that
	// remain, for example because that cleanup failed. It only reads the cluster.
	RadiusUninstallLeftovers(ctx context.Context, clusterOptions ClusterOptions, kubeContext string) ([]UninstallLeftover, error)

	// DeleteRadiusUninstallLeftovers deletes the leftovers that RadiusUninstallLeftovers listed, unless they changed since.
	DeleteRadiusUninstallLeftovers(ctx context.Context, kubeContext string, leftovers []UninstallLeftover) error

	// RollbackRadius rolls back the Radius installation to the previous revision.
	RollbackRadius(ctx context.Context, kubeContext string) error

	// RollbackRadiusToRevision rolls back the Radius installation to a specific revision.
	RollbackRadiusToRevision(ctx context.Context, kubeContext string, revision int) error

	// GetRadiusRevisions lists all available revisions of the Radius installation.
	GetRadiusRevisions(ctx context.Context, kubeContext string) ([]RevisionInfo, error)
}

type Impl struct {
	newCertificateClient func(string) (kubernetes.Interface, error)
	// HelmClient is the Helm client used to interact with the Kubernetes cluster.
	Helm HelmClient

	configureDefaultContourGateway func(ctx context.Context, kubeContext string) error
	removeDefaultContourGateway    func(ctx context.Context, kubeContext string) error

	// contourCluster reads the cluster state that the Contour checks use. Nil reads the cluster that the Kubernetes
	// context selects.
	contourCluster contourClusterReader

	// logger logs the messages of the Contour checks for the user. Nil logs them with output.LogInfo.
	logger func(format string, v ...any)

	// purgeReferenceTimeout and purgeReferencePoll bound how long and how often an uninstall that would otherwise fail
	// rechecks a Radius-owned Secret or ConfigMap that an object still uses. Zero uses the defaults of
	// awaitUnreferencedUCPObject.
	purgeReferenceTimeout time.Duration
	purgeReferencePoll    time.Duration

	// k3sWaited holds the Kubernetes contexts for which the wait for k3s finished, so that a command that checks
	// Contour twice, such as rad upgrade kubernetes with its preflight check, waits and warns once.
	k3sWaitedLock sync.Mutex
	k3sWaited     map[string]bool

	// contourCharts are the Contour charts that the Impl loaded, by source.
	contourChartsLock           sync.Mutex
	contourCharts               map[contourChartSource]*chart.Chart
	newCertManagerClients       certManagerClientsFunc
	newCertManagerDynamicClient func(kubeContext string) (dynamic.Interface, error)
	// newCertManagerStorageClient returns the client that reads the Secrets in which Helm stores the cert-manager
	// release. Nil uses the cluster that the Kubernetes context selects.
	newCertManagerStorageClient func(kubeContext string) (kubernetes.Interface, error)
	// newUCPAPIServerTrustClient returns the client that reads and writes the UCP API server trust Secret. Nil uses
	// the cluster that the Kubernetes context selects.
	newUCPAPIServerTrustClient       func(kubeContext string) (kubernetes.Interface, error)
	newRotationStore                 func(kubeContext, namespace string) (*rotationStore, error)
	validateCompletedProviderJournal func(*corev1.ConfigMap) error
	ucpMutationGuard                 ucpMutationGuard
	observeUCPServing                func(context.Context, string, string, kubernetes.Interface) error

	// readExecutionModeFence reads the UCP execution mode fence. Nil reads it from the cluster that the Kubernetes
	// context selects. fenceConfirmTimeout and fenceConfirmPoll bound the wait for the UCP rollout before the fence is
	// confirmed; zero uses the defaults.
	readExecutionModeFence executionModeFenceReader
	fenceConfirmTimeout    time.Duration
	fenceConfirmPoll       time.Duration
	observeUCPOffServing             func(context.Context, string, string, kubernetes.Interface) error
	// observeLoadedTrust reads the components' loaded trust for CA lifecycle barriers. Nil reads the
	// UCP observer that the Kubernetes context selects.
	observeLoadedTrust loadedTrustObserveFunc
}

var _ Interface = &Impl{}

func (i *Impl) configureContourGateway(ctx context.Context, kubeContext string) error {
	configure := i.configureDefaultContourGateway
	if configure == nil {
		configure = ensureDefaultContourGateway
	}
	return configure(ctx, kubeContext)
}

func (i *Impl) removeContourGateway(ctx context.Context, kubeContext string) error {
	remove := i.removeDefaultContourGateway
	if remove == nil {
		remove = deleteDefaultContourGateway
	}
	return remove(ctx, kubeContext)
}

// cluster returns the reader of the cluster state that the Contour checks use.
func (i *Impl) cluster() contourClusterReader {
	if i.contourCluster == nil {
		return liveContourCluster{}
	}
	return i.contourCluster
}

// logInfo logs a message for the user.
func (i *Impl) logInfo(format string, v ...any) {
	if i.logger == nil {
		output.LogInfo(format, v...)
		return
	}
	i.logger(format, v...)
}

// InstallRadius installs Radius and its dependencies (Contour and, when authorization is enabled, cert-manager).
// It prepares and checks the Radius and Contour charts before it changes the cluster, and then installs
// cert-manager, Contour, Radius, and the Radius Contour
// Gateway in that order.
func (i *Impl) InstallRadius(ctx context.Context, clusterOptions ClusterOptions, kubeContext string) error {
	kubeContext, err := clikubernetes.ResolveKubeContext(kubeContext)
	if err != nil {
		return err
	}
	if clusterOptions.Certificates.RotationPhase != "" || clusterOptions.Certificates.RotateCA {
		return fmt.Errorf("CA rotation requires an installed Radius; use rad upgrade kubernetes --ca-rotation-phase")
	}
	if clusterOptions.TLS.ConfirmOutage || clusterOptions.TLS.Recover {
		return fmt.Errorf("--%s and --%s apply only to rad upgrade kubernetes", confirmProviderOutageFlag, recoverProviderTransitionFlag)
	}
	if err := i.guardCertificateRotation(ctx, kubeContext, clusterOptions.Radius.Namespace, "install", nil); err != nil {
		return err
	}
	// Do note: the namespace passed in to rad install kubernetes
	// doesn't match the namespace where we deploy radius.
	// The RPs and other resources are all deployed to the
	// 'radius-system' namespace. The namespace passed in will be
	// where pods/services/deployments will be put for rad deploy.

	helmAction := NewHelmAction(i.Helm)

	radiusHelmChart, radiusHelmConf, radiusValues, err := prepareRadiusChart(ctx, helmAction, clusterOptions.Radius, kubeContext)
	if err != nil {
		return fmt.Errorf("failed to prepare Radius Helm chart, err: %w", err)
	}

	installed := clusterOptions.RadiusInstalled || clusterOptions.RadiusReleaseValues != nil
	// A release appearing after fresh-install preflight has not passed the installed
	// history checks. Do not let --reinstall upgrade it as a side effect.
	reinstallRequested := clusterOptions.Radius.Reinstall
	clusterOptions.Radius.Reinstall = installed && clusterOptions.Radius.Reinstall
	target, certificates, history, err := i.selectActionCertificates(ctx, &clusterOptions, radiusHelmChart, radiusHelmConf, radiusValues, kubeContext, installed)
	if err != nil {
		return err
	}
	operation := "install"
	if installed && !clusterOptions.Radius.Reinstall {
		operation = "skip installed release"
	}
	if err := i.guardCertificateRotation(ctx, kubeContext, clusterOptions.Radius.Namespace, operation, radiusHelmChart); err != nil {
		return err
	}
	if (clusterOptions.RadiusInstalled || clusterOptions.RadiusReleaseValues != nil) && !clusterOptions.Radius.Reinstall {
		i.logInfo("Radius is already installed; use --reinstall to change the release")
		return nil
	}
	bootstrap, err := i.prepareAggregationBootstrap(ctx, clusterOptions, radiusHelmChart, radiusHelmConf, radiusValues, kubeContext, certificates, target)
	if err != nil {
		return err
	}
	if bootstrap != nil {
		validation := certificateHelperChart(radiusHelmChart)
		validation.Templates = append(validation.Templates, &common.File{Name: "templates/static-values.yaml", Data: []byte(`{{ include "radius.validateExternalWorkloadValues" . }}`)})
		if _, err := (engine.Engine{}).RenderWithContext(ctx, validation, common.Values{"Values": target.Values, "Capabilities": common.DefaultCapabilities, "Release": map[string]any{"Name": clusterOptions.Radius.ReleaseName, "Namespace": clusterOptions.Radius.Namespace, "IsInstall": true}}); err != nil {
			return fmt.Errorf("invalid bootstrap chart values: %w", err)
		}
		// Self-signed installs may still need to install cert-manager's CRDs.
		// Their connected root render follows dependency installation.
		if target.Mode != "selfSigned" {
			if _, err := i.renderBootstrapChart(ctx, initialCertificateValidationChart(radiusHelmChart), clusterOptions, bootstrap.values, kubeContext); err != nil {
				return err
			}
		}
	}
	if bootstrap != nil && bootstrap.journal == nil {
		if err := bootstrap.checkFresh(ctx); err != nil {
			return err
		}
	}
	if bootstrap != nil && bootstrap.journal != nil {
		digest, err := bootstrapDigest(target.Values)
		if err != nil {
			return err
		}
		if digest != bootstrap.state.ValuesSHA256 {
			return errors.New("bootstrap retry changed the effective configuration")
		}
		if err := bootstrap.checkPrepared(ctx); err != nil {
			return err
		}
	}
	if err := i.checkProviderBeforeChange(ctx, kubeContext, clusterOptions, "install", radiusHelmChart, history, target.Values, bootstrap); err != nil {
		return err
	}
	if bootstrap == nil {
		if err := i.checkBeforeCertificateDependencies(ctx, clusterOptions, kubeContext, history, target); err != nil {
			return err
		}
	}

	// Plan Contour before installing dependencies.
	stored := clusterOptions.RadiusReleaseValues
	if clusterOptions.ResetValues {
		stored = nil
	}
	var contour *contourPlan
	if !clusterOptions.Contour.Disabled {
		contour, err = i.planContourInstall(ctx, helmAction, clusterOptions.Contour, kubeContext)
		if err != nil {
			return err
		}
	}

	installDependencies := func(ctx context.Context) error {
		render := i.renderRadiusInstall(kubeContext, helmAction, radiusHelmConf, radiusHelmChart, radiusValues, clusterOptions.Radius.ChartOptions)
		if err := i.checkSteadyBYOTarget(ctx, target, clusterOptions, kubeContext, renderOnce(render)); err != nil {
			return err
		}
		if err := i.ensureSelectedCertManager(ctx, target, clusterOptions, kubeContext, radiusHelmChart.Values, stored, radiusValues, clusterOptions.Radius.Reinstall, render, bootstrap != nil); err != nil {
			return err
		}

		// Install Contour before Radius. The Contour checks then see the cluster seconds before Contour is installed
		// rather than after the wait for Radius, during which a k3s cluster that just started can install the Gateway API
		// CRDs of Traefik. If the Radius install fails afterwards, running the command again installs Radius and leaves the
		// installed Contour release unchanged.
		if clusterOptions.Contour.Disabled {
			output.LogInfo("Contour is disabled, skipping installation")
		} else if contour != nil {
			// ApplyHelmChart upgrades an installed release only when Reinstall is set.
			contourOptions := clusterOptions.Contour.ChartOptions
			contourOptions.Reinstall = contour.upgrade
			if contour.upgrade {
				output.LogInfo("Upgrading Contour...")
			} else {
				output.LogInfo("Installing Contour...")
			}
			err = helmAction.ApplyHelmChart(kubeContext, contour.chart, contour.conf, contourOptions, contour.values)
			if err != nil {
				return fmt.Errorf("failed to apply Contour Helm chart, err: %w", err)
			}
		}
		return nil
	}

	return i.withCertificateTransition(ctx, kubeContext, clusterOptions.Radius.Namespace, target.mode, history, func(ctx context.Context) error {
		// Install Radius
		if err := installDependencies(ctx); err != nil {
			return err
		}
		if bootstrap != nil {
			if err := bootstrap.run(ctx); err != nil {
				return err
			}
			if clusterOptions.Contour.Disabled {
				return nil
			}
			return i.configureContourGateway(ctx, kubeContext)
		}
		if certificates != nil && certificates.recheck != nil {
			if err := certificates.recheck(); err != nil {
				return err
			}
		}
		if err := checkCertificateOffOperation(ctx); err != nil {
			return err
		}
		if clusterOptions.Radius.Reinstall {
			if err := i.Helm.MigrateControllerStrategy(ctx, radiusHelmConf, radiusHelmChart, radiusValues, clusterOptions.Radius.ReleaseName, clusterOptions.Radius.Namespace, true); err != nil {
				return fmt.Errorf("failed to prepare Radius controller upgrade: %w", err)
			}
		}
		render := i.renderRadiusInstall(kubeContext, helmAction, radiusHelmConf, radiusHelmChart, radiusValues, clusterOptions.Radius.ChartOptions)
		if err := i.stageOrdinaryCertificates(ctx, clusterOptions, kubeContext, radiusHelmConf, target, certificates, clusterOptions.Radius.Reinstall, render); err != nil {
			return err
		}
		if err := checkCertificateOffOperation(ctx); err != nil {
			return err
		}
		applied, rel, err := helmAction.applyHelmChartRelease(ctx, kubeContext, radiusHelmChart, radiusHelmConf, clusterOptions.Radius.ChartOptions, radiusValues)
		if err != nil {
			return fmt.Errorf("failed to apply Radius Helm chart, err: %w", err)
		}
		if !applied && reinstallRequested {
			// Without an observed installed release, the checks above validated a fresh install, so the existing release
			// was left unchanged. Report that instead of claiming the reinstall succeeded.
			return fmt.Errorf("Radius release %s in namespace %s was not reinstalled because the install was prepared for a cluster without Radius; set ClusterOptions.RadiusInstalled and RadiusReleaseValues from the installed release and retry", clusterOptions.Radius.ReleaseName, clusterOptions.Radius.Namespace)
		}
		// When Helm left an installed release unchanged, the authorization mode of radiusValues did not take effect, so
		// there is no APIService change to wait for or reconcile.
		if applied {
			if err := i.waitForInstalledUCPAPIService(ctx, kubeContext, clusterOptions.Radius.Namespace, rel, radiusHelmChart.Values, stored, radiusValues); err != nil {
				return err
			}
			if err := i.confirmExecutionModeFence(ctx, kubeContext, clusterOptions.Radius.Namespace, rel, radiusValues, func(ctx context.Context, values map[string]any) error {
				confirmed, err := i.Helm.RunHelmUpgrade(radiusHelmConf, radiusHelmChart, values, clusterOptions.Radius.ReleaseName, clusterOptions.Radius.Namespace, true, true, clusterOptions.Radius.Timeout)
				if err != nil {
					return err
				}
				return i.waitForInstalledUCPAPIService(ctx, kubeContext, clusterOptions.Radius.Namespace, confirmed, radiusHelmChart.Values, rel.Config, values)
			}); err != nil {
				return err
			}
		}

		if clusterOptions.Contour.Disabled {
			return nil
		}

		output.LogInfo("Configuring Radius Contour Gateway...")
		if err := i.configureContourGateway(ctx, kubeContext); err != nil {
			return fmt.Errorf("failed to configure Radius Contour Gateway, err: %w", err)
		}

		return nil
	})
}

// UninstallRadius uninstalls Radius and its dependencies (Contour, and cert-manager if rad installed it) from the cluster using the provided options.
// confirmed is the cert-manager release that the user confirmed; the zero value keeps cert-manager.
func (i *Impl) UninstallRadius(ctx context.Context, clusterOptions ClusterOptions, kubeContext string, confirmed CertManagerRelease) error {
	kubeContext, err := clikubernetes.ResolveKubeContext(kubeContext)
	if err != nil {
		return err
	}
	certManager, err := i.checkRadiusUninstall(ctx, clusterOptions, kubeContext, confirmed)
	if err != nil {
		return err
	}
	if certManager.Revision > 0 && confirmed.Revision <= 0 {
		i.logInfo("Keeping cert-manager: it was not in the confirmed uninstall plan; to remove it, %s.%s",
			retryRadCommand(kubeContext), UnnamedContextGuidance(kubeContext))
		certManager = CertManagerRelease{}
	}
	// Helm's uninstall does not take ctx, so stop here if the caller canceled.
	if err := ctx.Err(); err != nil {
		return err
	}
	removed := false
	if err := i.uninstallRadiusRelease(ctx, clusterOptions.Radius.Namespace, kubeContext, nil, clusterOptions.Purge, &removed); err != nil {
		if removed {
			return purgeRefusedAfterRemoval(clusterOptions.Purge, errors.Join(err, i.uninstallContour(ctx, clusterOptions, kubeContext)))
		}
		return err
	}
	if err := i.uninstallContour(ctx, clusterOptions, kubeContext); err != nil {
		return purgeRefusedAfterRemoval(clusterOptions.Purge, err)
	}

	// Recheck ownership, status and revision: another Helm operation could have started or finished while Radius was
	// being removed.
	if certManager.Revision > 0 {
		if err := i.uninstallCertManager(ctx, clusterOptions, kubeContext, certManager); err != nil {
			return &RadiusRemovedError{Err: err}
		}
	}
	return nil
}

// CheckRadiusUninstall runs the read-only guards of UninstallRadius without changing the cluster.
// confirmed is the cert-manager release that the user confirmed, as for UninstallRadius.
func (i *Impl) CheckRadiusUninstall(ctx context.Context, clusterOptions ClusterOptions, kubeContext string, confirmed CertManagerRelease) error {
	kubeContext, err := clikubernetes.ResolveKubeContext(kubeContext)
	if err != nil {
		return err
	}
	_, err = i.checkRadiusUninstall(ctx, clusterOptions, kubeContext, confirmed)
	return err
}

// CheckRadiusLifecycle runs the read-only Radius guards of UninstallRadius without checking cert-manager, whose pending
// release must not hide an unfinished certificate bootstrap or CA rotation.
func (i *Impl) CheckRadiusLifecycle(ctx context.Context, clusterOptions ClusterOptions, kubeContext string) error {
	kubeContext, err := clikubernetes.ResolveKubeContext(kubeContext)
	if err != nil {
		return err
	}
	return i.guardCertificateRotation(ctx, kubeContext, clusterOptions.Radius.Namespace, "uninstall", nil)
}

// checkRadiusUninstall is the shared read-only uninstall preflight. It rejects a pending rad-owned cert-manager
// release, a rad-owned release that is no longer the confirmed release, and any unfinished certificate bootstrap or
// CA rotation, and returns the rad-owned cert-manager release, if any. kubeContext must already be resolved.
func (i *Impl) checkRadiusUninstall(ctx context.Context, clusterOptions ClusterOptions, kubeContext string, confirmed CertManagerRelease) (CertManagerRelease, error) {
	certManager, err := i.certManagerUninstallCandidate(ctx, clusterOptions.CertManager.ChartOptions, kubeContext)
	if err != nil {
		return CertManagerRelease{}, err
	}
	// The release can change while the user confirms the uninstall. Refuse before changing the cluster if the
	// confirmed release changed.
	if certManager.Revision > 0 && confirmed.Revision > 0 && certManager != confirmed {
		return CertManagerRelease{}, certManagerRevisionChangedError(clusterOptions.CertManager.ChartOptions, kubeContext, confirmed, certManager)
	}
	if err := i.guardCertificateRotation(ctx, kubeContext, clusterOptions.Radius.Namespace, "uninstall", nil); err != nil {
		return CertManagerRelease{}, err
	}
	return certManager, nil
}

// RadiusRemovedError reports a failed conditional delete after release removal
// when the certificate inventory still permits the already confirmed purge.
type RadiusRemovedError struct {
	Err error
}

func (e *RadiusRemovedError) Error() string { return e.Err.Error() }

func (e *RadiusRemovedError) Unwrap() error { return e.Err }

// PurgeRefusedAfterRemovalError reports that Helm removed the Radius release but rad refused to purge, for example
// because a confirmed object changed or is still in use. A rerun finds no Radius release and does not purge, so the
// caller must tell the user how to finish the purge once the cause is resolved.
type PurgeRefusedAfterRemovalError struct {
	Err error
}

func (e *PurgeRefusedAfterRemovalError) Error() string { return e.Err.Error() }

func (e *PurgeRefusedAfterRemovalError) Unwrap() error { return e.Err }

// purgeRefusedAfterRemoval wraps err, which UninstallRadius returns after Helm removed the Radius release, in a
// PurgeRefusedAfterRemovalError when the purge was requested and err does not permit it.
func purgeRefusedAfterRemoval(purge bool, err error) error {
	var permitted *RadiusRemovedError
	if !purge || err == nil || errors.As(err, &permitted) {
		return err
	}
	return &PurgeRefusedAfterRemovalError{Err: err}
}

// uninstallContour deletes the Radius Contour Gateway and uninstalls the Contour release.
func (i *Impl) uninstallContour(ctx context.Context, clusterOptions ClusterOptions, kubeContext string) error {
	output.LogInfo("Deleting Radius Contour Gateway...")
	if err := i.removeContourGateway(ctx, kubeContext); err != nil {
		return fmt.Errorf("failed to delete Radius Contour Gateway, err: %w", err)
	}
	return i.uninstallHelmRelease(ctx, "Contour", contourReleaseName, clusterOptions.Contour.Namespace, kubeContext)
}

func (i *Impl) uninstallHelmRelease(ctx context.Context, componentName, releaseName, namespace, kubeContext string) error {
	output.LogInfo("Uninstalling %s...", componentName)

	flags := genericclioptions.ConfigFlags{
		Namespace: &namespace,
		Context:   &kubeContext,
	}

	helmConf, err := initHelmConfig(&flags)
	if err != nil {
		return fmt.Errorf("failed to get helm config for %s, err: %w", componentName, err)
	}
	// Helm's uninstall does not take ctx, so stop here if the caller canceled.
	if err := ctx.Err(); err != nil {
		return err
	}

	_, err = i.Helm.RunHelmUninstall(helmConf, releaseName, namespace, true)
	if err != nil {
		if errors.Is(err, driver.ErrReleaseNotFound) {
			output.LogInfo("%s not found", releaseName)
		} else {
			return fmt.Errorf("failed to uninstall %s, err: %w", componentName, err)
		}
	}

	return nil
}

// CheckRadiusInstall checks if the Radius release is installed in the given kubeContext and returns an InstallState object
// with the version of the release if installed, or an error if an error occurs while checking.
func (i *Impl) CheckRadiusInstall(kubeContext string) (InstallState, error) {
	clusterOptions := NewDefaultClusterOptions()
	helmAction := NewHelmAction(i.Helm)

	// Check if Radius is installed
	radiusInstalled, radiusVersion, baseline, err := helmAction.queryReleaseBaseline(kubeContext, clusterOptions.Radius.ReleaseName, clusterOptions.Radius.Namespace)
	if err != nil {
		return InstallState{}, fmt.Errorf("failed to check Radius installation (release: %s, namespace: %s, context: %s): %w",
			clusterOptions.Radius.ReleaseName, clusterOptions.Radius.Namespace, clikubernetes.KubeContextName(kubeContext), err)
	}

	// If Radius is installed, check if we're in an upgrade scenario
	// During a Helm upgrade, the release is in a pending state with the new version already set
	// We need to get the previous deployed version instead
	// Note: We check radiusVersion != "" as a defensive measure in case the version
	// cannot be retrieved from a corrupted or incomplete Helm release
	if radiusInstalled && radiusVersion != "" {
		// Try to get the previous deployed version from history
		previousVersion, err := helmAction.GetPreviousReleaseVersion(kubeContext, clusterOptions.Radius.ReleaseName, clusterOptions.Radius.Namespace)
		if err == nil && previousVersion != "" && previousVersion != radiusVersion {
			// We're likely in an upgrade scenario - use the previous deployed version
			output.LogInfo("Detected upgrade scenario: chart version is %s, but using previous deployed version %s", radiusVersion, previousVersion)
			radiusVersion = previousVersion
		}
	}

	// Check if Contour is installed. Like QueryRelease, this reads the latest revision of the release, and it also
	// reports the status of that revision.
	contourRelease, err := i.getContourRelease(clusterOptions.Contour, kubeContext)
	if err == nil && contourRelease != nil && (contourRelease.Chart == nil || contourRelease.Chart.Metadata == nil) {
		err = fmt.Errorf("failed to get chart version for release: %s (chart or metadata is nil)", clusterOptions.Contour.ReleaseName)
	}
	if err != nil {
		return InstallState{}, fmt.Errorf("failed to check Contour installation (release: %s, namespace: %s, context: %s): %w",
			clusterOptions.Contour.ReleaseName, clusterOptions.Contour.Namespace, clikubernetes.KubeContextName(kubeContext), err)
	}

	state := InstallState{
		RadiusInstalled: radiusInstalled,
		RadiusVersion:   radiusVersion,
	}
	if baseline != nil {
		state.RadiusValues, state.RadiusChart = baseline.Config, baseline.Chart
		if baseline.Labels[initialCertificateIntent] != "" {
			store, err := i.rotationStoreForContext(kubeContext, clusterOptions.Radius.Namespace)
			if err != nil {
				return InstallState{}, err
			}
			_, initial, err := readInitialCertificateJournal(context.Background(), store)
			if err != nil {
				return InstallState{}, fmt.Errorf("cannot verify the installed bootstrap checkpoint: %w", err)
			}
			if initial.ID != baseline.Labels[initialCertificateIntent] {
				return InstallState{}, errors.New("bootstrap checkpoint does not belong to the installed Helm release")
			}
			state.RadiusBootstrapPending = initial.Phase != "complete"
		}
	}
	if contourRelease != nil {
		state.ContourInstalled = true
		state.ContourVersion = contourRelease.Chart.Metadata.AppVersion
		state.ContourStatus = string(revisionStatus(contourRelease))
	}

	return state, nil
}

// UpgradeRadius upgrades the Radius installation on the cluster, based on the specified Kubernetes context.
// By default it preserves the user-supplied values stored on the previous Helm release (ResetThenReuseValues
// semantics): the upgrade starts from the new chart defaults, re-applies the previously stored user overrides,
// and then overlays the current invocation's --set / --set-file values. Set ClusterOptions.ResetValues to true
// to opt out and use only the current invocation's overrides.
//
// See the Helm upgrade documentation for details on ResetThenReuseValues behavior:
// https://helm.sh/docs/helm/helm_upgrade/#options
func (i *Impl) UpgradeRadius(ctx context.Context, clusterOptions ClusterOptions, kubeContext string) error {
	kubeContext, err := clikubernetes.ResolveKubeContext(kubeContext)
	if err != nil {
		return err
	}
	if clusterOptions.TLS.Recover {
		return i.recoverProviderTransition(ctx, clusterOptions, kubeContext)
	}
	if clusterOptions.Certificates.RotationPhase != "" || clusterOptions.Certificates.RotateCA {
		if clusterOptions.TLS.ConfirmOutage {
			return errors.New("a TLS provider transition cannot be combined with CA rotation")
		}
		return i.runCertificateRotation(ctx, clusterOptions, kubeContext, false)
	}
	if clusterOptions.TLS.ConfirmOutage {
		ctx = withProviderTransitionConsent(ctx)
	}
	if err := i.guardCertificateRotation(ctx, kubeContext, clusterOptions.Radius.Namespace, "upgrade", nil); err != nil {
		return err
	}
	helmAction := NewHelmAction(i.Helm)

	// reuseValues is the inverse of the user-facing --reset-values flag: by default we
	// reuse previously stored user overrides so settings like
	// `global.azureWorkloadIdentity.enabled=true` don't silently revert on upgrade.
	reuseValues := !clusterOptions.ResetValues

	output.LogInfo("Upgrading Radius...")
	radiusHelmChart, radiusHelmConf, radiusValues, err := prepareRadiusChart(ctx, helmAction, clusterOptions.Radius, kubeContext)
	if err != nil {
		return fmt.Errorf("failed to prepare Radius Helm chart, err: %w", err)
	}

	target, certificates, history, err := i.selectActionCertificates(ctx, &clusterOptions, radiusHelmChart, radiusHelmConf, radiusValues, kubeContext, true)
	if err != nil {
		return err
	}
	if err := i.guardCertificateRotation(ctx, kubeContext, clusterOptions.Radius.Namespace, "upgrade", radiusHelmChart); err != nil {
		return err
	}
	if err := i.checkProviderBeforeChange(ctx, kubeContext, clusterOptions, "upgrade", radiusHelmChart, history, target.Values, nil); err != nil {
		return err
	}
	if err := i.checkBeforeCertificateDependencies(ctx, clusterOptions, kubeContext, history, target); err != nil {
		return err
	}

	// Plan Contour before upgrading dependencies.
	stored := clusterOptions.RadiusReleaseValues
	if clusterOptions.ResetValues {
		stored = nil
	}
	var contour *contourPlan
	if !clusterOptions.Contour.Disabled {
		contour, err = i.planContourUpgrade(ctx, helmAction, clusterOptions.Contour, kubeContext, reuseValues)
		if err != nil {
			return err
		}
	}

	// applyRadius upgrades the release. afterUpgrade runs after Helm and before the
	// UCP wait; a provider transition uses it to restart the drained workloads.
	applyRadius := func(ctx context.Context, afterUpgrade func(context.Context) error) (*releasev1.Release, error) {
		render := i.renderRadiusUpgrade(kubeContext, radiusHelmConf, radiusHelmChart, radiusValues, clusterOptions.Radius.ReleaseName, clusterOptions.Radius.Namespace, reuseValues)
		if err := i.checkSteadyBYOTarget(ctx, target, clusterOptions, kubeContext, renderOnce(render)); err != nil {
			return nil, err
		}
		if err := i.ensureSelectedCertManager(ctx, target, clusterOptions, kubeContext, radiusHelmChart.Values, stored, radiusValues, true, render, false); err != nil {
			return nil, err
		}

		if certificates != nil && certificates.recheck != nil {
			if err := certificates.recheck(); err != nil {
				return nil, err
			}
		}
		if err := checkCertificateOffOperation(ctx); err != nil {
			return nil, err
		}
		if err := i.Helm.MigrateControllerStrategy(ctx, radiusHelmConf, radiusHelmChart, radiusValues, clusterOptions.Radius.ReleaseName, clusterOptions.Radius.Namespace, reuseValues); err != nil {
			return nil, fmt.Errorf("failed to prepare Radius controller upgrade: %w", err)
		}
		if err := i.stageOrdinaryCertificates(ctx, clusterOptions, kubeContext, radiusHelmConf, target, certificates, true, render); err != nil {
			return nil, err
		}
		if err := checkCertificateOffOperation(ctx); err != nil {
			return nil, err
		}
		rel, err := i.Helm.RunHelmUpgrade(radiusHelmConf, radiusHelmChart, radiusValues, clusterOptions.Radius.ReleaseName, clusterOptions.Radius.Namespace, true, reuseValues, clusterOptions.Radius.Timeout)
		if err != nil {
			return nil, fmt.Errorf("failed to upgrade Radius, err: %w", err)
		}
		if afterUpgrade != nil {
			if err := afterUpgrade(ctx); err != nil {
				return nil, err
			}
		}
		if err := i.waitForInstalledUCPAPIService(ctx, kubeContext, clusterOptions.Radius.Namespace, rel, radiusHelmChart.Values, stored, radiusValues); err != nil {
			return nil, err
		}
		upgraded := rel
		if err := i.confirmExecutionModeFence(ctx, kubeContext, clusterOptions.Radius.Namespace, upgraded, radiusValues, func(ctx context.Context, values map[string]any) error {
			confirmed, err := i.Helm.RunHelmUpgrade(radiusHelmConf, radiusHelmChart, values, clusterOptions.Radius.ReleaseName, clusterOptions.Radius.Namespace, true, true, clusterOptions.Radius.Timeout)
			if err != nil {
				return err
			}
			rel = confirmed
			return i.waitForInstalledUCPAPIService(ctx, kubeContext, clusterOptions.Radius.Namespace, confirmed, radiusHelmChart.Values, upgraded.Config, values)
		}); err != nil {
			return nil, err
		}
		return rel, nil
	}

	upgradeContour := func() error {
		if contour == nil {
			output.LogInfo("Contour is not installed or is disabled, skipping Contour upgrade")
			return nil
		}

		output.LogInfo("Upgrading Contour...")
		_, err = i.Helm.RunHelmUpgrade(contour.conf, contour.chart, contour.values, clusterOptions.Contour.ReleaseName, clusterOptions.Contour.Namespace, false, reuseValues, clusterOptions.Contour.Timeout)
		if err != nil {
			return fmt.Errorf("failed to upgrade Contour, err: %w", err)
		}
		output.LogInfo("Contour upgrade complete")

		output.LogInfo("Configuring Radius Contour Gateway...")
		if err := i.configureContourGateway(ctx, kubeContext); err != nil {
			return fmt.Errorf("failed to configure Radius Contour Gateway, err: %w", err)
		}

		return nil
	}

	if transition := clusterOptions.TLS.transition; transition != nil {
		executor, err := i.providerTransitionExecutor(kubeContext, clusterOptions)
		if err != nil {
			return err
		}
		executor.selected, executor.values = radiusHelmChart, target.Values
		executor.apply = func(ctx context.Context, scaleUp func(context.Context) error) (int, error) {
			rel, err := applyRadius(ctx, scaleUp)
			if err != nil {
				return 0, err
			}
			return rel.Version, nil
		}
		if err := executor.run(ctx, *transition); err != nil {
			return err
		}
		output.LogInfo("Radius upgrade complete")
		return upgradeContour()
	}

	return i.withCertificateTransition(ctx, kubeContext, clusterOptions.Radius.Namespace, target.mode, history, func(ctx context.Context) error {
		if _, err := applyRadius(ctx, nil); err != nil {
			return err
		}
		output.LogInfo("Radius upgrade complete")
		return upgradeContour()
	})
}

func (i *Impl) providerTransitionExecutor(kubeContext string, options ClusterOptions) (*providerTransitionExecutor, error) {
	store, err := i.rotationStoreForContext(kubeContext, options.Radius.Namespace)
	if err != nil {
		return nil, fmt.Errorf("cannot open the TLS provider transition store: %w", err)
	}
	return &providerTransitionExecutor{impl: i, store: store, kubeContext: kubeContext, timeout: options.Radius.Timeout}, nil
}

// recoverProviderTransition restores the source provider of a transition that has
// not reached its point of no return. It needs no chart and changes no release.
func (i *Impl) recoverProviderTransition(ctx context.Context, options ClusterOptions, kubeContext string) error {
	if options.TLS.ConfirmOutage || options.TLS.Provider != "" || options.Certificates.RotationPhase != "" || options.Certificates.RotateCA {
		return fmt.Errorf("--%s cannot be combined with other TLS provider or CA rotation selections", recoverProviderTransitionFlag)
	}
	executor, err := i.providerTransitionExecutor(kubeContext, options)
	if err != nil {
		return err
	}
	return executor.recover(ctx)
}

// CheckContourUpgrade runs the Contour checks of UpgradeRadius without changing the cluster. It reports whether
// UpgradeRadius would upgrade Contour.
func (i *Impl) CheckContourUpgrade(ctx context.Context, clusterOptions ClusterOptions, kubeContext string) (bool, error) {
	if clusterOptions.Contour.Disabled {
		return false, nil
	}

	contour, err := i.planContourUpgrade(ctx, NewHelmAction(i.Helm), clusterOptions.Contour, kubeContext, !clusterOptions.ResetValues)
	if err != nil {
		return false, err
	}

	return contour != nil, nil
}

// GetLatestRadiusVersion gets the latest available version of the Radius chart from the Helm repository.
func (i *Impl) GetLatestRadiusVersion(ctx context.Context) (string, error) {
	helmAction := NewHelmAction(i.Helm)

	// Use the same repository configuration as we use for installation
	clusterOptions := NewDefaultClusterOptions()
	chartRepo := clusterOptions.Radius.ChartRepo
	chartName := radiusReleaseName

	// Create a minimal helm configuration for chart operations
	flags := genericclioptions.ConfigFlags{
		Namespace: &clusterOptions.Radius.Namespace,
	}
	helmConf, err := initHelmConfig(&flags)
	if err != nil {
		return "", fmt.Errorf("failed to initialize helm config: %w", err)
	}

	// Use the existing HelmChartFromContainerRegistry method with empty version
	// to fetch the latest chart and extract its version
	chart, err := helmAction.HelmChartFromContainerRegistry(ctx, "", helmConf, chartRepo, chartName)
	if err != nil {
		return "", fmt.Errorf("failed to fetch latest version from repository: %w", err)
	}

	// Extract version from chart metadata
	if chart.Metadata == nil || chart.Metadata.Version == "" {
		return "", fmt.Errorf("chart metadata does not contain version information")
	}

	return chart.Metadata.Version, nil
}

// RollbackRadius rolls back the Radius installation to the previous revision.
func (i *Impl) RollbackRadius(ctx context.Context, kubeContext string) error {
	kubeContext, err := clikubernetes.ResolveKubeContext(kubeContext)
	if err != nil {
		return err
	}
	clusterOptions := NewDefaultClusterOptions()
	if err := i.guardCertificateRotation(ctx, kubeContext, clusterOptions.Radius.Namespace, "rollback", nil); err != nil {
		return err
	}

	// Initialize helm configuration
	flags := genericclioptions.ConfigFlags{
		Namespace: &clusterOptions.Radius.Namespace,
		Context:   &kubeContext,
	}
	helmConf, err := initHelmConfig(&flags)
	if err != nil {
		return fmt.Errorf("failed to initialize helm config: %w", err)
	}

	// Get release history to find the previous version
	history, err := i.Helm.RunHelmHistory(helmConf, radiusReleaseName)
	if err != nil {
		return fmt.Errorf("failed to get release history: %w", err)
	}

	if len(history) < 2 {
		return fmt.Errorf("no previous revision available for rollback. Current revision count: %d", len(history))
	}

	// Find the previous successful deployment with a different chart version
	// History is returned in chronological order (oldest first)
	var targetRevision int
	var currentRevision int
	var currentChartVersion string

	// Find the current deployed revision
	for _, h := range slices.Backward(history) {
		if h.Info.Status == "deployed" {
			currentRevision = h.Version
			if h.Chart != nil && h.Chart.Metadata != nil {
				currentChartVersion = h.Chart.Metadata.Version
			}
			break
		}
	}

	// Look for the most recent revision with an OLDER chart version
	// We need to find a revision that's chronologically older than the current one
	var currentRevisionIndex int = -1

	// First, find the index of the current revision in the history
	for i, release := range history {
		if release.Version == currentRevision {
			currentRevisionIndex = i
			break
		}
	}

	if currentRevisionIndex == -1 {
		return fmt.Errorf("could not find current revision in history")
	}

	// Parse current version for comparison
	currentSemver, err := semver.NewVersion(currentChartVersion)
	if err != nil {
		return fmt.Errorf("invalid current chart version format: %s", currentChartVersion)
	}

	// Look backwards from the current revision for an older chart version
	for i := currentRevisionIndex - 1; i >= 0; i-- {
		if history[i].Info.Status == "deployed" || history[i].Info.Status == "superseded" {
			if history[i].Chart != nil && history[i].Chart.Metadata != nil {
				candidateVersion := history[i].Chart.Metadata.Version
				if candidateVersion != currentChartVersion {
					// Parse candidate version and compare
					candidateSemver, err := semver.NewVersion(candidateVersion)
					if err != nil {
						// Skip versions that can't be parsed
						continue
					}

					// Only rollback to a semantically older version
					if version.Compare(candidateSemver, currentSemver) < 0 {
						targetRevision = history[i].Version
						break
					}
				}
			}
		}
	}

	if targetRevision == 0 {
		return fmt.Errorf("no older version found for rollback. Current version %s is the oldest available", currentChartVersion)
	}

	// Find the target version name for the output message
	var targetChartVersion string
	for _, release := range history {
		if release.Version == targetRevision && release.Chart != nil && release.Chart.Metadata != nil {
			targetChartVersion = release.Chart.Metadata.Version
			break
		}
	}

	if _, err := rollbackProviderMode(history, targetRevision, kubeContext); err != nil {
		return err
	}
	return i.withRollbackCertificateOperation(ctx, kubeContext, clusterOptions.Radius.Namespace, releaseRevision(history, targetRevision), func(ctx context.Context) error {
		if err := i.stageRolledBackUCPAPIServerCA(ctx, kubeContext, clusterOptions.Radius.Namespace, helmConf, history, targetRevision); err != nil {
			return err
		}

		output.LogInfo("Rolling back Radius from version %s to version %s...", currentChartVersion, targetChartVersion)

		// Perform the rollback
		if err := checkCertificateOffOperation(ctx); err != nil {
			return err
		}
		applied, err := i.Helm.RunHelmRollback(helmConf, radiusReleaseName, targetRevision, true)
		if err != nil {
			return fmt.Errorf("failed to rollback Radius: %w", err)
		}
		if err := i.waitForRolledBackUCPAPIService(ctx, kubeContext, clusterOptions.Radius.Namespace, applied); err != nil {
			return err
		}

		output.LogInfo("Radius rollback completed successfully!")
		return nil
	})
}

// RollbackRadiusToRevision rolls back the Radius installation to a specific revision.
func (i *Impl) RollbackRadiusToRevision(ctx context.Context, kubeContext string, revision int) error {
	kubeContext, err := clikubernetes.ResolveKubeContext(kubeContext)
	if err != nil {
		return err
	}
	clusterOptions := NewDefaultClusterOptions()
	if err := i.guardCertificateRotation(ctx, kubeContext, clusterOptions.Radius.Namespace, "rollback", nil); err != nil {
		return err
	}

	// Initialize helm configuration
	flags := genericclioptions.ConfigFlags{
		Namespace: &clusterOptions.Radius.Namespace,
		Context:   &kubeContext,
	}
	helmConf, err := initHelmConfig(&flags)
	if err != nil {
		return fmt.Errorf("failed to initialize helm config: %w", err)
	}

	// Get release history to validate the target revision exists
	history, err := i.Helm.RunHelmHistory(helmConf, radiusReleaseName)
	if err != nil {
		return fmt.Errorf("failed to get release history: %w", err)
	}

	// Validate that the target revision exists
	var targetFound bool
	var targetChartVersion string
	for _, release := range history {
		if release.Version == revision {
			targetFound = true
			if release.Chart != nil && release.Chart.Metadata != nil {
				targetChartVersion = release.Chart.Metadata.Version
			}
			break
		}
	}

	if !targetFound {
		return fmt.Errorf("revision %d not found in release history", revision)
	}
	if _, err := rollbackProviderMode(history, revision, kubeContext); err != nil {
		return err
	}
	return i.withRollbackCertificateOperation(ctx, kubeContext, clusterOptions.Radius.Namespace, releaseRevision(history, revision), func(ctx context.Context) error {

		if err := i.stageRolledBackUCPAPIServerCA(ctx, kubeContext, clusterOptions.Radius.Namespace, helmConf, history, revision); err != nil {
			return err
		}

		if targetChartVersion != "" {
			output.LogInfo("Rolling back Radius to revision %d (version %s)...", revision, targetChartVersion)
		} else {
			output.LogInfo("Rolling back Radius to revision %d...", revision)
		}

		// Perform the rollback
		if err := checkCertificateOffOperation(ctx); err != nil {
			return err
		}
		applied, err := i.Helm.RunHelmRollback(helmConf, radiusReleaseName, revision, true)
		if err != nil {
			return fmt.Errorf("failed to rollback Radius to revision %d: %w", revision, err)
		}
		if err := i.waitForRolledBackUCPAPIService(ctx, kubeContext, clusterOptions.Radius.Namespace, applied); err != nil {
			return err
		}

		output.LogInfo("Radius rollback completed successfully!")
		return nil
	})
}

// GetRadiusRevisions returns information about all available revisions of the Radius installation.
func (i *Impl) GetRadiusRevisions(ctx context.Context, kubeContext string) ([]RevisionInfo, error) {
	clusterOptions := NewDefaultClusterOptions()

	// Initialize helm configuration
	flags := genericclioptions.ConfigFlags{
		Namespace: &clusterOptions.Radius.Namespace,
		Context:   &kubeContext,
	}
	helmConf, err := initHelmConfig(&flags)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize helm config: %w", err)
	}

	// Get release history
	history, err := i.Helm.RunHelmHistory(helmConf, radiusReleaseName)
	if err != nil {
		return nil, fmt.Errorf("failed to get release history: %w", err)
	}

	if len(history) == 0 {
		return nil, fmt.Errorf("no revisions found for Radius installation")
	}

	// Convert to RevisionInfo
	var revisions []RevisionInfo
	for _, release := range history {
		info := RevisionInfo{
			Revision:    release.Version,
			Status:      release.Info.Status.String(),
			Description: release.Info.Description,
		}

		if !release.Info.LastDeployed.IsZero() {
			info.UpdatedAt = release.Info.LastDeployed.Format("2006-01-02 15:04:05")
		}

		if release.Chart != nil && release.Chart.Metadata != nil {
			info.ChartVersion = release.Chart.Metadata.Version
		}

		revisions = append(revisions, info)
	}

	// Reverse the order so the latest revision is first
	for i, j := 0, len(revisions)-1; i < j; i, j = i+1, j-1 {
		revisions[i], revisions[j] = revisions[j], revisions[i]
	}

	return revisions, nil
}
