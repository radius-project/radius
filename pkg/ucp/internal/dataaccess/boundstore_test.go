// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
	"github.com/radius-project/radius/pkg/to"
	wire "github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/stretchr/testify/require"
)

// handlerCaller sends the provider store's requests through UCP's real handler
// as one verified component.
type handlerCaller struct {
	handler  http.Handler
	identity context.Context
}

func (c handlerCaller) call(suffix string, input, output any) error {
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}
	r := httptest.NewRequest("POST", wire.Path+"/"+suffix, bytes.NewReader(data)).WithContext(c.identity)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	c.handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		var failure v1.ErrorResponse
		if err := json.Unmarshal(w.Body.Bytes(), &failure); err != nil || failure.Error == nil {
			return &wire.RemoteError{Status: w.Code}
		}
		return &wire.RemoteError{Status: w.Code, Details: *failure.Error}
	}
	if output == nil {
		return nil
	}
	return json.Unmarshal(w.Body.Bytes(), output)
}

func (c handlerCaller) Get(_ context.Context, request wire.Read) (*wire.Object, error) {
	var out wire.Object
	return &out, c.call("get", request, &out)
}

func (c handlerCaller) Save(_ context.Context, request wire.Save) (*wire.Object, error) {
	var out wire.Object
	return &out, c.call("save", request, &out)
}

func (c handlerCaller) Delete(_ context.Context, request wire.Target) error {
	return c.call("delete", request, nil)
}

// TestProviderStoreThroughDataAccessAuthority drives the provider-side store
// that portable providers use against UCP's real data-access authority.
func TestProviderStoreThroughDataAccessAuthority(t *testing.T) {
	m := newServiceFixture(t, "PUT")
	identity, err := NewContextIdentity("radius-system")
	require.NoError(t, err)
	m.options.Identity = identity
	m.service, err = NewService(m.options)
	require.NoError(t, err)
	f := newReadFixture(t)
	handler, err := NewHandler(m.service, f.reader, identity)
	require.NoError(t, err)

	seed := &database.Object{Metadata: database.Metadata{ID: resourceID}, Data: map[string]any{"properties": map[string]any{"state": "old"}}}
	require.NoError(t, m.db.Client.Save(t.Context(), seed, database.WithCreateOnly()))
	unchanged := func(t *testing.T) {
		t.Helper()
		got, err := m.db.Client.Get(t.Context(), resourceID)
		require.NoError(t, err)
		require.Equal(t, seed.ETag, got.ETag)
		require.Equal(t, seed.Data, got.Data)
	}
	held := wire.Operation{Envelope: m.env, Attempt: m.attempt, Work: m.work}
	update := func() *database.Object {
		return &database.Object{Metadata: database.Metadata{ID: resourceID}, Data: map[string]any{"properties": map[string]any{"state": "new"}}}
	}

	t.Run("rogue component holding no lease is denied", func(t *testing.T) {
		rogue := wire.NewOperationStore(handlerCaller{handler: handler, identity: verifiedTokenContext(t, m.now, "applications-rp")}, held)
		err := rogue.Save(t.Context(), update(), database.WithETag(seed.ETag))
		var remote *wire.RemoteError
		require.ErrorAs(t, err, &remote)
		require.Equal(t, http.StatusForbidden, remote.Status)
		require.Error(t, rogue.Delete(t.Context(), resourceID))
		unchanged(t)
	})

	t.Run("assigned holder cannot write an unassigned target", func(t *testing.T) {
		other := "/planes/radius/local/resourceGroups/team/providers/Contoso.Test/widgets/other"
		store := wire.NewOperationStore(handlerCaller{handler: handler, identity: verifiedTokenContext(t, m.now, "dynamic-rp")}, held)
		err := store.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: other}, Data: map[string]any{}}, database.WithCreateOnly())
		var remote *wire.RemoteError
		require.ErrorAs(t, err, &remote)
		require.Equal(t, http.StatusForbidden, remote.Status)
		_, err = m.db.Client.Get(t.Context(), other)
		require.ErrorIs(t, err, &database.ErrNotFound{})
		unchanged(t)
	})

	t.Run("forged attempt is denied", func(t *testing.T) {
		forged := held
		forged.Attempt.ID = "forged"
		store := wire.NewOperationStore(handlerCaller{handler: handler, identity: verifiedTokenContext(t, m.now, "dynamic-rp")}, forged)
		require.Error(t, store.Save(t.Context(), update(), database.WithETag(seed.ETag)))
		unchanged(t)
	})

	t.Run("unconditional upsert never leaves the provider", func(t *testing.T) {
		before := m.db.saves
		store := wire.NewOperationStore(handlerCaller{handler: handler, identity: verifiedTokenContext(t, m.now, "dynamic-rp")}, held)
		require.ErrorIs(t, store.Save(t.Context(), update()), &database.ErrInvalid{})
		require.Equal(t, before, m.db.saves)
		unchanged(t)
	})

	t.Run("assigned holder updates its target", func(t *testing.T) {
		store := wire.NewOperationStore(handlerCaller{handler: handler, identity: verifiedTokenContext(t, m.now, "dynamic-rp")}, held)
		obj := update()
		require.NoError(t, store.Save(t.Context(), obj, database.WithETag(seed.ETag)))
		require.NotEmpty(t, obj.ETag)
		require.NotEqual(t, seed.ETag, obj.ETag)
		got, err := m.db.Client.Get(t.Context(), resourceID)
		require.NoError(t, err)
		require.Equal(t, obj.ETag, got.ETag)
		require.Equal(t, "new", got.Data.(map[string]any)["properties"].(map[string]any)["state"])

		require.ErrorIs(t, store.Save(t.Context(), update(), database.WithETag(seed.ETag)), &database.ErrConcurrency{}, "a stale ETag is a conflict, not an overwrite")
	})
}

func (c handlerCaller) UpdateCleanupInventory(_ context.Context, request wire.CleanupInventory) (*wire.Object, error) {
	var out wire.Object
	return &out, c.call("cleanup", request, &out)
}

// TestDeleteCleanupInventoryThroughDataAccessAuthority drives the recipe cleanup
// inventory update that a held DELETE persists before deleting infrastructure.
func TestDeleteCleanupInventoryThroughDataAccessAuthority(t *testing.T) {
	m := newServiceFixture(t, "DELETE")
	identity, err := NewContextIdentity("radius-system")
	require.NoError(t, err)
	m.options.Identity = identity
	m.service, err = NewService(m.options)
	require.NoError(t, err)
	handler, err := NewHandler(m.service, newReadFixture(t).reader, identity)
	require.NoError(t, err)

	seed := &database.Object{Metadata: database.Metadata{ID: resourceID}, Data: map[string]any{
		"name": "widget",
		"properties": map[string]any{
			"state":  "kept",
			"recipe": map[string]any{"name": "default"},
			"status": map[string]any{"compute": map[string]any{"kind": "kubernetes"}, "pendingRecipeDeployments": []any{"first", "second"}},
		},
	}}
	require.NoError(t, m.db.Client.Save(t.Context(), seed, database.WithCreateOnly()))
	held := wire.Operation{Envelope: m.env, Attempt: m.attempt, Work: m.work}
	store := wire.NewOperationStore(handlerCaller{handler: handler, identity: verifiedTokenContext(t, m.now, "dynamic-rp")}, held)
	cleanup, ok := store.(wire.CleanupInventoryStore)
	require.True(t, ok)
	output, err := resources.ParseResource("/planes/kubernetes/local/namespaces/default/providers/core/Secret/recovered")
	require.NoError(t, err)
	outputs := []rpv1.OutputResource{{ID: output, RadiusManaged: to.Ptr(true)}}

	t.Run("held delete still cannot replace the resource", func(t *testing.T) {
		err := store.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: resourceID}, Data: map[string]any{"properties": map[string]any{}}}, database.WithETag(seed.ETag))
		var remote *wire.RemoteError
		require.ErrorAs(t, err, &remote)
		require.Equal(t, http.StatusForbidden, remote.Status)
		require.Equal(t, v1.CodeGrantScopeExceeded, remote.Details.Code)
	})

	t.Run("rogue component holding no lease is denied", func(t *testing.T) {
		rogue := wire.NewOperationStore(handlerCaller{handler: handler, identity: verifiedTokenContext(t, m.now, "applications-rp")}, held)
		_, err := rogue.(wire.CleanupInventoryStore).SaveCleanupInventory(t.Context(), resourceID, seed.ETag, outputs, []string{"second"})
		var remote *wire.RemoteError
		require.ErrorAs(t, err, &remote)
		require.Equal(t, http.StatusForbidden, remote.Status)
	})

	t.Run("other target is denied", func(t *testing.T) {
		_, err := cleanup.SaveCleanupInventory(t.Context(), resourceID+"2", seed.ETag, outputs, nil)
		var remote *wire.RemoteError
		require.ErrorAs(t, err, &remote)
		require.Equal(t, http.StatusForbidden, remote.Status)
	})

	got, err := m.db.Client.Get(t.Context(), resourceID)
	require.NoError(t, err)
	require.Equal(t, seed.ETag, got.ETag, "denied requests do not write")

	t.Run("held delete updates only the cleanup inventory", func(t *testing.T) {
		etag, err := cleanup.SaveCleanupInventory(t.Context(), resourceID, seed.ETag, outputs, []string{"second"})
		require.NoError(t, err)
		require.NotEqual(t, seed.ETag, etag)
		stored, err := m.db.Client.Get(t.Context(), resourceID)
		require.NoError(t, err)
		require.Equal(t, etag, stored.ETag)
		data := map[string]any{}
		require.NoError(t, stored.As(&data))
		require.Equal(t, "widget", data["name"])
		properties := data["properties"].(map[string]any)
		require.Equal(t, "kept", properties["state"])
		require.Equal(t, map[string]any{"name": "default"}, properties["recipe"])
		status := properties["status"].(map[string]any)
		require.Equal(t, map[string]any{"kind": "kubernetes"}, status["compute"])
		require.Equal(t, []any{"second"}, status["pendingRecipeDeployments"])
		require.Len(t, status["outputResources"], 1)

		_, err = cleanup.SaveCleanupInventory(t.Context(), resourceID, seed.ETag, outputs, nil)
		require.ErrorIs(t, err, &database.ErrConcurrency{}, "a stale ETag is a conflict, not an overwrite")

		etag, err = cleanup.SaveCleanupInventory(t.Context(), resourceID, etag, outputs, nil)
		require.NoError(t, err)
		stored, err = m.db.Client.Get(t.Context(), resourceID)
		require.NoError(t, err)
		require.Equal(t, etag, stored.ETag)
		require.NoError(t, stored.As(&data))
		require.NotContains(t, data["properties"].(map[string]any)["status"], "pendingRecipeDeployments", "an empty inventory is removed")
	})
}

// TestWriteCannotUpdateCleanupInventory keeps the cleanup inventory update delete-only.
func TestWriteCannotUpdateCleanupInventory(t *testing.T) {
	m := newServiceFixture(t, "PUT")
	seed := &database.Object{Metadata: database.Metadata{ID: resourceID}, Data: map[string]any{"properties": map[string]any{}}}
	require.NoError(t, m.db.Client.Save(t.Context(), seed, database.WithCreateOnly()))
	_, err := m.service.UpdateCleanupInventory(m.ctx, m.env, m.attempt, m.work, resourceID, seed.ETag, nil, []string{"pending"})
	var denied *authz.DeniedError
	require.ErrorAs(t, err, &denied)
	require.Equal(t, v1.CodeGrantScopeExceeded, denied.Code)
}
