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
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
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
	return s.createRoot(ctx, approval, expiresAt)
}

// createRoot validates and stores a root record under a new ID.
func (s *Store) createRoot(ctx context.Context, approval model.Approval, expiresAt time.Time) (*model.Record, string, error) {
	if err := validateApproval(approval); err != nil {
		return nil, "", err
	}
	now := s.now().UTC()
	if expiresAt.IsZero() {
		expiresAt = now.Add(DefaultLifetime)
	}
	if !expiresAt.After(now) {
		return nil, "", invalid("execution expiry must be in the future")
	}
	r := &model.Record{ID: uuid.NewString(), Approval: approval, CreatedAt: now, ExpiresAt: expiresAt.UTC(), Status: model.RecordActive}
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
	return s.createOperation(ctx, recordID, etag, approval, "")
}

// createOperation also records parentOperationID, the lineage of provider child
// work. ProviderAuthority verifies the parent's holder before calling it.
func (s *Store) createOperation(ctx context.Context, recordID, etag string, approval model.OperationApproval, parentOperationID string) (*model.Operation, string, error) {
	return s.insertOperation(ctx, recordID, etag, uuid.NewString(), approval, parentOperationID)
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
func (s *Store) createChildOperation(ctx context.Context, recordID, etag string, approval model.OperationApproval, parentOperationID string) (*model.Operation, error) {
	if parentOperationID == "" {
		return nil, invalid("child operations require a parent operation ID")
	}
	id := childOperationID(parentOperationID, approval.InputHash)
	op, _, err := s.insertOperation(ctx, recordID, etag, id, approval, parentOperationID)
	if !errors.Is(err, &database.ErrConcurrency{}) {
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

// childOperationNamespace scopes derived child operation IDs.
var childOperationNamespace = uuid.MustParse("6f0d3c8e-2b4a-4f61-9a57-3e1c0b7d9a24")

// childOperationID derives a child's ID from its parent and canonical input
// hash, so concurrent identical requests contend for one key.
func childOperationID(parentOperationID, inputHash string) string {
	return uuid.NewSHA1(childOperationNamespace, []byte(parentOperationID+"\x00"+inputHash)).String()
}

func (s *Store) insertOperation(ctx context.Context, recordID, etag, id string, approval model.OperationApproval, parentOperationID string) (*model.Operation, string, error) {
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
	op := &model.Operation{ID: id, RecordID: recordID, ParentOperationID: parentOperationID,
		AsyncOperationID: uuid.NewString(), Approval: approval, Origin: origin, CreatedAt: s.now().UTC(), Status: model.OperationQueued}
	key, err := model.OperationKey(op.ID)
	if err != nil {
		return nil, "", err
	}
	newETag, err := s.save(ctx, key, op, database.WithCreateOnly())
	if err != nil {
		return nil, "", err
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
		return nil, "", &OperationCommittedError{OperationID: op.ID, ETag: newETag, Err: err}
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

func (s *Store) checkRecord(ctx context.Context, id, expected string) (*model.Record, error) {
	r, etag, err := s.GetRecord(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := s.checkEffective(ctx, r); err != nil {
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

func validateApproval(a model.Approval) error {
	if !nonempty(a.Subject, a.Submitter, a.Application, a.Environment, a.TemplateDigest) ||
		len(a.Actions) == 0 || !nonempty(a.Actions...) || len(a.Targets) == 0 || !nonempty(a.Targets...) {
		return invalid("execution approval fields are required")
	}
	for _, bound := range a.Bounds {
		if !slices.Contains(a.Actions, bound.Action) || !slices.Contains(a.Targets, bound.Target) {
			return invalid("execution bounds must match approved actions and targets")
		}
	}
	for _, route := range a.Routes {
		if !slices.Contains(a.Bounds, route) {
			return invalid("execution routes must be approved bounds")
		}
	}
	if a.ParentRecordID != "" {
		if _, err := model.RecordKey(a.ParentRecordID); err != nil {
			return err
		}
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
	if a.Recipe != nil && !nonempty(a.Recipe.Reference) {
		return invalid("recipe reference must be supplied")
	}
	if a.Provenance != nil {
		if err := a.Provenance.Validate(); err != nil {
			return err
		}
	}
	return model.ValidateDeleteOnly(a)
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
