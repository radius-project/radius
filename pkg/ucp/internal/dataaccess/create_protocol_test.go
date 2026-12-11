// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"errors"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	executionstore "github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/stretchr/testify/require"
)

func TestServiceCreateProtocolAmbiguousResultsStayPending(t *testing.T) {
	for _, saveErr := range []error{context.DeadlineExceeded, context.Canceled, errors.New("connection lost")} {
		t.Run(saveErr.Error(), func(t *testing.T) {
			f, _ := sourceServiceFixture(t, false)
			f.db.beforeSave = func() {
				entry, _, err := f.store.GetInventoryEntry(t.Context(), f.work.ResourceID)
				require.NoError(t, err, "prepare must precede the backend save")
				require.NotNil(t, entry.Pending)
				// The backend may commit and lose the response.
				require.NoError(t, f.db.Client.Save(t.Context(), outputObject(f), database.WithCreateOnly()))
			}
			f.db.saveErr = saveErr
			err := f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly())
			require.ErrorIs(t, err, saveErr)
			require.Equal(t, 1, f.db.saves)
			_, err = f.db.Get(t.Context(), f.work.ResourceID)
			require.NoError(t, err)
			entry, _, err := f.store.GetInventoryEntry(t.Context(), f.work.ResourceID)
			require.NoError(t, err)
			require.NotNil(t, entry.Pending)
			_, _, err = f.store.GetOwnedOutput(t.Context(), f.work.ResourceID)
			require.ErrorIs(t, err, model.ErrOutputPending)
			require.ErrorIs(t, f.store.AbortCreate(t.Context(), f.env, holder, f.attempt, f.work.ResourceID, entry.Pending.ID, saveErr), executionstore.ErrCreateOutcomeUnknown)
		})
	}
}

func TestServiceCreateProtocolPreparationFailureDoesNotSave(t *testing.T) {
	f, backend := sourceServiceFixture(t, false)
	backend.failure = errors.New("prepare unavailable")
	require.ErrorIs(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly()), backend.failure)
	require.Zero(t, f.db.saves)
	_, err := f.db.Get(t.Context(), f.work.ResourceID)
	require.ErrorIs(t, err, &database.ErrNotFound{})
}

func replacementOperation(t *testing.T, f *serviceFixture, plain bool) {
	t.Helper()
	record, _, err := f.store.GetRecord(t.Context(), f.env.RecordID)
	require.NoError(t, err)
	a := record.Approval
	if plain {
		a.Provenance, a.Submitter = nil, "bicep-de.radius-system.svc"
		record, _, err = f.store.CreateRecord(t.Context(), a, f.now.Add(time.Hour))
	} else {
		p := *a.Provenance
		p.Source.Name, p.Source.UID = "replacement", "33333333-3333-4333-8333-333333333333"
		a.Provenance = &p
		record, _, err = f.store.CreateSourceRecord(t.Context(), a, sourceGeneration(t, f.store, a), f.now.Add(time.Hour),
			func(context.Context, model.Approval) error { return nil })
	}
	require.NoError(t, err)
	_, etag, err := f.store.GetRecord(t.Context(), record.ID)
	require.NoError(t, err)
	f.startOperation(t, record.ID, etag, f.work.ResourceID)
}

func TestServicePlainReplacementSupersedesOldOwner(t *testing.T) {
	f, _ := sourceServiceFixture(t, false)
	require.NoError(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly()))
	require.NoError(t, f.db.Client.Delete(t.Context(), f.work.ResourceID))
	replacementOperation(t, f, true)
	f.db.beforeSave = func() {
		_, _, err := f.store.GetOwnedOutput(t.Context(), f.work.ResourceID)
		require.ErrorIs(t, err, model.ErrOutputPending)
	}
	require.NoError(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly()))
	_, _, err := f.store.GetInventoryEntry(t.Context(), f.work.ResourceID)
	require.ErrorIs(t, err, &database.ErrNotFound{})
}

func TestServiceDefinitiveConflictRestoresOnlyUncontestedOwner(t *testing.T) {
	for _, contested := range []bool{false, true} {
		t.Run(map[bool]string{false: "uncontested", true: "contested"}[contested], func(t *testing.T) {
			f, _ := sourceServiceFixture(t, false)
			require.NoError(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly()))
			original, _, err := f.store.GetOwnedOutput(t.Context(), f.work.ResourceID)
			require.NoError(t, err)
			replacementOperation(t, f, false)
			oldEnv, oldAttempt := f.env, f.attempt
			var contestedPreparation string
			if contested {
				// A prior competing prepare means no abort may resurrect
				// ownership of an incarnation whose existence is uncertain.
				contestedPreparation, err = f.store.PrepareCreate(t.Context(), oldEnv, holder, oldAttempt, f.work.ResourceID)
				require.NoError(t, err)
				replacementOperation(t, f, false)
			}
			err = f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly())
			require.ErrorIs(t, err, &database.ErrConcurrency{})
			if contested {
				_, _, err = f.store.GetOwnedOutput(t.Context(), f.work.ResourceID)
				require.ErrorIs(t, err, &database.ErrNotFound{})
				require.ErrorIs(t, f.store.AbortCreate(t.Context(), oldEnv, holder, oldAttempt, f.work.ResourceID, contestedPreparation, &database.ErrConcurrency{}), executionstore.ErrNotPrepared)
			} else {
				got, _, err := f.store.GetOwnedOutput(t.Context(), f.work.ResourceID)
				require.NoError(t, err)
				require.Equal(t, original, got)
			}
		})
	}
}

func TestServiceStaleConfirmationCannotReplaceNewPrepare(t *testing.T) {
	f, _ := sourceServiceFixture(t, false)
	oldEnv, oldAttempt := f.env, f.attempt
	var latest model.PendingCreate
	f.db.beforeSave = func() {
		replacementOperation(t, f, false)
		_, err := f.store.PrepareCreate(t.Context(), f.env, holder, f.attempt, f.work.ResourceID)
		require.NoError(t, err)
		entry, _, err := f.store.GetInventoryEntry(t.Context(), f.work.ResourceID)
		require.NoError(t, err)
		latest = *entry.Pending
	}
	err := f.service.SaveResource(f.ctx, oldEnv, oldAttempt, f.work, outputObject(f), database.WithCreateOnly())
	require.ErrorIs(t, err, executionstore.ErrNotPrepared)
	require.ErrorContains(t, err, "resource saved")
	entry, _, err := f.store.GetInventoryEntry(t.Context(), f.work.ResourceID)
	require.NoError(t, err)
	require.Equal(t, latest, *entry.Pending)
	require.Equal(t, 1, f.db.saves)
}

func TestServiceStaleAbortPreservesNewAttemptPending(t *testing.T) {
	f, _ := sourceServiceFixture(t, false)
	oldEnv, oldAttempt := f.env, f.attempt
	var latest model.PendingCreate
	f.db.beforeSave = func() {
		f.now = f.now.Add(time.Minute + executionstore.LeaseReclaimMargin)
		claim, err := f.store.ClaimOperation(t.Context(), f.env, holder, f.work, time.Minute)
		require.NoError(t, err)
		f.attempt = claim.Attempt()
		_, err = f.store.PrepareCreate(t.Context(), f.env, holder, f.attempt, f.work.ResourceID)
		require.NoError(t, err)
		entry, _, err := f.store.GetInventoryEntry(t.Context(), f.work.ResourceID)
		require.NoError(t, err)
		latest = *entry.Pending
	}
	f.db.saveErr = &database.ErrConcurrency{}
	err := f.service.SaveResource(f.ctx, oldEnv, oldAttempt, f.work, outputObject(f), database.WithCreateOnly())
	require.ErrorIs(t, err, &database.ErrConcurrency{})
	require.ErrorIs(t, err, executionstore.ErrNotLeaseHolder)
	require.ErrorContains(t, err, "inventory abort failed")
	entry, _, err := f.store.GetInventoryEntry(t.Context(), f.work.ResourceID)
	require.NoError(t, err)
	require.Equal(t, latest, *entry.Pending)
	require.Equal(t, 1, f.db.saves)
}

func TestServiceDeleteOnlyExactDeleteAndMissingInventory(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(map[bool]string{false: "exact delete", true: "inventory removed"}[missing], func(t *testing.T) {
			f, backend := sourceServiceFixture(t, true)
			require.NoError(t, f.db.Client.Save(t.Context(), outputObject(f)))
			if missing {
				key, err := model.OwnedOutputKey(f.work.ResourceID)
				require.NoError(t, err)
				require.NoError(t, backend.Client.Delete(t.Context(), key))
				denialCode(t, f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID), v1.CodeGrantScopeExceeded)
				_, err = f.db.Get(t.Context(), f.work.ResourceID)
				require.NoError(t, err)
			} else {
				stored, err := f.db.Get(t.Context(), f.work.ResourceID)
				require.NoError(t, err)
				require.NoError(t, f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID, database.WithETag(stored.ETag)))
				_, err = f.db.Get(t.Context(), f.work.ResourceID)
				require.ErrorIs(t, err, &database.ErrNotFound{})
			}
		})
	}
}

func TestServiceDeleteOnlyUsesCurrentInventory(t *testing.T) {
	f, backend := sourceServiceFixture(t, true)
	require.NoError(t, f.db.Client.Save(t.Context(), outputObject(f)))
	f.seedStatus(t)
	require.NoError(t, f.service.UpdateProvisioningState(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID, v1.ProvisioningStateDeleting))
	require.NoError(t, f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{State: v1.ProvisioningStateDeleting}))
	denialCode(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f)), v1.CodeGrantScopeExceeded)
	f.db.saves = 0
	// A pending replacement instantly removes delete-only authority.
	record, _, err := f.store.GetRecord(t.Context(), f.env.RecordID)
	require.NoError(t, err)
	entry, _, err := f.store.GetInventoryEntry(t.Context(), f.work.ResourceID)
	require.NoError(t, err)
	key, err := model.OwnedOutputKey(f.work.ResourceID)
	require.NoError(t, err)
	entry.Pending = &model.PendingCreate{RecordID: record.ID, OperationID: f.env.OperationID,
		AttemptID: f.attempt.ID, Generation: f.attempt.Generation, Component: holder, PreparedAt: f.now}
	require.NoError(t, backend.Client.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: entry}))
	denialCode(t, f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID), v1.CodeGrantScopeExceeded)
	denialCode(t, f.service.UpdateProvisioningState(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID, v1.ProvisioningStateDeleting), v1.CodeGrantScopeExceeded)
	require.Zero(t, f.db.saves)
}

// sourceGeneration returns the policy generation a source record for a must
// carry: the current one (advanced to 1 if unset) when a is policy-bound, else 0.
func sourceGeneration(t *testing.T, store *executionstore.Store, a model.Approval) uint64 {
	t.Helper()
	if !model.PolicyBound(a) {
		return 0
	}
	current, err := store.PolicyGeneration(t.Context())
	require.NoError(t, err)
	if current == 0 {
		current, err = store.AdvancePolicyGeneration(t.Context(), 1)
		require.NoError(t, err)
	}
	return current
}
