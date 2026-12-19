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

package helm

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/Masterminds/semver/v3"
	valuesutil "helm.sh/helm/v4/pkg/chart/common/util"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/cli/clierrors"
	clikubernetes "github.com/radius-project/radius/pkg/cli/kubernetes"
	"github.com/radius-project/radius/pkg/cli/output"
)

var errCertManagerControllerMissing = errors.New("no cert-manager controller is running")

// cert-manager versions. Bump both as upstream releases move: the default is the latest stable release and
// the minimum is the oldest release still supported upstream. See https://cert-manager.io/docs/releases/.
const (
	certManagerHelmRepo            = "https://charts.jetstack.io"
	certManagerReleaseName         = "cert-manager"
	CertManagerNamespace           = "cert-manager"
	CertManagerChartDefaultVersion = "v1.21.2"
	CertManagerMinimumVersion      = "1.20.0"

	certManagerCRDName            = "certificates.cert-manager.io"
	certManagerControllerSelector = "app.kubernetes.io/name=cert-manager,app.kubernetes.io/component=controller"
	certManagerVersionLabel       = "app.kubernetes.io/version"
)

// radManagedByLabels are the Helm release labels that mark a cert-manager release as installed by rad.
func radManagedByLabels() map[string]string {
	return map[string]string{"app.kubernetes.io/managed-by": "rad"}
}

type CertManagerChartOptions struct {
	ChartOptions
}

// certManagerInstallation describes the cert-manager found on a cluster.
type certManagerInstallation struct {
	Installed bool
	Version   string
	Namespace string
}

type certManagerClientsFunc func(kubeContext string) (kubernetes.Interface, apiextclient.Interface, error)

func newCertManagerClients(kubeContext string) (kubernetes.Interface, apiextclient.Interface, error) {
	config, err := clikubernetes.NewCLIClientConfig(kubeContext)
	if err != nil {
		return nil, nil, err
	}
	kubeClient, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, nil, err
	}
	apiextClient, err := apiextclient.NewForConfig(config)
	if err != nil {
		return nil, nil, err
	}
	return kubeClient, apiextClient, nil
}

// resolveAuthzMode returns the authorization mode the Radius chart will render from global.rbac. Values from the
// current invocation are merged over the stored release values, and both over chartDefaults, the values.yaml of the
// chart Helm applies, with Helm's own CoalesceTables, the merge Helm upgrade applies for ResetThenReuseValues, so null
// or non-map replacements clear stored flags and chart defaults like Helm does. Without chartDefaults, a chart that
// turns authorization on by default would render it while the user values say nothing.
func resolveAuthzMode(chartDefaults, stored, current map[string]any) (authz.Mode, error) {
	merged := resolveEffectiveChartValues(chartDefaults, stored, current)
	enabled, dryRun := rbacFlag(merged, "enabled"), rbacFlag(merged, "dryRun")

	switch {
	case enabled && dryRun:
		return "", fmt.Errorf("global.rbac.dryRun=true cannot be combined with global.rbac.enabled=true: dry run is a preflight check for installations that are not yet enforcing. global.rbac.dryRun=true may be stored from an earlier install or upgrade. To enforce, also set global.rbac.dryRun=false; to keep the dry run, set global.rbac.enabled=false")
	case dryRun:
		return authz.ModeDryRun, nil
	case enabled:
		return authz.ModeEnforce, nil
	default:
		return authz.ModeOff, nil
	}
}

// resolveEffectiveChartValues returns a fresh tree; Helm records only the user overrides.
func resolveEffectiveChartValues(chartDefaults, stored, current map[string]any) map[string]any {
	return valuesutil.CoalesceTables(valuesutil.CoalesceTables(copyValues(current), copyValues(stored)), copyValues(chartDefaults))
}

func rbacFlag(values map[string]any, key string) bool {
	global, _ := values["global"].(map[string]any)
	rbac, _ := global["rbac"].(map[string]any)
	return isTrue(rbac[key])
}

// detectCertManager finds cert-manager by its Certificate CRD and controller Deployment in any namespace.
func detectCertManager(ctx context.Context, kubeClient kubernetes.Interface, apiextClient apiextclient.Interface) (certManagerInstallation, error) {
	crdFound := true
	_, err := apiextClient.ApiextensionsV1().CustomResourceDefinitions().Get(ctx, certManagerCRDName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		crdFound = false
	} else if err != nil {
		return certManagerInstallation{}, fmt.Errorf("failed to check for the %s CRD: %w", certManagerCRDName, err)
	}

	deployments, err := kubeClient.AppsV1().Deployments(metav1.NamespaceAll).List(ctx, metav1.ListOptions{LabelSelector: certManagerControllerSelector})
	if err != nil {
		return certManagerInstallation{}, fmt.Errorf("failed to list cert-manager deployments: %w", err)
	}

	switch {
	case !crdFound && len(deployments.Items) == 0:
		return certManagerInstallation{}, nil
	case len(deployments.Items) == 0:
		return certManagerInstallation{}, fmt.Errorf("the %s CRD exists but %w. Repair or remove the existing cert-manager installation and retry", certManagerCRDName, errCertManagerControllerMissing)
	case !crdFound:
		return certManagerInstallation{}, fmt.Errorf("a cert-manager controller is running in namespace %q but the %s CRD is missing. Repair the existing cert-manager installation and retry", deployments.Items[0].Namespace, certManagerCRDName)
	}

	controller := deployments.Items[0]
	raw := controller.Labels[certManagerVersionLabel]
	if raw == "" {
		if container := certManagerControllerContainer(&controller); container != nil {
			raw = imageTag(container.Image)
		}
	}

	version, err := semver.NewVersion(raw)
	if err != nil {
		return certManagerInstallation{}, fmt.Errorf("could not determine the cert-manager version in namespace %q from label %s or the controller image", controller.Namespace, certManagerVersionLabel)
	}

	return certManagerInstallation{Installed: true, Version: version.String(), Namespace: controller.Namespace}, nil
}

// certManagerComponents maps each cert-manager component Radius needs to its app.kubernetes.io/name label. The
// cainjector copies ca.crt of Secret radius-apiserver-ca into the Radius APIService, and follows its renewals, so
// the Kubernetes API server can reach UCP.
var certManagerComponents = []struct{ component, name string }{
	{component: "controller", name: "cert-manager"},
	{component: "webhook", name: "webhook"},
	{component: "cainjector", name: "cainjector"},
}

// checkCertManagerReady fails unless the cert-manager controller, webhook and cainjector in namespace are rolled out
// and available, and the cainjector can inject the CA certificates of a Secret in radiusNamespace into an APIService.
// It calls warn when it cannot tell which container of the cainjector Deployment runs cainjector, so it cannot check
// its flags.
func checkCertManagerReady(ctx context.Context, client kubernetes.Interface, namespace, radiusNamespace string, warn func(format string, v ...any)) error {
	for _, c := range certManagerComponents {
		selector := "app.kubernetes.io/name=" + c.name + ",app.kubernetes.io/component=" + c.component
		deployments, err := client.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			return fmt.Errorf("failed to check cert-manager %s readiness in namespace %q: %w", c.component, namespace, err)
		}
		if len(deployments.Items) != 1 {
			return fmt.Errorf("cert-manager %s in namespace %q is not ready: expected one Deployment, found %d. Repair cert-manager and retry", c.component, namespace, len(deployments.Items))
		}
		deployment := deployments.Items[0]
		replicas := deploymentReplicas(&deployment)
		if replicas == 0 || deployment.Status.ObservedGeneration < deployment.Generation ||
			deployment.Status.UpdatedReplicas < replicas || deployment.Status.AvailableReplicas < replicas {
			return fmt.Errorf("cert-manager %s Deployment %s/%s is not ready. Wait for its rollout or repair cert-manager and retry", c.component, namespace, deployment.Name)
		}
		if c.component == "cainjector" {
			injectors := caInjectorContainers(&deployment)
			if injectors == nil {
				names := make([]string, 0, len(deployment.Spec.Template.Spec.Containers))
				for _, container := range deployment.Spec.Template.Spec.Containers {
					names = append(names, strconv.Quote(container.Name))
				}
				warn("Warning: rad could not tell which container of cert-manager cainjector Deployment %s/%s (%s) runs cainjector, so it did not check that cainjector can inject the CA certificate in Secret %s/%s into the Radius APIService",
					namespace, deployment.Name, strings.Join(names, ", "), radiusNamespace, ucpAPIServerCASecretName)
			}
			if problem := caInjectorProblem(injectors, namespace, radiusNamespace, warn); problem != "" {
				return fmt.Errorf("cert-manager cainjector Deployment %s/%s %s. Radius needs it to inject the CA certificate in Secret %s/%s into the Radius APIService. Remove that setting from cert-manager and retry", namespace, deployment.Name, problem, radiusNamespace, ucpAPIServerCASecretName)
			}
		}
	}
	return nil
}

// checkInstalledCertManagerReady fails unless cert-manager is installed, at least CertManagerMinimumVersion, and ready
// to issue and inject the CA certificate in Secret radius-apiserver-ca, as checkCertManagerReady decides. rad calls it before a command that does
// not install cert-manager itself, such as a rollback, applies a release that serves UCP from that CA.
func (i *Impl) checkInstalledCertManagerReady(ctx context.Context, kubeContext, radiusNamespace string) error {
	newClients := i.newCertManagerClients
	if newClients == nil {
		newClients = newCertManagerClients
	}
	kubeClient, apiextClient, err := newClients(kubeContext)
	if err != nil {
		return fmt.Errorf("failed to create Kubernetes clients: %w", err)
	}
	existing, err := detectCertManager(ctx, kubeClient, apiextClient)
	if err != nil {
		return err
	}
	if !existing.Installed {
		return fmt.Errorf("cert-manager is not installed, and the Radius release serves UCP's API server from a certificate that cert-manager issues. Install cert-manager, for example with rad upgrade kubernetes, and retry")
	}
	minimum := semver.MustParse(CertManagerMinimumVersion)
	if semver.MustParse(existing.Version).LessThan(minimum) {
		return fmt.Errorf("cert-manager v%s in namespace %q is older than the minimum supported version v%s. Upgrade cert-manager to v%s or later and retry", existing.Version, existing.Namespace, minimum, minimum)
	}
	return checkCertManagerReady(ctx, kubeClient, existing.Namespace, radiusNamespace, i.logInfo)
}

// caInjectorProblem describes a setting of the cainjector containers that stops cainjector from injecting the CA
// certificates of a Secret in radiusNamespace into an APIService, or returns "" when there is none. It reads the flags
// in Args, with the $(NAME) references to the container's environment that Kubernetes expands. podNamespace is the
// namespace of the cainjector pods. When it cannot resolve the value of --namespace, --ignore-namespaces or
// --enable-apiservices-injectable, it calls warn and does not check that setting; rad then reports the problem when the CA certificate never reaches the APIService.
func caInjectorProblem(injectors []corev1.Container, podNamespace, radiusNamespace string, warn func(format string, v ...any)) string {
	for _, container := range injectors {
		env := containerEnvironment(container, podNamespace)
		var argv []string
		var resolved []bool
		raw := container.Args
		// A command that runs cainjector passes the flags after the executable before the args.
		if len(container.Command) > 0 && isCAInjectorName(path.Base(container.Command[0])) {
			raw = slices.Concat(container.Command[1:], container.Args)
		}
		for _, arg := range raw {
			value, ok := expandContainerReferences(arg, env)
			argv = append(argv, value)
			resolved = append(resolved, ok)
		}
		var namespace, apiServices *string
		namespaceResolved := true
		for idx, arg := range argv {
			if !strings.HasPrefix(arg, "-") {
				continue
			}
			name, value, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
			_, rawValue, _ := strings.Cut(raw[idx], "=")
			valueResolved := resolved[idx]
			if !hasValue && name != "enable-apiservices-injectable" && idx+1 < len(argv) {
				value, rawValue, valueResolved = argv[idx+1], raw[idx+1], resolved[idx+1]
			}
			if !valueResolved {
				// rad cannot tell what cainjector receives, so it leaves the flag unchecked and says so for each it checks.
				switch name {
				case "namespace":
					namespace, namespaceResolved = &rawValue, false
				case "ignore-namespaces":
					warn("Warning: rad could not resolve the --ignore-namespaces value %q of cert-manager cainjector container %q, so it did not check that cainjector watches namespace %q",
						rawValue, container.Name, radiusNamespace)
				case "enable-apiservices-injectable":
					warn("Warning: rad could not resolve the --enable-apiservices-injectable value %q of cert-manager cainjector container %q, so it did not check that cainjector injects CA certificates into APIServices",
						rawValue, container.Name)
				}
				continue
			}
			switch name {
			case "enable-apiservices-injectable":
				// Boolean flags take their value only after "=".
				if !hasValue {
					value = "true"
				}
				apiServices = &value
			case "namespace":
				namespace, namespaceResolved = &value, true
			case "ignore-namespaces":
				if slices.Contains(strings.Split(value, ","), radiusNamespace) {
					return "ignores namespace " + strconv.Quote(radiusNamespace) + " by --ignore-namespaces"
				}
			}
		}
		if apiServices != nil {
			if enabled, err := strconv.ParseBool(*apiServices); err == nil && !enabled {
				return "sets --enable-apiservices-injectable=" + *apiServices
			}
		}
		if !namespaceResolved {
			warn("Warning: rad could not resolve the --namespace value %q of cert-manager cainjector container %q, so it did not check that cainjector watches namespace %q",
				*namespace, container.Name, radiusNamespace)
		} else if namespace != nil {
			if *namespace != "" && *namespace != radiusNamespace {
				return "is limited to namespace " + strconv.Quote(*namespace) + " by --namespace"
			}
		}
	}
	return ""
}

// containerEnvironment returns the environment variables of container that rad can resolve as the kubelet does:
// literal values, which may refer to variables defined before them, and the pod namespace. A variable whose value the
// kubelet resolves from another source maps to ok false.
func containerEnvironment(container corev1.Container, podNamespace string) map[string]containerEnvValue {
	env := map[string]containerEnvValue{}
	for _, variable := range container.Env {
		switch {
		case variable.ValueFrom == nil:
			value, ok := expandContainerReferences(variable.Value, env)
			env[variable.Name] = containerEnvValue{value: value, ok: ok}
		case variable.ValueFrom.FieldRef != nil && variable.ValueFrom.FieldRef.FieldPath == "metadata.namespace":
			env[variable.Name] = containerEnvValue{value: podNamespace, ok: true}
		default:
			env[variable.Name] = containerEnvValue{}
		}
	}
	return env
}

// containerEnvValue is the value of a container environment variable, and whether rad could resolve it.
type containerEnvValue struct {
	value string
	ok    bool
}

// expandContainerReferences expands the $(NAME) references in s to env as Kubernetes does for a container's command,
// args and environment: $$ is a literal $, and a reference to an undefined variable stays as written. ok is false when
// s refers to a variable that env does not define or cannot resolve.
func expandContainerReferences(s string, env map[string]containerEnvValue) (string, bool) {
	var out strings.Builder
	ok := true
	for idx := 0; idx < len(s); idx++ {
		if s[idx] != '$' || idx+1 >= len(s) {
			out.WriteByte(s[idx])
			continue
		}
		switch s[idx+1] {
		case '$':
			out.WriteByte('$')
			idx++
			continue
		case '(':
			end := strings.IndexByte(s[idx+2:], ')')
			if end < 0 {
				break
			}
			name := s[idx+2 : idx+2+end]
			if value, found := env[name]; found && value.ok {
				out.WriteString(value.value)
			} else {
				out.WriteString(s[idx : idx+3+end])
				ok = false
			}
			idx += 2 + end
			continue
		}
		out.WriteByte(s[idx])
	}
	return out.String(), ok
}

// caInjectorContainers returns the containers of deployment that run cainjector: those named, or running an image or
// command named, cainjector or cert-manager-cainjector. Flags of other containers, such as an injected service-mesh
// sidecar, do not configure cainjector. When it identifies none, it returns the only container, or nil when there are
// several, so rad never reads a sidecar's flags as cainjector's.
func caInjectorContainers(deployment *appsv1.Deployment) []corev1.Container {
	containers := deployment.Spec.Template.Spec.Containers
	var injectors []corev1.Container
	for _, container := range containers {
		image, _, _ := strings.Cut(container.Image, "@")
		image = path.Base(image)
		image, _, _ = strings.Cut(image, ":")
		command := ""
		if len(container.Command) > 0 {
			command = path.Base(container.Command[0])
		}
		if slices.ContainsFunc([]string{container.Name, image, command}, isCAInjectorName) {
			injectors = append(injectors, container)
		}
	}
	if len(injectors) == 0 && len(containers) == 1 {
		return containers
	}
	return injectors
}

// certManagerControllerContainer returns the container of deployment that runs the cert-manager controller: the one
// named, running an image named, or running an executable named cert-manager-controller. When it identifies none, it returns the only container,
// or nil when there are several, so rad never reads the version from a sidecar's image, such as an injected
// service-mesh proxy.
func certManagerControllerContainer(deployment *appsv1.Deployment) *corev1.Container {
	containers := deployment.Spec.Template.Spec.Containers
	for idx := range containers {
		image, _, _ := strings.Cut(containers[idx].Image, "@")
		image, _, _ = strings.Cut(path.Base(image), ":")
		command := ""
		if len(containers[idx].Command) > 0 {
			command = path.Base(containers[idx].Command[0])
		}
		if slices.Contains([]string{containers[idx].Name, image, command}, "cert-manager-controller") {
			return &containers[idx]
		}
	}
	if len(containers) == 1 {
		return &containers[0]
	}
	return nil
}

func isCAInjectorName(name string) bool {
	return name == "cainjector" || name == "cert-manager-cainjector"
}

// imageTag returns the tag of an image reference, ignoring any digest.
func imageTag(image string) string {
	image, _, _ = strings.Cut(image, "@")
	lastSlash := strings.LastIndex(image, "/")
	if i := strings.LastIndex(image, ":"); i > lastSlash {
		return image[i+1:]
	}
	return ""
}

// ensureCertManager makes cert-manager available when Radius authorization is enabled. It installs a pinned
// version when none exists, upgrades a release rad installed when upgrade is true or when that release is
// not deployed or its controller is missing, refuses pending Helm operations, reuses a supported
// installation it did not install, and fails when that installation is older than CertManagerMinimumVersion.
// Authorization is enabled when userValues, the values prepareRadiusChart read from the command line, merged over
// storedValues and chartDefaults, the values.yaml of the Radius chart rad applies, turn it on. With authorization off
// it returns without contacting the cluster.
func (i *Impl) ensureCertManager(ctx context.Context, options ClusterOptions, kubeContext string, chartDefaults, storedValues, userValues map[string]any, upgrade bool) error {
	return i.ensureCertManagerForRender(ctx, options, kubeContext, chartDefaults, storedValues, userValues, upgrade, nil)
}

func (i *Impl) ensureCertManagerForRender(ctx context.Context, options ClusterOptions, kubeContext string, chartDefaults, storedValues, userValues map[string]any, upgrade bool, checkProvider func() error) error {
	mode, err := resolveAuthzMode(chartDefaults, storedValues, userValues)
	if err != nil {
		return err
	}
	if mode == authz.ModeOff {
		return nil
	}

	operation := certManagerInstall
	// Turning authorization on again after Off reuses the healthy cert-manager that Off kept rather than downloading
	// its chart again; a later upgrade with authorization on upgrades it as usual.
	if _, reenabling := ctx.Value(reenableFromOffOperationKey{}).(*reenableFromOffOperation); upgrade && !reenabling {
		operation = certManagerUpgrade
	}
	return i.prepareCertManager(ctx, options, kubeContext, operation, checkProvider)
}

type certManagerOperation int

const (
	certManagerInstall certManagerOperation = iota
	certManagerUpgrade
	certManagerUpgradePreflight
)

func (i *Impl) prepareCertManager(ctx context.Context, options ClusterOptions, kubeContext string, operation certManagerOperation, checkProvider func() error) error {
	kubeContext, err := clikubernetes.ResolveKubeContext(kubeContext)
	if err != nil {
		return err
	}

	helmAction := NewHelmAction(i.Helm)
	chartOptions := options.CertManager.ChartOptions
	ownedRelease, err := helmAction.getRelease(kubeContext, chartOptions.ReleaseName, chartOptions.Namespace)
	if err != nil {
		return err
	}
	if ownedRelease != nil && revisionStatus(ownedRelease).IsPending() {
		return pendingCertManagerReleaseError(ownedRelease, chartOptions, kubeContext)
	}
	if !radOwnsCertManagerRelease(ownedRelease) {
		ownedRelease = nil
	}

	newClients := i.newCertManagerClients
	if newClients == nil {
		newClients = newCertManagerClients
	}
	var kubeClient kubernetes.Interface
	detect := func() (certManagerInstallation, error) {
		var apiextClient apiextclient.Interface
		var err error
		kubeClient, apiextClient, err = newClients(kubeContext)
		if err != nil {
			return certManagerInstallation{}, fmt.Errorf("failed to create Kubernetes clients: %w", err)
		}
		return detectCertManager(ctx, kubeClient, apiextClient)
	}

	if ownedRelease != nil {
		if ownedRelease.Chart == nil || ownedRelease.Chart.Metadata == nil {
			return fmt.Errorf("could not determine the rad-owned cert-manager chart version; repair its Helm release metadata and retry")
		}
		installedVersion, err := semver.NewVersion(ownedRelease.Chart.Metadata.Version)
		if err != nil {
			return fmt.Errorf("invalid rad-owned cert-manager chart version: %w", err)
		}
		targetVersion, err := semver.NewVersion(chartOptions.ChartVersion)
		if err != nil {
			return fmt.Errorf("invalid cert-manager target chart version: %w", err)
		}
		newer := installedVersion.GreaterThan(targetVersion)
		if operation == certManagerInstall || newer {
			healthy := ownedRelease.Info != nil && ownedRelease.Info.Status == releasecommon.StatusDeployed
			if healthy {
				existing, err := detect()
				if err != nil && !errors.Is(err, errCertManagerControllerMissing) {
					return err
				}
				healthy = err == nil && existing.Installed
				if healthy {
					if err := checkCertManagerReady(ctx, kubeClient, existing.Namespace, options.Radius.Namespace, i.logInfo); err != nil {
						return err
					}
				}
			}
			if healthy {
				output.LogInfo("Using cert-manager installed by rad in namespace %s", chartOptions.Namespace)
				return nil
			}
			if newer {
				return fmt.Errorf("rad-owned cert-manager v%s is newer than target v%s but is not healthy. Repair it at its current version and retry; rad will not downgrade it", installedVersion, targetVersion)
			}
			output.LogInfo("Repairing cert-manager installed by rad...")
		} else if operation != certManagerUpgradePreflight {
			output.LogInfo("Upgrading cert-manager...")
		}
		if checkProvider != nil {
			existing, err := detect()
			if err != nil && !errors.Is(err, errCertManagerControllerMissing) {
				return err
			}
			if existing.Installed && err == nil {
				if err := checkProvider(); err != nil {
					return err
				}
			}
		}
		if operation == certManagerUpgradePreflight {
			return nil
		}
		helmChart, helmConf, err := loadChart(ctx, helmAction, chartOptions, kubeContext)
		if err != nil {
			return fmt.Errorf("failed to prepare cert-manager Helm chart, err: %w", err)
		}
		if _, err := i.Helm.RunHelmUpgrade(helmConf, helmChart, buildCertManagerValues(), chartOptions.ReleaseName, chartOptions.Namespace, chartOptions.Wait, true, chartOptions.Timeout); err != nil {
			return fmt.Errorf("failed to upgrade cert-manager, err: %w", err)
		}
		// The upgrade reuses the values of the release, which can configure cainjector so it cannot inject Radius's CA.
		existing, err := detect()
		if err != nil {
			return err
		}
		if !existing.Installed {
			return fmt.Errorf("cert-manager is not running after rad upgraded it in namespace %q. Repair cert-manager and retry", chartOptions.Namespace)
		}
		return checkCertManagerReady(ctx, kubeClient, existing.Namespace, options.Radius.Namespace, i.logInfo)
	}

	existing, err := detect()
	if err != nil {
		return err
	}

	if existing.Installed {
		minimum := semver.MustParse(CertManagerMinimumVersion)
		if semver.MustParse(existing.Version).LessThan(minimum) {
			return fmt.Errorf("cert-manager v%s in namespace %q is older than the minimum supported version v%s. Upgrade cert-manager to v%s or later and retry; rad does not upgrade a cert-manager it did not install", existing.Version, existing.Namespace, minimum, minimum)
		}
		if err := checkCertManagerReady(ctx, kubeClient, existing.Namespace, options.Radius.Namespace, i.logInfo); err != nil {
			return err
		}
		output.LogInfo("Using existing cert-manager v%s in namespace %s", existing.Version, existing.Namespace)
		return nil
	}

	if operation == certManagerUpgradePreflight {
		output.LogInfo("cert-manager is not installed; the upgrade will install cert-manager %s before Radius and then repeat the checks that need its API.", chartOptions.ChartVersion)
		return nil
	}
	output.LogInfo("Installing cert-manager %s...", chartOptions.ChartVersion)
	helmChart, helmConf, err := loadChart(ctx, helmAction, chartOptions, kubeContext)
	if err != nil {
		return fmt.Errorf("failed to prepare cert-manager Helm chart, err: %w", err)
	}
	if _, err := i.Helm.RunHelmInstall(helmConf, helmChart, buildCertManagerValues(), chartOptions.ReleaseName, chartOptions.Namespace, chartOptions.Wait, chartOptions.Timeout, radManagedByLabels()); err != nil {
		return fmt.Errorf("failed to install cert-manager, err: %w", err)
	}
	return nil
}

func radOwnsCertManagerRelease(rel *releasev1.Release) bool {
	if rel == nil {
		return false
	}
	for k, v := range radManagedByLabels() {
		if rel.Labels[k] != v {
			return false
		}
	}
	return true
}

// PendingCertManagerReleaseError reports a pending Helm revision that blocks changes to cert-manager.
type PendingCertManagerReleaseError struct{ *clierrors.ErrorMessage }

func pendingCertManagerReleaseError(rel *releasev1.Release, options ChartOptions, kubeContext string) error {
	target := "current kubeconfig context"
	if !clikubernetes.IsUnnamedKubeContext(kubeContext) {
		target = fmt.Sprintf("context %q", kubeContext)
	}
	recovery := "A pending install may have no successful revision to roll back to. Have the installation's operator inspect any partially created resources and plan recovery without removing shared resources."
	if revisionStatus(rel) != releasecommon.StatusPendingInstall {
		recovery = fmt.Sprintf("If the operation was interrupted, have the installation's operator review the history and the changes a rollback would make. "+
			"Only then consider %s; replace REVISION with a known-good revision from the history. A rollback can change or delete shared resources and issuer configuration.",
			secretDriverHelmCommand(kubeContext, options.Namespace, "rollback "+options.ReleaseName+" REVISION --wait"))
	}
	if !radOwnsCertManagerRelease(rel) {
		recovery += " This release is not owned by rad; coordinate recovery with the installation's operator rather than taking ownership."
	}
	retry := retryRadCommand(kubeContext)
	if clikubernetes.IsUnnamedKubeContext(kubeContext) {
		recovery += " " + unnamedContextWarning
	} else {
		// rad init has no --kubecontext flag; it selects the context with a prompt.
		retry += fmt.Sprintf(" (for rad init, rerun rad init --full and select context %q)", kubeContext)
	}

	return &PendingCertManagerReleaseError{clierrors.Message("cert-manager Helm release %q in namespace %q (%s), revision %d is %s. "+
		"A Helm operation may still be running; wait for it to finish and retry. Pending status alone does not prove that the operation was interrupted. "+
		"Before recovery, confirm that no Helm operation is active. Inspect the release with %s and %s, and inspect its workloads with %s. "+
		"Check other workloads' certificates and issuers with %s. %s "+
		"rad reads Helm release history from Secrets in the cluster that the context selects, so run the helm commands with HELM_DRIVER=secret and without HELM_KUBEAPISERVER, which would send them to another API server. "+
		"The suggested commands use POSIX shell syntax and quoting. In PowerShell, first run $env:HELM_DRIVER=\"secret\" and Remove-Item Env:HELM_KUBEAPISERVER -ErrorAction SilentlyContinue; "+
		"in cmd.exe, first run set HELM_DRIVER=secret and set HELM_KUBEAPISERVER=. Then omit the HELM_KUBEAPISERVER= HELM_DRIVER=secret prefix, and quote the context name for that shell. "+
		"Back up release history, issuer keys and certificate Secrets before recovery. "+
		"Do not uninstall cert-manager or delete its CRDs or Helm release Secrets as a shortcut: this can destroy certificates used by other workloads or orphan resources. "+
		"After the operator resolves the pending state, %s. rad has not changed the cert-manager release.",
		options.ReleaseName, options.Namespace, target, rel.Version, revisionStatus(rel),
		secretDriverHelmCommand(kubeContext, options.Namespace, "status "+options.ReleaseName),
		secretDriverHelmCommand(kubeContext, options.Namespace, "history "+options.ReleaseName),
		kubectlCommand(kubeContext, options.Namespace, "get deployments,jobs,pods"),
		kubectlCommand(kubeContext, "", "get certificates,certificaterequests,issuers,clusterissuers,orders.acme.cert-manager.io,challenges.acme.cert-manager.io -A"),
		recovery, retry)}
}

const unnamedContextWarning = "No named kubeconfig context was selected; before running any suggested command, explicitly select and verify the cluster that rad inspected."

// UnnamedContextGuidance returns, preceded by a space, the warning to verify the target cluster before running a
// suggested command when kubeContext names no kubeconfig context, which the command cannot carry; otherwise "".
func UnnamedContextGuidance(kubeContext string) string {
	if clikubernetes.IsUnnamedKubeContext(kubeContext) {
		return " " + unnamedContextWarning
	}
	return ""
}

// retryRadCommand tells the operator to retry rad against the cluster that kubeContext selects.
func retryRadCommand(kubeContext string) string {
	if clikubernetes.IsUnnamedKubeContext(kubeContext) {
		return "retry the same rad command"
	}
	return "retry the same rad command with --kubecontext " + QuoteFlagValue(kubeContext)
}

// secretDriverHelmCommand returns a helm command that reads the same release storage as rad, whatever HELM_DRIVER
// the operator's shell sets. It clears HELM_KUBEAPISERVER, which the helm CLI applies over the API server of the
// context, so the command reaches the cluster that rad inspected. rad itself does not read HELM_KUBEAPISERVER.
func secretDriverHelmCommand(kubeContext string, namespace string, arguments string) string {
	return "HELM_KUBEAPISERVER= HELM_DRIVER=" + helmDriverSecret + " " + helmCommand(kubeContext, namespace, arguments)
}

// CertManagerRelease identifies one revision of one installation of the cert-manager release that rad installed. The
// zero value means that rad does not own a settled release.
type CertManagerRelease struct {
	Revision int
	// StorageUID is the UID of the Secret in which Helm stores Revision. Helm numbers revisions from 1 again after an
	// uninstall and a fresh install, so a replacement release can reuse Revision but not StorageUID.
	StorageUID types.UID
}

// CertManagerInstalledByRad returns the settled cert-manager release that rad installed, or the zero value when rad
// does not own one. It reports an error for an owned pending release.
func (i *Impl) CertManagerInstalledByRad(kubeContext string) (CertManagerRelease, error) {
	kubeContext, err := clikubernetes.ResolveKubeContext(kubeContext)
	if err != nil {
		return CertManagerRelease{}, err
	}
	return i.checkCertManagerUninstall(context.Background(), NewDefaultClusterOptions().CertManager.ChartOptions, kubeContext)
}

// checkCertManagerUninstall returns the settled cert-manager release that rad owns, or the zero value when rad does not
// own one.
func (i *Impl) checkCertManagerUninstall(ctx context.Context, options ChartOptions, kubeContext string) (CertManagerRelease, error) {
	rel, err := NewHelmAction(i.Helm).getRelease(kubeContext, options.ReleaseName, options.Namespace)
	if err != nil || !radOwnsCertManagerRelease(rel) {
		return CertManagerRelease{}, err
	}
	if revisionStatus(rel).IsPending() {
		return CertManagerRelease{}, pendingCertManagerReleaseError(rel, options, kubeContext)
	}
	uid, err := i.certManagerStorageUID(ctx, options, kubeContext, rel.Version)
	if err != nil {
		return CertManagerRelease{}, err
	}
	return CertManagerRelease{Revision: rel.Version, StorageUID: uid}, nil
}

// certManagerStorageUID returns the UID of the Secret in which Helm stores revision of the cert-manager release. rad
// always reads releases with the secret driver, so the Secret exists unless the release changed since rad read it.
func (i *Impl) certManagerStorageUID(ctx context.Context, options ChartOptions, kubeContext string, revision int) (types.UID, error) {
	newClient := i.newCertManagerStorageClient
	if newClient == nil {
		newClient = newCertManagerStorageClient
	}
	client, err := newClient(kubeContext)
	if err != nil {
		return "", err
	}
	name := fmt.Sprintf("%s.%s.v%d", storage.HelmStorageType, options.ReleaseName, revision)
	secret, err := client.CoreV1().Secrets(options.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to read Helm release Secret %s/%s: %w", options.Namespace, name, err)
	}
	return secret.UID, nil
}

func newCertManagerStorageClient(kubeContext string) (kubernetes.Interface, error) {
	config, err := clikubernetes.NewCLIClientConfig(kubeContext)
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(config)
}

// certManagerResources are the cert-manager resources that other workloads may depend on. Uninstalling
// cert-manager deletes its CRDs, which deletes every one of these resources in the cluster.
var certManagerResources = []schema.GroupVersionResource{
	{Group: "cert-manager.io", Version: "v1", Resource: "certificates"},
	{Group: "cert-manager.io", Version: "v1", Resource: "certificaterequests"},
	{Group: "cert-manager.io", Version: "v1", Resource: "issuers"},
	{Group: "cert-manager.io", Version: "v1", Resource: "clusterissuers"},
	{Group: "acme.cert-manager.io", Version: "v1", Resource: "orders"},
	{Group: "acme.cert-manager.io", Version: "v1", Resource: "challenges"},
}

func newCertManagerDynamicClient(kubeContext string) (dynamic.Interface, error) {
	config, err := clikubernetes.NewCLIClientConfig(kubeContext)
	if err != nil {
		return nil, err
	}
	return dynamic.NewForConfig(config)
}

// certManagerParents maps each cert-manager kind that a Radius Certificate creates to the group and kind of the
// controller that creates it: a Certificate creates CertificateRequests, which create ACME Orders, which create Challenges.
var certManagerParents = map[schema.GroupKind]schema.GroupKind{
	{Group: "cert-manager.io", Kind: "CertificateRequest"}: {Group: "cert-manager.io", Kind: "Certificate"},
	{Group: "acme.cert-manager.io", Kind: "Order"}:         {Group: "cert-manager.io", Kind: "CertificateRequest"},
	{Group: "acme.cert-manager.io", Kind: "Challenge"}:     {Group: "acme.cert-manager.io", Kind: "Order"},
}

// foreignCertManagerResources lists cert-manager resources outside radiusNamespace. ClusterIssuers always count.
// Issuers and Certificates in radiusNamespace also count unless the Radius Helm release owns them: issuerRef lets an
// operator place them there, and removing cert-manager would delete them with the CRDs. They count as well when they
// have the helm.sh/resource-policy: keep annotation, because Helm left them when it uninstalled Radius and removing the
// CRDs would delete them anyway. Other kinds in radiusNamespace
// count unless their controller is, by group, kind and UID, a Certificate of the Radius Helm release or a descendant
// of one; another controller may use them without a Certificate. certManagerResources lists parents before children.
func foreignCertManagerResources(ctx context.Context, client dynamic.Interface, radiusNamespace, radiusReleaseName string) ([]string, error) {
	var found []string
	radiusOwned := map[types.UID]schema.GroupKind{}
	for _, gvr := range certManagerResources {
		list, err := client.Resource(gvr).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("failed to list %s: %w", gvr.Resource, err)
		}
		for _, item := range list.Items {
			switch ns := item.GetNamespace(); ns {
			case radiusNamespace:
				var foreign bool
				kind := item.GroupVersionKind().GroupKind()
				switch item.GetKind() {
				case "Issuer", "Certificate":
					foreign = !helmOwned(&item, radiusNamespace, radiusReleaseName) || helmKept(&item)
				default:
					foreign = !radiusCertManagerDescendant(&item, kind, radiusOwned)
				}
				if foreign {
					found = append(found, ns+"/"+item.GetKind()+"/"+item.GetName())
				} else if kind.Kind != "Issuer" {
					radiusOwned[item.GetUID()] = kind
				}
			case "":
				found = append(found, item.GetKind()+"/"+item.GetName())
			default:
				found = append(found, ns+"/"+item.GetKind()+"/"+item.GetName())
			}
		}
	}
	return found, nil
}

// radiusCertManagerDescendant reports whether the controller of item, of kind, is the parent kind that creates it and
// is one of radiusOwned, the Radius Certificates and descendants listed so far.
func radiusCertManagerDescendant(item metav1.Object, kind schema.GroupKind, radiusOwned map[types.UID]schema.GroupKind) bool {
	parent, ok := certManagerParents[kind]
	controller := metav1.GetControllerOf(item)
	if !ok || controller == nil || controller.UID == "" {
		return false
	}
	gv, err := schema.ParseGroupVersion(controller.APIVersion)
	if err != nil || (schema.GroupKind{Group: gv.Group, Kind: controller.Kind}) != parent {
		return false
	}
	owned, ok := radiusOwned[controller.UID]
	return ok && owned == parent
}

func (i *Impl) certManagerUninstallCandidate(ctx context.Context, options ChartOptions, kubeContext string) (CertManagerRelease, error) {
	owned, err := i.checkCertManagerUninstall(ctx, options, kubeContext)
	var pending *PendingCertManagerReleaseError
	if errors.As(err, &pending) {
		return CertManagerRelease{}, err
	}
	// A canceled or expired caller must stop the uninstall rather than proceed with cert-manager kept.
	if err != nil && ctx.Err() != nil {
		return CertManagerRelease{}, err
	}
	if err != nil {
		i.logInfo("Keeping cert-manager: could not check whether rad installed it: %v", err)
		return CertManagerRelease{}, nil
	}
	return owned, nil
}

// uninstallCertManager refuses an owned pending release. It skips foreign releases, releases used by other
// workloads, and releases whose ownership or use cannot be checked. expected is the release that the caller checked
// earlier; uninstallCertManager refuses to remove any other revision or installation.
func (i *Impl) uninstallCertManager(ctx context.Context, options ClusterOptions, kubeContext string, expected CertManagerRelease) error {
	chartOptions := options.CertManager.ChartOptions
	current, err := i.certManagerUninstallCandidate(ctx, chartOptions, kubeContext)
	if err != nil || current.Revision == 0 {
		return err
	}
	if current != expected {
		return certManagerRevisionChangedError(chartOptions, kubeContext, expected, current)
	}
	newClient := i.newCertManagerDynamicClient
	if newClient == nil {
		newClient = newCertManagerDynamicClient
	}
	client, err := newClient(kubeContext)
	var foreign []string
	if err == nil {
		foreign, err = foreignCertManagerResources(ctx, client, options.Radius.Namespace, options.Radius.ReleaseName)
	}
	if err != nil && ctx.Err() != nil {
		return err
	}
	if err != nil {
		i.logInfo("Keeping cert-manager: could not check whether other workloads use it: %v", err)
		return nil
	}
	if len(foreign) > 0 {
		i.logInfo("Keeping cert-manager: other workloads use it (%d resources, e.g. %s)", len(foreign), foreign[0])
		return nil
	}
	// Another Helm operation can start while rad lists resources, so check the release again right before removing it.
	current, err = i.certManagerUninstallCandidate(ctx, chartOptions, kubeContext)
	if err != nil || current.Revision == 0 {
		return err
	}
	if current != expected {
		return certManagerRevisionChangedError(chartOptions, kubeContext, expected, current)
	}
	return i.uninstallHelmRelease(ctx, "cert-manager", chartOptions.ReleaseName, chartOptions.Namespace, kubeContext)
}

// NewCertManagerRevisionChangedError reports that the default cert-manager release changed from the release that the
// user confirmed to current.
func NewCertManagerRevisionChangedError(kubeContext string, confirmed, current CertManagerRelease) error {
	return certManagerRevisionChangedError(NewDefaultClusterOptions().CertManager.ChartOptions, kubeContext, confirmed, current)
}

func certManagerRevisionChangedError(options ChartOptions, kubeContext string, checked, current CertManagerRelease) error {
	change := fmt.Sprintf("changed from revision %d to %d", checked.Revision, current.Revision)
	if checked.Revision == current.Revision {
		change = fmt.Sprintf("was replaced by another installation at revision %d", current.Revision)
	}
	return fmt.Errorf("cert-manager Helm release %q in namespace %q %s while rad checked it; rad has not changed it. %s",
		options.ReleaseName, options.Namespace, change, RetryAfterHelmOperationGuidance(kubeContext))
}

// RetryAfterHelmOperationGuidance tells the operator to confirm that no Helm operation is active and then retry rad
// against the cluster that kubeContext selects.
func RetryAfterHelmOperationGuidance(kubeContext string) string {
	message := "Confirm that no Helm operation is active, then " + retryRadCommand(kubeContext) + "."
	if clikubernetes.IsUnnamedKubeContext(kubeContext) {
		message += " " + unnamedContextWarning
	}
	return message
}

// UninstallCertManager removes cert-manager on its own, with the same ownership, other-workload and revision checks
// that UninstallRadius applies. certManager is the release that the user confirmed; the zero value removes nothing.
// It does not touch the Radius or Contour releases.
func (i *Impl) UninstallCertManager(ctx context.Context, clusterOptions ClusterOptions, kubeContext string, certManager CertManagerRelease) error {
	if certManager.Revision <= 0 {
		return nil
	}
	kubeContext, err := clikubernetes.ResolveKubeContext(kubeContext)
	if err != nil {
		return err
	}
	return i.uninstallCertManager(ctx, clusterOptions, kubeContext, certManager)
}

// buildCertManagerValues installs the CRDs with the release and removes them on uninstall, so a later
// install does not find CRDs without a controller.
func buildCertManagerValues() map[string]any {
	return map[string]any{"crds": map[string]any{"enabled": true, "keep": false}}
}
