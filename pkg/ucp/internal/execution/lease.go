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
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const (
	// DefaultLeaseDuration is the lease a worker requests when it has no reason
	// to choose another.
	DefaultLeaseDuration = 5 * time.Minute

	// MaxLeaseDuration bounds every claim and extension. A crashed worker's
	// operation can be reclaimed at most this long plus LeaseReclaimMargin
	// after its last extension.
	MaxLeaseDuration = 15 * time.Minute

	// LeaseReclaimMargin absorbs clock skew between UCP replicas and workers.
	// A holder loses its lease at expiresAt, as judged by the checking service,
	// but UCP lets another attempt claim the operation only once expiresAt plus
	// this margin has passed. A holder whose clock runs up to this much behind
	// therefore stops before a new attempt can start.
	LeaseReclaimMargin = 30 * time.Second

	// cancelAttempts bounds how often the record-end cascade retries an
	// operation that a holder is concurrently writing.
	cancelAttempts = 3
)

var (
	// ErrNotAssigned means the component is not the operation's assigned component.
	ErrNotAssigned = errors.New("execution operation is not assigned to this component")
	// ErrInputMismatch means the presented work does not match the bound work.
	ErrInputMismatch = errors.New("execution operation input does not match its approval")
	// ErrQueueWaitExceeded means a queued operation waited past its approval's limit.
	ErrQueueWaitExceeded = errors.New("execution operation exceeded its queue-wait limit")
	// ErrOperationCancelled means the operation was cancelled and must not run.
	ErrOperationCancelled = errors.New("execution operation is cancelled")
	// ErrOperationFinal means the operation already reached an irreversible state.
	ErrOperationFinal = errors.New("execution operation is final")
	// ErrLeaseHeld means another attempt holds the lease; the caller must stop
	// without running.
	ErrLeaseHeld = errors.New("execution operation lease is held by another attempt")
	// ErrNotLeaseHolder means the attempt is not the operation's current holder.
	ErrNotLeaseHolder = errors.New("execution operation lease is not held by this attempt")
	// ErrLeaseExpired means the holder's lease expired and cannot be extended.
	ErrLeaseExpired = errors.New("execution operation lease has expired")
	// ErrOperationChanged means a concurrent write, such as a competing claim
	// or a cancellation, changed the operation after this request read it.
	// The caller may retry to learn the current state.
	ErrOperationChanged = errors.New("execution operation changed concurrently")
)

// ClaimOutcome tells a worker what to do after ClaimOperation succeeds.
type ClaimOutcome string

const (
	// ClaimAcquired means the worker acquired a lease. It must still check
	// expiry on receipt and before each step.
	ClaimAcquired ClaimOutcome = "acquired"
	// ClaimCompleted means the operation already succeeded or failed. The
	// worker must return the stored result without running the work again.
	ClaimCompleted ClaimOutcome = "completed"
)

// Claim is the result of ClaimOperation. Operation is the proof-free stored
// state and ETag is its storage ETag. Attempt must be transported separately
// to the winning caller, never recovered from an operation read.
type Claim struct {
	Outcome   ClaimOutcome
	Operation *model.Operation
	ETag      string
	attempt   model.Attempt
}

// Attempt returns the attempt the worker must present to later hops and to
// ExtendLease, ReleaseLease and CompleteOperation. It is empty for a
// ClaimCompleted outcome.
func (c Claim) Attempt() model.Attempt {
	if c.Outcome != ClaimAcquired || c.Operation == nil || c.Operation.Lease == nil {
		return model.Attempt{}
	}
	return c.attempt
}

// ClaimOperation is a conditional write by the operation's assigned component.
// It follows the design's claim table:
//   - an inactive record, a nested record with an inactive or missing
//     ancestor, misdirected or altered work, a cancelled operation, or a
//     queued operation past its queue-wait limit is rejected;
//   - a succeeded or failed operation returns ClaimCompleted and its stored
//     result without a write, so duplicate delivery never reruns the work.
//     Delete-only replay checks stored bounds, not live inventory, which a
//     successful delete has removed.
//     The record is checked first, so a duplicate after the record ends
//     fails closed with ErrNotActive instead;
//   - a running operation whose lease has not passed expiresAt plus
//     LeaseReclaimMargin returns ErrLeaseHeld;
//   - a queued or reclaimable running operation with FinishedDelete evidence
//     is conditionally marked succeeded and returns ClaimCompleted, without
//     a new attempt or a live inventory check;
//   - otherwise the operation becomes running under a new attempt ID and the
//     next generation. The lease never outlives the record.
//
// Concurrent claims race on the operation's ETag and exactly one wins; losers
// get ErrOperationChanged or, if they read after the winner, ErrLeaseHeld.
// The queue-wait limit runs from the operation's creation and never resets. It
// applies to every executable claim of a queued operation, including the worker's claim
// after a frontend releases its lease; reclaiming a crashed running attempt is
// bounded by the record's expiry instead.
// A lease expired during persistence returns ErrLeaseExpired without a proof;
// callers must also discard responses that expired in transit.
func (s *Store) ClaimOperation(ctx context.Context, envelope model.Envelope, component string, work model.RoutedWork, lease time.Duration) (*Claim, error) {
	if err := validateHolderRequest(component, &lease); err != nil {
		return nil, err
	}
	received, err := work.Input.Hash()
	if err != nil {
		return nil, &inputMismatchError{reason: ReasonInputInvalid, cause: err}
	}
	read, err := s.GetOperation(ctx, envelope.RecordID, envelope.OperationID)
	if err != nil {
		return nil, err
	}
	now := s.now().UTC()
	record, op := read.Record, read.Operation
	if err := s.checkHolderAuthority(ctx, record, op, component); err != nil {
		return nil, err
	}
	if !model.ContainsPair(record.Approval.Bounds, op.Approval.Action, op.Approval.ResourceID) ||
		!model.ContainsPair(record.Approval.Routes, op.Approval.Action, op.Approval.ResourceID) {
		return nil, &inputMismatchError{reason: ReasonRouteNotInRecord}
	}
	if !model.SameID(op.Approval.ResourceID, work.ResourceID) || !model.SameID(op.Approval.Action, work.Action) ||
		op.Approval.InputHash != received {
		return nil, &inputMismatchError{reason: ReasonInputDiffers, fields: mismatchedWork(op, work)}
	}
	switch op.Status {
	case model.OperationCancelled:
		return nil, ErrOperationCancelled
	case model.OperationSucceeded, model.OperationFailed:
		if err := model.CheckReplayScope(record.Approval, op.Approval.Action, op.Approval.ResourceID); err != nil {
			return nil, err
		}
		return &Claim{Outcome: ClaimCompleted, Operation: op, ETag: read.ETag}, nil
	}
	// Known success permits only completion replay, not executable work.
	var scopeErr error
	if op.FinishedDelete != nil {
		scopeErr = model.CheckReplayScope(record.Approval, op.Approval.Action, op.Approval.ResourceID)
	} else {
		scopeErr = model.CheckWorkScope(ctx, s.InventoryReader, record.Approval, op.Approval.Action, op.Approval.ResourceID)
	}
	if scopeErr != nil {
		return nil, scopeErr
	}
	generation := uint64(1)
	switch op.Status {
	case model.OperationRunning:
		if now.Before(op.Lease.ExpiresAt.Add(LeaseReclaimMargin)) {
			return nil, ErrLeaseHeld
		}
		generation = op.Lease.Generation + 1
	case model.OperationQueued:
		if limit := record.Approval.QueueWaitLimit; op.FinishedDelete == nil && limit != nil && !now.Before(op.CreatedAt.Add(*limit)) {
			return nil, ErrQueueWaitExceeded
		}
		if op.Lease != nil {
			generation = op.Lease.Generation + 1
		}
	default:
		return nil, invalid("unknown execution operation status")
	}
	if op.FinishedDelete != nil {
		op.Status = model.OperationSucceeded
		etag, err := s.saveHeld(ctx, read)
		if err != nil {
			return nil, err
		}
		return &Claim{Outcome: ClaimCompleted, Operation: op, ETag: etag}, nil
	}
	proof := make([]byte, 32)
	if _, err := rand.Read(proof); err != nil {
		return nil, fmt.Errorf("generate execution lease proof: %w", err)
	}
	attempt := model.Attempt{ID: uuid.NewString(), Generation: generation, Proof: base64.RawURLEncoding.EncodeToString(proof)}
	op.Status = model.OperationRunning
	op.Lease = &model.Lease{
		Holder:      component,
		AttemptID:   attempt.ID,
		Generation:  generation,
		ExpiresAt:   leaseExpiry(now, lease, record),
		ProofDigest: attempt.ProofDigest(),
	}
	etag, err := s.saveHeld(ctx, read)
	if err != nil {
		return nil, err
	}
	if !s.now().Before(op.Lease.ExpiresAt) {
		return nil, ErrLeaseExpired
	}
	return &Claim{Outcome: ClaimAcquired, Operation: op, ETag: etag, attempt: attempt}, nil
}

// ExtendLease moves the holder's lease expiry to now plus lease, capped at the
// record's expiry. It never shortens the lease, never changes the record's
// approval or expiry, and rejects final operations or leases expired at its
// read. An extension admitted before expiry may commit after it, restoring the
// same attempt's validity. Its conditional write cannot displace a new claim.
func (s *Store) ExtendLease(ctx context.Context, envelope model.Envelope, component string, attempt model.Attempt, lease time.Duration) (*model.Lease, error) {
	return retryChanged(func() (*model.Lease, error) { return s.extendLease(ctx, envelope, component, attempt, lease) })
}

func (s *Store) extendLease(ctx context.Context, envelope model.Envelope, component string, attempt model.Attempt, lease time.Duration) (*model.Lease, error) {
	if err := validateHolderRequest(component, &lease); err != nil {
		return nil, err
	}
	read, err := s.GetOperation(ctx, envelope.RecordID, envelope.OperationID)
	if err != nil {
		return nil, err
	}
	now := s.now().UTC()
	op := read.Operation
	if err := s.checkHolderAuthority(ctx, read.Record, op, component); err != nil {
		return nil, err
	}
	if err := checkHolder(op, component, attempt); err != nil {
		return nil, err
	}
	if !now.Before(op.Lease.ExpiresAt) {
		return nil, ErrLeaseExpired
	}
	if expiry := leaseExpiry(now, lease, read.Record); expiry.After(op.Lease.ExpiresAt) {
		op.Lease.ExpiresAt = expiry
	}
	if _, err := s.saveHeld(ctx, read); err != nil {
		return nil, err
	}
	return op.Lease, nil
}

// ReleaseLease ends the holder's lease now and returns the operation to queued,
// keeping the released lease so the next claim takes the next generation. The
// released attempt fails every holder check at once, since only a running
// operation's lease is held, and the next claim needs no reclaim margin. This
// is how a resource provider frontend hands work to its worker. Release does
// not require an active record. Repeating a release is a no-op only until the
// next claim; after hand-off, the old attempt returns ErrNotLeaseHolder without
// changing the new holder. Releasing an expired lease is also a no-op: the
// operation stays running and is reclaimed after LeaseReclaimMargin.
func (s *Store) ReleaseLease(ctx context.Context, envelope model.Envelope, component string, attempt model.Attempt) error {
	_, err := retryChanged(func() (struct{}, error) { return struct{}{}, s.releaseLease(ctx, envelope, component, attempt) })
	return err
}

func (s *Store) releaseLease(ctx context.Context, envelope model.Envelope, component string, attempt model.Attempt) error {
	if err := validateHolderRequest(component, nil); err != nil {
		return err
	}
	read, err := s.GetOperation(ctx, envelope.RecordID, envelope.OperationID)
	if err != nil {
		return err
	}
	op := read.Operation
	if op.Final() {
		return ErrOperationFinal
	}
	if op.Approval.AssignedComponent != component {
		return ErrNotAssigned
	}
	if op.Status == model.OperationQueued && op.Lease != nil && op.Lease.Matches(component, attempt) {
		return nil
	}
	if err := checkHolder(op, component, attempt); err != nil {
		return err
	}
	now := s.now().UTC()
	if !now.Before(op.Lease.ExpiresAt) {
		return nil
	}
	op.Status = model.OperationQueued
	op.Lease.ExpiresAt = now
	_, err = s.saveHeld(ctx, read)
	return err
}

// CompleteOperation lets the current holder move a running operation to
// succeeded, failed or cancelled with an optional JSON result. The holder's
// lease must be unexpired and the record active when UCP reads them; after a revocation the
// EndRecord cascade cancels the operation instead. Final states are irreversible.
// Completing the operation of a direct record also closes the record.
func (s *Store) CompleteOperation(ctx context.Context, envelope model.Envelope, component string, attempt model.Attempt, status model.OperationStatus, result json.RawMessage) (*model.Operation, error) {
	return retryChanged(func() (*model.Operation, error) {
		return s.completeOperation(ctx, envelope, component, attempt, status, result)
	})
}

func (s *Store) completeOperation(ctx context.Context, envelope model.Envelope, component string, attempt model.Attempt, status model.OperationStatus, result json.RawMessage) (*model.Operation, error) {
	if err := validateHolderRequest(component, nil); err != nil {
		return nil, err
	}
	if status != model.OperationSucceeded && status != model.OperationFailed && status != model.OperationCancelled {
		return nil, invalid("operation completion requires a final status")
	}
	if result != nil && (!utf8.Valid(result) || !json.Valid(result)) {
		return nil, invalid("operation results must be valid UTF-8 JSON")
	}
	read, err := s.GetOperation(ctx, envelope.RecordID, envelope.OperationID)
	if err != nil {
		return nil, err
	}
	now := s.now().UTC()
	op := read.Operation
	if err := s.checkHolderAuthority(ctx, read.Record, op, component); err != nil {
		return nil, s.relinquishRefused(ctx, read, component, attempt, now, err)
	}
	if err := checkHolder(op, component, attempt); err != nil {
		return nil, err
	}
	if !op.Lease.HeldBy(component, attempt, now) {
		return nil, ErrNotLeaseHolder
	}
	op.Status, op.Result = status, result
	if _, err := s.saveHeld(ctx, read); err != nil {
		return nil, err
	}
	// A direct record approves only this operation, so its completion ends
	// the record. The completion stands if the record cannot be closed now;
	// the record then expires.
	if read.Record.Approval.Direct {
		if err := s.closeDirect(ctx, read.Record.ID); err != nil {
			ucplog.FromContextOrDiscard(ctx).Error(err, "Failed to close a completed direct write's record", "recordId", read.Record.ID)
		}
	}
	return op, nil
}

// relinquishRefused ends the lease of a holder whose completion is refused
// because its record (or an ancestor) already ended, as when source deletion
// revokes it while the holder finishes. Only the proven current
// holder can do this, and asking to complete shows it has stopped acting, so
// source deletion need not wait for the lease to expire; it still waits
// LeaseReclaimMargin for writes already in flight. The operation's status is
// unchanged. The refusal is returned unless the write loses to a concurrent
// one, which retryChanged retries from a fresh read.
func (s *Store) relinquishRefused(ctx context.Context, read *model.OperationRead, component string, attempt model.Attempt, now time.Time, refusal error) error {
	op := read.Operation
	if !errors.Is(refusal, ErrNotActive) {
		return refusal
	}
	if op.Approval.AssignedComponent != component || op.Lease == nil || !op.Lease.HeldBy(component, attempt, now) {
		return refusal
	}
	if op.Status != model.OperationRunning && op.Status != model.OperationCancelled {
		return refusal
	}
	op.Lease.ExpiresAt = now
	if _, err := s.saveHeld(ctx, read); err != nil {
		return err
	}
	return refusal
}

// CancelOpenOperations cancels every queued or running operation of a record
// that is no longer effectively active (it or an ancestor ended), so the next claim, extension or completion sees a
// final state. Succeeded and failed operations keep their results. Each
// cancellation is a conditional write retried if a holder wrote concurrently;
// a holder write admitted before the record ended may finish, and the record
// read in every later step already denies it. The pass is idempotent, so a
// failure can be retried. Malformed inventory rows are reported without blocking
// unrelated cancellations. Backends supporting pagination bound each page.
func (s *Store) CancelOpenOperations(ctx context.Context, recordID string) error {
	r, _, err := s.GetRecord(ctx, recordID)
	if err != nil {
		return err
	}
	_, err = s.checkEffective(ctx, r)
	switch {
	case err == nil:
		return invalid("an active execution record's operations are not cancelled")
	case !errors.Is(err, ErrNotActive) && !errors.Is(err, &database.ErrInvalid{}):
		return err
	}
	return s.each(ctx, model.OperationType, func(obj database.Object) error {
		var ref struct {
			ID       string `json:"operationId"`
			RecordID string `json:"recordId"`
		}
		if err := obj.As(&ref); err != nil {
			return &cleanupRowError{err: fmt.Errorf("decode execution operation: %w", err)}
		}
		if ref.RecordID != recordID {
			return nil
		}
		key, err := model.OperationKey(ref.ID)
		if err != nil || key != obj.ID {
			return &cleanupRowError{err: invalid("invalid cancellation operation identity")}
		}
		if err := s.cancelOperation(ctx, recordID, ref.ID); err != nil {
			if errors.Is(err, &database.ErrInvalid{}) {
				return &cleanupRowError{err: err}
			}
			return err
		}
		return nil
	})
}

// finishCallbackOperation records the downstream outcome of a callback or
// status read for an operation UCP created. A final status ends a never-claimed
// queued operation, so a retry of the same route is admitted; a nil status records
// statusPaths, the provider's status paths for asynchronous completion, and
// leaves the operation open. A final operation keeps its status and result,
// but may still record status paths from a late response. Once a receiver
// claims the operation, only its holder may end it, including after releasing
// its lease to hand work to a worker; HTTP outcomes may still record its status paths.
func (s *Store) finishCallbackOperation(ctx context.Context, recordID, operationID string, status model.OperationStatus, statusPaths []string) error {
	for range cancelAttempts {
		read, err := s.GetOperation(ctx, recordID, operationID)
		if err != nil {
			return err
		}
		if read.Operation.Final() && len(statusPaths) == 0 {
			return s.endFailedNested(ctx, read.Operation)
		}
		if status != "" && read.Operation.Status == model.OperationQueued && read.Operation.Lease == nil {
			read.Operation.Status = status
		}
		if len(statusPaths) > 0 {
			if err := s.indexStatusPaths(ctx, recordID, read.Operation, statusPaths); err != nil {
				return err
			}
			read.Operation.StatusPaths = statusPaths
		}
		_, err = s.saveOperation(ctx, read)
		if err == nil {
			return s.endFailedNested(ctx, read.Operation)
		}
		if !errors.Is(err, &database.ErrConcurrency{}) {
			return err
		}
	}
	return fmt.Errorf("finish execution operation %s: %w", operationID, &database.ErrConcurrency{})
}

// callbackStatusType indexes callback operations by recorded status path.
const callbackStatusType = "UCP.Internal/executionCallbackStatuses"

var callbackStatusNamespace = uuid.MustParse("6f2d8b14-a3c9-4e57-8d01-c4b7e2a95f36")

// callbackStatus names the callback operation of RecordID that recorded Path.
type callbackStatus struct {
	RecordID    string `json:"recordId"`
	Path        string `json:"path"`
	OperationID string `json:"operationId"`
}

// key returns the storage key of c's record and path, which excludes the
// operation. Paths compare case-insensitively.
func (c callbackStatus) key() (string, error) {
	name, err := json.Marshal([]string{c.RecordID, strings.ToLower(c.Path)})
	if err != nil {
		return "", err
	}
	return model.RootScope + "/providers/" + callbackStatusType + "/" + uuid.NewSHA1(callbackStatusNamespace, name).String(), nil
}

// indexStatusPaths points each of paths at recordID's operation op, unless
// the path already names another of the record's operations that takes
// precedence; see statusPathPrecedes. A late response to an older operation
// therefore never redirects polls away from newer work.
func (s *Store) indexStatusPaths(ctx context.Context, recordID string, op *model.Operation, paths []string) error {
	for _, path := range paths {
		if err := s.indexStatusPath(ctx, recordID, op, path); err != nil {
			return fmt.Errorf("index callback status path: %w", err)
		}
	}
	return nil
}

func (s *Store) indexStatusPath(ctx context.Context, recordID string, op *model.Operation, path string) error {
	c := callbackStatus{RecordID: recordID, Path: path, OperationID: op.ID}
	key, err := c.key()
	if err != nil {
		return err
	}
	for range cancelAttempts {
		option := database.WithCreateOnly()
		obj, err := s.db.Get(ctx, key)
		switch {
		case errors.Is(err, &database.ErrNotFound{}):
		case err != nil:
			return err
		default:
			var current callbackStatus
			if err := obj.As(&current); err != nil {
				return err
			}
			if current.OperationID == op.ID {
				return nil
			}
			if current.RecordID == recordID {
				read, err := s.GetOperation(ctx, recordID, current.OperationID)
				if err != nil && !errors.Is(err, &database.ErrNotFound{}) {
					return err
				}
				if err == nil && statusPathPrecedes(read.Operation, op) {
					return nil
				}
			}
			option = database.WithETag(obj.ETag)
		}
		_, err = s.save(ctx, key, &c, option)
		if err == nil || !retryable(err) {
			return err
		}
	}
	return &database.ErrConcurrency{}
}

// statusPathPrecedes reports whether current keeps a status path that next
// also reports: an open operation precedes a final one, and otherwise the
// later-created operation, or the greater ID at one instant, does.
func statusPathPrecedes(current, next *model.Operation) bool {
	if current.Final() != next.Final() {
		return !current.Final()
	}
	if !current.CreatedAt.Equal(next.CreatedAt) {
		return current.CreatedAt.After(next.CreatedAt)
	}
	return current.ID > next.ID
}

// statusOperation returns the non-root operation of recordID whose recorded
// status paths include path, or nil when there is none. The path index is
// written before the operation, so an index entry is trusted only when the
// operation it names recorded the path.
func (s *Store) statusOperation(ctx context.Context, recordID, path string) (*model.Operation, error) {
	key, err := callbackStatus{RecordID: recordID, Path: path}.key()
	if err != nil {
		return nil, err
	}
	obj, err := s.db.Get(ctx, key)
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read callback status path: %w", err)
	}
	var c callbackStatus
	if err := obj.As(&c); err != nil {
		return nil, fmt.Errorf("decode callback status path: %w", err)
	}
	if c.RecordID != recordID || !model.SameID(c.Path, path) {
		return nil, invalid("invalid persisted callback status path")
	}
	read, err := s.GetOperation(ctx, recordID, c.OperationID)
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	op := read.Operation
	if op.RecordID != recordID || op.ParentOperationID == "" ||
		!slices.ContainsFunc(op.StatusPaths, func(p string) bool { return model.SameID(p, path) }) {
		return nil, nil
	}
	return op, nil
}

func (s *Store) cancelOperation(ctx context.Context, recordID, operationID string) error {
	for range cancelAttempts {
		read, err := s.GetOperation(ctx, recordID, operationID)
		if errors.Is(err, &database.ErrInvalid{}) {
			if legacy, lerr := s.originless(ctx, recordID, operationID); lerr != nil || legacy {
				return lerr
			}
		}
		if err != nil {
			return err
		}
		if read.Operation.Final() {
			return nil
		}
		read.Operation.Status = model.OperationCancelled
		_, err = s.saveOperation(ctx, read)
		if !errors.Is(err, &database.ErrConcurrency{}) {
			return err
		}
	}
	return fmt.Errorf("cancel execution operation %s: %w", operationID, &database.ErrConcurrency{})
}

// originless reports whether the stored operation is one the base store wrote
// under recordID before operations carried an origin. Readers reject such an
// operation, so it can never be claimed or written by a holder; cancellation
// leaves it unchanged and retention deletes it with its record.
func (s *Store) originless(ctx context.Context, recordID, operationID string) (bool, error) {
	key, err := model.OperationKey(operationID)
	if err != nil {
		return false, err
	}
	obj, err := s.db.Get(ctx, key)
	if err != nil {
		return false, err
	}
	var doc map[string]any
	if err := obj.As(&doc); err != nil {
		return false, nil
	}
	id, _ := doc["operationId"].(string)
	record, _ := doc["recordId"].(string)
	_, hasOrigin := doc["origin"]
	return id == operationID && record == recordID && !hasOrigin, nil
}

// checkHolderAuthority applies the checks every holder write shares: an active
// record whose ancestors are all active, and the assigned component. Callers
// check operation state.
func (s *Store) checkHolderAuthority(ctx context.Context, record *model.Record, op *model.Operation, component string) error {
	if _, err := s.checkEffective(ctx, record); err != nil {
		return err
	}
	if op.Approval.AssignedComponent != component {
		return ErrNotAssigned
	}
	return nil
}

// checkHolder requires a running operation whose lease records attempt for
// component. It does not check expiry.
func checkHolder(op *model.Operation, component string, attempt model.Attempt) error {
	if op.Final() {
		return ErrOperationFinal
	}
	if op.Status != model.OperationRunning || op.Lease == nil || !op.Lease.Matches(component, attempt) {
		return ErrNotLeaseHolder
	}
	return nil
}

func validateHolderRequest(component string, lease *time.Duration) error {
	if !model.ValidComponentName(component) {
		return invalid("execution lease requires a canonical component name")
	}
	if lease != nil && (*lease <= 0 || *lease > MaxLeaseDuration) {
		return invalid(fmt.Sprintf("execution lease duration must be positive and at most %s", MaxLeaseDuration))
	}
	return nil
}

func leaseExpiry(now time.Time, lease time.Duration, record *model.Record) time.Time {
	expiry := now.Add(lease)
	if record.ExpiresAt.Before(expiry) {
		return record.ExpiresAt
	}
	return expiry
}

// saveHeld is a holder's conditional operation write. Losing the condition
// is ErrOperationChanged, wrapping the database.ErrConcurrency.
func (s *Store) saveHeld(ctx context.Context, read *model.OperationRead) (string, error) {
	newETag, err := s.saveOperation(ctx, read)
	if errors.Is(err, &database.ErrConcurrency{}) {
		return "", fmt.Errorf("%w: %w", ErrOperationChanged, err)
	}
	return newETag, err
}

// retryChanged runs a holder's write again, from a fresh read, while it loses
// its conditional save. UCP writes a held operation too, for example to record
// the status paths or output evidence of the provider's response, and the
// holder does not retry a completion that loses to one of those writes. Each
// run repeats every check, so after a competing claim or a cancellation the
// retry fails as a first read of that state would; only repeated losses
// return ErrOperationChanged. A claim is not retried: losing one is how
// concurrent claims race, and the queue redelivers it.
func retryChanged[T any](run func() (T, error)) (T, error) {
	var (
		v   T
		err error
	)
	for range cancelAttempts {
		if v, err = run(); !errors.Is(err, ErrOperationChanged) {
			return v, err
		}
	}
	return v, err
}

// saveOperation conditionally writes read.Operation back over the version read.
// It rejects any write whose origin differs from the one UCP derived at
// creation, which equals OriginFor of the immutable record approval.
func (s *Store) saveOperation(ctx context.Context, read *model.OperationRead) (string, error) {
	op, etag := read.Operation, read.ETag
	if etag == "" {
		return "", invalid("execution mutation requires an ETag")
	}
	if !op.Origin.Equal(model.OriginFor(read.Record.Approval)) {
		return "", errOriginMismatch
	}
	key, err := model.OperationKey(op.ID)
	if err != nil {
		return "", err
	}
	return s.save(ctx, key, op, database.WithETag(etag))
}
