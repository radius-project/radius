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
	"reflect"
	"slices"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	"github.com/radius-project/radius/pkg/middleware"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	corev1 "k8s.io/api/core/v1"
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
// only through the source deletion lifecycle; its output prune route
// (pruneOutputs) only reports them. The controller sends no DELETE of its own
// and the request retries with backoff.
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

// pruneOutputs asks UCP which recorded outputs this live, up-to-date template
// no longer declares. UCP derives them from its own inventory and the
// template's latest successful deployment; status only reports. UCP deletes
// none of them yet, so outputs stay PendingDelete, and the template
// ReadyPendingCleanup, until UCP reports none left. Outputs UCP reports as
// shared stay listed, because another source still claims them; if UCP lists
// only some shared outputs, every output stays listed. An output the latest
// deployment still declares, such as one whose tracker was deleted, also stays
// listed: UCP does not report it, and Enforce keeps the spec hash, so no
// redeploy settles it. Condition messages
// count the outputs and name at most maxConditionOutputs of them.
func (r *DeploymentTemplateReconciler) pruneOutputs(ctx context.Context, owner *radappiov1alpha3.DeploymentTemplate) (ctrl.Result, error) {
	out, err := r.Authorization.Pruner.PruneSource(ctx, kubeauthz.SourcePruneRequest{Source: sourceOf(owner)})
	if err == nil && out.DryRun {
		err = &SourceIssueError{Code: v1.CodeAuthorizationUnavailable, Message: "UCP previewed the prune instead of running it"}
	}
	before := owner.Status.DeepCopy()
	owner.Status.Phrase = radappiov1alpha3.DeploymentTemplatePhraseReadyPendingCleanup
	owner.Status.ObservedGeneration = owner.Generation
	result, decision := ctrl.Result{RequeueAfter: r.deleteRetryDelay()}, error(nil)
	switch {
	case err != nil:
		reason := issueReason(err)
		setDeletionAuthorized(owner, metav1.ConditionFalse, reason,
			"Enforce retains outputs this template no longer declares: "+sanitizeFailureMessage(err))
		result, decision = ctrl.Result{}, authz.Apply(ctx, authz.ModeEnforce, authz.Decision{
			Code: reason, Action: "controller/delete", Target: client.ObjectKeyFromObject(owner).String(),
		})
	case out.Blocked != "":
		setDeletionAuthorized(owner, metav1.ConditionFalse, out.Blocked,
			"Enforce retains outputs this template no longer declares until UCP holds a completed, successful deployment of the template to prune against.")
	case !out.Pruned:
		pending := len(out.Pending) + out.PendingOmitted
		message := fmt.Sprintf("Enforce retains %d output(s) this template no longer declares: UCP reports them but does not yet delete the outputs of a live template.",
			len(out.Deferred)+out.DeferredOmitted+pending)
		if pending != 0 {
			message += fmt.Sprintf(" UCP has create or delete work in flight for %d of them.", pending)
		}
		setDeletionAuthorized(owner, metav1.ConditionFalse, v1.CodeAuthorizationUnavailable, message)
	default:
		shared := map[string]bool{}
		for _, id := range out.Shared {
			shared[outputIdentity(id)] = true
		}
		var dropped []string
		held, undeclared := 0, false
		owner.Status.Coordinator.Outputs = slices.DeleteFunc(owner.Status.Coordinator.Outputs, func(output radappiov1alpha3.DeploymentOutputStatus) bool {
			if output.State != outputPendingDelete {
				return false
			}
			// UCP reports only outputs the latest deployment no longer
			// declares, so its silence about a declared one, such as an
			// output whose tracker was deleted, releases nothing.
			if slices.ContainsFunc(owner.Status.OutputResources, func(id string) bool { return sameOutput(id, output.ID) }) {
				held++
				return false
			}
			if out.SharedOmitted != 0 || shared[outputIdentity(output.ID)] {
				undeclared = true
				return false
			}
			dropped = append(dropped, output.ID)
			return true
		})
		if len(dropped) != 0 {
			message := fmt.Sprintf("UCP records no output for this template that its latest deployment no longer declares. Status listed %d such output(s); any UCP did not record, such as outputs deployed before Enforce, are retained: %s",
				len(dropped), strings.Join(dropped, ", "))
			ucplog.FromContextOrDiscard(ctx).Info(message, authz.LogFieldMode, authz.ModeEnforce)
			if r.EventRecorder != nil {
				r.EventRecorder.Event(owner, corev1.EventTypeNormal, reasonOutputsRetained, message)
			}
		}
		switch {
		case undeclared:
			message := fmt.Sprintf("Enforce retains outputs this template no longer declares while another source still claims %d of them: %s.",
				len(out.Shared)+out.SharedOmitted, outputSample(out.Shared, out.SharedOmitted))
			if out.SharedOmitted != 0 {
				message += " UCP listed only some of the shared outputs, so status keeps every output this template no longer declares."
			}
			setDeletionAuthorized(owner, metav1.ConditionFalse, reasonOutputShared, message)
		case held != 0:
			setDeletionAuthorized(owner, metav1.ConditionFalse, v1.CodeAuthorizationUnavailable, fmt.Sprintf(
				"Enforce retains %d output(s) this template still declares but whose trackers were deleted: UCP deletes an output of a live template only after the template stops declaring it.", held))
		default:
			owner.Status.Phrase = radappiov1alpha3.DeploymentTemplatePhraseReady
			meta.RemoveStatusCondition(&owner.Status.Conditions, deletionAuthorizedCondition)
			result = r.again()
		}
	}
	if !reflect.DeepEqual(before, &owner.Status) {
		if err := r.saveCoordinator(ctx, owner); err != nil {
			return ctrl.Result{}, err
		}
	}
	return result, decision
}

// maxConditionOutputs caps the output IDs one condition message names.
const maxConditionOutputs = 10

// outputSample names at most maxConditionOutputs of ids and counts the rest,
// including the omitted IDs UCP did not list.
func outputSample(ids []string, omitted int) string {
	listed := ids[:min(len(ids), maxConditionOutputs)]
	sample := strings.Join(listed, ", ")
	if rest := len(ids) - len(listed) + omitted; rest != 0 {
		sample += fmt.Sprintf(" and %d more", rest)
	}
	return sample
}

// recordDeferredDeletes reports whether Enforce is holding output deletions
// and returns true if the condition changed.
func (r *DeploymentTemplateReconciler) recordDeferredDeletes(owner *radappiov1alpha3.DeploymentTemplate, deferred bool) bool {
	if !deferred {
		return meta.RemoveStatusCondition(&owner.Status.Conditions, deletionAuthorizedCondition)
	}
	return meta.SetStatusCondition(&owner.Status.Conditions, metav1.Condition{
		Type: deletionAuthorizedCondition, Status: metav1.ConditionFalse, Reason: v1.CodeAuthorizationUnavailable,
		Message:            "Enforce retains outputs this template no longer declares: the controller sends no DELETE of its own, and UCP output pruning is not configured or has not run.",
		ObservedGeneration: owner.Generation,
	})
}

func setExecutionRecord(owner *radappiov1alpha3.DeploymentTemplate, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&owner.Status.Conditions, metav1.Condition{
		Type: executionRecordCondition, Status: status, Reason: reason, Message: message, ObservedGeneration: owner.Generation,
	})
}
