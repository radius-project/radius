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

	ctrl "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/armrpc/rpctest"
	"github.com/radius-project/radius/pkg/components/database"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestDefaultSyncDelete(t *testing.T) {
	deleteCases := []struct {
		desc             string
		etag             string
		getErr           error
		deleteErr        error
		rejectedByFilter bool
		code             int
	}{
		{"sync-delete-existing-resource-success", "", nil, nil, false, http.StatusOK},
		{"sync-delete-non-existing-resource", "", &database.ErrNotFound{}, nil, false, http.StatusNoContent},
		{"sync-delete-existing-resource-blocked-by-filter", "", nil, nil, true, http.StatusConflict},
		{"sync-delete-fails-resource-notfound", "", nil, &database.ErrNotFound{}, false, http.StatusNoContent},
		{"sync-delete-concurrent-change-conflicts", "", nil, &database.ErrConcurrency{}, false, http.StatusConflict},
	}

	for _, tt := range deleteCases {
		t.Run(tt.desc, func(t *testing.T) {
			teardownTest, mds, msm := setupTest(t)
			defer teardownTest(t)

			w := httptest.NewRecorder()

			req, err := rpctest.NewHTTPRequestFromJSON(t.Context(), http.MethodDelete, resourceTestHeaderFile, nil)
			require.NoError(t, err)
			req.Header.Set("If-Match", tt.etag)

			ctx := rpctest.NewARMRequestContext(req)
			_, appDataModel, _ := loadTestResurce()

			mds.EXPECT().
				Get(gomock.Any(), gomock.Any()).
				Return(&database.Object{
					Metadata: database.Metadata{ID: appDataModel.ID, ETag: "incarnation-etag"},
					Data:     appDataModel,
				}, tt.getErr).
				Times(1)

			if tt.getErr == nil && !tt.rejectedByFilter {

				mds.EXPECT().
					Delete(gomock.Any(), gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, _ string, options ...database.DeleteOptions) error {
						require.Equal(t, "incarnation-etag", database.NewDeleteConfig(options...).ETag, "deletes exactly the incarnation it read")
						return tt.deleteErr
					}).
					Times(1)
			}

			opts := ctrl.Options{
				DatabaseClient: mds,
				StatusManager:  msm,
			}

			resourceOpts := ctrl.ResourceOptions[TestResourceDataModel]{
				RequestConverter:  testResourceDataModelFromVersioned,
				ResponseConverter: testResourceDataModelToVersioned,
			}

			if tt.rejectedByFilter {
				resourceOpts.DeleteFilters = []ctrl.DeleteFilter[TestResourceDataModel]{
					func(ctx context.Context, oldResource *TestResourceDataModel, options *ctrl.Options) (rest.Response, error) {
						return rest.NewConflictResponse("no way!"), nil
					},
				}
			}

			ctl, err := NewDefaultSyncDelete(opts, resourceOpts)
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
			}
		})
	}
}
