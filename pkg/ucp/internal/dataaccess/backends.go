// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// Backends is the database UCP uses for component-owned data. Each record lives in the store of
// the component that owns its resource type, reached with credentials only UCP holds. A record
// with no owner, or whose owner has no configured store, is denied: there is no shared fallback.
type Backends struct {
	router *execution.ConfiguredRouter
	// statusOwners maps a namespace to the single component owning exact types in it, so the
	// operation statuses of a component that owns only exact types still route to its store.
	statusOwners map[string]string
	clients      map[string]database.Client
}

var _ database.Client = (*Backends)(nil)

// NewBackends validates that every configured store belongs to a component that owns resource
// types in the trusted ownership table, or that owns registered resource types. An owner without a store is denied as unavailable, so an
// empty set fails every component record closed rather than falling back to UCP's own database.
func NewBackends(router *execution.ConfiguredRouter, owners []execution.ComponentOwnership, clients map[string]database.Client) (*Backends, error) {
	if router == nil {
		return nil, errors.New("data access backends require the component router")
	}
	owning := map[string]bool{}
	if owner := router.RegisteredTypeOwner(); owner != "" {
		owning[owner] = true
	}
	candidates := map[string]map[string]bool{}
	for _, owner := range owners {
		if len(owner.Namespaces) > 0 || len(owner.ResourceTypes) > 0 {
			owning[owner.Component] = true
		}
		for _, resourceType := range owner.ResourceTypes {
			namespace, _, _ := strings.Cut(strings.ToLower(resourceType), "/")
			if candidates[namespace] == nil {
				candidates[namespace] = map[string]bool{}
			}
			candidates[namespace][owner.Component] = true
		}
	}
	b := &Backends{router: router, statusOwners: map[string]string{}, clients: map[string]database.Client{}}
	for namespace, components := range candidates {
		if len(components) == 1 {
			for component := range components {
				b.statusOwners[namespace] = component
			}
		}
	}
	for component, client := range clients {
		if client == nil {
			return nil, fmt.Errorf("data access backend for %q is not configured", component)
		}
		if !owning[component] {
			return nil, fmt.Errorf("data access backend %q owns no resource types", component)
		}
		b.clients[component] = client
	}
	return b, nil
}

// OwnerOf returns the component that owns id's record. Operation statuses belong to the owner of
// their provider namespace, which for a namespace with registered types is the registered type
// owner.
func (b *Backends) OwnerOf(ctx context.Context, id string) (string, error) {
	parsed, err := resources.ParseResource(id)
	if err != nil {
		return "", &database.ErrInvalid{Message: "invalid resource ID"}
	}
	return b.ownerOfType(ctx, parsed.Type())
}

func (b *Backends) ownerOfType(ctx context.Context, resourceType string) (string, error) {
	owner, err := b.router.ComponentFor(ctx, resourceType)
	if err != nil || owner != "" {
		return owner, err
	}
	namespace, rest, _ := strings.Cut(resourceType, "/")
	rest = strings.ToLower(rest)
	if rest == "locations/operationstatuses" || rest == "locations/operationresults" {
		if owner := b.statusOwners[strings.ToLower(namespace)]; owner != "" {
			return owner, nil
		}
		return b.router.RegisteredNamespaceOwner(ctx, namespace)
	}
	return "", nil
}

func (b *Backends) clientFor(ctx context.Context, action, id string) (database.Client, error) {
	owner, err := b.OwnerOf(ctx, id)
	if err != nil {
		return nil, err
	}
	return b.clientForOwner(owner, action, id)
}

func (b *Backends) clientForOwner(owner, action, target string) (database.Client, error) {
	if owner == "" {
		return nil, &authz.DeniedError{Code: v1.CodeGrantScopeExceeded, Action: action, Target: target}
	}
	client, ok := b.clients[owner]
	if !ok {
		return nil, &authz.DeniedError{Code: v1.CodeAuthorizationUnavailable, Action: action, Target: target}
	}
	return client, nil
}

// Get reads id from its owner's store.
func (b *Backends) Get(ctx context.Context, id string, options ...database.GetOptions) (*database.Object, error) {
	client, err := b.clientFor(ctx, "get", id)
	if err != nil {
		return nil, err
	}
	return client.Get(ctx, id, options...)
}

// Save writes obj to its owner's store.
func (b *Backends) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	if obj == nil {
		return &database.ErrInvalid{Message: "invalid argument. 'obj' is required"}
	}
	client, err := b.clientFor(ctx, "save", obj.ID)
	if err != nil {
		return err
	}
	return client.Save(ctx, obj, options...)
}

// Delete removes id from its owner's store.
func (b *Backends) Delete(ctx context.Context, id string, options ...database.DeleteOptions) error {
	client, err := b.clientFor(ctx, "delete", id)
	if err != nil {
		return err
	}
	return client.Delete(ctx, id, options...)
}

// Query lists one owned resource type from its owner's store. Scope queries and queries without a
// single exact type are denied because they would span owners.
func (b *Backends) Query(ctx context.Context, query database.Query, options ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	if query.IsScopeQuery || query.ResourceType == "" {
		return nil, &authz.DeniedError{Code: v1.CodeGrantScopeExceeded, Action: "query", Target: cmp.Or(query.RootScope, query.ResourceType, "query")}
	}
	owner, err := b.ownerOfType(ctx, query.ResourceType)
	if err != nil {
		return nil, err
	}
	client, err := b.clientForOwner(owner, "query", cmp.Or(query.ResourceType, "query"))
	if err != nil {
		return nil, err
	}
	return client.Query(ctx, query, options...)
}
