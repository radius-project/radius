// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// Component operations serve a provider's own data when it holds no operation: standing reads and
// lists of the resource types it owns, plus holder-checked deletion of its operation's status.
const (
	OperationOwnedGet     = "owned/get"
	OperationList         = "list"
	OperationStatusDelete = "status/delete"
)

// OwnedRead reads one record whose resource type the caller owns.
type OwnedRead struct {
	Target string `json:"target"`
}

// ListFilter is a database.QueryFilter on the wire.
type ListFilter struct {
	Field string `json:"field"`
	Value string `json:"value"`
}

// List queries exactly one resource type the caller owns.
type List struct {
	RootScope          string       `json:"rootScope"`
	ResourceType       string       `json:"resourceType"`
	ScopeRecursive     bool         `json:"scopeRecursive,omitempty"`
	RoutingScopePrefix string       `json:"routingScopePrefix,omitempty"`
	Filters            []ListFilter `json:"filters,omitempty"`
	MaxItems           int          `json:"maxItems,omitempty"`
	PaginationToken    string       `json:"paginationToken,omitempty"`
}

// ListResult is one page of a List.
type ListResult struct {
	Items           []Object `json:"items"`
	PaginationToken string   `json:"paginationToken,omitempty"`
}

// StatusDelete deletes the held operation's own status record.
type StatusDelete struct {
	Operation
	Target string `json:"target"`
}

// GetOwned reads a record of a resource type the caller owns.
func (c *Client) GetOwned(ctx context.Context, request OwnedRead) (*Object, error) {
	return c.get(ctx, OperationOwnedGet, request.Target, request)
}

// List queries one resource type the caller owns.
func (c *Client) List(ctx context.Context, request List) (*ListResult, error) {
	var result ListResult
	if err := c.call(ctx, OperationList, request, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// DeleteStatus deletes the held operation's status record.
func (c *Client) DeleteStatus(ctx context.Context, request StatusDelete) error {
	return c.call(ctx, OperationStatusDelete, request, nil)
}

// NewComponentStore returns the only database a provider uses in enforce mode. Without a held
// operation it can read and list the provider's owned types and nothing else; with one, writes
// bind to that operation. It never falls back to a direct store.
func NewComponentStore(client *Client) database.Client {
	return &componentStore{client: client}
}

type componentStore struct {
	client *Client
}

var _ database.Client = (*componentStore)(nil)

func (s *componentStore) available(action, target string) error {
	if s.client == nil {
		return &authz.DeniedError{Code: v1.CodeAuthorizationUnavailable, Action: action, Target: target}
	}
	return nil
}

func (s *componentStore) Get(ctx context.Context, id string, options ...database.GetOptions) (*database.Object, error) {
	if err := s.available("read", id); err != nil {
		return nil, err
	}
	if op, ok := OperationFromContext(ctx); ok {
		return NewOperationStore(s.client, op).Get(ctx, id, options...)
	}
	obj, err := s.client.GetOwned(ctx, OwnedRead{Target: id})
	if err != nil {
		return nil, storeError(id, err)
	}
	return databaseObject(obj)
}

func (s *componentStore) Query(ctx context.Context, query database.Query, options ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	if err := s.available("list", query.ResourceType); err != nil {
		return nil, err
	}
	if query.IsScopeQuery {
		return nil, &authz.DeniedError{Code: v1.CodeGrantScopeExceeded, Action: "list", Target: query.RootScope}
	}
	if err := query.Validate(); err != nil {
		return nil, err
	}
	cfg := database.NewQueryConfig(options...)
	request := List{
		RootScope: query.RootScope, ResourceType: query.ResourceType, ScopeRecursive: query.ScopeRecursive,
		RoutingScopePrefix: query.RoutingScopePrefix, MaxItems: cfg.MaxQueryItemCount, PaginationToken: cfg.PaginationToken,
	}
	for _, filter := range query.Filters {
		request.Filters = append(request.Filters, ListFilter{Field: filter.Field, Value: filter.Value})
	}
	result, err := s.client.List(ctx, request)
	if err != nil {
		return nil, err
	}
	out := &database.ObjectQueryResult{PaginationToken: result.PaginationToken}
	for i := range result.Items {
		obj, err := databaseObject(&result.Items[i])
		if err != nil {
			return nil, err
		}
		out.Items = append(out.Items, *obj)
	}
	return out, nil
}

func (s *componentStore) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	if obj == nil {
		return &database.ErrInvalid{Message: "invalid argument. 'obj' is required"}
	}
	op, err := s.held(ctx, "write", obj.ID)
	if err != nil {
		return err
	}
	return NewOperationStore(s.client, op).Save(ctx, obj, options...)
}

func (s *componentStore) Delete(ctx context.Context, id string, options ...database.DeleteOptions) error {
	op, err := s.held(ctx, "delete", id)
	if err != nil {
		return err
	}
	if isStatusID(id) {
		return storeError(id, s.client.DeleteStatus(ctx, StatusDelete{Operation: op, Target: id}))
	}
	return NewOperationStore(s.client, op).Delete(ctx, id, options...)
}

// held requires an operation UCP assigned to this provider. Sync writes with no record are denied
// in enforce mode because no approval authorizes them.
func (s *componentStore) held(ctx context.Context, action, target string) (Operation, error) {
	op, ok := OperationFromContext(ctx)
	if !ok {
		return Operation{}, &authz.DeniedError{Code: v1.CodeOperationNotAssigned, Action: action, Target: target}
	}
	if err := s.available(action, target); err != nil {
		return Operation{}, err
	}
	return op, nil
}

func isStatusID(id string) bool {
	parsed, err := resources.ParseResource(id)
	if err != nil {
		return false
	}
	_, rest, _ := strings.Cut(strings.ToLower(parsed.Type()), "/")
	return rest == "locations/operationstatuses"
}
