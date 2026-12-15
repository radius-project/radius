// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package worker

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/queue"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/stretchr/testify/require"
	"uuid"
)

type lockQueue struct {
	queue.Client
	extended chan struct{}
}

func (q *lockQueue) ExtendMessage(_ context.Context, message *queue.Message) error {
	message.NextVisibleAt = time.Now().Add(time.Hour)
	select {
	case q.extended <- struct{}{}:
	default:
	}
	return nil
}
func (q *lockQueue) FinishMessage(context.Context, *queue.Message) error { return nil }

type blockingController struct {
	run func(context.Context) (ctrl.Result, error)
}

func (c blockingController) DatabaseClient() database.Client { return nil }
func (c blockingController) Run(ctx context.Context, _ *ctrl.Request) (ctrl.Result, error) {
	return c.run(ctx)
}

func TestRunOperationExtendsQueueLockDespiteLeaseHeartbeats(t *testing.T) {
	q := &lockQueue{extended: make(chan struct{}, 1)}
	w := New(Options{MessageExtendMargin: time.Millisecond}, nil, q, NewControllerRegistry())
	// Heartbeats fire far more often than the queue-lock extension is due.
	w.leaseHeartbeat = 5 * time.Millisecond
	timeout := time.Hour
	message := queue.NewMessage(&ctrl.Request{OperationTimeout: &timeout})
	message.NextVisibleAt = time.Now().Add(100 * time.Millisecond)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.runOperation(ctx, message, blockingController{run: func(ctx context.Context) (ctrl.Result, error) {
			<-ctx.Done()
			return ctrl.Result{}, ctx.Err()
		}})
	}()
	select {
	case <-q.extended:
	case <-time.After(5 * time.Second):
		t.Fatal("queue message lock was never extended")
	}
	cancel()
	<-done
}

type serializedBoundClient struct {
	failedBoundClient
	mu                   sync.Mutex
	extending, completed bool
	overlap              bool
	extendsAfterComplete int
	extendStarted        chan struct{}
	releaseExtend        chan struct{}
}

func (c *serializedBoundClient) Extend(context.Context, dataaccess.Operation) error {
	c.mu.Lock()
	if c.completed {
		c.extendsAfterComplete++
	}
	c.extending = true
	c.mu.Unlock()
	select {
	case c.extendStarted <- struct{}{}:
	default:
	}
	<-c.releaseExtend
	c.mu.Lock()
	c.extending = false
	c.mu.Unlock()
	return nil
}
func (c *serializedBoundClient) record(complete bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.overlap = c.overlap || c.extending
	c.completed = c.completed || complete
}
func (c *serializedBoundClient) SetState(context.Context, dataaccess.State) error {
	c.record(false)
	return nil
}
func (c *serializedBoundClient) UpdateStatus(context.Context, dataaccess.Status) error {
	c.record(false)
	return nil
}
func (c *serializedBoundClient) Complete(context.Context, dataaccess.Complete) error {
	c.record(true)
	return nil
}

func TestRunOperationSerializesBoundCompletionWithLeaseRenewal(t *testing.T) {
	client := &serializedBoundClient{extendStarted: make(chan struct{}, 1), releaseExtend: make(chan struct{})}
	q := &lockQueue{extended: make(chan struct{}, 1)}
	w := New(Options{DataAccess: client}, nil, q, NewControllerRegistry())
	w.leaseHeartbeat = 5 * time.Millisecond
	timeout := time.Hour
	request := &ctrl.Request{OperationTimeout: &timeout, Execution: &dataaccess.ClaimRequest{}}
	message := queue.NewMessage(request)
	message.NextVisibleAt = time.Now().Add(time.Hour)
	ctx := dataaccess.WithOperation(t.Context(), dataaccess.Operation{Envelope: execution.Envelope{RecordID: "record", OperationID: "op"}, Attempt: execution.Attempt{ID: "attempt", Generation: 2}})
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.runOperation(ctx, message, blockingController{run: func(context.Context) (ctrl.Result, error) {
			// Finish while a renewal is in flight.
			<-client.extendStarted
			return ctrl.Result{}, nil
		}})
	}()
	time.Sleep(50 * time.Millisecond)
	close(client.releaseExtend)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("operation did not complete")
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	require.True(t, client.completed)
	require.False(t, client.overlap, "completion overlapped an in-flight lease renewal")
	require.Zero(t, client.extendsAfterComplete)
}

type heldClaimClient struct {
	failedBoundClient
	failures int
	status   int
	code     string
	claim    *dataaccess.ClaimResult
	calls    int
}

func (c *heldClaimClient) Claim(context.Context, dataaccess.ClaimRequest) (*dataaccess.ClaimResult, error) {
	c.calls++
	if c.calls <= c.failures {
		return nil, &dataaccess.RemoteError{Status: c.status, Details: v1.ErrorDetails{Code: c.code}}
	}
	return c.claim, nil
}

func TestBoundClaimRetriesOnlyTransientlyHeldLeases(t *testing.T) {
	operationID := uuid.New()
	target := "/planes/radius/local/resourceGroups/test/providers/Applications.Core/containers/test"
	work := execution.RoutedWork{ResourceID: target, Input: execution.Input{Method: "PUT", APIVersion: "2023-10-01-preview"}}
	request := &ctrl.Request{OperationID: operationID, ResourceID: target, OperationType: "APPLICATIONS.CORE/CONTAINERS|PUT", APIVersion: work.Input.APIVersion,
		Execution: &dataaccess.ClaimRequest{Envelope: execution.Envelope{RecordID: "record", OperationID: "op"}, Work: work}}
	acquired := &dataaccess.ClaimResult{Outcome: "acquired", AsyncOperationID: operationID.String(), Attempt: execution.Attempt{ID: "attempt", Generation: 2}}
	for _, tt := range []struct {
		name      string
		failures  int
		status    int
		code      string
		wantCalls int
		wantErr   bool
	}{
		{name: "frontend handoff", failures: 2, status: http.StatusConflict, code: v1.CodeOperationNotAssigned, wantCalls: 3},
		{name: "lost concurrent operation write", failures: 1, status: http.StatusConflict, code: v1.CodeConflict, wantCalls: 2},
		{name: "still held", failures: 10, status: http.StatusConflict, code: v1.CodeOperationNotAssigned, wantCalls: 4, wantErr: true},
		{name: "not assigned", failures: 1, status: http.StatusForbidden, code: v1.CodeOperationNotAssigned, wantCalls: 1, wantErr: true},
		{name: "input mismatch", failures: 1, status: http.StatusConflict, code: v1.CodeInvalidRequestContent, wantCalls: 1, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := &heldClaimClient{failures: tt.failures, status: tt.status, code: tt.code, claim: acquired}
			w := &AsyncRequestProcessWorker{options: Options{DataAccess: client}, claimRetryDelays: []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}}
			ctx, completed, err := w.claimBound(t.Context(), request)
			require.Equal(t, tt.wantCalls, client.calls)
			require.False(t, completed)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			_, ok := dataaccess.OperationFromContext(ctx)
			require.True(t, ok)
		})
	}
}
