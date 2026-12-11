// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"errors"
	"net/http"

	"github.com/radius-project/radius/pkg/components/database"
	wire "github.com/radius-project/radius/pkg/ucp/dataaccess"
)

// ComponentHandler serves the component data-access operations and passes every other data-access
// route to next.
type ComponentHandler struct {
	component *ComponentService
	identity  *ContextIdentity
	next      http.Handler
}

// NewComponentHandler requires the component service, the trusted identity adapter and the
// handler for the record-bound operations.
func NewComponentHandler(component *ComponentService, identity *ContextIdentity, next http.Handler) (*ComponentHandler, error) {
	if component == nil || identity == nil || next == nil {
		return nil, errors.New("component data access HTTP requires component service, identity and next handler")
	}
	return &ComponentHandler{component: component, identity: identity, next: next}, nil
}

func (h *ComponentHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case wire.Path + "/" + wire.OperationOwnedGet, wire.Path + "/" + wire.OperationList, wire.Path + "/" + wire.OperationStatusDelete,
		wire.Path + "/" + wire.OperationAuthority:
	default:
		h.next.ServeHTTP(w, r)
		return
	}
	serve(w, r, h.identity, func() (any, error) {
		ctx := r.Context()
		switch r.URL.Path {
		case wire.Path + "/" + wire.OperationOwnedGet:
			return call(w, r, func(request wire.OwnedRead) (any, error) {
				return wireObject(h.component.GetOwned(ctx, request.Target))
			})
		case wire.Path + "/" + wire.OperationList:
			return call(w, r, func(request wire.List) (any, error) { return h.list(r, request) })
		case wire.Path + "/" + wire.OperationStatusDelete:
			return call(w, r, func(request wire.StatusDelete) (any, error) {
				return nil, h.component.DeleteStatus(ctx, request.Envelope, request.Attempt, request.Work, request.Target)
			})
		default:
			return call(w, r, func(request wire.AuthorityRequest) (any, error) { return h.component.Authority(ctx, request.Envelope) })
		}
	})
}

func (h *ComponentHandler) list(r *http.Request, request wire.List) (*wire.ListResult, error) {
	if request.MaxItems < 0 {
		return nil, &database.ErrInvalid{Message: "maxItems must not be negative"}
	}
	query := database.Query{
		RootScope: request.RootScope, ResourceType: request.ResourceType,
		ScopeRecursive: request.ScopeRecursive, RoutingScopePrefix: request.RoutingScopePrefix,
	}
	for _, filter := range request.Filters {
		query.Filters = append(query.Filters, database.QueryFilter{Field: filter.Field, Value: filter.Value})
	}
	options := []database.QueryOptions{}
	if request.MaxItems > 0 {
		options = append(options, database.WithMaxQueryItemCount(request.MaxItems))
	}
	if request.PaginationToken != "" {
		options = append(options, database.WithPaginationToken(request.PaginationToken))
	}
	page, err := h.component.List(r.Context(), query, options...)
	if err != nil {
		return nil, err
	}
	result := &wire.ListResult{Items: []wire.Object{}, PaginationToken: page.PaginationToken}
	for i := range page.Items {
		obj, err := wireObject(&page.Items[i], nil)
		if err != nil {
			return nil, err
		}
		result.Items = append(result.Items, *obj)
	}
	return result, nil
}
