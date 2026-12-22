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

package defaultoperation

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	ctrl "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/armrpc/rpctest"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	queueinmemory "github.com/radius-project/radius/pkg/components/queue/inmemory"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestDefaultAsyncDelete(t *testing.T) {
	deleteCases := []struct {
		desc             string
		etag             string
		curState         v1.ProvisioningState
		getErr           error
		qErr             error
		saveErr          error
		rejectedByFilter bool
		force            bool
		code             int
	}{
		{"async-delete-non-existing-resource-no-etag", "", v1.ProvisioningStateNone, &database.ErrNotFound{}, nil, nil, false, false, http.StatusNoContent},
		{"async-delete-existing-resource-blocked-by-filter", "", v1.ProvisioningStateSucceeded, nil, nil, nil, true, false, http.StatusConflict},
		{"async-delete-existing-resource-not-in-terminal-state", "", v1.ProvisioningStateUpdating, nil, nil, nil, false, false, http.StatusConflict},
		{"async-delete-existing-resource-success", "", v1.ProvisioningStateSucceeded, nil, nil, nil, false, false, http.StatusAccepted},
		{"async-force-delete-existing-resource-in-updating-state", "", v1.ProvisioningStateUpdating, nil, nil, nil, false, true, http.StatusAccepted},
		{"async-force-delete-existing-resource-in-accepted-state", "", v1.ProvisioningStateAccepted, nil, nil, nil, false, true, http.StatusAccepted},
		{"async-force-delete-existing-resource-bad-etag", "\"incorrect-etag\"", v1.ProvisioningStateUpdating, nil, nil, nil, false, true, http.StatusPreconditionFailed},
		{"async-force-delete-existing-resource-blocked-by-filter", "", v1.ProvisioningStateUpdating, nil, nil, nil, true, true, http.StatusConflict},
	}

	for _, tt := range deleteCases {
		t.Run(tt.desc, func(t *testing.T) {
			teardownTest, mds, msm := setupTest(t)
			defer teardownTest(t)

			w := httptest.NewRecorder()

			req, err := rpctest.NewHTTPRequestFromJSON(t.Context(), http.MethodDelete, resourceTestHeaderFile, nil)
			require.NoError(t, err)
			req.Header.Set("If-Match", tt.etag)

			if tt.force {
				q := req.URL.Query()
				q.Set("force", "true")
				req.URL.RawQuery = q.Encode()
			}

			ctx := rpctest.NewARMRequestContext(req)
			_, appDataModel, _ := loadTestResurce()

			// These values don't affect the test since we're using mocks. Just choosing non-default values
			// to verify that they're being passed through.
			var asyncOperationTimeout = 1*time.Second + 1*time.Millisecond
			var asyncOperationRetryAfter = 2*time.Second + 2*time.Millisecond

			appDataModel.InternalMetadata.AsyncProvisioningState = tt.curState

			mds.EXPECT().
				Get(gomock.Any(), gomock.Any()).
				Return(&database.Object{
					ID:   appDataModel.ID,
					Data: appDataModel,
				}, tt.getErr).
				Times(1)

			if tt.getErr == nil && !tt.rejectedByFilter && tt.code != http.StatusPreconditionFailed && (appDataModel.InternalMetadata.AsyncProvisioningState.IsTerminal() || tt.force) {
				expectedOptions := statusmanager.QueueOperationOptions{
					OperationTimeout: asyncOperationTimeout,
					RetryAfter:       asyncOperationRetryAfter,
					Force:            tt.force,
				}
				msm.EXPECT().QueueAsyncOperation(gomock.Any(), gomock.Any(), expectedOptions).
					Return(tt.qErr).
					Times(1)

				mds.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(tt.saveErr).
					Times(1)
			}

			opts := ctrl.Options{
				DatabaseClient: mds,
				StatusManager:  msm,
			}

			resourceOpts := ctrl.ResourceOptions[TestResourceDataModel]{
				RequestConverter:         testResourceDataModelFromVersioned,
				ResponseConverter:        testResourceDataModelToVersioned,
				AsyncOperationTimeout:    asyncOperationTimeout,
				AsyncOperationRetryAfter: asyncOperationRetryAfter,
			}

			if tt.rejectedByFilter {
				resourceOpts.DeleteFilters = []ctrl.DeleteFilter[TestResourceDataModel]{
					func(ctx context.Context, oldResource *TestResourceDataModel, options *ctrl.Options) (rest.Response, error) {
						return rest.NewConflictResponse("no way!"), nil
					},
				}
			}

			ctl, err := NewDefaultAsyncDelete(opts, resourceOpts)
			require.NoError(t, err)

			resp, err := ctl.Run(ctx, w, req)
			require.NoError(t, err)

			err = resp.Apply(ctx, w, req)
			require.NoError(t, err)

			result := w.Result()
			require.Equal(t, tt.code, result.StatusCode)

			// If happy path, expect that the returned object has Accepted state
			if tt.code == http.StatusAccepted {
				actualOutput := &TestResource{}
				_ = json.Unmarshal(w.Body.Bytes(), actualOutput)

				expectedRetryAfterHeader := "2"
				require.NotNil(t, w.Header().Get("Retry-After"))
				require.Equal(t, expectedRetryAfterHeader, w.Header().Get("Retry-After"))
			}
		})
	}
}

func TestDefaultAsyncDelete_RequestCancelledAfterSave(t *testing.T) {
	db := &cancelAfterFirstSave{Client: inmemory.NewClient()}
	id, err := deleteCancelledAfterSave(t, db)
	require.ErrorIs(t, err, context.Canceled)

	obj, err := db.Get(t.Context(), id)
	require.NoError(t, err)
	stored := &TestResourceDataModel{}
	require.NoError(t, obj.As(stored))
	require.Equal(t, v1.ProvisioningStateFailed, stored.ProvisioningState())
}

// A store that stops answering must not hold the rollback past its own deadline.
func TestDefaultAsyncDelete_RollbackStopsAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		_, err := deleteCancelledAfterSave(t, &cancelAfterFirstSave{Client: inmemory.NewClient(), stall: true})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 30*time.Second, time.Since(start))
	})
}

// deleteCancelledAfterSave deletes a stored resource. db cancels the request once the delete is saved.
func deleteCancelledAfterSave(t *testing.T, db *cancelAfterFirstSave) (string, error) {
	t.Helper()
	req, err := rpctest.NewHTTPRequestFromJSON(t.Context(), http.MethodDelete, resourceTestHeaderFile, nil)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(rpctest.NewARMRequestContext(req))
	t.Cleanup(cancel)
	db.cancel = cancel

	id := v1.ARMRequestContextFromContext(ctx).ResourceID.String()
	_, resource, _ := loadTestResurce()
	resource.SetProvisioningState(v1.ProvisioningStateSucceeded)
	require.NoError(t, db.Client.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: id}, Data: resource}))

	ctl, err := NewDefaultAsyncDelete(ctrl.Options{
		DatabaseClient: db,
		StatusManager:  statusmanager.New(db, queueinmemory.NewNamedQueue(t.Name()), "West US"),
	}, ctrl.ResourceOptions[TestResourceDataModel]{})
	require.NoError(t, err)
	_, err = ctl.Run(ctx, httptest.NewRecorder(), req)
	return id, err
}
