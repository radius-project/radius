/*
Copyright 2026 The Radius Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package execution defines persisted approvals, not authentication or policy decisions.
package execution

import (
	"context"
	"encoding/json"
	"time"
)

// RecordStatus is an approval's lifecycle state.
type RecordStatus string

const (
	RecordActive  RecordStatus = "active"
	RecordClosed  RecordStatus = "closed"
	RecordRevoked RecordStatus = "revoked"
	RecordExpired RecordStatus = "expired"
)

// OperationStatus is a unit of work's lifecycle state.
type OperationStatus string

const (
	OperationQueued    OperationStatus = "queued"
	OperationRunning   OperationStatus = "running"
	OperationSucceeded OperationStatus = "succeeded"
	OperationFailed    OperationStatus = "failed"
	OperationCancelled OperationStatus = "cancelled"
)

// RecipeReference pins recipe content: Reference is an OCI digest reference, or
// Reference/Version/Checksum identify a pinned Terraform module.
type RecipeReference struct {
	Reference string `json:"reference"`
	Version   string `json:"version,omitempty"`
	Checksum  string `json:"checksum,omitempty"`
}

// Approval is immutable after UCP creates a record. Component names must come
// from trusted routing/identity configuration, never a caller's asserted identity.
// The identity layer maps verified audience-bound ServiceAccount tokens to those
// names; neither tokens nor client certificates are persisted approval authority.
type Approval struct {
	Subject        string           `json:"subject"`
	Submitter      string           `json:"submitter"`
	Application    string           `json:"application"`
	Environment    string           `json:"environment"`
	Actions        []string         `json:"actions"`
	Targets        []string         `json:"targets"`
	TemplateDigest string           `json:"templateDigest"`
	Recipe         *RecipeReference `json:"recipe,omitempty"`
	ParentRecordID string           `json:"parentRecordId,omitempty"`
	QueueWaitLimit *time.Duration   `json:"queueWaitLimit,omitempty"`
}

// Record holds UCP's approval and its non-renewable hard expiry.
type Record struct {
	ID        string       `json:"recordId"`
	Approval  Approval     `json:"approval"`
	CreatedAt time.Time    `json:"createdAt"`
	ExpiresAt time.Time    `json:"expiresAt"`
	Status    RecordStatus `json:"status"`
	EndedAt   *time.Time   `json:"endedAt,omitempty"`
}

// Active checks only this record's status and hard expiry. It is not an
// authorization decision: callers must also check parent authority and identity.
func (r Record) Active(now time.Time) bool {
	return r.Status == RecordActive && now.Before(r.ExpiresAt)
}

// OperationApproval binds immutable work to UCP's selected component.
// InputHash is opaque until the canonical-input protocol is defined.
type OperationApproval struct {
	ResourceID        string `json:"resourceId"`
	Action            string `json:"action"`
	AssignedComponent string `json:"assignedComponent"`
	InputHash         string `json:"inputHash"`
}

// Lease reserves storage for worker-attempt identity and a fencing generation.
// No claim, renewal, or resource-write fencing semantics are implemented here.
type Lease struct {
	Holder     string    `json:"holder"`
	Generation uint64    `json:"generation"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

// Operation identifies one unit of work. Final results survive duplicate reads.
type Operation struct {
	ID        string            `json:"operationId"`
	RecordID  string            `json:"recordId"`
	Approval  OperationApproval `json:"approval"`
	CreatedAt time.Time         `json:"createdAt"`
	Status    OperationStatus   `json:"status"`
	Lease     *Lease            `json:"lease,omitempty"`
	Result    json.RawMessage   `json:"result,omitempty"`
}

// StoredOperation keeps result JSON opaque to database adapters that decode
// object data through float64. The reader restores Operation.Result.
type StoredOperation struct {
	Operation
	Result string `json:"result,omitempty"`
}

// Final reports the three irreversible operation states.
func (o Operation) Final() bool {
	return o.Status == OperationSucceeded || o.Status == OperationFailed || o.Status == OperationCancelled
}

// OperationRead binds an operation to its owning record, read after the operation.
// The reads are nontransactional. This cannot fence subsequent writes or prove
// effective parent authority, and must not be used as an authorization decision.
type OperationRead struct {
	Record    *Record
	Operation *Operation
	ETag      string
}

// Reader exposes persisted authority without approval mutation methods.
// Missing IDs and backend failures are distinct errors, never empty approvals.
type Reader interface {
	GetRecord(context.Context, string) (*Record, string, error)
	GetOperation(context.Context, string, string) (*OperationRead, error)
}
