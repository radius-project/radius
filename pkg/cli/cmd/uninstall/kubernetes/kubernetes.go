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
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/radius-project/radius/pkg/cli/connections"
	"github.com/radius-project/radius/pkg/cli/kubernetes"
	"github.com/radius-project/radius/pkg/cli/prompt"
	"github.com/radius-project/radius/pkg/cli/workspaces"

	"github.com/radius-project/radius/pkg/cli/cmd/commonflags"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/helm"
	"github.com/radius-project/radius/pkg/cli/output"
	corerpv20231001 "github.com/radius-project/radius/pkg/corerp/api/v20231001preview"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/types"
)

const (
	defaultPlaneScope = "/planes/radius/local"
	ucpAPIServiceName = "v1alpha3.api.ucp.dev"
	logWarningPrefix  = "Warning"
	defaultNamespace  = "default"
)

var radiusCRDs = []string{
	"deploymentresources.radapp.io",
	"deploymenttemplates.radapp.io",
	"recipes.radapp.io",
	"queuemessages.ucp.dev",
	"resources.ucp.dev",
}

type environmentCleanup struct {
	ID        string
	Namespace string
}

type cleanupPlan struct {
	HelmReleases []string
	// CertManager is the rad-owned cert-manager release in HelmReleases, or the zero value when the plan
	// keeps cert-manager.
	CertManager         helm.CertManagerRelease
	Environments        []environmentCleanup
	Namespaces          []string
	NamespaceUIDs       map[string]types.UID
	ProtectedNamespaces []string
	CRDs                []string
	APIServices         []string
	EnvDiscoveryFailed  bool
}

// NewCommand creates an instance of the `rad <fill in the blank>` command and runner.
//

// NewCommand creates a new Cobra command for uninstalling Radius from a Kubernetes cluster, which takes in a factory
// object and returns a Cobra command and a Runner object.
func NewCommand(factory framework.Factory) (*cobra.Command, framework.Runner) {
	runner := NewRunner(factory)

	cmd := &cobra.Command{
		Use:   "kubernetes",
		Short: "Uninstall Radius from a Kubernetes cluster",
		Long:  `Uninstall Radius from a Kubernetes cluster.`,
		Example: `# uninstall Radius from the current Kubernetes cluster
rad uninstall kubernetes

# uninstall Radius from a specific Kubernetes cluster based on the Kubeconfig context
rad uninstall kubernetes --kubecontext my-kubecontext`,
		Args: cobra.ExactArgs(0),
		RunE: framework.RunCommand(runner),
	}

	commonflags.AddKubeContextFlagVar(cmd, &runner.KubeContext)
	cmd.Flags().BoolVar(&runner.Purge, "purge", false, "Delete all data stored by Radius.")
	cmd.Flags().BoolVarP(&runner.AssumeYes, "yes", "y", false, "Automatically confirm uninstall prompts.")

	return cmd, runner
}

// Runner is the Runner implementation for the `rad uninstall kubernetes` command.
type Runner struct {
	Helm        helm.Interface
	Output      output.Interface
	Kubernetes  kubernetes.Interface
	Connections connections.Factory
	Prompter    prompt.Interface

	KubeContext string
	Purge       bool
	AssumeYes   bool
}

// NewRunner creates an instance of the runner for the `rad uninstall kubernetes` command.
func NewRunner(factory framework.Factory) *Runner {
	return &Runner{
		Helm:        factory.GetHelmInterface(),
		Output:      factory.GetOutput(),
		Kubernetes:  factory.GetKubernetesInterface(),
		Connections: factory.GetConnectionFactory(),
		Prompter:    factory.GetPrompter(),
		AssumeYes:   false,
	}
}

// Validate runs validation for the `rad uninstall kubernetes` command.
//

// Validate checks the command and arguments passed to it and returns an error if any of them are invalid.
func (r *Runner) Validate(cmd *cobra.Command, args []string) error {
	return nil
}

// Run runs the `rad uninstall kubernetes` command.
//

// Run checks if Radius is installed on the Kubernetes cluster, and if so, uninstalls it, logging a success message
// if successful. When Radius is not installed, it only removes a cert-manager that rad installed, after confirmation.
// It returns an error if an error occurs during the uninstallation.
func (r *Runner) Run(ctx context.Context) error {
	kubeContext, err := kubernetes.ResolveKubeContext(r.KubeContext)
	if err != nil {
		return err
	}
	r.KubeContext = kubeContext

	state, err := r.Helm.CheckRadiusInstall(r.KubeContext)
	if err != nil {
		return err
	}
	if !state.RadiusInstalled {
		return r.uninstallCertManagerOnly(ctx)
	}

	plan, err := r.buildCleanupPlan(ctx, state)
	if err != nil {
		return err
	}
	if r.Purge {
		// The Radius API lists only environment namespaces, so find the application namespaces through the marker
		// that Radius sets when it creates a namespace. A namespace that existed before Radius used it has no marker.
		created, err := r.Kubernetes.RadiusCreatedNamespaces(ctx, r.KubeContext)
		if err != nil {
			return err
		}
		added := plan.addNamespaces(slices.Sorted(maps.Keys(created)))
		// Pin the namespaces the user confirms, so the purge never deletes a namespace that replaced one of them.
		plan.NamespaceUIDs, err = r.Kubernetes.NamespaceUIDs(ctx, r.KubeContext, plan.Namespaces)
		if err != nil {
			return err
		}
		// A namespace deleted or replaced since rad found its marker is not the one Radius created.
		for _, ns := range added {
			if uid, ok := plan.NamespaceUIDs[ns]; !ok || uid != created[ns] {
				plan.Namespaces = slices.DeleteFunc(plan.Namespaces, func(name string) bool { return name == ns })
				delete(plan.NamespaceUIDs, ns)
			}
		}
	}

	r.describeCleanupPlan(plan)
	confirmed, err := r.confirm("Continue uninstalling Radius?")
	if err != nil {
		return err
	}
	if !confirmed {
		r.Output.LogInfo("Uninstall cancelled.")
		return nil
	}

	options := helm.NewDefaultClusterOptions()
	options.Purge = r.Purge
	if r.Purge {
		// A Helm operation can start on cert-manager during the prompt; recheck before deleting anything.
		if _, err := r.checkCertManagerUninstall(plan.CertManager); err != nil {
			return err
		}
		// A certificate lifecycle can also start during the prompt. Run the read-only guards of UninstallRadius
		// before deleting environments, which UninstallRadius cannot restore when it refuses.
		if err := r.Helm.CheckRadiusUninstall(ctx, options, r.KubeContext, plan.CertManager); err != nil {
			return err
		}
		if plan.EnvDiscoveryFailed {
			r.Output.LogInfo("%s: skipping Radius environment deletion because the Radius management APIs could not be reached", logWarningPrefix)
		} else if err := r.deleteEnvironments(ctx, plan.Environments); err != nil {
			// Environment removal via the management APIs is best-effort; namespace cleanup guarantees resources are gone.
			r.Output.LogInfo("%s: failed to delete environments via Radius APIs: %v", logWarningPrefix, err)
		}
	}

	// UninstallRadius removes only the cert-manager release the user confirmed.
	err = r.Helm.UninstallRadius(ctx, options, r.KubeContext, plan.CertManager)
	if err != nil {
		// Helm already removed Radius, and a retry finds no release and never purges, so purge what the user confirmed
		// now. The namespace purge also removes the Radius objects whose cleanup failed.
		var removed *helm.RadiusRemovedError
		if r.Purge && errors.As(err, &removed) {
			return errors.Join(err, r.purgeAfterRadiusRemoved(ctx, plan))
		}
		// rad refused the purge after Helm removed Radius, and a retry finds no release and never purges, so say how
		// to finish once the cause is resolved. As in purgeAfterRadiusRemoved, offer no commands if the data may now
		// belong to a new installation.
		var refused *helm.PurgeRefusedAfterRemovalError
		if r.Purge && errors.As(err, &refused) {
			if safeErr := r.checkPurgeStillSafe(ctx); safeErr != nil {
				return errors.Join(err, safeErr)
			}
			return fmt.Errorf("%w. Resolve the cause above, then finish the purge. %s", err, incompletePurgeGuidance(r.KubeContext, plan, nil))
		}
		return err
	}

	if r.Purge {
		if err := r.purgeAfterRadiusRemoved(ctx, plan); err != nil {
			return err
		}
		r.Output.LogInfo("Radius was fully uninstalled. All data has been removed.")
		return nil
	}
	r.Output.LogInfo("Radius was uninstalled successfully. Any existing data will be retained for future installations. Local configuration is also retained. Use the `rad workspace` command if updates are needed to your configuration.")
	return nil
}

// purgeAfterRadiusRemoved runs purge and, when it fails, tells the user how to finish it: Helm already removed Radius,
// so a retry finds no release and does not purge again. A refusal of checkPurgeStillSafe gets no such guidance,
// because the data it protects may belong to a new installation.
func (r *Runner) purgeAfterRadiusRemoved(ctx context.Context, plan cleanupPlan) error {
	// UninstallRadius released the identity operation Lease, so a concurrent install could have started in the pinned
	// namespace since then. Recheck just before the deletes, which the namespace UID preconditions cannot detect.
	if err := r.checkPurgeStillSafe(ctx); err != nil {
		return err
	}
	err := r.purge(ctx, plan)
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w. %s", err, incompletePurgeGuidance(r.KubeContext, plan, kubernetes.ReplacedNamespaces(err)))
}

// incompletePurgeGuidance explains that a retry finds no Radius release and does not purge, and lists the commands
// that delete the confirmed data. It offers to delete a namespace only while it still has the UID the user confirmed,
// and never one in replaced, which rad kept because it was replaced after the user confirmed it, or one that did not
// exist when the user confirmed.
func incompletePurgeGuidance(kubeContext string, plan cleanupPlan, replaced []string) string {
	kubectl := "kubectl"
	target := "the cluster that rad uninstalled Radius from, which no named kubeconfig context selected; explicitly select and verify that cluster before running these commands"
	if !kubernetes.IsUnnamedKubeContext(kubeContext) {
		kubectl += " --context " + helm.QuoteFlagValue(kubeContext)
		target = fmt.Sprintf("the cluster of context %q", kubeContext)
	}
	var commands []string
	for _, step := range []struct {
		kind  string
		names []string
	}{{"apiservice", plan.APIServices}, {"crd", plan.CRDs}} {
		if len(step.names) > 0 {
			commands = append(commands, fmt.Sprintf("%s delete %s %s --ignore-not-found", kubectl, step.kind, strings.Join(step.names, " ")))
		}
	}
	for _, ns := range plan.Namespaces {
		uid, ok := plan.NamespaceUIDs[ns]
		if !ok || slices.Contains(replaced, ns) {
			continue
		}
		// The UID precondition makes Kubernetes refuse to delete a namespace that replaced the confirmed one.
		commands = append(commands, fmt.Sprintf(`echo '{"kind":"DeleteOptions","apiVersion":"v1","preconditions":{"uid":"%s"}}' | %s delete --raw /api/v1/namespaces/%s -f -`,
			uid, kubectl, ns))
	}
	guidance := "Helm already removed the Radius release, but rad did not finish deleting the confirmed Radius data. " +
		"Rerunning rad uninstall kubernetes --purge finds no Radius release, so it resumes only the remaining UCP and cert-manager cleanup and does not delete this data."
	if len(commands) > 0 {
		// The commands use POSIX quoting and separators, which cmd.exe and PowerShell do not interpret the same way.
		guidance += fmt.Sprintf(" Inspect %s and delete what remains by running in a POSIX shell such as bash or zsh: %s", target, strings.Join(commands, "; "))
	}
	if len(replaced) > 0 {
		guidance += fmt.Sprintf(" rad kept namespaces %s because they were replaced after you confirmed them; they are not the confirmed Radius data, so do not delete them as part of this cleanup.",
			strings.Join(replaced, ", "))
	}
	return guidance
}

// purge deletes the APIServices, CRDs and namespaces of plan, which the user confirmed, after Helm removed Radius.
func (r *Runner) purge(ctx context.Context, plan cleanupPlan) error {
	for _, svc := range plan.APIServices {
		r.Output.LogInfo("Removing APIService %s", svc)
	}
	if len(plan.CRDs) > 0 {
		r.Output.LogInfo("Removing Radius custom resource definitions")
	}
	for _, ns := range plan.Namespaces {
		r.Output.LogInfo("Deleting namespace %s", ns)
	}
	for _, ns := range plan.ProtectedNamespaces {
		r.Output.LogInfo("Skipping deletion of namespace %s because Kubernetes does not allow deletion", ns)
	}
	r.Output.LogInfo("Waiting for resource deletions to finish...")

	return r.Kubernetes.PerformRadiusCleanup(ctx, r.KubeContext, kubernetes.CleanupPlan{
		Namespaces:    plan.Namespaces,
		NamespaceUIDs: plan.NamespaceUIDs,
		APIServices:   plan.APIServices,
		CRDs:          plan.CRDs,
	})
}

// checkPurgeStillSafe refuses the purge when a Radius release or an unfinished certificate bootstrap or CA rotation
// appeared after UninstallRadius returned. The state of cert-manager does not affect the purge.
func (r *Runner) checkPurgeStillSafe(ctx context.Context) error {
	state, err := r.Helm.CheckRadiusInstall(r.KubeContext)
	if err != nil {
		return err
	}
	if state.RadiusInstalled {
		return errors.New("Radius was installed again while it was being uninstalled; not purging. Rerun the uninstall once the other operation finishes")
	}
	options := helm.NewDefaultClusterOptions()
	options.Purge = true
	// The purge does not remove cert-manager, so only the Radius guards apply.
	if err := r.Helm.CheckRadiusLifecycle(ctx, options, r.KubeContext); err != nil {
		return fmt.Errorf("not purging: %w", err)
	}
	return nil
}

// uninstallCertManagerOnly handles a cluster without Radius. It first resumes the cleanup of a previous uninstall that
// failed after Helm removed Radius, then removes a cert-manager that rad installed, which can remain when a Radius
// install fails after cert-manager is installed or a previous cert-manager removal failed. It never touches the
// Contour release or any Radius data.
func (r *Runner) uninstallCertManagerOnly(ctx context.Context) error {
	r.Output.LogInfo("Radius is not installed on the Kubernetes cluster")

	// A pending cert-manager release stops the command before it resumes any cleanup.
	certManager, err := r.checkCertManagerUninstall(helm.CertManagerRelease{})
	if err != nil {
		return err
	}
	resumed, err := r.resumeRadiusUninstall(ctx, certManager)
	if err != nil || !resumed || certManager.Revision == 0 {
		return err
	}

	r.Output.LogInfo("Found a cert-manager installed by rad. This will remove only:")
	r.Output.LogInfo("- Helm releases: %s", "cert-manager")
	confirmed, err := r.confirm("Continue removing cert-manager?")
	if err != nil {
		return err
	}
	if !confirmed {
		r.Output.LogInfo("Uninstall cancelled.")
		return nil
	}

	// UninstallCertManager re-checks ownership and revision and keeps cert-manager when other workloads use it.
	if err := r.Helm.UninstallCertManager(ctx, helm.NewDefaultClusterOptions(), r.KubeContext, certManager); err != nil {
		return err
	}
	r.Output.LogInfo("cert-manager cleanup finished.")
	return nil
}

// resumeRadiusUninstall deletes what a previous uninstall left after Helm removed Radius, for example because a
// Kubernetes call failed, so a retried uninstall finishes that cleanup instead of reporting success without it. It
// returns false when the user cancels. certManager is the rad-owned cert-manager release found before the prompt.
func (r *Runner) resumeRadiusUninstall(ctx context.Context, certManager helm.CertManagerRelease) (bool, error) {
	clusterOptions := helm.NewDefaultClusterOptions()
	leftovers, err := r.Helm.RadiusUninstallLeftovers(ctx, clusterOptions, r.KubeContext)
	if err != nil {
		return false, fmt.Errorf("failed to check for objects that a previous Radius uninstall left: %w", err)
	}
	if len(leftovers) == 0 {
		return true, nil
	}

	r.Output.LogInfo("A previous Radius uninstall did not finish. This will remove only:")
	for _, leftover := range leftovers {
		r.Output.LogInfo("- %s", leftover)
	}
	confirmed, err := r.confirm("Continue removing these objects?")
	if err != nil {
		return false, err
	}
	if !confirmed {
		r.Output.LogInfo("Uninstall cancelled.")
		return false, nil
	}
	// A Helm operation can start on cert-manager during the prompt; recheck before deleting anything.
	if _, err := r.checkCertManagerUninstall(certManager); err != nil {
		return false, err
	}
	if err := r.Helm.DeleteRadiusUninstallLeftovers(ctx, r.KubeContext, leftovers); err != nil {
		return false, err
	}
	r.Output.LogInfo("Finished the previous Radius uninstall.")
	return true, nil
}

// confirm asks the user to confirm an uninstall step, or skips the prompt when --yes was provided.
func (r *Runner) confirm(message string) (bool, error) {
	if r.AssumeYes {
		r.Output.LogInfo("Skipping confirmation because --yes flag was provided.")
		return true, nil
	}
	if r.Prompter == nil {
		return false, fmt.Errorf("confirmation prompt unavailable; rerun with --yes to proceed non-interactively")
	}
	return prompt.YesOrNoPrompt(message, prompt.ConfirmNo, r.Prompter)
}

// checkCertManagerUninstall returns the settled cert-manager release that rad installed, or the zero value when rad
// does not own one or, when planned is the zero value, ownership cannot be checked. planned is the release that an
// earlier check found; when that check found one, a failed check stops the command, because a pending operation that
// rad cannot see now would stop UninstallRadius after rad deleted data. A different settled release that rad
// installed also stops the command, because the user confirmed planned.
func (r *Runner) checkCertManagerUninstall(planned helm.CertManagerRelease) (helm.CertManagerRelease, error) {
	current, err := r.Helm.CertManagerInstalledByRad(r.KubeContext)
	var pending *helm.PendingCertManagerReleaseError
	if errors.As(err, &pending) {
		return helm.CertManagerRelease{}, err
	}
	if err != nil && planned.Revision > 0 {
		return helm.CertManagerRelease{}, fmt.Errorf("failed to check the cert-manager release that rad installed again: %w. rad has not changed the cluster. %s",
			err, helm.RetryAfterHelmOperationGuidance(r.KubeContext))
	}
	if err != nil {
		r.Output.LogInfo("%s: unable to check for a cert-manager installed by rad: %v", logWarningPrefix, err)
		return helm.CertManagerRelease{}, nil
	}
	if planned.Revision > 0 && current.Revision > 0 && current != planned {
		return helm.CertManagerRelease{}, helm.NewCertManagerRevisionChangedError(r.KubeContext, planned, current)
	}
	return current, nil
}

func (r *Runner) buildCleanupPlan(ctx context.Context, state helm.InstallState) (cleanupPlan, error) {
	plan := cleanupPlan{}
	plan.HelmReleases = append(plan.HelmReleases, "radius")
	if state.ContourInstalled {
		plan.HelmReleases = append(plan.HelmReleases, "contour")
	}
	var err error
	plan.CertManager, err = r.checkCertManagerUninstall(helm.CertManagerRelease{})
	if err != nil {
		return plan, err
	}
	if plan.CertManager.Revision > 0 {
		plan.HelmReleases = append(plan.HelmReleases, "cert-manager")
	}

	if !r.Purge {
		return plan, nil
	}

	plan.CRDs = append(plan.CRDs, radiusCRDs...)
	plan.APIServices = append(plan.APIServices, ucpAPIServiceName)
	namespaceSet := map[string]struct{}{
		helm.RadiusSystemNamespace: {},
	}
	protectedNamespaceSet := map[string]struct{}{}
	plan.Namespaces = append(plan.Namespaces, helm.RadiusSystemNamespace)

	environments, err := r.fetchEnvironmentCleanupInfos(ctx)
	if err != nil {
		plan.EnvDiscoveryFailed = true
		r.Output.LogInfo("%s: unable to enumerate Radius environments via Radius APIs: %v", logWarningPrefix, err)
		return plan, nil
	}
	plan.Environments = environments
	for _, env := range environments {
		if env.Namespace == "" {
			continue
		}
		if _, exists := namespaceSet[env.Namespace]; exists {
			continue
		}
		if env.Namespace == defaultNamespace {
			if _, exists := protectedNamespaceSet[env.Namespace]; exists {
				continue
			}
			protectedNamespaceSet[env.Namespace] = struct{}{}
			plan.ProtectedNamespaces = append(plan.ProtectedNamespaces, env.Namespace)
			continue
		}
		namespaceSet[env.Namespace] = struct{}{}
		plan.Namespaces = append(plan.Namespaces, env.Namespace)
	}

	return plan, nil
}

// addNamespaces adds each of namespaces that the plan does not already delete or protect, and returns those it added.
func (p *cleanupPlan) addNamespaces(namespaces []string) []string {
	var added []string
	for _, ns := range namespaces {
		if ns == defaultNamespace || slices.Contains(p.Namespaces, ns) || slices.Contains(p.ProtectedNamespaces, ns) {
			continue
		}
		p.Namespaces = append(p.Namespaces, ns)
		added = append(added, ns)
	}
	return added
}

func (r *Runner) describeCleanupPlan(plan cleanupPlan) {
	r.Output.LogInfo("About to uninstall Radius. This will remove:")
	if len(plan.HelmReleases) > 0 {
		r.Output.LogInfo("- Helm releases: %s", strings.Join(plan.HelmReleases, ", "))
	}

	if r.Purge {
		if len(plan.Environments) > 0 {
			r.Output.LogInfo("- Radius environments:")
			for _, env := range plan.Environments {
				r.Output.LogInfo("  • %s (namespace %s)", env.ID, env.Namespace)
			}
		} else if plan.EnvDiscoveryFailed {
			r.Output.LogInfo("- Radius environments: unable to determine (Radius management APIs unreachable)")
		} else {
			r.Output.LogInfo("- Radius environments: none")
		}

		if len(plan.Namespaces) > 0 {
			r.Output.LogInfo("- Kubernetes namespaces: %s", strings.Join(plan.Namespaces, ", "))
		}
		if len(plan.ProtectedNamespaces) > 0 {
			r.Output.LogInfo("- Kubernetes namespaces (skipped): %s", strings.Join(plan.ProtectedNamespaces, ", "))
		}
		if len(plan.APIServices) > 0 {
			r.Output.LogInfo("- Kubernetes API services: %s", strings.Join(plan.APIServices, ", "))
		}
		if len(plan.CRDs) > 0 {
			r.Output.LogInfo("- Kubernetes custom resource definitions: %s", strings.Join(plan.CRDs, ", "))
		}
	}
}

func (r *Runner) fetchEnvironmentCleanupInfos(ctx context.Context) ([]environmentCleanup, error) {
	workspace, err := r.workspaceForContext()
	if err != nil {
		return nil, err
	}

	client, err := r.Connections.CreateApplicationsManagementClient(ctx, *workspace)
	if err != nil {
		return nil, fmt.Errorf("creating applications client: %w", err)
	}

	environmentResources, err := client.ListEnvironmentsAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing environments: %w", err)
	}

	infos := make([]environmentCleanup, 0, len(environmentResources))
	for _, env := range environmentResources {
		namespace := getEnvironmentNamespace(env)
		if namespace == "" {
			continue
		}

		id := firstNonEmpty(derefString(env.ID), derefString(env.Name))
		infos = append(infos, environmentCleanup{ID: id, Namespace: namespace})
	}

	return infos, nil
}

func (r *Runner) deleteEnvironments(ctx context.Context, environments []environmentCleanup) error {
	if len(environments) == 0 {
		return nil
	}

	workspace, err := r.workspaceForContext()
	if err != nil {
		return err
	}

	client, err := r.Connections.CreateApplicationsManagementClient(ctx, *workspace)
	if err != nil {
		return fmt.Errorf("creating applications client: %w", err)
	}

	var errs []error
	for _, env := range environments {
		if env.ID == "" {
			errs = append(errs, fmt.Errorf("environment targeting namespace %s is missing identifier", env.Namespace))
			continue
		}
		r.Output.LogInfo("Deleting environment %s", env.ID)
		if _, err := client.DeleteEnvironment(ctx, env.ID); err != nil {
			errs = append(errs, fmt.Errorf("failed to delete environment %s: %w", env.ID, err))
		}
	}

	return errors.Join(errs...)
}

func (r *Runner) workspaceForContext() (*workspaces.Workspace, error) {
	workspace := workspaces.MakeFallbackWorkspace()
	if workspace.Connection == nil {
		workspace.Connection = map[string]any{}
	}
	workspace.Connection["context"] = r.KubeContext
	workspace.Scope = defaultPlaneScope
	return workspace, nil
}

func getEnvironmentNamespace(env corerpv20231001.EnvironmentResource) string {
	if env.Properties == nil || env.Properties.Compute == nil {
		return ""
	}

	switch compute := env.Properties.Compute.(type) {
	case *corerpv20231001.KubernetesCompute:
		if compute.Namespace != nil {
			return *compute.Namespace
		}
	}

	return ""
}

func derefString(str *string) string {
	if str == nil {
		return ""
	}
	return *str
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
