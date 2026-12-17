// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package frontend

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	async "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	sm "github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	"github.com/radius-project/radius/pkg/components/database"
	corerp "github.com/radius-project/radius/pkg/corerp/datamodel"
	backend "github.com/radius-project/radius/pkg/dynamicrp/backend/controller"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/recipes/configloader"
	"github.com/radius-project/radius/pkg/recipes/engine"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/trackedresource"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// Exercise the real HTTP converters, admission, async controller and UCP tracking updater.
// The queue is drained synchronously; schema discovery and the native recipe are local fakes.
func TestConditionalDelegationPublicationAndTracking(t *testing.T) {
	t.Parallel()
	const prefix = "/planes/radius/local/resourceGroups/test/providers/"
	const env, app = prefix + "Radius.Core/environments/demo", prefix + "Radius.Core/applications/test"
	const owner, route = prefix + "Test.Compute/containers/owner", prefix + "Test.Compute/routes/tcp"
	const version = "2025-08-01-preview"
	ctx := t.Context()
	options := testOptions(t)
	store, err := options.DatabaseProvider.GetClient(ctx)
	require.NoError(t, err)
	for _, id := range []string{env, app} {
		require.NoError(t, store.Save(ctx, &database.Object{ID: id, Data: &v1.BaseResource{ID: id, InstanceID: id + "-instance"}}))
	}
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"test","properties":{"capabilities":[],"schema":{"type":"object","properties":{
			"environment":{"type":"string"},"application":{"type":"string"},"kind":{"type":"string"},
			"target":{"type":"string","x-radius-resource-reference":"Test.Compute/containers"},
			"endpoint":{"type":"string","readOnly":true},"status":{"type":"object","readOnly":true}
		}}}}`))
	}))
	defer discovery.Close()
	options.UCP, err = sdk.NewDirectConnection(discovery.URL)
	require.NoError(t, err)
	ucp, err := v20231001preview.NewClientFactory(&aztoken.AnonymousCredential{}, sdk.NewClientOptions(options.UCP))
	require.NoError(t, err)
	kube, err := options.KubernetesProvider.RuntimeClient()
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	loader := configloader.NewMockConfigurationLoader(ctrl)
	options.Recipes.ConfigurationLoader = loader
	loader.EXPECT().LoadConfiguration(gomock.Any(), gomock.Any()).Return(&recipes.Configuration{}, nil).AnyTimes()
	loader.EXPECT().LoadRecipe(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, m *recipes.ResourceMetadata) (*recipes.EnvironmentDefinition, error) {
		if strings.EqualFold(m.ResourceID, owner) {
			return &recipes.EnvironmentDefinition{Driver: "bicep", AcceptsDelegationFrom: []string{"Test.Compute/routes"}}, nil
		}
		return &recipes.EnvironmentDefinition{Driver: "bicep", DelegateWhen: &corerp.DelegationCondition{
			Property: "kind", Equals: "TCP", DelegatesTo: "Test.Compute/containers",
		}}, nil
	}).AnyTimes()
	eng := engine.NewMockEngine(ctrl)
	var sizes []int
	eng.EXPECT().Execute(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, opts engine.ExecuteOptions) (*recipes.RecipeOutput, error) {
		require.True(t, strings.EqualFold(owner, opts.Recipe.ResourceID))
		require.NotNil(t, opts.Recipe.IncomingReferences)
		sizes = append(sizes, len(opts.Recipe.IncomingReferences))
		out := &recipes.RecipeOutput{Resources: []string{"/planes/kubernetes/local/namespaces/test/providers/core/Service/owner"}}
		for _, ref := range opts.Recipe.IncomingReferences {
			out.DelegatedOutputs = append(out.DelegatedOutputs, recipes.DelegatedOutput{
				ID: ref.ID, Revision: ref.Revision, Values: map[string]any{"endpoint": "private"},
			})
		}
		return out, nil
	}).Times(3)
	worker, err := backend.NewDynamicResourceController(async.Options{DatabaseClient: store, KubeClient: kube}, ucp, nil, eng, loader)
	require.NoError(t, err)
	queue := sm.NewMockStatusManager(ctrl)
	options.StatusManager = queue
	queue.EXPECT().QueueAsyncOperation(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, req *v1.ARMRequestContext, _ sm.QueueOperationOptions) error {
		result, err := worker.Run(ctx, &async.Request{ResourceID: req.ResourceID.String(), APIVersion: req.APIVersion,
			OperationID: req.OperationID, OperationType: req.OperationType.String()})
		require.NoError(t, err)
		require.Nil(t, result.Error)
		return nil
	}).Times(3)
	server, err := NewService(options).initialize(ctx)
	require.NoError(t, err)
	rp := httptest.NewServer(server.Handler)
	defer rp.Close()
	updater := trackedresource.NewUpdater(store, rp.Client())
	send := func(method, id string, properties map[string]any) map[string]any {
		t.Helper()
		input, err := json.Marshal(map[string]any{"properties": properties})
		require.NoError(t, err)
		r := httptest.NewRequest(method, id+"?api-version="+version, bytes.NewReader(input))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.Handler.ServeHTTP(w, r)
		require.True(t, w.Code >= 200 && w.Code < 300, "%s %s: %s", method, id, w.Body.String())
		var body struct{ Properties map[string]any }
		if w.Body.Len() > 0 {
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		}
		return body.Properties
	}
	props := map[string]any{"environment": env, "application": app, "kind": "TCP", "target": owner}
	send(http.MethodPut, owner, map[string]any{"environment": env, "application": app, "__radiusDelegatingResources": []any{
		map[string]any{"id": route, "type": "Test.Compute/routes", "apiVersion": version, "properties": props},
	}})
	status := send(http.MethodGet, owner, nil)["status"].(map[string]any)
	receipt := send(http.MethodPut, route, map[string]any{"__radiusDelegationRevision": status["delegationRevision"]})
	require.Equal(t, "private", receipt["endpoint"])
	require.Equal(t, []int{1}, sizes, "publication must not enqueue another recipe")
	id := resources.MustParse(route)
	require.NoError(t, updater.Update(ctx, rp.URL, id, version))
	_, entry, err := trackedresource.ResolveTrackingEntry(ctx, store, id)
	require.NoError(t, err)
	require.NotNil(t, entry)
	send(http.MethodPut, route, props)
	send(http.MethodDelete, route, nil)
	require.Equal(t, []int{1, 1, 0}, sizes)
	require.NoError(t, updater.Update(ctx, rp.URL, id, version))
	_, entry, err = trackedresource.ResolveTrackingEntry(ctx, store, id)
	require.NoError(t, err)
	require.Nil(t, entry)
	require.Empty(t, send(http.MethodGet, owner, nil)["status"].(map[string]any)["delegatedResources"])
}
