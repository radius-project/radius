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
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	executionstore "github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/dependency"
	"github.com/stretchr/testify/require"
)

const (
	readScope    = "/planes/radius/local/resourceGroups/rg"
	readResource = readScope + "/providers/Applications.Core/containers/frontend"
	readTarget   = readScope + "/providers/Radius.Core/environments/env"
	readFallback = readScope + "/providers/Radius.Security/secrets/exact"
)

type readBackend struct {
	database.Client
	reads    int
	before   func()
	result   *database.Object
	err      error
	override bool
}

func (b *readBackend) Get(ctx context.Context, id string, options ...database.GetOptions) (*database.Object, error) {
	b.reads++
	if b.before != nil {
		b.before()
	}
	if b.override {
		return b.result, b.err
	}
	return b.Client.Get(ctx, id, options...)
}

type readFixture struct {
	*serviceFixture
	backend *readBackend
	reader  *ResourceReader
	options executionstore.DependencyReadOptions
	request executionstore.DependencyRead
	root    string
}

func readAuthorityOptions(t *testing.T, f *serviceFixture) executionstore.DependencyReadOptions {
	t.Helper()
	router, err := executionstore.NewConfiguredRouter("ucpd.radius-system.svc", []executionstore.ComponentOwnership{
		{Component: holder, Namespaces: []string{"Applications.Core"}},
		{Component: "core-rp.radius-system.svc", Namespaces: []string{"Radius.Core", "Radius.Security"}},
	})
	require.NoError(t, err)
	return executionstore.DependencyReadOptions{
		Store: f.store, Identity: contextIdentity{}, Router: router, Dependencies: dependency.NewResolver(),
		Now: func() time.Time { return f.now }, ComponentMode: authz.ModeEnforce,
	}
}

func newReadFixture(t *testing.T) *readFixture {
	t.Helper()
	f := &serviceFixture{
		now: time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC),
		ctx: context.WithValue(t.Context(), testIdentityKey{}, holder), authority: &stateClient{Client: inmemory.NewClient()},
	}
	f.store = executionstore.NewStore(f.authority, func() time.Time { return f.now })
	f.work = model.RoutedWork{ResourceID: readResource, Action: "Applications.Core/containers/write", Input: model.Input{
		Method: "PUT", Path: readResource, APIVersion: "2023-10-01-preview",
		Body: []byte(`{"properties":{"application":"` + readScope + `/providers/Applications.Core/applications/app","environment":"` +
			readTarget + `","container":{"image":"web"}}}`),
	}}
	approval := model.Approval{
		Subject: "fixture-user", Submitter: "bicep-de.radius-system.svc", Application: "/app", Environment: "/env",
		TemplateDigest: "sha256:fixture", Actions: []string{f.work.Action, "Radius.Security/secrets/write"},
		Targets: []string{readResource, readFallback}, Bounds: []model.ActionTarget{
			{Action: f.work.Action, Target: readResource},
			{Action: "Radius.Security/secrets/write", Target: readFallback},
		}, Routes: []model.ActionTarget{
			{Action: f.work.Action, Target: readResource},
			{Action: "Radius.Security/secrets/write", Target: readFallback},
		},
	}
	root, etag, err := f.store.CreateRecord(t.Context(), approval, f.now.Add(time.Hour))
	require.NoError(t, err)
	approval.ParentRecordID = root.ID
	record, etag, err := f.store.CreateNestedRecord(t.Context(), root.ID, etag, approval, root.ExpiresAt)
	require.NoError(t, err)
	f.startOperation(t, record.ID, etag, strings.ToLower(readResource))
	r := &readFixture{serviceFixture: f, root: root.ID, backend: &readBackend{Client: inmemory.NewClient()}}
	r.options = readAuthorityOptions(t, f)
	r.request = executionstore.DependencyRead{Target: readTarget, Parent: &executionstore.ParentWork{
		Envelope: f.env, Attempt: f.attempt, Work: f.work,
	}}
	r.rebuild(t)
	for _, id := range []string{readResource, readTarget, readFallback} {
		require.NoError(t, r.backend.Client.Save(t.Context(), &database.Object{
			Metadata: database.Metadata{ID: id}, Data: map[string]any{"value": id},
		}))
	}
	return r
}

func (r *readFixture) rebuild(t *testing.T) {
	t.Helper()
	authority, err := executionstore.NewDependencyReadAuthority(r.options)
	require.NoError(t, err)
	r.reader, err = NewResourceReader(r.backend, authority)
	require.NoError(t, err)
}

func TestResourceReaderRequiresTrustedDependencies(t *testing.T) {
	f := newReadFixture(t)
	authority, err := executionstore.NewDependencyReadAuthority(f.options)
	require.NoError(t, err)
	reader, err := NewResourceReader(nil, authority)
	require.Error(t, err)
	require.Nil(t, reader)
	reader, err = NewResourceReader(f.backend, nil)
	require.Error(t, err)
	require.Nil(t, reader)
}

func TestResourceReaderExactGets(t *testing.T) {
	for _, tt := range []struct {
		name, target string
		owned        bool
	}{
		{"owned type without deployment approval", readResource, true},
		{"exact declared dependency", readTarget, false},
		{"record target after supported extraction", readFallback, false},
		{"case equivalent exact dependency", strings.ToLower(readTarget), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newReadFixture(t)
			f.request.Target = tt.target
			if tt.owned {
				f.request.Parent = nil
				f.revoke(t)
			}
			obj, err := f.reader.GetResource(f.ctx, f.request)
			require.NoError(t, err)
			require.True(t, model.SameID(tt.target, obj.ID))
			require.Equal(t, 1, f.backend.reads)
		})
	}
}

func TestResourceReaderDenialsNeverReadBackend(t *testing.T) {
	for _, tt := range []struct {
		name, code string
		edit       func(*testing.T, *readFixture)
	}{
		{"owned read still authenticates", v1.CodeInvalidAuthenticationInfo, func(t *testing.T, f *readFixture) {
			f.ctx = t.Context()
			f.request = executionstore.DependencyRead{Target: readResource}
		}},
		{"nonowned no parent", v1.CodeOperationNotAssigned, func(t *testing.T, f *readFixture) { f.request.Parent = nil }},
		{"cross owner attempt", v1.CodeOperationNotAssigned, func(t *testing.T, f *readFixture) {
			f.ctx = context.WithValue(t.Context(), testIdentityKey{}, "other-rp.radius-system.svc")
		}},
		{"stale attempt", v1.CodeOperationNotAssigned, func(t *testing.T, f *readFixture) {
			f.request.Parent.Attempt.ID = "00000000-0000-4000-8000-000000000001"
		}},
		{"stale generation", v1.CodeOperationNotAssigned, func(t *testing.T, f *readFixture) { f.request.Parent.Attempt.Generation++ }},
		{"hash tamper", v1.CodeOperationInputMismatch, func(t *testing.T, f *readFixture) { f.request.Parent.Work.Input.Body = []byte(`{}`) }},
		{"expired lease", v1.CodeOperationNotAssigned, func(t *testing.T, f *readFixture) { f.now = f.now.Add(time.Minute) }},
		{"expired record", v1.CodeExecutionRecordNotActive, func(t *testing.T, f *readFixture) { f.now = f.now.Add(time.Hour) }},
		{"revoked record", v1.CodeExecutionRecordNotActive, func(t *testing.T, f *readFixture) { f.revoke(t) }},
		{"final operation", v1.CodeOperationNotAssigned, func(t *testing.T, f *readFixture) {
			_, err := f.store.CompleteOperation(t.Context(), f.env, holder, f.attempt, model.OperationSucceeded, nil)
			require.NoError(t, err)
		}},
		{"revoked ancestor", v1.CodeExecutionRecordNotActive, func(t *testing.T, f *readFixture) {
			endAncestorWithoutCascade(t, f.serviceFixture, f.root, model.RecordRevoked)
		}},
		{"ancestor scope corruption", v1.CodeGrantScopeExceeded, func(t *testing.T, f *readFixture) {
			editAncestor(t, f.serviceFixture, f.root, func(r *model.Record) { r.Approval.Bounds[0].Target += "other" })
		}},
		{"missing ancestor", v1.CodeExecutionRecordNotActive, func(t *testing.T, f *readFixture) {
			key, err := model.RecordKey(f.root)
			require.NoError(t, err)
			require.NoError(t, f.authority.Delete(t.Context(), key))
		}},
		{"unavailable authority", v1.CodeAuthorizationUnavailable, func(t *testing.T, f *readFixture) {
			store := *f.store
			store.Reader = unavailableReader{}
			f.options.Store = &store
			f.rebuild(t)
		}},
		{"scope", v1.CodeGrantScopeExceeded, func(t *testing.T, f *readFixture) { f.request.Target = readScope }},
		{"owned collection", v1.CodeGrantScopeExceeded, func(t *testing.T, f *readFixture) {
			f.request.Target = readScope + "/providers/Applications.Core/containers"
		}},
		{"malformed target", v1.CodeGrantScopeExceeded, func(t *testing.T, f *readFixture) { f.request.Target = "not-a-resource" }},
		{"exact dependency not prefix", v1.CodeGrantScopeExceeded, func(t *testing.T, f *readFixture) { f.request.Target += "other" }},
		{"no transitive recipepack traversal", v1.CodeGrantScopeExceeded, func(t *testing.T, f *readFixture) {
			f.request.Target = readScope + "/providers/Radius.Core/recipePacks/transitive"
		}},
		{"no transitive secret traversal", v1.CodeGrantScopeExceeded, func(t *testing.T, f *readFixture) {
			f.request.Target = readScope + "/providers/Radius.Security/secrets/transitive"
		}},
		{"unsupported version denies even record target", v1.CodeAuthorizationUnavailable, func(t *testing.T, f *readFixture) {
			f.request.Target = readFallback
			f.request.Parent.Work.Input.APIVersion = "2099-01-01"
			f.changeOperation(t, func(op *model.Operation) {
				binding, err := model.BindInput(strings.ToLower(readResource), f.work.Action, holder, f.request.Parent.Work.Input)
				require.NoError(t, err)
				op.Approval = binding
			})
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newReadFixture(t)
			tt.edit(t, f)
			obj, err := f.reader.GetResource(f.ctx, f.request)
			denialCode(t, err, tt.code)
			require.Nil(t, obj)
			require.Zero(t, f.backend.reads)
		})
	}
}

func TestResourceReaderNoModeBypass(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, ""} {
		t.Run(string(mode), func(t *testing.T) {
			f := newReadFixture(t)
			f.options.ComponentMode = mode
			f.rebuild(t)
			f.request = executionstore.DependencyRead{Target: readResource}
			obj, err := f.reader.GetResource(f.ctx, f.request)
			require.ErrorIs(t, err, executionstore.ErrEnforcementDisabled)
			require.Nil(t, obj)
			require.Zero(t, f.backend.reads)
		})
	}
}

func TestResourceReaderDeniesUnprovenOperations(t *testing.T) {
	for _, tt := range []struct {
		name, target, code string
		fixture            func(*testing.T) *serviceFixture
		cause              error
	}{
		{"nil controller denies provenance", readTarget, v1.CodeGrantScopeExceeded, func(t *testing.T) *serviceFixture {
			f, _ := sourceServiceFixture(t, false)
			return f
		}, nil},
		{"unsupported operation type", resourceID, v1.CodeAuthorizationUnavailable, func(t *testing.T) *serviceFixture {
			return newServiceFixture(t, "PUT")
		}, dependency.ErrUnsupported},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := tt.fixture(t)
			authority, err := executionstore.NewDependencyReadAuthority(readAuthorityOptions(t, f))
			require.NoError(t, err)
			backend := &readBackend{Client: inmemory.NewClient()}
			reader, err := NewResourceReader(backend, authority)
			require.NoError(t, err)
			obj, err := reader.GetResource(f.ctx, executionstore.DependencyRead{Target: tt.target, Parent: &executionstore.ParentWork{
				Envelope: f.env, Attempt: f.attempt, Work: f.work,
			}})
			denialCode(t, err, tt.code)
			if tt.cause != nil {
				require.ErrorIs(t, err, tt.cause)
			}
			require.Nil(t, obj)
			require.Zero(t, backend.reads)
		})
	}
}

func TestResourceReaderHandoffFencesOldAttempt(t *testing.T) {
	f := newReadFixture(t)
	_, err := f.reader.GetResource(f.ctx, f.request)
	require.NoError(t, err)
	require.NoError(t, f.store.ReleaseLease(t.Context(), f.env, holder, f.attempt))
	claim, err := f.store.ClaimOperation(t.Context(), f.env, holder, f.work, time.Minute)
	require.NoError(t, err)
	require.Greater(t, claim.Attempt().Generation, f.attempt.Generation)
	obj, err := f.reader.GetResource(f.ctx, f.request)
	denialCode(t, err, v1.CodeOperationNotAssigned)
	require.Nil(t, obj)
	require.Equal(t, 1, f.backend.reads)
	f.request.Parent.Attempt = claim.Attempt()
	_, err = f.reader.GetResource(f.ctx, f.request)
	require.NoError(t, err)
	require.Equal(t, 2, f.backend.reads)
}

func TestResourceReaderBackendResults(t *testing.T) {
	for _, tt := range []struct {
		name   string
		result *database.Object
		err    error
	}{
		{"mismatched id", &database.Object{Metadata: database.Metadata{ID: readFallback}}, nil},
		{"missing id", &database.Object{}, nil},
		{"unicode folded id", &database.Object{Metadata: database.Metadata{ID: strings.Replace(readTarget, "/environments/", "/environmentſ/", 1)}}, nil},
		{"nil successful result", nil, nil},
		{"not found", nil, &database.ErrNotFound{ID: readTarget}},
		{"backend unavailable", nil, errors.New("backend unavailable")},
		{"object accompanied by error is not returned", &database.Object{Metadata: database.Metadata{ID: readTarget}}, errors.New("incomplete read")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newReadFixture(t)
			f.backend.result, f.backend.err = tt.result, tt.err
			f.backend.override = true
			obj, err := f.reader.GetResource(f.ctx, f.request)
			require.Nil(t, obj)
			if tt.err != nil {
				require.ErrorIs(t, err, tt.err)
			} else {
				require.ErrorIs(t, err, &database.ErrInvalid{})
			}
			require.Equal(t, 1, f.backend.reads)
		})
	}
}

func TestResourceReaderAdmittedCompletionAndNextCallDenial(t *testing.T) {
	for _, tt := range []struct {
		name, code string
		edit       func(*testing.T, *readFixture)
	}{
		{"record revoke", v1.CodeExecutionRecordNotActive, func(t *testing.T, f *readFixture) { f.revoke(t) }},
		{"ancestor revoke", v1.CodeExecutionRecordNotActive, func(t *testing.T, f *readFixture) {
			endAncestorWithoutCascade(t, f.serviceFixture, f.root, model.RecordRevoked)
		}},
		{"lease expiry", v1.CodeOperationNotAssigned, func(t *testing.T, f *readFixture) { f.now = f.now.Add(time.Minute) }},
		{"holder release", v1.CodeOperationNotAssigned, func(t *testing.T, f *readFixture) {
			require.NoError(t, f.store.ReleaseLease(t.Context(), f.env, holder, f.attempt))
		}},
		{"operation completion", v1.CodeOperationNotAssigned, func(t *testing.T, f *readFixture) {
			_, err := f.store.CompleteOperation(t.Context(), f.env, holder, f.attempt, model.OperationSucceeded, nil)
			require.NoError(t, err)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newReadFixture(t)
			f.backend.before = func() {
				f.backend.before = nil
				tt.edit(t, f)
			}
			obj, err := f.reader.GetResource(f.ctx, f.request)
			require.NoError(t, err)
			require.Equal(t, readTarget, obj.ID)
			require.Equal(t, 1, f.backend.reads)
			obj, err = f.reader.GetResource(f.ctx, f.request)
			denialCode(t, err, tt.code)
			require.Nil(t, obj)
			require.Equal(t, 1, f.backend.reads)
		})
	}
}
