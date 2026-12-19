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

package radius

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"uuid"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/proxy"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/trackedresource"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

const (
	apiVersion = "2025-01-01"
	location   = "global"
)

// The Run function is also tested by integration tests in the pkg/ucp/integrationtests/radius package.

func createController(t *testing.T) (*ProxyController, *database.MockClient, *mockUpdater, *mockRoundTripper, *statusmanager.MockStatusManager) {
	ctrl := gomock.NewController(t)
	databaseClient := database.NewMockClient(ctrl)
	statusManager := statusmanager.NewMockStatusManager(ctrl)

	roundTripper := mockRoundTripper{}

	p, err := NewProxyController(
		controller.Options{DatabaseClient: databaseClient, StatusManager: statusManager},
		&roundTripper,
		"http://localhost:1234")
	require.NoError(t, err)

	updater := mockUpdater{}

	pc := p.(*ProxyController)
	pc.updater = &updater

	return pc, databaseClient, &updater, &roundTripper, statusManager
}

func Test_Run(t *testing.T) {
	id := resources.MustParse("/planes/test/local/resourceGroups/test-rg/providers/Applications.Test/testResources/my-resource")

	resourceTypeID, err := datamodel.ResourceTypeIDFromResourceID(id)
	require.NoError(t, err)

	locationID, err := datamodel.ResourceProviderLocationIDFromResourceID(id, "global")
	require.NoError(t, err)

	plane := datamodel.RadiusPlane{
		Properties: datamodel.RadiusPlaneProperties{
			ResourceProviders: map[string]string{
				"Applications.Test": "https://localhost:1234",
			},
		},
	}
	resourceGroup := &datamodel.ResourceGroup{
		ID: id.RootScope(),
	}

	resourceTypeResource := &datamodel.ResourceType{
		Name:       "testResources",
		ID:         resourceTypeID.String(),
		Properties: datamodel.ResourceTypeProperties{},
	}

	locationResource := &datamodel.Location{
		Name: "global",
		ID:   locationID.String(),
		Properties: datamodel.LocationProperties{
			Address: new("https://localhost:1234"),
			ResourceTypes: map[string]datamodel.LocationResourceTypeConfiguration{
				"testResources": {
					APIVersions: map[string]datamodel.LocationAPIVersionConfiguration{
						"2025-01-01": {},
					},
				},
			},
		},
	}

	t.Run("failure (invalid resource ID)", func(t *testing.T) {
		p, _, _, _, _ := createController(t)

		svcContext := &v1.ARMRequestContext{
			APIVersion: apiVersion,
		}
		ctx := t.Context()
		ctx = v1.WithARMRequestContext(ctx, svcContext)

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Test//my-resource?api-version="+apiVersion, nil)

		expected := rest.NewBadRequestARMResponse(v1.ErrorResponse{
			Error: &v1.ErrorDetails{
				Code:    v1.CodeInvalid,
				Message: "the request URL does not contain a valid resource ID",
			},
		})

		response, err := p.Run(ctx, w, req.WithContext(ctx))
		require.NoError(t, err)
		require.Equal(t, expected, response)
	})

	t.Run("success (non-tracked)", func(t *testing.T) {
		p, databaseClient, _, roundTripper, _ := createController(t)

		svcContext := &v1.ARMRequestContext{
			APIVersion: apiVersion,
			ResourceID: id,
		}
		ctx := t.Context()
		ctx = v1.WithARMRequestContext(ctx, svcContext)

		w := httptest.NewRecorder()

		// Not a mutating request
		req := httptest.NewRequest(http.MethodGet, id.String()+"?api-version="+apiVersion, nil)

		databaseClient.EXPECT().
			Get(gomock.Any(), id.PlaneScope(), gomock.Any()).
			Return(&database.Object{Data: plane}, nil).Times(1)

		databaseClient.EXPECT().
			Get(gomock.Any(), resourceTypeID.String(), gomock.Any()).
			Return(&database.Object{Data: resourceTypeResource}, nil).Times(1)

		databaseClient.EXPECT().
			Get(gomock.Any(), id.RootScope(), gomock.Any()).
			Return(&database.Object{Data: resourceGroup}, nil).Times(1)

		databaseClient.EXPECT().
			Get(gomock.Any(), locationResource.ID).
			Return(&database.Object{Data: locationResource}, nil).Times(1)

		downstreamResponse := httptest.NewRecorder()
		downstreamResponse.WriteHeader(http.StatusOK)
		roundTripper.Response = downstreamResponse.Result()

		response, err := p.Run(ctx, w, req.WithContext(ctx))
		require.NoError(t, err)
		require.Nil(t, response)
	})

	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprintf("request binder (stop=%t)", stop), func(t *testing.T) {
			p, databaseClient, _, roundTripper, _ := createController(t)
			binder := &fakeBinder{}
			if stop {
				binder.response = rest.NewConflictResponse("denied")
			}
			WithRequestBinder(binder)(p)

			req := httptest.NewRequest(http.MethodGet, id.String()+"?api-version="+apiVersion, nil)
			ctx := v1.WithARMRequestContext(t.Context(), &v1.ARMRequestContext{APIVersion: apiVersion, ResourceID: id, OriginalURL: *req.URL})
			req.Header.Set("X-Test-Bind", "strip")

			databaseClient.EXPECT().Get(gomock.Any(), id.PlaneScope(), gomock.Any()).Return(&database.Object{Data: plane}, nil).Times(1)
			databaseClient.EXPECT().Get(gomock.Any(), resourceTypeID.String(), gomock.Any()).Return(&database.Object{Data: resourceTypeResource}, nil).Times(1)
			databaseClient.EXPECT().Get(gomock.Any(), id.RootScope(), gomock.Any()).Return(&database.Object{Data: resourceGroup}, nil).Times(1)
			databaseClient.EXPECT().Get(gomock.Any(), locationResource.ID).Return(&database.Object{Data: locationResource}, nil).Times(1)

			downstreamResponse := httptest.NewRecorder()
			downstreamResponse.WriteHeader(http.StatusOK)
			roundTripper.Response = downstreamResponse.Result()

			response, err := p.Run(ctx, httptest.NewRecorder(), req.WithContext(ctx))
			require.NoError(t, err)
			require.NotNil(t, binder.seen)
			require.Equal(t, "/planes/test/local/resourceGroups/test-rg/providers/Applications.Test/testResources/my-resource", binder.seen.URL.Path,
				"the binder sees the downstream request")
			require.Equal(t, id.String(), binder.escapedPath, "the binder sees the caller's escaped path")
			if stop {
				require.Equal(t, binder.response, response)
				require.Nil(t, roundTripper.Response.Request, "a binder response must stop forwarding")
				return
			}
			require.Nil(t, response)
			forwarded := roundTripper.Response.Request
			require.NotNil(t, forwarded)
			require.Equal(t, "bound", forwarded.Context().Value(bindKey{}))
			require.Empty(t, forwarded.Header.Get("X-Test-Bind"))
		})
	}

	t.Run("success (tracked terminal response)", func(t *testing.T) {
		p, databaseClient, updater, roundTripper, _ := createController(t)

		svcContext := &v1.ARMRequestContext{
			APIVersion: apiVersion,
			ResourceID: id,
		}
		ctx := t.Context()
		ctx = v1.WithARMRequestContext(ctx, svcContext)

		w := httptest.NewRecorder()

		// Mutating request that will complete synchronously
		req := httptest.NewRequest(http.MethodDelete, id.String()+"?api-version="+apiVersion, nil)

		databaseClient.EXPECT().
			Get(gomock.Any(), id.PlaneScope(), gomock.Any()).
			Return(&database.Object{Data: plane}, nil).Times(1)

		databaseClient.EXPECT().
			Get(gomock.Any(), resourceTypeID.String(), gomock.Any()).
			Return(&database.Object{Data: resourceTypeResource}, nil).Times(1)

		databaseClient.EXPECT().
			Get(gomock.Any(), id.RootScope(), gomock.Any()).
			Return(&database.Object{Data: resourceGroup}, nil).Times(1)

		databaseClient.EXPECT().
			Get(gomock.Any(), locationResource.ID).
			Return(&database.Object{Data: locationResource}, nil).Times(1)

		downstreamResponse := httptest.NewRecorder()
		downstreamResponse.WriteHeader(http.StatusOK)
		roundTripper.Response = downstreamResponse.Result()

		// Successful update
		updater.Result = nil

		response, err := p.Run(ctx, w, req.WithContext(ctx))
		require.NoError(t, err)
		require.Nil(t, response)
	})

	t.Run("success (fallback to async)", func(t *testing.T) {
		p, databaseClient, updater, roundTripper, statusManager := createController(t)

		svcContext := &v1.ARMRequestContext{
			APIVersion: apiVersion,
			ResourceID: id,
		}
		ctx := t.Context()
		ctx = v1.WithARMRequestContext(ctx, svcContext)

		w := httptest.NewRecorder()

		// Mutating request that will complete synchronously
		req := httptest.NewRequest(http.MethodDelete, id.String()+"?api-version="+apiVersion, nil)

		databaseClient.EXPECT().
			Get(gomock.Any(), id.PlaneScope(), gomock.Any()).
			Return(&database.Object{Data: plane}, nil).Times(1)

		databaseClient.EXPECT().
			Get(gomock.Any(), resourceTypeID.String(), gomock.Any()).
			Return(&database.Object{Data: resourceTypeResource}, nil).Times(1)

		databaseClient.EXPECT().
			Get(gomock.Any(), id.RootScope(), gomock.Any()).
			Return(&database.Object{Data: resourceGroup}, nil).Times(1)

		databaseClient.EXPECT().
			Get(gomock.Any(), locationResource.ID).
			Return(&database.Object{Data: locationResource}, nil).Times(1)

		// Tracking entry created. A new resource is resolved by reading the current ID, the legacy ID, and the current ID
		// again, and its entry is created only if no other writer created it since.
		databaseClient.EXPECT().
			Get(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil, &database.ErrNotFound{}).Times(3)
		databaseClient.EXPECT().
			Save(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, _ *database.Object, options ...database.SaveOptions) error {
				require.True(t, database.NewSaveConfig(options...).CreateOnly)
				return nil
			}).Times(1)

		downstreamResponse := httptest.NewRecorder()
		downstreamResponse.WriteHeader(http.StatusOK)
		roundTripper.Response = downstreamResponse.Result()

		// Contended update, fallback to async
		updater.Result = &trackedresource.InProgressErr{}

		statusManager.EXPECT().
			QueueAsyncOperation(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil).Times(1)

		response, err := p.Run(ctx, w, req.WithContext(ctx))
		require.NoError(t, err)
		require.Nil(t, response)
	})

	t.Run("success (fallback to async without workitem)", func(t *testing.T) {
		p, databaseClient, updater, roundTripper, _ := createController(t)

		svcContext := &v1.ARMRequestContext{
			APIVersion: apiVersion,
			ResourceID: id,
		}
		ctx := t.Context()
		ctx = v1.WithARMRequestContext(ctx, svcContext)

		w := httptest.NewRecorder()

		// Mutating request that will complete asynchronously
		req := httptest.NewRequest(http.MethodDelete, id.String()+"?api-version="+apiVersion, nil)

		databaseClient.EXPECT().
			Get(gomock.Any(), id.PlaneScope(), gomock.Any()).
			Return(&database.Object{Data: plane}, nil).Times(1)

		databaseClient.EXPECT().
			Get(gomock.Any(), resourceTypeID.String(), gomock.Any()).
			Return(&database.Object{Data: resourceTypeResource}, nil).Times(1)

		databaseClient.EXPECT().
			Get(gomock.Any(), id.RootScope(), gomock.Any()).
			Return(&database.Object{Data: resourceGroup}, nil).Times(1)

		databaseClient.EXPECT().
			Get(gomock.Any(), locationResource.ID).
			Return(&database.Object{Data: locationResource}, nil).Times(1)

		// Tracking entry created
		existingEntry := &database.Object{
			Data: &datamodel.GenericResource{
				AsyncProvisioningState: v1.ProvisioningStateAccepted,
			},
		}
		databaseClient.EXPECT().
			Get(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(existingEntry, nil).Times(1)
		databaseClient.EXPECT().
			Save(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil).Times(1)

		downstreamResponse := httptest.NewRecorder()
		downstreamResponse.WriteHeader(http.StatusAccepted)
		roundTripper.Response = downstreamResponse.Result()

		// Contended update, fallback to async
		updater.Result = &trackedresource.InProgressErr{}

		// No work item created, it was already in the queue.

		response, err := p.Run(ctx, w, req.WithContext(ctx))
		require.NoError(t, err)
		require.Nil(t, response)
	})

	t.Run("failure (validate downstream: not found)", func(t *testing.T) {
		p, databaseClient, _, _, _ := createController(t)

		svcContext := &v1.ARMRequestContext{
			APIVersion: apiVersion,
			ResourceID: id,
		}
		ctx := t.Context()
		ctx = v1.WithARMRequestContext(ctx, svcContext)

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, id.String()+"?api-version="+apiVersion, nil)

		databaseClient.EXPECT().
			Get(gomock.Any(), "/planes/"+id.PlaneNamespace(), gomock.Any()).
			Return(nil, &database.ErrNotFound{}).Times(1)

		expected := rest.NewNotFoundResponseWithCause(id, "plane \"/planes/test/local\" not found")

		response, err := p.Run(ctx, w, req)
		require.NoError(t, err)
		require.Equal(t, expected, response)
	})
}

func Test_Run_DebugHeaderLogsRedactSecrets(t *testing.T) {
	id := resources.MustParse("/planes/test/local/resourceGroups/test-rg/providers/Applications.Test/testResources/my-resource")
	resourceTypeID, err := datamodel.ResourceTypeIDFromResourceID(id)
	require.NoError(t, err)
	locationID, err := datamodel.ResourceProviderLocationIDFromResourceID(id, "global")
	require.NoError(t, err)

	plane := datamodel.RadiusPlane{Properties: datamodel.RadiusPlaneProperties{ResourceProviders: map[string]string{"Applications.Test": "https://localhost:1234"}}}
	resourceGroup := &datamodel.ResourceGroup{ID: id.RootScope()}
	resourceType := &datamodel.ResourceType{Name: "testResources", ID: resourceTypeID.String()}
	location := &datamodel.Location{
		Name: "global",
		ID:   locationID.String(),
		Properties: datamodel.LocationProperties{
			Address: new("https://localhost:1234"),
			ResourceTypes: map[string]datamodel.LocationResourceTypeConfiguration{
				"testResources": {APIVersions: map[string]datamodel.LocationAPIVersionConfiguration{apiVersion: {}}},
			},
		},
	}

	const proof = "winnerOnlyProofZ3VhcmQtdGhpcy1zZWNyZXQ"
	const token = "Bearer callback-token-secret"
	attempt := "v=2;attemptId=6f1c2f4e-8a63-4d55-9b1e-0f3a8c7d2e10;generation=3;proof=" + proof

	for _, name := range []string{execution.AttemptHeader, "x-radius-execution-attempt", "X-RADIUS-EXECUTION-ATTEMPT"} {
		t.Run(name, func(t *testing.T) {
			p, databaseClient, _, roundTripper, _ := createController(t)
			binder := &attemptBinder{}
			WithRequestBinder(binder)(p)

			req := httptest.NewRequest(http.MethodPut, id.String()+"?api-version="+apiVersion, nil)
			// Assign the map directly so the header keeps its non-canonical case.
			req.Header[name] = []string{attempt}
			req.Header["authorization"] = []string{token}

			var logs strings.Builder
			logger := funcr.New(func(prefix, args string) { logs.WriteString(args + "\n") }, funcr.Options{Verbosity: ucplog.LevelDebug})
			ctx := logr.NewContext(t.Context(), logger)
			ctx = v1.WithARMRequestContext(ctx, &v1.ARMRequestContext{APIVersion: apiVersion, ResourceID: id, OriginalURL: *req.URL})

			databaseClient.EXPECT().Get(gomock.Any(), id.PlaneScope(), gomock.Any()).Return(&database.Object{Data: plane}, nil).Times(1)
			databaseClient.EXPECT().Get(gomock.Any(), resourceTypeID.String(), gomock.Any()).Return(&database.Object{Data: resourceType}, nil).Times(1)
			databaseClient.EXPECT().Get(gomock.Any(), id.RootScope(), gomock.Any()).Return(&database.Object{Data: resourceGroup}, nil).Times(1)
			databaseClient.EXPECT().Get(gomock.Any(), location.ID).Return(&database.Object{Data: location}, nil).Times(1)

			downstream := httptest.NewRecorder()
			downstream.WriteHeader(http.StatusOK)
			roundTripper.Response = downstream.Result()

			_, err := p.Run(ctx, httptest.NewRecorder(), req.WithContext(ctx))
			require.NoError(t, err)
			require.True(t, binder.called, "the callback must reach the binder")

			output := logs.String()
			require.Contains(t, output, "incoming request header", "DEBUG header logs must be captured")
			require.Contains(t, output, "outgoing response header", "DEBUG header logs must be captured")
			require.Contains(t, strings.ToLower(output), strings.ToLower(execution.AttemptHeader), "the header name may be logged")
			require.NotContains(t, output, proof)
			require.NotContains(t, output, "callback-token-secret")
		})
	}
}

func Test_EnqueueTrackedResourceUpdate_LegacyEntry(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		state    v1.ProvisioningState
		conflict bool
	}{
		{"completed", v1.ProvisioningStateSucceeded, false},
		{"concurrent update", v1.ProvisioningStateSucceeded, true},
		{"already queued", v1.ProvisioningStateAccepted, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p, client, _, _, statusManager := createController(t)
			id := resources.MustParse("/planes/test/local/resourceGroups/test-rg/providers/Applications.Test/testResources/my-resource")
			legacyID := trackedresource.LegacyIDFor(id)
			request := &v1.ARMRequestContext{
				ResourceID:  id,
				OperationID: uuid.New(),
			}
			ctx := v1.WithARMRequestContext(t.Context(), request)
			entry := datamodel.GenericResourceFromID(id, legacyID)
			entry.AsyncProvisioningState = tt.state
			entry.Properties.APIVersion = apiVersion

			etags := []string{"first-etag"}
			if tt.conflict {
				etags = append(etags, "retry-etag")
			}
			var previous *gomock.Call
			for attempt, etag := range etags {
				// Every attempt resolves the tracking ID again: the current ID first, then the legacy ID.
				current := client.EXPECT().Get(gomock.Any(), trackedresource.IDFor(id).String()).Return(nil, &database.ErrNotFound{})
				if previous != nil {
					current.After(previous)
				}
				read := client.EXPECT().Get(gomock.Any(), legacyID.String()).
					Return(&database.Object{ID: legacyID.String(), ETag: etag, Data: entry}, nil).After(current.Call)
				previous = client.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, obj *database.Object, options ...database.SaveOptions) error {
						require.Equal(t, legacyID.String(), obj.ID)
						require.Equal(t, etag, database.NewSaveConfig(options...).ETag)
						saved := obj.Data.(*datamodel.GenericResource)
						require.Equal(t, legacyID.String(), saved.ID)
						require.Equal(t, id.String(), saved.Properties.ID)
						require.Equal(t, v1.ProvisioningStateAccepted, saved.AsyncProvisioningState)
						if tt.conflict && attempt == 0 {
							return &database.ErrConcurrency{}
						}
						return nil
					}).After(read)
			}
			if tt.state.IsTerminal() {
				statusManager.EXPECT().QueueAsyncOperation(gomock.Any(), gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, queued *v1.ARMRequestContext, _ statusmanager.QueueOperationOptions) error {
						require.Equal(t, legacyID, queued.ResourceID)
						require.Equal(t, request.OperationID, queued.OperationID)
						require.Equal(t, v1.OperationType{Type: legacyID.Type(), Method: datamodel.OperationProcess}, queued.OperationType)
						return nil
					}).After(previous)
			}
			require.NoError(t, p.EnqueueTrackedResourceUpdate(ctx, id, apiVersion))
			require.Equal(t, id, request.ResourceID, "queueing must not mutate the request context")
		})
	}
}

func Test_EnqueueTrackedResourceUpdate_FollowsMigratedEntry(t *testing.T) {
	t.Parallel()
	p, client, _, _, statusManager := createController(t)
	id := resources.MustParse("/planes/test/local/resourceGroups/test-rg/providers/Applications.Test/testResources/my-resource")
	currentID, legacyID := trackedresource.IDFor(id), trackedresource.LegacyIDFor(id)
	ctx := v1.WithARMRequestContext(t.Context(), &v1.ARMRequestContext{ResourceID: id, OperationID: uuid.New()})
	legacyEntry := datamodel.GenericResourceFromID(id, legacyID)
	legacyEntry.AsyncProvisioningState = v1.ProvisioningStateSucceeded
	currentEntry := datamodel.GenericResourceFromID(id, currentID)
	currentEntry.AsyncProvisioningState = v1.ProvisioningStateSucceeded

	// The first attempt resolves the legacy entry. The migration moves it before the save, so the save conflicts.
	first := client.EXPECT().Get(gomock.Any(), currentID.String()).Return(nil, &database.ErrNotFound{})
	legacyRead := client.EXPECT().Get(gomock.Any(), legacyID.String()).
		Return(&database.Object{ID: legacyID.String(), ETag: "legacy-etag", Data: legacyEntry}, nil).After(first.Call)
	conflict := client.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).Return(&database.ErrConcurrency{}).After(legacyRead)

	// The retry resolves the moved entry under its current ID; the legacy entry is never recreated.
	second := client.EXPECT().Get(gomock.Any(), currentID.String()).
		Return(&database.Object{ID: currentID.String(), ETag: "current-etag", Data: currentEntry}, nil).After(conflict)
	saved := client.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, obj *database.Object, options ...database.SaveOptions) error {
			require.Equal(t, currentID.String(), obj.ID)
			require.Equal(t, "current-etag", database.NewSaveConfig(options...).ETag)
			return nil
		}).After(second)
	statusManager.EXPECT().QueueAsyncOperation(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, queued *v1.ARMRequestContext, _ statusmanager.QueueOperationOptions) error {
			require.Equal(t, currentID, queued.ResourceID)
			return nil
		}).After(saved)

	require.NoError(t, p.EnqueueTrackedResourceUpdate(ctx, id, apiVersion))
}

func Test_EnqueueTrackedResourceUpdate_CreatedConcurrently(t *testing.T) {
	t.Parallel()
	p, client, _, _, _ := createController(t)
	id := resources.MustParse("/planes/test/local/resourceGroups/test-rg/providers/Applications.Test/testResources/my-resource")
	currentID, legacyID := trackedresource.IDFor(id), trackedresource.LegacyIDFor(id)
	ctx := v1.WithARMRequestContext(t.Context(), &v1.ARMRequestContext{ResourceID: id, OperationID: uuid.New()})
	queued := datamodel.GenericResourceFromID(id, currentID)
	queued.AsyncProvisioningState = v1.ProvisioningStateAccepted

	// No entry exists, so the first attempt creates one. Another request creates it first and queues an operation, so
	// the create fails instead of overwriting that entry.
	first := client.EXPECT().Get(gomock.Any(), currentID.String()).Return(nil, &database.ErrNotFound{})
	legacyRead := client.EXPECT().Get(gomock.Any(), legacyID.String()).Return(nil, &database.ErrNotFound{}).After(first.Call)
	recheck := client.EXPECT().Get(gomock.Any(), currentID.String()).Return(nil, &database.ErrNotFound{}).After(legacyRead)
	created := client.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, obj *database.Object, options ...database.SaveOptions) error {
			require.Equal(t, currentID.String(), obj.ID)
			require.True(t, database.NewSaveConfig(options...).CreateOnly)
			return &database.ErrConcurrency{}
		}).After(recheck)

	// The retry updates the entry the other request created. Its operation is already queued, so none is queued again.
	second := client.EXPECT().Get(gomock.Any(), currentID.String()).
		Return(&database.Object{ID: currentID.String(), ETag: "queued-etag", Data: queued}, nil).After(created)
	client.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, obj *database.Object, options ...database.SaveOptions) error {
			config := database.NewSaveConfig(options...)
			require.False(t, config.CreateOnly)
			require.Equal(t, "queued-etag", config.ETag)
			require.Equal(t, v1.ProvisioningStateAccepted, obj.Data.(*datamodel.GenericResource).AsyncProvisioningState)
			return nil
		}).After(second)

	require.NoError(t, p.EnqueueTrackedResourceUpdate(ctx, id, apiVersion))
}

func Test_EnqueueTrackedResourceUpdate_LookupError(t *testing.T) {
	t.Parallel()
	for _, legacy := range []bool{false, true} {
		name := "current"
		if legacy {
			name = "legacy"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, client, _, _, _ := createController(t)
			id := resources.MustParse("/planes/test/local/resourceGroups/test-rg/providers/Applications.Test/testResources/my-resource")
			failure := errors.New("database unavailable")
			if legacy {
				first := client.EXPECT().Get(gomock.Any(), trackedresource.IDFor(id).String()).Return(nil, &database.ErrNotFound{})
				client.EXPECT().Get(gomock.Any(), trackedresource.LegacyIDFor(id).String()).Return(nil, failure).After(first.Call)
			} else {
				client.EXPECT().Get(gomock.Any(), trackedresource.IDFor(id).String()).Return(nil, failure)
			}
			require.ErrorIs(t, p.EnqueueTrackedResourceUpdate(t.Context(), id, apiVersion), failure)
		})
	}
}

func Test_ProxyController_PrepareProxyRequest(t *testing.T) {
	downstream := "http://localhost:7443"
	relativePath := "/planes/radius/local/resourceGroups/test-group/providers/System.TestRP"
	t.Run("success (http)", func(t *testing.T) {
		originalURL, err := url.Parse("http://localhost:9443/path/base/planes/radius/local/resourceGroups/test-group/providers/System.TestRP?test=yes")
		require.NoError(t, err)
		originalReq := &http.Request{
			Host:   originalURL.Host,
			Header: http.Header{"Copied": []string{"yes"}},
			TLS:    nil,
			URL:    originalURL}

		p, _, _, _, _ := createController(t)
		proxyReq, err := p.PrepareProxyRequest(t.Context(), originalReq, downstream, relativePath)
		require.NoError(t, err)
		require.NotNil(t, proxyReq)

		require.Equal(t, "http://localhost:7443/planes/radius/local/resourceGroups/test-group/providers/System.TestRP?test=yes", proxyReq.URL.String())
		require.Equal(t, "http", proxyReq.Header.Get("X-Forwarded-Proto"))
		require.Equal(t, "http://localhost:9443/path/base/planes/radius/local/resourceGroups/test-group/providers/System.TestRP?test=yes", proxyReq.Header.Get("Referer"))
		require.Equal(t, "yes", proxyReq.Header.Get("Copied"))
	})

	t.Run("success (http)", func(t *testing.T) {
		originalURL, err := url.Parse("http://localhost:9443/path/base/planes/radius/local/resourceGroups/test-group/providers/System.TestRP?test=yes")
		require.NoError(t, err)
		originalReq := &http.Request{
			Host:   originalURL.Host,
			Header: http.Header{"Copied": []string{"yes"}},
			TLS:    &tls.ConnectionState{},
			URL:    originalURL}

		p, _, _, _, _ := createController(t)
		proxyReq, err := p.PrepareProxyRequest(t.Context(), originalReq, downstream, relativePath)
		require.NoError(t, err)
		require.NotNil(t, proxyReq)

		require.Equal(t, "http://localhost:7443/planes/radius/local/resourceGroups/test-group/providers/System.TestRP?test=yes", proxyReq.URL.String())
		require.Equal(t, "https", proxyReq.Header.Get("X-Forwarded-Proto"))
		require.Equal(t, "https://localhost:9443/path/base/planes/radius/local/resourceGroups/test-group/providers/System.TestRP?test=yes", proxyReq.Header.Get("Referer"))
		require.Equal(t, "yes", proxyReq.Header.Get("Copied"))
	})

	t.Run("preserves the live trailer map", func(t *testing.T) {
		// A trailer's values only exist once the request body reaches EOF, and Request.Clone
		// deep-copies Trailer, so the clone would carry the announced key with an empty value.
		// The clone has to point back at the inbound request's own map, and carry it on the
		// context for the RoundTripper that finally sends the request.
		originalURL, err := url.Parse("http://localhost:9443/path/base/planes/radius/local/resourceGroups/test-group/providers/System.TestRP")
		require.NoError(t, err)
		originalReq := &http.Request{
			Host:    originalURL.Host,
			Header:  http.Header{},
			Trailer: http.Header{"X-Safe": nil},
			URL:     originalURL}

		p, _, _, _, _ := createController(t)
		proxyReq, err := p.PrepareProxyRequest(t.Context(), originalReq, downstream, relativePath)
		require.NoError(t, err)
		require.NotNil(t, proxyReq)

		// The server fills the inbound map in when the body hits EOF, which is after this call.
		originalReq.Trailer.Set("X-Safe", "v1")
		require.Equal(t, "v1", proxyReq.Trailer.Get("X-Safe"), "the clone must share the inbound trailer map")
		require.Equal(t, "v1", proxy.LiveTrailer(proxyReq.Context()).Get("X-Safe"), "the live map must reach the transport through the context")
	})

	t.Run("no trailer announced", func(t *testing.T) {
		originalURL, err := url.Parse("http://localhost:9443/path/base/planes/radius/local/resourceGroups/test-group/providers/System.TestRP")
		require.NoError(t, err)
		originalReq := &http.Request{Host: originalURL.Host, Header: http.Header{}, URL: originalURL}

		p, _, _, _, _ := createController(t)
		proxyReq, err := p.PrepareProxyRequest(t.Context(), originalReq, downstream, relativePath)
		require.NoError(t, err)
		require.Nil(t, proxyReq.Trailer)
		require.Nil(t, proxy.LiveTrailer(proxyReq.Context()))
	})

	t.Run("invalid downstream URL", func(t *testing.T) {
		originalReq := &http.Request{Header: http.Header{}, URL: &url.URL{}}

		p, _, _, _, _ := createController(t)
		proxyReq, err := p.PrepareProxyRequest(t.Context(), originalReq, "\ninvalid", relativePath)
		require.Error(t, err)
		require.Equal(t, "failed to parse downstream URL: parse \"\\ninvalid\": net/url: invalid control character in URL", err.Error())
		require.Nil(t, proxyReq)
	})
}

func TestProxyController_InternalAsyncOperationOrigin(t *testing.T) {
	const pathBase = "/apis/api.ucp.dev/v1alpha3"
	const namespace = "Microsoft.Resources"
	for _, scheme := range []string{"https", "http"} {
		t.Run(scheme, func(t *testing.T) {
			id := resources.MustParse("/planes/radius/local/resourceGroups/app/providers/" + namespace + "/deployments/nested")
			original := httptest.NewRequest(http.MethodPut, pathBase+id.String()+"?api-version="+apiVersion, nil)
			original.Host = "ucp.radius-system.svc:9444"
			if scheme == "https" {
				original.TLS = &tls.ConnectionState{}
			}
			p, _, _, _, _ := createController(t)
			downstream, err := p.PrepareProxyRequest(t.Context(), original, "http://downstream:6443", id.String())
			require.NoError(t, err)
			require.Equal(t, scheme+"://"+original.Host+original.URL.String(), downstream.Header.Get("Referer"))

			for _, request := range []*http.Request{original, downstream} {
				response := rest.NewAsyncOperationResponse(nil, location, http.StatusAccepted, id, uuid.Nil(), apiVersion, "", "")
				recorder := httptest.NewRecorder()
				require.NoError(t, response.Apply(t.Context(), recorder, request))
				for _, header := range []struct{ name, segment string }{
					{"Location", "operationResults"}, {"Azure-AsyncOperation", "operationStatuses"},
				} {
					expected := fmt.Sprintf("%s://%s%s/planes/radius/local/providers/%s/locations/%s/%s/%s?api-version=%s",
						scheme, original.Host, pathBase, namespace, location, header.segment, uuid.Nil(), apiVersion)
					require.Equal(t, expected, recorder.Header().Get(header.name))
				}
			}

			// External RPs and DE can return their own origin; the proxy must restore the incoming internal origin.
			response := &http.Response{StatusCode: http.StatusAccepted, Request: downstream, Header: http.Header{
				"Location":             {"https://ucp.radius-system.svc:443" + id.String() + "/result?api-version=" + apiVersion},
				"Azure-Asyncoperation": {"http://bicep-de:6443" + id.String() + "/status?api-version=" + apiVersion},
			}}
			require.NoError(t, proxy.ProcessAsyncOperationHeaders(response))
			require.Equal(t, scheme+"://"+original.Host+pathBase+id.String()+"/result?api-version="+apiVersion, response.Header.Get("Location"))
			require.Equal(t, scheme+"://"+original.Host+pathBase+id.String()+"/status?api-version="+apiVersion, response.Header.Get("Azure-AsyncOperation"))
		})
	}
}

type mockUpdater struct {
	Result error
}

func (u *mockUpdater) Update(ctx context.Context, downstreamURL string, originalID resources.ID, version string) error {
	return u.Result
}

type mockRoundTripper struct {
	Response *http.Response
	Err      error
}

func (rt *mockRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	if rt.Response != nil {
		rt.Response.Request = r
	}
	return rt.Response, rt.Err
}

type bindKey struct{}

type fakeBinder struct {
	response    rest.Response
	seen        *http.Request
	escapedPath string
}

func (b *fakeBinder) BindProxyRequest(req *http.Request, escapedPath string) (*http.Request, rest.Response) {
	b.seen = req
	b.escapedPath = escapedPath
	if b.response != nil {
		return nil, b.response
	}
	req.Header.Del("X-Test-Bind")
	return req.WithContext(context.WithValue(req.Context(), bindKey{}, "bound")), nil
}

// attemptBinder removes the attempt header from the forwarded request, as the
// execution binder does, after the controller has logged the inbound headers.
type attemptBinder struct {
	called bool
}

func (b *attemptBinder) BindProxyRequest(req *http.Request, _ string) (*http.Request, rest.Response) {
	b.called = true
	for name := range req.Header {
		if strings.EqualFold(name, execution.AttemptHeader) {
			delete(req.Header, name)
		}
	}
	return req, nil
}
