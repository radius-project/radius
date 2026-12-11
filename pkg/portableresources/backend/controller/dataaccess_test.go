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

package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/portableresources"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/recipes/configloader"
	"github.com/radius-project/radius/pkg/recipes/engine"
	recipeutil "github.com/radius-project/radius/pkg/recipes/util"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/test/testutil"
)

func recipeResource() *TestResource {
	return &TestResource{
		BaseResource: v1.BaseResource{ID: TestResourceID, Type: TestResourceType},
		Properties: TestResourceProperties{
			BasicResourceProperties: rpv1.BasicResourceProperties{Environment: TestEnvironmentID, Application: TestApplicationID},
			Recipe:                  portableresources.ResourceRecipe{Name: "test-recipe"},
		},
	}
}

func TestPortableControllers_DataAccessWithoutHeldOperationIsDenied(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			mctrl := gomock.NewController(t)
			// No expectations: any direct database call fails the test.
			direct := database.NewMockClient(mctrl)
			eng := engine.NewMockEngine(mctrl)
			cfg := configloader.NewMockConfigurationLoader(mctrl)
			caller := &testutil.RecordingCaller{Store: inmemory.NewClient()}
			options := ctrl.Options{DatabaseClient: direct, DataAccess: &dataaccess.Resolver{Mode: mode, Client: caller, Direct: direct}}

			create, err := NewCreateOrUpdateResource(options, successProcessorReference, eng, cfg)
			require.NoError(t, err)
			_, err = create.Run(t.Context(), &ctrl.Request{ResourceID: TestResourceID})
			var denied *authz.DeniedError
			require.True(t, errors.As(err, &denied))
			require.Equal(t, v1.CodeOperationNotAssigned, denied.Code)

			remove, err := NewDeleteResource(options, successProcessorReference, eng, cfg)
			require.NoError(t, err)
			_, err = remove.Run(t.Context(), &ctrl.Request{ResourceID: TestResourceID})
			require.True(t, errors.As(err, &denied))
			require.Empty(t, caller.Reads)
			require.Empty(t, caller.Saves)
			require.Empty(t, caller.Deletes)
		})
	}
}

func TestPortableControllers_DataAccessUsesHeldOperation(t *testing.T) {
	mctrl := gomock.NewController(t)
	direct := database.NewMockClient(mctrl)
	eng := engine.NewMockEngine(mctrl)
	cfg := configloader.NewMockConfigurationLoader(mctrl)
	caller, err := testutil.NewRecordingCaller(t.Context(), map[string]any{TestResourceID: recipeResource()})
	require.NoError(t, err)
	backing, seedETag := caller.Store, caller.ETag(t.Context(), TestResourceID)
	options := ctrl.Options{DatabaseClient: direct, DataAccess: &dataaccess.Resolver{Mode: authz.ModeEnforce, Client: caller, Direct: direct}}

	deploymentErr := recipes.NewRecipeError(recipes.RecipeDeploymentFailed, "deployment failed", recipeutil.ExecutionError)
	cfg.EXPECT().LoadConfiguration(gomock.Any(), gomock.Any()).Return(&recipes.Configuration{}, nil).AnyTimes()
	eng.EXPECT().Execute(gomock.Any(), gomock.Any()).Return(nil, deploymentErr)

	put := testutil.HeldOperation(TestResourceID, "PUT")
	create, err := NewCreateOrUpdateResource(options, successProcessorReference, eng, cfg)
	require.NoError(t, err)
	result, err := create.Run(dataaccess.WithOperation(t.Context(), put), &ctrl.Request{ResourceID: TestResourceID})
	require.NoError(t, err)
	require.Equal(t, v1.ProvisioningStateFailed, result.ProvisioningState())

	require.NotEmpty(t, caller.Reads)
	for _, read := range caller.Reads {
		require.Equal(t, put, *read.Parent)
	}
	require.Len(t, caller.Saves, 1)
	require.Equal(t, put, caller.Saves[0].Operation)
	require.Equal(t, seedETag, caller.Saves[0].ETag, "updates are conditioned on the read ETag")
	require.False(t, caller.Saves[0].CreateOnly)

	stored, err := backing.Get(t.Context(), TestResourceID)
	require.NoError(t, err)
	saved := &TestResource{}
	require.NoError(t, stored.As(saved))
	require.Equal(t, recipeutil.ExecutionError, saved.GetRecipe().DeploymentStatus)

	eng.EXPECT().Delete(gomock.Any(), gomock.Any()).Return(nil)
	remove, err := NewDeleteResource(options, successProcessorReference, eng, cfg)
	require.NoError(t, err)
	_, err = remove.Run(dataaccess.WithOperation(t.Context(), testutil.HeldOperation(TestResourceID, "DELETE")), &ctrl.Request{ResourceID: TestResourceID})
	require.NoError(t, err)
	require.Len(t, caller.Deletes, 1)
	require.Equal(t, "DELETE", caller.Deletes[0].Operation.Work.Action)
	_, err = backing.Get(t.Context(), TestResourceID)
	require.ErrorIs(t, err, &database.ErrNotFound{})
}

func TestPortableDelete_PersistsCleanupInventoryThroughFieldLimitedUpdate(t *testing.T) {
	mctrl := gomock.NewController(t)
	direct := database.NewMockClient(mctrl)
	eng := engine.NewMockEngine(mctrl)
	cfg := configloader.NewMockConfigurationLoader(mctrl)
	resource := recipeResource()
	resource.Properties.Status.PendingRecipeDeployments = []string{"pending-deployment"}
	caller, err := testutil.NewRecordingCaller(t.Context(), map[string]any{TestResourceID: resource})
	require.NoError(t, err)
	seedETag := caller.ETag(t.Context(), TestResourceID)
	options := ctrl.Options{DatabaseClient: direct, DataAccess: &dataaccess.Resolver{Mode: authz.ModeEnforce, Client: caller, Direct: direct}}

	cfg.EXPECT().LoadConfiguration(gomock.Any(), gomock.Any()).Return(&recipes.Configuration{}, nil)
	eng.EXPECT().Delete(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, opts engine.DeleteOptions) error {
		require.Equal(t, []string{"pending-deployment"}, opts.PendingDeployments)
		return opts.PersistCleanup(ctx, []rpv1.OutputResource{{LocalID: "recovered"}}, nil)
	})

	remove, err := NewDeleteResource(options, successProcessorReference, eng, cfg)
	require.NoError(t, err)
	_, err = remove.Run(dataaccess.WithOperation(t.Context(), testutil.HeldOperation(TestResourceID, "DELETE")), &ctrl.Request{ResourceID: TestResourceID})
	require.NoError(t, err)

	require.Empty(t, caller.Saves, "a held delete must not replace the resource")
	require.Len(t, caller.Cleanups, 1)
	require.Equal(t, "DELETE", caller.Cleanups[0].Operation.Work.Action)
	require.Equal(t, seedETag, caller.Cleanups[0].ETag)
	require.Equal(t, []rpv1.OutputResource{{LocalID: "recovered"}}, caller.Cleanups[0].OutputResources)
	require.Empty(t, caller.Cleanups[0].PendingRecipeDeployments)
	require.Len(t, caller.Deletes, 1)
	require.NotEqual(t, seedETag, caller.Deletes[0].ETag, "the final delete uses the ETag of the cleanup update")
}
