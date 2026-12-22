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
	"time"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
)

// Cleanup performs one retryable pass. It first completes interrupted
// cascades: it ends every active nested record whose ancestor ended, expired,
// is missing or is invalid, cancels open operations of every
// record that is no longer effectively active, and revokes the nested record
// of every failed or cancelled nested deployment. It then deletes operations
// before records. Orphaned operations from interrupted creation or a concurrent
// record deletion are removed on the next pass. A nested record outlives a
// deleted parent only as a denied record, since readers fail closed on a
// missing ancestor. Each scan collects due rows across bounded pages before
// deleting them. Scheduling belongs to the UCP host.
func (s *Store) Cleanup(ctx context.Context) error {
	if err := s.recoverCascades(ctx); err != nil {
		return err
	}
	now := s.now().UTC()
	operationErr := s.sweep(ctx, model.OperationType, func(obj database.Object) (bool, error) {
		var op struct {
			ID       string `json:"operationId"`
			RecordID string `json:"recordId"`
		}
		if err := obj.As(&op); err != nil {
			return false, &cleanupRowError{err: fmt.Errorf("decode cleanup operation: %w", err)}
		}
		key, err := model.OperationKey(op.ID)
		if err != nil || key != obj.ID {
			return false, &cleanupRowError{err: invalid("invalid cleanup operation identity")}
		}
		if _, err := model.RecordKey(op.RecordID); err != nil {
			return false, &cleanupRowError{err: err}
		}
		r, _, err := s.GetRecord(ctx, op.RecordID)
		if errors.Is(err, &database.ErrNotFound{}) {
			return true, nil
		}
		if err != nil {
			if errors.Is(err, &database.ErrInvalid{}) {
				return false, &cleanupRowError{err: err}
			}
			return false, err
		}
		due, err := cleanupDue(r, now)
		if err != nil {
			return false, &cleanupRowError{err: err}
		}
		return due, nil
	})
	var rowErrors *cleanupRowError
	if operationErr != nil && !errors.As(operationErr, &rowErrors) {
		return operationErr
	}
	// A deployment approval goes with its record. A claim that races the
	// delete fails its conditional write and creates the key again.
	approvalErr := s.sweep(ctx, deploymentApprovalType, func(obj database.Object) (bool, error) {
		var a deploymentApproval
		if err := obj.As(&a); err != nil {
			return false, &cleanupRowError{err: fmt.Errorf("decode cleanup deployment approval: %w", err)}
		}
		key, err := a.key()
		if err != nil || key != obj.ID {
			return false, &cleanupRowError{err: invalid("invalid cleanup deployment approval identity")}
		}
		r, _, err := s.GetRecord(ctx, a.RecordID)
		if errors.Is(err, &database.ErrNotFound{}) {
			return true, nil
		}
		if err != nil {
			if errors.Is(err, &database.ErrInvalid{}) {
				return false, &cleanupRowError{err: err}
			}
			return false, err
		}
		due, err := cleanupDue(r, now)
		if err != nil {
			return false, &cleanupRowError{err: err}
		}
		return due, nil
	})
	if approvalErr != nil && !errors.As(approvalErr, &rowErrors) {
		return errors.Join(operationErr, approvalErr)
	}
	// A status path index entry goes with its record.
	statusErr := s.sweep(ctx, callbackStatusType, func(obj database.Object) (bool, error) {
		var c callbackStatus
		if err := obj.As(&c); err != nil {
			return false, &cleanupRowError{err: fmt.Errorf("decode cleanup callback status path: %w", err)}
		}
		key, err := c.key()
		if err != nil || key != obj.ID {
			return false, &cleanupRowError{err: invalid("invalid cleanup callback status path identity")}
		}
		r, _, err := s.GetRecord(ctx, c.RecordID)
		if errors.Is(err, &database.ErrNotFound{}) {
			return true, nil
		}
		if err != nil {
			if errors.Is(err, &database.ErrInvalid{}) {
				return false, &cleanupRowError{err: err}
			}
			return false, err
		}
		due, err := cleanupDue(r, now)
		if err != nil {
			return false, &cleanupRowError{err: err}
		}
		return due, nil
	})
	if statusErr != nil && !errors.As(statusErr, &rowErrors) {
		return errors.Join(operationErr, approvalErr, statusErr)
	}
	// A read's pinned outputs go with their record.
	readErr := s.sweep(ctx, readOutputsType, func(obj database.Object) (bool, error) {
		var o readOutputs
		if err := obj.As(&o); err != nil {
			return false, &cleanupRowError{err: fmt.Errorf("decode cleanup read outputs: %w", err)}
		}
		key, err := o.key()
		if err != nil || key != obj.ID {
			return false, &cleanupRowError{err: invalid("invalid cleanup read outputs identity")}
		}
		r, _, err := s.GetRecord(ctx, o.RecordID)
		if errors.Is(err, &database.ErrNotFound{}) {
			return true, nil
		}
		if err != nil {
			if errors.Is(err, &database.ErrInvalid{}) {
				return false, &cleanupRowError{err: err}
			}
			return false, err
		}
		due, err := cleanupDue(r, now)
		if err != nil {
			return false, &cleanupRowError{err: err}
		}
		return due, nil
	})
	if readErr != nil && !errors.As(readErr, &rowErrors) {
		return errors.Join(operationErr, approvalErr, statusErr, readErr)
	}
	recordErr := s.sweep(ctx, model.RecordType, func(obj database.Object) (bool, error) {
		var r model.Record
		if err := obj.As(&r); err != nil {
			return false, &cleanupRowError{err: fmt.Errorf("decode cleanup record: %w", err)}
		}
		key, err := model.RecordKey(r.ID)
		if err != nil || key != obj.ID {
			return false, &cleanupRowError{err: invalid("invalid cleanup record identity")}
		}
		due, err := cleanupDue(&r, now)
		if err != nil {
			return false, &cleanupRowError{err: err}
		}
		return due, nil
	})
	return errors.Join(operationErr, approvalErr, statusErr, readErr, recordErr)
}

// Only malformed row data is recoverable within a pass; listing and storage
// failures still stop it so records are not deleted after failed operation writes.
type cleanupRowError struct{ err error }

func (e *cleanupRowError) Error() string { return e.err.Error() }
func (e *cleanupRowError) Unwrap() error { return e.err }

// sweep deletes every object of kind that due selects. It collects the due
// objects from every page first and deletes each by its read ETag. A pass that
// continues in a newer snapshot can return an object again with the same ETag,
// for example after a migration moved it to a later name; it is deleted once.
func (s *Store) sweep(ctx context.Context, kind string, due func(database.Object) (bool, error)) error {
	type version struct{ id, etag string }
	var remove []database.Object
	queued := map[version]bool{}
	var rowErrors []error
	if err := s.each(ctx, kind, func(obj database.Object) error {
		if queued[version{obj.ID, obj.ETag}] {
			return nil
		}
		ok, err := due(obj)
		var rowErr *cleanupRowError
		if errors.As(err, &rowErr) {
			rowErrors = append(rowErrors, fmt.Errorf("cleanup row %s: %w", obj.ID, rowErr.err))
			return nil
		}
		if err != nil {
			return err
		}
		if ok {
			queued[version{obj.ID, obj.ETag}] = true
			remove = append(remove, obj)
		}
		return nil
	}); err != nil {
		return errors.Join(append(rowErrors, err)...)
	}
	for _, obj := range remove {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(rowErrors, err)...)
		}
		if err := s.remove(ctx, obj); err != nil {
			return errors.Join(append(rowErrors, err)...)
		}
	}
	if len(rowErrors) != 0 {
		return &cleanupRowError{err: errors.Join(rowErrors...)}
	}
	return nil
}

// recoverCascades ends active nested records whose ancestors no longer grant
// anything, then cancels open operations of records that are not effectively
// active, and revokes the nested record of each failed or cancelled nested
// deployment. Each scan collects work first and writes after it finishes.
func (s *Store) recoverCascades(ctx context.Context) error {
	now := s.now()
	var orphaned []string
	if err := s.each(ctx, model.RecordType, func(obj database.Object) error {
		var r model.Record
		if err := obj.As(&r); err != nil {
			// The retention sweep reports malformed rows by storage key.
			return nil
		}
		if !r.Active(now) || r.Approval.ParentRecordID == "" {
			return nil
		}
		_, err := model.CheckAncestors(ctx, s, &r, now)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, model.ErrParentNotActive), errors.Is(err, &database.ErrInvalid{}):
			orphaned = append(orphaned, r.ID)
			return nil
		default:
			return err
		}
	}); err != nil {
		return err
	}
	for _, id := range orphaned {
		if _, err := s.endInheritedRecord(ctx, id); err != nil && !errors.Is(err, &database.ErrNotFound{}) {
			return err
		}
	}
	type open struct{ recordID, operationID string }
	var cancel []open
	var failed []model.Operation
	if err := s.each(ctx, model.OperationType, func(obj database.Object) error {
		var op struct {
			ID             string                `json:"operationId"`
			RecordID       string                `json:"recordId"`
			Status         model.OperationStatus `json:"status"`
			NestedRecordID string                `json:"nestedRecordId"`
		}
		if err := obj.As(&op); err != nil {
			return nil
		}
		if (model.Operation{Status: op.Status}).Final() {
			// A failed nested deployment whose revocation was interrupted.
			if op.NestedRecordID != "" && op.Status != model.OperationSucceeded {
				failed = append(failed, model.Operation{ID: op.ID, Status: op.Status, NestedRecordID: op.NestedRecordID})
			}
			return nil
		}
		r, _, err := s.GetRecord(ctx, op.RecordID)
		if errors.Is(err, &database.ErrNotFound{}) || errors.Is(err, &database.ErrInvalid{}) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = s.checkEffective(ctx, r)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, ErrNotActive), errors.Is(err, &database.ErrInvalid{}):
			cancel = append(cancel, open{op.RecordID, op.ID})
			return nil
		default:
			return err
		}
	}); err != nil {
		return err
	}
	for _, c := range cancel {
		if err := s.cancelOperation(ctx, c.recordID, c.operationID); err != nil && !errors.Is(err, &database.ErrNotFound{}) {
			return err
		}
	}
	for i := range failed {
		if err := s.endFailedNested(ctx, &failed[i]); err != nil && !errors.Is(err, &database.ErrNotFound{}) {
			return err
		}
	}
	return nil
}

func cleanupDue(r *model.Record, now time.Time) (bool, error) {
	if r.ExpiresAt.IsZero() {
		return false, invalid("execution record has no expiry")
	}
	end := r.ExpiresAt
	switch r.Status {
	case model.RecordActive:
	case model.RecordClosed, model.RecordRevoked, model.RecordExpired:
		if r.EndedAt == nil || r.EndedAt.IsZero() {
			return false, invalid("terminal execution record has no end time")
		}
		if r.EndedAt.Before(end) {
			end = *r.EndedAt
		}
	default:
		return false, invalid("unknown execution record status")
	}
	return !now.Before(end.Add(Retention)), nil
}

func (s *Store) remove(ctx context.Context, obj database.Object) error {
	if obj.ETag == "" {
		return invalid("execution cleanup requires an ETag")
	}
	if err := s.db.Delete(ctx, obj.ID, database.WithETag(obj.ETag)); err != nil {
		return fmt.Errorf("delete execution state: %w", err)
	}
	return nil
}

func (s *Store) each(ctx context.Context, kind string, visit func(database.Object) error) error {
	token := ""
	var rowErrors []error
	for {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(rowErrors, err)...)
		}
		page, err := s.db.Query(ctx, database.Query{RootScope: model.RootScope, ResourceType: kind},
			database.WithPaginationToken(token), database.WithMaxQueryItemCount(100), database.WithSweepPaging())
		if err != nil {
			return errors.Join(append(rowErrors, fmt.Errorf("query execution state: %w", err))...)
		}

		for _, obj := range page.Items {
			if err := ctx.Err(); err != nil {
				return errors.Join(append(rowErrors, err)...)
			}
			if err := visit(obj); err != nil {
				var rowErr *cleanupRowError
				if !errors.As(err, &rowErr) {
					return errors.Join(append(rowErrors, err)...)
				}
				rowErrors = append(rowErrors, fmt.Errorf("cleanup row %s: %w", obj.ID, rowErr.err))
			}
		}
		if page.PaginationToken == "" {
			if len(rowErrors) != 0 {
				return &cleanupRowError{err: errors.Join(rowErrors...)}
			}
			return nil
		}
		if page.PaginationToken == token {
			return invalid("execution cleanup pagination did not advance")
		}
		token = page.PaginationToken
	}
}
