// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	executionstore "github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/stretchr/testify/require"
)

type inventoryBackend struct {
	database.Client
	failure error
	failAt  int
	writes  int
}

func (b *inventoryBackend) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	if strings.Contains(strings.ToLower(obj.ID), "/"+strings.ToLower(model.InventoryType)+"/") {
		b.writes++
		if b.failure != nil && (b.failAt == 0 || b.writes == b.failAt) {
			return b.failure
		}
	}
	return b.Client.Save(ctx, obj, options...)
}

// sourceServiceFixture inserts already-authorized provenance through B7's real
// store. The fixture admission callback is not a production source verifier.
func sourceServiceFixture(t *testing.T, deleteOnly bool) (*serviceFixture, *inventoryBackend) {
	t.Helper()
	f := newServiceFixture(t, "PUT")
	backend := &inventoryBackend{Client: f.authority}
	f.store = executionstore.NewStore(backend, func() time.Time { return f.now })
	f.reader = f.store.Reader
	target := strings.ToLower(resourceID)
	action := "Contoso.Test/widgets/write"
	method := "PUT"
	if deleteOnly {
		action, method = "Contoso.Test/widgets/delete", "DELETE"
		created, _ := sourceServiceFixture(t, false)
		require.NoError(t, created.service.SaveResource(created.ctx, created.env, created.attempt, created.work, outputObject(created), database.WithCreateOnly()))
		entry, _, err := created.store.GetInventoryEntry(t.Context(), target)
		require.NoError(t, err)
		key, err := model.OwnedOutputKey(target)
		require.NoError(t, err)
		require.NoError(t, backend.Client.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: entry}))
	}
	f.work = model.RoutedWork{ResourceID: target, Action: action, Input: model.Input{
		Method: method, Path: target, APIVersion: "2023-10-01-preview", Body: []byte(`{"properties":{}}`),
	}}
	provenance := model.Provenance{
		ClusterID: "test-cluster",
		Namespace: model.NamespaceKey{Name: "team", UID: "11111111-1111-4111-8111-111111111111"},
		Source: model.ObjectKey{Group: "radapp.io", Kind: "Deployment", Namespace: "team",
			Name: "app", UID: "22222222-2222-4222-8222-222222222222"},
	}
	approval := model.Approval{
		Subject: "fixture-user", Submitter: "radius-controller.radius-system.svc",
		Application: "/app", Environment: "/env", TemplateDigest: "sha256:fixture",
		Actions: []string{action}, Targets: []string{target}, Bounds: []model.ActionTarget{{Action: action, Target: target}}, Routes: []model.ActionTarget{{Action: action, Target: target}},
		Provenance: &provenance, DeleteOnly: deleteOnly,
	}
	record, etag, err := f.store.CreateSourceRecord(t.Context(), approval, sourceGeneration(t, f.store, approval), f.now.Add(time.Hour),
		func(context.Context, model.Approval) error { return nil })
	require.NoError(t, err)
	f.startOperation(t, record.ID, etag, target)
	f.options.Reader, f.options.Inventory = f.reader, f.store
	f.service, err = NewService(f.options)
	require.NoError(t, err)
	return f, backend
}

func outputObject(f *serviceFixture) *database.Object {
	return &database.Object{Metadata: database.Metadata{ID: f.work.ResourceID}, Data: map[string]any{"output": true}}
}

func TestServiceInventoriesOnlyProvenSourceCreates(t *testing.T) {
	f, backend := sourceServiceFixture(t, false)
	require.NoError(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly()))
	entry, _, err := f.store.GetOwnedOutput(t.Context(), f.work.ResourceID)
	require.NoError(t, err)
	record, _, err := f.store.GetRecord(t.Context(), f.env.RecordID)
	require.NoError(t, err)
	require.Equal(t, record.Approval.Provenance.Ref(), entry.Origin)
	require.Equal(t, f.env.RecordID, entry.Evidence.RecordID)
	require.Equal(t, f.env.OperationID, entry.Evidence.OperationID)
	require.Equal(t, holder, entry.Evidence.Component)
	require.Equal(t, f.attempt.ID, entry.Evidence.AttemptID)
	require.Equal(t, f.attempt.Generation, entry.Evidence.Generation)
	require.Equal(t, 2, backend.writes)
	require.Equal(t, 1, f.db.saves)
}

func TestServiceFailedCreateDoesNotInventory(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(map[bool]string{false: "backend failure", true: "preexisting resource"}[conflict], func(t *testing.T) {
			f, backend := sourceServiceFixture(t, false)
			expected := errors.New("resource backend unavailable")
			if conflict {
				require.NoError(t, f.db.Client.Save(t.Context(), outputObject(f)))
			} else {
				f.db.saveErr = expected
			}
			err := f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly())
			if conflict {
				require.ErrorIs(t, err, &database.ErrConcurrency{})
			} else {
				require.ErrorIs(t, err, expected)
			}
			_, _, err = f.store.GetOwnedOutput(t.Context(), f.work.ResourceID)
			if conflict {
				require.Equal(t, 1, backend.writes)
				require.ErrorIs(t, err, &database.ErrNotFound{})
			} else {
				require.Equal(t, 1, backend.writes)
				require.ErrorIs(t, err, model.ErrOutputPending)
			}
		})
	}
}

func TestServiceRejectsNoncanonicalProvenCreateBeforeSaving(t *testing.T) {
	f, backend := sourceServiceFixture(t, false)
	f.changeOperation(t, func(op *model.Operation) { op.Approval.ResourceID = resourceID })
	err := f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly())
	require.ErrorIs(t, err, &database.ErrInvalid{})
	require.ErrorContains(t, err, "prepare create inventory")
	require.Zero(t, f.db.saves)
	require.Zero(t, backend.writes)
}

func TestServiceInventoryFailureReportsPersistedResource(t *testing.T) {
	for _, event := range []string{"inventory unavailable", "revocation", "reclaim", "lease expiry"} {
		t.Run(event, func(t *testing.T) {
			f, backend := sourceServiceFixture(t, false)
			var expected error
			switch event {
			case "inventory unavailable":
				backend.failure = errors.New("inventory unavailable")
				backend.failAt = 2
				expected = backend.failure
			case "revocation":
				expected = executionstore.ErrNotActive
				f.db.beforeSave = func() { f.revoke(t) }
			case "lease expiry":
				expected = executionstore.ErrNotLeaseHolder
				f.db.beforeSave = func() { f.now = f.now.Add(time.Minute) }
			case "reclaim":
				expected = executionstore.ErrNotLeaseHolder
				f.db.beforeSave = func() {
					f.now = f.now.Add(time.Minute + executionstore.LeaseReclaimMargin)
					claim, err := f.store.ClaimOperation(t.Context(), f.env, holder, f.work, time.Minute)
					require.NoError(t, err)
					require.Greater(t, claim.Attempt().Generation, f.attempt.Generation)
				}
			}
			err := f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly())
			require.ErrorIs(t, err, expected)
			require.ErrorContains(t, err, "resource saved")
			require.ErrorContains(t, err, "inventory")
			require.Equal(t, 1, f.db.saves, "inventory failure must not replay the resource write")
			_, err = f.db.Get(t.Context(), f.work.ResourceID)
			require.NoError(t, err, "failure does not roll back an admitted resource creation")
			_, _, err = f.store.GetOwnedOutput(t.Context(), f.work.ResourceID)
			require.ErrorIs(t, err, model.ErrOutputPending)
			if event == "inventory unavailable" {
				backend.failure = nil
				err = f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly())
				require.ErrorIs(t, err, &database.ErrConcurrency{}, "retry must not relabel an existing resource as proven-created")
				_, _, err = f.store.GetOwnedOutput(t.Context(), f.work.ResourceID)
				require.ErrorIs(t, err, &database.ErrNotFound{})
			}
		})
	}
}

func TestServiceFailedConfirmationDoesNotRestorePreviousSource(t *testing.T) {
	f, backend := sourceServiceFixture(t, false)
	require.NoError(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly()))
	previous, _, err := f.store.GetOwnedOutput(t.Context(), f.work.ResourceID)
	require.NoError(t, err)
	require.NoError(t, f.db.Client.Delete(t.Context(), f.work.ResourceID))

	replacementOperation(t, f, false)
	backend.failure = errors.New("replacement inventory unavailable")
	backend.failAt = backend.writes + 2

	err = f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly())
	require.ErrorIs(t, err, backend.failure)
	require.ErrorContains(t, err, "resource saved")
	require.Equal(t, 2, f.db.saves, "each source performs one resource write, with no internal replay")
	_, err = f.db.Get(t.Context(), f.work.ResourceID)
	require.NoError(t, err)
	_, _, err = f.store.GetOwnedOutput(t.Context(), f.work.ResourceID)
	require.ErrorIs(t, err, model.ErrOutputPending)
	remaining, _, err := f.store.GetInventoryEntry(t.Context(), f.work.ResourceID)
	require.NoError(t, err)
	require.NotNil(t, remaining.Pending)
	require.Equal(t, previous, remaining.Owned, "historical owner remains non-deletable while pending")
}

func TestServiceDoesNotInventoryUpdatesOrAdoption(t *testing.T) {
	for _, mode := range []string{"unconditional create", "unconditional update", "etag update", "typed lifecycle", "ordinary create"} {
		t.Run(mode, func(t *testing.T) {
			f, backend := sourceServiceFixture(t, false)
			if mode == "ordinary create" {
				f = newServiceFixture(t, "PUT")
				require.NoError(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly()))
			} else if mode == "unconditional create" {
				require.ErrorIs(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, outputObject(f)), &database.ErrInvalid{})
			} else {
				obj := outputObject(f)
				require.NoError(t, f.db.Client.Save(t.Context(), obj))
				switch mode {
				case "unconditional update":
					require.ErrorIs(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, obj), &database.ErrInvalid{})
				case "etag update":
					require.NoError(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, obj, database.WithETag(obj.ETag)))
				case "typed lifecycle":
					require.NoError(t, f.service.UpdateProvisioningState(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID, v1.ProvisioningStateUpdating))
				}
			}
			require.Zero(t, backend.writes)
			_, _, err := f.store.GetOwnedOutput(t.Context(), strings.ToLower(f.work.ResourceID))
			require.ErrorIs(t, err, &database.ErrNotFound{})
		})
	}
}

func TestServiceDeleteOnlyNeverGrantsReplacement(t *testing.T) {
	f, backend := sourceServiceFixture(t, true)
	obj := outputObject(f)
	require.NoError(t, f.db.Client.Save(t.Context(), obj))
	denialCode(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, obj, database.WithCreateOnly()), v1.CodeGrantScopeExceeded)
	// Even a mistakenly issued write operation must not turn a delete-only
	// record into a general resource replacement grant.
	f.changeOperation(t, func(op *model.Operation) { op.Approval.Action = "Contoso.Test/widgets/write" })
	f.work.Action = "Contoso.Test/widgets/write"
	denialCode(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, obj), v1.CodeGrantScopeExceeded)
	denialCode(t, f.service.UpdateProvisioningState(f.ctx, f.env, f.attempt, f.work, f.work.ResourceID, v1.ProvisioningStateUpdating), v1.CodeGrantScopeExceeded)
	require.Zero(t, backend.writes)
	require.Zero(t, f.db.saves)
}

type failingGetClient struct {
	database.Client
	err error
}

func (c failingGetClient) Get(context.Context, string, ...database.GetOptions) (*database.Object, error) {
	return nil, c.err
}

// An output that names only its application, under a record that spans
// several environments, is inventoried with its application's environment,
// so cleanup still has one after the application is gone.
func TestServiceInventoriesApplicationOnlyOutputEnvironment(t *testing.T) {
	const (
		group = "/planes/radius/local/resourceGroups/team"
		app   = group + "/providers/Radius.Core/applications/a"
		envA  = group + "/providers/Radius.Core/environments/env-a"
		envB  = group + "/providers/Radius.Core/environments/env-b"
	)
	multiEnvironment := func(t *testing.T) *serviceFixture {
		f, _ := sourceServiceFixture(t, false)
		f.changeRecord(t, func(record *model.Record) {
			record.Approval.Application, record.Approval.Environment = app, ""
			record.Approval.Applications, record.Approval.Environments = []string{app}, []string{envA, envB}
		})
		require.NoError(t, f.db.Client.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: app},
			Data: map[string]any{"properties": map[string]any{"environment": envB}}}))
		return f
	}
	output := func(f *serviceFixture) *database.Object {
		return &database.Object{Metadata: database.Metadata{ID: f.work.ResourceID},
			Data: map[string]any{"properties": map[string]any{"application": app}}}
	}

	t.Run("records the application's environment", func(t *testing.T) {
		f := multiEnvironment(t)
		require.NoError(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, output(f), database.WithCreateOnly()))
		require.NoError(t, f.db.Client.Delete(t.Context(), app))
		entry, _, err := f.store.GetOwnedOutput(t.Context(), f.work.ResourceID)
		require.NoError(t, err)
		require.Equal(t, app, entry.Application)
		require.Equal(t, envB, entry.Environment)
	})
	t.Run("a failed application read writes nothing", func(t *testing.T) {
		f := multiEnvironment(t)
		expected := errors.New("application store unavailable")
		f.options.Database = failingGetClient{Client: f.db, err: expected}
		service, err := NewService(f.options)
		require.NoError(t, err)
		require.ErrorIs(t, service.SaveResource(f.ctx, f.env, f.attempt, f.work, output(f), database.WithCreateOnly()), expected)
		require.Zero(t, f.db.saves)
		_, _, err = f.store.GetOwnedOutput(t.Context(), f.work.ResourceID)
		require.ErrorIs(t, err, &database.ErrNotFound{})
	})
}
