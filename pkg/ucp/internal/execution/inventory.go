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
	"strings"

	"github.com/google/uuid"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// ErrNotSourceBound means the record has no provenance, so its writes cannot
// enter an owned-output inventory.
var ErrNotSourceBound = errors.New("execution record is not bound to a source")

// ErrNotPrepared means the inventory entry does not carry the named
// preparation under the calling attempt: it was never prepared, was superseded,
// or was already confirmed or aborted.
var ErrNotPrepared = errors.New("execution inventory: the create was not prepared by this attempt")

// ErrCreateOutcomeUnknown means AbortCreate was given a save error that does
// not prove the create-only save failed. The entry stays pending, so no
// earlier owner becomes deletable.
var ErrCreateOutcomeUnknown = errors.New("execution inventory: the create outcome is unknown")

// ErrDeleteNotPrepared means the exact delete preparation was superseded,
// finished, or belongs to another holder.
var ErrDeleteNotPrepared = errors.New("execution inventory: the delete was not prepared by this attempt")

// ErrDeleteOutcomeUnknown means the delete may have committed. Its entry must
// remain pending; neither owner restoration nor automatic retry is safe.
var ErrDeleteOutcomeUnknown = errors.New("execution inventory: the delete outcome is unknown")

// The owned-output inventory is maintained by a three-step protocol around
// every create-only save that UCP data access performs under an operation:
//
//  1. PrepareCreate, before the save, marks resourceID's entry pending under
//     a fresh preparation ID returned to the calling attempt. A pending entry
//     is never deletable, so no earlier owner's delete-only record can delete
//     whatever the save creates.
//  2. The create-only save of the resource.
//  3. RecordOwnedOutput with that preparation ID after a successful save, or
//     AbortCreate with it after a save that failed with a create conflict.
//     Any other save error leaves the entry pending.
//
// There are no transactions across objects, so every partial outcome fails
// closed: a pending entry that is never confirmed or aborted stays
// non-deletable, and nothing resolves it automatically. The resource write is
// never retried or rolled back here; a save that committed before a refused
// confirmation leaves a resource that no delete-only record can delete.
//
// AbortCreate restores the earlier owner only when PrepareCreate found it
// uncontested (no other create pending) and the entry still carries this
// attempt's exact token, so no other create can have started at the ID since.
// The conflict then proves the earlier owner's resource still exists, given
// that every save which may create a resource at an inventoried ID first
// prepares (or supersedes) it, and that an attempt saves once per prepare.
//
// Every resource delete, including direct, unrecorded and delete-only deletes,
// must also prepare before deleting and finish afterward. Data access must
// first read the resource's immutable-incarnation ETag, then prepare, then
// issue exactly one conditional delete using that ETag. ETags must not be
// reused across resource incarnations: a content-hash ETag alone is insufficient
// unless the resource includes a fresh immutable incarnation marker. A delete
// must never read a replacement resource's ETag after preparation or retry with
// a fresh ETag under an old token. Inventory CAS alone cannot fence a delayed resource
// delete. All these APIs remain unwired: these are prerequisites for data-access
// integration, not guarantees of the current installed product.

// holderWrite is the authority and attempt shared by inventory mutations.
type holderWrite struct {
	key    string
	record *model.Record
	holder model.InventoryHolder
}

// checkHolderWrite authorizes a create protocol call: the record must be
// effectively active and not delete-only, the caller must hold the
// operation's unexpired lease for attempt, and the operation must approve a
// write of exactly resourceID, a lowercase resource ID.
func (s *Store) checkHolderWrite(ctx context.Context, envelope model.Envelope, component string, attempt model.Attempt, resourceID string) (*holderWrite, error) {
	return s.checkHolderMutation(ctx, envelope, component, attempt, resourceID, false, true)
}

// Completion skips the inventory scope check because preparation deliberately
// made the entry non-deletable. It still checks active authority and lease.
func (s *Store) checkHolderMutation(ctx context.Context, envelope model.Envelope, component string, attempt model.Attempt, resourceID string, deleting, checkScope bool) (*holderWrite, error) {
	if err := validateHolderRequest(component, nil); err != nil {
		return nil, err
	}
	key, err := model.OwnedOutputKey(resourceID)
	if err != nil {
		return nil, err
	}
	if parsed, err := resources.Parse(resourceID); err != nil || !parsed.IsResource() {
		return nil, invalid("owned output must be a resource ID")
	}
	read, err := s.GetOperation(ctx, envelope.RecordID, envelope.OperationID)
	if err != nil {
		return nil, err
	}
	record, op := read.Record, read.Operation
	if err := s.checkHolderAuthority(ctx, record, op, component); err != nil {
		return nil, err
	}
	if err := checkHolder(op, component, attempt); err != nil {
		return nil, err
	}
	now := s.now().UTC()
	if !op.Lease.HeldBy(component, attempt, now) {
		return nil, ErrNotLeaseHolder
	}
	if checkScope && op.FinishedDelete != nil {
		return nil, ErrOperationFinal
	}
	if !deleting && record.Approval.DeleteOnly {
		return nil, invalid("delete-only records do not create owned outputs")
	}
	if !model.SameID(op.Approval.ResourceID, resourceID) {
		return nil, fmt.Errorf("%w: owned output is not the operation's resource", ErrInputMismatch)
	}
	suffix := "/write"
	if deleting {
		suffix = "/delete"
	}
	if !strings.HasSuffix(strings.ToLower(op.Approval.Action), suffix) {
		return nil, fmt.Errorf("%w: inventory mutation requires a %s operation", ErrInputMismatch, suffix)
	}
	if checkScope {
		if err := model.CheckWorkScope(ctx, s.InventoryReader, record.Approval, op.Approval.Action, op.Approval.ResourceID); err != nil {
			return nil, err
		}
	}
	holder := model.InventoryHolder{RecordID: record.ID, OperationID: op.ID, AttemptID: attempt.ID,
		Generation: attempt.Generation, Component: component}
	if err := holder.Validate(); err != nil {
		return nil, err
	}
	return &holderWrite{key: key, record: record, holder: holder}, nil
}

// readEntry returns resourceID's entry and ETag, or nil when there is none. A
// malformed entry is an error, so it blocks the protocol rather than being
// overwritten.
func (s *Store) readEntry(ctx context.Context, resourceID string) (*model.InventoryEntry, string, error) {
	entry, etag, err := s.GetInventoryEntry(ctx, resourceID)
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil, "", nil
	}
	return entry, etag, err
}

// retryable reports whether a conditional inventory write lost a race and
// should re-read.
func retryable(err error) bool {
	return errors.Is(err, &database.ErrConcurrency{}) || errors.Is(err, &database.ErrNotFound{})
}

// PrepareCreate marks resourceID's inventory entry pending under the calling
// holder attempt. UCP data access calls it before every create-only save of
// resourceID under an operation, whatever the record. A pending entry is
// never deletable through a delete-only record.
//
// An entry with an owner and no pending mutation keeps that owner as the
// one AbortCreate may restore. An entry already pending under another attempt
// or delete is contested: no owner is kept, because that mutation may have
// changed the resource incarnation. A repeated prepare by the same attempt
// also drops the owner, because the attempt may already have saved. Every call
// writes a fresh preparation, even without provenance or prior inventory.
// Confirm and abort must name its returned ID, not merely the holder attempt.
// A malformed entry is database.ErrInvalid and blocks the create. The
// preparation carries the mode fence epoch read before it is saved, and the
// confirmed owner inherits it; a fence read failure blocks the create.
func (s *Store) PrepareCreate(ctx context.Context, envelope model.Envelope, component string, attempt model.Attempt, resourceID string) (string, error) {
	w, err := s.checkHolderWrite(ctx, envelope, component, attempt, resourceID)
	if err != nil {
		return "", err
	}
	// The epoch is read before the entry is saved, so a later non-enforce
	// publication fences this create whenever it is confirmed.
	epoch, _, err := model.FenceEpoch(ctx, s.db)
	if err != nil {
		return "", err
	}
	token := model.PendingCreate{InventoryHolder: w.holder, ID: uuid.NewString(), PreparedAt: s.now().UTC(), FenceEpoch: epoch}
	if err := token.Validate(); err != nil {
		return "", err
	}
	for range cancelAttempts {
		entry, etag, err := s.readEntry(ctx, resourceID)
		if err != nil {
			return "", err
		}
		next := model.InventoryEntry{ID: model.OwnedOutputID(resourceID), ResourceID: resourceID, Pending: &token}
		switch entry {
		case nil:
			_, err = s.save(ctx, w.key, next, database.WithCreateOnly())
		default:
			if entry.Pending == nil && entry.PendingDelete == nil {
				next.Owned = entry.Owned
			}
			_, err = s.save(ctx, w.key, next, database.WithETag(etag))
		}
		if err == nil {
			return token.ID, nil
		}
		if !retryable(err) {
			return "", err
		}
	}
	return "", fmt.Errorf("prepare owned output %s: %w", resourceID, &database.ErrConcurrency{})
}

// RecordOwnedOutput confirms a create the calling attempt prepared, after its
// create-only save of resourceID succeeded. Only UCP data access calls it; a
// provider-reported ID, an operation result, recipe outputResources or
// resource status must never be passed, because they can name adopted or
// preexisting resources.
//
// Under a source-bound record the entry becomes a deletable owned output with
// this attempt as creation evidence. Under a record without provenance the
// entry is removed and nil is returned: the earlier owner's resource is gone
// and the new one is not inventoried. The entry must still carry this
// attempt's pending create with preparationID, else ErrNotPrepared; a repeat
// with the same preparation ID after a source-bound confirmation returns the
// stored entry unchanged. A refused confirmation never publishes ownership
// for this preparation.
//
// The entry's application and environment are the record's when it names one
// of each. Otherwise they are the ones scope, read from the saved resource,
// names when the record approved them; an application or environment
// resource is its own.
func (s *Store) RecordOwnedOutput(ctx context.Context, envelope model.Envelope, component string, attempt model.Attempt, resourceID, preparationID string, scope model.OutputScope) (*model.OwnedOutput, error) {
	w, err := s.checkHolderWrite(ctx, envelope, component, attempt, resourceID)
	if err != nil {
		return nil, err
	}
	approval := w.record.Approval
	for range cancelAttempts {
		entry, etag, err := s.readEntry(ctx, resourceID)
		switch {
		case err != nil:
			return nil, err
		case entry == nil:
			return nil, ErrNotPrepared
		case entry.Pending == nil && entry.PendingDelete == nil && entry.Owned != nil && confirmedBy(entry.Owned.Evidence, w.holder, preparationID):
			return entry.Owned, nil
		case entry.Pending == nil || entry.Pending.ID != preparationID || !entry.Pending.SameAttempt(w.holder):
			return nil, ErrNotPrepared
		case approval.Provenance == nil:
			err = s.db.Delete(ctx, w.key, database.WithETag(etag))
			if err == nil {
				return nil, nil
			}
		default:
			application, environment := outputAttribution(approval, resourceID, scope)
			out := &model.OwnedOutput{
				ID:          model.OwnedOutputID(resourceID),
				ResourceID:  resourceID,
				Origin:      approval.Provenance.Ref(),
				Subject:     approval.Subject,
				Application: application,
				Environment: environment,
				Evidence: model.CreationEvidence{
					RecordID:      w.holder.RecordID,
					OperationID:   w.holder.OperationID,
					AttemptID:     w.holder.AttemptID,
					Generation:    w.holder.Generation,
					Component:     w.holder.Component,
					PreparationID: preparationID,
					CreatedAt:     entry.Pending.PreparedAt,
				},
				FenceEpoch: entry.Pending.FenceEpoch,
			}
			if err := out.Validate(); err != nil {
				return nil, err
			}
			next := model.InventoryEntry{ID: out.ID, ResourceID: resourceID, Owned: out}
			if _, err = s.save(ctx, w.key, next, database.WithETag(etag)); err == nil {
				return out, nil
			}
		}
		if !retryable(err) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("record owned output %s: %w", resourceID, &database.ErrConcurrency{})
}

func confirmedBy(e model.CreationEvidence, holder model.InventoryHolder, preparationID string) bool {
	return e.PreparationID == preparationID && e.RecordID == holder.RecordID && e.OperationID == holder.OperationID && e.AttemptID == holder.AttemptID &&
		e.Generation == holder.Generation && e.Component == holder.Component
}

// AbortCreate resolves a create the calling attempt prepared whose
// create-only save failed. saveErr is the save's error: only a create
// conflict (database.ErrConcurrency) proves nothing was written. Any other
// error, including a timeout, a cancellation or nil, may have committed, so
// AbortCreate returns ErrCreateOutcomeUnknown without reading or changing the
// entry, and it stays pending.
//
// After a conflict, the earlier owner is restored only if PrepareCreate kept
// it as uncontested; otherwise the entry is removed, because the conflicting
// resource may be another attempt's create. The entry must still carry this
// attempt's pending create with preparationID, else ErrNotPrepared. A refused
// abort leaves the current entry unchanged.
func (s *Store) AbortCreate(ctx context.Context, envelope model.Envelope, component string, attempt model.Attempt, resourceID, preparationID string, saveErr error) error {
	if !errors.Is(saveErr, &database.ErrConcurrency{}) {
		return fmt.Errorf("%w: %w", ErrCreateOutcomeUnknown, saveErr)
	}
	w, err := s.checkHolderWrite(ctx, envelope, component, attempt, resourceID)
	if err != nil {
		return err
	}
	for range cancelAttempts {
		entry, etag, err := s.readEntry(ctx, resourceID)
		switch {
		case err != nil:
			return err
		case entry == nil || entry.Pending == nil || entry.Pending.ID != preparationID || !entry.Pending.SameAttempt(w.holder):
			return ErrNotPrepared
		case entry.Owned != nil:
			restored := model.InventoryEntry{ID: entry.ID, ResourceID: resourceID, Owned: entry.Owned}
			_, err = s.save(ctx, w.key, restored, database.WithETag(etag))
		default:
			err = s.db.Delete(ctx, w.key, database.WithETag(etag))
		}
		if err == nil || !retryable(err) {
			return err
		}
	}
	return fmt.Errorf("abort owned output %s: %w", resourceID, &database.ErrConcurrency{})
}

// SupersedeOwnedOutput removes resourceID's inventory entry, pending or not.
// UCP data access calls it before a create-only save that runs under no
// execution record, such as a legacy Off or DryRun path, so no earlier
// owner's delete-only record can delete the new resource. A missing entry is
// not an error.
func (s *Store) SupersedeOwnedOutput(ctx context.Context, resourceID string) error {
	key, err := model.OwnedOutputKey(resourceID)
	if err != nil {
		return err
	}
	if err := s.db.Delete(ctx, key); err != nil && !errors.Is(err, &database.ErrNotFound{}) {
		return err
	}
	return nil
}

// PrepareDelete authorizes a holder's delete and fences its inventory entry
// before the actual resource delete, including for delete-only holders.
// The returned unique token is for exactly one conditional resource delete;
// see the protocol's resource ETag and ordering prerequisites above.
func (s *Store) PrepareDelete(ctx context.Context, envelope model.Envelope, component string, attempt model.Attempt, resourceID string) (string, error) {
	w, err := s.checkHolderMutation(ctx, envelope, component, attempt, resourceID, true, true)
	if err != nil {
		return "", err
	}
	return s.prepareDelete(ctx, resourceID, w)
}

// PrepareUnrecordedDelete fences a trusted data-access delete with no execution
// record, such as Off or DryRun. It grants no resource authorization. Like
// PrepareDelete, it must precede every actual delete, even with no inventory.
func (s *Store) PrepareUnrecordedDelete(ctx context.Context, resourceID string) (string, error) {
	return s.prepareDelete(ctx, resourceID, nil)
}

func (s *Store) prepareDelete(ctx context.Context, resourceID string, w *holderWrite) (string, error) {
	key, err := model.OwnedOutputKey(resourceID)
	if err != nil {
		return "", err
	}
	if parsed, err := resources.Parse(resourceID); err != nil || !parsed.IsResource() {
		return "", invalid("owned output must be a resource ID")
	}
	token := &model.PendingDelete{ID: uuid.NewString(), PreparedAt: s.now().UTC()}
	if w != nil {
		token.Holder = &w.holder
	}
	if err := token.Validate(); err != nil {
		return "", err
	}
	for range cancelAttempts {
		entry, etag, err := s.readEntry(ctx, resourceID)
		if err != nil {
			return "", err
		}
		// Scope must match the very entry being conditionally changed, not a
		// previous scope read whose owner a concurrent create may replace.
		if w != nil && w.record.Approval.DeleteOnly {
			p := w.record.Approval.Provenance
			if entry == nil || !entry.Deletable() || p == nil || entry.Owned.Origin != p.Ref() {
				return "", model.ErrOutsideBounds
			}
			// Read after the entry: a non-enforce publication since the
			// owner's create was prepared fences it.
			if err := model.CheckOwnerFence(ctx, s.db, entry.Owned); errors.Is(err, model.ErrInventoryFenced) {
				return "", fmt.Errorf("%w: %w", model.ErrOutsideBounds, err)
			} else if err != nil {
				return "", err
			}
		}
		next := model.InventoryEntry{ID: model.OwnedOutputID(resourceID), ResourceID: resourceID, PendingDelete: token}
		if entry == nil {
			_, err = s.save(ctx, key, next, database.WithCreateOnly())
		} else {
			if entry.Deletable() {
				next.Owned = entry.Owned
			}
			_, err = s.save(ctx, key, next, database.WithETag(etag))
		}
		if err == nil {
			return token.ID, nil
		}
		if !retryable(err) {
			return "", err
		}
	}
	return "", fmt.Errorf("prepare delete %s: %w", resourceID, &database.ErrConcurrency{})
}

// FinishDelete resolves exactly token after the holder's single conditional
// resource delete. nil or ErrNotFound means the old incarnation is gone.
// ErrConcurrency must mean a definitive ETag mismatch with no resource write;
// only then may an uncontested owner be restored. All other errors fail closed.
// An expired/reclaimed lease or revoked record also leaves the entry pending.
// Success is saved on the operation before inventory removal, so a crash after
// that write permits completion replay without another delete. The live holder
// can still publish its optional result through CompleteOperation.
func (s *Store) FinishDelete(ctx context.Context, envelope model.Envelope, component string, attempt model.Attempt, resourceID, token string, deleteErr error) error {
	w, err := s.checkHolderMutation(ctx, envelope, component, attempt, resourceID, true, false)
	if err != nil {
		return err
	}
	return s.finishDelete(ctx, resourceID, token, &w.holder, attempt, deleteErr)
}

// FinishUnrecordedDelete completes a trusted, unrecorded delete using the exact
// token from PrepareUnrecordedDelete and the same outcome rules as FinishDelete.
// It cannot finish a holder's preparation.
func (s *Store) FinishUnrecordedDelete(ctx context.Context, resourceID, token string, deleteErr error) error {
	return s.finishDelete(ctx, resourceID, token, nil, model.Attempt{}, deleteErr)
}

// attempt is the holder's presented attempt, including its lease proof, which
// the proof-free pending token cannot supply.
func (s *Store) finishDelete(ctx context.Context, resourceID, token string, holder *model.InventoryHolder, attempt model.Attempt, deleteErr error) error {
	if deleteErr != nil && !errors.Is(deleteErr, &database.ErrNotFound{}) && !errors.Is(deleteErr, &database.ErrConcurrency{}) {
		return fmt.Errorf("%w: %w", ErrDeleteOutcomeUnknown, deleteErr)
	}
	key, err := model.OwnedOutputKey(resourceID)
	if err != nil {
		return err
	}
	for range cancelAttempts {
		entry, etag, err := s.readEntry(ctx, resourceID)
		if err != nil {
			return err
		}
		if entry == nil || entry.PendingDelete == nil || entry.PendingDelete.ID != token {
			return ErrDeleteNotPrepared
		}
		p := entry.PendingDelete.Holder
		if (p == nil) != (holder == nil) || (p != nil && !p.SameAttempt(*holder)) {
			return ErrDeleteNotPrepared
		}
		if holder != nil && (deleteErr == nil || errors.Is(deleteErr, &database.ErrNotFound{})) {
			if err := s.recordFinishedDelete(ctx, *entry.PendingDelete, attempt); err != nil {
				return err
			}
		}
		if errors.Is(deleteErr, &database.ErrConcurrency{}) && entry.Owned != nil {
			next := model.InventoryEntry{ID: entry.ID, ResourceID: resourceID, Owned: entry.Owned}
			_, err = s.save(ctx, key, next, database.WithETag(etag))
		} else {
			err = s.db.Delete(ctx, key, database.WithETag(etag))
		}
		if err == nil || !retryable(err) {
			return err
		}
	}
	return fmt.Errorf("finish delete %s: %w", resourceID, &database.ErrConcurrency{})
}

// Persist success before dropping inventory. A failure leaves the preparation
// fenced; a crash after this write can replay completion even if removal failed
// or another create replaced the inventory. No executable lease is issued.
func (s *Store) recordFinishedDelete(ctx context.Context, token model.PendingDelete, attempt model.Attempt) error {
	_, err := retryChanged(func() (struct{}, error) { return struct{}{}, s.recordFinishedDeleteOnce(ctx, token, attempt) })
	return err
}

func (s *Store) recordFinishedDeleteOnce(ctx context.Context, token model.PendingDelete, attempt model.Attempt) error {
	holder := token.Holder
	read, err := s.GetOperation(ctx, holder.RecordID, holder.OperationID)
	if err != nil {
		return err
	}
	op := read.Operation
	if err := s.checkHolderAuthority(ctx, read.Record, op, holder.Component); err != nil {
		return err
	}
	if attempt.ID != holder.AttemptID || attempt.Generation != holder.Generation {
		return ErrDeleteNotPrepared
	}
	if err := checkHolder(op, holder.Component, attempt); err != nil {
		return err
	}
	if !op.Lease.HeldBy(holder.Component, attempt, s.now().UTC()) {
		return ErrNotLeaseHolder
	}
	if op.FinishedDelete != nil {
		if op.FinishedDelete.ID != token.ID {
			return ErrDeleteNotPrepared
		}
		return nil
	}
	op.FinishedDelete = &token
	_, err = s.saveHeld(ctx, read)
	return err
}

// outputAttribution returns the application and environment an owned output
// belongs to. See RecordOwnedOutput.
func outputAttribution(approval model.Approval, resourceID string, scope model.OutputScope) (string, string) {
	application, environment := approval.Application, approval.Environment
	applications, environments := approval.ApplicationIDs(), approval.EnvironmentIDs()
	for _, candidate := range []string{scope.Application, resourceID} {
		if id := approvedID(applications, candidate); id != "" {
			application = id
		}
	}
	for _, candidate := range []string{scope.Environment, resourceID} {
		if id := approvedID(environments, candidate); id != "" {
			environment = id
		}
	}
	return application, environment
}

// approvedID returns the member of ids that is id, in its approved form.
func approvedID(ids []string, id string) string {
	if id == "" {
		return ""
	}
	for _, candidate := range ids {
		if model.SameID(candidate, id) {
			return candidate
		}
	}
	return ""
}
