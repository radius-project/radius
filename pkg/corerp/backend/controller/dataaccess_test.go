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
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	deployment "github.com/radius-project/radius/pkg/corerp/backend/deployment"
	"github.com/radius-project/radius/pkg/corerp/renderers"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/test/testutil"
)

const boundContainer = "/planes/radius/local/resourceGroups/g/providers/Applications.Core/containers/web"

func boundOptions(t *testing.T, caller dataaccess.Caller, mdp deployment.DeploymentProcessor) ctrl.Options {
	// The direct store has no expectations: any call fails the test.
	direct := database.NewMockClient(gomock.NewController(t))
	return ctrl.Options{
		DatabaseClient:         direct,
		DataAccess:             &dataaccess.Resolver{Mode: authz.ModeEnforce, Client: caller, Direct: direct},
		GetDeploymentProcessor: func() deployment.DeploymentProcessor { return mdp },
	}
}

func TestBoundControllersDenyWithoutHeldOperation(t *testing.T) {
	for _, tt := range []struct {
		name string
		new  func(ctrl.Options) (ctrl.Controller, error)
		op   string
	}{
		{"create or update", NewCreateOrUpdateResource, "APPLICATIONS.CORE/CONTAINERS|PUT"},
		{"delete", NewDeleteResource, "APPLICATIONS.CORE/CONTAINERS|DELETE"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			caller := &testutil.RecordingCaller{}
			mdp := deployment.NewMockDeploymentProcessor(gomock.NewController(t))
			c, err := tt.new(boundOptions(t, caller, mdp))
			require.NoError(t, err)

			_, err = c.Run(t.Context(), &ctrl.Request{ResourceID: boundContainer, OperationType: tt.op})
			var denied *authz.DeniedError
			require.ErrorAs(t, err, &denied)
			require.Empty(t, caller.Reads)
			require.Empty(t, caller.Saves)
			require.Empty(t, caller.Deletes)
		})
	}
}

func TestBoundCreateOrUpdateUsesHeldOperationAndETag(t *testing.T) {
	op := testutil.HeldOperation(boundContainer, "Applications.Core/containers/write")
	caller, err := testutil.NewRecordingCaller(t.Context(), map[string]any{boundContainer: map[string]any{"properties": map[string]any{"provisioningState": "Accepted"}}})
	require.NoError(t, err)
	etag := caller.ETag(t.Context(), boundContainer)
	mdp := deployment.NewMockDeploymentProcessor(gomock.NewController(t))
	mdp.EXPECT().Render(gomock.Any(), gomock.Any(), gomock.Any()).Return(renderers.RendererOutput{}, nil)
	mdp.EXPECT().Deploy(gomock.Any(), gomock.Any(), gomock.Any()).Return(rpv1.DeploymentOutput{}, nil)
	mdp.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	c, err := NewCreateOrUpdateResource(boundOptions(t, caller, mdp))
	require.NoError(t, err)

	_, err = c.Run(dataaccess.WithOperation(t.Context(), op), &ctrl.Request{
		ResourceID: boundContainer, OperationType: "APPLICATIONS.CORE/CONTAINERS|PUT",
	})
	require.NoError(t, err)
	require.Len(t, caller.Reads, 1)
	require.Equal(t, boundContainer, caller.Reads[0].Target)
	require.Len(t, caller.Saves, 1)
	require.Equal(t, op, caller.Saves[0].Operation)
	require.Equal(t, etag, caller.Saves[0].ETag)
	require.False(t, caller.Saves[0].CreateOnly)
}

func TestBoundDeleteUsesHeldOperation(t *testing.T) {
	op := testutil.HeldOperation(boundContainer, "Applications.Core/containers/write")
	caller, err := testutil.NewRecordingCaller(t.Context(), map[string]any{boundContainer: map[string]any{"properties": map[string]any{}}})
	require.NoError(t, err)
	mdp := deployment.NewMockDeploymentProcessor(gomock.NewController(t))
	mdp.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	c, err := NewDeleteResource(boundOptions(t, caller, mdp))
	require.NoError(t, err)

	_, err = c.Run(dataaccess.WithOperation(t.Context(), op), &ctrl.Request{
		ResourceID: boundContainer, OperationType: "APPLICATIONS.CORE/CONTAINERS|DELETE",
	})
	require.NoError(t, err)
	require.Len(t, caller.Deletes, 1)
	require.Equal(t, op, caller.Deletes[0].Operation)
	require.Equal(t, boundContainer, caller.Deletes[0].Target)
}
