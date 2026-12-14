// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package worker

import (
	"context"
	"errors"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	manager "github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/queue"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"net/http"
	"sync"
	"testing"
	"time"
	"uuid"

	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/stretchr/testify/require"
)

type runtimeBoundClient struct {
	failedBoundClient
	events chan string
	claim  *dataaccess.ClaimResult
}

func (c runtimeBoundClient) Claim(context.Context, dataaccess.ClaimRequest) (*dataaccess.ClaimResult, error) {
	c.events <- "claim"
	return c.claim, nil
}
func (c runtimeBoundClient) SetState(context.Context, dataaccess.State) error {
	c.events <- "state"
	return nil
}
func (c runtimeBoundClient) UpdateStatus(context.Context, dataaccess.Status) error {
	c.events <- "status"
	return nil
}
func (c runtimeBoundClient) Complete(context.Context, dataaccess.Complete) error {
	c.events <- "complete"
	return nil
}

type runtimeBoundQueue struct {
	queue.Client
	message *queue.Message
	once    sync.Once
	events  chan string
}

func (q *runtimeBoundQueue) Dequeue(ctx context.Context, _ queue.QueueClientConfig) (*queue.Message, error) {
	var result *queue.Message
	q.once.Do(func() { result = q.message })
	if result != nil {
		return result, nil
	}
	<-ctx.Done()
	return nil, queue.ErrMessageNotFound
}
func (q *runtimeBoundQueue) FinishMessage(context.Context, *queue.Message) error {
	q.events <- "finish"
	return nil
}

type runtimeBoundController struct{ events chan string }

func (c runtimeBoundController) DatabaseClient() database.Client { return nil }
func (c runtimeBoundController) Run(ctx context.Context, _ *ctrl.Request) (ctrl.Result, error) {
	if _, ok := dataaccess.OperationFromContext(ctx); !ok {
		return ctrl.Result{}, errors.New("missing worker attempt")
	}
	c.events <- "run"
	return ctrl.Result{}, nil
}

type rejectingLegacyStatus struct {
	manager.StatusManager
	events chan string
}

func (s rejectingLegacyStatus) Get(context.Context, resources.ID, uuid.UUID) (*manager.Status, error) {
	s.events <- "legacy"
	return nil, errors.New("legacy forbidden")
}

func TestBoundWorkerProcessesFreshClaimWithoutLegacyDedup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	events := make(chan string, 12)
	operationID := uuid.New()
	target := "/planes/radius/local/resourceGroups/test/providers/Applications.Core/containers/test"
	work := execution.RoutedWork{ResourceID: target, Input: execution.Input{Method: "PUT", APIVersion: "2023-10-01-preview"}}
	request := &ctrl.Request{OperationID: operationID, ResourceID: target, OperationType: "APPLICATIONS.CORE/CONTAINERS|PUT", APIVersion: work.Input.APIVersion,
		Execution: &dataaccess.ClaimRequest{Envelope: execution.Envelope{RecordID: "record", OperationID: "op"}, Work: work}}
	message := queue.NewMessage(request)
	message.NextVisibleAt = time.Now().Add(time.Hour)
	q := &runtimeBoundQueue{message: message, events: events}
	client := runtimeBoundClient{events: events, claim: &dataaccess.ClaimResult{Outcome: "acquired", AsyncOperationID: operationID.String(), Attempt: execution.Attempt{ID: "attempt", Generation: 2}}}
	registry := NewControllerRegistry()
	registry.ctrlMap[request.OperationType] = runtimeBoundController{events: events}
	w := New(Options{DataAccess: client}, rejectingLegacyStatus{events: events}, q, registry)
	done := make(chan error, 1)
	go func() { done <- w.Start(ctx) }()
	for _, want := range []string{"claim", "state", "status", "run", "state", "status", "complete", "finish"} {
		select {
		case got := <-events:
			require.Equal(t, want, got)
		case <-ctx.Done():
			t.Fatalf("worker stopped before %s", want)
		}
	}
	cancel()
	require.NoError(t, <-done)
}

type sequenceBoundClient struct {
	failedBoundClient
	calls        *[]string
	failComplete bool
}

func (c sequenceBoundClient) SetState(context.Context, dataaccess.State) error {
	*c.calls = append(*c.calls, "state")
	return nil
}
func (c sequenceBoundClient) UpdateStatus(context.Context, dataaccess.Status) error {
	*c.calls = append(*c.calls, "status")
	return nil
}
func (c sequenceBoundClient) Complete(context.Context, dataaccess.Complete) error {
	*c.calls = append(*c.calls, "complete")
	if c.failComplete {
		return errors.New("completion unavailable")
	}
	return nil
}
func (c sequenceBoundClient) Release(context.Context, dataaccess.Operation) error {
	*c.calls = append(*c.calls, "release")
	return nil
}

type sequenceQueue struct {
	queue.Client
	calls *[]string
}

func (q sequenceQueue) FinishMessage(context.Context, *queue.Message) error {
	*q.calls = append(*q.calls, "finish")
	return nil
}

func TestBoundWorkerCompletesBeforeFinishingAndNeverDeletesOnFailure(t *testing.T) {
	for _, failed := range []bool{false, true} {
		var calls []string
		w := &AsyncRequestProcessWorker{options: Options{DataAccess: sequenceBoundClient{calls: &calls, failComplete: failed}}, requestQueue: sequenceQueue{calls: &calls}}
		ctx := dataaccess.WithOperation(t.Context(), dataaccess.Operation{Envelope: execution.Envelope{RecordID: "record", OperationID: "op"}, Attempt: execution.Attempt{ID: "attempt", Generation: 2}})
		err := w.completeBound(ctx, &queue.Message{}, ctrl.Result{})
		if failed {
			require.Error(t, err)
			require.Equal(t, []string{"state", "status", "complete"}, calls)
		} else {
			require.NoError(t, err)
			require.Equal(t, []string{"state", "status", "complete", "finish"}, calls)
		}
		calls = nil
		result := ctrl.NewFailedResult(v1.ErrorDetails{Code: v1.CodeInternal})
		result.Requeue = true
		require.NoError(t, w.completeBound(ctx, &queue.Message{}, result))
		require.Equal(t, []string{"release"}, calls)
	}
}

func TestBoundWorkerWithoutClientCannotEnterLegacyPath(t *testing.T) {
	w := &AsyncRequestProcessWorker{}
	_, completed, err := w.claimBound(t.Context(), &ctrl.Request{Execution: &dataaccess.ClaimRequest{}})
	require.ErrorContains(t, err, "data-access")
	require.False(t, completed)
	require.Error(t, w.updateResourceAndOperationStatus(t.Context(), nil, &ctrl.Request{Execution: &dataaccess.ClaimRequest{}}, "Updating", nil, nil))
}

type failedBoundClient struct{}

func (failedBoundClient) Claim(context.Context, dataaccess.ClaimRequest) (*dataaccess.ClaimResult, error) {
	return nil, errors.New("claim unavailable")
}
func (failedBoundClient) Extend(context.Context, dataaccess.Operation) error {
	return errors.New("unexpected extend")
}
func (failedBoundClient) Complete(context.Context, dataaccess.Complete) error {
	return errors.New("unexpected complete")
}
func (failedBoundClient) Release(context.Context, dataaccess.Operation) error {
	return errors.New("unexpected release")
}
func (failedBoundClient) SetState(context.Context, dataaccess.State) error {
	return errors.New("unexpected state")
}
func (failedBoundClient) UpdateStatus(context.Context, dataaccess.Status) error {
	return errors.New("unexpected status")
}

func TestBoundWorkerClaimFailureCannotRunOrUpdate(t *testing.T) {
	w := &AsyncRequestProcessWorker{options: Options{DataAccess: failedBoundClient{}}}
	_, completed, err := w.claimBound(t.Context(), &ctrl.Request{Execution: &dataaccess.ClaimRequest{}})
	require.ErrorContains(t, err, "claim unavailable")
	require.False(t, completed)
	_, _, err = w.claimBound(t.Context(), &ctrl.Request{})
	require.ErrorContains(t, err, "bound operation")
	require.Error(t, w.updateResourceAndOperationStatus(t.Context(), nil, &ctrl.Request{}, "Updating", nil, nil))
}

type rejectedClaimClient struct {
	failedBoundClient
	events chan string
	err    error
}

func (c rejectedClaimClient) Claim(context.Context, dataaccess.ClaimRequest) (*dataaccess.ClaimResult, error) {
	c.events <- "claim"
	return nil, c.err
}

func TestBoundWorkerClaimFailureDisposition(t *testing.T) {
	remote := func(status int, code string) error {
		return &dataaccess.RemoteError{Status: status, Details: v1.ErrorDetails{Code: code}}
	}
	for _, tc := range []struct {
		name    string
		err     error
		dequeue int
		finish  bool
	}{
		{name: "queue wait exceeded", err: remote(http.StatusForbidden, v1.CodeQueueWaitLimitExceeded), dequeue: 1, finish: true},
		// UCP reports an unsettled queue-wait expiry as Internal, so it is redelivered.
		{name: "queue wait settlement failed", err: remote(http.StatusInternalServerError, v1.CodeInternal), dequeue: 1},
		{name: "record not active", err: remote(http.StatusForbidden, v1.CodeExecutionRecordNotActive), dequeue: 1, finish: true},
		{name: "cancelled", err: remote(http.StatusConflict, v1.CodeOperationCanceled), dequeue: 1, finish: true},
		{name: "transient", err: remote(http.StatusInternalServerError, v1.CodeInternal), dequeue: 1},
		{name: "transport", err: errors.New("connection reset"), dequeue: 3},
		{name: "transient past retry limit", err: remote(http.StatusInternalServerError, v1.CodeInternal), dequeue: 4, finish: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			events := make(chan string, 4)
			target := "/planes/radius/local/resourceGroups/test/providers/Applications.Core/containers/test"
			work := execution.RoutedWork{ResourceID: target, Input: execution.Input{Method: "PUT", APIVersion: "2023-10-01-preview"}}
			request := &ctrl.Request{OperationID: uuid.New(), ResourceID: target, OperationType: "APPLICATIONS.CORE/CONTAINERS|PUT", APIVersion: work.Input.APIVersion,
				Execution: &dataaccess.ClaimRequest{Envelope: execution.Envelope{RecordID: "record", OperationID: "op"}, Work: work}}
			message := queue.NewMessage(request)
			message.DequeueCount = tc.dequeue
			message.NextVisibleAt = time.Now().Add(time.Hour)
			registry := NewControllerRegistry()
			registry.ctrlMap[request.OperationType] = runtimeBoundController{events: events}
			w := New(Options{DataAccess: rejectedClaimClient{events: events, err: tc.err}}, rejectingLegacyStatus{events: events}, &runtimeBoundQueue{message: message, events: events}, registry)
			done := make(chan error, 1)
			go func() { done <- w.Start(ctx) }()
			require.Equal(t, "claim", <-events)
			select {
			case got := <-events:
				require.True(t, tc.finish, "unexpected %s for a retryable claim failure", got)
				require.Equal(t, "finish", got)
			case <-time.After(200 * time.Millisecond):
				require.False(t, tc.finish, "message was not finished")
			}
			cancel()
			require.NoError(t, <-done)
			require.Empty(t, events, "an unclaimed message must never run or update state")
		})
	}
}
