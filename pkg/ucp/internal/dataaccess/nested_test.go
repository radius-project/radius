// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"errors"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
)

func nestedServiceFixture(t *testing.T) (*serviceFixture, string) {
	t.Helper()
	f := newServiceFixture(t, "PUT")
	parent, etag, err := f.store.GetRecord(t.Context(), f.env.RecordID)
	require.NoError(t, err)
	rootID := parent.ID
	for range 2 {
		approval := parent.Approval
		approval.ParentRecordID = parent.ID
		parent, etag, err = f.store.CreateNestedRecord(t.Context(), parent.ID, etag, approval, parent.ExpiresAt)
		require.NoError(t, err)
	}
	f.startOperation(t, parent.ID, etag, resourceID)
	return f, rootID
}

func editAncestor(t *testing.T, f *serviceFixture, id string, edit func(*model.Record)) {
	t.Helper()
	record, etag, err := f.store.GetRecord(t.Context(), id)
	require.NoError(t, err)
	edit(record)
	key, err := model.RecordKey(id)
	require.NoError(t, err)
	require.NoError(t, f.authority.Save(t.Context(), &database.Object{
		Metadata: database.Metadata{ID: key}, Data: record,
	}, database.WithETag(etag)))
}

// endAncestorWithoutCascade models a process stopping after the ancestor write:
// the nested record and operation remain locally active.
func endAncestorWithoutCascade(t *testing.T, f *serviceFixture, id string, status model.RecordStatus) {
	t.Helper()
	editAncestor(t, f, id, func(record *model.Record) {
		now := f.now
		record.Status, record.EndedAt = status, &now
	})
}

type ancestorUnavailableReader struct{ model.Reader }

func (r ancestorUnavailableReader) GetRecord(context.Context, string) (*model.Record, string, error) {
	return nil, "", errors.New("ancestor store unavailable")
}

func TestServiceNestedAuthorityChecksEachCall(t *testing.T) {
	for _, tt := range []struct {
		name string
		code string
		edit func(*testing.T, *serviceFixture, string)
	}{
		{"revoked ancestor", v1.CodeExecutionRecordNotActive, func(t *testing.T, f *serviceFixture, root string) {
			endAncestorWithoutCascade(t, f, root, model.RecordRevoked)
		}},
		{"closed ancestor", v1.CodeExecutionRecordNotActive, func(t *testing.T, f *serviceFixture, root string) {
			endAncestorWithoutCascade(t, f, root, model.RecordClosed)
		}},
		{"expired ancestor", v1.CodeExecutionRecordNotActive, func(t *testing.T, f *serviceFixture, root string) {
			endAncestorWithoutCascade(t, f, root, model.RecordExpired)
		}},
		{"missing ancestor", v1.CodeExecutionRecordNotActive, func(t *testing.T, f *serviceFixture, root string) {
			key, err := model.RecordKey(root)
			require.NoError(t, err)
			require.NoError(t, f.authority.Delete(t.Context(), key))
		}},
		{"scope corruption", v1.CodeGrantScopeExceeded, func(t *testing.T, f *serviceFixture, root string) {
			editAncestor(t, f, root, func(record *model.Record) { record.Approval.Bounds[0].Target = resourceID + "2" })
		}},
		{"subject corruption", v1.CodeGrantScopeExceeded, func(t *testing.T, f *serviceFixture, root string) {
			editAncestor(t, f, root, func(record *model.Record) { record.Approval.Subject = "different-user" })
		}},
		{"ancestor cycle", v1.CodeGrantScopeExceeded, func(t *testing.T, f *serviceFixture, root string) {
			editAncestor(t, f, root, func(record *model.Record) { record.Approval.ParentRecordID = f.env.RecordID })
		}},
		{"ancestor unavailable", v1.CodeAuthorizationUnavailable, func(t *testing.T, f *serviceFixture, root string) {
			f.options.Reader = ancestorUnavailableReader{Reader: f.reader}
			var err error
			f.service, err = NewService(f.options)
			require.NoError(t, err)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, root := nestedServiceFixture(t)
			f.seedStatus(t)
			obj := &database.Object{Metadata: database.Metadata{ID: resourceID}, Data: map[string]any{"output": true}}
			require.NoError(t, f.db.Client.Save(t.Context(), obj))
			require.NoError(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, obj, database.WithETag(obj.ETag)))
			require.NoError(t, f.service.UpdateProvisioningState(f.ctx, f.env, f.attempt, f.work, resourceID, v1.ProvisioningStateUpdating))
			require.NoError(t, f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{State: v1.ProvisioningStateUpdating}))
			before, err := f.db.Get(t.Context(), resourceID)
			require.NoError(t, err)
			saves := f.db.saves
			tt.edit(t, f, root)
			for _, err := range []error{
				f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, obj),
				f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, resourceID),
				f.service.UpdateProvisioningState(f.ctx, f.env, f.attempt, f.work, resourceID, v1.ProvisioningStateFailed),
				f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{State: v1.ProvisioningStateFailed}),
			} {
				denialCode(t, err, tt.code)
			}
			require.Equal(t, saves, f.db.saves)
			after, err := f.db.Get(t.Context(), resourceID)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestServiceNestedAdmissionAllowsCompletionThenDenies(t *testing.T) {
	for _, cascade := range []bool{false, true} {
		t.Run(map[bool]string{false: "ancestor ended before cascade", true: "full revocation cascade"}[cascade], func(t *testing.T) {
			f, root := nestedServiceFixture(t)
			f.db.beforeSave = func() {
				f.db.beforeSave = nil
				if cascade {
					_, etag, err := f.store.GetRecord(t.Context(), root)
					require.NoError(t, err)
					_, err = f.store.EndRecord(t.Context(), root, etag, model.RecordRevoked)
					require.NoError(t, err)
				} else {
					endAncestorWithoutCascade(t, f, root, model.RecordRevoked)
				}
			}
			obj := &database.Object{Metadata: database.Metadata{ID: resourceID}, Data: map[string]any{"admitted": true}}
			require.NoError(t, f.db.Client.Save(t.Context(), obj))
			require.NoError(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, obj, database.WithETag(obj.ETag)))
			second, err := NewService(f.options)
			require.NoError(t, err)
			denialCode(t, second.SaveResource(f.ctx, f.env, f.attempt, f.work, obj), v1.CodeExecutionRecordNotActive)
			require.Equal(t, 1, f.db.saves)
			stored, err := f.db.Get(t.Context(), resourceID)
			require.NoError(t, err)
			var output map[string]any
			require.NoError(t, stored.As(&output))
			require.Equal(t, true, output["admitted"])
		})
	}
}
