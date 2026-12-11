// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
)

const boundTarget = "/planes/radius/local/resourceGroups/g/providers/Applications.Datastores/redisCaches/r"

var boundOperation = Operation{
	Envelope: execution.Envelope{RecordID: "record", OperationID: "operation"},
	Attempt:  execution.Attempt{ID: "attempt", Generation: 1},
	Work:     execution.RoutedWork{ResourceID: boundTarget, Action: "PUT", Input: execution.Input{Method: "PUT"}},
}

type fakeCaller struct {
	reads   []Read
	saves   []Save
	deletes []Target
	err     error
}

func (f *fakeCaller) Get(_ context.Context, request Read) (*Object, error) {
	f.reads = append(f.reads, request)
	if f.err != nil {
		return nil, f.err
	}
	return &Object{ID: request.Target, ETag: "read-etag", Data: json.RawMessage(`{"name":"r"}`)}, nil
}

func (f *fakeCaller) Save(_ context.Context, request Save) (*Object, error) {
	f.saves = append(f.saves, request)
	if f.err != nil {
		return nil, f.err
	}
	return &Object{ID: request.Object.ID, ETag: "saved-etag"}, nil
}

func (f *fakeCaller) Delete(_ context.Context, request Target) error {
	f.deletes = append(f.deletes, request)
	return f.err
}

type failingDirect struct{ database.Client }

func (failingDirect) Get(context.Context, string, ...database.GetOptions) (*database.Object, error) {
	panic("direct database access is not allowed")
}

func TestOperationContext(t *testing.T) {
	_, ok := OperationFromContext(t.Context())
	require.False(t, ok)

	_, ok = OperationFromContext(WithOperation(t.Context(), Operation{Envelope: boundOperation.Envelope}))
	require.False(t, ok, "an operation without a held attempt is not bound")

	op, ok := OperationFromContext(WithOperation(t.Context(), boundOperation))
	require.True(t, ok)
	require.Equal(t, boundOperation, op)
}

func TestOperationStore(t *testing.T) {
	caller := &fakeCaller{}
	store := NewOperationStore(caller, boundOperation)
	ctx := t.Context()

	obj, err := store.Get(ctx, "/planes/radius/local/resourceGroups/g/providers/Applications.Core/environments/env")
	require.NoError(t, err)
	require.Equal(t, "read-etag", obj.ETag)
	require.Equal(t, map[string]any{"name": "r"}, obj.Data)
	require.Len(t, caller.reads, 1)
	require.NotNil(t, caller.reads[0].Parent, "every read carries the held parent for dependency checks")
	require.Equal(t, boundOperation, *caller.reads[0].Parent)

	save := &database.Object{Metadata: database.Metadata{ID: boundTarget, ETag: "stale"}, Data: map[string]any{"a": 1}}
	require.NoError(t, store.Save(ctx, save, database.WithETag("current")))
	require.Equal(t, "saved-etag", save.ETag)
	require.Equal(t, Save{Operation: boundOperation, Object: Object{ID: boundTarget, Data: json.RawMessage(`{"a":1}`)}, ETag: "current"}, caller.saves[0])

	created := &database.Object{Metadata: database.Metadata{ID: boundTarget}, Data: map[string]any{}}
	require.NoError(t, store.Save(ctx, created, database.WithCreateOnly()))
	require.True(t, caller.saves[1].CreateOnly)
	require.Empty(t, caller.saves[1].ETag)

	require.NoError(t, store.Delete(ctx, boundTarget, database.WithETag("current")))
	require.Equal(t, []Target{{Operation: boundOperation, Target: boundTarget, ETag: "current"}}, caller.deletes)

	_, err = store.Query(ctx, database.Query{RootScope: "/planes/radius/local", ResourceType: "Applications.Core/environments"})
	require.ErrorIs(t, err, &database.ErrInvalid{})

	err = store.Save(ctx, &database.Object{Metadata: database.Metadata{ID: boundTarget}, Data: map[string]any{}})
	require.ErrorIs(t, err, &database.ErrInvalid{}, "unconditional writes are rejected locally")
	require.Len(t, caller.saves, 2)

	caller.err = &RemoteError{Status: 409, Details: v1.ErrorDetails{Code: "Conflict"}}
	err = store.Save(ctx, &database.Object{Metadata: database.Metadata{ID: boundTarget}, Data: map[string]any{}}, database.WithETag("e"))
	require.ErrorIs(t, err, &database.ErrConcurrency{}, "remote errors are preserved")

	caller.err = &RemoteError{Status: 404, Details: v1.ErrorDetails{Code: v1.CodeNotFound}}
	_, err = store.Get(ctx, boundTarget)
	require.True(t, errors.Is(&database.ErrNotFound{ID: boundTarget}, err), "GetResource matches NotFound with reversed errors.Is")
	err = store.Delete(ctx, boundTarget)
	require.True(t, errors.Is(&database.ErrNotFound{ID: boundTarget}, err))

	caller.err = &RemoteError{Status: 500, Details: v1.ErrorDetails{Code: v1.CodeInternal}}
	_, err = store.Get(ctx, boundTarget)
	require.IsType(t, &RemoteError{}, err, "unmapped failures keep their remote status")
}

func TestResolver(t *testing.T) {
	direct := failingDirect{}
	caller := &fakeCaller{}

	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		store, err := (&Resolver{Mode: mode, Client: caller, Direct: direct}).Store(t.Context())
		require.NoError(t, err)
		require.Equal(t, database.Client(direct), store)
	}

	var nilResolver *Resolver
	_, err := nilResolver.Store(t.Context())
	require.Error(t, err)

	for _, mode := range []authz.Mode{authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			requireDenied := func(err error, code string) {
				var denied *authz.DeniedError
				require.ErrorAs(t, err, &denied)
				require.Equal(t, code, denied.Code)
			}
			resolver := &Resolver{Mode: mode, Client: caller, Direct: direct}
			_, err := resolver.Store(t.Context())
			requireDenied(err, v1.CodeOperationNotAssigned)

			store, err := resolver.Store(WithOperation(t.Context(), boundOperation))
			require.NoError(t, err)
			_, err = store.Get(t.Context(), boundTarget)
			require.NoError(t, err)

			var typedNil *Client
			for _, client := range []Caller{nil, typedNil} {
				_, err = (&Resolver{Mode: mode, Client: client, Direct: direct}).Store(WithOperation(t.Context(), boundOperation))
				requireDenied(err, v1.CodeAuthorizationUnavailable)
			}
		})
	}
}
