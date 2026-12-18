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

package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/radius-project/radius/pkg/components/database"
)

const (
	// RootScope is the internal storage scope, not a public resource API.
	RootScope = "/planes/radius/local"
	// RecordType and OperationType keep operations independently sized and queryable.
	RecordType    = "UCP.Internal/executionRecords"
	OperationType = "UCP.Internal/executionOperations"
)

type reader struct{ db database.Client }

// ErrRecordNotFound distinguishes a missing owner from a missing operation.
// The wrapped database error remains available through errors.Is.
var ErrRecordNotFound = errors.New("owning execution record not found")

// NewReader exposes no mutation API. Database credentials must still be isolated
// by the host; a Go interface is not a backend security boundary.
func NewReader(db database.Client) Reader { return &reader{db: db} }

// GetOwnedOutput lets verifiers built from NewReader check delete-only
// records against the inventory.
func (r *reader) GetOwnedOutput(ctx context.Context, resourceID string) (*OwnedOutput, string, error) {
	return inventoryReader{db: r.db}.GetOwnedOutput(ctx, resourceID)
}

// RecordKey returns a storage key for a canonical, lowercase UUID.
func RecordKey(id string) (string, error) { return key(RecordType, id) }

// OperationKey returns a storage key for a canonical, lowercase UUID.
func OperationKey(id string) (string, error) { return key(OperationType, id) }

func key(kind, id string) (string, error) {
	if !canonicalUUID(id) {
		return "", &database.ErrInvalid{Message: "execution identifier must be a canonical lowercase UUID"}
	}
	return RootScope + "/providers/" + kind + "/" + id, nil
}

func canonicalUUID(id string) bool {
	value, err := uuid.Parse(id)
	return err == nil && value.String() == id
}

func (r *reader) GetRecord(ctx context.Context, id string) (*Record, string, error) {
	key, err := RecordKey(id)
	if err != nil {
		return nil, "", err
	}
	obj, err := r.db.Get(ctx, key)
	if err != nil {
		return nil, "", fmt.Errorf("read execution record: %w", err)
	}
	var record Record
	if err := decode(obj.Data, &record); err != nil {
		return nil, "", fmt.Errorf("decode execution record: %w", err)
	}
	if record.ID != id || record.ExpiresAt.IsZero() || obj.ETag == "" {
		return nil, "", &database.ErrInvalid{Message: "invalid persisted execution record"}
	}
	switch record.Status {
	case RecordActive:
		if record.EndedAt != nil {
			return nil, "", &database.ErrInvalid{Message: "active execution record has an end time"}
		}
	case RecordClosed, RecordRevoked, RecordExpired:
		if record.EndedAt == nil || record.EndedAt.IsZero() {
			return nil, "", &database.ErrInvalid{Message: "terminal execution record has no end time"}
		}
	default:
		return nil, "", &database.ErrInvalid{Message: "unknown execution record status"}
	}
	// Readers validate provenance before any writer stores it, so a
	// malformed envelope fails closed instead of being ignored.
	if p := record.Approval.Provenance; p != nil {
		if err := p.Validate(); err != nil {
			return nil, "", err
		}
	}
	if err := ValidateDeleteOnly(record.Approval); err != nil {
		return nil, "", err
	}
	if err := ValidateRootInput(record.Approval); err != nil {
		return nil, "", err
	}
	if err := ValidateDirect(record.Approval); err != nil {
		return nil, "", err
	}
	// A legacy policy-bound record without a generation stays readable so it
	// can be revoked and cleaned up; CheckPolicyGeneration denies its use.
	if record.PolicyGeneration > MaxPolicyGeneration ||
		(record.PolicyGeneration != 0 && !PolicyBound(record.Approval)) {
		return nil, "", &database.ErrInvalid{Message: "invalid execution record policy generation"}
	}
	return &record, obj.ETag, nil
}

func (r *reader) GetOperation(ctx context.Context, recordID, operationID string) (*OperationRead, error) {
	if _, err := RecordKey(recordID); err != nil {
		return nil, err
	}
	key, err := OperationKey(operationID)
	if err != nil {
		return nil, err
	}
	obj, err := r.db.Get(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("read execution operation: %w", err)
	}
	operation, err := DecodeStoredOperation(obj.Data)
	if err != nil {
		return nil, err
	}
	if operation.ID != operationID || operation.RecordID != recordID || obj.ETag == "" {
		return nil, &database.ErrInvalid{Message: "execution operation does not match its identifiers"}
	}
	switch operation.Status {
	case OperationQueued, OperationRunning, OperationSucceeded, OperationFailed, OperationCancelled:
	default:
		return nil, &database.ErrInvalid{Message: "unknown execution operation status"}
	}
	if err := validateOperationState(operation); err != nil {
		return nil, err
	}
	// Read the owning record last. A revocation after this read applies at the
	// caller's next request or step; admitted work may finish.
	record, _, err := r.GetRecord(ctx, recordID)
	if err != nil {
		if errors.Is(err, &database.ErrNotFound{}) {
			return nil, fmt.Errorf("%w: %w", ErrRecordNotFound, err)
		}
		return nil, err
	}
	if !operation.Origin.Equal(OriginFor(record.Approval)) {
		return nil, &database.ErrInvalid{Message: "execution operation origin does not match its record"}
	}
	return &OperationRead{Record: record, Operation: &operation, ETag: obj.ETag}, nil
}

// validateOperationState rejects stored operations whose async ID, parent
// operation ID or lease cannot have been written by UCP's store.
func validateOperationState(op Operation) error {
	if !canonicalUUID(op.AsyncOperationID) {
		return &database.ErrInvalid{Message: "execution operation has no valid async operation ID"}
	}
	if op.ParentOperationID != "" && (!canonicalUUID(op.ParentOperationID) || op.ParentOperationID == op.ID) {
		return &database.ErrInvalid{Message: "execution operation has an invalid parent operation ID"}
	}
	if !op.Origin.Valid() {
		return &database.ErrInvalid{Message: "execution operation has no valid origin"}
	}
	// A queued operation may keep the lease its last holder released, so the
	// next claim's generation keeps increasing. Only a running operation's
	// lease can be held.
	switch {
	case op.Status == OperationRunning && op.Lease == nil:
		return &database.ErrInvalid{Message: "running execution operation has no lease"}
	case op.Lease != nil && !validLease(*op.Lease, op.Approval.AssignedComponent):
		return &database.ErrInvalid{Message: "execution operation has an invalid lease"}
	}
	if p := op.FinishedDelete; p != nil {
		if err := p.Validate(); err != nil {
			return err
		}
		if p.Holder == nil || p.Holder.RecordID != op.RecordID || p.Holder.OperationID != op.ID ||
			p.Holder.Component != op.Approval.AssignedComponent || op.Lease == nil ||
			p.Holder.AttemptID != op.Lease.AttemptID || p.Holder.Generation != op.Lease.Generation ||
			!strings.HasSuffix(strings.ToLower(op.Approval.Action), "/delete") {
			return &database.ErrInvalid{Message: "execution delete completion does not match its operation"}
		}
	}
	return nil
}

func validLease(l Lease, assigned string) bool {
	return ValidComponentName(l.Holder) && l.Holder == assigned && canonicalUUID(l.AttemptID) &&
		l.Generation > 0 && !l.ExpiresAt.IsZero() && validProofEncoding(l.ProofDigest)
}

// DecodeStoredOperation decodes a persisted StoredOperation and restores its
// result. Decode operations only through it: database.Object.As squashes the
// embedded Operation, so it decodes the stored result string into
// Operation.Result and fails whenever an operation recorded a result.
func DecodeStoredOperation(data any) (Operation, error) {
	var stored StoredOperation
	if err := decode(data, &stored); err != nil {
		return Operation{}, fmt.Errorf("decode execution operation: %w", err)
	}
	operation := stored.Operation
	if stored.Result != "" {
		if !json.Valid([]byte(stored.Result)) {
			return Operation{}, &database.ErrInvalid{Message: "invalid persisted execution result"}
		}
		operation.Result = json.RawMessage(stored.Result)
	}
	return operation, nil
}

func decode(data, out any) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}
