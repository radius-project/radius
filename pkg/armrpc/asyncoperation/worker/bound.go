// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/queue"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// BoundClient is implemented by the token-authenticated UCP client.
// Bound queue messages never use a direct status/database authority.
type BoundClient interface {
	Claim(context.Context, dataaccess.ClaimRequest) (*dataaccess.ClaimResult, error)
	Extend(context.Context, dataaccess.Operation) error
	Complete(context.Context, dataaccess.Complete) error
	Release(context.Context, dataaccess.Operation) error
	SetState(context.Context, dataaccess.State) error
	UpdateStatus(context.Context, dataaccess.Status) error
}

var _ BoundClient = (*dataaccess.Client)(nil)

// defaultClaimRetryDelays bounds the wait for a frontend handoff: the frontend
// enqueues while it holds the lease and releases it immediately afterwards, and
// a claim racing that release or another operation write loses its ETag.
var defaultClaimRetryDelays = []time.Duration{100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second}

// handoffTransient reports a claim denial that a frontend handoff makes
// transient: UCP's ErrLeaseHeld (OperationNotAssigned), or ErrOperationChanged
// (Conflict), where the claim lost its conditional write to a concurrent
// operation update and wrote nothing. Retrying re-runs every claim check
// against the current operation.
func handoffTransient(err error) bool {
	remote, ok := errors.AsType[*dataaccess.RemoteError](err)
	return ok && remote.Status == http.StatusConflict &&
		(remote.Details.Code == v1.CodeOperationNotAssigned || remote.Details.Code == v1.CodeConflict)
}

// finalClaimCodes are claim denials that no redelivery can change. UCP has
// already settled the operation's status, so the message is finished.
var finalClaimCodes = map[string]bool{
	v1.CodeQueueWaitLimitExceeded:   true,
	v1.CodeExecutionRecordNotActive: true,
	v1.CodeOperationCanceled:        true,
}

// unclaimable reports whether a bound message whose claim failed should be
// finished rather than redelivered: the denial is final, or the message has
// exhausted MaxOperationRetryCount. Other failures stay retryable.
func (w *AsyncRequestProcessWorker) unclaimable(err error, message *queue.Message) bool {
	if remote, ok := errors.AsType[*dataaccess.RemoteError](err); ok && finalClaimCodes[remote.Details.Code] {
		return true
	}
	return message.DequeueCount > w.options.MaxOperationRetryCount
}

// claimWithRetry retries a claim only while another attempt holds the lease or
// the claim lost a concurrent operation write.
func (w *AsyncRequestProcessWorker) claimWithRetry(ctx context.Context, request dataaccess.ClaimRequest) (*dataaccess.ClaimResult, error) {
	delays := w.claimRetryDelays
	if delays == nil {
		delays = defaultClaimRetryDelays
	}
	for i := 0; ; i++ {
		claim, err := w.options.DataAccess.Claim(ctx, request)
		if !handoffTransient(err) || i >= len(delays) {
			return claim, err
		}
		timer := time.NewTimer(delays[i])
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, errors.Join(err, ctx.Err())
		case <-timer.C:
		}
	}
}

func (w *AsyncRequestProcessWorker) claimBound(ctx context.Context, request *ctrl.Request) (context.Context, bool, error) {
	if request == nil || request.Execution == nil {
		return ctx, false, errors.New("worker data-access requires a bound operation")
	}
	if w.options.DataAccess == nil {
		return ctx, false, errors.New("record-bound worker requires a UCP data-access client")
	}
	claim, err := w.claimWithRetry(ctx, *request.Execution)
	if err != nil {
		return ctx, false, err
	}
	if claim == nil {
		return ctx, false, errors.New("UCP returned no claim")
	}
	held := dataaccess.Operation{Envelope: request.Execution.Envelope, Work: request.Execution.Work, Attempt: claim.Attempt}
	target, parseErr := resources.ParseResource(request.ResourceID)
	expectedType := ""
	if parseErr == nil {
		expectedType = (v1.OperationType{Type: target.Type(), Method: v1.OperationMethod(held.Work.Input.Method)}).String()
	}
	if parseErr != nil || claim.AsyncOperationID != request.OperationID.String() ||
		!execution.SameID(request.ResourceID, held.Work.ResourceID) ||
		request.APIVersion != held.Work.Input.APIVersion || request.OperationType != expectedType ||
		request.Force != held.Work.Input.Force {
		mismatch := errors.New("queue metadata does not match the persisted bound operation")
		if claim.Outcome == "acquired" {
			mismatch = errors.Join(mismatch, w.options.DataAccess.Release(ctx, held))
		}
		return ctx, false, mismatch
	}
	if claim.Outcome == "completed" {
		return ctx, true, nil
	}
	if claim.Outcome != "acquired" || claim.Attempt.ID == "" || claim.Attempt.Generation == 0 {
		return ctx, false, errors.New("UCP returned invalid worker attempt")
	}
	return dataaccess.WithOperation(ctx, held), false, nil
}

func (w *AsyncRequestProcessWorker) updateBound(ctx context.Context, state v1.ProvisioningState, opErr *v1.ErrorDetails, properties map[string]any) error {
	held, ok := dataaccess.OperationFromContext(ctx)
	if !ok || w.options.DataAccess == nil {
		return errors.New("record-bound status update requires a current UCP data-access claim")
	}
	err := w.options.DataAccess.SetState(ctx, dataaccess.State{Operation: held, Target: held.Work.ResourceID, State: state})
	if errors.Is(err, &database.ErrNotFound{}) {
		ucplog.FromContextOrDiscard(ctx).Info("Bound operation resource no longer exists; updating status only")
	} else if err != nil {
		return err
	}
	return w.options.DataAccess.UpdateStatus(ctx, dataaccess.Status{Operation: held, State: state, Error: opErr, Properties: properties})
}

func (w *AsyncRequestProcessWorker) completeBound(ctx context.Context, message *queue.Message, result ctrl.Result) error {
	held, ok := dataaccess.OperationFromContext(ctx)
	if !ok || w.options.DataAccess == nil {
		return errors.New("record-bound completion requires a current attempt")
	}
	if result.Requeue {
		// Preserve the existing in-progress status. A retry is not a terminal
		// failure or success and must not make polling report one.
		return w.options.DataAccess.Release(ctx, held)
	}
	status := execution.OperationSucceeded
	switch result.ProvisioningState() {
	case v1.ProvisioningStateFailed:
		status = execution.OperationFailed
	case v1.ProvisioningStateCanceled:
		status = execution.OperationCancelled
	case v1.ProvisioningStateSucceeded:
	default:
		return fmt.Errorf("nonterminal worker result %s cannot complete execution", result.ProvisioningState())
	}
	if err := w.updateBound(ctx, result.ProvisioningState(), result.Error, result.Properties); err != nil {
		return err
	}
	body, err := json.Marshal(struct {
		State v1.ProvisioningState `json:"state"`
		Error *v1.ErrorDetails     `json:"error,omitempty"`
	}{result.ProvisioningState(), result.Error})
	if err != nil {
		return err
	}
	if err := w.options.DataAccess.Complete(ctx, dataaccess.Complete{Operation: held, State: status, Result: body}); err != nil {
		return err
	}
	return w.requestQueue.FinishMessage(ctx, message)
}
