// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package reconciler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	execution "github.com/radius-project/radius/pkg/authz/execution"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ReconcileAuthorization holds trusted startup configuration, not object metadata.
// A mapped template deploys only through a single-use execution record that UCP
// issues after re-verifying the live source. Without an issuer a mapped
// template stays unavailable.
type ReconcileAuthorization struct {
	Options authz.Options
	Policy  *authz.NamespacePolicy
	// GitOpsSources is the administrator-trusted Flux source registry. Without it,
	// Enforce processes no GitRepository.
	GitOpsSources *authz.GitOpsSourcePolicy
	// SourceReader bypasses informer lag for continuity checks, never approval.
	SourceReader client.Reader
	// Issuer requests execution records from UCP's controller issuance route.
	Issuer SourceIssuer
	// Deleter advances UCP's source deletion lifecycle for a terminating
	// template. Enforce releases a template finalizer only on its report.
	Deleter SourceDeleter
	// Pruner asks UCP which outputs a live template no longer declares. UCP
	// deletes none yet; Enforce retains those outputs and reports why.
	Pruner SourcePruner
}

const (
	authorizationCondition = "Authorized"
	// executionRecordCondition reports the latest deployment record request,
	// separately from the template's namespace authorization.
	executionRecordCondition = "ExecutionRecord"
	// deletionAuthorizedCondition reports whether Enforce may delete outputs.
	deletionAuthorizedCondition = "DeletionAuthorized"

	reasonAuthorized    = "Authorized"
	reasonRecordIssued  = "Issued"
	reasonRecordPreview = "DryRunIssuable"
)

// errUnconfinedDeployment rejects a stored deployment ID Enforce will not read.
var errUnconfinedDeployment = errors.New("deployment ID is not this template's dispatched deployment")

func (a ReconcileAuthorization) templateDecision(template *radappiov1alpha3.DeploymentTemplate) (string, string) {
	if template.DeletionTimestamp != nil {
		if a.Deleter == nil {
			return v1.CodeAuthorizationUnavailable, "UCP source deletion is not configured for this controller."
		}
		return "", "Only UCP's source deletion lifecycle deletes this template's recorded outputs and releases its finalizer."
	}
	var config sdkclients.ProviderConfig
	if err := json.Unmarshal([]byte(template.Spec.ProviderConfig), &config); err != nil || config.Deployments == nil {
		return v1.CodeAuthorizationFailed, "A valid deployment resource group is required before namespace authorization."
	}
	if a.Policy == nil {
		return v1.CodeAuthorizationUnavailable, "The administrator-owned namespace policy is unavailable."
	}
	decision := a.Policy.Check(template.Namespace, "controller/reconcile", authz.NamespaceTargets{
		ResourceGroup: config.Deployments.Value.Scope,
	})
	if !decision.Allowed {
		return v1.CodeAuthorizationFailed, fmt.Sprintf("Namespace %q is not mapped to deployment scope %q.", template.Namespace, decision.Target)
	}
	if a.Issuer == nil {
		return v1.CodeAuthorizationUnavailable, "UCP execution record issuance is not configured for this controller."
	}
	// ProviderConfig is only an early rejection check. UCP re-verifies the live
	// source and expands the exact deployment before it issues a record.
	return "", fmt.Sprintf("Namespace %q is mapped to deployment scope %q; each deployment is bound to a single-use UCP execution record.", template.Namespace, decision.Target)
}

// deploymentConfined reports whether id is exactly a deployment this
// controller could have dispatched for template: named for the template's UID,
// which UCP requires at issuance, in a scope the namespace is mapped to.
// Status is editable, so Enforce validates the ID before it reads or polls it.
// The name proves no ownership; verifyDeployment asks UCP to confirm that the
// template's execution record bound the deployment before adopting outputs.
func (a ReconcileAuthorization) deploymentConfined(template *radappiov1alpha3.DeploymentTemplate, id string) error {
	scope, err := kubeauthz.SourceDeploymentScope(string(template.UID), id)
	if err != nil || a.Policy == nil {
		return errUnconfinedDeployment
	}
	// The policy matches only exact canonical mapped groups, so dot segments fail here.
	if !a.Policy.Check(template.Namespace, "controller/reconcile", authz.NamespaceTargets{ResourceGroup: scope}).Allowed {
		return errUnconfinedDeployment
	}
	return nil
}

// authorizeReconcile runs before polling, finalizers, group creation or cleanup.
// Status IDs, resume tokens and owner references are never treated as authority.
func authorizeReconcile(ctx context.Context, c client.Client, a ReconcileAuthorization, object *radappiov1alpha3.DeploymentTemplate) error {
	mode := a.Options.EffectiveMode()
	if mode == authz.ModeOff {
		return recordAuthorizationCondition(ctx, c, object, &object.Status.Conditions, mode, "", "", false)
	}
	reason, message := a.templateDecision(object)
	if (reason == "" || reason == v1.CodeAuthorizationUnavailable) && object.DeletionTimestamp == nil {
		if err := a.verifyTemplateSource(ctx, object); err != nil {
			reason, message = v1.CodeAuthorizationUnavailable, err.Error()
			if errors.Is(err, execution.ErrSourceChanged) {
				reason = v1.CodeExecutionRecordNotActive
			}
		}
	}
	if reason == "" {
		if mode == authz.ModeDryRun {
			message = "DryRun: " + message
		}
		return recordAuthorizationCondition(ctx, c, object, &object.Status.Conditions, mode, reasonAuthorized, message, false)
	}
	phraseChanged := mode == authz.ModeEnforce && object.Status.Phrase != radappiov1alpha3.DeploymentTemplatePhraseFailed
	if mode == authz.ModeDryRun {
		message = "DryRun: " + message + " Compatibility mode continues without issuing an execution record."
	} else if mode == authz.ModeEnforce {
		object.Status.Phrase = radappiov1alpha3.DeploymentTemplatePhraseFailed
		message += " Enforce stopped before resource changes; finalizers and operation tokens are retained."
	}
	if err := recordAuthorizationCondition(ctx, c, object, &object.Status.Conditions, mode, reason, message, phraseChanged); err != nil {
		return err
	}
	ucplog.FromContextOrDiscard(ctx).Info(message, authz.LogFieldMode, mode, authz.LogFieldCode, reason)
	return authz.Apply(ctx, mode, authz.Decision{
		Code: reason, Action: "controller/reconcile", Target: client.ObjectKeyFromObject(object).String(),
	})
}

// maxConditionMessage is the radapp.io CRDs' limit on a condition message, in
// characters.
const maxConditionMessage = 32768

// boundConditionMessage cuts message to maxConditionMessage characters, so a
// status update carrying it passes CRD validation.
func boundConditionMessage(message string) string {
	if len(message) <= maxConditionMessage {
		return message
	}
	runes := []rune(message)
	return string(runes[:min(maxConditionMessage, len(runes))])
}

func recordAuthorizationCondition(ctx context.Context, c client.Client, object client.Object, conditions *[]metav1.Condition, mode authz.Mode, reason, message string, changed bool) error {
	before := slices.Clone(*conditions)
	message = boundConditionMessage(message)
	if mode == authz.ModeOff {
		meta.RemoveStatusCondition(conditions, authorizationCondition)
	} else {
		status := metav1.ConditionFalse
		if reason == reasonAuthorized {
			status = metav1.ConditionTrue
		}
		meta.SetStatusCondition(conditions, metav1.Condition{Type: authorizationCondition, Status: status,
			Reason: reason, Message: message, ObservedGeneration: object.GetGeneration()})
	}
	if changed || !reflect.DeepEqual(before, *conditions) {
		if err := c.Status().Update(ctx, object); err != nil {
			if mode == authz.ModeEnforce {
				return fmt.Errorf("record authorization condition: %w", err)
			}
			*conditions = before
			ucplog.FromContextOrDiscard(ctx).Error(err, "Cannot record advisory authorization condition", "object", client.ObjectKeyFromObject(object))
		}
	}
	return nil
}

func (a ReconcileAuthorization) verifyTemplateSource(ctx context.Context, source *radappiov1alpha3.DeploymentTemplate) error {
	if a.SourceReader == nil {
		return fmt.Errorf("live DeploymentTemplate source reader is unavailable")
	}
	current := &radappiov1alpha3.DeploymentTemplate{}
	if err := a.SourceReader.Get(ctx, client.ObjectKeyFromObject(source), current); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("%w: DeploymentTemplate no longer exists", execution.ErrSourceChanged)
		}
		return fmt.Errorf("read live DeploymentTemplate: %w", err)
	}
	namespace := &corev1.Namespace{}
	if err := a.SourceReader.Get(ctx, client.ObjectKey{Name: source.Namespace}, namespace); err != nil {
		return fmt.Errorf("read live source namespace: %w", err)
	}
	if source.UID == "" || current.UID != source.UID || current.Generation != source.Generation ||
		!reflect.DeepEqual(current.Spec, source.Spec) || !reflect.DeepEqual(current.OwnerReferences, source.OwnerReferences) ||
		current.DeletionTimestamp != nil || namespace.UID == "" || namespace.DeletionTimestamp != nil {
		return fmt.Errorf("%w: DeploymentTemplate identity, input or ownership changed", execution.ErrSourceChanged)
	}
	return nil
}

// reconcileAuthorization reports passive ownership without sending any UCP call
// or adopting a child resume token. Only the template coordinator dispatches.
// The one exception is a terminating tracker whose controlling template no
// longer exists: Enforce releases its finalizer only after UCP confirms it
// holds no unsettled work or recorded outputs for that template, and DryRun
// previews that check. A nil result lets Reconcile run the legacy orphan path,
// which removes the finalizer and deletes nothing.
func (r *DeploymentResourceReconciler) reconcileAuthorization(ctx context.Context, reader client.Reader, child *radappiov1alpha3.DeploymentResource) error {
	mode := r.Authorization.Options.EffectiveMode()
	if mode == authz.ModeOff {
		return recordAuthorizationCondition(ctx, r.Client, child, &child.Status.Conditions, mode, "", "", false)
	}
	reason := v1.CodeAuthorizationUnavailable
	message := "Passive inventory tracker: only its owning DeploymentTemplate coordinator may dispatch or resume output work."
	var vanished *metav1.OwnerReference
	ref := metav1.GetControllerOf(child)
	if ref != nil {
		gv, err := schema.ParseGroupVersion(ref.APIVersion)
		if err == nil && gv.Group == radappiov1alpha3.GroupVersion.Group && ref.Kind == deploymentTemplateKind {
			owner := &radappiov1alpha3.DeploymentTemplate{}
			if err := reader.Get(ctx, client.ObjectKey{Namespace: child.Namespace, Name: ref.Name}, owner); err != nil {
				message += " The live owning template is unavailable."
				if apierrors.IsNotFound(err) {
					vanished = ref
				}
			} else if owner.UID != ref.UID {
				reason = v1.CodeExecutionRecordNotActive
				message += " The owner UID changed; this tracker cannot be rebound."
				vanished = ref
			} else {
				reason, message = r.Authorization.templateDecision(owner)
				if reason == "" {
					// The owner may deploy; this tracker still never dispatches.
					reason = v1.CodeAuthorizationUnavailable
				}
				message = "Passive tracker: " + message + " Only the owning template may dispatch; child tokens and IDs grant no authority."
			}
		}
	}
	released := false
	if child.DeletionTimestamp != nil && vanished != nil && mode != authz.ModeOff && r.Authorization.Deleter == nil {
		message += " UCP source deletion is not configured, so the finalizer is retained in Enforce."
	} else if child.DeletionTimestamp != nil && vanished != nil && mode != authz.ModeOff {
		var err error
		released, err = r.confirmVanishedOwner(ctx, child, vanished, mode)
		switch {
		case err != nil && mode == authz.ModeEnforce:
			reason = issueReason(err)
			message += " Enforce retains the finalizer until UCP confirms the template's state is settled: " + sanitizeFailureMessage(err)
		case err != nil:
			message += " DryRun: Enforce would retain the finalizer: " + sanitizeFailureMessage(err)
		case mode == authz.ModeDryRun:
			message += " DryRun: UCP verified the template is gone; it did not check whether its state is settled."
		}
	}
	if err := recordAuthorizationCondition(ctx, r.Client, child, &child.Status.Conditions, mode, reason, message, false); err != nil {
		return err
	}
	ucplog.FromContextOrDiscard(ctx).Info(message, authz.LogFieldMode, mode)
	if child.DeletionTimestamp != nil && !released {
		return authz.Apply(ctx, mode, authz.Decision{Code: reason, Action: "controller/reconcile", Target: client.ObjectKeyFromObject(child).String()})
	}
	return nil
}

// confirmVanishedOwner asks UCP whether the tracker's vanished controlling
// template, ref, has settled state with no recorded outputs. UCP reads the
// template's absence itself, so an edited owner reference cannot release a
// live template's tracker. Releasing a tracker finalizer deletes nothing.
func (r *DeploymentResourceReconciler) confirmVanishedOwner(ctx context.Context, child *radappiov1alpha3.DeploymentResource, ref *metav1.OwnerReference, mode authz.Mode) (bool, error) {
	preview := mode != authz.ModeEnforce
	if preview {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, previewTimeout)
		defer cancel()
	}
	out, err := r.Authorization.Deleter.DeleteSource(ctx, kubeauthz.SourceDeleteRequest{
		Source:   kubeauthz.SourceIssueSource{Namespace: child.Namespace, Name: ref.Name, UID: string(ref.UID)},
		Vanished: true, Preview: preview,
	})
	switch {
	case err != nil || preview:
		return false, err
	case out.DryRun || !out.Released:
		return false, &SourceIssueError{Code: v1.CodeAuthorizationUnavailable, Message: "UCP did not confirm the template's state is settled"}
	}
	return true, nil
}
