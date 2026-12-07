// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package reconciler

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	repositoryNamespaceAnnotation = "radapp.io/repository-namespace"
	repositoryUIDAnnotation       = "radapp.io/repository-uid"
	sourceNamespaceUIDAnnotation  = "radapp.io/source-namespace-uid"
)

func (r *FluxController) fluxDecision(ctx context.Context, repository *sourcev1.GitRepository, code, message string) error {
	mode := r.Authorization.Options.EffectiveMode()
	ucplog.FromContextOrDiscard(ctx).Info(message, authz.LogFieldMode, mode, authz.LogFieldCode, code)
	if r.EventRecorder != nil {
		r.EventRecorder.Event(repository, corev1.EventTypeWarning, code, message)
	}
	decision := authz.Decision{
		Code: code, Action: "controller/gitops", Target: client.ObjectKeyFromObject(repository).String(),
	}
	if code == v1.CodeAdmissionPolicyDenied {
		decision.Rule = authz.RuleControlPlaneNamespace
	}
	if err := authz.Apply(ctx, mode, decision); err != nil {
		return fmt.Errorf("%s: %w", message, err)
	}
	return nil
}

const fluxEnforceUnsupportedMessage = "GitOps is not supported in Enforce mode (radius-project/radius#13683). " +
	"Radius did not fetch, build or write anything for this source. Use DryRun or Off, or deploy without Flux."

// verifyFluxSource checks continuity through uncached reads. It is not proof that
// Flux created a template: workload authors can forge owner refs and annotations.
func (r *FluxController) verifyFluxSource(ctx context.Context, repository *sourcev1.GitRepository) (string, error) {
	if r.SourceReader == nil {
		return "", r.fluxDecision(ctx, repository, v1.CodeAuthorizationUnavailable, "A live Kubernetes source reader is unavailable.")
	}
	live := &sourcev1.GitRepository{}
	namespace := &corev1.Namespace{}
	if err := r.SourceReader.Get(ctx, client.ObjectKeyFromObject(repository), live); err != nil {
		return "", r.fluxDecision(ctx, repository, v1.CodeAuthorizationUnavailable, fmt.Sprintf("Cannot verify live GitRepository: %v", err))
	}
	if err := r.SourceReader.Get(ctx, client.ObjectKey{Name: repository.Namespace}, namespace); err != nil {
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

func (r *FluxController) preflightFluxConfig(ctx context.Context, repository *sourcev1.GitRepository, config []ConfigEntry) error {
	for _, entry := range config {
		namespace, group := fluxTargets(entry)
		if group == "" {
			return fmt.Errorf("resource group must not be empty for GitOps entry %q", entry.Name)
		}
		if err := r.Authorization.Options.AdmitNamespace(ctx, "controller/gitops", namespace, namespace); err != nil {
			return r.fluxDecision(ctx, repository, v1.CodeAdmissionPolicyDenied, err.Error())
		}
		if namespace != repository.Namespace {
			if err := r.fluxDecision(ctx, repository, v1.CodeAuthorizationFailed,
				fmt.Sprintf("GitRepository %s/%s cannot target namespace %q: admin ownership of radapp.io/gitops-sources is not guaranteed; the annotation is not permission.", repository.Namespace, repository.Name, namespace)); err != nil {
				return err
			}
			continue
		}
		if r.Authorization.Policy == nil {
			if err := r.fluxDecision(ctx, repository, v1.CodeAuthorizationUnavailable, "The administrator-owned namespace policy is unavailable."); err != nil {
				return err
			}
		} else {
			provider := sdkclients.GenerateProviderConfig(group, "", "")
			decision := r.Authorization.Policy.Check(namespace, "controller/gitops", authz.NamespaceTargets{ResourceGroup: provider.Deployments.Value.Scope})
			if !decision.Allowed {
				if err := r.fluxDecision(ctx, repository, v1.CodeAuthorizationFailed, fmt.Sprintf("Namespace %q is not mapped to resource group %q.", namespace, group)); err != nil {
					return err
				}
			}
		}
	}
	// No protected provenance writer/admission boundary exists. A matching UID
	// annotation or live owner reference alone must not authorize write or prune.
	return r.fluxDecision(ctx, repository, v1.CodeAuthorizationUnavailable,
		"Trusted GitOps provenance and complete UCP preflight are not available; Enforce cannot create namespaces, update templates or prune. Off/DryRun continue in compatibility mode without an execution record.")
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
