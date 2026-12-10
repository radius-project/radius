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
// It cannot issue execution records. Even a mapped target must wait for trusted
// UCP expansion, issuance and execution-reference transport before enforcement.
type ReconcileAuthorization struct {
	Options authz.Options
	Policy  *authz.NamespacePolicy
	// SourceReader bypasses informer lag for continuity checks, never approval.
	SourceReader client.Reader
}

const authorizationCondition = "Authorized"

func (a ReconcileAuthorization) templateDecision(template *radappiov1alpha3.DeploymentTemplate) (string, string) {
	if template.DeletionTimestamp != nil {
		return v1.CodeAuthorizationUnavailable, "Inventory-derived delete authorization and execution-reference transport are not available."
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
	// ProviderConfig is only an early rejection check. It cannot resolve template
	// expressions, references, recipes or polling tokens into approved work.
	return v1.CodeAuthorizationUnavailable, "Trusted UCP source verification, complete cross-scope expansion, issuance/callback protocol and polling execution references are not available."
}

// authorizeReconcile runs before polling, finalizers, group creation or cleanup.
// Status IDs, resume tokens and owner references are never treated as authority.
func authorizeReconcile(ctx context.Context, c client.Client, a ReconcileAuthorization, object *radappiov1alpha3.DeploymentTemplate) error {
	mode := a.Options.EffectiveMode()
	if mode == authz.ModeOff {
		return recordAuthorizationCondition(ctx, c, object, &object.Status.Conditions, mode, "", "", false)
	}
	reason, message := a.templateDecision(object)
	if reason == v1.CodeAuthorizationUnavailable && object.DeletionTimestamp == nil {
		if err := a.verifyTemplateSource(ctx, object); err != nil {
			reason, message = v1.CodeAuthorizationUnavailable, err.Error()
			if errors.Is(err, execution.ErrSourceChanged) {
				reason = v1.CodeExecutionRecordNotActive
			}
		}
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

func recordAuthorizationCondition(ctx context.Context, c client.Client, object client.Object, conditions *[]metav1.Condition, mode authz.Mode, reason, message string, changed bool) error {
	before := slices.Clone(*conditions)
	if len(message) > 32768 {
		runes := []rune(message)
		message = string(runes[:min(32768, len(runes))])
	}
	if mode == authz.ModeOff {
		meta.RemoveStatusCondition(conditions, authorizationCondition)
	} else {
		meta.SetStatusCondition(conditions, metav1.Condition{Type: authorizationCondition, Status: metav1.ConditionFalse,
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
func (r *DeploymentResourceReconciler) reconcileAuthorization(ctx context.Context, reader client.Reader, child *radappiov1alpha3.DeploymentResource) error {
	mode := r.Authorization.Options.EffectiveMode()
	if mode == authz.ModeOff {
		return recordAuthorizationCondition(ctx, r.Client, child, &child.Status.Conditions, mode, "", "", false)
	}
	reason := v1.CodeAuthorizationUnavailable
	message := "Passive inventory tracker: only its owning DeploymentTemplate coordinator may dispatch or resume output work."
	ref := metav1.GetControllerOf(child)
	if ref != nil {
		gv, err := schema.ParseGroupVersion(ref.APIVersion)
		if err == nil && gv.Group == radappiov1alpha3.GroupVersion.Group && ref.Kind == deploymentTemplateKind {
			owner := &radappiov1alpha3.DeploymentTemplate{}
			if err := reader.Get(ctx, client.ObjectKey{Namespace: child.Namespace, Name: ref.Name}, owner); err != nil {
				message += " The live owning template is unavailable."
			} else if owner.UID != ref.UID {
				reason = v1.CodeExecutionRecordNotActive
				message += " The owner UID changed; this tracker cannot be rebound."
			} else {
				reason, message = r.Authorization.templateDecision(owner)
				message = "Passive tracker: " + message + " Only the owning template may dispatch; child tokens and IDs grant no authority."
			}
		}
	}
	if err := recordAuthorizationCondition(ctx, r.Client, child, &child.Status.Conditions, mode, reason, message, false); err != nil {
		return err
	}
	ucplog.FromContextOrDiscard(ctx).Info(message, authz.LogFieldMode, mode)
	if child.DeletionTimestamp != nil {
		return authz.Apply(ctx, mode, authz.Decision{Code: reason, Action: "controller/reconcile", Target: client.ObjectKeyFromObject(child).String()})
	}
	return nil
}
