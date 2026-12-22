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

package statusmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"uuid"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/armrpc/rpctest"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/apiserverstore"
	ucpv1alpha1 "github.com/radius-project/radius/pkg/components/database/apiserverstore/api/ucp.dev/v1alpha1"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/components/queue"
	queueinmemory "github.com/radius-project/radius/pkg/components/queue/inmemory"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type asyncOperationsManagerTest struct {
	manager        StatusManager
	databaseClient *database.MockClient
	queueClient    *queue.MockClient
}

const (
	operationTimeoutDuration      = time.Hour * 2
	opererationRetryAfterDuration = time.Second * 10
	azureEnvResourceID            = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/radius-test-rg/providers/Applications.Core/environments/env0"
	ucpEnvResourceID              = "/planes/radius/local/resourceGroups/radius-test-rg/providers/Applications.Core/environments/env0"
	saveErr                       = "save error"
	enqueueErr                    = "enqueue error"
	deleteErr                     = "delete error"
	getErr                        = "get error"
)

func setup(tb testing.TB) (asyncOperationsManagerTest, *gomock.Controller) {
	ctrl := gomock.NewController(tb)
	sc := database.NewMockClient(ctrl)
	enq := queue.NewMockClient(ctrl)
	aom := New(sc, enq, "test-location")
	return asyncOperationsManagerTest{manager: aom, databaseClient: sc, queueClient: enq}, ctrl
}

var reqCtx = &v1.ARMRequestContext{
	ResourceID:     resources.MustParse("/planes/radius/local/resourceGroups/radius-test-rg/providers/Applications.Core/container/container0"),
	OperationID:    uuid.New(),
	HomeTenantID:   "home-tenant-id",
	ClientObjectID: "client-object-id",
	OperationType:  rpctest.MustParseOperationType("APPLICATIONS.CORE/ENVIRONMENTS|PUT"),
	Traceparent:    "trace",
	AcceptLanguage: "lang",
}

var opID = uuid.New()

var testAos = &Status{
	ID:               opID.String(),
	Name:             opID.String(),
	Status:           v1.ProvisioningStateUpdating,
	StartTime:        time.Now().UTC(),
	LinkedResourceID: uuid.New().String(),
	Location:         "test-location",
	RetryAfter:       opererationRetryAfterDuration,
	HomeTenantID:     "test-home-tenant-id",
	ClientObjectID:   "test-client-object-id",
}

func TestOperationStatusResourceID(t *testing.T) {
	resourceIDTests := []struct {
		resourceID          string
		operationID         uuid.UUID
		operationResourceID string
	}{
		{
			resourceID:          azureEnvResourceID,
			operationID:         uuid.MustParse("00000000-0000-0000-0000-000000000001"),
			operationResourceID: "/subscriptions/00000000-0000-0000-0000-000000000000/providers/applications.core/locations/global/operationstatuses/00000000-0000-0000-0000-000000000001",
		}, {
			resourceID:          ucpEnvResourceID,
			operationID:         uuid.MustParse("00000000-0000-0000-0000-000000000001"),
			operationResourceID: "/planes/radius/local/providers/applications.core/locations/global/operationstatuses/00000000-0000-0000-0000-000000000001",
		},
	}

	for _, tc := range resourceIDTests {
		t.Run(tc.resourceID, func(t *testing.T) {
			rid, err := resources.ParseResource(tc.resourceID)
			require.NoError(t, err)
			url := operationStatusID(rid, v1.LocationGlobal, tc.operationID)
			require.Equal(t, tc.operationResourceID, url)
		})
	}
}

func TestCleanupExpired(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, ucpv1alpha1.AddToScheme(scheme))
	db := apiserverstore.NewAPIServerClient(fake.NewClientBuilder().WithScheme(scheme).Build(), "radius-system")
	now := time.Now().UTC()
	cutoff := now.Add(-7 * 24 * time.Hour)
	recent := cutoff.Add(time.Second)
	var zero time.Time
	cases := []struct {
		state  v1.ProvisioningState
		end    *time.Time
		expire bool
	}{
		{v1.ProvisioningStateSucceeded, &cutoff, true},
		{v1.ProvisioningStateFailed, &cutoff, true},
		{v1.ProvisioningStateCanceled, &cutoff, true},
		{v1.ProvisioningStateSucceeded, &recent, false},
		{v1.ProvisioningStateFailed, nil, false},
		{v1.ProvisioningStateCanceled, &zero, false},
		{v1.ProvisioningStateAccepted, nil, false},
		{v1.ProvisioningStateUpdating, &cutoff, false},
		{"", &cutoff, false},
	}
	var keys []string
	for i, tc := range cases {
		target := resources.MustParse([]string{ucpEnvResourceID, azureEnvResourceID}[i%2])
		op := uuid.New()
		key := operationStatusID(target, "global", op)
		keys = append(keys, key)
		s := &Status{ID: key, Name: op.String(), LinkedResourceID: target.String(), Location: "global", Status: tc.state, EndTime: tc.end}
		require.NoError(t, db.Save(t.Context(), &database.Object{ID: key, Data: s}))
		if i == 0 {
			// A similarly named resource under a resource group is not a polling record.
			require.NoError(t, db.Save(t.Context(), &database.Object{ID: target.String() + "/operationstatuses/" + op.String(), Data: s}))
		}
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		deleted, err := CleanupExpired(t.Context(), db, now)
		require.NoError(t, err)
		require.Equal(t, 3, deleted)
		// Only the first attempt is immediate; the next two consume one token each.
		require.GreaterOrEqual(t, time.Since(start), 2*time.Second/3)
	})
	for i, key := range keys {
		_, err := db.Get(t.Context(), key)
		if cases[i].expire {
			require.ErrorIs(t, err, &database.ErrNotFound{})
		} else {
			require.NoError(t, err)
		}
	}
	_, err := db.Get(t.Context(), ucpEnvResourceID+"/operationstatuses/"+resources.MustParse(keys[0]).Name())
	require.NoError(t, err)
}

// staleStatusScan exposes an old scan result while reads and deletes see the live store.
type staleStatusScan struct {
	database.Client
	row *database.Object
	err error
}

func (s staleStatusScan) Enumerate(_ context.Context, visit func(*database.Object) error) error {
	if err := visit(s.row); err != nil {
		return err
	}
	return s.err
}

func TestCleanupPreservesStatusChangedSinceScan(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, ucpv1alpha1.AddToScheme(scheme))
	db := apiserverstore.NewAPIServerClient(fake.NewClientBuilder().WithScheme(scheme).Build(), "radius-system")
	target, op := resources.MustParse(ucpEnvResourceID), uuid.New()
	key := operationStatusID(target, "global", op)
	end := time.Now().Add(-8 * 24 * time.Hour)
	status := &Status{ID: key, Name: op.String(), LinkedResourceID: target.String(), Location: "global", Status: v1.ProvisioningStateSucceeded, EndTime: &end}
	require.NoError(t, db.Save(t.Context(), &database.Object{ID: key, Data: status}))
	old, err := db.Get(t.Context(), key)
	require.NoError(t, err)
	pageErr := errors.New("list continuation failed")
	deleted, err := CleanupExpired(t.Context(), staleStatusScan{db, old, pageErr}, time.Now())
	require.ErrorIs(t, err, pageErr)
	require.Zero(t, deleted)
	_, err = db.Get(t.Context(), key)
	require.NoError(t, err, "no deletes may run until enumeration completes")
	status.Status = v1.ProvisioningStateUpdating
	require.NoError(t, db.Save(t.Context(), &database.Object{ID: key, Data: status}))
	deleted, err = CleanupExpired(t.Context(), staleStatusScan{db, old, nil}, time.Now())
	require.NoError(t, err)
	require.Zero(t, deleted, "ETag conflicts are not deletions")
	_, err = db.Get(t.Context(), key)
	require.NoError(t, err)
}

func TestCreateAsyncOperationStatus(t *testing.T) {
	createCases := []struct {
		Desc       string
		SaveErr    error
		EnqueueErr error
		DeleteErr  error
	}{
		{
			Desc:       "create_success",
			SaveErr:    nil,
			EnqueueErr: nil,
			DeleteErr:  nil,
		},
		{
			Desc:       "create_save-error",
			SaveErr:    errors.New(saveErr),
			EnqueueErr: nil,
			DeleteErr:  nil,
		},
		{
			Desc:       "create_enqueue-error",
			SaveErr:    nil,
			EnqueueErr: errors.New(enqueueErr),
			DeleteErr:  nil,
		},
		{
			Desc:       "create_delete-error",
			SaveErr:    nil,
			EnqueueErr: errors.New(enqueueErr),
			DeleteErr:  errors.New(deleteErr),
		},
	}

	for _, tt := range createCases {
		t.Run(fmt.Sprint(tt.Desc), func(t *testing.T) {
			aomTest, mctrl := setup(t)
			defer mctrl.Finish()

			aomTest.databaseClient.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).Return(tt.SaveErr)

			// We can't expect an async operation to be queued if it is not saved to the DB.
			if tt.SaveErr == nil {
				aomTest.queueClient.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).Return(tt.EnqueueErr)
			}

			// If there is an error when enqueuing the message, the async operation should be deleted.
			if tt.EnqueueErr != nil {
				aomTest.databaseClient.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Return(tt.DeleteErr)
			}

			options := QueueOperationOptions{
				OperationTimeout: operationTimeoutDuration,
				RetryAfter:       opererationRetryAfterDuration,
			}
			err := aomTest.manager.QueueAsyncOperation(t.Context(), reqCtx, options)

			if tt.SaveErr == nil && tt.EnqueueErr == nil && tt.DeleteErr == nil {
				require.NoError(t, err)
			}

			if tt.SaveErr != nil {
				require.Error(t, err, saveErr)
			}

			if tt.EnqueueErr != nil {
				require.Error(t, err, enqueueErr)
			}

			if tt.DeleteErr != nil {
				require.Error(t, err, deleteErr)
			}
		})
	}
}

func TestDeleteAsyncOperationStatus(t *testing.T) {
	deleteCases := []struct {
		Desc      string
		DeleteErr error
	}{
		{
			Desc:      "delete_success",
			DeleteErr: nil,
		},
		{
			Desc:      "delete_error",
			DeleteErr: errors.New(deleteErr),
		},
	}

	for _, tt := range deleteCases {
		t.Run(fmt.Sprint(tt.Desc), func(t *testing.T) {
			aomTest, mctrl := setup(t)
			defer mctrl.Finish()

			aomTest.databaseClient.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Return(tt.DeleteErr)
			rid, err := resources.ParseResource(azureEnvResourceID)
			require.NoError(t, err)
			err = aomTest.manager.Delete(t.Context(), rid, uuid.New())

			if tt.DeleteErr != nil {
				require.Error(t, err, deleteErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestGetAsyncOperationStatus(t *testing.T) {
	getCases := []struct {
		Desc   string
		GetErr error
		Obj    *database.Object
	}{
		{
			Desc:   "get_success",
			GetErr: nil,
			Obj: &database.Object{
				ID: opID.String(), ETag: "etag",
				Data: testAos,
			},
		},
		{
			Desc:   "create_enqueue-error",
			GetErr: errors.New(getErr),
			Obj:    nil,
		},
	}

	for _, tt := range getCases {
		t.Run(fmt.Sprint(tt.Desc), func(t *testing.T) {
			aomTest, mctrl := setup(t)
			defer mctrl.Finish()

			aomTest.databaseClient.
				EXPECT().
				Get(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(tt.Obj, tt.GetErr)

			rid, err := resources.ParseResource(azureEnvResourceID)
			require.NoError(t, err)
			aos, err := aomTest.manager.Get(t.Context(), rid, uuid.New())

			if tt.GetErr == nil {
				require.NoError(t, err)
				expected := &Status{}
				_ = tt.Obj.As(&expected)
				require.Equal(t, expected, aos)
			}

			if tt.GetErr != nil {
				require.Error(t, err, getErr)
			}
		})
	}
}

func TestUpdateAsyncOperationStatus(t *testing.T) {
	updateCases := []struct {
		Desc    string
		GetErr  error
		Obj     *database.Object
		SaveErr error
	}{
		{
			Desc:   "update_success",
			GetErr: nil,
			Obj: &database.Object{
				ID: opID.String(), ETag: "etag",
				Data: testAos,
			},
			SaveErr: nil,
		},
	}

	for _, tt := range updateCases {
		t.Run(fmt.Sprint(tt.Desc), func(t *testing.T) {
			aomTest, mctrl := setup(t)
			defer mctrl.Finish()

			aomTest.databaseClient.
				EXPECT().
				Get(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(tt.Obj, tt.GetErr)

			if tt.GetErr == nil {
				aomTest.databaseClient.
					EXPECT().
					Save(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(tt.SaveErr)
			}

			testAos.Status = v1.ProvisioningStateSucceeded
			rid, err := resources.ParseResource(azureEnvResourceID)
			require.NoError(t, err)
			err = aomTest.manager.Update(t.Context(), rid, opID, v1.ProvisioningStateAccepted, nil, nil, nil)

			if tt.GetErr == nil && tt.SaveErr == nil {
				require.NoError(t, err)
			}

			if tt.GetErr != nil {
				require.Error(t, err, getErr)
			}

			if tt.SaveErr != nil {
				require.Error(t, err, saveErr)
			}
		})
	}
}

func TestQueueAsyncOperation_PassesForce(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%t", force), func(t *testing.T) {
			aomTest, _ := setup(t)
			aomTest.databaseClient.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

			var queued ctrl.Request
			aomTest.queueClient.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, msg *queue.Message, _ ...queue.EnqueueOptions) error {
					return json.Unmarshal(msg.Data, &queued)
				})

			err := aomTest.manager.QueueAsyncOperation(t.Context(), reqCtx, QueueOperationOptions{OperationTimeout: operationTimeoutDuration, Force: force})
			require.NoError(t, err)
			require.Equal(t, force, queued.Force)
		})
	}
}

func TestUpdateAsyncOperationStatus_SavesProperties(t *testing.T) {
	aomTest, _ := setup(t)
	aomTest.databaseClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&database.Object{ID: opID.String(), Data: &Status{AsyncOperationStatus: v1.AsyncOperationStatus{ID: opID.String()}}}, nil)

	var saved *Status
	aomTest.databaseClient.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, obj *database.Object, _ ...database.SaveOptions) error {
			saved = obj.Data.(*Status)
			return nil
		})

	properties := map[string]any{"skippedRecipeDeployments": []string{"deployment"}}
	err := aomTest.manager.Update(t.Context(), resources.MustParse(azureEnvResourceID), opID, v1.ProvisioningStateSucceeded, nil, nil, properties)
	require.NoError(t, err)
	require.Equal(t, properties, saved.Properties)
}

func TestQueueAsyncOperation_RequestCancelledAfterSave(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	db := &cancelAfterSave{Client: inmemory.NewClient(), cancel: cancel}
	err := New(db, &contextQueue{Client: queueinmemory.NewNamedQueue(t.Name())}, "test-location").
		QueueAsyncOperation(ctx, reqCtx, QueueOperationOptions{OperationTimeout: operationTimeoutDuration})
	require.ErrorIs(t, err, context.Canceled)

	_, err = db.Get(t.Context(), operationStatusID(reqCtx.ResourceID, "test-location", reqCtx.OperationID))
	require.ErrorIs(t, err, &database.ErrNotFound{}, "a status whose operation wasn't queued must not stay behind")
}

// A store that stops answering must not hold the delete past its own deadline.
func TestQueueAsyncOperation_DeleteStopsAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		db := &cancelAfterSave{Client: inmemory.NewClient(), cancel: cancel, stall: true}
		start := time.Now()
		err := New(db, &contextQueue{Client: queueinmemory.NewNamedQueue(t.Name())}, "test-location").
			QueueAsyncOperation(ctx, reqCtx, QueueOperationOptions{OperationTimeout: operationTimeoutDuration})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 30*time.Second, time.Since(start))
	})
}

// cancelAfterSave cancels the request once a status is saved. Like the Kubernetes and PostgreSQL clients, it fails a
// delete whose context is done. With stall set, a delete waits until its context is done, like a store that stopped
// answering.
type cancelAfterSave struct {
	database.Client
	cancel context.CancelFunc
	stall  bool
}

func (c *cancelAfterSave) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	if err := c.Client.Save(ctx, obj, options...); err != nil {
		return err
	}
	c.cancel()
	return nil
}

func (c *cancelAfterSave) Delete(ctx context.Context, id string, options ...database.DeleteOptions) error {
	if c.stall {
		<-ctx.Done()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.Client.Delete(ctx, id, options...)
}

// contextQueue fails an enqueue whose context is done, like the Kubernetes queue client.
type contextQueue struct {
	queue.Client
}

func (q *contextQueue) Enqueue(ctx context.Context, msg *queue.Message, options ...queue.EnqueueOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return q.Client.Enqueue(ctx, msg, options...)
}
