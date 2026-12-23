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

package reconciler

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	reasonDeletionInProgress = "CleanupInProgress"
	reasonDeletionPreview    = "DryRunDeletable"
	reasonOutputsRetained    = "OutputsRetained"
	reasonOutputShared       = "OutputShared"

	// previewTimeout bounds DryRun's advisory UCP call so a stalled peer
	// cannot hold the reconcile worker before the compatibility path runs.
	previewTimeout = 10 * time.Second
)

// reconcileSourceDeletion runs a terminating template's deletion in Enforce.
// UCP alone revokes the source's work and deletes the outputs it recorded for
// this exact source; the controller never dispatches a DELETE from editable
// status here. Each call advances UCP one step. Only a Released report removes
// this template's finalizer; every error keeps it.
func (r *DeploymentTemplateReconciler) reconcileSourceDeletion(ctx context.Context, owner *radappiov1alpha3.DeploymentTemplate) (ctrl.Result, error) {
	deleter := r.Authorization.Deleter
	if deleter == nil {
		return r.refuseDeletion(ctx, owner, &SourceIssueError{Code: v1.CodeAuthorizationUnavailable, Message: "UCP source deletion is not configured"})
	}
	out, err := deleter.DeleteSource(ctx, kubeauthz.SourceDeleteRequest{Source: sourceOf(owner)})
	if err == nil && out.DryRun {
		err = &SourceIssueError{Code: v1.CodeAuthorizationUnavailable, Message: "UCP previewed the deletion instead of running it"}
	}
	if err != nil {
		return r.refuseDeletion(ctx, owner, err)
	}
	if !out.Released {
		if err := r.reportDeleting(ctx, owner, metav1.ConditionTrue, reasonDeletionInProgress,
			"UCP is revoking this template's work and deleting the outputs it recorded; the finalizer is retained until UCP releases it."); err != nil {
			return ctrl.Result{}, err
		}
		return r.again(), nil
	}
	return r.releaseDeletedTemplate(ctx, owner)
}

// releaseDeletedTemplate retires this template's own trackers and then
// removes its finalizer. Trackers are matched by owner UID and retiring one
// deletes nothing it names. Every write carries the read resourceVersion, so
// it cannot release a recreated or concurrently changed object.
func (r *DeploymentTemplateReconciler) releaseDeletedTemplate(ctx context.Context, owner *radappiov1alpha3.DeploymentTemplate) (ctrl.Result, error) {
	children, err := r.ownedTrackers(ctx, owner)
	if err != nil {
		return ctrl.Result{}, err
	}
	for i := range children {
		if children[i].DeletionTimestamp == nil || controllerutil.ContainsFinalizer(&children[i], DeploymentResourceFinalizer) {
			if err := r.retireOwnedTracker(ctx, &children[i], owner); err != nil {
				return ctrl.Result{}, err
			}
			return r.again(), nil
		}
	}
	if retained := listedOutputs(owner); len(retained) > 0 {
		message := fmt.Sprintf("UCP released the template after deleting every output it recorded for this source. Status listed %d output(s); any UCP did not record, such as outputs deployed before Enforce, are retained: %s",
			len(retained), strings.Join(retained, ", "))
		ucplog.FromContextOrDiscard(ctx).Info(message, authz.LogFieldMode, authz.ModeEnforce)
		if r.EventRecorder != nil {
			r.EventRecorder.Event(owner, corev1.EventTypeWarning, reasonOutputsRetained, message)
		}
	}
	controllerutil.RemoveFinalizer(owner, DeploymentTemplateFinalizer)
	return ctrl.Result{}, r.Client.Update(ctx, owner)
}

// retireOwnedTracker deletes child under UID and resourceVersion
// preconditions, then removes its finalizer only while the same tracker is
// still terminating under owner. Any other state is an error to retry.
func (r *DeploymentTemplateReconciler) retireOwnedTracker(ctx context.Context, child *radappiov1alpha3.DeploymentResource, owner *radappiov1alpha3.DeploymentTemplate) error {
	if child.DeletionTimestamp == nil {
		uid, version := child.UID, child.ResourceVersion
		if err := r.Client.Delete(ctx, child, client.Preconditions{UID: &uid, ResourceVersion: &version}); err != nil {
			return client.IgnoreNotFound(err)
		}
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(child), child); err != nil {
			return client.IgnoreNotFound(err)
		}
		if child.UID != uid || child.DeletionTimestamp == nil || !isOwnedBy(*child, owner) {
			return fmt.Errorf("tracker %s changed while it was retired", client.ObjectKeyFromObject(child))
		}
	}
	if controllerutil.RemoveFinalizer(child, DeploymentResourceFinalizer) {
		return r.Client.Update(ctx, child)
	}
	return nil
}

// refuseDeletion records why Enforce keeps the finalizer and retries with
// backoff. A denial is reported, never turned into a deletion.
func (r *DeploymentTemplateReconciler) refuseDeletion(ctx context.Context, owner *radappiov1alpha3.DeploymentTemplate, err error) (ctrl.Result, error) {
	reason := issueReason(err)
	message := "Enforce retains the finalizer and outputs: " + sanitizeFailureMessage(err)
	if reason == recipes.RecipeCleanupInventoryUnavailable {
		// The user must act, as when Off mode's delete of the output fails:
		// report UCP's message, which names the output and how to delete it.
		// It is not an authorization denial, so it is not logged as one; the
		// error still retries with backoff.
		refusal, _ := errors.AsType[*SourceIssueError](err)
		message = sanitizeFailureMessage(errors.New(refusal.Message))
		if r.EventRecorder != nil {
			r.EventRecorder.Event(owner, corev1.EventTypeWarning, reason, message)
		}
		if updateErr := r.reportDeleting(ctx, owner, metav1.ConditionFalse, reason, message); updateErr != nil {
			return ctrl.Result{}, updateErr
		}
		ucplog.FromContextOrDiscard(ctx).Info("Source deletion is waiting for an output to be deleted.", authz.LogFieldCode, reason)
		return ctrl.Result{}, err
	}
	if updateErr := r.reportDeleting(ctx, owner, metav1.ConditionFalse, reason, message); updateErr != nil {
		return ctrl.Result{}, updateErr
	}
	ucplog.FromContextOrDiscard(ctx).Info("Source deletion refused.", authz.LogFieldMode, authz.ModeEnforce, authz.LogFieldCode, reason)
	return ctrl.Result{}, authz.Apply(ctx, authz.ModeEnforce, authz.Decision{
		Code: reason, Action: "controller/delete", Target: client.ObjectKeyFromObject(owner).String(),
	})
}

// reportDeleting sets the Deleting phase and deletion condition, writing
// status only when it changed.
func (r *DeploymentTemplateReconciler) reportDeleting(ctx context.Context, owner *radappiov1alpha3.DeploymentTemplate, status metav1.ConditionStatus, reason, message string) error {
	before := owner.Status.DeepCopy()
	owner.Status.Phrase = radappiov1alpha3.DeploymentTemplatePhraseDeleting
	setDeletionAuthorized(owner, status, reason, message)
	if reflect.DeepEqual(before, &owner.Status) {
		return nil
	}
	return r.Client.Status().Update(ctx, owner)
}

// previewSourceDeletion asks UCP once per generation whether it would run the
// deletion lifecycle. DryRun reports the outcome and keeps the compatibility
// deletion path either way; a failed diagnostic status write is only logged.
func (r *DeploymentTemplateReconciler) previewSourceDeletion(ctx context.Context, owner *radappiov1alpha3.DeploymentTemplate) {
	deleter := r.Authorization.Deleter
	if deleter == nil {
		return
	}
	if current := meta.FindStatusCondition(owner.Status.Conditions, deletionAuthorizedCondition); current != nil && current.ObservedGeneration == owner.Generation {
		return
	}
	previewCtx, cancel := context.WithTimeout(ctx, previewTimeout)
	defer cancel()
	_, err := deleter.DeleteSource(previewCtx, kubeauthz.SourceDeleteRequest{Source: sourceOf(owner), Preview: true})
	if err != nil {
		reason := issueReason(err)
		setDeletionAuthorized(owner, metav1.ConditionFalse, reason,
			"DryRun: Enforce would retain the finalizer and outputs: "+sanitizeFailureMessage(err))
		ucplog.FromContextOrDiscard(ctx).Info("DryRun: source deletion would be refused.", authz.LogFieldMode, authz.ModeDryRun, authz.LogFieldCode, reason)
	} else {
		setDeletionAuthorized(owner, metav1.ConditionTrue, reasonDeletionPreview,
			"DryRun: UCP verified the caller and that this exact template is terminating; it did not check cleanup readiness. The compatibility path deletes status outputs.")
	}
	if err := r.Client.Status().Update(ctx, owner); err != nil {
		ucplog.FromContextOrDiscard(ctx).Error(err, "Cannot record advisory deletion condition", "object", client.ObjectKeyFromObject(owner))
	}
}

func setDeletionAuthorized(owner *radappiov1alpha3.DeploymentTemplate, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&owner.Status.Conditions, metav1.Condition{
		Type: deletionAuthorizedCondition, Status: status, Reason: reason, Message: boundConditionMessage(message), ObservedGeneration: owner.Generation,
	})
}

// listedOutputs returns the outputs status names. Status is editable and only
// reported here, never used to decide what to delete.
func listedOutputs(owner *radappiov1alpha3.DeploymentTemplate) []string {
	var ids []string
	seen := map[string]bool{}
	add := func(id string) {
		if id != "" && !seen[outputIdentity(id)] {
			seen[outputIdentity(id)] = true
			ids = append(ids, id)
		}
	}
	if owner.Status.Coordinator != nil {
		for _, output := range owner.Status.Coordinator.Outputs {
			add(output.ID)
		}
	}
	for _, id := range owner.Status.OutputResources {
		add(id)
	}
	return ids
}
