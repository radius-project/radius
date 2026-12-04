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

package kubernetes

import (
	"context"
	"fmt"
	"strings"

	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/cmd/commonflags"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/helm"
	clikubernetes "github.com/radius-project/radius/pkg/cli/kubernetes"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/upgrade"
	"github.com/radius-project/radius/pkg/upgrade/preflight"
	"github.com/radius-project/radius/pkg/version"
	"github.com/spf13/cobra"
)

// NewCommand creates an instance of the `rad upgrade kubernetes` command and runner.
func NewCommand(factory framework.Factory) (*cobra.Command, framework.Runner) {
	runner := NewRunner(factory)

	cmd := &cobra.Command{
		Use:   "kubernetes",
		Short: "Upgrades Radius on a Kubernetes cluster",
		Long: `Upgrade Radius in a Kubernetes cluster using the Radius Helm chart.
This command upgrades the Radius control plane in the cluster associated with the active workspace.
To upgrade Radius in a different cluster, switch to the appropriate workspace first using 'rad workspace switch'.

By default, the upgrade preserves any values that were previously set on the existing Helm release.
This means non-default settings configured during install or earlier upgrades (for example
'global.azureWorkloadIdentity.enabled=true' or 'database.enabled=true') are carried forward
automatically — the upgrade starts from the new chart's defaults, re-applies the previously
stored user-supplied values, and then overlays any --set / --set-file values provided in the
current invocation. Pass --reset-values to opt out and use only the current --set flags plus
the new chart's defaults (this mirrors 'helm upgrade --reset-values').

Omitted certificate flags preserve the installed signing CA and trust. '--reset-values' cannot
discard stored certificate settings. '--ca-secret' or '--ca-cert' with '--ca-key' can confirm the
same dedicated CA. '--cert-issuer Issuer/name' or 'ClusterIssuer/name' can confirm the stored
external issuer, optionally with its unchanged public '--ca-bundle'. A connected render checks issuer readiness only. Operators must bind approval to the selected
issuer, actual request namespace and sole permitted receiver URI or aggregation DNS name,
without any bypass grant.
Mode, signing Secret, issuer and trust changes require coordinated CA migration.
Turning authorization on with a dedicated CA or external issuer also requires the paired
certificate lifecycle, even when the certificate flags confirm the stored selection.
Certificate validation cannot be bypassed with '--skip-preflight'; '--preflight-only'
performs the same live validation without changing resources or Helm history.
'--preflight-only' also plans the upgrade route. It reads the list of allowed release-to-release
transitions and checks that each release on the route is published. It prints each step. If the
inventory has no route, it falls back to the single-step version check that the upgrade uses, and
it fails when that check also rejects the target. When the route has more than one step, the cluster
checks run for the first step only. The later steps are checked after the earlier steps are
installed. Planning does not change the cluster.
Both TLS providers retain the selected CA: provider radius requires receiver SPIFFE URI and UCP
aggregation DNS profiles; external requires aggregation DNS only. Local CA feasibility is not
proof of issuance by an external backend. Public trust staging and convergence require the
paired certificate lifecycle implementation.

Replacing component images does not enable CA rotation or recovery in this CLI.
Rotation is blocked before any changes because the CLI cannot verify which trust
bundles the running components have loaded. Recovery after CA expiry or compromise
is not supported.

Warning: Radius RBAC is a work in progress. Full functionality is not guaranteed.
The 'global.rbac.enabled' and 'global.rbac.dryRun' Helm settings are experimental,
including when their values are preserved from a previous installation.
Do not rely on RBAC for production access control.

When Contour is installed, the upgrade also upgrades it. Contour chart values can be set with
'--contour-set' and '--contour-set-file'. They take precedence over the values stored on the Contour
release and over the values that Radius sets, and --reset-values discards the stored Contour values too.
Before it upgrades anything, Radius checks that the Contour upgrade does not delete CRDs or take over Gateway API
CRDs that belong to something else, and that Contour can use the Gateway API CRDs in the cluster.

The upgrade process includes preflight checks to ensure the cluster is ready for upgrade.
Preflight checks include:
- Kubernetes connectivity and permissions
- Helm connectivity and Radius installation status
- Version compatibility validation
- Cluster resource availability
- Custom configuration parameter validation
- Contour upgrade validation, with the same Contour values as the upgrade

Radius is installed in the 'radius-system' namespace. For more information visit https://docs.radapp.io/concepts/technical/architecture/.
`,
		Example: `# Upgrade Radius in the cluster of the active workspace
rad upgrade kubernetes

# Check which workspace is active
rad workspace show

# Switch to a different workspace before upgrading
rad workspace switch myworkspace
rad upgrade kubernetes

# Upgrade Radius with custom configuration
rad upgrade kubernetes --set key=value

# Upgrade Radius with a custom container registry
# Images will be pulled as: myregistry.azurecr.io/controller, myregistry.azurecr.io/ucpd, etc.
rad upgrade kubernetes --set global.imageRegistry=myregistry.azurecr.io

# Upgrade Radius to a specific version tag for all components
rad upgrade kubernetes --set global.imageTag=0.48

# Upgrade Radius with custom registry and tag
# Images will be pulled as: myregistry.azurecr.io/controller:0.48, etc.
rad upgrade kubernetes --set global.imageRegistry=myregistry.azurecr.io,global.imageTag=0.48

# Upgrade Radius with private registry and image pull secrets
# Note: Secret must be created in radius-system namespace first
rad upgrade kubernetes --set global.imageRegistry=myregistry.azurecr.io --set 'global.imagePullSecrets[0].name=regcred'

# Upgrade Radius with multiple image pull secrets for different registries
rad upgrade kubernetes --set 'global.imagePullSecrets[0].name=azure-cred' \
                       --set 'global.imagePullSecrets[1].name=aws-cred'

# Upgrade to a specific version
rad upgrade kubernetes --version 0.47.0

# Upgrade to the latest available version
rad upgrade kubernetes --version latest

# Upgrade Radius with values from a file
rad upgrade kubernetes --set-file global.rootCA.cert=/path/to/rootCA.crt

# Skip preflight checks (not recommended)
rad upgrade kubernetes --skip-preflight

# Run only preflight checks without upgrading
rad upgrade kubernetes --preflight-only

# Upgrade Radius using a Helm chart from specified file path
rad upgrade kubernetes --chart /root/radius/deploy/Chart

# Discard previously-stored Helm values and upgrade using only the current --set flags
# plus the new chart's defaults (mirrors 'helm upgrade --reset-values').
rad upgrade kubernetes --reset-values

# Upgrade Radius and Contour on a k3s cluster with Traefik, whose Gateway API CRDs lack TLSRoute,
# TCPRoute, and BackendTLSPolicy v1alpha3, by turning off the Contour features that use them
rad upgrade kubernetes --contour-set "contour.extraArgs={--disable-feature=tlsroutes,--disable-feature=tcproutes,--disable-feature=backendtlspolicies}"
`,
		Args: cobra.ExactArgs(0),
		RunE: framework.RunCommand(runner),
	}

	commonflags.AddKubeContextFlagVar(cmd, &runner.KubeContext)
	runner.Certificates.AddFlags(cmd.Flags())
	runner.TLS.AddFlags(cmd.Flags())
	cmd.Flags().StringVar(&runner.Chart, "chart", "", "Specify a file path to a helm chart to upgrade Radius from")
	cmd.Flags().StringVar(&runner.Version, "version", "", "Specify the version to upgrade to (default: CLI version, use 'latest' for latest available)")
	cmd.Flags().StringArrayVar(&runner.Set, "set", []string{}, "Set values on the command line (can specify multiple or separate values with commas: key1=val1,key2=val2)")
	cmd.Flags().StringArrayVar(&runner.SetFile, "set-file", []string{}, "Set values from files on the command line (can specify multiple or separate files with commas: key1=filename1,key2=filename2)")
	cmd.Flags().BoolVar(&runner.SkipPreflight, "skip-preflight", false, "Skip preflight checks before upgrade (not recommended)")
	cmd.Flags().BoolVar(&runner.PreflightOnly, "preflight-only", false, "Run only preflight checks without performing the upgrade")
	cmd.Flags().BoolVar(&runner.ResetValues, "reset-values", false, "Discard values previously stored on the Helm releases and use only the current --set / --set-file and --contour-set / --contour-set-file flags plus the new charts' defaults")
	cmd.Flags().StringArrayVar(&runner.ContourSet, "contour-set", []string{}, "Set Contour chart values on the command line when Contour is installed (can specify multiple or separate values with commas: key1=val1,key2=val2)")
	cmd.Flags().StringArrayVar(&runner.ContourSetFile, "contour-set-file", []string{}, "Set Contour chart values from files on the command line when Contour is installed (can specify multiple or separate files with commas: key1=filename1,key2=filename2)")

	return cmd, runner
}

// Runner is the Runner implementation for the `rad upgrade kubernetes` command.
type Runner struct {
	Helm   helm.Interface
	Output output.Interface

	KubeContext    string
	Chart          string
	Version        string
	Set            []string
	SetFile        []string
	SkipPreflight  bool
	PreflightOnly  bool
	ResetValues    bool
	ContourSet     []string
	ContourSetFile []string
	Certificates   helm.CertificateOptions
	TLS            helm.TLSProviderOptions

	// runChecks runs the preflight checks. Tests replace it so that the checks that need a cluster do not run.
	runChecks func(ctx context.Context, checks []preflight.PreflightCheck) error

	// contract replaces the compatibility inventory for the route plan. Tests use it.
	contract *upgrade.Contract
}

// NewRunner creates an instance of the runner for the `rad upgrade kubernetes` command.
func NewRunner(factory framework.Factory) *Runner {
	return &Runner{
		Helm:   factory.GetHelmInterface(),
		Output: factory.GetOutput(),
	}
}

// Validate runs validation for the `rad upgrade kubernetes` command.
func (r *Runner) Validate(cmd *cobra.Command, args []string) error {
	if r.SkipPreflight && r.PreflightOnly {
		return fmt.Errorf("cannot specify both --skip-preflight and --preflight-only")
	}
	if cmd != nil {
		if err := r.TLS.ValidateFlags(cmd.Flags()); err != nil {
			return err
		}
		return r.Certificates.ValidateFlags(cmd.Flags())
	}
	if err := r.TLS.ValidateFlags(nil); err != nil {
		return err
	}
	return r.Certificates.Validate()
}

// Run runs the `rad upgrade kubernetes` command.
func (r *Runner) Run(ctx context.Context) error {
	kubeContext, err := clikubernetes.ResolveKubeContext(r.KubeContext)
	if err != nil {
		return err
	}
	r.KubeContext = kubeContext
	// Get current installation state
	state, err := r.Helm.CheckRadiusInstall(r.KubeContext)
	if err != nil {
		return fmt.Errorf("failed to check current Radius installation: %w", err)
	}

	if !state.RadiusInstalled {
		return fmt.Errorf("the Radius control plane is not currently installed. Use 'rad install kubernetes' to install Radius first")
	}

	currentVersion := state.RadiusVersion
	if r.Certificates.RotationPhase != "" || r.Certificates.RotateCA {
		if r.Chart != "" || r.Version != "" || len(r.Set) != 0 || len(r.SetFile) != 0 ||
			len(r.ContourSet) != 0 || len(r.ContourSetFile) != 0 || r.ResetValues || r.TLS.Provider != "" {
			return fmt.Errorf("CA rotation cannot be combined with TLS provider, chart, version, values, or Contour changes")
		}
		options := helm.PopulateDefaultClusterOptions(helm.CLIClusterOptions{Certificates: r.Certificates, TLS: r.TLS})
		options.RadiusReleaseValues = state.RadiusValues
		if r.PreflightOnly {
			return r.Helm.CheckRadiusCertificates(ctx, options, r.KubeContext)
		}
		if err := r.Helm.UpgradeRadius(ctx, options, r.KubeContext); err != nil {
			return err
		}
		r.Output.LogInfo("CA rotation phase %s completed.", r.Certificates.RotationPhase)
		return nil
	}

	// Resolve target version
	targetVersion, err := r.resolveTargetVersion()
	if err != nil {
		return fmt.Errorf("failed to resolve target version: %w", err)
	}

	r.Output.LogInfo("Current Radius version: %s", currentVersion)
	r.Output.LogInfo("Target Radius version: %s", targetVersion)

	// With --preflight-only, the checks run against the first release of the planned route. For a single step this is
	// the target, so the checks are the same as before.
	checkVersion := targetVersion
	if r.PreflightOnly {
		plan, err := r.planUpgrade(ctx, currentVersion, targetVersion)
		if err != nil {
			return err
		}
		if plan != nil {
			r.logPlan(plan)
			if len(plan.Steps) > 1 {
				checkVersion = plan.Steps[0].Target
			}
		}
	}

	// The preflight checks and the upgrade use the same options, so that they agree.
	cliOptions := helm.CLIClusterOptions{
		Certificates: r.Certificates,
		TLS:          r.TLS,
		Radius: helm.ChartOptions{
			ChartPath:    r.Chart,
			ChartVersion: checkVersion,
			SetArgs:      r.Set,
			SetFileArgs:  r.SetFile,
		},
		Contour: helm.ChartOptions{
			SetArgs:     r.ContourSet,
			SetFileArgs: r.ContourSetFile,
		},
		ResetValues: r.ResetValues,
	}
	clusterOptions := helm.PopulateDefaultClusterOptions(cliOptions)
	clusterOptions.RadiusReleaseValues = state.RadiusValues
	clusterOptions.RadiusReleaseChart = state.RadiusChart
	if r.PreflightOnly {
		if err := r.Helm.CheckRadiusCertificates(ctx, clusterOptions, r.KubeContext); err != nil {
			return err
		}
	}

	// Run preflight checks unless skipped
	if !r.SkipPreflight {
		err = r.runPreflightChecks(ctx, r.preflightChecks(currentVersion, checkVersion, clusterOptions))
		if err != nil {
			return wrapError(err, "preflight checks failed")
		}

		r.Output.LogInfo("✓ All preflight checks passed")
	}

	// If preflight-only mode, exit here
	if r.PreflightOnly {
		r.Output.LogInfo("Preflight checks completed successfully. Upgrade was not performed due to --preflight-only flag.")
		return nil
	}

	// Perform the upgrade
	r.Output.LogInfo("Upgrading Radius from version %s to %s...", currentVersion, targetVersion)

	err = r.Helm.UpgradeRadius(ctx, clusterOptions, r.KubeContext)
	if err != nil {
		return wrapError(err, "failed to upgrade Radius")
	}

	r.Output.LogInfo("✓ Radius upgrade completed successfully!")
	return nil
}

// preflightChecks returns the preflight checks to run before the upgrade, in order of importance. clusterOptions are
// the options of the upgrade.
func (r *Runner) preflightChecks(currentVersion, targetVersion string, clusterOptions helm.ClusterOptions) []preflight.PreflightCheck {
	return []preflight.PreflightCheck{
		// 1. Basic connectivity checks first
		preflight.NewKubernetesConnectivityCheck(r.KubeContext),
		preflight.NewHelmConnectivityCheck(r.Helm, r.KubeContext),

		// 2. Installation and version validation
		preflight.NewRadiusInstallationCheck(r.Helm, r.KubeContext),
		preflight.NewVersionCompatibilityCheck(currentVersion, targetVersion),

		// 3. Configuration validation (warnings only)
		preflight.NewCustomConfigValidationCheck(r.Set, r.SetFile, r.Chart, nil),

		// 4. Resource availability check (warnings only)
		preflight.NewKubernetesResourceCheck(r.KubeContext),

		// 5. Contour upgrade validation, which downloads the Contour chart when Contour is installed
		preflight.NewContourUpgradeCheck(r.Helm, clusterOptions, r.KubeContext),
	}
}

// runPreflightChecks executes the preflight checks before upgrade.
func (r *Runner) runPreflightChecks(ctx context.Context, checks []preflight.PreflightCheck) error {
	if r.runChecks != nil {
		return r.runChecks(ctx, checks)
	}

	registry := preflight.NewRegistry(r.Output)
	for _, check := range checks {
		registry.AddCheck(check)
	}

	// Run all checks - registry handles execution and logging
	_, err := registry.RunChecks(ctx)
	return err
}

// wrapError adds message to err. It returns a friendly error unchanged, so that the CLI shows it as is.
func wrapError(err error, message string) error {
	if clierrors.IsFriendlyError(err) {
		return err
	}

	return fmt.Errorf("%s: %w", message, err)
}

// resolveTargetVersion resolves the target version for upgrade based on user input.
func (r *Runner) resolveTargetVersion() (string, error) {
	// If no version specified, determine based on CLI version
	if r.Version == "" {
		cliVersion := version.Release()

		// For edge builds, default to latest stable version
		if cliVersion == "edge" {
			r.Output.LogInfo("Edge build detected. Upgrading to latest stable version...")
			latestVersion, err := r.Helm.GetLatestRadiusVersion(context.Background())
			if err != nil {
				return "", fmt.Errorf("failed to fetch latest Radius version: %w", err)
			}
			r.Output.LogInfo("Resolved to version: %s", latestVersion)
			return latestVersion, nil
		}

		// For stable releases, use CLI version
		return cliVersion, nil
	}

	// If user specified "latest", resolve to actual latest version
	if strings.ToLower(r.Version) == "latest" {
		latestVersion, err := r.Helm.GetLatestRadiusVersion(context.Background())
		if err != nil {
			return "", fmt.Errorf("failed to fetch latest Radius version: %w", err)
		}
		r.Output.LogInfo("Resolved 'latest' to version: %s", latestVersion)
		return latestVersion, nil
	}

	// Otherwise, use the specified version
	return r.Version, nil
}
