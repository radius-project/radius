/*
Copyright 2023 The Radius Authors.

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

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	manager "github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/records"
	"github.com/radius-project/radius/pkg/authz/rpcheck"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/metrics"
	"github.com/radius-project/radius/pkg/components/queue"
	"github.com/radius-project/radius/pkg/components/trace"
	"github.com/radius-project/radius/pkg/logging"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"

	"golang.org/x/sync/semaphore"
)

const (
	// defaultMaxOperationConcurrency is the default maximum concurrency to process async request operation.
	defaultMaxOperationConcurrency = 10

	// defaultMaxOperationRetryCount is the default maximum retry count to process async operation.
	defaultMaxOperationRetryCount = 3

	// messageExtendMargin is the default margin duration before extending message lock.
	defaultMessageExtendMargin = time.Duration(30) * time.Second

	// minMessageLockDuration is the default minimum duration of message lock duration.
	defaultMinMessageLockDuration = time.Duration(5) * time.Second

	// deduplicationDuration is the default duration for the deduplication detection.
	defaultDeduplicationDuration = time.Duration(30) * time.Second

	// defaultDequeueInterval is the default duration for the dequeue interval.
	defaultDequeueInterval = time.Duration(200) * time.Millisecond
)

// Options configures AsyncRequestProcessorWorker
type Options struct {
	// DataAccess is required for record-bound queue messages. When configured,
	// unbound messages are denied; no legacy status manager/database fallback.
	DataAccess BoundClient
	// MaxOperationConcurrency is the maximum concurrency to process async request operation.
	MaxOperationConcurrency int

	// MaxOperationRetryCount is the maximum retry count to process async request operation.
	MaxOperationRetryCount int

	// MessageExtendMargin is the margin duration for clock skew before extending message lock.
	MessageExtendMargin time.Duration

	// MinMessageLockDuration is the minimum duration of message lock duration.
	MinMessageLockDuration time.Duration

	// DeduplicationDuration is the duration for the deduplication detection.
	DeduplicationDuration time.Duration

	// DequeueIntervalDuration is the duration for the dequeue interval.
	DequeueIntervalDuration time.Duration
}

// AsyncRequestProcessWorker is the worker to process async requests.
type AsyncRequestProcessWorker struct {
	options      Options
	sm           manager.StatusManager
	registry     *ControllerRegistry
	requestQueue queue.Client

	sem *semaphore.Weighted

	// leaseHeartbeat and claimRetryDelays override the bound-lease defaults in tests.
	leaseHeartbeat   time.Duration
	claimRetryDelays []time.Duration
}

// New creates AsyncRequestProcessWorker server instance.
func New(
	options Options,
	sm manager.StatusManager,
	qu queue.Client,
	ctrlRegistry *ControllerRegistry) *AsyncRequestProcessWorker {
	if options.MaxOperationConcurrency == 0 {
		options.MaxOperationConcurrency = defaultMaxOperationConcurrency
	}
	if options.MaxOperationRetryCount == 0 {
		options.MaxOperationRetryCount = defaultMaxOperationRetryCount
	}
	if options.MessageExtendMargin == time.Duration(0) {
		options.MessageExtendMargin = defaultMessageExtendMargin
	}
	if options.MinMessageLockDuration == time.Duration(0) {
		options.MinMessageLockDuration = defaultMinMessageLockDuration
	}
	if options.DeduplicationDuration == time.Duration(0) {
		options.DeduplicationDuration = defaultDeduplicationDuration
	}
	if options.DequeueIntervalDuration <= time.Duration(0) {
		options.DequeueIntervalDuration = defaultDequeueInterval
	}

	return &AsyncRequestProcessWorker{
		options:      options,
		sm:           sm,
		registry:     ctrlRegistry,
		requestQueue: qu,
		sem:          semaphore.NewWeighted(int64(options.MaxOperationConcurrency)),
	}
}

// Start starts worker's message loop - it starts a loop to process messages from a queue concurrently, and handles deduplication, updating
// resource and operation status, and running the operation. It returns an error if it fails to start the dequeuer.
func (w *AsyncRequestProcessWorker) Start(ctx context.Context) error {
	logger := ucplog.FromContextOrDiscard(ctx)
	msgCh, err := queue.StartDequeuer(ctx, w.requestQueue, queue.WithDequeueInterval(w.options.DequeueIntervalDuration))
	if err != nil {
		return err
	}

	// this loop will run until msgCh is closed (or when ctx is canceled)
	for msg := range msgCh {
		// This semaphore will maintain the number of go routines to process the messages concurrently.
		if err := w.sem.Acquire(ctx, 1); err != nil {
			break
		}

		go func(msgreq *queue.Message) {
			defer w.sem.Release(1)

			op := &ctrl.Request{}
			if err := json.Unmarshal(msgreq.Data, op); err != nil {
				logger.Error(err, "failed to unmarshal queue message.")
				return
			}

			reqCtx := trace.WithTraceparent(ctx, op.TraceparentID)

			// Populate the default attributes in the current context so all logs will have these fields.
			reqCtx = ucplog.WrapLogContext(reqCtx,
				logging.LogFieldResourceID, op.ResourceID,
				logging.LogFieldOperationID, op.OperationID,
				logging.LogFieldOperationType, op.OperationType,
				logging.LogFieldDequeueCount, msgreq.DequeueCount)

			opLogger := ucplog.FromContextOrDiscard(reqCtx)
			if w.options.DataAccess != nil && op.Execution == nil {
				opLogger.Error(errors.New("bound operation missing"), "worker data-access refuses legacy queue authority")
				return
			}

			armReqCtx, err := op.ARMRequestContext()
			if err != nil {
				opLogger.Error(err, "failed to get ARM request context.")
				return
			}
			reqCtx = v1.WithARMRequestContext(reqCtx, armReqCtx)
			reqCtx = records.WithIDs(reqCtx, records.IDs{RecordID: op.AuthzRecordID, OperationID: op.AuthzOperationID})
			if op.Execution != nil {
				var completed bool
				reqCtx, completed, err = w.claimBound(reqCtx, op)
				if err != nil {
					opLogger.Error(err, "bound work was not claimed; no legacy fallback")
					if w.unclaimable(err, msgreq) {
						if err := w.requestQueue.FinishMessage(reqCtx, msgreq); err != nil {
							opLogger.Error(err, "finish unclaimable bound message")
						}
					}
					return
				}
				if completed {
					if err := w.requestQueue.FinishMessage(reqCtx, msgreq); err != nil {
						opLogger.Error(err, "finish completed bound message")
					}
					return
				}
			}

			asyncCtrl, err := w.registry.Get(armReqCtx.OperationType)
			if err != nil {
				opLogger.Error(err, "failed to get async controller.")
				if op.Execution != nil {
					held, _ := dataaccess.OperationFromContext(reqCtx)
					if err := w.options.DataAccess.Release(reqCtx, held); err != nil {
						opLogger.Error(err, "release unknown bound controller")
					}
					return
				}
				if err := w.requestQueue.FinishMessage(reqCtx, msgreq); err != nil {
					opLogger.Error(err, "failed to finish the message")
				}
				return
			}

			if asyncCtrl == nil {
				opLogger.Error(nil, "cannot process unknown operation: "+armReqCtx.OperationType.String())
				if op.Execution != nil {
					held, _ := dataaccess.OperationFromContext(reqCtx)
					if err := w.options.DataAccess.Release(reqCtx, held); err != nil {
						opLogger.Error(err, "release unavailable bound controller")
					}
					return
				}
				if err := w.requestQueue.FinishMessage(reqCtx, msgreq); err != nil {
					opLogger.Error(err, "failed to finish the message")
				}

				return
			}

			if op.Execution != nil {
				if msgreq.DequeueCount > w.options.MaxOperationRetryCount {
					w.completeOperation(reqCtx, msgreq, ctrl.NewFailedResult(v1.ErrorDetails{Code: v1.CodeInternal, Message: "bound operation exceeded queue retry limit"}), nil)
					return
				}
				if err := w.updateBound(reqCtx, v1.ProvisioningStateUpdating, nil, nil); err != nil {
					opLogger.Error(err, "bound updating status denied")
					return
				}
				w.runOperation(reqCtx, msgreq, asyncCtrl)
				return
			}

			status, err := w.sm.Get(reqCtx, armReqCtx.ResourceID, op.OperationID)
			missing := errors.Is(err, &database.ErrNotFound{})
			if err != nil && !missing {
				opLogger.Error(err, "failed to read operation status; leaving message for retry")
				return
			}
			// Status is persisted before enqueue. A delivery after completion or expiry must
			// never touch the target, even when the message has exhausted its retries.
			if missing || status.Status.IsTerminal() {
				opLogger.Info("finishing stale async operation message", "statusMissing", missing)
				if err := w.requestQueue.FinishMessage(reqCtx, msgreq); err != nil {
					opLogger.Error(err, "failed to finish the message")
				}
				return
			}

			if msgreq.DequeueCount > w.options.MaxOperationRetryCount {
				errMsg := fmt.Sprintf("exceeded max retry count to process async operation message: %d", msgreq.DequeueCount)
				opLogger.Error(nil, errMsg)
				failed := ctrl.NewFailedResult(v1.ErrorDetails{
					Code:    v1.CodeInternal,
					Message: errMsg,
				})
				w.completeOperation(reqCtx, msgreq, failed, asyncCtrl)
				return
			}

			// TODO: Handle the edge cases:
			// 1. The same message is delivered twice in multiple instances.
			// 2. provisioningState is not matched between resource and operationStatuses

			if w.recentlyUpdating(status) {
				opLogger.Info("duplicated message detected")
				return
			}

			// B6: claim the authorization operation before doing any work.
			if mode := authz.ProcessMode(); mode != authz.ModeOff {
				code, err := rpcheck.Claim(reqCtx, asyncCtrl.DatabaseClient(), op.AuthzOperationID)
				if err != nil {
					opLogger.Error(err, "failed to claim authorization operation")
					code = v1.CodeAuthorizationUnavailable
				}
				if code != "" {
					decision := authz.Decision{Code: code, Action: armReqCtx.OperationType.String(), Target: op.ResourceID}
					if err := authz.Apply(reqCtx, mode, decision); err != nil {
						failed := ctrl.NewFailedResult(v1.ErrorDetails{Code: code, Message: err.Error(), Target: op.ResourceID})
						w.completeOperation(reqCtx, msgreq, failed, asyncCtrl)
						return
					}
				}
			}

			if err = w.updateResourceAndOperationStatus(reqCtx, asyncCtrl, op, v1.ProvisioningStateUpdating, nil, nil); err != nil {
				return
			}

			w.runOperation(reqCtx, msgreq, asyncCtrl)
		}(msg)
	}

	logger.Info("Message loop stopped...")
	return nil
}

func (w *AsyncRequestProcessWorker) runOperation(ctx context.Context, message *queue.Message, asyncCtrl ctrl.Controller) {
	ctx, span := trace.StartConsumerSpan(ctx, "worker.runOperation receive", trace.BackendTracerName)
	defer span.End()
	logger := ucplog.FromContextOrDiscard(ctx)

	asyncReq := &ctrl.Request{}
	if err := json.Unmarshal(message.Data, asyncReq); err != nil {
		logger.Error(err, "failed to unmarshal queue message.")
		return
	}
	asyncReqCtx, opCancel := context.WithCancel(ctx)
	// Ensure that asyncReqCtx context is cancelled when runOperation returns.
	// That is, cancelling asyncReqCtx signals to ctrl.Run() to cancel the execution,
	// resulting in completing the go-routine calling ctrl.Run() when runOperation returns.
	defer opCancel()

	opDone := make(chan struct{}, 1)
	opStartAt := time.Now()

	// Lease renewal and terminal completion both conditionally write the bound
	// operation, so they are serialized: a completion waits for any in-flight
	// renewal, and no renewal starts after completion.
	var lifecycle sync.Mutex
	completed := false
	complete := func(result ctrl.Result) {
		lifecycle.Lock()
		defer lifecycle.Unlock()
		completed = true
		w.completeOperation(ctx, message, result, asyncCtrl)
	}

	// Start new go routine to cancel and timeout async operation.
	go func() {
		defer func(done chan struct{}) {
			defer close(done)
			if err := recover(); err != nil {
				msg := fmt.Errorf("recovering from panic %v: %s", err, debug.Stack())
				logger.Error(msg, "recovering from panic")

				// A panic means the controller crashed (for example, a nil dereference). By default the
				// message is left unfinished and redelivered after the message lock expires, and only
				// after it has been redelivered more than 'w.options.MaxOperationRetryCount' times is the
				// operation marked 'Failed' - with a generic "exceeded max retry count" message that hides
				// the real cause.
				//
				// To preserve the real cause, on the final attempt complete the operation as Failed using
				// the panic details. Earlier attempts are still left unfinished so they are retried. We
				// only do this when the request context is still active (Err() == nil); if it was
				// canceled or its deadline was exceeded (operation timeout or worker shutdown), those
				// paths own completion and must not be overwritten.
				if message.DequeueCount >= w.options.MaxOperationRetryCount && asyncReqCtx.Err() == nil {
					failed := ctrl.NewFailedResult(v1.ErrorDetails{
						Code:    v1.CodeInternal,
						Message: fmt.Sprintf("unexpected error while processing async operation: %v", err),
					})
					complete(failed)
				}
			}
		}(opDone)

		logger.Info("Start processing operation.")
		result, err := asyncCtrl.Run(asyncReqCtx, asyncReq)
		// Update the result if an error is returned from the controller.
		// Check that the result is empty to ensure we don't override it, it shouldn't happen.
		// Controller should always either return non-empty error or non-empty result, but not both.
		if err != nil && result.Error == nil {
			armErr := extractError(err)
			result.SetFailed(armErr, false)
		}

		// We need the if/else here to prevent a panic inside the logger.
		if result.Error == nil {
			logger.Info("Operation returned", "success", "true", "provisioningState", result.ProvisioningState())
		} else {
			logger.Info("Operation returned", "success", "false", "provisioningState", result.ProvisioningState(), "err", result.Error)
		}

		// There are two cases when asyncReqCtx is canceled.
		// 1. When the operation is timed out, w.completeOperation will be called in L186
		// 2. When parent context is canceled or done, we need to requeue the operation to reprocess the request.
		// Such cases should not call w.completeOperation.
		if !errors.Is(asyncReqCtx.Err(), context.Canceled) {
			complete(result)
		}
		trace.SetAsyncResultStatus(result, span)
	}()

	operationTimeoutAfter := time.After(asyncReq.Timeout())
	// The UCP endpoint grants five minutes; renew independently of message
	// visibility so queue locks never stand in for execution authority.
	heartbeatInterval := w.leaseHeartbeat
	if heartbeatInterval <= 0 {
		heartbeatInterval = time.Minute
	}
	leaseHeartbeat := time.NewTicker(heartbeatInterval)
	defer leaseHeartbeat.Stop()
	// A persistent timer: the heartbeat must not restart the queue-lock countdown.
	messageExtend := time.NewTimer(w.getMessageExtendDuration(message.NextVisibleAt))
	defer messageExtend.Stop()

	for {
		select {
		case <-leaseHeartbeat.C:
			if asyncReq.Execution != nil {
				held, ok := dataaccess.OperationFromContext(ctx)
				if !ok || w.options.DataAccess == nil {
					opCancel()
					logger.Error(errors.New("bound operation context missing"), "execution heartbeat denied")
					return
				}
				lifecycle.Lock()
				var err error
				if !completed {
					err = w.options.DataAccess.Extend(ctx, held)
				}
				lifecycle.Unlock()
				if err != nil {
					opCancel()
					logger.Error(err, "execution lease extension denied; retaining queue message")
					return
				}
			}
		case <-messageExtend.C:
			if err := w.requestQueue.ExtendMessage(ctx, message); err != nil {
				logger.Error(err, "fails to extend message lock")
			} else {
				logger.Info("Extended message lock duration.", "nextVisibleTime", message.NextVisibleAt.UTC().String())
				metrics.DefaultAsyncOperationMetrics.RecordExtendedAsyncOperation(ctx, asyncReq)
			}
			messageExtend.Reset(w.getMessageExtendDuration(message.NextVisibleAt))

		case <-operationTimeoutAfter:
			logger.Info("Cancelling async operation.")

			opCancel()
			errMessage := fmt.Sprintf("Operation (%s) has timed out because it was processing longer than %d s.", asyncReq.OperationType, int(asyncReq.Timeout().Seconds()))
			result := ctrl.NewCanceledResult(errMessage)
			result.Error.Target = asyncReq.ResourceID
			complete(result)
			return

		case <-ctx.Done():
			logger.Info("Stopping processing async operation. This operation will be reprocessed.")
			return

		case <-opDone:
			// FIXME: Would this give me all the operations? No matter if it is successful or cancelled or failed?
			metrics.DefaultAsyncOperationMetrics.RecordAsyncOperationDuration(ctx, asyncReq, opStartAt)

			opEndAt := time.Now()
			logger.Info("End processing operation.", "startAt", opStartAt.UTC(), "endAt", opEndAt.UTC(), "duration", opEndAt.Sub(opStartAt))
			return
		}
	}
}

func extractError(err error) v1.ErrorDetails {
	// An enforced authorization denial reports its code and public message, never the wrapped error.
	if denied, ok := errors.AsType[*authz.DeniedError](err); ok {
		if body, convErr := denied.ErrorResponse(); convErr == nil {
			return *body.Error
		}
	}
	// A failed call to an internal Radius service reports its status class and closed-set code,
	// never the downstream message.
	if downstream, ok := errors.AsType[*v1.DownstreamError](err); ok {
		_, details := downstream.Public()
		return details
	}
	if clientErr, ok := err.(*v1.ErrClientRP); ok {
		return v1.ErrorDetails{Code: clientErr.Code, Message: clientErr.Message}
	} else {
		return v1.ErrorDetails{Code: v1.CodeInternal, Message: err.Error()}
	}
}

func (w *AsyncRequestProcessWorker) completeOperation(ctx context.Context, message *queue.Message, result ctrl.Result, asyncCtrl ctrl.Controller) {
	logger := ucplog.FromContextOrDiscard(ctx)
	req := &ctrl.Request{}
	if err := json.Unmarshal(message.Data, req); err != nil {
		logger.Error(err, "failed to unmarshal queue message.")
		return
	}
	if req.Execution != nil {
		if err := w.completeBound(ctx, message, result); err != nil {
			logger.Error(err, "bound completion failed; no replay or direct cleanup")
		}
		return
	}
	if w.options.DataAccess != nil {
		logger.Error(errors.New("bound operation missing"), "worker data-access refuses direct completion")
		return
	}

	err := w.updateResourceAndOperationStatus(ctx, asyncCtrl, req, result.ProvisioningState(), result.Error, result.Properties)
	if err != nil {
		logger.Error(err, "failed to update resource and/or operation status")
		return
	}

	// Finish the message only if Requeue is false. Otherwise, AsyncRequestProcessWorker will requeue the message and process it again.
	if !result.Requeue {
		if err := w.requestQueue.FinishMessage(ctx, message); err != nil {
			logger.Error(err, "failed to finish the message")
		}
	}

	if !result.Requeue && asyncCtrl != nil {
		rpcheck.Finish(ctx, asyncCtrl.DatabaseClient(), req.AuthzOperationID, result.Error == nil)
	}

	metrics.DefaultAsyncOperationMetrics.RecordAsyncOperation(ctx, req, &result)
}

func (w *AsyncRequestProcessWorker) updateResourceAndOperationStatus(ctx context.Context, asyncCtrl ctrl.Controller, req *ctrl.Request, state v1.ProvisioningState, opErr *v1.ErrorDetails, properties map[string]any) error {
	if req.Execution != nil {
		return w.updateBound(ctx, state, opErr, properties)
	}
	if w.options.DataAccess != nil {
		return errors.New("worker data-access refuses direct status updates")
	}
	logger := ucplog.FromContextOrDiscard(ctx)

	rID, err := resources.ParseResource(req.ResourceID)
	if err != nil {
		logger.Error(err, "failed to parse resource ID")
		return err
	}

	err = updateResourceState(ctx, asyncCtrl, req, rID.String(), state)
	if errors.Is(err, &database.ErrNotFound{}) {
		logger.Info("failed to update the provisioningState in resource because it no longer exists.")
	} else if err != nil {
		logger.Error(err, "failed to update the provisioningState in resource.")
		return err
	}

	// Otherwise we update the operationStatus to the result.
	now := time.Now().UTC()
	err = w.sm.Update(ctx, rID, req.OperationID, state, &now, opErr, properties)
	if err != nil {
		logger.Error(err, "failed to update operationstatus", "operationID", req.OperationID.String())
		return err
	}

	return nil
}

func (w *AsyncRequestProcessWorker) recentlyUpdating(status *manager.Status) bool {
	return status.Status == v1.ProvisioningStateUpdating && !status.LastUpdatedTime.IsZero() &&
		status.LastUpdatedTime.Add(w.options.DeduplicationDuration).After(time.Now().UTC())
}

func (w *AsyncRequestProcessWorker) getMessageExtendDuration(visibleAt time.Time) time.Duration {
	d := time.Until(visibleAt.Add(-w.options.MessageExtendMargin))
	if d <= 0 {
		return w.options.MinMessageLockDuration
	}
	return d
}

// updateResourceState sets the provisioningState of the resource id to state. When asyncCtrl is a
// ctrl.OwnershipChecker and the operation req no longer owns the resource, it leaves the resource alone. The ownership
// check reads the same version of the resource that is saved, with its ETag, so a newer operation that takes the
// resource in between makes the save fail, and the retry sees the new owner.
func updateResourceState(ctx context.Context, asyncCtrl ctrl.Controller, req *ctrl.Request, id string, state v1.ProvisioningState) error {
	obj, err := asyncCtrl.DatabaseClient().Get(ctx, id)
	if err != nil {
		return err
	}

	if checker, ok := asyncCtrl.(ctrl.OwnershipChecker); ok {
		owns, err := checker.OwnsResource(obj, req)
		if err != nil {
			return err
		}
		if !owns {
			ucplog.FromContextOrDiscard(ctx).Info("The operation no longer owns the resource, so the resource's provisioningState is left unchanged.", "provisioningState", string(state))
			return nil
		}
	}

	objmap := obj.Data.(map[string]any)
	pState, ok := objmap["provisioningState"].(string)
	if ok && strings.EqualFold(pState, string(state)) {
		// Do not update it if provisioning state is already the target state.
		// This happens when redeploying worker can stop completing message.
		// So, provisioningState in Resource is updated but not in operationStatus record.
		return nil
	}

	objmap["provisioningState"] = string(state)

	err = asyncCtrl.DatabaseClient().Save(ctx, obj, database.WithETag(obj.ETag))
	if err != nil {
		return err
	}

	return nil
}
