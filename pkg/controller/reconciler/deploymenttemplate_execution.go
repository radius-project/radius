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
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	"github.com/radius-project/radius/pkg/middleware"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (r *DeploymentTemplateReconciler) enforce() bool {
	return r.Authorization.Options.EffectiveMode() == authz.ModeEnforce
}

// newSourceDeploymentPut builds the deployment PUT for the template's current
// inputs. UCP compares the body with the inputs it loads from the live source,
// so both sides use the same normalization. UCP hashes the PUT after its
// router normalizes the routing segments, so issuance and the PUT both use
// that path.
func newSourceDeploymentPut(owner *radappiov1alpha3.DeploymentTemplate, resourceID string) (*sourceDeploymentPut, error) {
	resourceID = middleware.NormalizeRoutingPath(resourceID)
	inputs, err := kubeauthz.NormalizeDeploymentInputs(owner.Spec)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(strings.ToLower(resourceID), strings.ToLower(inputs.Scope)+"/providers/") {
		return nil, fmt.Errorf("deployment %q is outside the template's scope", resourceID)
	}
	body, err := json.Marshal(inputs.Deployment)
	if err != nil {
		return nil, err
	}
	return &sourceDeploymentPut{resourceID: resourceID, body: body}, nil
}

func sourceOf(owner *radappiov1alpha3.DeploymentTemplate) kubeauthz.SourceIssueSource {
	return kubeauthz.SourceIssueSource{Namespace: owner.Namespace, Name: owner.Name, UID: string(owner.UID)}
}

// issueRecord requests a fresh record for exactly one PUT. Records are never
// reused: each dispatch attempt, including one after a revoked or failed
// record, issues a new one for the inputs it sends.
func (r *DeploymentTemplateReconciler) issueRecord(ctx context.Context, owner *radappiov1alpha3.DeploymentTemplate, resourceID string) (*sourceDeploymentPut, string, error) {
	if r.Authorization.Issuer == nil {
		return nil, "", &SourceIssueError{Code: v1.CodeAuthorizationUnavailable, Message: "UCP execution record issuance is not configured"}
	}
	if _, ok := r.ResourceDeploymentsClient.(rawDeploymentClient); !ok {
		return nil, "", &SourceIssueError{Code: v1.CodeAuthorizationUnavailable, Message: "the deployment client cannot send an exact approved request"}
	}
	put, err := newSourceDeploymentPut(owner, resourceID)
	if err != nil {
		return nil, "", unbindableInputs(err)
	}
	issued, err := r.Authorization.Issuer.IssueSource(ctx, put.issueRequest(sourceOf(owner)))
	if err != nil {
		return nil, "", err
	}
	if issued.RecordID == "" || issued.DryRun {
		return nil, "", &SourceIssueError{Code: v1.CodeAuthorizationUnavailable, Message: "UCP issued no execution record"}
	}
	setExecutionRecord(owner, metav1.ConditionTrue, reasonRecordIssued,
		fmt.Sprintf("UCP issued a single-use execution record for deployment %q.", resourceID))
	return put, issued.RecordID, nil
}

// unbindableInputs refuses template inputs no record can bind.
func unbindableInputs(err error) error {
	return &SourceIssueError{Status: 400, Code: v1.CodeAuthorizationFailed, Message: err.Error()}
}

// refuseRecord stops this attempt before any mutation. Denial, an inactive
// source and unavailability all retry with backoff on a new record; the
// finalizer and outputs are retained and nothing is deleted.
func (r *DeploymentTemplateReconciler) refuseRecord(ctx context.Context, owner *radappiov1alpha3.DeploymentTemplate, err error) (ctrl.Result, error) {
	reason := issueReason(err)
	setExecutionRecord(owner, metav1.ConditionFalse, reason,
		"Enforce stopped before resource changes: "+sanitizeFailureMessage(err))
	ucplog.FromContextOrDiscard(ctx).Info("Execution record refused.", authz.LogFieldMode, authz.ModeEnforce, authz.LogFieldCode, reason)
	return r.failCoordinator(ctx, owner, fmt.Errorf("execution record unavailable: %w", err))
}

// previewRecord asks UCP whether it would issue a record. DryRun reports the
// outcome and continues on the compatibility path either way.
func (r *DeploymentTemplateReconciler) previewRecord(ctx context.Context, owner *radappiov1alpha3.DeploymentTemplate, resourceID string) {
	if r.Authorization.Issuer == nil {
		return
	}
	put, err := newSourceDeploymentPut(owner, resourceID)
	if err != nil {
		err = unbindableInputs(err)
	} else {
		request := put.issueRequest(sourceOf(owner))
		request.Preview = true
		_, err = r.Authorization.Issuer.IssueSource(ctx, request)
	}
	if err != nil {
		reason := issueReason(err)
		setExecutionRecord(owner, metav1.ConditionFalse, reason,
			"DryRun: Enforce would stop before resource changes: "+sanitizeFailureMessage(err))
		ucplog.FromContextOrDiscard(ctx).Info("DryRun: execution record would be refused.", authz.LogFieldMode, authz.ModeDryRun, authz.LogFieldCode, reason)
		return
	}
	setExecutionRecord(owner, metav1.ConditionTrue, reasonRecordPreview,
		"DryRun: UCP's issuance checks passed for this deployment; the compatibility path sends it without a record.")
}

// verifyDeployment lets Enforce adopt a deployment's outputs only after UCP
// confirms, from the live source and its own records, that it issued this
// template's record to the controller and bound the record to exactly this
// deployment. The stored record ID is only a lookup key. It returns nil to
// adopt. A refusal, including a record retention has removed, fails the
// attempt without adopting or deleting anything, and the next attempt issues a
// fresh record; an outage keeps the phase and finalizer and retries. DryRun
// and Off issue no record and adopt as before.
func (r *DeploymentTemplateReconciler) verifyDeployment(ctx context.Context, owner *radappiov1alpha3.DeploymentTemplate, deploymentID string) (*ctrl.Result, error) {
	if !r.enforce() {
		return nil, nil
	}
	err := r.checkDeployment(ctx, owner, deploymentID)
	if err == nil {
		return nil, nil
	}
	reason := issueReason(err)
	var result ctrl.Result
	if reason == v1.CodeAuthorizationUnavailable {
		result, err = r.operationReadFailed(ctx, owner, fmt.Errorf("verify the deployment's execution record: %w", err))
		return &result, err
	}
	setExecutionRecord(owner, metav1.ConditionFalse, reason,
		"Enforce did not adopt the deployment's outputs: UCP did not confirm that this template's execution record bound it; the next attempt issues a fresh record: "+sanitizeFailureMessage(err))
	ucplog.FromContextOrDiscard(ctx).Info("Deployment not verified.", authz.LogFieldMode, authz.ModeEnforce, authz.LogFieldCode, reason)
	result, err = r.failCoordinator(ctx, owner, fmt.Errorf("deployment not verified: %w", err))
	return &result, err
}

func (r *DeploymentTemplateReconciler) checkDeployment(ctx context.Context, owner *radappiov1alpha3.DeploymentTemplate, deploymentID string) error {
	recordID := owner.Status.Coordinator.RecordID
	if recordID == "" {
		return &SourceIssueError{Status: http.StatusForbidden, Code: v1.CodeExecutionRecordNotActive, Message: "the dispatched deployment has no execution record"}
	}
	// authorizeReconcile refuses Enforce before any poll when no issuer is configured.
	verified, err := r.Authorization.Issuer.IssueSource(ctx, kubeauthz.SourceIssueRequest{
		Source: sourceOf(owner), Verify: &kubeauthz.SourceVerifyInput{RecordID: recordID, DeploymentID: deploymentID},
	})
	if err != nil {
		return err
	}
	if !verified.Verified || verified.RecordID != recordID {
		return &SourceIssueError{Code: v1.CodeAuthorizationUnavailable, Message: "UCP did not verify the deployment"}
	}
	return nil
}

// deleteUnavailable stops a per-output delete in Enforce. UCP deletes outputs
// only through the source deletion lifecycle once the template itself is
// deleted, so an output a live template no longer declares is retained and
// the request retries with backoff.
func (r *DeploymentTemplateReconciler) deleteUnavailable(ctx context.Context, owner *radappiov1alpha3.DeploymentTemplate) (ctrl.Result, error) {
	if r.recordDeferredDeletes(owner, true) {
		if err := r.saveCoordinator(ctx, owner); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, authz.Apply(ctx, authz.ModeEnforce, authz.Decision{
		Code: v1.CodeAuthorizationUnavailable, Action: "controller/delete", Target: client.ObjectKeyFromObject(owner).String(),
	})
}

// recordDeferredDeletes reports whether Enforce is holding output deletions
// and returns true if the condition changed.
func (r *DeploymentTemplateReconciler) recordDeferredDeletes(owner *radappiov1alpha3.DeploymentTemplate, deferred bool) bool {
	if !deferred {
		return meta.RemoveStatusCondition(&owner.Status.Conditions, deletionAuthorizedCondition)
	}
	return meta.SetStatusCondition(&owner.Status.Conditions, metav1.Condition{
		Type: deletionAuthorizedCondition, Status: metav1.ConditionFalse, Reason: v1.CodeAuthorizationUnavailable,
		Message:            "Enforce retains outputs this template no longer declares: UCP deletes recorded outputs only when the template itself is deleted.",
		ObservedGeneration: owner.Generation,
	})
}

func setExecutionRecord(owner *radappiov1alpha3.DeploymentTemplate, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&owner.Status.Conditions, metav1.Condition{
		Type: executionRecordCondition, Status: status, Reason: reason, Message: message, ObservedGeneration: owner.Generation,
	})
}
