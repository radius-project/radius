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

// Package awsresources contains the UCP backend controller that finishes AWS resource operations. UCP owns every
// create, update, and delete of an AWS resource: the frontend starts it in AWS Cloud Control and queues an operation,
// and this controller waits for AWS and then updates the resource's record.
package awsresources

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"uuid"

	cctypes "github.com/aws/aws-sdk-go-v2/service/cloudcontrol/types"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/worker"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/resources"
	resources_aws "github.com/radius-project/radius/pkg/ucp/resources/aws"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

var (
	_ ctrl.Controller       = (*AwaitController)(nil)
	_ ctrl.OwnershipChecker = (*AwaitController)(nil)
)

// AwaitController waits for an AWS resource operation to finish and updates the record. It polls Cloud Control with
// the request token saved on the record. Native create completion may also clean up temporary AWS tags, which
// requires separate write admission.
type AwaitController struct {
	ctrl.BaseController
	clients ucp_aws.Clients
	binder  ExecutionBinder
	method  v1.OperationMethod
}

// ExecutionBinder binds an operation to the execution record work of the request that queued it, such as
// execution.Runtime. It returns ctx unbound when component authorization is not enforced.
type ExecutionBinder interface {
	BindAWSPlaneWork(ctx context.Context, work execution.AWSPlaneWork) (context.Context, error)
}

// NewAwaitController creates an AwaitController for PUT or DELETE that never binds an operation to an execution
// record.
func NewAwaitController(opts ctrl.Options, clients ucp_aws.Clients, method v1.OperationMethod) (ctrl.Controller, error) {
	return NewBoundAwaitController(opts, clients, nil, method)
}

// NewBoundAwaitController creates an AwaitController for PUT or DELETE that binds each operation with binder to the
// execution record work its request was bound to. A nil binder binds nothing.
func NewBoundAwaitController(opts ctrl.Options, clients ucp_aws.Clients, binder ExecutionBinder, method v1.OperationMethod) (ctrl.Controller, error) {
	if clients.CloudControl == nil {
		return nil, errors.New("the AWS Cloud Control client is required")
	}
	return &AwaitController{
		BaseController: ctrl.NewBaseAsyncController(opts),
		clients:        clients,
		binder:         binder,
		method:         method,
	}, nil
}

// Register registers an AwaitController for PUT and DELETE under the AWS resource operation type. Each binds its
// operations with binder (see NewBoundAwaitController).
func Register(registry *worker.ControllerRegistry, clients ucp_aws.Clients, binder ExecutionBinder, opts ctrl.Options) error {
	var err error
	for _, operationType := range []string{records.OperationType, records.NativeOperationType} {
		for _, method := range []v1.OperationMethod{v1.OperationPut, v1.OperationDelete} {
			err = errors.Join(err, registry.Register(operationType, method, func(opts ctrl.Options) (ctrl.Controller, error) {
				return NewBoundAwaitController(opts, clients, binder, method)
			}, opts))
		}
	}
	return err
}

// heartbeatInterval is how often the worker saves the record while it polls AWS, so the operation does not look
// stale. Tests shorten it.
var heartbeatInterval = records.PollInterval

// maxSaveAttempts is how often the worker retries a save that loses a race with another write before it requeues.
const maxSaveAttempts = 3

// Run waits for the operation to finish and updates the record. When the record cannot be read or saved, it requeues
// the operation, so the worker runs it again later and the operation stays in progress until the record is saved.
func (c *AwaitController) Run(ctx context.Context, request *ctrl.Request) (ctrl.Result, error) {
	logger := ucplog.FromContextOrDiscard(ctx)

	id, err := resources.ParseResource(request.ResourceID)
	if err != nil {
		return ctrl.NewFailedResult(v1.ErrorDetails{Code: v1.CodeInvalid, Message: err.Error()}), nil
	}

	store := records.NewStore(c.DatabaseClient())
	rec, etag, err := store.Get(ctx, id)
	if err != nil {
		// Without the record, UCP cannot tell which AWS request to poll.
		return requeue(ctx, err), nil
	}
	if rec == nil {
		return c.noRecord(ctx, id, request)
	}

	// The operation ID is the Cloud Control request token. A redelivered operation that already finished reports the
	// result saved on the record. One the record no longer shows was replaced by a newer operation, and must not poll
	// or finish that one.
	if sameRequest(rec.Properties.LastRequestToken, request.OperationID) {
		return finishedResult(rec), nil
	}
	if !sameRequest(rec.Properties.RequestToken, request.OperationID) {
		return superseded(id), nil
	}

	if result, adopted := adoptLegacySendTime(ctx, store, rec, etag); !adopted {
		return result, nil
	}

	op := records.PendingOperation(rec)
	if c.method == v1.OperationDelete {
		op = records.OperationDelete
	}

	starting := rec.Properties.Handler == records.HandlerNative && rec.Properties.StartState != ""
	if !starting {
		var result ctrl.Result
		var bound bool
		if ctx, result, bound = c.bind(ctx, id, rec, op); !bound {
			return result, nil
		}
	}

	// Save the record while waiting, so a request does not take the operation for a stale one.
	if err := store.Touch(ctx, id); err != nil {
		logger.Error(err, "Failed to save the record of a running AWS operation", "alias", id.Name())
	}
	stop := heartbeat(ctx, store, id, heartbeatInterval)
	if starting {
		var result ctrl.Result
		rec, result, err = c.sendStart(ctx, store, id, request, op)
		if rec == nil {
			stop()
			return result, err
		}
		var bound bool
		if ctx, result, bound = c.bind(ctx, id, rec, op); !bound {
			stop()
			return result, nil
		}
	}
	if rec.Properties.Handler == records.HandlerNative {
		logger.Info("Waiting for the native AWS handler", "alias", id.Name(), "awsIdentifier", rec.Properties.AWSIdentifier, "operation", op)
		progress, err := c.waitNative(ctx, id, rec, op)
		stop()
		return finishNative(ctx, store, id, request, op, progress, err, func() { c.cleanup(ctx, id, rec) })
	}
	logger.Info("Waiting for AWS Cloud Control", "alias", id.Name(), "awsIdentifier", rec.Properties.AWSIdentifier, "operation", op)
	status, result, err := c.waitCloudControl(ctx, store, id, request, rec, op)
	stop()
	if result != nil {
		return *result, nil
	}

	var notFound *cctypes.RequestTokenNotFoundException
	if errors.As(err, &notFound) {
		// Cloud Control no longer knows the request, so UCP cannot tell how it ended. Forget it: the next deploy reads
		// the resource from AWS, or sends a first create again with the record's client token. AWS may have applied
		// it, so its values are kept as possibly applied, and a later deploy that leaves one out clears it.
		failure := v1.ErrorDetails{
			Code:    v1.CodeInternal,
			Message: fmt.Sprintf("AWS Cloud Control no longer has the request for the AWS resource %q. Deploy again.", id.Name()),
			Target:  request.ResourceID,
		}
		if saveErr := update(ctx, store, id, request.OperationID, func(rec *datamodel.AWSResource) bool {
			records.Settle(rec, native.OutcomeUnknown)
			records.Fail(rec, &failure)
			return false
		}); errors.Is(saveErr, errSuperseded) {
			return superseded(id), nil
		} else if saveErr != nil {
			return requeue(ctx, saveErr), nil
		}
		return ctrl.NewFailedResult(failure), nil
	}

	var failed *ucp_aws.RequestStatus
	if err != nil && !errors.As(err, &failed) {
		// Polling failed, or the worker canceled the context on timeout or shutdown. The record keeps its request
		// token, so the worker or the next request polls the same AWS request again.
		if ctx.Err() != nil {
			return ctrl.Result{}, err
		}
		return requeue(ctx, err), nil
	}

	if failed != nil {
		failure := failureOf(failed, request)
		if saveErr := update(ctx, store, id, request.OperationID, func(rec *datamodel.AWSResource) bool {
			// A failed create removes the record, so the next deploy starts over, unless it may have made the resource
			// (see mayHaveMade, resentCreate, and unconfirmedCreate): then the record keeps its identifier, and the
			// next deploy reads it, or, when UCP has none, the next deploy fails until the alias is deleted. A
			// failed create or update may have applied part of its values before it failed, as for a native operation
			// whose outcome is unknown, so they are kept as possibly applied.
			if op == records.OperationCreate {
				switch {
				case mayHaveMade(rec, failed):
					rec.Properties.AWSIdentifier = failed.Identifier
				case resentCreate(rec, request.OperationID):
					// A call the worker sent again may have made the resource under the template's identifier.
				case unconfirmedCreate(rec, failed):
					// AWS may have made a resource it didn't report, which UCP can't find, so the record stays and the
					// next deploy fails until the alias is deleted (see datamodel.AWSUnconfirmedCreate).
					rec.Properties.UnconfirmedCreate = &datamodel.AWSUnconfirmedCreate{RequestToken: pollToken(rec), Code: failed.Code}
					records.FinishCreate(rec)
					records.Fail(rec, &failure)
					return false
				default:
					return true
				}
				records.Settle(rec, native.OutcomeUnknown)
				records.FinishCreate(rec)
				records.Fail(rec, &failure)
				return false
			}
			records.Settle(rec, native.OutcomeUnknown)
			records.Fail(rec, &failure)
			return false
		}); errors.Is(saveErr, errSuperseded) {
			return superseded(id), nil
		} else if saveErr != nil {
			return requeue(ctx, saveErr), nil
		}
		return ctrl.NewFailedResult(failure), nil
	}

	err = update(ctx, store, id, request.OperationID, func(rec *datamodel.AWSResource) bool {
		if op == records.OperationDelete {
			return true
		}
		if status.Identifier != "" {
			rec.Properties.AWSIdentifier = status.Identifier
		}
		records.ApplyPending(rec)
		return false
	})
	if errors.Is(err, errSuperseded) {
		return superseded(id), nil
	} else if err != nil {
		return requeue(ctx, fmt.Errorf("AWS finished the %s of %q, but UCP failed to save the result: %w", strings.ToLower(op), id.Name(), err)), nil
	}
	return ctrl.Result{}, nil
}

// OwnsResource reports whether the record resource still shows the operation request by its request token. The
// worker calls it before it writes a provisioning state on the record, so an operation that a newer one replaced, or
// one that already settled the record, leaves the record alone. That includes a newer request that reserved the
// record and is still calling AWS, which clears the request token.
func (c *AwaitController) OwnsResource(resource *database.Object, request *ctrl.Request) (bool, error) {
	rec := &datamodel.AWSResource{}
	if err := resource.As(rec); err != nil {
		return false, err
	}
	return sameRequest(rec.Properties.RequestToken, request.OperationID), nil
}

// noRecord finishes an operation whose record is gone. A finished delete and a failed create remove the record, so
// UCP stopped, or failed to save the operation's result, after it removed the record. The operation ID is the Cloud
// Control request token, so the result is read from Cloud Control again. A delete whose first request failed for a
// temporary reason finished with a call the worker sent again (see waitCloudControl). Cloud Control has no request for a native
// operation, so UCP never asks it about one: a native delete is done, and any other native operation was replaced by a
// new request, so it ends canceled.
func (c *AwaitController) noRecord(ctx context.Context, id resources.ID, request *ctrl.Request) (ctrl.Result, error) {
	ucplog.FromContextOrDiscard(ctx).Info("Reading the result of an AWS operation whose record is gone", "alias", id.Name(), "requestToken", request.OperationID.String())
	if isNative(request) {
		// UCP removes the record of a native operation only when the operation finished as a delete, or when a new
		// request replaced a create that sent nothing to AWS.
		if c.method == v1.OperationDelete {
			return ctrl.Result{}, nil
		}
		return superseded(id), nil
	}
	_, err := ucp_aws.WaitForRequest(ctx, c.clients.CloudControl, id.FindScope(resources_aws.ScopeRegions), request.OperationID.String())

	var notFound *cctypes.RequestTokenNotFoundException
	if errors.As(err, &notFound) {
		return c.unknownRequest(id, request, "UCP has no record of the AWS resource %q, and AWS Cloud Control no longer has the request. Deploy again."), nil
	}

	var failed *ucp_aws.RequestStatus
	if errors.As(err, &failed) {
		if c.method == v1.OperationDelete && failed.IsTemporary() {
			// Only a delete that finished removes its record, so the worker sent the delete again and it succeeded.
			return ctrl.Result{}, nil
		}
		return ctrl.NewFailedResult(failureOf(failed, request)), nil
	} else if err != nil {
		if ctx.Err() != nil {
			return ctrl.Result{}, err
		}
		return requeue(ctx, err), nil
	}
	return ctrl.Result{}, nil
}

// bind binds ctx to the execution record work of the request that queued the operation, when the record saved it for
// this operation. Legacy unbound operations remain unbound. A deferred first send also requires the saved action
// and pending operation to match the actual call. A denial fails without calling AWS; an unavailable check requeues.
func (c *AwaitController) bind(ctx context.Context, id resources.ID, rec *datamodel.AWSResource, op string) (context.Context, ctrl.Result, bool) {
	saved := rec.Properties.Execution
	starting := rec.Properties.StartState != ""
	if saved == nil || (!starting && (c.binder == nil || saved.RequestToken != rec.Properties.RequestToken)) {
		return ctx, ctrl.Result{}, true
	}
	work := execution.AWSPlaneWork{RecordID: saved.RecordID, ResourceID: strings.ToLower(id.String()), Action: saved.Action}
	verb := execution.AWSPlaneWrite
	if op == records.OperationDelete {
		verb = execution.AWSPlaneDelete
	}
	var bound context.Context
	var err error
	if starting && (records.PendingOperation(rec) != op || saved.RecordID == "" || saved.RequestToken != rec.Properties.RequestToken || saved.Action != execution.AWSPlaneAction(id, verb)) {
		err = &authz.DeniedError{Code: v1.CodeGrantScopeExceeded, Action: work.Action, Target: work.ResourceID}
	} else {
		bound, err = c.bindWork(ctx, work)
	}
	if err == nil {
		return bound, ctrl.Result{}, true
	}
	details, retry := execution.AWSPlaneFailure(ctx, err, work)
	if retry {
		return ctx, requeue(ctx, err), false
	}
	ucplog.FromContextOrDiscard(ctx).Info("The execution record no longer approves the AWS operation", "alias", id.Name(), "record", work.RecordID, "action", work.Action, "code", details.Code)
	return ctx, ctrl.NewFailedResult(details), false
}

// bindWork binds ctx to work, or fails as unavailable without a binder.
func (c *AwaitController) bindWork(ctx context.Context, work execution.AWSPlaneWork) (context.Context, error) {
	if c.binder == nil {
		return ctx, execution.ErrAdapterUnavailable
	}
	return c.binder.BindAWSPlaneWork(ctx, work)
}

// unknownRequest returns the result of an operation whose record is gone and whose request UCP can't read: a delete
// is done, and a create or update fails with message, which names the alias.
func (c *AwaitController) unknownRequest(id resources.ID, request *ctrl.Request, message string) ctrl.Result {
	if c.method == v1.OperationDelete {
		return ctrl.Result{}
	}
	return ctrl.NewFailedResult(v1.ErrorDetails{
		Code:    v1.CodeInternal,
		Message: fmt.Sprintf(message, id.Name()),
		Target:  request.ResourceID,
	})
}

// isNative reports whether a native handler serves the operation. The frontend queues those operations under
// records.NativeOperationType, so this holds after the record is gone, whichever handler the region now uses.
func isNative(request *ctrl.Request) bool {
	operationType, ok := v1.ParseOperationType(request.OperationType)
	return ok && operationType.Type == records.NativeOperationType
}

// failureOf returns the error details of an operation that failed: throttled when AWS limited the rate of calls,
// which isn't the request's fault, invalid when the request caused the failure, and internal only when AWS itself
// failed.
func failureOf(failed interface {
	error
	IsClientError() bool
	IsThrottled() bool
}, request *ctrl.Request) v1.ErrorDetails {
	code := v1.CodeInternal
	switch {
	case failed.IsThrottled():
		code = v1.CodeThrottled
	case failed.IsClientError():
		code = v1.CodeInvalid
	}
	return v1.ErrorDetails{Code: code, Message: failed.Error(), Target: request.ResourceID}
}

// errSuperseded means the record shows a different operation than the one being finished.
var errSuperseded = errors.New("a newer operation replaced this one")

// sameRequest reports whether a Cloud Control request token is the operation ID.
func sameRequest(token string, operationID uuid.UUID) bool {
	parsed, err := uuid.Parse(token)
	return err == nil && parsed == operationID
}

// finishedResult returns the result saved on the record for an operation that already finished.
func finishedResult(rec *datamodel.AWSResource) ctrl.Result {
	if failure := rec.Properties.LastRequestError; failure != nil {
		return ctrl.NewFailedResult(*failure)
	}
	return ctrl.Result{}
}

// superseded returns the result of an operation that a newer operation on the record replaced, so this one is no
// longer tracked. The record no longer shows the operation, so the worker leaves its state alone (see OwnsResource).
func superseded(id resources.ID) ctrl.Result {
	return ctrl.NewCanceledResult(fmt.Sprintf("A newer operation on the AWS resource %q replaced this one.", id.Name()))
}

// update reads the record, applies change, and saves it. When change returns true, it removes the record instead. It
// returns errSuperseded, and changes nothing, when the record no longer shows the operation operationID, and nil when
// the record is gone. A save or delete that loses a race with another write, such as the heartbeat, is tried again.
func update(ctx context.Context, store *records.Store, id resources.ID, operationID uuid.UUID, change func(rec *datamodel.AWSResource) bool) error {
	_, err := updateFound(ctx, store, id, operationID, func(rec *datamodel.AWSResource) (bool, error) { return change(rec), nil })
	return err
}

// updateFound is update, and also returns the record it saved, or nil when the record was gone. When change returns
// an error, it saves nothing, and returns the record it read with that error.
func updateFound(ctx context.Context, store *records.Store, id resources.ID, operationID uuid.UUID, change func(rec *datamodel.AWSResource) (bool, error)) (*datamodel.AWSResource, error) {
	for range maxSaveAttempts {
		rec, etag, err := store.Get(ctx, id)
		if err != nil {
			return nil, err
		} else if rec == nil {
			return nil, nil
		}
		if !sameRequest(rec.Properties.RequestToken, operationID) {
			return nil, errSuperseded
		}
		drop, err := change(rec)
		switch {
		case err != nil:
			return rec, err
		case drop:
			err = store.DeleteIfUnchanged(ctx, id, etag)
		default:
			_, err = store.Save(ctx, rec, etag)
		}
		if errors.Is(err, &database.ErrConcurrency{}) {
			continue
		}
		return rec, err
	}
	return nil, errors.New("the record kept changing")
}

// heartbeat saves the record every interval until the returned function is called.
func heartbeat(ctx context.Context, store *records.Store, id resources.ID, interval time.Duration) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := store.Touch(ctx, id); err != nil && ctx.Err() == nil {
					ucplog.FromContextOrDiscard(ctx).Error(err, "Failed to save the record of a running AWS operation", "alias", id.Name())
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// adoptLegacySendTime gives a record an older UCP saved with an interrupted native create its send time
// (records.AdoptLegacySendTime), and saves it with etag, the ETag the worker read rec with, before the worker writes
// anything else. The heartbeat and the operation's result save copies of the record they read again, and a finished
// create clears the client token a later request would take the time from, so the time must be stored before them, or
// it is lost. A save that loses a race, or fails, requeues the operation, which reads the record again. It reports false,
// with the result to return, when the operation stops here.
func adoptLegacySendTime(ctx context.Context, store *records.Store, rec *datamodel.AWSResource, etag string) (ctrl.Result, bool) {
	if rec.Properties.CreateSentAt != nil {
		return ctrl.Result{}, true
	}
	if records.AdoptLegacySendTime(rec); rec.Properties.CreateSentAt == nil {
		return ctrl.Result{}, true
	}
	if _, err := store.Save(ctx, rec, etag); err != nil {
		return requeue(ctx, fmt.Errorf("failed to save the send time of the AWS resource %q: %w", rec.Name, err)), false
	}
	return ctrl.Result{}, true
}

// requeue returns a result that keeps the operation in progress and has the worker run it again later.
func requeue(ctx context.Context, err error) ctrl.Result {
	ucplog.FromContextOrDiscard(ctx).Error(err, "Retrying the AWS operation later")
	result := ctrl.Result{Requeue: true}
	result.SetProvisioningState(v1.ProvisioningStateUpdating)
	return result
}
