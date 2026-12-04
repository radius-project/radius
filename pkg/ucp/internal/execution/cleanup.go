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

// Cleanup performs one retryable pass, deleting operations before records.
// Orphaned operations from interrupted creation or a concurrent record deletion
// are removed on the next pass. Scheduling belongs to the UCP host.
func (s *Store) Cleanup(ctx context.Context) error {
	now := s.now().UTC()
	operationErr := s.each(ctx, model.OperationType, func(obj database.Object) error {
		var op struct {
			ID       string `json:"operationId"`
			RecordID string `json:"recordId"`
		}
		if err := obj.As(&op); err != nil {
			return &cleanupRowError{err: fmt.Errorf("decode cleanup operation: %w", err)}
		}
		key, err := model.OperationKey(op.ID)
		if err != nil || key != obj.ID {
			return &cleanupRowError{err: invalid("invalid cleanup operation identity")}
		}
		if _, err := model.RecordKey(op.RecordID); err != nil {
			return &cleanupRowError{err: err}
		}
		r, _, err := s.GetRecord(ctx, op.RecordID)
		if errors.Is(err, &database.ErrNotFound{}) {
			return s.remove(ctx, obj)
		}
		if err != nil {
			if errors.Is(err, &database.ErrInvalid{}) {
				return &cleanupRowError{err: err}
			}
			return err
		}
		due, err := cleanupDue(r, now)
		if err != nil {
			return &cleanupRowError{err: err}
		}
		if !due {
			return nil
		}
		return s.remove(ctx, obj)
	})
	var rowErrors *cleanupRowError
	if operationErr != nil && !errors.As(operationErr, &rowErrors) {
		return operationErr
	}
	recordErr := s.each(ctx, model.RecordType, func(obj database.Object) error {
		var r model.Record
		if err := obj.As(&r); err != nil {
			return &cleanupRowError{err: fmt.Errorf("decode cleanup record: %w", err)}
		}
		key, err := model.RecordKey(r.ID)
		if err != nil || key != obj.ID {
			return &cleanupRowError{err: invalid("invalid cleanup record identity")}
		}
		due, err := cleanupDue(&r, now)
		if err != nil {
			return &cleanupRowError{err: err}
		}
		if !due {
			return nil
		}
		return s.remove(ctx, obj)
	})
	return errors.Join(operationErr, recordErr)
}

// Only malformed row data is recoverable within a pass; listing and storage
// failures still stop it so records are not deleted after failed operation writes.
type cleanupRowError struct{ err error }

func (e *cleanupRowError) Error() string { return e.err.Error() }
func (e *cleanupRowError) Unwrap() error { return e.err }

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
