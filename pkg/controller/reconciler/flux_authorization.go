// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package reconciler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	repositoryNamespaceAnnotation = "radapp.io/repository-namespace"
	repositoryUIDAnnotation       = "radapp.io/repository-uid"
	sourceNamespaceUIDAnnotation  = "radapp.io/source-namespace-uid"
)

const fluxAction = "controller/gitops"

func (r *FluxController) fluxDecision(ctx context.Context, repository *sourcev1.GitRepository, code, message string) error {
	decision := authz.Decision{Code: code, Action: fluxAction, Target: client.ObjectKeyFromObject(repository).String()}
	return r.fluxDeny(ctx, repository, decision, message)
}

// fluxDeny reports a denial as a warning event on the source and applies the mode.
func (r *FluxController) fluxDeny(ctx context.Context, repository *sourcev1.GitRepository, decision authz.Decision, message string) error {
	mode := r.Authorization.Options.EffectiveMode()
	ucplog.FromContextOrDiscard(ctx).Info(message, authz.LogFieldMode, mode, authz.LogFieldCode, decision.Code)
	if r.EventRecorder != nil {
		r.EventRecorder.Event(repository, corev1.EventTypeWarning, decision.Code, message)
	}
	decision.Allowed = false
	if err := authz.Apply(ctx, mode, decision); err != nil {
		return fmt.Errorf("%s: %w", message, err)
	}
	return nil
}

// stopOnDenial ends the reconcile without requeue on an enforced denial. The registry and
// namespace mappings are startup snapshots, so a retry cannot succeed; the decision repeats
// when the source revision changes or the controller restarts.
func stopOnDenial(err error) error {
	if _, denied := errors.AsType[*authz.DeniedError](err); denied {
		return nil
	}
	return err
}

// fluxRevisionOutcome completes a revision-level denial message with what this reconcile does
// with the revision. Only Enforce stops; DryRun reports the would-deny and still applies it.
func (r *FluxController) fluxRevisionOutcome() string {
	if r.Authorization.Options.EffectiveMode() == authz.ModeEnforce {
		return " Radius did not build this revision or create, update or delete any namespace or DeploymentTemplate."
	}
	return " Enforce would reject this revision; DryRun still builds and applies it."
}

// authorizeFluxSource matches the GitRepository against the administrator-trusted source
// registry before any artifact fetch, Bicep build or Kubernetes write. Off skips the registry.
// stop is true when Enforce denied the source; DryRun logs the would-deny and continues
// without a grant.
func (r *FluxController) authorizeFluxSource(ctx context.Context, repository *sourcev1.GitRepository) (grant *authz.GitOpsSourceGrant, stop bool, err error) {
	if r.Authorization.Options.EffectiveMode() == authz.ModeOff {
		return nil, false, nil
	}
	key := client.ObjectKeyFromObject(repository).String()
	grant, decision := r.Authorization.GitOpsSources.Source(fluxAction, repository.Namespace, repository.Name, repository.Spec.URL)
	var message string
	switch {
	case decision.Code == v1.CodeAuthorizationUnavailable:
		message = "The administrator-trusted GitOps source registry is unavailable."
	case !decision.Allowed:
		message = fmt.Sprintf("GitRepository %s is not an administrator-trusted GitOps source: it is not in global.rbac.gitopsSources or its URL differs from the registration.", key)
	case len(repository.Spec.Include) != 0:
		message = fmt.Sprintf("GitRepository %s includes other GitRepositories whose content the GitOps source registry does not pin.", key)
	default:
		return grant, false, nil
	}
	err = r.fluxDeny(ctx, repository, decision, message+r.fluxRevisionOutcome())
	return nil, err != nil, stopOnDenial(err)
}

// fluxArtifactCurrent reports whether Flux produced the artifact from the current spec. Flux keeps
// serving the previous artifact while it reconciles a changed spec, so a registered URL in the
// spec does not prove the artifact came from that URL until Ready=True for this generation.
func fluxArtifactCurrent(repository *sourcev1.GitRepository) bool {
	ready := apimeta.FindStatusCondition(repository.Status.Conditions, meta.ReadyCondition)
	return ready != nil && ready.Status == metav1.ConditionTrue && ready.ObservedGeneration == repository.Generation &&
		len(repository.Status.ObservedInclude) == 0
}

// errFluxSourceGone reports that the live GitRepository or its namespace no longer exists. The
// cached copy being reconciled is stale, so the reconcile stops without a decision or requeue;
// a deleted source has nothing left to authorize.
var errFluxSourceGone = errors.New("the GitRepository or its namespace was deleted")

// stopOnSourceGone ends the reconcile without requeue when the source was deleted mid-reconcile.
func stopOnSourceGone(ctx context.Context, err error) error {
	if errors.Is(err, errFluxSourceGone) {
		ucplog.FromContextOrDiscard(ctx).Info("Stopping reconcile: " + err.Error())
		return nil
	}
	return err
}

// verifyFluxSource checks continuity through uncached reads. It is not proof that
// Flux created a template: workload authors can forge owner refs and annotations.
// It returns errFluxSourceGone when the live source or its namespace is not found.
func (r *FluxController) verifyFluxSource(ctx context.Context, repository *sourcev1.GitRepository) (string, error) {
	if r.SourceReader == nil {
		return "", r.fluxDecision(ctx, repository, v1.CodeAuthorizationUnavailable, "A live Kubernetes source reader is unavailable.")
	}
	live := &sourcev1.GitRepository{}
	namespace := &corev1.Namespace{}
	if err := r.SourceReader.Get(ctx, client.ObjectKeyFromObject(repository), live); err != nil {
		if apierrors.IsNotFound(err) {
			return "", errFluxSourceGone
		}
		return "", r.fluxDecision(ctx, repository, v1.CodeAuthorizationUnavailable, fmt.Sprintf("Cannot verify live GitRepository: %v", err))
	}
	if err := r.SourceReader.Get(ctx, client.ObjectKey{Name: repository.Namespace}, namespace); err != nil {
		if apierrors.IsNotFound(err) {
			return "", errFluxSourceGone
		}
		return "", r.fluxDecision(ctx, repository, v1.CodeAuthorizationUnavailable, fmt.Sprintf("Cannot verify source namespace: %v", err))
	}
	if repository.UID == "" || namespace.UID == "" || live.UID != repository.UID ||
		live.Generation != repository.Generation || !reflect.DeepEqual(live.Spec, repository.Spec) ||
		!reflect.DeepEqual(live.OwnerReferences, repository.OwnerReferences) ||
		!reflect.DeepEqual(live.Status.Artifact, repository.Status.Artifact) ||
		live.DeletionTimestamp != nil || namespace.DeletionTimestamp != nil {
		return "", r.fluxDecision(ctx, repository, v1.CodeExecutionRecordNotActive, "GitRepository identity, content, ownership or namespace changed; this reconcile must not be rebound to another source.")
	}
	return string(namespace.UID), nil
}

func (r *FluxController) verifyFluxContinuity(ctx context.Context, repository *sourcev1.GitRepository, capturedUID string) (string, error) {
	currentUID, err := r.verifyFluxSource(ctx, repository)
	if err != nil {
		return "", err
	}
	if capturedUID != currentUID {
		return "", r.fluxDecision(ctx, repository, v1.CodeExecutionRecordNotActive,
			"Source namespace identity changed during reconciliation; compatibility mode preserves the previous binding.")
	}
	return capturedUID, nil
}

// preflightFluxConfig checks every config entry before any build or write, so an Enforce denial
// rejects the whole revision. Each destination must be permitted for the source, pass
// control-plane namespace admission and be mapped to the entry's resource group, and each Bicep
// file may read only files inside the artifact in dir. In Enforce, an existing template at a
// destination must already be bound to this source. Every mode rejects an entry with no
// resource group; Off skips the other checks and reports no namespace-mapping decision.
func (r *FluxController) preflightFluxConfig(ctx context.Context, repository *sourcev1.GitRepository, grant *authz.GitOpsSourceGrant, namespaceUID, dir string, config []ConfigEntry) error {
	for _, entry := range config {
		if _, group := fluxTargets(entry); group == "" {
			return fmt.Errorf("resource group must not be empty for GitOps entry %q", entry.Name)
		}
	}
	mode := r.Authorization.Options.EffectiveMode()
	if mode == authz.ModeOff {
		return nil
	}
	if mode == authz.ModeEnforce && grant == nil {
		return r.fluxDecision(ctx, repository, v1.CodeAuthorizationUnavailable, "No administrator-trusted GitOps source grant is available."+r.fluxRevisionOutcome())
	}
	for _, entry := range config {
		namespace, group := fluxTargets(entry)
		if err := r.Authorization.Options.AdmitNamespace(ctx, fluxAction, namespace, namespace); err != nil {
			denied, ok := errors.AsType[*authz.DeniedError](err)
			if !ok {
				return err
			}
			// Report the rule that AdmitNamespace applied, such as control-plane-namespace or
			// system-namespace.
			return r.fluxDeny(ctx, repository, authz.Decision{
				Code: denied.Code, Action: fluxAction, Target: client.ObjectKeyFromObject(repository).String(), Rule: denied.Rule,
			}, err.Error())
		}
		if grant != nil {
			if decision := grant.CheckDestination(fluxAction, namespace); !decision.Allowed {
				if err := r.fluxDeny(ctx, repository, decision, fmt.Sprintf(
					"GitOps source %s/%s (registry revision %d) is not permitted to write namespace %q.%s",
					repository.Namespace, repository.Name, grant.Revision(), namespace, r.fluxRevisionOutcome())); err != nil {
					return err
				}
				continue
			}
		}
		switch {
		case grant == nil && namespace != repository.Namespace:
			// Off/DryRun compatibility: tenant Events must not reveal a foreign namespace's mapping.
		case r.Authorization.Policy == nil:
			if err := r.fluxDecision(ctx, repository, v1.CodeAuthorizationUnavailable, "The administrator-owned namespace policy is unavailable."); err != nil {
				return err
			}
		default:
			provider := sdkclients.GenerateProviderConfig(group, "", "")
			decision := r.Authorization.Policy.Check(namespace, fluxAction, authz.NamespaceTargets{ResourceGroup: provider.Deployments.Value.Scope})
			if !decision.Allowed {
				if err := r.fluxDecision(ctx, repository, v1.CodeAuthorizationFailed, fmt.Sprintf("Namespace %q is not mapped to resource group %q.", namespace, group)); err != nil {
					return err
				}
			}
		}
		for _, file := range []string{entry.Name, entry.Params} {
			if file == "" {
				continue
			}
			if err := r.confineFluxFile(ctx, repository, dir, file); err != nil {
				return err
			}
		}
		if mode != authz.ModeEnforce {
			continue
		}
		existing := &radappiov1alpha3.DeploymentTemplate{}
		if err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: entry.Name}, existing); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if !fluxSourceMatches(existing, repository, namespaceUID) {
			if err := r.fluxDecision(ctx, repository, v1.CodeAuthorizationFailed, fmt.Sprintf(
				"DeploymentTemplate %s/%s exists and is not bound to this GitOps source.%s", namespace, entry.Name, r.fluxRevisionOutcome())); err != nil {
				return err
			}
		}
	}
	return nil
}

// confineFluxFile denies a Bicep file whose compile would read a file outside the artifact,
// such as a load*Content call or module path that escapes it with "..". The only exception is a
// bicepconfig.json in an ancestor of dir, which is the controller's own configuration.
// getFileReferences omits ARM JSON modules and imports, so the module, import and using paths
// in each listed file must also resolve inside the artifact. A checker failure is retried.
func (r *FluxController) confineFluxFile(ctx context.Context, repository *sourcev1.GitRepository, dir, file string) error {
	if r.FileReferences == nil {
		return r.fluxDecision(ctx, repository, v1.CodeAuthorizationUnavailable, "No Bicep file reference checker is configured."+r.fluxRevisionOutcome())
	}
	references, err := r.FileReferences(ctx, filepath.Join(dir, file))
	if err != nil {
		if denied := r.fluxDecision(ctx, repository, v1.CodeAuthorizationUnavailable, fmt.Sprintf("Cannot list the files %s reads: %v.%s", file, err, r.fluxRevisionOutcome())); denied != nil {
			return fmt.Errorf("list the files %s reads: %w", file, err)
		}
		return nil
	}
	roots := []string{dir}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		roots = append(roots, resolved)
	}
	for _, reference := range references {
		paths, confined := []string(nil), fluxReferenceConfined(roots, reference, true)
		if confined && filepath.Base(reference) != "bicepconfig.json" {
			// A file the controller cannot read, such as a missing module, fails the compile too.
			if source, err := os.ReadFile(reference); err == nil {
				paths = bicepLocalPaths(string(source))
			}
		}
		for _, path := range paths {
			confined = confined && path != "" && fluxReferenceConfined(roots, filepath.Join(filepath.Dir(reference), filepath.FromSlash(path)), false)
		}
		if !confined {
			return r.fluxDecision(ctx, repository, v1.CodeAuthorizationFailed, fmt.Sprintf(
				"Bicep file %s reads a file outside the GitOps artifact or names a module or import path with an escape sequence.%s", file, r.fluxRevisionOutcome()))
		}
	}
	return nil
}

// fluxReferenceConfined reports whether reference is inside one of roots or, when config is
// true, is a bicepconfig.json in an ancestor of a root.
func fluxReferenceConfined(roots []string, reference string, config bool) bool {
	reference = filepath.Clean(reference)
	ancestor := filepath.Dir(reference)
	if !strings.HasSuffix(ancestor, string(filepath.Separator)) {
		ancestor += string(filepath.Separator)
	}
	for _, root := range roots {
		root = filepath.Clean(root) + string(filepath.Separator)
		if strings.HasPrefix(reference, root) ||
			(config && filepath.Base(reference) == "bicepconfig.json" && strings.HasPrefix(root, ancestor)) {
			return true
		}
	}
	return false
}

func fluxTargets(entry ConfigEntry) (namespace, group string) {
	base := strings.TrimSuffix(entry.Name, ".bicep")
	namespace, group = entry.Namespace, entry.ResourceGroup
	if namespace == "" {
		namespace = base
	}
	if group == "" {
		group = base
	}
	return namespace, group
}

func fluxSourceMatches(template *radappiov1alpha3.DeploymentTemplate, repository *sourcev1.GitRepository, namespaceUID string) bool {
	return namespaceUID != "" && repository.UID != "" &&
		template.Spec.Repository == repository.Name &&
		template.Annotations[repositoryNamespaceAnnotation] == repository.Namespace &&
		template.Annotations[repositoryUIDAnnotation] == string(repository.UID) &&
		template.Annotations[sourceNamespaceUIDAnnotation] == namespaceUID
}

// bindFluxSource records audit/continuity metadata, never an authorization grant.
func bindFluxSource(template *radappiov1alpha3.DeploymentTemplate, repository *sourcev1.GitRepository, namespaceUID string) {
	if namespaceUID == "" || repository.UID == "" {
		return
	}
	if template.Annotations == nil {
		template.Annotations = map[string]string{}
	}
	template.Annotations[repositoryNamespaceAnnotation] = repository.Namespace
	template.Annotations[repositoryUIDAnnotation] = string(repository.UID)
	template.Annotations[sourceNamespaceUIDAnnotation] = namespaceUID
}

func fluxTemplateInConfig(template *radappiov1alpha3.DeploymentTemplate, config []ConfigEntry) bool {
	for _, entry := range config {
		namespace, _ := fluxTargets(entry)
		if template.Name == entry.Name && template.Namespace == namespace {
			return true
		}
	}
	return false
}
