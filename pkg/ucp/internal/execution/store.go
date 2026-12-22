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

// Package execution owns UCP's approval mutation API. Its internal import boundary
// excludes non-UCP components; backend write isolation is a separate requirement.
package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"k8s.io/apimachinery/pkg/util/validation"
)

// DefaultLifetime and Retention implement the design's initial fixed durations.
const (
	DefaultLifetime = 24 * time.Hour
	Retention       = 7 * 24 * time.Hour
)

// Generic JSON adapters preserve every integer only through 2^53.
const maxQueueWaitLimit time.Duration = 1 << 53

// ErrNotActive means the owning approval cannot permit new work.
var ErrNotActive = errors.New("execution record is not active")

// OperationCommittedError identifies a persisted operation whose approval
// revalidation failed. The reference is for recovery, not permission to execute.
type OperationCommittedError struct {
	OperationID string
	ETag        string
	Err         error
}

func (e *OperationCommittedError) Error() string {
	return fmt.Sprintf("operation %s persisted but approval revalidation failed: %v", e.OperationID, e.Err)
}

func (e *OperationCommittedError) Unwrap() error { return e.Err }

// CommittedOperation returns the ID and version to revalidate through the reader.
func (e *OperationCommittedError) CommittedOperation() (string, string) {
	return e.OperationID, e.ETag
}

// Store exposes conditional UCP mutations, never a general approval replacement.
// It has no production fallback and starts no scheduler or enforcement consumer.
type Store struct {
	model.Reader
	model.InventoryReader
	db  database.Client
	now func() time.Time

	// confirmation is the operator's confirmation that the non-enforce UCP
	// with this token has stopped. Empty never ends a latch.
	confirmation string
}

// NewStore uses the host's configured backend and clock.
func NewStore(db database.Client, now func() time.Time) *Store {
	return &Store{Reader: model.NewReader(db), InventoryReader: model.NewInventoryReader(db), db: db, now: now}
}

// WithNonEnforceConfirmation sets the token ActivateEnforce passes to the
// mode fence and returns s.
func (s *Store) WithNonEnforceConfirmation(token string) *Store {
	s.confirmation = token
	return s
}

// CreateRecord stores an already-authorized approval under a new ID. The caller
// must resolve identity, immutable references and scope first. It creates root
// records only; nested records go through CreateNestedRecord and
// source-bound records through CreateSourceRecord.
func (s *Store) CreateRecord(ctx context.Context, approval model.Approval, expiresAt time.Time) (*model.Record, string, error) {
	if approval.ParentRecordID != "" {
		return nil, "", invalid("nested execution records require CreateNestedRecord")
	}
	if approval.Provenance != nil || approval.DeleteOnly {
		return nil, "", invalid("source-bound execution records require CreateSourceRecord")
	}
	return s.createRoot(ctx, approval, 0, expiresAt)
}

// createRoot validates and stores a root record under a new ID, stamped with
// generation. Only policy-bound records carry a generation, and they must.
func (s *Store) createRoot(ctx context.Context, approval model.Approval, generation uint64, expiresAt time.Time) (*model.Record, string, error) {
	if err := validateApproval(approval); err != nil {
		return nil, "", err
	}
	if model.PolicyBound(approval) != (generation != 0) || generation > model.MaxPolicyGeneration {
		return nil, "", invalid("execution policy generation does not match the record")
	}
	now := s.now().UTC()
	if expiresAt.IsZero() {
		expiresAt = now.Add(DefaultLifetime)
	}
	if !expiresAt.After(now) {
		return nil, "", invalid("execution expiry must be in the future")
	}
	r := &model.Record{ID: uuid.NewString(), Approval: approval, CreatedAt: now, ExpiresAt: expiresAt.UTC(), Status: model.RecordActive,
		PolicyGeneration: generation}
	key, err := model.RecordKey(r.ID)
	if err != nil {
		return nil, "", err
	}
	etag, err := s.save(ctx, key, r, database.WithCreateOnly())
	if err != nil {
		return nil, "", err
	}
	return r, etag, nil
}

// EndRecord makes a record irreversibly closed, revoked, or expired. Expiry is
// effective at expiresAt even if UCP only materializes it later. It then ends
// every active nested descendant with its nearest ended ancestor's status and cancels the open
// operations of the record and its descendants (CascadeEnd). If that cascade
// fails, the record is still ended, so the returned record ETag comes with an
// error and the cascade can be retried with CascadeEnd; Cleanup also completes
// it. Every later step reads the record and its ancestors and is denied either
// way.
func (s *Store) EndRecord(ctx context.Context, id, etag string, status model.RecordStatus) (string, error) {
	r, current, err := s.GetRecord(ctx, id)
	if err != nil {
		return "", err
	}
	if err := matchETag(etag, current); err != nil {
		return "", err
	}
	if r.Status != model.RecordActive {
		return "", ErrNotActive
	}
	if status != model.RecordClosed && status != model.RecordRevoked && status != model.RecordExpired {
		return "", invalid("invalid execution record transition")
	}
	now := s.now().UTC()
	if status == model.RecordExpired && now.Before(r.ExpiresAt) {
		return "", invalid("execution record has not expired")
	}
	newETag, err := s.writeEnd(ctx, r, etag, status, now)
	if err != nil {
		return "", err
	}
	if err := s.cascade(ctx, id, r.Status); err != nil {
		return newETag, fmt.Errorf("execution record ended but its cascade failed: %w", err)
	}
	return newETag, nil
}

// writeEnd saves r as ended with status at now, or expired at its expiry when
// now is past it, and returns the new ETag.
func (s *Store) writeEnd(ctx context.Context, r *model.Record, etag string, status model.RecordStatus, now time.Time) (string, error) {
	if !now.Before(r.ExpiresAt) {
		status, now = model.RecordExpired, r.ExpiresAt
	}
	r.Status, r.EndedAt = status, &now
	key, err := model.RecordKey(r.ID)
	if err != nil {
		return "", err
	}
	return s.save(ctx, key, r, database.WithETag(etag))
}

// CreateOperation stores UCP-assigned work bound with model.BindInput from the
// routed request; send only op.Envelope() with the work. UCP assigns a new,
// immutable AsyncOperationID that callers cannot supply. etag identifies the owning record,
// while the returned ETag belongs to the new operation. Post-create validation
// can fail after persistence; a detected record end triggers conditional
// cancellation, and a committed reference is returned for recovery.
func (s *Store) CreateOperation(ctx context.Context, recordID, etag string, approval model.OperationApproval) (*model.Operation, string, error) {
	return s.createOperation(ctx, recordID, etag, approval, nil, "")
}

// CreateBoundOperation is CreateOperation that also stores fields, the
// diagnostic field digests of the bound input (see model.Input.FieldDigests).
func (s *Store) CreateBoundOperation(ctx context.Context, recordID, etag string, approval model.OperationApproval, fields model.InputFieldDigests) (*model.Operation, string, error) {
	return s.createOperation(ctx, recordID, etag, approval, fields, "")
}

// createOperation also records parentOperationID, the lineage of provider child
// work. ProviderAuthority verifies the parent's holder before calling it.
func (s *Store) createOperation(ctx context.Context, recordID, etag string, approval model.OperationApproval, fields model.InputFieldDigests, parentOperationID string) (*model.Operation, string, error) {
	op, etag, err := s.insertOperation(ctx, recordID, etag, uuid.NewString(), approval, fields, parentOperationID, "", "")
	if err != nil {
		return nil, "", err
	}
	return op, etag, nil
}

// callbackOperationNamespace scopes callback operation IDs.
var callbackOperationNamespace = uuid.MustParse("b5e0c2a7-8d41-4f3e-9c26-71a4d8e5f093")

// maxCallbackOperations bounds the callback operations one record makes for
// one route.
const maxCallbackOperations = 1024

// callbackOperationID derives the ID of recordID's nth callback operation
// for binding's route.
func callbackOperationID(recordID string, binding model.OperationApproval, n int) string {
	name := fmt.Sprintf("%s\x00%s\x00%s\x00%d", recordID, binding.ResourceID, binding.Action, n)
	return uuid.NewSHA1(callbackOperationNamespace, []byte(name)).String()
}

// nextCallbackOperation returns the first sequence number whose callback
// operation for binding's route does not exist. A callback's step is its
// route and digest, the approved body digest it matched. It returns
// ErrCallbackInProgress when an operation on the route is open, and
// ErrCallbackReplayed when the step already succeeded or the route has later
// work, so a redelivered body is never forwarded again and an older body
// cannot overwrite newer work. A step whose last attempt failed or was
// cancelled may retry while it is the route's latest work. Operations of an
// active record are never deleted, so the sequence has no gaps.
func (s *Store) nextCallbackOperation(ctx context.Context, recordID string, binding model.OperationApproval, digest string) (int, error) {
	seen, latest := false, false
	for n := 0; n < maxCallbackOperations; n++ {
		read, err := s.GetOperation(ctx, recordID, callbackOperationID(recordID, binding, n))
		switch {
		case errors.Is(err, &database.ErrNotFound{}):
			if seen && !latest {
				return 0, ErrCallbackReplayed
			}
			return n, nil
		case err != nil:
			return 0, err
		case !read.Operation.Final():
			return 0, ErrCallbackInProgress
		}
		// Complete an interrupted end of a failed nested deployment.
		if err := s.endFailedNested(ctx, read.Operation); err != nil {
			return 0, err
		}
		latest = read.Operation.BodyDigest == digest
		if latest && read.Operation.Status == model.OperationSucceeded {
			return 0, ErrCallbackReplayed
		}
		seen = seen || latest
	}
	return 0, fmt.Errorf("execution record %s has %d callback operations for one route", recordID, maxCallbackOperations)
}

// reserveCallbackOperation creates recordID's next callback operation for
// binding's route and step digest under parentOperationID, linked to
// nestedRecordID when it issued a nested record. Callbacks for one route
// contend for one create-only key: the first creates the operation and the
// others find it open and get ErrCallbackInProgress. Once it is final, the
// next callback is checked against the route's history again.
func (s *Store) reserveCallbackOperation(ctx context.Context, recordID, etag string, binding model.OperationApproval, fields model.InputFieldDigests, digest, parentOperationID, nestedRecordID string) (*model.Operation, error) {
	for {
		n, err := s.nextCallbackOperation(ctx, recordID, binding, digest)
		if err != nil {
			return nil, err
		}
		id := callbackOperationID(recordID, binding, n)
		op, _, err := s.insertOperation(ctx, recordID, etag, id, binding, fields, parentOperationID, nestedRecordID, digest)
		if err == nil {
			return op, nil
		}
		if op != nil {
			// A save can commit even when its acknowledgement is lost.
			// Release only this invocation's unsent reservation.
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), compensationTimeout)
			owned, cerr := s.cancelUnsentCallback(cleanup, op)
			cancel()
			if cerr != nil {
				return nil, errors.Join(err, cerr)
			}
			if owned {
				return nil, err
			}
		}
		if !errors.Is(err, &database.ErrConcurrency{}) {
			return nil, err
		}
		// Another callback created the operation first, or the record changed.
		read, rerr := s.GetOperation(ctx, recordID, id)
		if rerr != nil {
			return nil, err
		}
		if !read.Operation.Final() {
			return nil, ErrCallbackInProgress
		}
	}
}

// cancelUnsentCallback releases only the reservation this invocation created.
// The immutable async ID distinguishes it from a competing create at the same
// route key; each conditional write rechecks that identity after a race.
func (s *Store) cancelUnsentCallback(ctx context.Context, candidate *model.Operation) (bool, error) {
	for range cancelAttempts {
		read, err := s.GetOperation(ctx, candidate.RecordID, candidate.ID)
		if errors.Is(err, &database.ErrNotFound{}) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		op := read.Operation
		if op.AsyncOperationID != candidate.AsyncOperationID {
			return false, nil
		}
		if op.Status != model.OperationQueued || op.Lease != nil {
			return true, nil
		}
		op.Status = model.OperationCancelled
		_, err = s.saveOperation(ctx, read)
		if !errors.Is(err, &database.ErrConcurrency{}) {
			return true, err
		}
	}
	return true, fmt.Errorf("cancel unsent callback %s: %w", candidate.ID, &database.ErrConcurrency{})
}

// endFailedNested revokes the active nested record of op when op failed or
// was cancelled.
func (s *Store) endFailedNested(ctx context.Context, op *model.Operation) error {
	if op.NestedRecordID == "" || (op.Status != model.OperationFailed && op.Status != model.OperationCancelled) {
		return nil
	}
	r, _, err := s.GetRecord(ctx, op.NestedRecordID)
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil
	}
	if err != nil {
		return err
	}
	if r.Status != model.RecordActive {
		return nil
	}
	_, err = s.revoke(ctx, op.NestedRecordID)
	return err
}

// errOriginMismatch means an operation's origin differs from the origin UCP
// derives from its record. Origins are immutable, so the write is rejected.
var errOriginMismatch = invalid("execution operation origin does not match its record")

// errChildConflict means an operation stored at a child's derived ID is not
// the requested child.
var errChildConflict = errors.New("stored operation conflicts with the requested child")

// createChildOperation creates the child at its deterministic ID, or returns
// the existing child when an identical request already created it. An existing
// operation is returned only if its record, parent and binding all match. The
// record is checked against etag on both paths.
func (s *Store) createChildOperation(ctx context.Context, recordID, etag string, approval model.OperationApproval, fields model.InputFieldDigests, parentOperationID string) (*model.Operation, error) {
	if parentOperationID == "" {
		return nil, invalid("child operations require a parent operation ID")
	}
	id := childOperationID(parentOperationID, approval.InputHash)
	op, _, err := s.insertOperation(ctx, recordID, etag, id, approval, fields, parentOperationID, "", "")
	if !errors.Is(err, &database.ErrConcurrency{}) {
		if err != nil {
			return nil, err
		}
		return op, err
	}
	// The create-only save found an operation at the derived ID, or the record
	// changed. Revalidate the record first so a changed ETag is not mistaken
	// for an existing child.
	if _, err := s.checkRecord(ctx, recordID, etag); err != nil {
		return nil, err
	}
	read, err := s.GetOperation(ctx, recordID, id)
	if err != nil {
		if errors.Is(err, &database.ErrNotFound{}) || errors.Is(err, &database.ErrInvalid{}) {
			return nil, fmt.Errorf("%w: %w", errChildConflict, err)
		}
		return nil, err
	}
	existing := read.Operation
	if existing.RecordID != recordID || existing.ParentOperationID != parentOperationID || existing.Approval != approval ||
		!existing.Origin.Equal(model.OriginFor(read.Record.Approval)) {
		return nil, errChildConflict
	}
	if _, err := s.checkRecord(ctx, recordID, etag); err != nil {
		return nil, err
	}
	return existing, nil
}

// sourceRootOperationNamespace scopes the root operation ID of a controller
// source record's deployment.
var sourceRootOperationNamespace = uuid.MustParse("0c9e4b71-5a2d-4e83-b6f0-8d17a3c2e954")

// sourceRootOperationID derives the one root operation ID a controller source
// record's deployment PUT may create, so the record binds at most once.
func sourceRootOperationID(recordID string) string {
	return uuid.NewSHA1(sourceRootOperationNamespace, []byte(recordID)).String()
}

// createSourceRoot creates a source record's deployment operation under its
// derived ID with a create-only write, so a second PUT under the record fails
// even when the first one's operation has finished.
func (s *Store) createSourceRoot(ctx context.Context, recordID, etag string, approval model.OperationApproval, fields model.InputFieldDigests) (*model.Operation, error) {
	key, err := model.OperationKey(sourceRootOperationID(recordID))
	if err != nil {
		return nil, err
	}
	if _, err := s.db.Get(ctx, key); err == nil {
		return nil, fmt.Errorf("%w: the source record is already bound", ErrNotActive)
	} else if !errors.Is(err, &database.ErrNotFound{}) {
		return nil, fmt.Errorf("read execution operation: %w", err)
	}
	op, _, err := s.insertOperation(ctx, recordID, etag, sourceRootOperationID(recordID), approval, fields, "", "", "")
	if err != nil {
		return nil, err
	}
	return op, nil
}

// childOperationNamespace scopes derived child operation IDs.
var childOperationNamespace = uuid.MustParse("6f0d3c8e-2b4a-4f61-9a57-3e1c0b7d9a24")

// childOperationID derives a child's ID from its parent and canonical input
// hash, so concurrent identical requests contend for one key.
func childOperationID(parentOperationID, inputHash string) string {
	return uuid.NewSHA1(childOperationNamespace, []byte(parentOperationID+"\x00"+inputHash)).String()
}

// insertOperation returns the candidate on a write or post-write validation
// failure so callback admission can reconcile an ambiguous create. A candidate
// returned with an error is never approved for dispatch.
func (s *Store) insertOperation(ctx context.Context, recordID, etag, id string, approval model.OperationApproval, fields model.InputFieldDigests, parentOperationID, nestedRecordID, bodyDigest string) (*model.Operation, string, error) {
	if etag == "" {
		return nil, "", invalid("execution mutation requires an ETag")
	}
	// Legacy opaque hashes and noncanonical bindings fail closed: receivers
	// can only re-derive the current canonical input hash.
	if err := approval.Validate(); err != nil {
		return nil, "", invalid(err.Error())
	}
	record, err := s.checkRecord(ctx, recordID, etag)
	if err != nil {
		return nil, "", err
	}
	// UCP alone derives the origin, from the record's immutable approval. A
	// child inherits its parent's origin, so the parent must be under the same
	// record and carry that same origin.
	origin := model.OriginFor(record.Approval)
	if parentOperationID != "" {
		parent, err := s.GetOperation(ctx, recordID, parentOperationID)
		if err != nil {
			return nil, "", err
		}
		if !parent.Operation.Origin.Equal(origin) {
			return nil, "", errOriginMismatch
		}
	}
	// Every new operation must be an exact stored pair of its record. A record
	// without pairs predates them and approves no new work. A delete-only
	// record also requires a current owned output of its source.
	if len(record.Approval.Bounds) == 0 {
		return nil, "", fmt.Errorf("%w: the record has no action and target pairs", model.ErrOutsideBounds)
	}
	if err := model.CheckWorkScope(ctx, s.InventoryReader, record.Approval, approval.Action, approval.ResourceID); err != nil {
		return nil, "", err
	}
	if !model.ContainsPair(record.Approval.Routes, approval.Action, approval.ResourceID) {
		return nil, "", invalid("operation is outside the owning record's executable pairs")
	}
	op := &model.Operation{ID: id, RecordID: recordID, ParentOperationID: parentOperationID, NestedRecordID: nestedRecordID,
		AsyncOperationID: uuid.NewString(), Approval: approval, Origin: origin, CreatedAt: s.now().UTC(), Status: model.OperationQueued,
		BodyDigest: bodyDigest, InputFields: fields}
	key, err := model.OperationKey(op.ID)
	if err != nil {
		return nil, "", err
	}
	newETag, err := s.save(ctx, key, op, database.WithCreateOnly())
	if err != nil {
		return op, "", err
	}
	if _, err := s.checkRecord(ctx, recordID, etag); err != nil {
		if errors.Is(err, ErrNotActive) {
			cancelErr := s.cancelOperation(ctx, recordID, op.ID)
			err = errors.Join(err, cancelErr)
			if cancelErr == nil {
				recovered, readErr := s.GetOperation(ctx, recordID, op.ID)
				if readErr != nil {
					err = errors.Join(err, readErr)
				} else {
					newETag = recovered.ETag
				}
			}
		}
		return op, "", &OperationCommittedError{OperationID: op.ID, ETag: newETag, Err: err}
	}
	return op, newETag, nil
}

// TransitionOperation is UCP's own lifecycle write: it cancels a queued
// operation or ends a running one without the holder's attempt. It never starts
// work; only ClaimOperation moves an operation to running, with a lease. Final
// results cannot be overwritten. Approval fields and the lease are unchanged.
func (s *Store) TransitionOperation(ctx context.Context, recordID, operationID, etag string, status model.OperationStatus, result json.RawMessage) (string, error) {
	read, err := s.GetOperation(ctx, recordID, operationID)
	if err != nil {
		return "", err
	}
	if err := matchETag(etag, read.ETag); err != nil {
		return "", err
	}
	if _, err := s.checkEffective(ctx, read.Record); err != nil {
		return "", err
	}
	op := read.Operation
	final := status == model.OperationSucceeded || status == model.OperationFailed || status == model.OperationCancelled
	if op.Final() || !(op.Status == model.OperationQueued && status == model.OperationCancelled ||
		op.Status == model.OperationRunning && final) {
		return "", invalid("invalid execution operation transition")
	}
	if result != nil && (!utf8.Valid(result) || !json.Valid(result)) {
		return "", invalid("operation results must be valid UTF-8 JSON")
	}
	op.Status, op.Result = status, result
	return s.saveOperation(ctx, read)
}

// checkRecord requires the record and its ancestors to be active, a
// policy-bound record to carry the current policy generation and, when
// expected is set, its ETag to equal expected.
func (s *Store) checkRecord(ctx context.Context, id, expected string) (*model.Record, error) {
	r, etag, err := s.GetRecord(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := s.checkEffective(ctx, r); err != nil {
		return nil, err
	}
	if err := s.checkPolicyGeneration(ctx, r); err != nil {
		return nil, err
	}
	if expected != "" {
		if err := matchETag(expected, etag); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (s *Store) save(ctx context.Context, key string, data any, option database.SaveOptions) (string, error) {
	if r, ok := data.(*model.Record); ok {
		if err := validateQueueWaitLimit(r.Approval.QueueWaitLimit); err != nil {
			return "", err
		}
	}
	if op, ok := data.(*model.Operation); ok {
		data = &model.StoredOperation{Operation: *op, Result: string(op.Result)}
	}
	obj := &database.Object{Metadata: database.Metadata{ID: key}, Data: data}
	if err := s.db.Save(ctx, obj, option); err != nil {
		return "", fmt.Errorf("save execution state: %w", err)
	}
	return obj.ETag, nil
}

func matchETag(expected, actual string) error {
	if expected == "" {
		return invalid("execution mutation requires an ETag")
	}
	if expected != actual {
		return &database.ErrConcurrency{}
	}
	return nil
}

func invalid(message string) error { return &database.ErrInvalid{Message: message} }

func nonempty(values ...string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return false
		}
	}
	return true
}

// validPropertyReferences requires a bounded list, nil when empty, of
// distinct references with a source, path and target.
func validPropertyReferences(refs []model.PropertyReference) error {
	if (refs != nil && len(refs) == 0) || len(refs) > model.MaxPropertyReferences {
		return invalid("property references must be nil when empty and bounded")
	}
	for i, ref := range refs {
		if !nonempty(ref.Source, ref.Path, ref.Target) || slices.Contains(refs[:i], ref) {
			return invalid("property references must be distinct and complete")
		}
	}
	return nil
}

// validApprovedBodies requires a bounded list, nil when empty, of distinct
// pinned bodies of PUT or POST routes, each with a bounded sorted list, nil
// when empty, of distinct secure JSON Pointers.
func validApprovedBodies(bodies []model.ApprovedBody) error {
	if (bodies != nil && len(bodies) == 0) || len(bodies) > model.MaxApprovedBodies {
		return invalid("approved bodies must be nil when empty and bounded")
	}
	for i, body := range bodies {
		if (body.Method != http.MethodPut && body.Method != http.MethodPost) || body.Target == "" ||
			!pinnedDigest.MatchString(body.Digest) || slices.ContainsFunc(bodies[:i], body.Equal) {
			return invalid("approved bodies must be distinct pinned PUT or POST bodies")
		}
		paths := body.SecurePaths
		if (paths != nil && len(paths) == 0) || len(paths) > model.MaxSecurePaths ||
			!slices.IsSorted(paths) || len(slices.Compact(slices.Clone(paths))) != len(paths) {
			return invalid("approved body secure paths must be nil when empty, bounded, sorted and distinct")
		}
		for _, path := range paths {
			if !preflight.ValidSecurePath(path) {
				return invalid("approved body secure paths must be JSON Pointers")
			}
		}
		if err := validBodySlots(body, bodies); err != nil {
			return err
		}
	}
	return nil
}

// validBodySlots checks body's runtime slots: bounded, sorted and distinct by
// path, JSON Pointers that overlap no secure path, whole-value or combined
// (see validSlotParts), and each output from the target of a PUT body in the
// same approval, from a read of a Radius resource it never writes, or from a
// list action (see validSlotRef).
func validBodySlots(body model.ApprovedBody, bodies []model.ApprovedBody) error {
	slots := body.Slots
	if (slots != nil && len(slots) == 0) || len(slots) > model.MaxBodySlots ||
		!slices.IsSortedFunc(slots, func(a, b model.BodySlot) int { return strings.Compare(a.Path, b.Path) }) {
		return invalid("approved body slots must be nil when empty, bounded and sorted")
	}
	paths := slices.Clone(body.SecurePaths)
	refs := 0
	for _, slot := range slots {
		if !preflight.ValidSecurePath(slot.Path) {
			return invalid("approved body slot paths must be JSON Pointers")
		}
		if slot.Parts != nil && (slot.Source != "" || slot.SourceKind != "" || slot.Action != "" || slot.Output != "" ||
			!model.ValidRender(slot.Render) || !validSlotParts(slot.Parts, slot.Render)) {
			return invalid("approved body combined slots must have only a render mode and bounded, alternating parts with an output")
		}
		if slot.Parts == nil && slot.Render != "" {
			return invalid("approved body whole-value slots must have no render mode")
		}
		for _, ref := range slot.Refs() {
			if !validSlotRef(ref, bodies) {
				return invalid("approved body slots must be JSON Pointers from an approved write, read or list action")
			}
			refs++
		}
		paths = append(paths, slot.Path)
	}
	if refs > model.MaxBodySlots {
		return invalid("approved body slots must read a bounded number of outputs")
	}
	if preflight.PathsOverlap(paths) {
		return invalid("approved body masked paths must be distinct and not overlap")
	}
	return nil
}

// validSlotParts checks a combined slot's parts: at most model.MaxSlotParts,
// each text or an output, at least one output and no two adjacent texts. A
// text may be empty only in render mode model.RenderConcat, and a slot in
// render mode model.RenderString has exactly one part, an output.
func validSlotParts(parts []model.SlotPart, render string) bool {
	if len(parts) == 0 || len(parts) > model.MaxSlotParts {
		return false
	}
	refs := 0
	for i, part := range parts {
		switch {
		case part.Ref():
			if part.Text != "" {
				return false
			}
			refs++
		case (part.Text == "" && render != model.RenderConcat) || part.SourceKind != "" || part.Action != "" || part.Output != "" || (i > 0 && !parts[i-1].Ref()):
			return false
		}
	}
	return refs > 0 && (render != model.RenderString || len(parts) == 1)
}

// validSlotRef checks an output a slot reads: a JSON Pointer in the resource
// of the target of a PUT body in bodies; in the response to a read of a
// Radius resource that no PUT body in bodies targets, so its evidence is
// never a write's; or in the response of a list action:
// listOutputsWithSecureValues of such a nested deployment, or a list* action
// of a Radius resource.
func validSlotRef(ref model.SlotRef, bodies []model.ApprovedBody) bool {
	if ref.Source == "" || !preflight.ValidSecurePath(ref.Output) || !model.ValidSlotSourceKind(ref.SourceKind) {
		return false
	}
	written := slices.ContainsFunc(bodies, func(b model.ApprovedBody) bool {
		return b.Method == http.MethodPut && model.SameID(b.Target, ref.Source)
	})
	if ref.Read() {
		return ref.Action == "" && !written && strings.HasPrefix(strings.ToLower(ref.Source), "/planes/radius/")
	}
	if ref.Action == "" || strings.EqualFold(ref.Action, model.ListOutputsWithSecureValues) {
		return written
	}
	return listAction(ref.Action) && strings.HasPrefix(strings.ToLower(ref.Source), "/planes/radius/")
}

func validateApproval(a model.Approval) error {
	// A direct record approves one write outside any deployment, so it has
	// no application, environment or template; ValidateDirect checks its shape.
	// A deployment, including a controller-sourced one, may name any number
	// of applications and environments.
	if !nonempty(a.Subject, a.Submitter) || (!a.Direct && !nonempty(a.TemplateDigest)) ||
		len(a.Actions) == 0 || !nonempty(a.Actions...) || len(a.Targets) == 0 || !nonempty(a.Targets...) {
		return invalid("execution approval fields are required")
	}
	// The authority checks each ID's type; the store checks only that the sets
	// and single values agree.
	nonemptyID := func(id string) bool { return id != "" }
	if !validScope(a.Application, a.Applications, nonemptyID) || !validScope(a.Environment, a.Environments, nonemptyID) {
		return invalid("execution applications and environments must be distinct and match their single values")
	}
	if a.CloudEnvironment != "" && (len(a.Environments) < 2 || !slices.Contains(a.Environments, a.CloudEnvironment)) {
		return invalid("execution cloud environment must be one of several approved environments")
	}
	if err := validKubernetesNamespaces(a); err != nil {
		return err
	}
	for i, environment := range a.PlannedAzureEnvironments {
		if !slices.Contains(a.EnvironmentIDs(), environment) || (i > 0 && a.PlannedAzureEnvironments[i-1] >= environment) {
			return invalid("execution planned Azure environments must be sorted, distinct approved environments")
		}
	}
	for _, bound := range a.Bounds {
		if !slices.Contains(a.Actions, bound.Action) || !slices.Contains(a.Targets, bound.Target) {
			return invalid("execution bounds must match approved actions and targets")
		}
	}
	for i, route := range a.Routes {
		if !slices.Contains(a.Bounds, route) || slices.Contains(a.Routes[:i], route) {
			return invalid("execution routes must be distinct approved bounds")
		}
	}
	if a.ParentRecordID != "" {
		if _, err := model.RecordKey(a.ParentRecordID); err != nil {
			return err
		}
	} else if a.NestedDeployment != "" {
		return invalid("only a nested record may name a nested deployment")
	}
	if err := validateQueueWaitLimit(a.QueueWaitLimit); err != nil {
		return err
	}
	if a.ExpansionDigest != "" && !pinnedDigest.MatchString(a.ExpansionDigest) {
		return invalid("expansion digest must be a pinned sha256 digest when supplied")
	}
	if err := validPropertyReferences(a.PropertyReferences); err != nil {
		return err
	}
	if err := validApprovedBodies(a.Bodies); err != nil {
		return err
	}
	if a.Recipe != nil && !nonempty(a.Recipe.Reference) {
		return invalid("recipe reference must be supplied")
	}
	if a.Provenance != nil {
		if err := a.Provenance.Validate(); err != nil {
			return err
		}
	}
	if err := model.ValidateDeleteOnly(a); err != nil {
		return err
	}
	if err := model.ValidateDirect(a); err != nil {
		return err
	}
	return model.ValidateRootInput(a)
}

// validKubernetesNamespaces requires a record's Kubernetes namespaces to be
// sorted, distinct namespace names of a record that binds an environment.
func validKubernetesNamespaces(a model.Approval) error {
	if len(a.KubernetesNamespaces) == 0 {
		return nil
	}
	if len(a.EnvironmentIDs()) == 0 {
		return invalid("execution Kubernetes namespaces require an approved environment")
	}
	for i, namespace := range a.KubernetesNamespaces {
		if len(validation.IsDNS1123Label(namespace)) > 0 || (i > 0 && a.KubernetesNamespaces[i-1] >= namespace) {
			return invalid("execution Kubernetes namespaces must be sorted, distinct namespace names")
		}
	}
	return nil
}

func validateQueueWaitLimit(limit *time.Duration) error {
	if limit == nil {
		return nil
	}
	if *limit <= 0 {
		return invalid("queue wait limit must be positive when supplied")
	}
	if *limit > maxQueueWaitLimit {
		return invalid(fmt.Sprintf("queue wait limit must not exceed %d nanoseconds", maxQueueWaitLimit))
	}
	return nil
}

// ActivateEnforce returns the active enforce epoch of the mode fence,
// starting one only when the operator confirmed the current non-enforce latch.
// Every execution API calls it before it reads or changes records, so no API
// serves under an epoch that a non-enforce publication ended. Like
// model.ActivateEnforce it does not check resource provider credentials; the
// provider revocation gate must wrap it so it runs only after revocation.
func (s *Store) ActivateEnforce(ctx context.Context) (uint64, error) {
	return model.ActivateEnforce(ctx, s.db, s.confirmation)
}

// bindInput binds in like model.BindInput and also returns its diagnostic
// field digests, which UCP stores with the operation so a mismatched claim or
// receipt can name the fields that differ.
func bindInput(resourceID, action, component string, in model.Input) (model.OperationApproval, model.InputFieldDigests, error) {
	binding, err := model.BindInput(resourceID, action, component, in)
	if err != nil {
		return model.OperationApproval{}, nil, err
	}
	// FieldDigests validates exactly what Hash does, so it cannot fail here;
	// the digests are diagnostic, so a failure only omits them.
	fields, _ := in.FieldDigests()
	return binding, fields, nil
}
