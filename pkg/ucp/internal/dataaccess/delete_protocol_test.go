// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	wire "github.com/radius-project/radius/pkg/ucp/dataaccess"
	executionstore "github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/stretchr/testify/require"
)

func seedDeleteTarget(t *testing.T, f *serviceFixture) *database.Object {
	t.Helper()
	obj := &database.Object{Metadata: database.Metadata{ID: f.work.ResourceID}, Data: map[string]any{"provisioningState": "Deleting"}}
	require.NoError(t, f.db.Client.Save(t.Context(), obj, database.WithCreateOnly()))
	return obj
}

func requireNoInventoryEntry(t *testing.T, f *serviceFixture) {
	t.Helper()
	_, _, err := f.store.GetInventoryEntry(t.Context(), strings.ToLower(f.work.ResourceID))
	require.ErrorIs(t, err, &database.ErrNotFound{})
}

func requirePendingDelete(t *testing.T, f *serviceFixture) *model.InventoryEntry {
	t.Helper()
	entry, _, err := f.store.GetInventoryEntry(t.Context(), strings.ToLower(f.work.ResourceID))
	require.NoError(t, err)
	require.NotNil(t, entry.PendingDelete)
	require.NotNil(t, entry.PendingDelete.Holder)
	require.Equal(t, holder, entry.PendingDelete.Holder.Component)
	return entry
}

func TestServiceDeleteProtocolPreparesBeforeAndFinishesAfter(t *testing.T) {
	t.Run("plain record", func(t *testing.T) {
		f := newServiceFixture(t, "DELETE")
		obj := seedDeleteTarget(t, f)
		f.db.beforeDelete = func() { requirePendingDelete(t, f) }
		require.NoError(t, f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID, database.WithETag(obj.ETag)))
		require.Equal(t, 1, f.db.deletes)
		requireNoInventoryEntry(t, f)
	})
	t.Run("delete-only owner", func(t *testing.T) {
		f, _ := sourceServiceFixture(t, true)
		obj := outputObject(f)
		require.NoError(t, f.db.Client.Save(t.Context(), obj))
		f.db.beforeDelete = func() {
			entry := requirePendingDelete(t, f)
			require.NotNil(t, entry.Owned, "the prepare keeps the owner it fenced")
		}
		require.NoError(t, f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID, database.WithETag(obj.ETag)))
		requireNoInventoryEntry(t, f)
	})
	t.Run("already deleted finishes and returns not found", func(t *testing.T) {
		f := newServiceFixture(t, "DELETE")
		obj := seedDeleteTarget(t, f)
		f.db.deleteErr = &database.ErrNotFound{ID: f.work.ResourceID}
		err := f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID, database.WithETag(obj.ETag))
		require.Same(t, f.db.deleteErr, err)
		requireNoInventoryEntry(t, f)
	})
	t.Run("conflict restores the owner and returns concurrency", func(t *testing.T) {
		f, _ := sourceServiceFixture(t, true)
		require.NoError(t, f.db.Client.Save(t.Context(), outputObject(f)))
		before, _, err := f.store.GetOwnedOutput(t.Context(), f.work.ResourceID)
		require.NoError(t, err)
		err = f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID, database.WithETag("stale"))
		require.ErrorIs(t, err, &database.ErrConcurrency{})
		require.NotContains(t, err.Error(), "inventory")
		after, _, err := f.store.GetOwnedOutput(t.Context(), f.work.ResourceID)
		require.NoError(t, err)
		require.Equal(t, before, after)
		entry, _, err := f.store.GetInventoryEntry(t.Context(), strings.ToLower(f.work.ResourceID))
		require.NoError(t, err)
		require.Nil(t, entry.PendingDelete)
	})
}

func TestServiceDeleteProtocolPreparationFailureDoesNotDelete(t *testing.T) {
	f, backend := sourceServiceFixture(t, true)
	obj := outputObject(f)
	require.NoError(t, f.db.Client.Save(t.Context(), obj))
	backend.failure = errors.New("inventory unavailable")
	err := f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID, database.WithETag(obj.ETag))
	require.ErrorIs(t, err, backend.failure)
	require.ErrorContains(t, err, "prepare delete inventory")
	require.Zero(t, f.db.deletes)
	_, err = f.db.Get(t.Context(), f.work.ResourceID)
	require.NoError(t, err)
}

// A finish failure after the resource delete, from lease expiry or from a lost
// holder-write race (ErrOperationChanged wrapping ErrConcurrency), must not read
// as an already-deleted success or a no-write 409.
func TestServiceDeleteProtocolSurfacesFinishFailure(t *testing.T) {
	for _, cause := range []string{"lease expiry", "holder race"} {
		for name, deleteErr := range map[string]error{"deleted": nil, "not found": &database.ErrNotFound{ID: resourceID}, "conflict": &database.ErrConcurrency{}} {
			if cause == "holder race" && name == "conflict" {
				continue
			}
			t.Run(cause+"/"+name, func(t *testing.T) {
				f := newServiceFixture(t, "DELETE")
				obj := seedDeleteTarget(t, f)
				f.db.beforeDelete = func() {
					if cause == "holder race" {
						f.authority.saveErr = &database.ErrConcurrency{}
					} else {
						f.now = f.now.Add(2 * time.Minute)
					}
				}
				f.db.deleteErr = deleteErr
				err := f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID, database.WithETag(obj.ETag))
				require.ErrorContains(t, err, "inventory finish failed")
				require.False(t, errors.Is(err, &database.ErrNotFound{}), "a finish failure must not read as an already-deleted success: %v", err)
				require.False(t, errors.Is(err, &database.ErrConcurrency{}), "a finish failure must not read as a definitive no-write conflict: %v", err)
				require.Equal(t, 1, f.db.deletes)
				f.authority.saveErr = nil
				requirePendingDelete(t, f)
			})
		}
	}
}

func TestServiceDeleteProtocolUnknownOutcomeStaysPending(t *testing.T) {
	for _, deleteErr := range []error{context.DeadlineExceeded, context.Canceled, errors.New("backend unavailable")} {
		t.Run(deleteErr.Error(), func(t *testing.T) {
			f := newServiceFixture(t, "DELETE")
			obj := seedDeleteTarget(t, f)
			f.db.deleteErr = deleteErr
			err := f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID, database.WithETag(obj.ETag))
			require.ErrorIs(t, err, deleteErr)
			require.ErrorContains(t, err, "inventory remains pending")
			require.Equal(t, 1, f.db.deletes)
			entry := requirePendingDelete(t, f)
			require.ErrorIs(t, f.store.FinishDelete(t.Context(), f.env, holder, f.attempt, strings.ToLower(f.work.ResourceID), entry.PendingDelete.ID, deleteErr),
				executionstore.ErrDeleteOutcomeUnknown)
		})
	}
}

func TestServiceDeleteProtocolFollowsComponentMode(t *testing.T) {
	// Off and dryRun skip the bracket; an unset mode fails closed to enforce.
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, ""} {
		t.Run("mode "+string(mode), func(t *testing.T) {
			f := newServiceFixture(t, "DELETE")
			f.options.ComponentMode = mode
			var err error
			f.service, err = NewService(f.options)
			require.NoError(t, err)
			obj := seedDeleteTarget(t, f)
			f.db.beforeDelete = func() {
				if mode == "" {
					requirePendingDelete(t, f)
				} else {
					requireNoInventoryEntry(t, f)
				}
			}
			require.NoError(t, f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID, database.WithETag(obj.ETag)))
			require.Equal(t, 1, f.db.deletes)
			requireNoInventoryEntry(t, f)
		})
	}
	t.Run("unknown mode is rejected", func(t *testing.T) {
		f := newServiceFixture(t, "DELETE")
		f.options.ComponentMode = "Enforce"
		_, err := NewService(f.options)
		require.ErrorContains(t, err, "component mode")
	})
}

func TestServiceCreateOwnedOutputRaceIsNotANoWriteConflict(t *testing.T) {
	f := newServiceFixture(t, "PUT")
	f.db.beforeSave = func() {
		f.authority.saveErr = &database.ErrConcurrency{}
		f.authority.deleteErr = &database.ErrConcurrency{}
	}
	obj := &database.Object{Metadata: database.Metadata{ID: f.work.ResourceID}, Data: map[string]any{"provisioningState": "Succeeded"}}
	err := f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, obj, database.WithCreateOnly())
	require.ErrorContains(t, err, "owned-output inventory failed")
	require.False(t, errors.Is(err, &database.ErrConcurrency{}), "an inventory failure after the resource save must not read as a no-write conflict: %v", err)
	saved, getErr := f.db.Client.Get(t.Context(), f.work.ResourceID)
	require.NoError(t, getErr)
	require.Equal(t, obj.ID, saved.ID)
}

func TestServiceDeleteProtocolPrepareRaceIsANoWriteConflict(t *testing.T) {
	f := newServiceFixture(t, "DELETE")
	obj := seedDeleteTarget(t, f)
	f.authority.saveErr = &database.ErrConcurrency{}
	err := f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID, database.WithETag(obj.ETag))
	require.ErrorIs(t, err, &database.ErrConcurrency{})
	require.Zero(t, f.db.deletes)
	_, getErr := f.db.Client.Get(t.Context(), f.work.ResourceID)
	require.NoError(t, getErr)
}

// The bound worker's completion after a successful delete: SetState reports
// the resource gone without a resource write, terminal status publishes, and the
// operation completes. Resource mutation and new status creation stay denied.
func TestServiceDeleteProtocolPermitsTerminalStatusAfterFinish(t *testing.T) {
	for name, deleteOnly := range map[string]bool{"plain record": false, "delete-only owner": true} {
		t.Run(name, func(t *testing.T) {
			var f *serviceFixture
			var obj *database.Object
			if deleteOnly {
				f, _ = sourceServiceFixture(t, true)
				obj = outputObject(f)
				require.NoError(t, f.db.Client.Save(t.Context(), obj))
			} else {
				f = newServiceFixture(t, "DELETE")
				obj = seedDeleteTarget(t, f)
			}
			require.NoError(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work))
			require.NoError(t, f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID, database.WithETag(obj.ETag)))
			read, err := f.store.GetOperation(t.Context(), f.env.RecordID, f.env.OperationID)
			require.NoError(t, err)
			require.NotNil(t, read.Operation.FinishedDelete)
			// Release still records the version the holder leaves, which is none.
			require.NoError(t, f.service.RecordResourceVersion(f.ctx, f.env, f.attempt, f.work))

			saves := f.db.saves
			require.ErrorIs(t, f.service.UpdateProvisioningState(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID, v1.ProvisioningStateSucceeded), &database.ErrNotFound{})
			require.Equal(t, saves, f.db.saves, "a finished delete writes no resource")
			require.NoError(t, f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{State: v1.ProvisioningStateSucceeded}))
			// Delete-only records fail live scope first, since the inventory entry is gone.
			for _, err := range []error{
				f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work),
				f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID, database.WithETag(obj.ETag)),
			} {
				var denied *authz.DeniedError
				require.ErrorAs(t, err, &denied)
			}
			_, err = f.store.CompleteOperation(t.Context(), f.env, holder, f.attempt, model.OperationSucceeded, nil)
			require.NoError(t, err)
			denialCode(t, f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{State: v1.ProvisioningStateFailed}), v1.CodeOperationNotAssigned)
		})
	}
}

// claimHandler serves f's service with the real context identity.
func (f *serviceFixture) claimHandler(t *testing.T) http.Handler {
	t.Helper()
	identity := f.useContextIdentity(t)
	handler, err := NewHandler(f.service, newReadFixture(t).reader, identity)
	require.NoError(t, err)
	return handler
}

// A holder that stops after its delete finished, and before publishing terminal
// status, leaves polling at Updating. The reclaim after its lease expires
// completes the operation from FinishedDelete evidence, and UCP repairs the
// status to Succeeded without a resource write or a replayed delete.
func TestServiceDeleteProtocolReclaimRepairsTerminalStatus(t *testing.T) {
	setup := func(t *testing.T) (*serviceFixture, http.Handler, []byte) {
		t.Helper()
		f := newServiceFixture(t, "DELETE")
		obj := seedDeleteTarget(t, f)
		require.NoError(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work))
		require.NoError(t, f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{State: v1.ProvisioningStateUpdating}))
		require.NoError(t, f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID, database.WithETag(obj.ETag)))
		handler := f.claimHandler(t)
		// The holder stops here. Its lease expires and passes the reclaim margin.
		f.now = f.now.Add(time.Minute + executionstore.LeaseReclaimMargin + time.Second)
		body, err := json.Marshal(wire.ClaimRequest{Envelope: f.env, Work: f.work})
		require.NoError(t, err)
		return f, handler, body
	}
	claim := func(t *testing.T, f *serviceFixture, handler http.Handler, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		return serveJSON(handler, verifiedTokenContext(t, f.now, "dynamic-rp"), "claim", body)
	}
	status := func(t *testing.T, f *serviceFixture) (*statusmanager.Status, string) {
		t.Helper()
		read, err := f.store.GetOperation(t.Context(), f.env.RecordID, f.env.OperationID)
		require.NoError(t, err)
		id, err := f.service.statusID(f.work.ResourceID, read.Operation.AsyncOperationID)
		require.NoError(t, err)
		obj, err := f.db.Client.Get(t.Context(), id)
		require.NoError(t, err)
		var out statusmanager.Status
		require.NoError(t, reencode(obj.Data, &out))
		return &out, obj.ETag
	}

	t.Run("reclaim publishes succeeded once", func(t *testing.T) {
		f, handler, body := setup(t)
		deletes := f.db.deletes
		w := claim(t, f, handler, body)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var result wire.ClaimResult
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		require.Equal(t, "completed", result.Outcome)
		require.Empty(t, result.Attempt.ID, "recovery grants no new attempt")

		got, etag := status(t, f)
		require.Equal(t, v1.ProvisioningStateSucceeded, got.Status)
		require.NotNil(t, got.EndTime)
		require.Equal(t, deletes, f.db.deletes, "the delete is not replayed")
		_, err := f.db.Client.Get(t.Context(), f.work.ResourceID)
		require.ErrorIs(t, err, &database.ErrNotFound{}, "no resource is written")
		read, err := f.store.GetOperation(t.Context(), f.env.RecordID, f.env.OperationID)
		require.NoError(t, err)
		require.Equal(t, model.OperationSucceeded, read.Operation.Status)

		w = claim(t, f, handler, body)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		_, again := status(t, f)
		require.Equal(t, etag, again, "a duplicate delivery leaves terminal status unchanged")
	})

	t.Run("failed repair is retried by the next claim", func(t *testing.T) {
		f, handler, body := setup(t)
		f.db.saveErr = errors.New("status store unavailable")
		require.NotEqual(t, http.StatusOK, claim(t, f, handler, body).Code)
		got, _ := status(t, f)
		require.Equal(t, v1.ProvisioningStateUpdating, got.Status)

		f.db.saveErr = nil
		require.Equal(t, http.StatusOK, claim(t, f, handler, body).Code)
		got, _ = status(t, f)
		require.Equal(t, v1.ProvisioningStateSucceeded, got.Status)
	})

	t.Run("other completed operations keep their status", func(t *testing.T) {
		f := newServiceFixture(t, "DELETE")
		require.NoError(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work))
		require.NoError(t, f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{State: v1.ProvisioningStateUpdating}))
		handler := f.claimHandler(t)
		_, err := f.store.CompleteOperation(t.Context(), f.env, holder, f.attempt, model.OperationFailed, nil)
		require.NoError(t, err)
		body, err := json.Marshal(wire.ClaimRequest{Envelope: f.env, Work: f.work})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, claim(t, f, handler, body).Code)
		got, _ := status(t, f)
		require.Equal(t, v1.ProvisioningStateUpdating, got.Status)
	})
}
