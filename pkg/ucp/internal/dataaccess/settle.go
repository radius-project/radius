// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	execution "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	wire "github.com/radius-project/radius/pkg/ucp/dataaccess"
	executionstore "github.com/radius-project/radius/pkg/ucp/internal/execution"
)

// claim claims bound work and settles outcomes the worker cannot settle:
// work past its queue-wait limit, and work whose terminal ARM status was
// published by an attempt that stopped before completing the operation.
func (h *Handler) claim(ctx context.Context, request wire.ClaimRequest) (*executionstore.Claim, error) {
	claim, err := h.leases.Claim(ctx, request.Envelope, request.Work)
	if errors.Is(err, executionstore.ErrQueueWaitExceeded) {
		// Report the final denial only once settlement is durable. A failed
		// settlement is retryable, so the worker redelivers the message (up to
		// MaxOperationRetryCount) instead of finishing it with status Accepted.
		if settleErr := h.service.FailQueueWaitExceeded(ctx, request.Envelope, request.Work); settleErr != nil {
			return nil, fmt.Errorf("settle queue-wait expiry: %w", settleErr)
		}
		return nil, err
	}
	if err != nil || claim.Outcome != executionstore.ClaimAcquired {
		return claim, err
	}
	return h.service.CompletePublished(ctx, h.leases, request.Envelope, claim)
}

// FailQueueWaitExceeded publishes Failed status for queued work that can never
// run because it waited past its queue-wait limit. Claim has already admitted
// the caller as the operation's assigned component and matched the work. Only
// a nonterminal status and resource state are changed, each conditioned on its
// read, so redelivery is idempotent. The resource is failed only at the
// version this operation last wrote (recorded in its status), so a newer
// operation's resource is never overwritten by a duplicate delivery.
func (s *Service) FailQueueWaitExceeded(ctx context.Context, envelope execution.Envelope, work execution.RoutedWork) error {
	read, err := s.inventory.GetOperation(ctx, envelope.RecordID, envelope.OperationID)
	if err != nil {
		return fmt.Errorf("read expired operation: %w", err)
	}
	op := read.Operation
	if op.Status != execution.OperationQueued || !execution.SameID(op.Approval.ResourceID, work.ResourceID) {
		return nil
	}
	statusObj, status, err := s.operationStatus(ctx, op)
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil
	} else if err != nil {
		return err
	}
	if status.Status.IsTerminal() {
		return nil
	}
	resource, err := s.database.Get(ctx, op.Approval.ResourceID)
	if err != nil && !errors.Is(err, &database.ErrNotFound{}) {
		return err
	}
	recorded, recordErr := recordedResourceETag(statusObj)
	if recordErr != nil {
		return recordErr
	}
	if err == nil && recorded != "" && resource.ETag == recorded {
		var current struct {
			ProvisioningState v1.ProvisioningState `json:"provisioningState"`
		}
		if err := reencode(resource.Data, &current); err != nil {
			return fmt.Errorf("decode expired operation resource: %w", err)
		}
		if !current.ProvisioningState.IsTerminal() {
			if err := s.patch(ctx, resource, map[string]any{"provisioningState": v1.ProvisioningStateFailed}); err != nil {
				return err
			}
		}
	}
	now := s.now().UTC()
	return s.patch(ctx, statusObj, map[string]any{
		"status": v1.ProvisioningStateFailed, "lastUpdatedTime": now, "endTime": now,
		"error": &v1.ErrorDetails{Code: v1.CodeQueueWaitLimitExceeded, Message: "Operation exceeded its queue-wait limit before a worker claimed it"},
	})
}

// CompletePublished makes a published terminal status authoritative. A
// worker publishes terminal status before it completes the operation; if
// completion failed, the next claim acquires a new attempt. That attempt
// completes the operation with the published result instead of running the
// controller again, and the claim reports completed.
func (s *Service) CompletePublished(ctx context.Context, leases *executionstore.WorkerLeaseAPI, envelope execution.Envelope, claim *executionstore.Claim) (*executionstore.Claim, error) {
	_, status, err := s.operationStatus(ctx, claim.Operation)
	if errors.Is(err, &database.ErrNotFound{}) {
		return claim, nil
	} else if err != nil {
		return nil, errors.Join(err, leases.Release(ctx, envelope, claim.Attempt()))
	}
	final := execution.OperationSucceeded
	switch status.Status {
	case v1.ProvisioningStateSucceeded:
	case v1.ProvisioningStateFailed:
		final = execution.OperationFailed
	case v1.ProvisioningStateCanceled:
		final = execution.OperationCancelled
	default:
		return claim, nil
	}
	body, err := json.Marshal(struct {
		State v1.ProvisioningState `json:"state"`
		Error *v1.ErrorDetails     `json:"error,omitempty"`
	}{status.Status, status.Error})
	if err != nil {
		return nil, errors.Join(err, leases.Release(ctx, envelope, claim.Attempt()))
	}
	op, err := leases.Complete(ctx, envelope, claim.Attempt(), final, body)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("complete published operation: %w", err), leases.Release(ctx, envelope, claim.Attempt()))
	}
	return &executionstore.Claim{Outcome: executionstore.ClaimCompleted, Operation: op}, nil
}

// operationStatus reads op's ARM status and checks that it belongs to op.
func (s *Service) operationStatus(ctx context.Context, op *execution.Operation) (*database.Object, *statusmanager.Status, error) {
	statusID, err := s.statusID(op.Approval.ResourceID, op.AsyncOperationID)
	if err != nil {
		return nil, nil, err
	}
	obj, err := s.database.Get(ctx, statusID)
	if err != nil {
		return nil, nil, err
	}
	if obj == nil || obj.ETag == "" || !execution.SameID(obj.ID, statusID) {
		return nil, nil, &database.ErrInvalid{Message: "status store returned invalid metadata"}
	}
	var status statusmanager.Status
	if err := reencode(obj.Data, &status); err != nil {
		return nil, nil, fmt.Errorf("decode stored status: %w", err)
	}
	if !execution.SameID(status.ID, statusID) || status.Name != op.AsyncOperationID ||
		!execution.SameID(status.LinkedResourceID, op.Approval.ResourceID) || status.Location != s.location {
		return nil, nil, &database.ErrInvalid{Message: "stored status does not belong to the operation"}
	}
	return obj, &status, nil
}

// resourceETagKey is an internal status field recording the resource version
// the operation last wrote. The ARM status API decodes statusmanager.Status,
// so the field is never returned to clients.
const resourceETagKey = "resourceETag"

// boundStatus is a stored status together with its internal resource version.
type boundStatus struct {
	statusmanager.Status
	ResourceETag string `json:"resourceETag,omitempty"`
}

// recordedResourceETag returns the resource version recorded in a stored status.
func recordedResourceETag(obj *database.Object) (string, error) {
	var recorded struct {
		ResourceETag string `json:"resourceETag"`
	}
	if err := reencode(obj.Data, &recorded); err != nil {
		return "", fmt.Errorf("decode stored status: %w", err)
	}
	return recorded.ResourceETag, nil
}

// RecordResourceVersion records the operation resource's current version in
// the held operation's status before the holder releases its lease, so
// queue-wait recovery can fail the resource this operation wrote. A missing
// or terminal status, or a missing resource, records nothing.
func (s *Service) RecordResourceVersion(ctx context.Context, envelope execution.Envelope, attempt execution.Attempt, work execution.RoutedWork) error {
	// It writes only the status, so like terminal publication it also admits
	// the holder of a delete that already removed the resource's inventory.
	op, _, err := s.admitStatus(ctx, envelope, attempt, work, true)
	if err != nil {
		return err
	}
	statusObj, status, err := s.operationStatus(ctx, op)
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil
	} else if err != nil {
		return err
	}
	if status.Status.IsTerminal() {
		return nil
	}
	resource, err := s.database.Get(ctx, op.Approval.ResourceID)
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil
	} else if err != nil {
		return err
	}
	recorded, err := recordedResourceETag(statusObj)
	if err != nil || resource.ETag == recorded {
		return err
	}
	return s.patch(ctx, statusObj, map[string]any{resourceETagKey: resource.ETag})
}
