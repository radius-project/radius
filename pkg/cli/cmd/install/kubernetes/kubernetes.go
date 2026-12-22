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
	"time"

	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/cmd/commonflags"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/helm"
	clikubernetes "github.com/radius-project/radius/pkg/cli/kubernetes"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/version"
	"github.com/spf13/cobra"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NewCommand creates an instance of the `rad install kubernetes` command and runner.
//

// NewCommand creates a new Cobra command and a new Runner object, which is used to install Radius onto a Kubernetes cluster.
// It also adds flags to the command for setting values, reinstalling, and specifying a Helm chart.
func NewCommand(factory framework.Factory) (*cobra.Command, framework.Runner) {
	runner := NewRunner(factory)

	cmd := &cobra.Command{
		Use:   "kubernetes",
		Short: "Installs Radius onto a kubernetes cluster",
		Long: `Install Radius in a Kubernetes cluster using the Radius Helm chart.
By default 'rad install kubernetes' will install Radius with the version matching the rad CLI version.

Radius will be installed in the 'radius-system' namespace. For more information visit https://docs.radapp.io/concepts#technical-architecture

This command installs the Radius control plane only. It does not create a resource group,
an environment, or any recipes. Use 'rad init' to install Radius and set up a default
resource group, environment, and recipe pack for deploying applications.

Overrides can be set by specifying Helm chart values with the '--set' flag. For more information visit https://docs.radapp.io/guides/operations/kubernetes/install/.

Contour chart values can be set with '--contour-set' and '--contour-set-file'. They take precedence over the values that Radius sets.
When the cluster already has Gateway API CRDs from another installer, such as the Traefik chart in k3s, Radius uses them
instead of letting Contour take them over. Before it installs anything, Radius checks that they serve the versions that Contour needs,
and that installing Contour neither takes over nor deletes CRDs. On a k3s or RKE2 cluster that is still installing the Traefik CRDs,
Radius first waits for them. Radius then installs Contour, followed by the Radius control plane.
When Radius is installed but Contour is not, or the latest Contour release revision failed or did not finish, rerun the command with '--reinstall' to install or repair Contour.

For authorization-enabled installations, use '--ca-secret' for an existing dedicated signing CA
or '--ca-cert' with '--ca-key' to import one. The key is stored only in a create-only Kubernetes
Secret outside Helm ownership, retained on failure and uninstall. Without these flags the chart
uses its self-signed CAs. Use '--cert-issuer Issuer/name' or 'ClusterIssuer/name' with '--ca-bundle'
for an existing external issuer and exactly one public dedicated CA certificate, without its
key or parent chain. A connected render checks issuer readiness, not approval policy. Operators must restrict
approval to the selected issuer, actual request namespace and sole permitted receiver URI or
aggregation DNS name, without another grant that bypasses these restrictions.
Reinstall preserves stored certificate settings; switching modes, issuers or trust requires
coordinated CA migration.
Turning authorization on with a dedicated CA or external issuer, including a fresh installation,
requires the paired certificate lifecycle. This command rejects it before dependency or Secret changes.
Certificate flags apply to both TLS providers: internal SPIFFE server identities and UCP's
aggregation DNS certificate with provider radius, or aggregation DNS only with provider external.
CA validation checks the selected profiles and supplied parent constraints; it does not prove
that an external backend will issue them. Public trust staging and convergence require the paired
certificate lifecycle implementation.
`,
		Example: `# Install Radius with default settings in current Kubernetes context
rad install kubernetes

# Install Radius with default settings in specified Kubernetes context
rad install kubernetes --context mycluster

# Install Radius without Contour ingress controller
rad install kubernetes --skip-contour-install

# Install Radius on a k3s cluster with Traefik, whose Gateway API CRDs lack TLSRoute, TCPRoute, and
# BackendTLSPolicy v1alpha3, by turning off the Contour features that use them
rad install kubernetes --contour-set "contour.extraArgs={--disable-feature=tlsroutes,--disable-feature=tcproutes,--disable-feature=backendtlspolicies}"

# Install Radius with overrides in the current Kubernetes context
rad install kubernetes --set key=value

# Confirm the same operator-owned CA on an existing authorization-enabled installation
rad install kubernetes --reinstall --ca-secret my-radius-ca

# Confirm the same previously imported CA without passing its key through Helm values
rad install kubernetes --reinstall --ca-cert /path/to/ca.crt --ca-key /path/to/ca.key

# Confirm the same external issuer on an existing authorization-enabled installation
rad install kubernetes --reinstall --cert-issuer Issuer/radius-ca --ca-bundle /path/to/public-ca.pem

# Install Radius with a custom container registry
# Images will be pulled as: myregistry.azurecr.io/controller, myregistry.azurecr.io/ucpd, etc.
rad install kubernetes --set global.imageRegistry=myregistry.azurecr.io

# Install Radius with a specific version tag for all components
rad install kubernetes --set global.imageTag=0.48

# Install Radius with custom registry and tag
# Images will be pulled as: myregistry.azurecr.io/controller:0.48, etc.
rad install kubernetes --set global.imageRegistry=myregistry.azurecr.io,global.imageTag=0.48

# Install Radius with private registry and image pull secrets
# Note: Secret must be created in radius-system namespace first
rad install kubernetes --set global.imageRegistry=myregistry.azurecr.io --set 'global.imagePullSecrets[0].name=regcred'

# Install Radius with multiple image pull secrets for different registries
rad install kubernetes --set 'global.imagePullSecrets[0].name=azure-cred' \
                       --set 'global.imagePullSecrets[1].name=aws-cred'

# Install Radius with the intermediate root CA certificate in the current Kubernetes context
rad install kubernetes --set-file global.rootCA.cert=/path/to/rootCA.crt

# Install Radius with zipkin server for distributed tracing
rad install kubernetes --set global.zipkin.url=http://localhost:9411/api/v2/spans

# Install Radius with central prometheus monitoring service
rad install kubernetes --set global.prometheus.path=/customdomain.com/metrics,global.prometheus.port=443,global.rootCA.cert=/path/to/rootCA.crt

# Install Radius using a helmchart from specified file path
rad install kubernetes --chart /root/radius/deploy/Chart

# Force re-install Radius with latest version
rad install kubernetes --reinstall

# Install Radius with custom Terraform log level
rad install kubernetes --set global.terraform.loglevel=DEBUG

# Install Radius, allowing more time for the control plane to become ready on a slow cluster
rad install kubernetes --timeout 15m
`,
		Args: cobra.ExactArgs(0),
		RunE: framework.RunCommand(runner),
	}

	commonflags.AddKubeContextFlagVar(cmd, &runner.KubeContext)
	runner.Certificates.AddFlags(cmd.Flags())
	runner.TLS.AddFlags(cmd.Flags())
	cmd.Flags().BoolVar(&runner.Reinstall, "reinstall", false, "Specify to force reinstallation of Radius")
	cmd.Flags().StringVar(&runner.Chart, "chart", "", "Specify a file path to a helm chart to install Radius from")
	cmd.Flags().StringArrayVar(&runner.Set, "set", []string{}, "Set values on the command line (can specify multiple or separate values with commas: key1=val1,key2=val2)")
	cmd.Flags().StringArrayVar(&runner.SetFile, "set-file", []string{}, "Set values from files on the command line (can specify multiple or separate files with commas: key1=filename1,key2=filename2)")

	cmd.Flags().BoolVar(&runner.ContourDisabled, "skip-contour-install", false, "Install Contour ingress controller (enabled by default)")
	cmd.Flags().BoolVar(&runner.SkipRBAC, "skip-rbac", false, "Disable internal component RBAC and its dry run")
	cmd.Flags().StringVar(&runner.ContourChart, "contour-chart", "", "Specify a local file path to a helm chart to install Contour from")
	cmd.Flags().StringArrayVar(&runner.ContourSet, "contour-set", []string{}, "Set Contour chart values on the command line (can specify multiple or separate values with commas: key1=val1,key2=val2)")
	cmd.Flags().StringArrayVar(&runner.ContourSetFile, "contour-set-file", []string{}, "Set Contour chart values from files on the command line (can specify multiple or separate files with commas: key1=filename1,key2=filename2)")

	cmd.Flags().DurationVar(&runner.Timeout, "timeout", helm.DefaultInstallTimeout, "Specify how long to wait for the Radius control plane to become ready (for example 15m, 1h)")

	return cmd, runner
}

// Runner is the Runner implementation for the `rad install kubernetes` command.
type Runner struct {
	Helm   helm.Interface
	Output output.Interface

	KubeContext string

	// Radius
	Chart        string
	Set          []string
	SetFile      []string
	Certificates helm.CertificateOptions
	TLS          helm.TLSProviderOptions

	// Contour
	ContourDisabled bool
	ContourChart    string
	ContourSet      []string
	ContourSetFile  []string

	Reinstall bool
	SkipRBAC  bool

	// CurrentUser returns the Kubernetes user name of the installer. Defaults to a SelfSubjectReview.
	CurrentUser func(ctx context.Context, kubeContext string) (string, error)

	// Timeout is how long to wait for the Radius control plane resources to become ready.
	Timeout time.Duration
}

// NewRunner creates an instance of the runner for the `rad install kubernetes` command.
//

// NewRunner creates a new Runner struct with Helm and Output fields initialized with the HelmInterface and Output
// objects returned by the Factory's GetHelmInterface and GetOutput methods respectively.
func NewRunner(factory framework.Factory) *Runner {
	return &Runner{
		Helm:   factory.GetHelmInterface(),
		Output: factory.GetOutput(),
	}
}

// Validate runs validation for the `rad install kubernetes` command.
func (r *Runner) Validate(cmd *cobra.Command, args []string) error {
	if r.Timeout < 0 {
		return clierrors.Message("--timeout must not be negative, got %q.", r.Timeout)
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

// Run runs the `rad install kubernetes` command.
//

// Run checks if a Radius installation exists, and if it does, it either skips the installation or reinstalls it
// depending on the "Reinstall" flag. If no installation is found, it installs the version of Radius corresponding
// to the cli version. It then returns any errors that occur during the installation.
func (r *Runner) Run(ctx context.Context) error {
	set := append([]string(nil), r.Set...)
	if r.SkipRBAC {
		set = append(set, "global.rbac.enabled=false", "global.rbac.dryRun=false")
	}
	kubeContext, err := clikubernetes.ResolveKubeContext(r.KubeContext)
	if err != nil {
		return err
	}
	r.KubeContext = kubeContext
	cliOptions := helm.CLIClusterOptions{
		Certificates: r.Certificates,
		TLS:          r.TLS,
		Radius: helm.ChartOptions{
			Reinstall:   r.Reinstall,
			ChartPath:   r.Chart,
			SetArgs:     set,
			SetFileArgs: r.SetFile,
			Timeout:     r.Timeout,
		},
		Contour: helm.ChartOptions{
			Disabled:    r.ContourDisabled,
			ChartPath:   r.ContourChart,
			SetArgs:     r.ContourSet,
			SetFileArgs: r.ContourSetFile,
		},
	}

	state, err := r.Helm.CheckRadiusInstall(r.KubeContext)
	if err != nil {
		return err
	}

	if state.RadiusInstalled && !r.Reinstall {
		if state.RadiusBootstrapPending {
			return helm.BootstrapPendingError(r.KubeContext, helm.RadiusSystemNamespace)
		}
		if r.TLS.Provider != "" {
			return fmt.Errorf("Radius is already installed; use --reinstall to validate unchanged TLS provider settings. Provider changes require coordinated migration")
		}
		if r.Certificates.Specified() {
			return fmt.Errorf("Radius is already installed; use --reinstall to validate unchanged certificate settings. Certificate mode or CA changes require coordinated migration")
		}
		r.Output.LogInfo("Found existing Radius installation. Use '--reinstall' to force reinstallation.")
		// An earlier install can stop after Radius and before Contour, or leave a Contour release that is not deployed.
		if !r.ContourDisabled && (!state.ContourInstalled || state.ContourNeedsRepair()) {
			problem, action := "Contour is not installed.", "install"
			if state.ContourInstalled {
				problem, action = fmt.Sprintf("The latest revision of the Contour release has the status %s.", state.ContourStatus), "repair"
			}
			r.Output.LogInfo("%s To %s Contour, run:\n    %s\n"+
				"This also reinstalls Radius. If Contour cannot use the Gateway API CRDs in the cluster, the command stops before it changes anything and suggests the --contour-set values to add.%s",
				problem, action, r.reinstallCommand(), helm.UnnamedContextGuidance(r.KubeContext))
		}
		return nil
	}

	version := version.Version()
	if state.RadiusInstalled {
		r.Output.LogInfo("Reinstalling Radius version %s to namespace: %s...", version, helm.RadiusSystemNamespace)
	} else {
		r.Output.LogInfo("Installing Radius version %s to namespace: %s...", version, helm.RadiusSystemNamespace)
	}

	if enabled, _ := setValue(set, "rbac.enabled"); enabled == "true" && !hasSetValue(set, "rbac.bootstrapAdministrators") {
		// PROTOTYPE: the installing user becomes the first Radius administrator.
		user, err := r.currentUser(ctx)
		if err != nil {
			return clierrors.MessageWithCause(err, "Failed to identify the installing Kubernetes user for rbac.bootstrapAdministrators.")
		}
		escaped := strings.NewReplacer(`\`, `\\`, ",", `\,`, "{", `\{`, "}", `\}`).Replace(user)
		cliOptions.Radius.SetArgs = append(cliOptions.Radius.SetArgs, "rbac.bootstrapAdministrators={user:"+escaped+"}")
		r.Output.LogInfo("User authorization is enabled; %s will be the first Radius administrator.", user)
	}

	clusterOptions := helm.PopulateDefaultClusterOptions(cliOptions)
	clusterOptions.RadiusReleaseValues = state.RadiusValues
	clusterOptions.RadiusReleaseChart = state.RadiusChart
	clusterOptions.RadiusInstalled = state.RadiusInstalled

	err = r.Helm.InstallRadius(ctx, clusterOptions, r.KubeContext)
	if err != nil {
		return err
	}

	return nil
}

// setValue returns the last --set value for key. Comma-joined pairs are split.
func setValue(set []string, key string) (string, bool) {
	value, found := "", false
	for _, arg := range set {
		for _, pair := range strings.Split(arg, ",") {
			if k, v, ok := strings.Cut(pair, "="); ok && (k == key || strings.HasPrefix(k, key+"[")) {
				value, found = v, true
			}
		}
	}
	return value, found
}

func hasSetValue(set []string, key string) bool {
	_, found := setValue(set, key)
	return found
}

func (r *Runner) currentUser(ctx context.Context) (string, error) {
	if r.CurrentUser != nil {
		return r.CurrentUser(ctx, r.KubeContext)
	}
	client, _, err := clikubernetes.NewClientset(r.KubeContext)
	if err != nil {
		return "", err
	}
	review, err := client.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return "", err
	}
	if review.Status.UserInfo.Username == "" {
		return "", fmt.Errorf("SelfSubjectReview returned no user name")
	}
	return review.Status.UserInfo.Username, nil
}

// reinstallCommand returns the command that installs or repairs Contour on a cluster that has Radius, with the Radius
// and Contour flags of this invocation.
func (r *Runner) reinstallCommand() string {
	command := []string{"rad install kubernetes --reinstall"}
	if !clikubernetes.IsUnnamedKubeContext(r.KubeContext) {
		command = append(command, "--context", helm.QuoteFlagValue(r.KubeContext))
	}
	if r.Chart != "" {
		command = append(command, "--chart", helm.QuoteFlagValue(r.Chart))
	}
	for _, value := range r.Set {
		command = append(command, "--set", helm.QuoteFlagValue(value))
	}
	for _, value := range r.SetFile {
		command = append(command, "--set-file", helm.QuoteFlagValue(value))
	}
	if r.Timeout > 0 && r.Timeout != helm.DefaultInstallTimeout {
		command = append(command, "--timeout", r.Timeout.String())
	}
	if r.ContourChart != "" {
		command = append(command, "--contour-chart", helm.QuoteFlagValue(r.ContourChart))
	}
	for _, value := range r.ContourSet {
		command = append(command, "--contour-set", helm.QuoteFlagValue(value))
	}
	for _, value := range r.ContourSetFile {
		command = append(command, "--contour-set-file", helm.QuoteFlagValue(value))
	}

	return strings.Join(command, " ")
}
