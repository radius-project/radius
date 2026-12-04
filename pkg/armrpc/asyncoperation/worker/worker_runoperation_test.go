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
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"uuid"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	manager "github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/components/database"
	inmemorystore "github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/components/queue"
	"github.com/radius-project/radius/pkg/components/queue/inmemory"
	"github.com/radius-project/radius/pkg/corerp/backend/deployment"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

const (
	// defaultTestDequeueInterval is the default duration for the dequeue interval for inmemory test queue
	defaultTestDequeueInterval = time.Duration(5) * time.Millisecond
)

var (
	testResourceType    = "Applications.Core/environments"
	testOperationStatus = &manager.Status{
		ID:               uuid.New().String(),
		Name:             "operation-status",
		Status:           v1.ProvisioningStateUpdating,
		StartTime:        time.Now().UTC(),
		LinkedResourceID: uuid.New().String(),
		Location:         "test-location",
		HomeTenantID:     "test-home-tenant-id",
		ClientObjectID:   "test-client-object-id",
	}
	defaultTestLockTime = defaultMinMessageLockDuration * 2
)

type testAsyncController struct {
	ctrl.BaseController
	fn func(ctx context.Context) (ctrl.Result, error)
}

func (c *testAsyncController) Run(ctx context.Context, request *ctrl.Request) (ctrl.Result, error) {
	if c.fn != nil {
		return c.fn(ctx)
	}
	return ctrl.Result{}, nil
}

type testContext struct {
	ctx    context.Context
	mockSC *database.MockClient
	mockSM *manager.MockStatusManager

	testQueue *inmemory.Client
	internalQ *inmemory.InmemQueue
}

// newTestResourceObject returns new store.Object to prevent datarace when updateResourceState accesses map[string]any{} concurrently.
func newTestResourceObject() *database.Object {
	return &database.Object{
		Data: map[string]any{
			"name":              "env0",
			"provisioningState": "Accepted",
			"properties":        map[string]any{},
		},
	}
}

func (c *testContext) drainQueueOrAssert(t *testing.T) {
	startAt := time.Now()
	for c.internalQ.Len() > 0 {
		if time.Until(startAt) > 20*time.Second {
			require.Fail(t, "failed to drain queue by worker")
		}
		time.Sleep(time.Millisecond)
	}
}

func (c *testContext) cancellable(timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout == time.Duration(0) {
		return context.WithCancel(c.ctx)
	} else {
		return context.WithTimeout(c.ctx, timeout)
	}
}

func newTestContext(t *testing.T, lockTime time.Duration) (*testContext, *gomock.Controller) {
	mctrl := gomock.NewController(t)
	inmemQ := inmemory.NewInMemQueue(lockTime)
	databaseClient := database.NewMockClient(mctrl)
	return &testContext{
		ctx:       t.Context(),
		mockSC:    databaseClient,
		mockSM:    manager.NewMockStatusManager(mctrl),
		internalQ: inmemQ,
		testQueue: inmemory.New(inmemQ),
	}, mctrl
}

func genTestMessage(opID uuid.UUID, opTimeout time.Duration) *queue.Message {
	testMessage := queue.NewMessage(&ctrl.Request{
		OperationID:   opID,
		OperationType: "APPLICATIONS.CORE/ENVIRONMENTS|PUT",
		ResourceID: fmt.Sprintf("/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/radius-test-rg/providers/Applications.Core/environments/%s",
			uuid.New().String()),
		CorrelationID:    uuid.New().String(),
		OperationTimeout: &opTimeout,
	})

	testMessage.Metadata = queue.Metadata{
		DequeueCount:  0,
		NextVisibleAt: time.Now(),
	}

	return testMessage
}

func TestStart_UnknownOperation(t *testing.T) {
	tCtx, mctrl := newTestContext(t, defaultTestLockTime)
	defer mctrl.Finish()

	registry := NewControllerRegistry()
	worker := New(Options{DequeueIntervalDuration: defaultTestDequeueInterval}, nil, tCtx.testQueue, registry)

	opts := ctrl.Options{
		DatabaseClient: tCtx.mockSC,
		GetDeploymentProcessor: func() deployment.DeploymentProcessor {
			return deployment.NewMockDeploymentProcessor(mctrl)
		},
	}

	called := false
	testCtrl := &testAsyncController{
		BaseController: ctrl.NewBaseAsyncController(opts),
		fn: func(ctx context.Context) (ctrl.Result, error) {
			called = true
			return ctrl.Result{}, nil
		},
	}

	ctx, cancel := tCtx.cancellable(time.Duration(0))
	err := registry.Register(
		testResourceType, "UNDEFINED",
		func(opts ctrl.Options) (ctrl.Controller, error) {
			return testCtrl, nil
		}, opts)

	require.NoError(t, err)

	done := make(chan struct{}, 1)
	go func() {
		err = worker.Start(ctx)
		require.NoError(t, err)
		close(done)
	}()

	// Queue async operation.
	testMessage := genTestMessage(uuid.New(), ctrl.DefaultAsyncOperationTimeout)
	err = tCtx.testQueue.Enqueue(ctx, testMessage)
	require.NoError(t, err)

	tCtx.drainQueueOrAssert(t)

	// Cancelling worker loop
	cancel()
	<-done

	require.Equal(t, 1, testMessage.DequeueCount)
	require.False(t, called)
}

func TestStart_MaxDequeueCount(t *testing.T) {
	tCtx, mctrl := newTestContext(t, 1*time.Minute)
	defer mctrl.Finish()

	// set up mocks
	tCtx.mockSC.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
			return newTestResourceObject(), nil
		}).AnyTimes()
	tCtx.mockSC.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)
	// The operation is not yet terminal, so the max-retry path completes it with the generic message.
	tCtx.mockSM.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&manager.Status{
			Status: v1.ProvisioningStateUpdating,
		}, nil).AnyTimes()
	tCtx.mockSM.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Eq(v1.ProvisioningStateFailed), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)

	expectedDequeueCount := 2

	registry := NewControllerRegistry()
	worker := New(Options{MaxOperationRetryCount: expectedDequeueCount, DequeueIntervalDuration: defaultTestDequeueInterval}, tCtx.mockSM, tCtx.testQueue, registry)

	opts := ctrl.Options{
		DatabaseClient: tCtx.mockSC,
	}

	testCtrl := &testAsyncController{
		BaseController: ctrl.NewBaseAsyncController(opts),
		fn: func(ctx context.Context) (ctrl.Result, error) {
			return ctrl.Result{}, nil
		},
	}

	ctx, cancel := tCtx.cancellable(0)
	err := registry.Register(
		testResourceType, v1.OperationPut,
		func(opts ctrl.Options) (ctrl.Controller, error) {
			return testCtrl, nil
		}, ctrl.Options{
			DatabaseClient: tCtx.mockSC,
		})
	require.NoError(t, err)

	// Queue async operation.
	testMessage := genTestMessage(uuid.New(), ctrl.DefaultAsyncOperationTimeout)
	err = tCtx.testQueue.Enqueue(ctx, testMessage)
	require.NoError(t, err)
	testMessage.DequeueCount = expectedDequeueCount + 1

	done := make(chan struct{}, 1)
	go func() {
		err = worker.Start(ctx)
		require.NoError(t, err)
		close(done)
	}()

	tCtx.drainQueueOrAssert(t)

	// Cancelling worker loop
	cancel()
	<-done

	require.Equal(t, expectedDequeueCount+2, testMessage.DequeueCount)
}

// TestStart_MaxDequeueCount_AlreadyTerminal verifies that when the retry count is exceeded but the
// operation was already completed on a prior attempt (terminal status), the worker just finishes the
// message and does NOT overwrite the recorded status with a generic "exceeded max retry count" error.
func TestStart_MaxDequeueCount_AlreadyTerminal(t *testing.T) {
	tCtx, mctrl := newTestContext(t, 1*time.Minute)
	defer mctrl.Finish()

	tCtx.mockSC.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
			return newTestResourceObject(), nil
		}).AnyTimes()
	// The operation is already terminal (Failed) from a prior attempt.
	tCtx.mockSM.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&manager.Status{
			Status: v1.ProvisioningStateFailed,
		}, nil).AnyTimes()
	// No Update must happen: the recorded terminal status must not be overwritten.
	tCtx.mockSM.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	expectedDequeueCount := 2

	registry := NewControllerRegistry()
	worker := New(Options{MaxOperationRetryCount: expectedDequeueCount, DequeueIntervalDuration: defaultTestDequeueInterval}, tCtx.mockSM, tCtx.testQueue, registry)

	testCtrl := &testAsyncController{
		BaseController: ctrl.NewBaseAsyncController(ctrl.Options{DatabaseClient: tCtx.mockSC}),
		fn: func(ctx context.Context) (ctrl.Result, error) {
			return ctrl.Result{}, nil
		},
	}

	ctx, cancel := tCtx.cancellable(0)
	err := registry.Register(
		testResourceType, v1.OperationPut,
		func(opts ctrl.Options) (ctrl.Controller, error) {
			return testCtrl, nil
		}, ctrl.Options{DatabaseClient: tCtx.mockSC})
	require.NoError(t, err)

	testMessage := genTestMessage(uuid.New(), ctrl.DefaultAsyncOperationTimeout)
	err = tCtx.testQueue.Enqueue(ctx, testMessage)
	require.NoError(t, err)
	testMessage.DequeueCount = expectedDequeueCount + 1

	done := make(chan struct{}, 1)
	go func() {
		err = worker.Start(ctx)
		require.NoError(t, err)
		close(done)
	}()

	tCtx.drainQueueOrAssert(t)

	cancel()
	<-done

	require.Equal(t, 0, tCtx.internalQ.Len(), "message should be finished without overwriting the terminal status")
}

func TestStart_MaxConcurrency(t *testing.T) {
	tCtx, mctrl := newTestContext(t, defaultTestLockTime)
	defer mctrl.Finish()

	// set up mocks
	tCtx.mockSC.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
			return newTestResourceObject(), nil
		}).AnyTimes()
	tCtx.mockSC.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	tCtx.mockSM.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(testOperationStatus, nil).AnyTimes()
	tCtx.mockSM.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	registry := NewControllerRegistry()
	worker := New(Options{DequeueIntervalDuration: defaultTestDequeueInterval}, tCtx.mockSM, tCtx.testQueue, registry)

	opts := ctrl.Options{
		DatabaseClient: tCtx.mockSC,
		GetDeploymentProcessor: func() deployment.DeploymentProcessor {
			return deployment.NewMockDeploymentProcessor(mctrl)
		},
	}

	// register test controller.
	cnt := &atomic.Int32{}
	maxConcurrency := &atomic.Int32{}
	testCtrl := &testAsyncController{
		BaseController: ctrl.NewBaseAsyncController(opts),
		fn: func(ctx context.Context) (ctrl.Result, error) {
			cnt.Add(1)
			if maxConcurrency.Load() < cnt.Load() {
				maxConcurrency.Store(cnt.Load())
			}
			time.Sleep(100 * time.Millisecond)
			cnt.Add(-1)
			return ctrl.Result{}, nil
		},
	}
	ctx, cancel := tCtx.cancellable(time.Duration(0))
	err := registry.Register(
		testResourceType,
		v1.OperationPut,
		func(opts ctrl.Options) (ctrl.Controller, error) {
			return testCtrl, nil
		}, opts)
	require.NoError(t, err)

	done := make(chan struct{}, 1)
	go func() {
		err = worker.Start(ctx)
		require.NoError(t, err)
		close(done)
	}()

	testMessageCnt := 10
	testMessages := []*queue.Message{}
	// queue asyncoperation messages.
	for range testMessageCnt {
		testMessage := genTestMessage(uuid.New(), ctrl.DefaultAsyncOperationTimeout)
		testMessages = append(testMessages, testMessage)
		err = tCtx.testQueue.Enqueue(ctx, testMessage)
		require.NoError(t, err)
	}

	tCtx.drainQueueOrAssert(t)

	// Cancelling worker loop.
	cancel()
	<-done

	for i := range testMessageCnt {
		require.Equal(t, 1, testMessages[i].DequeueCount)
	}
	require.Equal(t, int32(defaultMaxOperationConcurrency), maxConcurrency.Load())
}

func TestStart_RunOperation(t *testing.T) {
	tCtx, mctrl := newTestContext(t, defaultTestLockTime)
	defer mctrl.Finish()

	// set up mocks
	tCtx.mockSC.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
			return newTestResourceObject(), nil
		}).AnyTimes()
	tCtx.mockSC.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	tCtx.mockSM.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(testOperationStatus, nil).AnyTimes()
	tCtx.mockSM.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	registry := NewControllerRegistry()
	worker := New(Options{}, tCtx.mockSM, tCtx.testQueue, registry)

	opts := ctrl.Options{
		DatabaseClient: tCtx.mockSC,
		GetDeploymentProcessor: func() deployment.DeploymentProcessor {
			return deployment.NewMockDeploymentProcessor(mctrl)
		},
	}

	called := make(chan bool, 1)
	var opCtx context.Context
	testCtrl := &testAsyncController{
		BaseController: ctrl.NewBaseAsyncController(opts),
		fn: func(ctx context.Context) (ctrl.Result, error) {
			// operation context will be cancelled after this function is called
			opCtx = ctx
			called <- true
			return ctrl.Result{}, nil
		},
	}

	ctx, cancel := tCtx.cancellable(time.Duration(0))
	err := registry.Register(
		testResourceType, v1.OperationPut,
		func(opts ctrl.Options) (ctrl.Controller, error) {
			return testCtrl, nil
		}, opts)
	require.NoError(t, err)

	done := make(chan struct{}, 1)
	go func() {
		err = worker.Start(ctx)
		require.NoError(t, err)
		close(done)
	}()

	// Queue async operation.
	testMessage := genTestMessage(uuid.New(), ctrl.DefaultAsyncOperationTimeout)
	err = tCtx.testQueue.Enqueue(ctx, testMessage)
	require.NoError(t, err)
	<-called

	// Wait until operation context is done.
	<-opCtx.Done()

	tCtx.drainQueueOrAssert(t)

	// Cancelling worker loop
	cancel()
	<-done

	require.Equal(t, 0, tCtx.internalQ.Len(), "message is finished")
	require.Equal(t, 1, testMessage.DequeueCount)
}

func TestRunOperation_Successfully(t *testing.T) {
	tCtx, mctrl := newTestContext(t, defaultTestLockTime)
	defer mctrl.Finish()

	// set up mocks
	tCtx.mockSC.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
			return newTestResourceObject(), nil
		}).AnyTimes()
	tCtx.mockSC.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	tCtx.mockSM.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	testMessage := genTestMessage(uuid.New(), ctrl.DefaultAsyncOperationTimeout)
	err := tCtx.testQueue.Enqueue(tCtx.ctx, testMessage)
	require.NoError(t, err)
	worker := New(Options{}, tCtx.mockSM, tCtx.testQueue, nil)

	opts := ctrl.Options{
		DatabaseClient: tCtx.mockSC,
		GetDeploymentProcessor: func() deployment.DeploymentProcessor {
			return deployment.NewMockDeploymentProcessor(mctrl)
		},
	}

	testCtrl := &testAsyncController{
		BaseController: ctrl.NewBaseAsyncController(opts),
	}

	require.Equal(t, 1, tCtx.internalQ.Len())

	msg, err := tCtx.testQueue.Dequeue(tCtx.ctx, queue.QueueClientConfig{})
	require.NoError(t, err)
	worker.runOperation(t.Context(), msg, testCtrl)

	// Ensure that message is finished.
	require.Equal(t, 0, tCtx.internalQ.Len(), "message is finished")
}

func TestRunOperation_SavesResultProperties(t *testing.T) {
	tCtx, mctrl := newTestContext(t, defaultTestLockTime)
	defer mctrl.Finish()

	properties := map[string]any{"skippedRecipeDeployments": []string{"deployment"}}
	tCtx.mockSC.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(newTestResourceObject(), nil).AnyTimes()
	tCtx.mockSC.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	tCtx.mockSM.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), v1.ProvisioningStateSucceeded, gomock.Any(), gomock.Any(), properties).Return(nil).Times(1)

	require.NoError(t, tCtx.testQueue.Enqueue(tCtx.ctx, genTestMessage(uuid.New(), ctrl.DefaultAsyncOperationTimeout)))
	worker := New(Options{}, tCtx.mockSM, tCtx.testQueue, nil)
	testCtrl := &testAsyncController{
		BaseController: ctrl.NewBaseAsyncController(ctrl.Options{DatabaseClient: tCtx.mockSC}),
		fn: func(ctx context.Context) (ctrl.Result, error) {
			return ctrl.Result{Properties: properties}, nil
		},
	}

	msg, err := tCtx.testQueue.Dequeue(tCtx.ctx, queue.QueueClientConfig{})
	require.NoError(t, err)
	worker.runOperation(t.Context(), msg, testCtrl)
}

// TestRunOperation_KeepResourceState checks that a result that keeps the resource's state sets only the operation's
// status, and that the message stays when that fails, so the worker runs it again.
func TestRunOperation_KeepResourceState(t *testing.T) {
	cases := map[string]struct {
		resourceID string
		updateErr  error
		updates    int
		finished   bool
	}{
		"status saved":        {updates: 1, finished: true},
		"status save fails":   {updateErr: errors.New("database is down"), updates: 1},
		"invalid resource ID": {resourceID: "not-a-resource-id"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tCtx, mctrl := newTestContext(t, defaultTestLockTime)
			defer mctrl.Finish()

			tCtx.mockSC.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
			tCtx.mockSC.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
			tCtx.mockSM.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), v1.ProvisioningStateCanceled, gomock.Any(), gomock.Any(), gomock.Any()).Return(tc.updateErr).Times(tc.updates)

			testMessage := genTestMessage(uuid.New(), ctrl.DefaultAsyncOperationTimeout)
			if tc.resourceID != "" {
				testMessage = queue.NewMessage(&ctrl.Request{OperationID: uuid.New(), OperationType: "APPLICATIONS.CORE/ENVIRONMENTS|PUT", ResourceID: tc.resourceID})
			}
			require.NoError(t, tCtx.testQueue.Enqueue(tCtx.ctx, testMessage))
			worker := New(Options{}, tCtx.mockSM, tCtx.testQueue, nil)
			testCtrl := &testAsyncController{
				BaseController: ctrl.NewBaseAsyncController(ctrl.Options{DatabaseClient: tCtx.mockSC}),
				fn: func(ctx context.Context) (ctrl.Result, error) {
					result := ctrl.NewCanceledResult("a newer operation replaced this one")
					result.KeepResourceState = true
					return result, nil
				},
			}

			msg, err := tCtx.testQueue.Dequeue(tCtx.ctx, queue.QueueClientConfig{})
			require.NoError(t, err)
			worker.runOperation(t.Context(), msg, testCtrl)
			if tc.finished {
				require.Equal(t, 0, tCtx.internalQ.Len(), "message is finished")
			} else {
				require.Equal(t, 1, tCtx.internalQ.Len(), "message stays")
			}
		})
	}
}

func TestRunOperation_ExtendMessageLock(t *testing.T) {
	tCtx, mctrl := newTestContext(t, defaultTestLockTime)
	defer mctrl.Finish()

	// set up mocks
	tCtx.mockSC.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
			return newTestResourceObject(), nil
		}).AnyTimes()
	tCtx.mockSC.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	tCtx.mockSM.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	testMessage := genTestMessage(uuid.New(), ctrl.DefaultAsyncOperationTimeout)
	err := tCtx.testQueue.Enqueue(tCtx.ctx, testMessage)
	require.NoError(t, err)

	worker := New(Options{}, tCtx.mockSM, tCtx.testQueue, nil)

	opts := ctrl.Options{
		DatabaseClient: tCtx.mockSC,
		GetDeploymentProcessor: func() deployment.DeploymentProcessor {
			return deployment.NewMockDeploymentProcessor(mctrl)
		},
	}

	testCtrl := &testAsyncController{
		BaseController: ctrl.NewBaseAsyncController(opts),
		fn: func(ctx context.Context) (ctrl.Result, error) {
			// Sleep for longer than minimum message lock time to call client.ExtendMessage
			time.Sleep(defaultMinMessageLockDuration * 2)
			return ctrl.Result{}, nil
		},
	}

	require.Equal(t, 1, tCtx.internalQ.Len())

	msg, err := tCtx.testQueue.Dequeue(tCtx.ctx, queue.QueueClientConfig{})
	old := msg.NextVisibleAt
	require.NoError(t, err)

	worker.runOperation(t.Context(), msg, testCtrl)

	require.Equal(t, 0, tCtx.internalQ.Len(), "message is finished")
	require.Greater(t, msg.NextVisibleAt.UnixNano(), old.UnixNano(), "message lock is extended")
}

func TestRunOperation_CancelContext(t *testing.T) {
	tCtx, _ := newTestContext(t, defaultTestLockTime)

	testMessage := genTestMessage(uuid.New(), ctrl.DefaultAsyncOperationTimeout)
	err := tCtx.testQueue.Enqueue(tCtx.ctx, testMessage)
	require.NoError(t, err)

	worker := New(Options{}, nil, tCtx.testQueue, nil)

	// This test has a race condition with the worker loop trying to make an operation status
	// as failed. We can't use a mock because that might happen after the mock is destroyed (on test completion).
	//
	// Instead we use the in-memory store.

	opts := ctrl.Options{
		DatabaseClient: inmemorystore.NewClient(),
		GetDeploymentProcessor: func() deployment.DeploymentProcessor {
			return nil
		},
	}

	done := make(chan struct{}, 1)
	testCtrl := &testAsyncController{
		BaseController: ctrl.NewBaseAsyncController(opts),
		fn: func(ctx context.Context) (ctrl.Result, error) {
			<-ctx.Done()
			close(done)
			return ctrl.Result{}, nil
		},
	}

	ctx, cancel := tCtx.cancellable(10 * time.Millisecond)
	require.Equal(t, 1, tCtx.internalQ.Len())

	msg, err := tCtx.testQueue.Dequeue(tCtx.ctx, queue.QueueClientConfig{})
	require.NoError(t, err)

	worker.runOperation(ctx, msg, testCtrl)

	<-done
	cancel()

	require.Equal(t, 1, tCtx.internalQ.Len(), "ensure that message is not finished")
}

func TestRunOperation_Timeout(t *testing.T) {
	tCtx, mctrl := newTestContext(t, defaultTestLockTime)
	defer mctrl.Finish()

	// set up mocks
	tCtx.mockSC.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
			return newTestResourceObject(), nil
		}).AnyTimes()
	tCtx.mockSC.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	tCtx.mockSM.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ resources.ID, _ uuid.UUID, state v1.ProvisioningState, _ *time.Time, opError *v1.ErrorDetails, _ map[string]any) error {
			if state == v1.ProvisioningStateCanceled && strings.HasPrefix(opError.Message, "Operation (APPLICATIONS.CORE/ENVIRONMENTS|PUT) has timed out because it was processing longer than") &&
				strings.HasPrefix(opError.Target, "/subscriptions/00000000-0000-0000-0000-000000000000") {
				return nil
			}
			return errors.New("!!! failed to update status !!!")
		}).Times(1)

	testMessage := genTestMessage(uuid.New(), 10*time.Millisecond)
	err := tCtx.testQueue.Enqueue(tCtx.ctx, testMessage)
	require.NoError(t, err)
	worker := New(Options{}, tCtx.mockSM, tCtx.testQueue, nil)

	opts := ctrl.Options{
		DatabaseClient: tCtx.mockSC,
		GetDeploymentProcessor: func() deployment.DeploymentProcessor {
			return deployment.NewMockDeploymentProcessor(mctrl)
		},
	}

	done := make(chan struct{}, 1)
	testCtrl := &testAsyncController{
		BaseController: ctrl.NewBaseAsyncController(opts),
		fn: func(ctx context.Context) (ctrl.Result, error) {
			<-ctx.Done()
			close(done)
			return ctrl.Result{}, nil
		},
	}

	msg, err := tCtx.testQueue.Dequeue(tCtx.ctx, queue.QueueClientConfig{})
	require.NoError(t, err)
	worker.runOperation(t.Context(), msg, testCtrl)
	<-done

	require.Equal(t, 0, tCtx.internalQ.Len(), "message is finished")
}

// TestRunOperation_PanicController_Requeues verifies that when a controller panics on an attempt
// before the final retry, the message is left unfinished (so it is retried) and the operation is
// not completed.
func TestRunOperation_PanicController_Requeues(t *testing.T) {
	tCtx, mctrl := newTestContext(t, defaultTestLockTime)
	defer mctrl.Finish()

	testMessage := genTestMessage(uuid.New(), ctrl.DefaultAsyncOperationTimeout)
	err := tCtx.testQueue.Enqueue(tCtx.ctx, testMessage)
	require.NoError(t, err)

	// MaxOperationRetryCount is high enough that the single delivery (DequeueCount == 1) is not the
	// final attempt, so the panic must not complete the operation - no status Update is expected.
	worker := New(Options{MaxOperationRetryCount: 3}, tCtx.mockSM, tCtx.testQueue, nil)

	opts := ctrl.Options{
		DatabaseClient: tCtx.mockSC,
		GetDeploymentProcessor: func() deployment.DeploymentProcessor {
			return nil
		},
	}

	testCtrl := &testAsyncController{
		BaseController: ctrl.NewBaseAsyncController(opts),
		fn: func(ctx context.Context) (ctrl.Result, error) {
			panic("!!! don't panic !!!")
		},
	}

	msg, err := tCtx.testQueue.Dequeue(tCtx.ctx, queue.QueueClientConfig{})
	require.NoError(t, err)

	require.NotPanics(t, func() {
		worker.runOperation(tCtx.ctx, msg, testCtrl)
	})

	require.Equal(t, 1, tCtx.internalQ.Len(), "ensure that message is not finished so it is retried")
}

// TestRunOperation_PanicController_FinalAttempt verifies that when a controller panics on the final
// retry, the operation is completed as Failed with the real panic reason (instead of being retried
// to exhaustion and reported with a generic "exceeded max retry count" message), and the message is
// finished.
func TestRunOperation_PanicController_FinalAttempt(t *testing.T) {
	tCtx, mctrl := newTestContext(t, defaultTestLockTime)
	defer mctrl.Finish()

	testMessage := genTestMessage(uuid.New(), ctrl.DefaultAsyncOperationTimeout)
	err := tCtx.testQueue.Enqueue(tCtx.ctx, testMessage)
	require.NoError(t, err)

	tCtx.mockSC.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
			return newTestResourceObject(), nil
		}).AnyTimes()
	tCtx.mockSC.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	var terminalErr *v1.ErrorDetails
	tCtx.mockSM.EXPECT().
		Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Eq(v1.ProvisioningStateFailed), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ resources.ID, _ uuid.UUID, _ v1.ProvisioningState, _ *time.Time, opErr *v1.ErrorDetails, _ map[string]any) error {
			terminalErr = opErr
			return nil
		}).Times(1)

	// MaxOperationRetryCount == 1 makes the single delivery (DequeueCount == 1) the final attempt.
	worker := New(Options{MaxOperationRetryCount: 1}, tCtx.mockSM, tCtx.testQueue, nil)

	opts := ctrl.Options{
		DatabaseClient: tCtx.mockSC,
		GetDeploymentProcessor: func() deployment.DeploymentProcessor {
			return nil
		},
	}

	testCtrl := &testAsyncController{
		BaseController: ctrl.NewBaseAsyncController(opts),
		fn: func(ctx context.Context) (ctrl.Result, error) {
			panic("!!! don't panic !!!")
		},
	}

	msg, err := tCtx.testQueue.Dequeue(tCtx.ctx, queue.QueueClientConfig{})
	require.NoError(t, err)

	require.NotPanics(t, func() {
		worker.runOperation(tCtx.ctx, msg, testCtrl)
	})

	require.Equal(t, 0, tCtx.internalQ.Len(), "ensure that the message is finished on the final attempt")
	require.NotNil(t, terminalErr, "the panic reason must be recorded as the terminal failure")
	require.Equal(t, v1.CodeInternal, terminalErr.Code)
	require.Contains(t, terminalErr.Message, "don't panic")
}
