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
	"time"

	"github.com/google/uuid"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
)

// CreateNestedRecord stores approval as a narrowed child of parentID. The
// caller must already have authorized the request: the verified caller is the
// parent's submitter and the user still holds the child's permissions. The
// store checks what it can from storage alone: the parent's ETag, that the
// parent and every ancestor are active, the nesting depth and that approval
// narrows the parent (model.ValidateNarrowing). A zero expiresAt inherits the
// parent's expiry; a later one is rejected.
//
// The parent is rechecked after the child is saved. If the parent ended in
// between, the child is ended with the parent's status and an error is
// returned. Readers deny such a child regardless, because they check every
// ancestor.
func (s *Store) CreateNestedRecord(ctx context.Context, parentID, parentETag string, approval model.Approval, expiresAt time.Time) (*model.Record, string, error) {
	if approval.ParentRecordID == "" || approval.ParentRecordID != parentID {
		return nil, "", invalid("nested record must name its parent")
	}
	if err := validateApproval(approval); err != nil {
		return nil, "", err
	}
	parent, err := s.activeParent(ctx, parentID, parentETag)
	if err != nil {
		return nil, "", err
	}
	now := s.now().UTC()
	if expiresAt.IsZero() {
		expiresAt = parent.ExpiresAt
	}
	expiresAt = expiresAt.UTC()
	if !expiresAt.After(now) {
		return nil, "", invalid("execution expiry must be in the future")
	}
	if err := model.ValidateNarrowing(parent, approval, expiresAt); err != nil {
		return nil, "", err
	}
	// A child inherits its parent's policy generation, so advancing the
	// generation retires the whole tree.
	r := &model.Record{ID: uuid.NewString(), Approval: approval, CreatedAt: now, ExpiresAt: expiresAt, Status: model.RecordActive,
		PolicyGeneration: parent.PolicyGeneration}
	key, err := model.RecordKey(r.ID)
	if err != nil {
		return nil, "", err
	}
	etag, err := s.save(ctx, key, r, database.WithCreateOnly())
	if err != nil {
		return nil, "", err
	}
	if _, err := s.activeParent(ctx, parentID, parentETag); err != nil {
		// The parent ended or changed while the child was saved, so its
		// cascade may have missed the child. End the child here; a failure
		// leaves it for the cleanup pass, and readers deny it either way.
		if endErr := s.abandon(ctx, r); endErr != nil {
			err = errors.Join(err, endErr)
		}
		return nil, "", fmt.Errorf("nested record persisted but parent revalidation failed: %w", err)
	}
	return r, etag, nil
}

// abandon ends a just-created nested record whose parent failed
// revalidation, with the status it would inherit, or revoked if the parent is
// still active but changed or could not be read.
func (s *Store) abandon(ctx context.Context, r *model.Record) error {
	status, err := s.inheritedStatus(ctx, r)
	if err != nil {
		status = model.RecordRevoked
	}
	_, err = s.endDescendant(ctx, r.ID, status)
	return err
}

// activeParent reads the parent and requires it and its ancestors to be
// active, a policy-bound parent to carry the current policy generation, its
// ETag to equal etag and room for one more level.
func (s *Store) activeParent(ctx context.Context, id, etag string) (*model.Record, error) {
	parent, current, err := s.GetRecord(ctx, id)
	if err != nil {
		return nil, err
	}
	depth, err := s.checkEffective(ctx, parent)
	if err != nil {
		return nil, err
	}
	if err := s.checkPolicyGeneration(ctx, parent); err != nil {
		return nil, err
	}
	if err := matchETag(etag, current); err != nil {
		return nil, err
	}
	if depth+1 > model.MaxNestingDepth {
		return nil, invalid("execution record nesting is too deep")
	}
	return parent, nil
}

// checkEffective requires record and every ancestor to be active and returns
// the number of ancestors. An inactive record or ancestor returns ErrNotActive;
// an invalid chain and read failures are returned as errors.
func (s *Store) checkEffective(ctx context.Context, record *model.Record) (int, error) {
	now := s.now()
	if !record.Active(now) {
		return 0, ErrNotActive
	}
	depth, err := model.CheckAncestors(ctx, s, record, now)
	if errors.Is(err, model.ErrParentNotActive) {
		return 0, fmt.Errorf("%w: %w", ErrNotActive, err)
	}
	return depth, err
}

// CascadeEnd completes the end of a record that is no longer effectively
// active: it ends every active descendant, then cancels the open operations of
// the record and of every descendant. A record that is still active but whose
// ancestor ended is first ended itself. Descendants take the nearest ended
// ancestor's status: closed, revoked or expired; a missing ancestor revokes.
// It is idempotent and safe to retry after a partial failure, including after
// a restart. Cleanup recovers interrupted cascades through a separate batch pass.
//
// A descendant created concurrently may be missed; its creator rechecks the
// parent and ends it, and every reader checks ancestors, so it never grants
// anything.
func (s *Store) CascadeEnd(ctx context.Context, recordID string) error {
	return s.endInherited(ctx, recordID)
}

func (s *Store) endInherited(ctx context.Context, recordID string) error {
	status, err := s.endInheritedRecord(ctx, recordID)
	if err != nil {
		return err
	}
	return s.cascade(ctx, recordID, status)
}

// endInheritedRecord ends only this record; recovery batches descendant endings
// and operation cancellation into their own inventories.
func (s *Store) endInheritedRecord(ctx context.Context, recordID string) (model.RecordStatus, error) {
	for range cancelAttempts {
		r, etag, err := s.GetRecord(ctx, recordID)
		if err != nil {
			return "", err
		}
		status, err := s.inheritedStatus(ctx, r)
		if err != nil {
			return "", err
		}
		if r.Status != model.RecordActive {
			return status, nil
		}
		status, err = s.endActive(ctx, r.ID, etag, status)
		if !errors.Is(err, &database.ErrConcurrency{}) {
			return status, err
		}
	}
	return "", fmt.Errorf("end inherited execution record %s: %w", recordID, &database.ErrConcurrency{})
}

// inheritedStatus returns the terminal status a record and its descendants
// end with. An active record that is still effectively active is an error.
func (s *Store) inheritedStatus(ctx context.Context, r *model.Record) (model.RecordStatus, error) {
	now := s.now()
	switch {
	case r.Status != model.RecordActive:
		return r.Status, nil
	case !now.Before(r.ExpiresAt):
		return model.RecordExpired, nil
	}
	_, err := model.CheckAncestors(ctx, s, r, now)
	var inactive *model.ParentNotActiveError
	switch {
	case err == nil:
		return "", invalid("an effectively active execution record is not ended")
	case errors.As(err, &inactive):
		return cascadeStatus(inactive.Status), nil
	case errors.Is(err, &database.ErrInvalid{}):
		// An invalid chain grants nothing; ending it fails closed.
		return model.RecordRevoked, nil
	default:
		return "", err
	}
}

// cascadeStatus maps an ancestor's stored status to its descendants' status.
// An ancestor that is stored active is past its expiry.
func cascadeStatus(status model.RecordStatus) model.RecordStatus {
	switch status {
	case model.RecordClosed, model.RecordRevoked, model.RecordExpired:
		return status
	case model.RecordActive:
		return model.RecordExpired
	default:
		return model.RecordRevoked
	}
}

// cascade ends recordID's active descendants with their branch's status and cancels the
// open operations of recordID and every descendant. Records and operations are
// each scanned once in bounded pages. Every step is attempted; malformed rows are
// reported by storage key and errors are joined.
func (s *Store) cascade(ctx context.Context, recordID string, status model.RecordStatus) error {
	children := map[string][]string{}
	var errs []error
	if err := s.each(ctx, model.RecordType, func(obj database.Object) error {
		var ref struct {
			ID       string `json:"recordId"`
			Approval struct {
				ParentRecordID string `json:"parentRecordId"`
			} `json:"approval"`
		}
		if err := obj.As(&ref); err != nil {
			return &cleanupRowError{err: fmt.Errorf("decode execution record: %w", err)}
		}
		if ref.Approval.ParentRecordID != "" {
			children[ref.Approval.ParentRecordID] = append(children[ref.Approval.ParentRecordID], ref.ID)
		}
		return nil
	}); err != nil {
		var rowErr *cleanupRowError
		if !errors.As(err, &rowErr) {
			return err
		}
		errs = append(errs, err)
	}
	ended := []string{recordID}
	statuses := map[string]model.RecordStatus{recordID: status}
	level := []string{recordID}
	for depth := 0; len(level) > 0; depth++ {
		if depth > model.MaxNestingDepth {
			errs = append(errs, invalid("execution record nesting is too deep"))
			break
		}
		var next []string
		for _, parent := range level {
			for _, child := range children[parent] {
				if slices.Contains(ended, child) {
					continue
				}
				ended = append(ended, child)
				next = append(next, child)
				// If a parent write failed, do not guess its branch's final
				// status. Still traverse the subtree to cancel its operations.
				if statuses[parent] == "" {
					continue
				}
				childStatus, err := s.endDescendant(ctx, child, statuses[parent])
				if err != nil {
					errs = append(errs, err)
				} else {
					statuses[child] = childStatus
				}
			}
		}
		level = next
	}
	errs = append(errs, s.each(ctx, model.OperationType, func(obj database.Object) error {
		var ref struct {
			ID       string `json:"operationId"`
			RecordID string `json:"recordId"`
		}
		if err := obj.As(&ref); err != nil {
			return &cleanupRowError{err: fmt.Errorf("decode execution operation: %w", err)}
		}
		if !slices.Contains(ended, ref.RecordID) {
			return nil
		}
		key, err := model.OperationKey(ref.ID)
		if err != nil || key != obj.ID {
			return &cleanupRowError{err: invalid("invalid cancellation operation identity")}
		}
		if err := s.cancelOperation(ctx, ref.RecordID, ref.ID); err != nil {
			errs = append(errs, err)
		}
		return nil
	}))
	return errors.Join(errs...)
}

// endDescendant ends an active descendant, retrying a concurrent write. A
// descendant that is already ended is left unchanged; an ended record is final.
func (s *Store) endDescendant(ctx context.Context, id string, status model.RecordStatus) (model.RecordStatus, error) {
	for range cancelAttempts {
		r, etag, err := s.GetRecord(ctx, id)
		if errors.Is(err, &database.ErrNotFound{}) {
			return model.RecordRevoked, nil
		}
		if err != nil {
			return "", err
		}
		if r.Status != model.RecordActive {
			return r.Status, nil
		}
		written, err := s.endActive(ctx, id, etag, status)
		if !errors.Is(err, &database.ErrConcurrency{}) {
			return written, err
		}
	}
	return "", fmt.Errorf("end nested execution record %s: %w", id, &database.ErrConcurrency{})
}

// endActive writes the terminal status of an active record. A record past its
// expiry always ends expired at its expiry. A cascade never marks a record
// expired before its own expiry; it revokes it instead.
func (s *Store) endActive(ctx context.Context, id, etag string, status model.RecordStatus) (model.RecordStatus, error) {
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
	now := s.now().UTC()
	if status == model.RecordExpired && now.Before(r.ExpiresAt) {
		status = model.RecordRevoked
	}
	_, err = s.writeEnd(ctx, r, etag, status, now)
	return r.Status, err
}
