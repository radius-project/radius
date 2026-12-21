// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	executionstore "github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/stretchr/testify/require"
)

const holder = "dynamic-rp.radius-system.svc"

type contextIdentity struct{}
type testIdentityKey struct{}

func (contextIdentity) VerifiedComponent(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(testIdentityKey{}).(string)
	return id, ok
}

type stateClient struct {
	database.Client
	beforeSave   func()
	saveErr      error
	saves        int
	beforeDelete func()
	deleteErr    error
	deletes      int
}

func (c *stateClient) Delete(ctx context.Context, id string, opts ...database.DeleteOptions) error {
	c.deletes++
	if c.beforeDelete != nil {
		c.beforeDelete()
	}
	if c.deleteErr != nil {
		return c.deleteErr
	}
	return c.Client.Delete(ctx, id, opts...)
}

func (c *stateClient) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	c.saves++
	if c.beforeSave != nil {
		c.beforeSave()
	}
	if c.saveErr != nil {
		return c.saveErr
	}
	return c.Client.Save(ctx, obj, opts...)
}

type serviceFixture struct {
	now       time.Time
	ctx       context.Context
	db        *stateClient
	authority *stateClient
	store     *executionstore.Store
	reader    model.Reader
	service   *Service
	options   Options
	env       model.Envelope
	attempt   model.Attempt
	work      model.RoutedWork
}

func newServiceFixture(t *testing.T, method string) *serviceFixture {
	t.Helper()
	return newServiceFixtureWithInput(t, method, nil)
}

// newServiceFixtureWithInput is newServiceFixture with edit applied to the
// work input before the operation binds it.
func newServiceFixtureWithInput(t *testing.T, method string, edit func(*model.Input)) *serviceFixture {
	t.Helper()
	f := &serviceFixture{
		now: time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC),
		ctx: context.WithValue(t.Context(), testIdentityKey{}, holder),
		db:  &stateClient{Client: inmemory.NewClient()},
	}
	f.authority = &stateClient{Client: inmemory.NewClient()}
	f.store = executionstore.NewStore(f.authority, func() time.Time { return f.now })
	// Inventory owners are valid only under an active enforce epoch, which UCP starts before it serves.
	_, err := f.store.ActivateEnforce(t.Context())
	require.NoError(t, err)
	f.reader = f.store.Reader
	action := "Contoso.Test/widgets/write"
	if method == "DELETE" {
		action = "Contoso.Test/widgets/delete"
	}
	f.work = model.RoutedWork{ResourceID: resourceID, Action: action, Input: model.Input{
		Method: method, Path: resourceID, APIVersion: "2023-10-01-preview", Body: []byte(`{"properties":{"requested":true}}`),
	}}
	if edit != nil {
		edit(&f.work.Input)
	}
	record, etag, err := f.store.CreateRecord(t.Context(), model.Approval{
		Subject: "fixture-user", Submitter: "bicep-de.radius-system.svc",
		Application: "/app", Environment: "/env", TemplateDigest: "sha256:fixture",
		Actions: []string{action}, Targets: []string{resourceID},
		Bounds: []model.ActionTarget{{Action: action, Target: resourceID}}, Routes: []model.ActionTarget{{Action: action, Target: resourceID}},
	}, f.now.Add(time.Hour))
	require.NoError(t, err)
	f.startOperation(t, record.ID, etag, strings.ToLower(resourceID))
	catalog, err := authorization.NewCatalog([]authorization.Registration{{Type: "Contoso.Test/widgets"}})
	require.NoError(t, err)
	f.options = Options{Database: f.db, Reader: f.reader, Inventory: f.store, Identity: contextIdentity{}, Catalog: catalog, Location: "local", Now: func() time.Time { return f.now }, ComponentMode: authz.ModeEnforce}
	f.service, err = NewService(f.options)
	require.NoError(t, err)
	return f
}

// startOperation creates and claims an operation for f.work under the record.
func (f *serviceFixture) startOperation(t *testing.T, recordID, etag, target string) {
	t.Helper()
	binding, err := model.BindInput(target, f.work.Action, holder, f.work.Input)
	require.NoError(t, err)
	op, _, err := f.store.CreateOperation(t.Context(), recordID, etag, binding)
	require.NoError(t, err)
	f.env = op.Envelope()
	claim, err := f.store.ClaimOperation(t.Context(), f.env, holder, f.work, time.Minute)
	require.NoError(t, err)
	f.attempt = claim.Attempt()
}

// useContextIdentity rebuilds the service to authenticate callers with the
// real context identity and returns that identity.
func (f *serviceFixture) useContextIdentity(t *testing.T) *ContextIdentity {
	t.Helper()
	identity, err := NewContextIdentity("radius-system")
	require.NoError(t, err)
	f.options.Identity = identity
	f.service, err = NewService(f.options)
	require.NoError(t, err)
	return identity
}

func (f *serviceFixture) revoke(t *testing.T) {
	t.Helper()
	_, etag, err := f.store.GetRecord(t.Context(), f.env.RecordID)
	require.NoError(t, err)
	_, err = f.store.EndRecord(t.Context(), f.env.RecordID, etag, model.RecordRevoked)
	require.NoError(t, err)
}

func (f *serviceFixture) changeRecord(t *testing.T, edit func(*model.Record)) {
	t.Helper()
	record, etag, err := f.store.GetRecord(t.Context(), f.env.RecordID)
	require.NoError(t, err)
	edit(record)
	key, err := model.RecordKey(record.ID)
	require.NoError(t, err)
	require.NoError(t, f.authority.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: record}, database.WithETag(etag)))
}

func (f *serviceFixture) changeOperation(t *testing.T, edit func(*model.Operation)) {
	t.Helper()
	read, err := f.store.GetOperation(t.Context(), f.env.RecordID, f.env.OperationID)
	require.NoError(t, err)
	key, err := model.OperationKey(read.Operation.ID)
	require.NoError(t, err)
	edit(read.Operation)
	require.NoError(t, f.authority.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: read.Operation}, database.WithETag(read.ETag)))
}

func (f *serviceFixture) statusID(t *testing.T) string {
	t.Helper()
	read, err := f.store.GetOperation(t.Context(), f.env.RecordID, f.env.OperationID)
	require.NoError(t, err)
	require.NotEqual(t, read.Operation.ID, read.Operation.AsyncOperationID)
	return fmt.Sprintf("/planes/radius/local/providers/contoso.test/locations/local/operationstatuses/%s", read.Operation.AsyncOperationID)
}

func (f *serviceFixture) seedStatus(t *testing.T) string {
	t.Helper()
	id := f.statusID(t)
	read, err := f.store.GetOperation(t.Context(), f.env.RecordID, f.env.OperationID)
	require.NoError(t, err)
	status := statusmanager.Status{
		AsyncOperationStatus: v1.AsyncOperationStatus{
			ID: id, Name: read.Operation.AsyncOperationID, Status: v1.ProvisioningStateAccepted, StartTime: f.now,
		},
		LinkedResourceID: resourceID, Location: "local", RetryAfter: time.Second,
		HomeTenantID: "original-tenant", ClientObjectID: "original-object",
	}
	require.NoError(t, f.db.Client.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: id}, Data: status}))
	return id
}

// editStored rewrites the stored document at id through edit, bypassing the service.
func (f *serviceFixture) editStored(t *testing.T, id string, edit func(map[string]any)) {
	t.Helper()
	obj, err := f.db.Get(t.Context(), id)
	require.NoError(t, err)
	var data map[string]any
	require.NoError(t, obj.As(&data))
	edit(data)
	obj.Data = data
	require.NoError(t, f.db.Client.Save(t.Context(), obj, database.WithETag(obj.ETag)))
}

// seedProjection stores the resource or status document that a typed update
// targets, returning its ID.
func (f *serviceFixture) seedProjection(t *testing.T, projection string) string {
	t.Helper()
	if projection == "status" {
		return f.seedStatus(t)
	}
	require.NoError(t, f.db.Client.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: resourceID}, Data: map[string]any{"provisioningState": "Accepted"}}))
	return resourceID
}

// updateProjection applies the typed update matching seedProjection.
func (f *serviceFixture) updateProjection(projection string) error {
	if projection == "status" {
		return f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{State: v1.ProvisioningStateUpdating})
	}
	return f.service.UpdateProvisioningState(f.ctx, f.env, f.attempt, f.work, resourceID, v1.ProvisioningStateUpdating)
}

// denialCode asserts err is a denial with code and returns the denied target.
func denialCode(t *testing.T, err error, code string) string {
	t.Helper()
	var denied *authz.DeniedError
	require.ErrorAs(t, err, &denied)
	require.Equal(t, code, denied.Code)
	return denied.Target
}

func TestServiceMutations(t *testing.T) {
	t.Run("save preserves target concurrency and output differs from input", func(t *testing.T) {
		f := newServiceFixture(t, "PUT")
		obj := &database.Object{Metadata: database.Metadata{ID: resourceID}, Data: map[string]any{"output": true}}
		require.NoError(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, obj, database.WithCreateOnly()))
		require.ErrorIs(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, obj, database.WithCreateOnly()), &database.ErrConcurrency{})
		require.ErrorIs(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, obj, database.WithETag("stale")), &database.ErrConcurrency{})
		stored, err := f.db.Get(t.Context(), resourceID)
		require.NoError(t, err)
		obj.Data = map[string]any{"output": "updated"}
		require.NoError(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, obj, database.WithETag(stored.ETag)))
	})
	t.Run("delete and lifecycle do not permit replacement", func(t *testing.T) {
		f := newServiceFixture(t, "DELETE")
		require.NoError(t, f.db.Client.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: resourceID}, Data: map[string]any{"provisioningState": "Accepted", "untouched": "value"}}))
		require.NoError(t, f.service.UpdateProvisioningState(f.ctx, f.env, f.attempt, f.work, resourceID, v1.ProvisioningStateDeleting))
		obj, err := f.db.Get(t.Context(), resourceID)
		require.NoError(t, err)
		var data map[string]any
		require.NoError(t, obj.As(&data))
		require.Equal(t, "Deleting", data["provisioningState"])
		require.Equal(t, "value", data["untouched"])
		denialCode(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, obj), v1.CodeGrantScopeExceeded)
		require.ErrorIs(t, f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, resourceID, database.WithETag("stale")), &database.ErrConcurrency{})
		require.NoError(t, f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, resourceID, database.WithETag(obj.ETag)))
		_, err = f.db.Get(t.Context(), resourceID)
		require.ErrorIs(t, err, &database.ErrNotFound{})
	})
}

func TestServiceDeleteRequiresOneConditionalDelete(t *testing.T) {
	seed := seedDeleteTarget
	t.Run("unconditional delete is rejected without a backend delete", func(t *testing.T) {
		f := newServiceFixture(t, "DELETE")
		seed(t, f)
		err := f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, resourceID)
		require.ErrorIs(t, err, &database.ErrInvalid{})
		require.Zero(t, f.db.deletes)
		_, err = f.db.Get(t.Context(), resourceID)
		require.NoError(t, err)
	})
	t.Run("stale incarnation ETag cannot delete an identical replacement", func(t *testing.T) {
		f := newServiceFixture(t, "DELETE")
		first := seed(t, f)
		require.NoError(t, f.db.Client.Delete(t.Context(), resourceID, database.WithETag(first.ETag)))
		replacement := seed(t, f)
		require.NotEqual(t, first.ETag, replacement.ETag)
		require.ErrorIs(t, f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, resourceID, database.WithETag(first.ETag)), &database.ErrConcurrency{})
		require.Equal(t, 1, f.db.deletes)
		stored, err := f.db.Get(t.Context(), resourceID)
		require.NoError(t, err)
		require.Equal(t, replacement.ETag, stored.ETag)
		require.NoError(t, f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, resourceID, database.WithETag(replacement.ETag)))
		require.Equal(t, 2, f.db.deletes)
	})
	t.Run("backend outcome is forwarded", func(t *testing.T) {
		for _, backendErr := range []error{&database.ErrNotFound{ID: resourceID}, errors.New("backend unavailable")} {
			f := newServiceFixture(t, "DELETE")
			obj := seed(t, f)
			f.db.deleteErr = backendErr
			err := f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, resourceID, database.WithETag(obj.ETag))
			if errors.Is(backendErr, &database.ErrNotFound{}) {
				require.Same(t, backendErr, err)
			} else {
				// An ambiguous outcome keeps its cause and reports the pending inventory.
				require.ErrorIs(t, err, backendErr)
				require.ErrorContains(t, err, "inventory remains pending")
			}
			require.Equal(t, 1, f.db.deletes)
		}
	})
}

func TestServiceAdmissionFailuresLeaveStateUnchanged(t *testing.T) {
	cases := []struct {
		name string
		code string
		edit func(*testing.T, *serviceFixture)
	}{
		{"missing identity", v1.CodeInvalidAuthenticationInfo, func(t *testing.T, f *serviceFixture) { f.ctx = t.Context() }},
		{"wrong caller", v1.CodeOperationNotAssigned, func(t *testing.T, f *serviceFixture) {
			f.ctx = context.WithValue(t.Context(), testIdentityKey{}, "applications-rp.radius-system.svc")
		}},
		{"revoked", v1.CodeExecutionRecordNotActive, func(t *testing.T, f *serviceFixture) { f.revoke(t) }},
		{"expired record", v1.CodeExecutionRecordNotActive, func(t *testing.T, f *serviceFixture) { f.now = f.now.Add(time.Hour) }},
		{"expired lease", v1.CodeOperationNotAssigned, func(t *testing.T, f *serviceFixture) { f.now = f.now.Add(time.Minute) }},
		{"stale attempt", v1.CodeOperationNotAssigned, func(t *testing.T, f *serviceFixture) { f.attempt.ID = "00000000-0000-0000-0000-000000000001" }},
		{"stale generation", v1.CodeOperationNotAssigned, func(t *testing.T, f *serviceFixture) { f.attempt.Generation++ }},
		{"unclaimed queued operation", v1.CodeOperationNotAssigned, func(t *testing.T, f *serviceFixture) {
			f.changeOperation(t, func(op *model.Operation) { op.Status, op.Lease = model.OperationQueued, nil })
		}},
		{"missing running lease", v1.CodeOperationNotAssigned, func(t *testing.T, f *serviceFixture) {
			f.changeOperation(t, func(op *model.Operation) { op.Lease = nil })
		}},
		{"malformed holder", v1.CodeOperationNotAssigned, func(t *testing.T, f *serviceFixture) {
			f.changeOperation(t, func(op *model.Operation) { op.Lease.Holder = "applications-rp.radius-system.svc" })
		}},
		{"record operation mismatch", v1.CodeOperationNotAssigned, func(t *testing.T, f *serviceFixture) {
			f.changeOperation(t, func(op *model.Operation) { op.RecordID = "00000000-0000-0000-0000-000000000001" })
		}},
		{"missing parent", v1.CodeExecutionRecordNotActive, func(t *testing.T, f *serviceFixture) {
			f.changeRecord(t, func(record *model.Record) { record.Approval.ParentRecordID = "00000000-0000-0000-0000-000000000001" })
		}},
		{"malformed async association", v1.CodeOperationNotAssigned, func(t *testing.T, f *serviceFixture) {
			f.changeOperation(t, func(op *model.Operation) { op.AsyncOperationID = "not-a-uuid" })
		}},
		{"missing operation", v1.CodeOperationNotAssigned, func(t *testing.T, f *serviceFixture) { f.env.OperationID = "00000000-0000-0000-0000-000000000001" }},
		{"final operation", v1.CodeOperationNotAssigned, func(t *testing.T, f *serviceFixture) {
			_, err := f.store.CompleteOperation(t.Context(), f.env, holder, f.attempt, model.OperationSucceeded, nil)
			require.NoError(t, err)
		}},
		{"wrong input", v1.CodeOperationInputMismatch, func(t *testing.T, f *serviceFixture) { f.work.Input.Body = []byte(`{"changed":true}`) }},
		{"wrong action", v1.CodeGrantScopeExceeded, func(t *testing.T, f *serviceFixture) { f.work.Action = "Contoso.Test/widgets/delete" }},
		{"unavailable authority", v1.CodeAuthorizationUnavailable, func(t *testing.T, f *serviceFixture) {
			f.options.Reader = unavailableReader{}
			var err error
			f.service, err = NewService(f.options)
			require.NoError(t, err)
		}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			f := newServiceFixture(t, "PUT")
			statusID := f.seedStatus(t)
			tt.edit(t, f)
			obj := &database.Object{Metadata: database.Metadata{ID: resourceID}, Data: map[string]any{"output": true}}
			for _, err := range []error{
				f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, obj),
				f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, resourceID),
				f.service.UpdateProvisioningState(f.ctx, f.env, f.attempt, f.work, resourceID, v1.ProvisioningStateUpdating),
				f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{State: v1.ProvisioningStateUpdating}),
			} {
				denialCode(t, err, tt.code)
			}
			require.Zero(t, f.db.saves)
			obj, err := f.db.Get(t.Context(), statusID)
			require.NoError(t, err)
			var status statusmanager.Status
			require.NoError(t, obj.As(&status))
			require.Equal(t, v1.ProvisioningStateAccepted, status.Status)
		})
	}
}

type unavailableReader struct{}

func (unavailableReader) GetRecord(context.Context, string) (*model.Record, string, error) {
	return nil, "", errors.New("authority unavailable")
}
func (unavailableReader) GetOperation(context.Context, string, string) (*model.OperationRead, error) {
	return nil, errors.New("authority unavailable")
}

func TestServiceAdmissionAllowsCompletionAndRechecksNextCall(t *testing.T) {
	for _, event := range []string{"revocation", "lease expiry", "record expiry", "completion", "reclaim"} {
		t.Run(event, func(t *testing.T) {
			f := newServiceFixture(t, "PUT")
			nextCode := v1.CodeOperationNotAssigned
			if event == "revocation" || event == "record expiry" {
				nextCode = v1.CodeExecutionRecordNotActive
			}
			f.db.beforeSave = func() {
				f.db.beforeSave = nil
				switch event {
				case "revocation":
					f.revoke(t)
				case "lease expiry":
					f.now = f.now.Add(time.Minute)
				case "record expiry":
					f.now = f.now.Add(time.Hour)
				case "completion":
					_, err := f.store.CompleteOperation(t.Context(), f.env, holder, f.attempt, model.OperationSucceeded, nil)
					require.NoError(t, err)
				case "reclaim":
					f.now = f.now.Add(time.Minute + executionstore.LeaseReclaimMargin)
					claim, err := f.store.ClaimOperation(t.Context(), f.env, holder, f.work, time.Minute)
					require.NoError(t, err)
					require.Greater(t, claim.Attempt().Generation, f.attempt.Generation)
				}
			}
			obj := &database.Object{Metadata: database.Metadata{ID: resourceID}, Data: map[string]any{"admitted": true}}
			require.NoError(t, f.db.Client.Save(t.Context(), obj))
			require.NoError(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, obj, database.WithETag(obj.ETag)))
			second, err := NewService(f.options)
			require.NoError(t, err)
			denialCode(t, second.SaveResource(f.ctx, f.env, f.attempt, f.work, obj), nextCode)
			require.Equal(t, 1, f.db.saves)
		})
	}
}

func TestServiceTypedStatusProjection(t *testing.T) {
	f := newServiceFixture(t, "PUT")
	id := f.seedStatus(t)
	before, err := f.db.Get(t.Context(), id)
	require.NoError(t, err)
	var original statusmanager.Status
	require.NoError(t, before.As(&original))
	f.now = f.now.Add(time.Second)
	require.NoError(t, f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{
		State: v1.ProvisioningStateFailed, Error: &v1.ErrorDetails{Code: "Failure", Message: "failed"},
	}))
	obj, err := f.db.Get(t.Context(), id)
	require.NoError(t, err)
	var status statusmanager.Status
	require.NoError(t, obj.As(&status))
	expected := original
	expected.Status, expected.LastUpdatedTime, expected.EndTime = v1.ProvisioningStateFailed, f.now, &f.now
	expected.Error = &v1.ErrorDetails{Code: "Failure", Message: "failed"}
	require.Equal(t, expected, status)
}

func TestServicePreservesUntouchedStatusFields(t *testing.T) {
	f := newServiceFixture(t, "DELETE")
	id := f.seedStatus(t)
	var document map[string]any
	f.editStored(t, id, func(data map[string]any) {
		data["futureField"] = map[string]any{"nested": "preserved"}
		document = data
	})
	require.NoError(t, f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{State: v1.ProvisioningStateDeleting}))
	obj, err := f.db.Get(t.Context(), id)
	require.NoError(t, err)
	var updated map[string]any
	require.NoError(t, obj.As(&updated))
	for key, value := range document {
		if key != "status" && key != "lastUpdatedTime" {
			require.Equal(t, value, updated[key], key)
		}
	}
	require.NotContains(t, updated, "endTime")
	require.NotContains(t, updated, "error")
}

func TestServiceRejectsMismatchedStatusAssociation(t *testing.T) {
	for name, tt := range map[string]struct {
		field string
		value func(*serviceFixture, *testing.T) string
	}{
		"id":         {"id", func(*serviceFixture, *testing.T) string { return "other" }},
		"name":       {"name", func(*serviceFixture, *testing.T) string { return "other" }},
		"resourceID": {"resourceID", func(*serviceFixture, *testing.T) string { return "other" }},
		"location":   {"location", func(*serviceFixture, *testing.T) string { return "other" }},
		"unicode id": {"id", func(f *serviceFixture, t *testing.T) string {
			return strings.Replace(f.statusID(t), "operationstatuses", "operationſtatuses", 1)
		}},
		"unicode resourceID": {"resourceID", func(*serviceFixture, *testing.T) string {
			return strings.Replace(resourceID, "/widgets/", "/widgetſ/", 1)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newServiceFixture(t, "PUT")
			f.editStored(t, f.seedStatus(t), func(data map[string]any) { data[tt.field] = tt.value(f, t) })
			denialCode(t, f.updateProjection("status"), v1.CodeGrantScopeExceeded)
			require.Zero(t, f.db.saves)
		})
	}
}

func TestServiceRejectsOtherTargetsAndBadState(t *testing.T) {
	f := newServiceFixture(t, "PUT")
	for _, target := range []string{resourceID + "2", f.statusID(t), resourceID + "/children/child"} {
		obj := &database.Object{Metadata: database.Metadata{ID: target}, Data: map[string]any{}}
		denialCode(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, obj), v1.CodeGrantScopeExceeded)
		denialCode(t, f.service.DeleteResource(f.ctx, f.env, f.attempt, f.work, target), v1.CodeGrantScopeExceeded)
		denialCode(t, f.service.UpdateProvisioningState(f.ctx, f.env, f.attempt, f.work, target, v1.ProvisioningStateUpdating), v1.CodeGrantScopeExceeded)
	}
	require.Error(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, nil))
	require.Error(t, f.service.UpdateProvisioningState(f.ctx, f.env, f.attempt, f.work, resourceID, v1.ProvisioningState("arbitrary")))
	require.Error(t, f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{State: v1.ProvisioningState("arbitrary")}))
	require.Zero(t, f.db.saves)
}

func TestNewServiceRejectsMissingDependencies(t *testing.T) {
	f := newServiceFixture(t, "PUT")
	for _, edit := range []func(*Options){
		func(o *Options) { o.Database = nil },
		func(o *Options) { o.Inventory = nil },
		func(o *Options) { o.Reader = nil },
		func(o *Options) { o.Identity = nil },
		func(o *Options) { o.Catalog = nil },
		func(o *Options) { o.Now = nil },
		func(o *Options) { o.Location = "" },
		func(o *Options) { o.Location = "../other" },
		func(o *Options) { o.Location = "local/other" },
	} {
		options := f.options
		edit(&options)
		_, err := NewService(options)
		require.Error(t, err)
	}
}

func TestServicePropagatesBackendFailures(t *testing.T) {
	f := newServiceFixture(t, "PUT")
	f.db.saveErr = errors.New("backend unavailable")
	obj := &database.Object{Metadata: database.Metadata{ID: resourceID}, Data: map[string]any{"output": true}}
	require.ErrorIs(t, f.service.SaveResource(f.ctx, f.env, f.attempt, f.work, obj, database.WithETag("existing")), f.db.saveErr)
	require.ErrorIs(t, f.service.UpdateProvisioningState(f.ctx, f.env, f.attempt, f.work, resourceID, v1.ProvisioningStateUpdating), &database.ErrNotFound{})
	require.ErrorIs(t, f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{State: v1.ProvisioningStateUpdating}), &database.ErrNotFound{})
}

type fixedGetClient struct {
	database.Client
	object *database.Object
}

func (c fixedGetClient) Get(context.Context, string, ...database.GetOptions) (*database.Object, error) {
	return c.object, nil
}

func TestServiceRejectsMalformedStoredObjects(t *testing.T) {
	for _, projection := range []string{"resource", "status"} {
		for _, bad := range []string{"nil object", "wrong key", "missing etag", "unencodable payload", "array payload", "null payload"} {
			t.Run(projection+"/"+bad, func(t *testing.T) {
				f := newServiceFixture(t, "PUT")
				obj, err := f.db.Get(t.Context(), f.seedProjection(t, projection))
				require.NoError(t, err)
				switch bad {
				case "nil object":
					obj = nil
				case "wrong key":
					obj.ID = resourceID + "2"
				case "missing etag":
					obj.ETag = ""
				case "unencodable payload":
					obj.Data = make(chan int)
				case "array payload":
					obj.Data = []any{}
				case "null payload":
					obj.Data = nil
				}
				f.options.Database = fixedGetClient{Client: f.db, object: obj}
				f.service, err = NewService(f.options)
				require.NoError(t, err)
				require.Error(t, f.updateProjection(projection))
				require.Zero(t, f.db.saves)
			})
		}
	}
}

func TestServiceTypedUpdatesPreserveTargetETagConflicts(t *testing.T) {
	for _, projection := range []string{"resource", "status"} {
		t.Run(projection, func(t *testing.T) {
			f := newServiceFixture(t, "PUT")
			id := f.seedProjection(t, projection)
			f.db.beforeSave = func() { f.editStored(t, id, func(data map[string]any) { data["concurrentField"] = "preserved" }) }
			require.ErrorIs(t, f.updateProjection(projection), &database.ErrConcurrency{})
			obj, err := f.db.Get(t.Context(), id)
			require.NoError(t, err)
			var document map[string]any
			require.NoError(t, obj.As(&document))
			require.Equal(t, "preserved", document["concurrentField"])
		})
	}
}

func TestServiceRejectsUnencodableStatusError(t *testing.T) {
	f := newServiceFixture(t, "PUT")
	f.seedStatus(t)
	err := f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{
		State: v1.ProvisioningStateFailed,
		Error: &v1.ErrorDetails{AdditionalInfo: []*v1.ErrorAdditionalInfo{{Info: map[string]any{"invalid": make(chan int)}}}},
	})
	var unsupported *json.UnsupportedTypeError
	require.ErrorAs(t, err, &unsupported)
	require.Zero(t, f.db.saves)
}

func TestServiceHolderHandoffUsesReleasedGeneration(t *testing.T) {
	f := newServiceFixture(t, "PUT")
	f.seedStatus(t)
	api, err := executionstore.NewWorkerLeaseAPI(f.store, contextIdentity{}, time.Minute)
	require.NoError(t, err)
	_, err = api.Claim(f.ctx, f.env, f.work)
	require.ErrorIs(t, err, executionstore.ErrLeaseHeld)
	require.NoError(t, f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{State: v1.ProvisioningStateAccepted}))
	require.NoError(t, api.Release(f.ctx, f.env, f.attempt))
	require.NoError(t, api.Release(f.ctx, f.env, f.attempt))
	denialCode(t, f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{State: v1.ProvisioningStateUpdating}), v1.CodeOperationNotAssigned)
	workerClaim, err := api.Claim(f.ctx, f.env, f.work)
	require.NoError(t, err, "release must permit immediate worker claim without advancing the clock")
	require.Equal(t, f.attempt.Generation+1, workerClaim.Attempt().Generation)
	require.NotEqual(t, f.attempt.ID, workerClaim.Attempt().ID)
	second, err := NewService(f.options)
	require.NoError(t, err)
	require.NoError(t, second.UpdateStatus(f.ctx, f.env, workerClaim.Attempt(), f.work, StatusUpdate{State: v1.ProvisioningStateUpdating}))
	denialCode(t, f.service.UpdateStatus(f.ctx, f.env, f.attempt, f.work, StatusUpdate{State: v1.ProvisioningStateFailed}), v1.CodeOperationNotAssigned)
	require.ErrorIs(t, api.Release(f.ctx, f.env, f.attempt), executionstore.ErrNotLeaseHolder)
	_, err = api.Claim(f.ctx, f.env, f.work)
	require.ErrorIs(t, err, executionstore.ErrLeaseHeld)
}

func TestOutputScope(t *testing.T) {
	const env = "/planes/radius/local/resourceGroups/g/providers/Radius.Core/environments/e"
	const app = "/planes/radius/local/resourceGroups/g/providers/Radius.Core/applications/a"
	require.Equal(t, model.OutputScope{Application: app, Environment: env},
		outputScope(map[string]any{"properties": map[string]any{"application": app, "environment": env}}))
	require.Equal(t, model.OutputScope{Environment: env},
		outputScope(map[string]any{"properties": map[string]any{"environment": env}}))
	require.Equal(t, model.OutputScope{}, outputScope(map[string]any{"name": "x"}))
	require.Equal(t, model.OutputScope{}, outputScope(map[string]any{"properties": "not an object"}))
}
