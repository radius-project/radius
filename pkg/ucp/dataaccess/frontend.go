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
//
// If status creation fails after the resource was saved, no work was published,
// so the handoff marks the resource Failed at the version it saved; a later
// request is then admitted instead of conflicting with a stuck Accepted or
// Deleting resource. An enqueue failure changes nothing: the queue may hold
// the work, and failing the resource could admit another operation too soon.
func (c *Client) StartHeldAsync(ctx context.Context, object Object, etag string, timeout time.Duration) (savedETag string, err error) {
	held, ok := OperationFromContext(ctx)
	if !ok {
		return etag, errors.New("asynchronous frontend requires a current claimed operation")
	}
	markHandoff(ctx)
	savedETag = etag
	defer func() {
		if releaseErr := c.Release(ctx, held); releaseErr != nil {
			err = errors.Join(err, fmt.Errorf("frontend handoff release failed: %w", releaseErr))
		}
	}()
	// PATCH keeps its own method so the worker runs the provider's PATCH controller.
	var written string
	switch held.Work.Input.Method {
	case "PUT", "PATCH":
		saved, saveErr := c.Save(ctx, Save{Operation: held, Object: object, ETag: etag, CreateOnly: etag == ""})
		if saveErr != nil {
			return savedETag, saveErr
		}
		savedETag, written = saved.ETag, saved.ETag
	case "DELETE":
		stateETag, stateErr := c.setState(ctx, State{Operation: held, Target: held.Work.ResourceID, State: v1.ProvisioningStateDeleting, ETag: etag})
		if stateErr != nil {
			return savedETag, stateErr
		}
		written = stateETag
	default:
		return savedETag, errors.New("record-bound asynchronous frontend supports PUT, PATCH and DELETE")
	}
	if err := c.CreateStatus(ctx, held); err != nil {
		if written == "" {
			return savedETag, err
		}
		_, failErr := c.setState(ctx, State{Operation: held, Target: held.Work.ResourceID, State: v1.ProvisioningStateFailed, ETag: written})
		if failErr != nil {
			failErr = fmt.Errorf("mark unpublished resource failed: %w", failErr)
		}
		return savedETag, errors.Join(err, failErr)
	}
	if err := c.Enqueue(ctx, Enqueue{Operation: held, Timeout: timeout}); err != nil {
		return savedETag, err
	}
	return savedETag, nil
}
