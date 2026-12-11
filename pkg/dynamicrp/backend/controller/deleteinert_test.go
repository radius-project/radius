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

package controller

import (
	"context"
	"testing"

	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func Test_InertDeleteController_Run(t *testing.T) {
	setup := func() (*InertDeleteController, *database.MockClient) {
		mockctrl := gomock.NewController(t)
		databaseClient := database.NewMockClient(mockctrl)

		opts := ctrl.Options{
			DatabaseClient: databaseClient,
		}

		controller, err := NewInertDeleteController(opts)
		require.NoError(t, err)
		return controller.(*InertDeleteController), databaseClient
	}

	controller, databaseClient := setup()

	request := &ctrl.Request{
		ResourceID: "/planes/radius/testing/resourceGroups/test-group/providers/Applications.Test/exampleResources/my-example",
	}

	// The controller deletes exactly the incarnation it read.
	gomock.InOrder(
		databaseClient.EXPECT().Get(gomock.Any(), request.ResourceID).
			Return(&database.Object{Metadata: database.Metadata{ID: request.ResourceID, ETag: "incarnation-etag"}}, nil).Times(1),
		databaseClient.EXPECT().Delete(gomock.Any(), request.ResourceID, gomock.Any()).
			DoAndReturn(func(_ context.Context, _ string, opts ...database.DeleteOptions) error {
				require.Equal(t, "incarnation-etag", database.NewDeleteConfig(opts...).ETag)
				return nil
			}).Times(1),
	)

	result, err := controller.Run(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)
}
