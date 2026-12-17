// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"cmp"
	"context"
	"errors"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
)

// ComponentService serves the component's own data for paths that hold no operation: standing
// reads and lists of resource types the authenticated component owns, and holder-checked deletion
// of an operation's status. It is the replacement for the provider's direct store credentials.
type ComponentService struct {
	backends  *Backends
	mutations *Service
	identity  execution.ComponentIdentity
}

// NewComponentService requires the owner-routed backends, the holder-checked mutation service and
// the trusted identity adapter.
func NewComponentService(backends *Backends, mutations *Service, identity execution.ComponentIdentity) (*ComponentService, error) {
	if backends == nil || mutations == nil || identity == nil {
		return nil, errors.New("component data access requires backends, mutation service and identity")
	}
	return &ComponentService{backends: backends, mutations: mutations, identity: identity}, nil
}

func (c *ComponentService) caller(ctx context.Context, action, target string) (string, error) {
	component, ok := c.identity.VerifiedComponent(ctx)
	if !ok {
		return "", &authz.DeniedError{Code: v1.CodeInvalidAuthenticationInfo, Action: action, Target: cmp.Or(target, action)}
	}
	return component, nil
}

// GetOwned reads target only when the caller owns its resource type.
func (c *ComponentService) GetOwned(ctx context.Context, target string) (*database.Object, error) {
	caller, err := c.caller(ctx, "read", target)
	if err != nil {
		return nil, err
	}
	if target == "" {
		return nil, &database.ErrInvalid{Message: "target is required"}
	}
	owner, err := c.backends.OwnerOf(ctx, target)
	if err != nil {
		return nil, err
	}
	if owner != caller {
		return nil, &authz.DeniedError{Code: v1.CodeGrantScopeExceeded, Action: "read", Target: target}
	}
	return c.backends.Get(ctx, target)
}

// List queries one resource type the caller owns. Scope queries span owners and are denied.
func (c *ComponentService) List(ctx context.Context, query database.Query, options ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	caller, err := c.caller(ctx, "list", query.ResourceType)
	if err != nil {
		return nil, err
	}
	if query.IsScopeQuery {
		return nil, &authz.DeniedError{Code: v1.CodeGrantScopeExceeded, Action: "list", Target: cmp.Or(query.RootScope, "list")}
	}
	if err := query.Validate(); err != nil {
		return nil, err
	}
	owner, err := c.backends.ownerOfType(ctx, query.ResourceType)
	if err != nil {
		return nil, err
	}
	if owner != caller {
		return nil, &authz.DeniedError{Code: v1.CodeGrantScopeExceeded, Action: "list", Target: query.ResourceType}
	}
	return c.backends.Query(ctx, query, options...)
}

// DeleteStatus deletes the held operation's server-derived status and nothing else.
func (c *ComponentService) DeleteStatus(ctx context.Context, envelope execution.Envelope, attempt execution.Attempt, work execution.RoutedWork, target string) error {
	op, statusID, err := c.mutations.admitStatus(ctx, envelope, attempt, work, false)
	if err != nil {
		return err
	}
	if !execution.SameID(target, statusID) {
		return &authz.DeniedError{Code: v1.CodeGrantScopeExceeded, Action: op.Approval.Action, Target: cmp.Or(target, statusID)}
	}
	return c.mutations.database.Delete(ctx, statusID)
}
