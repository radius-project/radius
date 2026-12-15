// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"errors"

	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	executionstore "github.com/radius-project/radius/pkg/ucp/internal/execution"
)

// ResourceReader is an unwired exact-resource read boundary. Its authority
// must be configured by UCP with verified identity and trusted server sources.
// It exposes no collections, queries or caller-supplied permission lists.
type ResourceReader struct {
	database  database.Client
	authority *executionstore.DependencyReadAuthority
}

// NewResourceReader requires the actual shared read authority, not a caller's
// substitute evaluator. It does not configure authentication, modes or routes.
func NewResourceReader(client database.Client, authority *executionstore.DependencyReadAuthority) (*ResourceReader, error) {
	if client == nil || authority == nil {
		return nil, errors.New("resource reads require a database and dependency read authority")
	}
	return &ResourceReader{database: client, authority: authority}, nil
}

// GetResource reauthorizes each exact read before accessing provider state.
// An admitted read may finish; authority changes deny the next call.
func (r *ResourceReader) GetResource(ctx context.Context, read executionstore.DependencyRead) (*database.Object, error) {
	if err := r.authority.CheckDependencyRead(ctx, read); err != nil {
		return nil, err
	}
	obj, err := r.database.Get(ctx, read.Target)
	if err != nil {
		return nil, err
	}
	if obj == nil || !execution.SameID(obj.ID, read.Target) {
		return nil, &database.ErrInvalid{Message: "resource store returned invalid metadata"}
	}
	return obj, nil
}
