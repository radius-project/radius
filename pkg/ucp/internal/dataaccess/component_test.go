// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	wire "github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/stretchr/testify/require"
)

const appContainer = "/planes/radius/local/resourceGroups/team/providers/Applications.Core/containers/frontend"

type componentFixture struct {
	*serviceFixture
	apps      database.Client
	component *ComponentService
}

func newComponentFixture(t *testing.T) *componentFixture {
	t.Helper()
	f := &componentFixture{serviceFixture: newServiceFixture(t, "PUT"), apps: inmemory.NewClient()}
	backends := newBackends(t, map[string]database.Client{dynamicRP: f.db, appsRP: f.apps})
	f.options.Database = backends
	var err error
	f.service, err = NewService(f.options)
	require.NoError(t, err)
	f.component, err = NewComponentService(backends, f.service, f.options.Identity)
	require.NoError(t, err)
	require.NoError(t, f.db.Client.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: resourceID}, Data: map[string]any{"name": "widget"}}))
	require.NoError(t, f.apps.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: appContainer}, Data: map[string]any{"name": "frontend"}}))
	return f
}

func (f *componentFixture) as(component string) context.Context {
	return context.WithValue(f.ctx, testIdentityKey{}, component)
}

func TestComponentServiceStandingReadsAreLimitedToOwnedTypes(t *testing.T) {
	f := newComponentFixture(t)
	status := f.seedStatus(t)
	for _, tc := range []struct {
		ctx    context.Context
		target string
		code   string
	}{
		{f.ctx, resourceID, ""},
		{f.ctx, status, ""}, // a component reads its own operation statuses
		{f.as(appsRP), appContainer, ""},
		{f.ctx, appContainer, v1.CodeGrantScopeExceeded},
		{f.as(appsRP), resourceID, v1.CodeGrantScopeExceeded},
		{f.as(appsRP), status, v1.CodeGrantScopeExceeded},
		{f.as(bicepDE), resourceID, v1.CodeGrantScopeExceeded},
		{t.Context(), resourceID, v1.CodeInvalidAuthenticationInfo},
	} {
		obj, err := f.component.GetOwned(tc.ctx, tc.target)
		if tc.code != "" {
			denialCode(t, err, tc.code)
			continue
		}
		require.NoError(t, err, tc.target)
		require.Equal(t, tc.target, obj.ID)
	}
}

func TestComponentServiceListsOnlyOwnedTypes(t *testing.T) {
	f := newComponentFixture(t)
	scope := "/planes/radius/local/resourceGroups/team"
	result, err := f.component.List(f.ctx, database.Query{RootScope: scope, ResourceType: "Contoso.Test/widgets"})
	require.NoError(t, err)
	require.Len(t, result.Items, 1)

	for name, tc := range map[string]struct {
		ctx   context.Context
		query database.Query
	}{
		"other owner's type":            {f.ctx, database.Query{RootScope: scope, ResourceType: "Applications.Core/containers"}},
		"owned by caller, wrong caller": {f.as(appsRP), database.Query{RootScope: scope, ResourceType: "Contoso.Test/widgets"}},
		"scope query":                   {f.ctx, database.Query{RootScope: scope, ResourceType: "Contoso.Test/widgets", IsScopeQuery: true}},
		"unowned type":                  {f.ctx, database.Query{RootScope: scope, ResourceType: "Unowned.Test/things"}},
		"unauthenticated":               {t.Context(), database.Query{RootScope: scope, ResourceType: "Contoso.Test/widgets"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := f.component.List(tc.ctx, tc.query)
			require.Error(t, err)
			require.NotErrorIs(t, err, &database.ErrNotFound{})
		})
	}
	_, err = f.component.List(f.ctx, database.Query{ResourceType: "Contoso.Test/widgets"})
	require.ErrorIs(t, err, &database.ErrInvalid{})
}

func TestComponentServiceDeletesOnlyTheHeldOperationsStatus(t *testing.T) {
	f := newComponentFixture(t)
	status := f.seedStatus(t)
	deleteStatus := func(ctx context.Context, target string) error {
		return f.component.DeleteStatus(ctx, f.env, f.attempt, f.work, target)
	}
	for _, target := range []string{
		"/planes/radius/local/providers/contoso.test/locations/local/operationstatuses/other",
		resourceID,
		strings.Replace(status, "operationstatuses", "operationſtatuses", 1), // unicode case fold
	} {
		denialCode(t, deleteStatus(f.ctx, target), v1.CodeGrantScopeExceeded)
	}
	require.Error(t, deleteStatus(f.as(appsRP), status), "a non-holder is denied")
	_, err := f.db.Get(t.Context(), status)
	require.NoError(t, err)

	for _, target := range []string{status, strings.ToUpper(status)} {
		f.seedStatus(t)
		require.NoError(t, deleteStatus(f.ctx, target), target)
		_, err = f.db.Get(t.Context(), status)
		require.ErrorIs(t, err, &database.ErrNotFound{})
	}

	f.seedStatus(t)
	f.revoke(t)
	require.Error(t, deleteStatus(f.ctx, status), "a revoked record is denied")
	_, err = f.db.Get(t.Context(), status)
	require.NoError(t, err)
}

func TestComponentHandlerDispatchesComponentOperations(t *testing.T) {
	f := newComponentFixture(t)
	identity := f.useContextIdentity(t)
	var err error
	f.component, err = NewComponentService(f.component.backends, f.service, identity)
	require.NoError(t, err)
	nextCalls := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { nextCalls++; w.WriteHeader(http.StatusTeapot) })
	h, err := NewComponentHandler(f.component, identity, next)
	require.NoError(t, err)
	status := f.seedStatus(t)
	call := func(ctx context.Context, operation string, input any) *httptest.ResponseRecorder {
		data, err := json.Marshal(input)
		require.NoError(t, err)
		return serveJSON(h, ctx, operation, data)
	}
	dynamic := verifiedTokenContext(t, f.now, "dynamic-rp")
	apps := verifiedTokenContext(t, f.now, "applications-rp")

	require.Equal(t, http.StatusUnauthorized, call(t.Context(), wire.OperationOwnedGet, wire.OwnedRead{Target: resourceID}).Code)
	w := call(dynamic, wire.OperationOwnedGet, wire.OwnedRead{Target: resourceID})
	require.Equal(t, http.StatusOK, w.Code)
	var obj wire.Object
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &obj))
	require.Equal(t, resourceID, obj.ID)
	require.Equal(t, http.StatusForbidden, call(apps, wire.OperationOwnedGet, wire.OwnedRead{Target: resourceID}).Code)

	w = call(dynamic, wire.OperationList, wire.List{RootScope: "/planes/radius/local/resourceGroups/team", ResourceType: "Contoso.Test/widgets"})
	require.Equal(t, http.StatusOK, w.Code)
	var list wire.ListResult
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
	require.Len(t, list.Items, 1)
	require.Equal(t, http.StatusForbidden, call(apps, wire.OperationList, wire.List{RootScope: "/planes/radius/local/resourceGroups/team", ResourceType: "Contoso.Test/widgets"}).Code)
	require.Equal(t, http.StatusBadRequest, call(dynamic, wire.OperationList, map[string]any{"resourceType": "Contoso.Test/widgets", "isScopeQuery": true}).Code)

	op := wire.Operation{Envelope: f.env, Attempt: f.attempt, Work: f.work}
	require.Equal(t, http.StatusForbidden, call(apps, wire.OperationStatusDelete, wire.StatusDelete{Operation: op, Target: status}).Code)
	require.Equal(t, http.StatusOK, call(dynamic, wire.OperationStatusDelete, wire.StatusDelete{Operation: op, Target: status}).Code)
	_, err = f.db.Get(t.Context(), status)
	require.ErrorIs(t, err, &database.ErrNotFound{})

	require.Zero(t, nextCalls)
	require.Equal(t, http.StatusTeapot, call(dynamic, "save", struct{}{}).Code)
	require.Equal(t, 1, nextCalls)
}
