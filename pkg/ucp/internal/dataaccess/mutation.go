// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

// Package dataaccess defines unwired provider-state read and mutation contracts.
// Service composes execution admission with exact-target storage mutations;
// ResourceReader composes shared dependency authority with exact-resource reads.
// CheckMutation alone performs no admission or storage operations.
package dataaccess

import (
	"errors"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// Mutation distinguishes resource replacement from a field-limited lifecycle update.
type Mutation uint8

const (
	// SaveResource replaces or creates the exact operation resource.
	SaveResource Mutation = iota + 1
	// DeleteResource removes the exact operation resource.
	DeleteResource
	// SetProvisioningState permits only a typed provisioning-state update, not Save.
	SetProvisioningState
	// UpdateCleanupInventory permits only a delete's recipe cleanup inventory update, not Save.
	UpdateCleanupInventory
)

// CheckMutation checks only the mapping from a stored operation approval to a
// requested persistence mutation. Callers must separately admit each request
// using the real identity, record, operation and current-attempt verifier.
// The approval and catalog must come from UCP-owned storage/configuration.
// No output-body hash is checked: approved input and stored output differ.
// Success is not an authorization ticket, a lease check, or a storage operation.
func CheckMutation(catalog *authorization.Catalog, approval execution.OperationApproval, target string, mutation Mutation) error {
	deny := func(code string) error {
		return &authz.DeniedError{Code: code, Action: approval.Action, Target: target}
	}
	if catalog == nil {
		return deny(v1.CodeAuthorizationUnavailable)
	}
	if err := approval.Validate(); err != nil {
		return deny(v1.CodeGrantScopeExceeded)
	}
	if !execution.SameID(approval.ResourceID, target) {
		return deny(v1.CodeGrantScopeExceeded)
	}
	id, err := resources.ParseResource(approval.ResourceID)
	if err != nil || !id.IsResource() {
		return deny(v1.CodeGrantScopeExceeded)
	}
	if strings.HasPrefix(strings.ToLower(id.Type()), "ucp.internal/") {
		return deny(v1.CodeGrantScopeExceeded)
	}
	if err := catalog.ValidatePermissions([]string{approval.Action}); errors.Is(err, authorization.ErrAuthorizationUnavailable) {
		return deny(v1.CodeAuthorizationUnavailable)
	} else if err != nil {
		return deny(v1.CodeGrantScopeExceeded)
	}
	canWrite := execution.SameID(approval.Action, id.Type()+"/write")
	canDelete := execution.SameID(approval.Action, id.Type()+"/delete")
	switch mutation {
	case SaveResource:
		if canWrite {
			return nil
		}
	case DeleteResource:
		if canDelete {
			return nil
		}
	case SetProvisioningState:
		if canWrite || canDelete {
			return nil
		}
	case UpdateCleanupInventory:
		if canDelete {
			return nil
		}
	}
	return deny(v1.CodeGrantScopeExceeded)
}
