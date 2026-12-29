// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"strings"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	executionstore "github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/stretchr/testify/require"
)

const (
	appsRP       = "applications-rp.radius-system.svc"
	dynamicRP    = "dynamic-rp.radius-system.svc"
	bicepDE      = "bicep-de.radius-system.svc"
	backendScope = "/planes/radius/local/resourceGroups/team"
)

func backendOwners() []executionstore.ComponentOwnership {
	return []executionstore.ComponentOwnership{
		{Component: appsRP, Namespaces: []string{"Applications.Core"}},
		{Component: bicepDE, Namespaces: []string{"Microsoft.Resources"}},
		{Component: dynamicRP, Namespaces: []string{"Radius.Compute"}, ResourceTypes: []string{"Contoso.Test/widgets"}},
	}
}

func newBackends(t *testing.T, clients map[string]database.Client) *Backends {
	t.Helper()
	router, err := executionstore.NewConfiguredRouter("ucp.radius-system.svc", backendOwners())
	require.NoError(t, err)
	backends, err := NewBackends(router, backendOwners(), clients)
	require.NoError(t, err)
	return backends
}

func newBackendsFixture(t *testing.T) (*Backends, map[string]database.Client) {
	clients := map[string]database.Client{appsRP: inmemory.NewClient(), dynamicRP: inmemory.NewClient()}
	return newBackends(t, clients), clients
}

func TestBackendsRouteEachIDToItsOwnersStore(t *testing.T) {
	backends, clients := newBackendsFixture(t)
	ctx := t.Context()
	container := backendScope + "/providers/Applications.Core/containers/frontend"
	widget := backendScope + "/providers/Contoso.Test/widgets/w"
	appStatus := "/planes/radius/local/providers/applications.core/locations/global/operationstatuses/op1"
	widgetStatus := "/planes/radius/local/providers/contoso.test/locations/global/operationstatuses/op2"

	for id, owner := range map[string]string{container: appsRP, appStatus: appsRP, widget: dynamicRP, widgetStatus: dynamicRP} {
		require.NoError(t, backends.Save(ctx, &database.Object{Metadata: database.Metadata{ID: id}, Data: map[string]any{"id": id}}))
		_, err := clients[owner].Get(ctx, id)
		require.NoError(t, err, "%s must be stored by %s", id, owner)
		for other, client := range clients {
			if other != owner {
				_, err := client.Get(ctx, id)
				require.ErrorIs(t, err, &database.ErrNotFound{}, "%s must not reach %s", id, other)
			}
		}
	}
	listed, err := backends.Query(ctx, database.Query{RootScope: backendScope, ResourceType: "Contoso.Test/widgets"})
	require.NoError(t, err)
	require.Len(t, listed.Items, 1)
	require.NoError(t, backends.Delete(ctx, widget))
	_, err = clients[dynamicRP].Get(ctx, widget)
	require.ErrorIs(t, err, &database.ErrNotFound{})
}

func TestBackendsFailClosedWithoutAnOwnedConfiguredStore(t *testing.T) {
	backends, clients := newBackendsFixture(t)
	ctx := t.Context()
	for name, tc := range map[string]struct {
		id   string
		code string
	}{
		"unowned type":                 {backendScope + "/providers/Unowned.Test/things/x", v1.CodeGrantScopeExceeded},
		"UCP-reserved namespace":       {backendScope + "/providers/System.Resources/resourceProviders/x", v1.CodeGrantScopeExceeded},
		"owner without backend":        {backendScope + "/providers/Microsoft.Resources/deployments/x", v1.CodeAuthorizationUnavailable},
		"unowned status namespace":     {"/planes/radius/local/providers/unowned.test/locations/global/operationstatuses/x", v1.CodeGrantScopeExceeded},
		"status for backendless owner": {"/planes/radius/local/providers/microsoft.resources/locations/global/operationstatuses/x", v1.CodeAuthorizationUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := backends.Get(ctx, tc.id)
			denialCode(t, err, tc.code)
			denialCode(t, backends.Save(ctx, &database.Object{Metadata: database.Metadata{ID: tc.id}, Data: map[string]any{}}), tc.code)
			denialCode(t, backends.Delete(ctx, tc.id), tc.code)
		})
	}
	for name, query := range map[string]database.Query{
		"scope query":   {RootScope: backendScope, ResourceType: "Applications.Core/containers", IsScopeQuery: true},
		"no type":       {RootScope: backendScope},
		"unowned type":  {RootScope: backendScope, ResourceType: "Unowned.Test/things"},
		"backendless":   {RootScope: backendScope, ResourceType: "Microsoft.Resources/deployments"},
		"system type":   {RootScope: backendScope, ResourceType: "System.Resources/resourceProviders"},
		"wildcard type": {RootScope: backendScope, ResourceType: "*"},
	} {
		t.Run("query "+name, func(t *testing.T) {
			_, err := backends.Query(ctx, query)
			require.Error(t, err)
		})
	}
	_, err := backends.Get(ctx, "not-a-resource-id")
	require.ErrorIs(t, err, &database.ErrInvalid{})
	for _, client := range clients {
		result, err := client.Query(ctx, database.Query{RootScope: backendScope, ScopeRecursive: true, ResourceType: "Applications.Core/containers"})
		require.NoError(t, err)
		require.Empty(t, result.Items)
	}
}

func TestNewBackendsRejectsUntrustedConfiguration(t *testing.T) {
	router, err := executionstore.NewConfiguredRouter("ucp.radius-system.svc", backendOwners())
	require.NoError(t, err)
	_, err = NewBackends(nil, backendOwners(), map[string]database.Client{appsRP: inmemory.NewClient()})
	require.Error(t, err)
	empty, err := NewBackends(router, backendOwners(), nil)
	require.NoError(t, err)
	_, err = empty.Get(t.Context(), backendScope+"/providers/Applications.Core/applications/a")
	denialCode(t, err, v1.CodeAuthorizationUnavailable)
	_, err = NewBackends(router, backendOwners(), map[string]database.Client{"ucp.radius-system.svc": inmemory.NewClient()})
	require.ErrorContains(t, err, "owns no resource types")
	_, err = NewBackends(router, backendOwners(), map[string]database.Client{appsRP: nil})
	require.Error(t, err)
}

type registeredNamespaces map[string]bool

func (r registeredNamespaces) RegisteredType(_ context.Context, resourceType string) (string, error) {
	namespace, _, _ := strings.Cut(resourceType, "/")
	if r[strings.ToLower(namespace)] {
		return resourceType, nil
	}
	return "", nil
}

func (r registeredNamespaces) RegisteredNamespace(_ context.Context, namespace string) (bool, error) {
	return r[strings.ToLower(namespace)], nil
}

func TestBackendsRouteRegisteredTypesToTheRegisteredOwner(t *testing.T) {
	ctx := t.Context()
	static, err := executionstore.NewConfiguredRouter("ucp.radius-system.svc", []executionstore.ComponentOwnership{
		{Component: appsRP, Namespaces: []string{"Applications.Core"}},
	})
	require.NoError(t, err)
	router, err := static.WithRegisteredTypes("ucp.radius-system.svc", dynamicRP, registeredNamespaces{"contoso.example": true})
	require.NoError(t, err)
	clients := map[string]database.Client{appsRP: inmemory.NewClient(), dynamicRP: inmemory.NewClient()}
	// dynamic-rp owns nothing statically; its store is accepted because it owns registered types.
	backends, err := NewBackends(router, []executionstore.ComponentOwnership{{Component: appsRP, Namespaces: []string{"Applications.Core"}}}, clients)
	require.NoError(t, err)

	widget := backendScope + "/providers/Contoso.Example/widgets/w"
	status := "/planes/radius/local/providers/contoso.example/locations/global/operationstatuses/op"
	for _, id := range []string{widget, status} {
		require.NoError(t, backends.Save(ctx, &database.Object{Metadata: database.Metadata{ID: id}, Data: map[string]any{"id": id}}))
		_, err := clients[dynamicRP].Get(ctx, id)
		require.NoError(t, err, id)
		_, err = clients[appsRP].Get(ctx, id)
		require.ErrorIs(t, err, &database.ErrNotFound{}, id)
	}

	unregisteredStatus := "/planes/radius/local/providers/other.example/locations/global/operationstatuses/op"
	owner, err := backends.OwnerOf(ctx, unregisteredStatus)
	require.NoError(t, err)
	require.Empty(t, owner)
	owner, err = backends.OwnerOf(ctx, backendScope+"/providers/Other.Example/widgets/w")
	require.NoError(t, err)
	require.Empty(t, owner)
}
