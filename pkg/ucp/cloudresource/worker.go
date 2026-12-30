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

package cloudresource

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"uuid"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/worker"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

var (
	_ ctrl.Controller       = (*Worker)(nil)
	_ ctrl.OwnershipChecker = (*Worker)(nil)
)

// PollInterval is how often the worker calls Progress. Tests shorten it.
var PollInterval = 5 * time.Second

// maxProgressErrors is how many Progress calls in a row may fail before the worker requeues the operation.
const maxProgressErrors = 5

// UnreachableWait is how long the worker waits before it polls again a handler that wasn't reachable.
var UnreachableWait = time.Second

// maxSaveAttempts is how often the worker retries a save that loses a race with another write before it requeues.
const maxSaveAttempts = 3

// Worker finishes the operations a plane's Engine starts: it polls the handler's Progress with the operation token
// saved on the record, and then updates the record. Everything it needs is on the record, so when UCP restarts, the
// queued operation is delivered again and the worker polls the same cloud operation.
type Worker struct {
	ctrl.BaseController
	planes PlaneLookup
	method v1.OperationMethod
}

// PlaneLookup returns the plane of a plane type, such as gcp, or nil.
type PlaneLookup func(ctx context.Context, planeType string) *Plane

// NewWorker creates a Worker for PUT or DELETE operations of the planes lookup finds.
func NewWorker(opts ctrl.Options, planes PlaneLookup, method v1.OperationMethod) *Worker {
	return &Worker{BaseController: ctrl.NewBaseAsyncController(opts), planes: planes, method: method}
}

// RegisterWorker registers a Worker for PUT and DELETE under OperationType.
func RegisterWorker(registry *worker.ControllerRegistry, planes PlaneLookup, opts ctrl.Options) error {
	var err error
	for _, method := range []v1.OperationMethod{v1.OperationPut, v1.OperationDelete} {
		err = errors.Join(err, registry.Register(OperationType, method, func(opts ctrl.Options) (ctrl.Controller, error) {
			return NewWorker(opts, planes, method), nil
		}, opts))
	}
	return err
}

// OwnsResource reports whether the record still shows the operation. The async framework calls it before it writes
// a provisioning state on the record, so an operation that a newer one replaced, or one that already settled the
// record, leaves the record alone.
func (w *Worker) OwnsResource(resource *database.Object, request *ctrl.Request) (bool, error) {
	rec := &Record{}
	if err := resource.As(rec); err != nil {
		return false, err
	}
	return rec.Properties.OperationID == request.OperationID.String(), nil
}

// Run waits for the operation to finish and updates the record. When the record can't be read or saved, or Progress
// keeps failing, it requeues the operation. When UCP stops, it returns with the record unchanged, and the operation
// is delivered again.
func (w *Worker) Run(ctx context.Context, request *ctrl.Request) (ctrl.Result, error) {
	logger := ucplog.FromContextOrDiscard(ctx)
	id, err := resources.ParseResource(request.ResourceID)
	if err != nil {
		return ctrl.NewFailedResult(v1.ErrorDetails{Code: v1.CodeInvalid, Message: err.Error()}), nil
	}
	store := NewStore(w.DatabaseClient())
	rec, _, err := store.Get(ctx, id)
	if err != nil {
		return requeue(ctx, err), nil
	}
	if rec == nil {
		// A finished delete removes the record, and so does a create the cloud rejected. Either way, a newer request
		// owns the alias now, or there's nothing left to do.
		if w.method == v1.OperationDelete {
			return ctrl.Result{}, nil
		}
		return superseded(id), nil
	}
	if rec.Properties.LastOperationID == request.OperationID.String() {
		return finishedResult(rec), nil
	}
	if rec.Properties.OperationID != request.OperationID.String() {
		return superseded(id), nil
	}
	segments := id.ScopeSegments()
	var plane *Plane
	if len(segments) > 0 {
		plane = w.planes(ctx, segments[0].Type)
	}
	if plane == nil {
		// The cloud isn't installed now, so the operation waits for it to be installed again.
		return requeue(ctx, fmt.Errorf("no installed cloud serves %s", id.String())), nil
	}
	typ, err := plane.Registry.Lookup(ctx, id.Type())
	if err != nil {
		return requeue(ctx, err), nil
	}
	if typ == nil {
		return ctrl.NewFailedResult(v1.ErrorDetails{Code: v1.CodeInvalid, Message: fmt.Sprintf("UCP doesn't support the %s resource type %s.", plane.DisplayName, id.Type())}), nil
	}
	scope, err := ScopeOf(id, plane.Type, plane.ScopeSegments)
	if err != nil {
		return ctrl.NewFailedResult(v1.ErrorDetails{Code: v1.CodeInvalid, Message: err.Error()}), nil
	}

	op := rec.Properties.PendingOperation
	since := Now()
	if rec.Properties.OperationStartedAt != nil {
		since = *rec.Properties.OperationStartedAt
	}
	if err := store.Touch(ctx, id); err != nil {
		logger.Error(err, "Failed to save the record of a running operation", "alias", id.Name())
	}
	stop := heartbeat(ctx, store, id)
	logger.Info("Waiting for the cloud operation", "alias", id.Name(), "identifier", rec.Properties.Identifier, "operation", op)
	requestKey := rec.Properties.UpdateToken
	if op == OperationCreate {
		requestKey = rec.Properties.ClientToken
	}
	saveStep := func(step string) error {
		return update(ctx, store, id, request.OperationID, func(rec *Record) bool {
			rec.Properties.OperationToken = step
			rec.Properties.SteppedOn = true
			return false
		})
	}
	progress, err := wait(ctx, typ.Handler, ProgressRequest{
		Scope:      scope,
		Identifier: rec.Properties.Identifier,
		Operation:  op,
		Token:      rec.Properties.OperationToken,
		RequestKey: requestKey,
		Since:      since,
	}, saveStep)
	stop()
	var credential *CredentialError
	if errors.As(err, &credential) && ctx.Err() == nil {
		// Only a person can fix the credential or its permissions, so the deploy fails now and says how, instead of
		// waiting in silence.
		// The record keeps the cloud's operation and this operation's ID, so the next request resumes polling it.
		failure := v1.ErrorDetails{Code: v1.CodeInvalid, Target: request.ResourceID, Message: fmt.Sprintf(
			"%s refused Radius's credential while finishing the %s of %q: %v. Register a new credential with rad credential register cloud %s, or grant it the permission, then deploy again: Radius resumes the same operation.",
			plane.DisplayName, strings.ToLower(string(op)), id.Name(), err, plane.Type)}
		err = update(ctx, store, id, request.OperationID, func(rec *Record) bool {
			rec.Properties.LastError = &failure
			rec.SetProvisioningState(v1.ProvisioningStateFailed)
			return false
		})
		if errors.Is(err, errSuperseded) {
			return superseded(id), nil
		} else if err != nil {
			return requeue(ctx, err), nil
		}
		return ctrl.NewFailedResult(failure), nil
	}
	if err != nil {
		if ctx.Err() != nil {
			// UCP is stopping, or the operation timed out. The record keeps the operation, so it is polled again.
			return ctrl.Result{}, err
		}
		return requeue(ctx, err), nil
	}

	var failure *v1.ErrorDetails
	if progress.Failure != nil {
		code := v1.CodeInternal
		if progress.Failure.ClientError {
			code = v1.CodeInvalid
		} else if progress.Failure.Conflict {
			code = v1.CodeConflict
		}
		failure = &v1.ErrorDetails{Code: code, Message: progress.Failure.Message, Target: request.ResourceID}
	}
	err = update(ctx, store, id, request.OperationID, func(rec *Record) bool {
		rec.Properties.LastOperationID = request.OperationID.String()
		if progress.Identifier != "" && op != OperationDelete {
			// Kept even when the operation failed, because the cloud may have made the resource.
			rec.Properties.Identifier = progress.Identifier
		}
		if failure == nil && op == OperationCreate && rec.Properties.Identifier == "" {
			// Without it, the next deploy would make the resource again.
			progress.Failure = &Failure{Message: fmt.Sprintf("the cloud made the %s, but the reply doesn't say which one it is. This is a bug in the plugin", request.ResourceID)}
			failure = &v1.ErrorDetails{Code: v1.CodeInternal, Message: progress.Failure.Message, Target: request.ResourceID}
		}
		if failure == nil {
			if op == OperationDelete {
				return true
			}
			rec.applyPending()
			return false
		}
		if op == OperationCreate && rec.IsFirstCreate() && progress.Failure.Outcome == OutcomeRejected && !rec.Properties.SteppedOn {
			// The cloud made nothing, so the next deploy starts over. After a saved step the first call already made
			// the resource, so a rejected later step doesn't mean that, and the record stays.
			return true
		}
		if op == OperationCreate && progress.Failure.Outcome != OutcomeApplied {
			// The cloud may have made the resource. The record keeps a client token and the identifier, so the next
			// deploy looks for it first. The token is a new one: the operation is over, and a cloud that got the same
			// token again would answer with this failure and not try again.
			rec.Properties.ClientToken = uuid.New().String()
			rec.Properties.LastError = failure
			rec.clearOperation()
			rec.SetProvisioningState(v1.ProvisioningStateFailed)
			return false
		}
		rec.settle(progress.Failure.Outcome, failure)
		if op == OperationCreate {
			rec.Properties.ClientToken = ""
		}
		return false
	})
	if errors.Is(err, errSuperseded) {
		return superseded(id), nil
	} else if err != nil {
		return requeue(ctx, fmt.Errorf("the cloud finished the %s of %q, but UCP failed to save the result: %w", strings.ToLower(string(op)), id.Name(), err)), nil
	}
	if failure != nil {
		return ctrl.NewFailedResult(*failure), nil
	}
	logger.Info("The cloud operation finished", "alias", id.Name(), "operation", op)
	return ctrl.Result{}, nil
}

// wait calls Progress until the operation is done. A create the cloud doesn't show yet is still running within the
// handler's CreateVisibility, and ErrNotFound finishes a delete.
//
// A Progress that names a next step has it saved with saveStep before Progress is called with it.
func wait(ctx context.Context, handler Handler, request ProgressRequest, saveStep func(step string) error) (Progress, error) {
	options := handler.Options()
	errorsInARow := 0
	for {
		progress, err := handler.Progress(ctx, request)
		if err == nil && !progress.Done && progress.Next != "" && progress.Next != request.Token {
			if err := saveStep(progress.Next); err != nil {
				return Progress{}, fmt.Errorf("failed to save the next step of the operation: %w", err)
			}
			request.Token = progress.Next
			errorsInARow = 0
			continue
		}
		switch {
		case errors.Is(err, ErrNotFound) && request.Operation == OperationDelete:
			return Progress{Done: true}, nil
		case errors.Is(err, ErrNotFound) && request.Operation == OperationCreate && Now().Sub(request.Since) < options.CreateVisibility:
			// The cloud doesn't show the create yet.
		case errors.Is(err, ErrNotFound):
			return Progress{Done: true, Failure: &Failure{Message: fmt.Sprintf("The resource %q no longer exists.", request.Identifier), Outcome: OutcomeUnknown}}, nil
		case err != nil:
			var failure *Failure
			var unreachable *Unreachable
			if errors.As(err, &failure) {
				return Progress{Done: true, Failure: failure}, nil
			}
			var credential *CredentialError
			if errors.As(err, &credential) {
				return Progress{}, err
			}
			if ctx.Err() != nil {
				return Progress{}, ctx.Err()
			}
			if errors.As(err, &unreachable) {
				// The handler's backend, such as a plugin's pod, is restarting. Wait for it until the operation's
				// deadline, without counting it as the cloud failing.
				ucplog.FromContextOrDiscard(ctx).Info("Waiting for the cloud operation's handler to be reachable", "reason", err.Error())
				if err := sleep(ctx, max(PollInterval, UnreachableWait)); err != nil {
					return Progress{}, err
				}
				continue
			}
			errorsInARow++
			if errorsInARow >= maxProgressErrors {
				return Progress{}, err
			}
		case progress.Done:
			return progress, nil
		default:
			errorsInARow = 0
		}
		// Wait longer after each error, since a cloud that limits calls a minute refuses the next ones too.
		if err := sleep(ctx, PollInterval<<errorsInARow); err != nil {
			return Progress{}, err
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// heartbeat saves the record every HeartbeatInterval until stop is called, so the operation doesn't look stale.
func heartbeat(ctx context.Context, store *Store, id resources.ID) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(HeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := store.Touch(ctx, id); err != nil && ctx.Err() == nil {
					ucplog.FromContextOrDiscard(ctx).Error(err, "Failed to save the record of a running operation", "alias", id.Name())
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

var errSuperseded = errors.New("a newer operation replaced this one")

// update reads the record, applies change, and saves it. When change returns true, it removes the record instead. It
// returns errSuperseded, and changes nothing, when the record no longer shows the operation, and nil when the record
// is gone. A save that loses a race with another write, such as the heartbeat, is tried again.
func update(ctx context.Context, store *Store, id resources.ID, operationID uuid.UUID, change func(rec *Record) bool) error {
	for range maxSaveAttempts {
		rec, etag, err := store.Get(ctx, id)
		if err != nil {
			return err
		}
		if rec == nil {
			return nil
		}
		if rec.Properties.OperationID != operationID.String() {
			return errSuperseded
		}
		if change(rec) {
			err = store.DeleteIfUnchanged(ctx, id, etag)
		} else {
			_, err = store.Save(ctx, rec, etag)
		}
		if errors.Is(err, &database.ErrConcurrency{}) {
			continue
		}
		return err
	}
	return fmt.Errorf("the record of %s kept changing", id.String())
}

func finishedResult(rec *Record) ctrl.Result {
	if failure := rec.Properties.LastError; failure != nil {
		return ctrl.NewFailedResult(*failure)
	}
	return ctrl.Result{}
}

func superseded(id resources.ID) ctrl.Result {
	return ctrl.NewCanceledResult(fmt.Sprintf("A newer operation on the resource %q replaced this one.", id.Name()))
}

func requeue(ctx context.Context, err error) ctrl.Result {
	ucplog.FromContextOrDiscard(ctx).Error(err, "Retrying the cloud operation later")
	result := ctrl.Result{Requeue: true}
	result.SetProvisioningState(v1.ProvisioningStateUpdating)
	return result
}
