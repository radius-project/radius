// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/stretchr/testify/require"
)

const (
	routerUCP      = "ucp.radius-system.svc"
	routerAppsRP   = "applications-rp.radius-system.svc"
	routerDynamic  = "dynamic-rp.radius-system.svc"
	routerDeployer = "bicep-de.radius-system.svc"
)

var _ ComponentRouter = (*ConfiguredRouter)(nil)

func defaultOwnership() []ComponentOwnership {
	return []ComponentOwnership{
		{Component: routerAppsRP, Namespaces: []string{"Applications.Core", "Applications.Datastores"}},
		{Component: routerDeployer, Namespaces: []string{"Microsoft.Resources"}},
		{Component: routerDynamic, ResourceTypes: []string{"Applications.Core/extenders", "Radius.Data/redisCaches"}},
	}
}

func TestNewConfiguredRouter_RejectsInvalidConfiguration(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		ucp    string
		owners []ComponentOwnership
	}{
		{name: "noncanonical UCP identity", ucp: "ucp", owners: defaultOwnership()},
		{name: "empty UCP identity", ucp: "", owners: defaultOwnership()},
		{name: "empty component", ucp: routerUCP,
			owners: []ComponentOwnership{{Namespaces: []string{"Applications.Core"}}}},
		{name: "short component name", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: "applications-rp", Namespaces: []string{"Applications.Core"}}}},
		{name: "uppercase component name", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: "Applications-RP.radius-system.svc", Namespaces: []string{"Applications.Core"}}}},
		{name: "URL as component", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: "http://applications-rp.radius-system:5443", Namespaces: []string{"Applications.Core"}}}},
		{name: "UCP owns a namespace", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerUCP, Namespaces: []string{"Applications.Core"}}}},
		{name: "UCP owns a type", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerUCP, ResourceTypes: []string{"Applications.Core/containers"}}}},
		{name: "entry owns nothing", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP}}},
		{name: "namespace without a dot", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP, Namespaces: []string{"Applications"}}}},
		{name: "wildcard namespace", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP, Namespaces: []string{"Applications.*"}}}},
		{name: "namespace with a type", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP, Namespaces: []string{"Applications.Core/containers"}}}},
		{name: "empty namespace", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP, Namespaces: []string{""}}}},
		{name: "padded namespace", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP, Namespaces: []string{" Applications.Core"}}}},
		{name: "namespace with leading hyphen", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP, Namespaces: []string{"Applications.-Core"}}}},
		{name: "namespace with trailing hyphen", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP, Namespaces: []string{"Applications.Core-"}}}},
		{name: "non-ASCII namespace", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP, Namespaces: []string{"Applications.\u212Aore"}}}},
		{name: "type without a type name", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP, ResourceTypes: []string{"Applications.Core"}}}},
		{name: "type with an empty segment", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP, ResourceTypes: []string{"Applications.Core//containers"}}}},
		{name: "type with a trailing slash", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP, ResourceTypes: []string{"Applications.Core/containers/"}}}},
		{name: "wildcard type", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP, ResourceTypes: []string{"Applications.Core/*"}}}},
		{name: "type with leading hyphen", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP, ResourceTypes: []string{"Applications.Core/-containers"}}}},
		{name: "type with trailing hyphen", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP, ResourceTypes: []string{"Applications.Core/containers-"}}}},
		{name: "non-ASCII type", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP, ResourceTypes: []string{"Applications.Core/\u212Aafka"}}}},
		{name: "UCP system namespace", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP, Namespaces: []string{"System.Resources"}}}},
		{name: "UCP system namespace in another case", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP, Namespaces: []string{"system.aws"}}}},
		{name: "UCP system type", ucp: routerUCP,
			owners: []ComponentOwnership{{Component: routerAppsRP, ResourceTypes: []string{"System.Resources/resourceProviders"}}}},
		{name: "namespace owned twice by different components", ucp: routerUCP,
			owners: []ComponentOwnership{
				{Component: routerAppsRP, Namespaces: []string{"Applications.Core"}},
				{Component: routerDynamic, Namespaces: []string{"Applications.Core"}},
			}},
		{name: "namespace collision that differs only in case", ucp: routerUCP,
			owners: []ComponentOwnership{
				{Component: routerAppsRP, Namespaces: []string{"Applications.Core"}},
				{Component: routerDynamic, Namespaces: []string{"applications.core"}},
			}},
		{name: "namespace repeated by one component", ucp: routerUCP,
			owners: []ComponentOwnership{
				{Component: routerAppsRP, Namespaces: []string{"Applications.Core", "APPLICATIONS.CORE"}},
			}},
		{name: "type owned twice by different components", ucp: routerUCP,
			owners: []ComponentOwnership{
				{Component: routerAppsRP, ResourceTypes: []string{"Radius.Data/redisCaches"}},
				{Component: routerDynamic, ResourceTypes: []string{"radius.data/rediscaches"}},
			}},
		{name: "type repeated across entries for one component", ucp: routerUCP,
			owners: []ComponentOwnership{
				{Component: routerDynamic, ResourceTypes: []string{"Radius.Data/redisCaches"}},
				{Component: routerDynamic, ResourceTypes: []string{"Radius.Data/redisCaches"}},
			}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			router, err := NewConfiguredRouter(tt.ucp, tt.owners)
			require.Error(t, err)
			require.Nil(t, router)
		})
	}
}

func TestNewConfiguredRouter_AcceptsEmptyTable(t *testing.T) {
	t.Parallel()

	// An empty table owns nothing, so every child operation and unowned read denies.
	router, err := NewConfiguredRouter(routerUCP, nil)
	require.NoError(t, err)
	owner, err := router.ComponentFor(t.Context(), "Applications.Core/containers")
	require.NoError(t, err)
	require.Empty(t, owner)
}

func TestConfiguredRouter_HyphenatedOwnership(t *testing.T) {
	t.Parallel()

	router, err := NewConfiguredRouter(routerUCP, []ComponentOwnership{
		{Component: routerAppsRP, Namespaces: []string{"Team-One.Data"}},
		{Component: routerDynamic, ResourceTypes: []string{"Team-One.Data/my-widgets"}},
	})
	require.NoError(t, err)

	owner, err := router.ComponentFor(t.Context(), "Team-One.Data/my-widgets")
	require.NoError(t, err)
	require.Equal(t, routerDynamic, owner, "an exact hyphenated type takes precedence")

	owner, err = router.ComponentFor(t.Context(), "Team-One.Data/other-widgets")
	require.NoError(t, err)
	require.Equal(t, routerAppsRP, owner, "a hyphenated type falls back to its namespace owner")
}

func TestConfiguredRouter_AgreesWithCatalogRegistrationGrammar(t *testing.T) {
	t.Parallel()

	for _, resourceType := range []string{
		"Team-One.Data/my-widgets",
		"Team--One.Data/my--widgets",
		"Team.Data/widgets-v2/child-resources",
	} {
		t.Run(resourceType, func(t *testing.T) {
			catalog, err := authorization.NewCatalog([]authorization.Registration{{Type: resourceType}})
			require.NoError(t, err, "the authorization catalog accepts the registration")
			require.NoError(t, catalog.ValidatePermissions([]string{resourceType + "/read"}))

			router, err := NewConfiguredRouter(routerUCP, []ComponentOwnership{{
				Component: routerDynamic, ResourceTypes: []string{resourceType},
			}})
			require.NoError(t, err, "ownership accepts the catalog's resource type grammar")

			owner, err := router.ComponentFor(t.Context(), resourceType)
			require.NoError(t, err)
			require.Equal(t, routerDynamic, owner)
		})
	}
}

func TestConfiguredRouter_ComponentFor(t *testing.T) {
	t.Parallel()

	router, err := NewConfiguredRouter(routerUCP, defaultOwnership())
	require.NoError(t, err)

	tests := []struct {
		name         string
		resourceType string
		want         string
	}{
		{name: "namespace match", resourceType: "Applications.Core/containers", want: routerAppsRP},
		{name: "namespace match is case-insensitive", resourceType: "applications.core/CONTAINERS", want: routerAppsRP},
		{name: "namespace covers nested types", resourceType: "Applications.Core/containers/routes", want: routerAppsRP},
		{name: "second namespace of an entry", resourceType: "Applications.Datastores/redisCaches", want: routerAppsRP},
		{name: "exact type beats its namespace", resourceType: "Applications.Core/extenders", want: routerDynamic},
		{name: "exact type match is case-insensitive", resourceType: "APPLICATIONS.CORE/EXTENDERS", want: routerDynamic},
		{name: "exact type does not cover nested types", resourceType: "Applications.Core/extenders/child", want: routerAppsRP},
		{name: "exact type without a namespace rule", resourceType: "Radius.Data/redisCaches", want: routerDynamic},
		{name: "sibling of an exact type is unowned", resourceType: "Radius.Data/mySqlDatabases", want: ""},
		{name: "child of an exact type is unowned", resourceType: "Radius.Data/redisCaches/child", want: ""},
		{name: "deployment engine namespace", resourceType: "Microsoft.Resources/deployments", want: routerDeployer},
		{name: "unknown namespace", resourceType: "Contoso.Example/widgets", want: ""},
		{name: "namespace prefix is not a namespace", resourceType: "Applications.CoreX/containers", want: ""},
		{name: "namespace suffix is not a namespace", resourceType: "Applications/containers", want: ""},
		{name: "namespace alone is not a type", resourceType: "Applications.Core", want: ""},
		{name: "trailing slash", resourceType: "Applications.Core/", want: ""},
		{name: "empty segment", resourceType: "Applications.Core//containers", want: ""},
		{name: "leading slash", resourceType: "/Applications.Core/containers", want: ""},
		{name: "padded type", resourceType: " Applications.Core/containers", want: ""},
		{name: "empty type", resourceType: "", want: ""},
		{name: "UCP system type", resourceType: "System.Resources/resourceGroups", want: ""},
		{name: "non-ASCII fold of an owned type", resourceType: "Applications.Core/e\u212Atenders", want: ""},
		{name: "Kelvin sign does not fold to an owned namespace", resourceType: "Applications.\u212Aore/containers", want: ""},
		{name: "dotless i does not fold to an owned type", resourceType: "Radius.Data/red\u0131sCaches", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			owner, err := router.ComponentFor(t.Context(), tt.resourceType)
			require.NoError(t, err)
			require.Equal(t, tt.want, owner)
		})
	}
}

func TestConfiguredRouter_IgnoresLaterChangesToConfiguration(t *testing.T) {
	t.Parallel()

	owners := defaultOwnership()
	router, err := NewConfiguredRouter(routerUCP, owners)
	require.NoError(t, err)

	// The router keeps the table it validated at startup.
	owners[0].Component = routerDynamic
	owners[0].Namespaces[0] = "Contoso.Example"
	owners[2].ResourceTypes[0] = "Contoso.Example/gadgets"

	owner, err := router.ComponentFor(t.Context(), "Applications.Core/containers")
	require.NoError(t, err)
	require.Equal(t, routerAppsRP, owner)
	owner, err = router.ComponentFor(t.Context(), "Applications.Core/extenders")
	require.NoError(t, err)
	require.Equal(t, routerDynamic, owner)
	owner, err = router.ComponentFor(t.Context(), "Contoso.Example/widgets")
	require.NoError(t, err)
	require.Empty(t, owner)
	owner, err = router.ComponentFor(t.Context(), "Contoso.Example/gadgets")
	require.NoError(t, err)
	require.Empty(t, owner)
}

func TestConfiguredRouter_NilRouterFails(t *testing.T) {
	t.Parallel()

	var router *ConfiguredRouter
	owner, err := router.ComponentFor(t.Context(), "Applications.Core/containers")
	require.Error(t, err)
	require.Empty(t, owner)
}

func TestConfiguredRouter_ConcurrentReads(t *testing.T) {
	t.Parallel()

	router, err := NewConfiguredRouter(routerUCP, defaultOwnership())
	require.NoError(t, err)

	want := map[string]string{
		"Applications.Core/containers":    routerAppsRP,
		"Applications.Core/extenders":     routerDynamic,
		"Microsoft.Resources/deployments": routerDeployer,
		"Contoso.Example/widgets":         "",
	}

	var wg sync.WaitGroup
	errs := make(chan error, 64*len(want))
	for i := 0; i < 64; i++ {
		for resourceType, expected := range want {
			wg.Add(1)
			go func() {
				defer wg.Done()
				owner, err := router.ComponentFor(t.Context(), resourceType)
				if err != nil || owner != expected {
					errs <- fmt.Errorf("%s: got %q, %v; want %q", resourceType, owner, err, expected)
				}
			}()
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

// fakeRegistrations reports every type and namespace it lists as registered, by lower-case name.
type fakeRegistrations struct {
	types      map[string]string
	namespaces map[string]bool
	err        error
	calls      int
	mu         sync.Mutex
}

func (f *fakeRegistrations) RegisteredType(_ context.Context, resourceType string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.types[asciiLower(resourceType)], f.err
}

func (f *fakeRegistrations) RegisteredNamespace(_ context.Context, namespace string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.namespaces[asciiLower(namespace)], f.err
}

func TestConfiguredRouter_RegisteredTypes(t *testing.T) {
	t.Parallel()

	ownership := append(defaultOwnership(),
		ComponentOwnership{Component: routerAppsRP, ResourceTypes: []string{"Partner.Mixed/static"}},
		ComponentOwnership{Component: routerDynamic, Namespaces: []string{"Radius.Compute"}})
	static, err := NewConfiguredRouter(routerUCP, ownership)
	require.NoError(t, err)
	registered := map[string]string{}
	for _, typ := range []string{
		"Contoso.Example/widgets", "Applications.Core/containers", "Radius.Data/mySqlDatabases", "Applications.Core/widgets",
		"Radius.Core/widgets", "System.Resources/widgets", "Microsoft.Resources/widgets", "AWS.S3/buckets", "Partner.Mixed/widgets", "Radius.Compute/widgets",
	} {
		registered[asciiLower(typ)] = typ
	}
	lookup := &fakeRegistrations{types: registered, namespaces: map[string]bool{"contoso.example": true, "partner.mixed": true, "system.resources": true}}
	router, err := static.WithRegisteredTypes(routerUCP, routerDynamic, lookup)
	require.NoError(t, err)

	tests := []struct {
		name         string
		resourceType string
		want         string
	}{
		{name: "registered type in an unowned namespace", resourceType: "Contoso.Example/widgets", want: routerDynamic},
		{name: "registered type is case-insensitive", resourceType: "contoso.EXAMPLE/Widgets", want: routerDynamic},
		{name: "unregistered type stays unowned", resourceType: "Contoso.Example/gadgets", want: ""},
		{name: "nested type of a registered type stays unowned", resourceType: "Contoso.Example/widgets/parts", want: ""},
		{name: "registration never overrides a namespace owner", resourceType: "Applications.Core/containers", want: routerAppsRP},
		{name: "registration never overrides an exact owner", resourceType: "Radius.Data/redisCaches", want: routerDynamic},
		{name: "sibling of a static exact type the registered owner holds", resourceType: "Radius.Data/mySqlDatabases", want: routerDynamic},
		{name: "reserved Radius namespace", resourceType: "Radius.Core/widgets", want: ""},
		{name: "UCP system namespace", resourceType: "System.Resources/widgets", want: ""},
		{name: "Microsoft namespace", resourceType: "Microsoft.Resources/widgets", want: routerDeployer},
		{name: "AWS namespace", resourceType: "AWS.S3/buckets", want: ""},
		{name: "namespace with another owner's exact type", resourceType: "Partner.Mixed/widgets", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			owner, err := router.ComponentFor(t.Context(), tt.resourceType)
			require.NoError(t, err)
			require.Equal(t, tt.want, owner)
		})
	}

	t.Run("the static router is unchanged", func(t *testing.T) {
		t.Parallel()
		owner, err := static.ComponentFor(t.Context(), "Contoso.Example/widgets")
		require.NoError(t, err)
		require.Empty(t, owner)
		require.Empty(t, static.RegisteredTypeOwner())
		require.Equal(t, routerDynamic, router.RegisteredTypeOwner())
	})

	t.Run("RegisteredType reports only registration-owned types", func(t *testing.T) {
		t.Parallel()
		got, err := router.RegisteredType(t.Context(), "contoso.example/widgets")
		require.NoError(t, err)
		require.Equal(t, "Contoso.Example/widgets", got)
		got, err = router.RegisteredType(t.Context(), "radius.compute/WIDGETS")
		require.NoError(t, err)
		require.Equal(t, "Radius.Compute/widgets", got, "a namespace the registered owner holds")
		for _, typ := range []string{"Radius.Data/redisCaches", "Applications.Core/containers", "Partner.Mixed/widgets", "Contoso.Example/widgets/parts", "Contoso.Example", "Radius.Compute/gadgets"} {
			got, err := router.RegisteredType(t.Context(), typ)
			require.NoError(t, err)
			require.Empty(t, got, typ)
		}
	})

	t.Run("RegisteredNamespaceOwner", func(t *testing.T) {
		t.Parallel()
		for namespace, want := range map[string]string{
			"Contoso.Example":   routerDynamic,
			"Other.Example":     "",
			"Partner.Mixed":     "",
			"System.Resources":  "",
			"Applications.Core": "",
		} {
			got, err := router.RegisteredNamespaceOwner(t.Context(), namespace)
			require.NoError(t, err)
			require.Equal(t, want, got, namespace)
		}
	})
}

func TestConfiguredRouter_RegisteredTypesLookupError(t *testing.T) {
	t.Parallel()

	static, err := NewConfiguredRouter(routerUCP, defaultOwnership())
	require.NoError(t, err)
	lookup := &fakeRegistrations{types: map[string]string{"contoso.example/widgets": "Contoso.Example/widgets"}, err: errors.New("database unavailable")}
	router, err := static.WithRegisteredTypes(routerUCP, routerDynamic, lookup)
	require.NoError(t, err)

	owner, err := router.ComponentFor(t.Context(), "Contoso.Example/widgets")
	require.Error(t, err)
	require.Empty(t, owner)
	owner, err = router.RegisteredNamespaceOwner(t.Context(), "Contoso.Example")
	require.Error(t, err)
	require.Empty(t, owner)

	// The static table answers without a lookup.
	lookup.calls = 0
	owner, err = router.ComponentFor(t.Context(), "Applications.Core/containers")
	require.NoError(t, err)
	require.Equal(t, routerAppsRP, owner)
	require.Zero(t, lookup.calls)
}

func TestConfiguredRouter_WithRegisteredTypesValidation(t *testing.T) {
	t.Parallel()

	static, err := NewConfiguredRouter(routerUCP, defaultOwnership())
	require.NoError(t, err)
	lookup := &fakeRegistrations{}

	_, err = static.WithRegisteredTypes(routerUCP, "dynamic-rp", lookup)
	require.ErrorContains(t, err, "canonical")
	_, err = static.WithRegisteredTypes(routerUCP, routerUCP, lookup)
	require.ErrorContains(t, err, "UCP cannot own")
	_, err = static.WithRegisteredTypes(routerUCP, routerDynamic, nil)
	require.ErrorContains(t, err, "lookup")
	var nilRouter *ConfiguredRouter
	_, err = nilRouter.WithRegisteredTypes(routerUCP, routerDynamic, lookup)
	require.Error(t, err)
}
