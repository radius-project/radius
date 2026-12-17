// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
)

const statusID = "/planes/radius/local/providers/applications.core/locations/global/operationstatuses/op"

type recordedCall struct {
	path string
	body map[string]any
}

func newComponentServer(t *testing.T, respond func(path string) (int, any)) (*Client, *[]recordedCall) {
	t.Helper()
	calls := &[]recordedCall{}
	return stubClient(func(r *http.Request) (int, string) {
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		*calls = append(*calls, recordedCall{path: r.URL.Path, body: body})
		status, value := respond(r.URL.Path)
		data, err := json.Marshal(value)
		require.NoError(t, err)
		return status, string(data)
	}), calls
}

func TestComponentStoreUsesStandingOwnedReadsWithoutAnOperation(t *testing.T) {
	client, calls := newComponentServer(t, func(path string) (int, any) {
		switch path {
		case Path + "/" + OperationOwnedGet:
			return http.StatusOK, Object{ID: boundTarget, ETag: "e1", Data: json.RawMessage(`{"name":"c"}`)}
		case Path + "/" + OperationList:
			return http.StatusOK, ListResult{Items: []Object{{ID: boundTarget, ETag: "e1", Data: json.RawMessage(`{}`)}}, PaginationToken: "next"}
		}
		return http.StatusNotFound, v1.ErrorResponse{Error: &v1.ErrorDetails{Code: v1.CodeNotFound}}
	})
	store := NewComponentStore(client)
	obj, err := store.Get(t.Context(), boundTarget)
	require.NoError(t, err)
	require.Equal(t, "e1", obj.ETag)
	require.Equal(t, map[string]any{"name": "c"}, obj.Data)

	result, err := store.Query(t.Context(), database.Query{
		RootScope: "/planes/radius/local/resourceGroups/rg", ResourceType: "Applications.Core/containers",
		Filters: []database.QueryFilter{{Field: "properties.application", Value: "app"}},
	}, database.WithMaxQueryItemCount(5), database.WithPaginationToken("token"))
	require.NoError(t, err)
	require.Len(t, result.Items, 1)
	require.Equal(t, "next", result.PaginationToken)
	require.Len(t, *calls, 2)
	require.Equal(t, map[string]any{"target": boundTarget}, (*calls)[0].body)
	list := (*calls)[1].body
	require.Equal(t, "Applications.Core/containers", list["resourceType"])
	require.Equal(t, float64(5), list["maxItems"])
	require.Equal(t, "token", list["paginationToken"])
	require.Equal(t, []any{map[string]any{"field": "properties.application", "value": "app"}}, list["filters"])
}

func TestComponentStoreDeniesUnassignedWritesWithoutCallingUCP(t *testing.T) {
	client, calls := newComponentServer(t, func(string) (int, any) { return http.StatusOK, struct{}{} })
	store := NewComponentStore(client)
	for name, call := range map[string]func() error{
		"save": func() error {
			return store.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: boundTarget}, Data: map[string]any{}})
		},
		"delete":        func() error { return store.Delete(t.Context(), boundTarget) },
		"status delete": func() error { return store.Delete(t.Context(), statusID) },
		"scope query": func() error {
			_, err := store.Query(t.Context(), database.Query{RootScope: "/planes/radius/local", IsScopeQuery: true, ResourceType: "x"})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			var denied *authz.DeniedError
			require.ErrorAs(t, call(), &denied)
		})
	}
	require.Empty(t, *calls)
}

func TestComponentStoreBindsHeldOperationWrites(t *testing.T) {
	client, calls := newComponentServer(t, func(path string) (int, any) {
		switch path {
		case Path + "/save", Path + "/get":
			return http.StatusOK, Object{ID: boundTarget, ETag: "e2", Data: json.RawMessage(`{}`)}
		}
		return http.StatusOK, struct{}{}
	})
	store := NewComponentStore(client)
	ctx := WithOperation(t.Context(), boundOperation)
	obj := &database.Object{Metadata: database.Metadata{ID: boundTarget}, Data: map[string]any{}}
	require.NoError(t, store.Save(ctx, obj, database.WithCreateOnly()))
	require.Equal(t, "e2", obj.ETag)
	_, err := store.Get(ctx, boundTarget)
	require.NoError(t, err)
	require.NoError(t, store.Delete(ctx, boundTarget))
	require.NoError(t, store.Delete(ctx, statusID))
	paths := []string{}
	for _, call := range *calls {
		paths = append(paths, call.path)
	}
	require.Equal(t, []string{Path + "/save", Path + "/get", Path + "/delete", Path + "/" + OperationStatusDelete}, paths)
	require.Equal(t, statusID, (*calls)[3].body["target"])
	require.Contains(t, (*calls)[3].body, "envelope")
}

func TestComponentStoreMapsRemoteDenialAndErrors(t *testing.T) {
	client, _ := newComponentServer(t, func(path string) (int, any) {
		if path == Path+"/"+OperationList {
			return http.StatusForbidden, v1.ErrorResponse{Error: &v1.ErrorDetails{Code: v1.CodeGrantScopeExceeded, Message: "denied"}}
		}
		return http.StatusNotFound, v1.ErrorResponse{Error: &v1.ErrorDetails{Code: v1.CodeNotFound}}
	})
	store := NewComponentStore(client)
	_, err := store.Get(t.Context(), boundTarget)
	require.True(t, errors.Is(&database.ErrNotFound{ID: boundTarget}, err), "GetResource matches NotFound with reversed errors.Is")
	_, err = store.Query(t.Context(), database.Query{RootScope: "/planes/radius/local", ResourceType: "Applications.Core/containers"})
	var remote *RemoteError
	require.ErrorAs(t, err, &remote)
	require.Equal(t, http.StatusForbidden, remote.Status)

	var nilClient *Client
	_, err = NewComponentStore(nilClient).Get(t.Context(), boundTarget)
	var denied *authz.DeniedError
	require.ErrorAs(t, err, &denied)
	require.Equal(t, v1.CodeAuthorizationUnavailable, denied.Code)
}
