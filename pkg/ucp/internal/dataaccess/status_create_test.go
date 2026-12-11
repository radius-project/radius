// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"errors"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
)

func TestServiceCreateStatusDerivedAssociation(t *testing.T) {
	for _, method := range []string{"PUT", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			f := newServiceFixture(t, method)
			require.NoError(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work))
			obj, err := f.db.Get(t.Context(), f.statusID(t))
			require.NoError(t, err)
			var status statusmanager.Status
			require.NoError(t, obj.As(&status))
			read, err := f.store.GetOperation(t.Context(), f.env.RecordID, f.env.OperationID)
			require.NoError(t, err)
			require.Equal(t, f.statusID(t), status.ID)
			require.Equal(t, read.Operation.AsyncOperationID, status.Name)
			require.Equal(t, read.Operation.Approval.ResourceID, status.LinkedResourceID)
			require.Equal(t, "local", status.Location)
			require.Equal(t, v1.ProvisioningStateAccepted, status.Status)
			require.Equal(t, f.now, status.StartTime)
			require.Equal(t, f.now, status.LastUpdatedTime)
			require.Nil(t, status.EndTime)
			require.Nil(t, status.Error)
			require.Empty(t, status.HomeTenantID)
			require.Empty(t, status.ClientObjectID)
			require.NotEmpty(t, obj.ETag)
			require.Equal(t, 1, f.db.saves)
			_, _, err = f.store.GetOwnedOutput(t.Context(), status.ID)
			require.ErrorIs(t, err, &database.ErrNotFound{})
		})
	}
}

func TestServiceCreateStatusRequiresCurrentHolder(t *testing.T) {
	for _, tt := range []struct {
		name, code string
		edit       func(*testing.T, *serviceFixture)
	}{
		{"missing identity", v1.CodeInvalidAuthenticationInfo, func(t *testing.T, f *serviceFixture) { f.ctx = t.Context() }},
		{"revoked", v1.CodeExecutionRecordNotActive, func(t *testing.T, f *serviceFixture) { f.revoke(t) }},
		{"lease expiry", v1.CodeOperationNotAssigned, func(t *testing.T, f *serviceFixture) { f.now = f.now.Add(time.Minute) }},
		{"stale generation", v1.CodeOperationNotAssigned, func(t *testing.T, f *serviceFixture) { f.attempt.Generation++ }},
		{"queued no preclaim exception", v1.CodeOperationNotAssigned, func(t *testing.T, f *serviceFixture) {
			require.NoError(t, f.store.ReleaseLease(t.Context(), f.env, holder, f.attempt))
		}},
		{"tampered input", v1.CodeOperationInputMismatch, func(t *testing.T, f *serviceFixture) { f.work.Input.Body = []byte(`{}`) }},
		{"bad stored async id", v1.CodeOperationNotAssigned, func(t *testing.T, f *serviceFixture) {
			f.changeOperation(t, func(op *model.Operation) { op.AsyncOperationID = "caller-chosen" })
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newServiceFixture(t, "PUT")
			tt.edit(t, f)
			denialCode(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work), tt.code)
			require.Zero(t, f.db.saves)
		})
	}
}

func TestServiceCreateStatusNeverOverwritesOrCleansUp(t *testing.T) {
	t.Run("existing final status", func(t *testing.T) {
		f := newServiceFixture(t, "PUT")
		id := f.seedStatus(t)
		require.NoError(t, f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{State: v1.ProvisioningStateSucceeded}))
		before, err := f.db.Get(t.Context(), id)
		require.NoError(t, err)
		require.ErrorIs(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work), &database.ErrConcurrency{})
		after, err := f.db.Get(t.Context(), id)
		require.NoError(t, err)
		require.Equal(t, before, after)
	})
	t.Run("failed save preserves cause", func(t *testing.T) {
		f := newServiceFixture(t, "PUT")
		expected := errors.New("backend unavailable")
		f.db.saveErr = expected
		require.ErrorIs(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work), expected)
		require.Equal(t, 1, f.db.saves)
		_, err := f.db.Get(t.Context(), f.statusID(t))
		require.ErrorIs(t, err, &database.ErrNotFound{})
	})
	t.Run("ambiguous committed save is not retried or deleted", func(t *testing.T) {
		f := newServiceFixture(t, "PUT")
		expected := errors.New("lost response after commit")
		f.db.beforeSave = func() {
			f.db.beforeSave = nil
			status := statusmanager.Status{AsyncOperationStatus: v1.AsyncOperationStatus{ID: f.statusID(t)}}
			require.NoError(t, f.db.Client.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: status.ID}, Data: status}, database.WithCreateOnly()))
		}
		f.db.saveErr = expected
		require.ErrorIs(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work), expected)
		require.Equal(t, 1, f.db.saves)
		_, err := f.db.Get(t.Context(), f.statusID(t))
		require.NoError(t, err)
	})
}

func TestServiceCreateStatusHandoffAndNextCallAdmission(t *testing.T) {
	f := newServiceFixture(t, "PUT")
	require.NoError(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work))
	require.NoError(t, f.store.ReleaseLease(t.Context(), f.env, holder, f.attempt))
	next, err := f.store.ClaimOperation(t.Context(), f.env, holder, f.work, time.Minute)
	require.NoError(t, err)
	require.Greater(t, next.Attempt().Generation, f.attempt.Generation)
	denialCode(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work), v1.CodeOperationNotAssigned)
	require.NoError(t, f.service.UpdateStatus(f.ctx, f.env, next.Attempt(), f.work, StatusUpdate{State: v1.ProvisioningStateSucceeded}))
	require.ErrorIs(t, f.service.CreateStatus(f.ctx, f.env, next.Attempt(), f.work), &database.ErrConcurrency{})
}

func TestServiceCreateStatusAdmittedCallMayFinish(t *testing.T) {
	f, root := nestedServiceFixture(t)
	f.db.beforeSave = func() {
		f.db.beforeSave = nil
		endAncestorWithoutCascade(t, f, root, model.RecordRevoked)
	}
	require.NoError(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work))
	_, err := f.db.Get(t.Context(), f.statusID(t))
	require.NoError(t, err)
	denialCode(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work), v1.CodeExecutionRecordNotActive)
	require.Equal(t, 1, f.db.saves)
}

func TestServiceCreateStatusDeleteOnlyRetainsCurrentInventoryChecks(t *testing.T) {
	f, backend := sourceServiceFixture(t, true)
	require.NoError(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work))
	require.Zero(t, backend.writes)
	denialCode(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly()), v1.CodeGrantScopeExceeded)
	key, err := model.OwnedOutputKey(f.work.ResourceID)
	require.NoError(t, err)
	require.NoError(t, backend.Client.Delete(t.Context(), key))
	denialCode(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work), v1.CodeGrantScopeExceeded)
	denialCode(t, f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{State: v1.ProvisioningStateSucceeded}), v1.CodeGrantScopeExceeded)
	require.Equal(t, 1, f.db.saves)
}

func TestServiceCreateStatusAuthenticatedContextAndCatalog(t *testing.T) {
	f := newServiceFixture(t, "PUT")
	identity, err := NewContextIdentity("radius-system")
	require.NoError(t, err)
	f.options.Identity = identity
	f.service, err = NewService(f.options)
	require.NoError(t, err)
	ctx := verifiedTokenContext(t, f.now, "dynamic-rp")
	require.NoError(t, f.service.CreateStatus(ctx, f.env, f.attempt, f.work))
	require.Equal(t, 1, f.db.saves)
	f.service.catalog = nil
	denialCode(t, f.service.CreateStatus(ctx, f.env, f.attempt, f.work), v1.CodeAuthorizationUnavailable)
	require.Equal(t, 1, f.db.saves)
}
