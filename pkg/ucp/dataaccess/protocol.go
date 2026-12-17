// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

// Package dataaccess defines the typed provider protocol for UCP-owned state.
package dataaccess

import (
	"encoding/json"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz/execution"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
)

// Path is served only on UCP's authenticated internal component endpoint.
const Path = "/internal/dataaccess/v1"

// Operation identifies bound work; it contains no caller or approval fields.
type Operation struct {
	Envelope execution.Envelope   `json:"envelope"`
	Attempt  execution.Attempt    `json:"attempt"`
	Work     execution.RoutedWork `json:"work"`
}

// Object is provider state, not an execution record or status payload.
type Object struct {
	ID   string          `json:"id"`
	ETag string          `json:"etag,omitempty"`
	Data json.RawMessage `json:"data"`
}

// Save requires exactly one concurrency condition.
type Save struct {
	Operation
	Object     Object `json:"object"`
	CreateOnly bool   `json:"createOnly"`
	ETag       string `json:"etag,omitempty"`
}

// Target selects one exact resource.
type Target struct {
	Operation
	Target string `json:"target"`
	ETag   string `json:"etag,omitempty"`
}

// CleanupInventory replaces only a resource's recipe cleanup inventory:
// properties.status.outputResources and properties.status.pendingRecipeDeployments.
// UCP permits it for a held delete, which may not replace the resource. ETag is
// the caller's last read and is required.
type CleanupInventory struct {
	Operation
	Target                   string                `json:"target"`
	ETag                     string                `json:"etag"`
	OutputResources          []rpv1.OutputResource `json:"outputResources"`
	PendingRecipeDeployments []string              `json:"pendingRecipeDeployments"`
}

// Read allows standing owned-type access or a held exact dependency read.
type Read struct {
	Target string     `json:"target"`
	Parent *Operation `json:"parent,omitempty"`
}

// State permits only the provisioning-state projection. A nonempty ETag is
// the caller's last read; UCP rejects the write if the resource changed since.
type State struct {
	Operation
	Target string               `json:"target"`
	State  v1.ProvisioningState `json:"state"`
	ETag   string               `json:"etag,omitempty"`
}

// Status permits only the status lifecycle projection.
type Status struct {
	Operation
	State v1.ProvisioningState `json:"state"`
	Error *v1.ErrorDetails     `json:"error,omitempty"`
	// Properties are the worker result's properties, which the completed operation's status returns.
	Properties map[string]any `json:"properties,omitempty"`
}

// ClaimRequest asks UCP to claim already-bound work as the authenticated caller.
type ClaimRequest struct {
	Envelope execution.Envelope   `json:"envelope"`
	Work     execution.RoutedWork `json:"work"`
}

// ClaimResult is a projection of the real UCP claim, not a new persisted grant.
type ClaimResult struct {
	Outcome          string            `json:"outcome"`
	Attempt          execution.Attempt `json:"attempt"`
	AsyncOperationID string            `json:"asyncOperationId"`
	Result           json.RawMessage   `json:"result,omitempty"`
}

// Enqueue carries scheduling parameters, never a queue name or resource ID.
type Enqueue struct {
	Operation
	Timeout time.Duration `json:"timeout"`
}

// Complete reports a terminal result through the actual UCP lease authority.
type Complete struct {
	Operation
	State  execution.OperationStatus `json:"state"`
	Result json.RawMessage           `json:"result"`
}
