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

package execution

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// Reasons name the execution rule that denied a request. They are a closed set
// of stable identifiers that reveal no request, record or policy data, so
// authz.DeniedError returns them to the authenticated caller with
// GrantScopeExceeded and OperationInputMismatch. Free-text causes, caller
// identities and input values are only logged.
const (
	ReasonRecordHasNoBounds     = "record-has-no-bounds"
	ReasonBoundsInvalid         = "bounds-invalid"
	ReasonPlanEmpty             = "plan-empty"
	ReasonNestingTooDeep        = "nesting-too-deep"
	ReasonBodyNotApproved       = "body-not-approved" // preflight returned ErrUnplannedBody
	ReasonBoundsMismatch        = "bounds-mismatch"
	ReasonRouteNotMapped        = "route-not-mapped"
	ReasonRouteNotPlanned       = "route-not-planned"
	ReasonCheckNotApproved      = "check-not-approved" // an implied check, such as a credential read
	ReasonRecipeNotApproved     = "recipe-not-approved"
	ReasonApprovalChanged       = "approval-changed"
	ReasonOperationNotInRecord  = "operation-not-in-record"
	ReasonNoOwnedOutputs        = "no-owned-outputs"
	ReasonCallbackHeaderMissing = "callback-header-missing"
	ReasonSourceRecordMissing   = "source-record-missing"
	ReasonSourceRecordInvalid   = "source-record-invalid" // repeated headers, or not a deployment PUT
	ReasonOutsideRecordBounds   = model.ReasonOutsideRecordBounds
	ReasonInputDiffers          = model.ReasonInputDiffers
	ReasonInputInvalid          = model.ReasonInputInvalid
	ReasonRouteNotInRecord      = model.ReasonRouteNotInRecord
)

// Work fields a claim compares besides the bound input fields.
const (
	claimFieldResourceID = "resourceId"
	claimFieldAction     = "action"
)

// causeReasons derive a reason from a sentinel cause for sites that deny
// without one.
var causeReasons = []struct {
	err    error
	reason string
}{
	{ErrUnplannedBody, ReasonBodyNotApproved},
	{model.ErrOutsideBounds, ReasonOutsideRecordBounds},
	{ErrNoOwnedOutputs, ReasonNoOwnedOutputs},
}

// inputMismatchError is ErrInputMismatch with the rule that failed and the
// names, never the values, of the fields that differ.
type inputMismatchError struct {
	reason string
	fields []string
	cause  error
}

func (e *inputMismatchError) Error() string {
	msg := ErrInputMismatch.Error()
	if len(e.fields) > 0 {
		msg += " (mismatched fields: " + strings.Join(e.fields, ", ") + ")"
	}
	if e.cause != nil {
		msg += ": " + e.cause.Error()
	}
	return msg
}

func (e *inputMismatchError) Unwrap() []error {
	if e.cause == nil {
		return []error{ErrInputMismatch}
	}
	return []error{ErrInputMismatch, e.cause}
}

// mismatchedWork names the claim fields of work that differ from op.
func mismatchedWork(op *model.Operation, work model.RoutedWork) []string {
	var fields []string
	if !model.SameID(op.Approval.ResourceID, work.ResourceID) {
		fields = append(fields, claimFieldResourceID)
	}
	if !model.SameID(op.Approval.Action, work.Action) {
		fields = append(fields, claimFieldAction)
	}
	return append(fields, model.MismatchedInputFields(op, work.Input)...)
}

// withDenialDetail returns a copy of denied with a reason and fields derived
// from err when denied has none.
func withDenialDetail(denied *authz.DeniedError, err error) *authz.DeniedError {
	out := *denied
	out.Fields = slices.Clone(denied.Fields)
	if mismatch, ok := errors.AsType[*inputMismatchError](err); ok {
		if out.Reason == "" {
			out.Reason = mismatch.reason
		}
		if len(out.Fields) == 0 {
			out.Fields = slices.Clone(mismatch.fields)
		}
	}
	if out.Reason == "" {
		for _, c := range causeReasons {
			if errors.Is(err, c.err) {
				out.Reason = c.reason
				break
			}
		}
	}
	return &out
}

// reasonOf returns the reason err carries or derives from its cause.
func reasonOf(err error) string {
	denied := &authz.DeniedError{}
	if d, ok := errors.AsType[*authz.DeniedError](err); ok {
		denied = d
	}
	return withDenialDetail(denied, err).Reason
}

// logCauses are the sentinel errors whose fixed messages a denial or conflict
// log may name as its cause. Free error text is never logged there: a wrapped
// downstream error, such as an Azure response error, can carry its whole
// response body.
var logCauses = []error{
	ErrUnplannedBody, ErrNoOwnedOutputs, ErrAzureMetadataUnavailable, ErrEnvironmentNotFound, ErrRecipeNotRegistered,
	ErrCloudScopeConflict, ErrUnsupportedDeploymentVersion, ErrMalformedDeployment,
	ErrKubernetesNamespaceUnbound, ErrApplicationNotFound, ErrApplicationEnvironment, ErrIsolationUnavailable,
	ErrEnforcementRequired, ErrEnforcementDisabled, ErrAdapterUnavailable, ErrNotPrepared, ErrCreateOutcomeUnknown,
	ErrDeleteNotPrepared, ErrDeleteOutcomeUnknown,
	ErrUnboundPropertyWrite, ErrUnreportedBody, ErrRuntimeSlot, ErrInvalidPropertyReference,
	ErrSlotKeyUnavailable, ErrGroupsUnavailable, ErrNotSourceBound, ErrNotAdmitted, ErrSourceDeleting,
	errSourceDeletionPending,
	ErrControllerAuthorityUnavailable, ErrMappingRevisionStale, ErrMappingRevisionConflict,
	ErrMappingStateUnavailable, ErrEnvelopeBindingMismatch, ErrEnvelopeBindingInvalid,
	ErrUnauthenticated, ErrNotAssigned, ErrInputMismatch, ErrQueueWaitExceeded, ErrNotActive,
	ErrOperationCancelled, ErrOperationFinal, ErrLeaseHeld, ErrNotLeaseHolder, ErrLeaseExpired,
	ErrOperationChanged, ErrCallbackInProgress, ErrCallbackReplayed, ErrStalePolicyGeneration,
	model.ErrOutsideBounds, model.ErrInvalidInput, model.ErrParentNotActive, model.ErrSourceChanged,
	model.ErrRecordNotFound, model.ErrOutputPending, model.ErrInventoryFenced, model.ErrFenceUnavailable,
	model.ErrEnvelopeMissing, model.ErrEnvelopeMalformed, model.ErrEnvelopeTooLarge,
	model.ErrEnvelopeUnsupportedVersion,
}

// causeLogFields returns err's vetted cause fields: "cause", the fixed
// messages of the sentinels err wraps, and "causeType", the Go type of its
// innermost error.
func causeLogFields(err error) []any {
	if err == nil {
		return nil
	}
	var causes []string
	for _, sentinel := range logCauses {
		if errors.Is(err, sentinel) {
			causes = append(causes, sentinel.Error())
		}
	}
	var values []any
	if len(causes) > 0 {
		values = append(values, "cause", strings.Join(causes, "; "))
	}
	return append(values, "causeType", fmt.Sprintf("%T", innermost(err)))
}

// innermost follows err's wrapped errors, the last of a joined set, to the
// end.
func innermost(err error) error {
	for {
		var next error
		switch e := err.(type) {
		case interface{ Unwrap() error }:
			next = e.Unwrap()
		case interface{ Unwrap() []error }:
			if wrapped := e.Unwrap(); len(wrapped) > 0 {
				next = wrapped[len(wrapped)-1]
			}
		}
		if next == nil {
			return err
		}
		err = next
	}
}

// logDenial logs a denied execution API request with its caller, reason,
// mismatched field names and vetted cause. None of these are returned beyond
// the reason and field names.
func logDenial(ctx context.Context, denied *authz.DeniedError, err error) {
	values := []any{"code", denied.Code, "action", denied.Action, "target", denied.Target}
	values = append(values, authz.DenialDetailLogFields(callerForLog(ctx), denied.Reason, denied.Fields)...)
	if err != nil && err.Error() != denied.Error() {
		values = append(values, causeLogFields(err)...)
	}
	ucplog.FromContextOrDiscard(ctx).Info("Execution API denied request", values...)
}

// unknownCaller is logged as the caller when none is verified.
const unknownCaller = "unknown"

// callerForLog names the verified caller: a Radius component's canonical
// name, or a Kubernetes user or workload as "<type>:<subject>". Groups are
// never included. It returns unknownCaller for an unverified caller.
func callerForLog(ctx context.Context) string {
	if component, ok := (model.ContextIdentity{}).VerifiedComponent(ctx); ok {
		return component
	}
	identity, ok := (ContextIdentities{}).Initiator(ctx)
	if !ok || identity.Principal.Type == nil || identity.Principal.Subject == nil {
		return unknownCaller
	}
	return string(*identity.Principal.Type) + ":" + *identity.Principal.Subject
}
