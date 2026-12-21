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
	"net/http"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
)

// Envelope is the only execution data carried with routed work: two opaque IDs.
// It is not authentication and carries no approval; receivers load the bound
// resource, action, assigned component and input hash from storage.
type Envelope struct {
	RecordID    string `json:"recordId"`
	OperationID string `json:"operationId"`
}

// Envelope returns the wire identifiers for this operation.
func (o Operation) Envelope() Envelope {
	return Envelope{RecordID: o.RecordID, OperationID: o.ID}
}

// ComponentIdentity returns the caller's canonical component name only from
// verified authentication context. Missing context must return false; headers,
// request bodies, and other asserted strings are never identity.
type ComponentIdentity interface {
	VerifiedComponent(context.Context) (string, bool)
}

// RoutedWork is what a receiver derived from the request it actually received.
// ResourceID and Action must come from the receiver's trusted route mapping.
type RoutedWork struct {
	ResourceID string
	Action     string
	Input      Input
}

// Each receiver mode below matches one hop in the design's check table. The mode
// is fixed by the verifier type a receiver constructs, never inferred from the
// work or the caller. Every mode is an admission check: none claims the
// operation. Work admitted by a passing check may finish; a revocation, record
// close, operation cancel or lease reclaim takes effect at the next request or
// step boundary, when the next check reads the new state. There is no
// resource-write fencing. Repeating the same envelope with equivalent input is
// a retry. UCP and queued checks admit completed work only so the receiver's
// claim can return its stored result; the holder check still requires running
// work. Altered input, or input
// presented with another operation's envelope whose bound input differs, is
// rejected. Two open operations that bind identical work both accept it;
// duplicate-execution prevention belongs to worker claims. Only v1 hashes are
// accepted.

// UCPRequestVerifier is the resource provider's check for requests UCP routes
// to it: the verified caller is UCP and the operation is assigned to this
// provider.
type UCPRequestVerifier struct {
	check    inputCheck
	identity ComponentIdentity
	ucp      string
}

// NewUCPRequestVerifier requires the canonical names UCP authenticates as and
// this provider runs as. They come from receiver configuration, never requests.
func NewUCPRequestVerifier(reader Reader, identity ComponentIdentity, now func() time.Time, ucpComponent, selfComponent string) (*UCPRequestVerifier, error) {
	if identity == nil {
		return nil, errors.New("UCP request verifier requires a verified identity source")
	}
	if !ValidComponentName(ucpComponent) || !ValidComponentName(selfComponent) || ucpComponent == selfComponent {
		return nil, errors.New("UCP request verifier requires canonical, distinct UCP and receiver components")
	}
	check, err := newInputCheck(reader, now, selfComponent)
	if err != nil {
		return nil, err
	}
	return &UCPRequestVerifier{check: check, identity: identity, ucp: ucpComponent}, nil
}

// VerifyFromUCP requires a verified UCP caller, an operation assigned to this
// provider, and matching resource, action and request input.
func (v *UCPRequestVerifier) VerifyFromUCP(ctx context.Context, envelope Envelope, work RoutedWork) (*OperationRead, error) {
	caller, err := verifiedCaller(ctx, v.identity, work)
	if err != nil {
		return nil, err
	}
	if caller != v.ucp {
		return nil, deny(work, v1.CodeAuthorizationFailed, nil)
	}
	return v.check.verify(ctx, envelope, work, v.check.self)
}

// VerifyRequestFromUCP reads the envelope from header and applies
// VerifyFromUCP. The caller is checked first, so an unauthenticated or non-UCP
// caller is denied before the header is parsed. A missing or malformed header
// is denied as OperationNotAssigned and wraps the envelope's sentinel error.
func (v *UCPRequestVerifier) VerifyRequestFromUCP(ctx context.Context, header http.Header, work RoutedWork) (*OperationRead, error) {
	caller, err := verifiedCaller(ctx, v.identity, work)
	if err != nil {
		return nil, err
	}
	if caller != v.ucp {
		return nil, deny(work, v1.CodeAuthorizationFailed, nil)
	}
	envelope, err := EnvelopeFromHeader(header)
	if err != nil {
		return nil, deny(work, v1.CodeOperationNotAssigned, err)
	}
	return v.VerifyFromUCP(ctx, envelope, work)
}

// ContextIdentity is the ComponentIdentity for receivers behind Radius
// component authentication. It reads only authz.IdentityFromContext, which the
// authenticating middleware sets, and returns the canonical
// <component>.<namespace>.svc name.
type ContextIdentity struct{}

// VerifiedComponent implements ComponentIdentity.
func (ContextIdentity) VerifiedComponent(ctx context.Context) (string, bool) {
	identity, ok := authz.IdentityFromContext(ctx)
	if !ok || !ValidComponentName(identity.String()) {
		return "", false
	}
	return identity.String(), true
}

// QueuedWorkVerifier is a worker's check for work it dequeued. Queued work has
// no caller; the worker checks the operation is assigned to itself.
type QueuedWorkVerifier struct {
	check inputCheck
}

// NewQueuedWorkVerifier requires the canonical name this worker runs as.
func NewQueuedWorkVerifier(reader Reader, now func() time.Time, selfComponent string) (*QueuedWorkVerifier, error) {
	if !ValidComponentName(selfComponent) {
		return nil, errors.New("queued work verifier requires a canonical receiver component")
	}
	check, err := newInputCheck(reader, now, selfComponent)
	if err != nil {
		return nil, err
	}
	return &QueuedWorkVerifier{check: check}, nil
}

// VerifyQueued requires an operation assigned to this worker and queued inputs,
// including the recipe reference, that hash to the bound input.
func (v *QueuedWorkVerifier) VerifyQueued(ctx context.Context, envelope Envelope, work RoutedWork) (*OperationRead, error) {
	return v.check.verify(ctx, envelope, work, v.check.self)
}

// AssignedCallerVerifier is the holder check for a service the assigned
// component calls directly, such as the credential broker or data-access
// service. The verified caller must be the operation's assigned component and
// the current holder of its lease for the presented attempt.
type AssignedCallerVerifier struct {
	check    inputCheck
	identity ComponentIdentity
}

// NewAssignedCallerVerifier rejects missing dependencies rather than defaulting them.
func NewAssignedCallerVerifier(reader Reader, identity ComponentIdentity, now func() time.Time) (*AssignedCallerVerifier, error) {
	if identity == nil {
		return nil, errors.New("assigned caller verifier requires a verified identity source")
	}
	check, err := newInputCheck(reader, now, "")
	if err != nil {
		return nil, err
	}
	return &AssignedCallerVerifier{check: check, identity: identity}, nil
}

// VerifyAssignedCaller requires a verified caller equal to the operation's
// assigned component, matching resource, action and input, a running operation,
// and an unexpired lease whose attempt ID and generation equal attempt. The
// record is read after the operation and must be active and unexpired. Any
// lease mismatch, including a stale generation after a reclaim, is denied as
// not assigned. There is no lease-free path: synchronous work also claims the
// operation after VerifyFromUCP and before its first broker or data-access
// call, so every later hop uses this one holder check.
func (v *AssignedCallerVerifier) VerifyAssignedCaller(ctx context.Context, envelope Envelope, attempt Attempt, work RoutedWork) (*OperationRead, error) {
	return v.verifyHolder(ctx, envelope, attempt, work, false)
}

// VerifyAssignedCompletion is VerifyAssignedCaller for the live holder's
// terminal status publication. It additionally admits an operation with
// FinishedDelete evidence, checking only stored replay bounds because the
// successful delete removed the live inventory entry. Callers must not mutate
// resources through it; it never admits a non-running operation or another
// attempt.
func (v *AssignedCallerVerifier) VerifyAssignedCompletion(ctx context.Context, envelope Envelope, attempt Attempt, work RoutedWork) (*OperationRead, error) {
	return v.verifyHolder(ctx, envelope, attempt, work, true)
}

// VerifyHeldOperation is VerifyAssignedCaller for a request the holder makes
// under its operation rather than about it: a provider request (see
// ProviderRequest). It checks everything VerifyAssignedCaller does but the
// operation's input, which the caller does not resend; the operation's own
// resource and action stand for its work. method and path name the request
// in denials.
func (v *AssignedCallerVerifier) VerifyHeldOperation(ctx context.Context, envelope Envelope, attempt Attempt, method, path string) (*OperationRead, error) {
	work := RoutedWork{Input: Input{Method: method, Path: path}}
	if _, err := verifiedCaller(ctx, v.identity, work); err != nil {
		return nil, err
	}
	read, err := v.check.reader.GetOperation(ctx, envelope.RecordID, envelope.OperationID)
	if err != nil || read == nil || read.Operation == nil {
		// verify maps the read error to its denial.
		return v.holder(ctx, envelope, attempt, work, false, true)
	}
	work.ResourceID, work.Action = read.Operation.Approval.ResourceID, read.Operation.Approval.Action
	return v.holder(ctx, envelope, attempt, work, false, true)
}

func (v *AssignedCallerVerifier) verifyHolder(ctx context.Context, envelope Envelope, attempt Attempt, work RoutedWork, completion bool) (*OperationRead, error) {
	return v.holder(ctx, envelope, attempt, work, completion, false)
}

func (v *AssignedCallerVerifier) holder(ctx context.Context, envelope Envelope, attempt Attempt, work RoutedWork, completion, held bool) (*OperationRead, error) {
	caller, err := verifiedCaller(ctx, v.identity, work)
	if err != nil {
		return nil, err
	}
	check := v.check
	check.completion = completion
	check.held = held
	read, err := check.verify(ctx, envelope, work, caller)
	if err != nil {
		return nil, err
	}
	op := read.Operation
	if (op.FinishedDelete != nil && !completion) || op.Status != OperationRunning || op.Lease == nil || !op.Lease.HeldBy(caller, attempt, v.check.now()) {
		return nil, deny(work, v1.CodeOperationNotAssigned, nil)
	}
	return read, nil
}

type inputCheck struct {
	reader Reader
	// inventory is nil when reader does not expose owned outputs; delete-only
	// records then fail closed as unavailable.
	inventory OwnedOutputGetter
	now       func() time.Time
	self      string
	// held skips the input comparison for VerifyHeldOperation.
	held bool
	// completion admits a holder's FinishedDelete operation under replay
	// scope for status publication only.
	completion bool
}

// newInputCheck leaves self empty for the assigned-caller mode, which compares
// against the verified caller instead; constructors validate self names.
func newInputCheck(reader Reader, now func() time.Time, self string) (inputCheck, error) {
	if reader == nil || now == nil {
		return inputCheck{}, errors.New("execution input verifier requires a reader and clock")
	}
	inventory, _ := reader.(OwnedOutputGetter)
	return inputCheck{reader: reader, inventory: inventory, now: now, self: self}, nil
}

func verifiedCaller(ctx context.Context, identity ComponentIdentity, work RoutedWork) (string, error) {
	caller, verified := identity.VerifiedComponent(ctx)
	if !verified || !ValidComponentName(caller) {
		return "", deny(work, v1.CodeInvalidAuthenticationInfo, nil)
	}
	return caller, nil
}

// Denial reasons shared by UCP and receivers. Each is a closed-set rule name
// that is safe to return to an authenticated caller; pkg/ucp/internal/execution
// defines the rest.
const (
	ReasonInputDiffers        = "input-differs"
	ReasonInputInvalid        = "input-invalid"
	ReasonLegacyInputHash     = "legacy-input-hash"
	ReasonWorkDiffers         = "work-differs" // routed resource or action differs
	ReasonOutsideRecordBounds = "outside-record-bounds"
	ReasonRouteNotInRecord    = "route-not-in-record"
)

func deny(work RoutedWork, code string, cause error) error {
	return denyDetail(work, code, "", nil, cause)
}

// denyDetail is deny with a closed-set reason and the names of mismatched
// input fields.
func denyDetail(work RoutedWork, code, reason string, fields []string, cause error) error {
	err := &authz.DeniedError{Code: code, Action: work.Input.Method, Target: work.Input.Path, Reason: reason, Fields: fields}
	if cause != nil {
		return fmt.Errorf("%w: %w", err, cause)
	}
	return err
}

// verify checks stored state against work. assignedTo is the component the
// mode requires the operation to be assigned to; it is never empty here.
func (c inputCheck) verify(ctx context.Context, envelope Envelope, work RoutedWork, assignedTo string) (*OperationRead, error) {
	if !ValidComponentName(assignedTo) {
		return nil, deny(work, v1.CodeOperationNotAssigned, nil)
	}
	// Hash what was received before any lookup, so malformed input never
	// depends on stored state.
	var received string
	if !c.held {
		var err error
		if received, err = work.Input.Hash(); err != nil {
			return nil, denyDetail(work, v1.CodeOperationInputMismatch, ReasonInputInvalid, nil, err)
		}
	}
	read, err := c.reader.GetOperation(ctx, envelope.RecordID, envelope.OperationID)
	if err != nil {
		if errors.Is(err, ErrRecordNotFound) {
			return nil, deny(work, v1.CodeExecutionRecordNotActive, err)
		}
		if errors.Is(err, &database.ErrNotFound{}) || errors.Is(err, &database.ErrInvalid{}) {
			return nil, deny(work, v1.CodeOperationNotAssigned, err)
		}
		return nil, deny(work, v1.CodeAuthorizationUnavailable, err)
	}
	if read == nil || read.Record == nil || read.Operation == nil {
		return nil, deny(work, v1.CodeAuthorizationUnavailable, nil)
	}
	record, op := read.Record, read.Operation
	if !record.Active(c.now()) {
		return nil, deny(work, v1.CodeExecutionRecordNotActive, nil)
	}
	// A nested record's own status is never sufficient: every ancestor must
	// be active, read after the record.
	if _, err := CheckAncestors(ctx, c.reader, record, c.now()); err != nil {
		return nil, deny(work, AncestorDenialCode(err), err)
	}
	if op.Status == OperationCancelled || op.Approval.AssignedComponent != assignedTo {
		return nil, deny(work, v1.CodeOperationNotAssigned, nil)
	}
	if !ValidInputHash(op.Approval.InputHash) {
		return nil, denyDetail(work, v1.CodeOperationInputMismatch, ReasonLegacyInputHash, nil, nil)
	}
	if !SameID(op.Approval.ResourceID, work.ResourceID) || !SameID(op.Approval.Action, work.Action) {
		return nil, denyDetail(work, v1.CodeGrantScopeExceeded, ReasonWorkDiffers, nil, nil)
	}
	// Receivers admit terminal work and known successful deletes only for
	// completion replay. Holder checks use it only for a finished delete's
	// status publication.
	var scopeErr error
	if (c.self != "" && (op.Status == OperationSucceeded || op.Status == OperationFailed || op.FinishedDelete != nil)) ||
		(c.completion && op.FinishedDelete != nil) {
		scopeErr = CheckReplayScope(record.Approval, op.Approval.Action, op.Approval.ResourceID)
	} else {
		scopeErr = CheckWorkScope(ctx, c.inventory, record.Approval, op.Approval.Action, op.Approval.ResourceID)
	}
	if scopeErr != nil {
		if errors.Is(scopeErr, ErrOutsideBounds) {
			return nil, denyDetail(work, v1.CodeGrantScopeExceeded, ReasonOutsideRecordBounds, nil, scopeErr)
		}
		return nil, deny(work, v1.CodeAuthorizationUnavailable, scopeErr)
	}
	if !ContainsPair(record.Approval.Routes, op.Approval.Action, op.Approval.ResourceID) {
		return nil, denyDetail(work, v1.CodeGrantScopeExceeded, ReasonRouteNotInRecord, nil,
			fmt.Errorf("%w: the operation is not an executable route of its record", ErrOutsideBounds))
	}
	if !c.held && op.Approval.InputHash != received {
		return nil, denyDetail(work, v1.CodeOperationInputMismatch, ReasonInputDiffers, MismatchedInputFields(op, work.Input), nil)
	}
	return read, nil
}
