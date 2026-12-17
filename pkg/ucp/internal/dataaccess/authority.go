// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"errors"
	"strings"

	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	wire "github.com/radius-project/radius/pkg/ucp/dataaccess"
)

// Authority returns the persisted authority of an envelope assigned to the caller, so a provider
// without store credentials can run the shared envelope verifier. It decides nothing: the
// provider's verifier and UCP's claim each check the returned authority. An envelope assigned to
// another component reads as not found, so the endpoint is not an existence oracle.
func (c *ComponentService) Authority(ctx context.Context, envelope execution.Envelope) (*wire.Authority, error) {
	caller, err := c.caller(ctx, "authority", "execution")
	if err != nil {
		return nil, err
	}
	if _, err := execution.RecordKey(envelope.RecordID); err != nil {
		return nil, err
	}
	if _, err := execution.OperationKey(envelope.OperationID); err != nil {
		return nil, err
	}
	store := c.mutations.inventory
	read, err := store.GetOperation(ctx, envelope.RecordID, envelope.OperationID)
	if err != nil {
		return nil, err
	}
	if read.Record == nil || read.Operation == nil || read.Operation.Approval.AssignedComponent != caller {
		return nil, &database.ErrNotFound{ID: envelope.OperationID}
	}
	operation := *read.Operation
	operation.Lease, operation.Result = nil, nil
	authority := &wire.Authority{Record: read.Record, Operation: &operation}

	seen := map[string]bool{read.Record.ID: true}
	for parent := read.Record.Approval.ParentRecordID; parent != "" && len(authority.Ancestors) < execution.MaxNestingDepth; {
		if seen[parent] {
			break
		}
		seen[parent] = true
		record, _, err := store.GetRecord(ctx, parent)
		if errors.Is(err, &database.ErrNotFound{}) {
			break
		}
		if err != nil {
			return nil, err
		}
		authority.Ancestors = append(authority.Ancestors, *record)
		parent = record.Approval.ParentRecordID
	}

	if read.Record.Approval.DeleteOnly {
		output, _, err := store.GetOwnedOutput(ctx, strings.ToLower(operation.Approval.ResourceID))
		switch {
		case err == nil:
			authority.OwnedOutput = output
		case errors.Is(err, &database.ErrNotFound{}), errors.Is(err, &database.ErrInvalid{}), errors.Is(err, execution.ErrOutputPending):
		default:
			return nil, err
		}
	}
	return authority, nil
}
