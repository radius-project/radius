// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"errors"
	"fmt"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"uuid"
)

// ClaimFrontend claims routed work and replaces the generated frontend ARM ID
// with the immutable ID persisted by UCP. It installs the shared held-operation
// binding only after an actual claim; completed work must not be dispatched.
// The normal frontend ARM request context must already be installed.
func (c *Client) ClaimFrontend(ctx context.Context, request ClaimRequest) (context.Context, *ClaimResult, error) {
	identity, ok := authz.IdentityFromContext(ctx)
	if !ok {
		return ctx, nil, &authz.DeniedError{Code: v1.CodeInvalidAuthenticationInfo, Action: request.Work.Action, Target: request.Work.ResourceID}
	}
	if c.namespace == "" || identity.Component != "ucp" || identity.Namespace != c.namespace {
		return ctx, nil, &authz.DeniedError{Code: v1.CodeAuthorizationFailed, Action: request.Work.Action, Target: request.Work.ResourceID}
	}
	arm := v1.ARMRequestContextFromContext(ctx)
	if arm.ResourceID.String() != request.Work.ResourceID {
		return ctx, nil, errors.New("frontend target does not match routed work")
	}
	claim, err := c.Claim(ctx, request)
	if err != nil {
		return ctx, nil, err
	}
	id, err := uuid.Parse(claim.AsyncOperationID)
	if err != nil {
		return ctx, nil, fmt.Errorf("UCP returned invalid persisted async identity: %w", err)
	}
	if claim.Outcome != "completed" {
		if claim.Attempt.ID == "" || claim.Attempt.Generation == 0 {
			return ctx, nil, errors.New("UCP returned incomplete claim attempt")
		}
		ctx = WithOperation(ctx, Operation{Envelope: request.Envelope, Attempt: claim.Attempt, Work: request.Work})
	}
	arm.OperationID = id
	return ctx, claim, nil
}

// StartHeldAsync is the generic frontend lifecycle after ClaimFrontend. It uses
// the sole shared operation context; direct storage/status managers are absent.
func (c *Client) StartHeldAsync(ctx context.Context, object Object, etag string, timeout time.Duration) (savedETag string, err error) {
	held, ok := OperationFromContext(ctx)
	if !ok {
		return etag, errors.New("asynchronous frontend requires a current claimed operation")
	}
	savedETag = etag
	defer func() {
		if releaseErr := c.Release(ctx, held); releaseErr != nil {
			err = errors.Join(err, fmt.Errorf("frontend handoff release failed: %w", releaseErr))
		}
	}()
	switch held.Work.Input.Method {
	case "PUT":
		saved, saveErr := c.Save(ctx, Save{Operation: held, Object: object, ETag: etag, CreateOnly: etag == ""})
		if saveErr != nil {
			return savedETag, saveErr
		}
		savedETag = saved.ETag
	case "DELETE":
		if stateErr := c.SetState(ctx, State{Operation: held, Target: held.Work.ResourceID, State: v1.ProvisioningStateDeleting}); stateErr != nil {
			return savedETag, stateErr
		}
	default:
		return savedETag, errors.New("record-bound asynchronous frontend supports PUT and DELETE")
	}
	if err := c.CreateStatus(ctx, held); err != nil {
		return savedETag, err
	}
	if err := c.Enqueue(ctx, Enqueue{Operation: held, Timeout: timeout}); err != nil {
		return savedETag, err
	}
	return savedETag, nil
}
