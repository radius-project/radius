// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"fmt"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/records"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/queue"
	wire "github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"uuid"
)

// Enqueue publishes only current held work to its assigned component's queue.
// It never accepts a queue name or independently supplied async/resource ID.
func (s *Service) Enqueue(ctx context.Context, request wire.Enqueue) error {
	op, id, err := s.admitStatus(ctx, request.Envelope, request.Attempt, request.Work, false)
	if err != nil {
		return err
	}
	client := s.queues[op.Approval.AssignedComponent]
	if client == nil {
		return &authz.DeniedError{Code: v1.CodeAuthorizationUnavailable, Action: request.Work.Input.Method, Target: op.Approval.ResourceID}
	}
	if request.Timeout <= 0 {
		return &database.ErrInvalid{Message: "queue operation timeout must be positive"}
	}
	obj, err := s.database.Get(ctx, id)
	if err != nil {
		return err
	}
	var status statusmanager.Status
	if obj == nil || obj.ID != id {
		return &database.ErrInvalid{Message: "queue status metadata mismatch"}
	}
	if err := obj.As(&status); err != nil {
		return fmt.Errorf("decode status before enqueue: %w", err)
	}
	if status.ID != id || status.Name != op.AsyncOperationID || status.LinkedResourceID != op.Approval.ResourceID ||
		status.Location != s.location || status.Status != v1.ProvisioningStateAccepted {
		return &authz.DeniedError{Code: v1.CodeGrantScopeExceeded, Action: request.Work.Input.Method, Target: id}
	}
	asyncID, err := uuid.Parse(op.AsyncOperationID)
	if err != nil {
		return fmt.Errorf("parse stored async ID: %w", err)
	}
	// The approval stores the lowercased canonical ID, which the holder check
	// has matched case-insensitively to the work. Providers get the routed ID
	// so case-sensitive lookups such as recipe types see the original casing.
	resource, err := resources.ParseResource(request.Work.ResourceID)
	if err != nil {
		return err
	}
	method := strings.ToUpper(request.Work.Input.Method)
	if method != "PUT" && method != "PATCH" && method != "DELETE" {
		return &database.ErrInvalid{Message: "queue publication supports exact PUT, PATCH or DELETE operations"}
	}
	operationType := (v1.OperationType{Type: resource.Type(), Method: v1.OperationMethod(method)}).String()
	message := &ctrl.Request{OperationID: asyncID, ResourceID: request.Work.ResourceID, APIVersion: request.Work.Input.APIVersion,
		OperationType: operationType, OperationTimeout: &request.Timeout,
		Execution: &wire.ClaimRequest{Envelope: request.Envelope, Work: request.Work}}
	ids := records.IDsFromContext(ctx)
	message.AuthzRecordID, message.AuthzOperationID = ids.RecordID, ids.OperationID
	// Encode once before publication. A failure may have committed; no replay or status deletion.
	if err := client.Enqueue(ctx, queue.NewMessage(message)); err != nil {
		return fmt.Errorf("enqueue outcome may be unknown; status retained, no replay: %w", err)
	}
	return nil
}
