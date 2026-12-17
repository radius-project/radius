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

const (
	testGroup   = "/planes/radius/local/resourceGroups/test/providers/"
	testEnvID   = testGroup + "Radius.Core/environments/demo"
	testAppID   = testGroup + "Radius.Core/applications/test"
	testVersion = "2025-08-01-preview"
)

type delegationExample struct {
	owner, sourceType, targetField string
	selector                       corerp.DelegationCondition
	execute                        func([]recipes.IncomingReference) *recipes.RecipeOutput
	calls                          int
}

// Exercise the real HTTP converters, admission, async controller and UCP tracking updater.
// The queue is drained synchronously; schema discovery and the native recipe are local fakes.
func runDelegationExample(t *testing.T, example delegationExample) (func(string, string, map[string]any) map[string]any, func(string) bool) {
	t.Helper()
	ctx := t.Context()
	options := testOptions(t)
	store, err := options.DatabaseProvider.GetClient(ctx)
	require.NoError(t, err)
	for _, id := range []string{testEnvID, testAppID} {
		require.NoError(t, store.Save(ctx, &database.Object{ID: id, Data: &v1.BaseResource{ID: id, InstanceID: id + "-instance"}}))
	}
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"test","properties":{"capabilities":[],"schema":{"type":"object","properties":{
			"environment":{"type":"string"},"application":{"type":"string"},"` + example.selector.Property + `":{"type":"string"},
			"` + example.targetField + `":{"type":"string","x-radius-resource-reference":"` + example.selector.DelegatesTo + `"},
			"event":{"type":"string"},"subscriptionId":{"type":"string","readOnly":true},
			"endpoint":{"type":"string","readOnly":true},"status":{"type":"object","readOnly":true}
		}}}}`))
	}))
	t.Cleanup(discovery.Close)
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
		if strings.EqualFold(m.ResourceID, example.owner) {
			return &recipes.EnvironmentDefinition{Driver: "bicep", AcceptsDelegationFrom: []string{example.sourceType}}, nil
		}
		return &recipes.EnvironmentDefinition{Driver: "bicep", DelegateWhen: &example.selector}, nil
	}).AnyTimes()
	eng := engine.NewMockEngine(ctrl)
	eng.EXPECT().Execute(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, opts engine.ExecuteOptions) (*recipes.RecipeOutput, error) {
		require.True(t, strings.EqualFold(example.owner, opts.Recipe.ResourceID))
		require.NotNil(t, opts.Recipe.IncomingReferences)
		return example.execute(opts.Recipe.IncomingReferences), nil
	}).Times(example.calls)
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
	}).Times(example.calls)
	server, err := NewService(options).initialize(ctx)
	require.NoError(t, err)
	rp := httptest.NewServer(server.Handler)
	t.Cleanup(rp.Close)
	updater := trackedresource.NewUpdater(store, rp.Client())
	send := func(method, id string, properties map[string]any) map[string]any {
		t.Helper()
		input, err := json.Marshal(map[string]any{"properties": properties})
		require.NoError(t, err)
		r := httptest.NewRequest(method, id+"?api-version="+testVersion, bytes.NewReader(input))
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
	tracked := func(resourceID string) bool {
		t.Helper()
		id := resources.MustParse(resourceID)
		require.NoError(t, updater.Update(ctx, rp.URL, id, testVersion))
		_, entry, err := trackedresource.ResolveTrackingEntry(ctx, store, id)
		require.NoError(t, err)
		return entry != nil
	}
	return send, tracked
}

func TestConditionalDelegationPublicationAndTracking(t *testing.T) {
	t.Parallel()
	const owner, route = testGroup + "Test.Compute/containers/owner", testGroup + "Test.Compute/routes/tcp"
	var sizes []int
	send, tracked := runDelegationExample(t, delegationExample{
		owner: owner, sourceType: "Test.Compute/routes", targetField: "target", calls: 3,
		selector: corerp.DelegationCondition{Property: "kind", Equals: "TCP", DelegatesTo: "Test.Compute/containers"},
		execute: func(incoming []recipes.IncomingReference) *recipes.RecipeOutput {
			sizes = append(sizes, len(incoming))
			out := &recipes.RecipeOutput{Resources: []string{"/planes/kubernetes/local/namespaces/test/providers/core/Service/owner"}}
			for _, ref := range incoming {
				out.DelegatedOutputs = append(out.DelegatedOutputs, recipes.DelegatedOutput{
					ID: ref.ID, Revision: ref.Revision, Values: map[string]any{"endpoint": "private"},
				})
			}
			return out
		},
	})
	props := map[string]any{"environment": testEnvID, "application": testAppID, "kind": "TCP", "target": owner}
	send(http.MethodPut, owner, map[string]any{"environment": testEnvID, "application": testAppID, "__radiusDelegatingResources": []any{
		map[string]any{"id": route, "type": "Test.Compute/routes", "apiVersion": testVersion, "properties": props},
	}})
	status := send(http.MethodGet, owner, nil)["status"].(map[string]any)
	receipt := send(http.MethodPut, route, map[string]any{"__radiusDelegationRevision": status["delegationRevision"]})
	require.Equal(t, "private", receipt["endpoint"])
	require.Equal(t, []int{1}, sizes, "publication must not enqueue another recipe")
	require.True(t, tracked(route))
	send(http.MethodPut, route, props)
	send(http.MethodDelete, route, nil)
	require.Equal(t, []int{1, 1, 0}, sizes)
	require.False(t, tracked(route))
	require.Empty(t, send(http.MethodGet, owner, nil)["status"].(map[string]any)["delegatedResources"])
}

func TestBucketNotificationsReplaceOneConfiguration(t *testing.T) {
	t.Parallel()
	const bucket = testGroup + "Test.Storage/buckets/images"
	const sourceType = "Test.Storage/notifications"
	const created, removed = testGroup + sourceType + "/created", testGroup + sourceType + "/removed"
	var configurations [][]string
	send, tracked := runDelegationExample(t, delegationExample{
		owner: bucket, sourceType: sourceType, targetField: "bucket", calls: 3,
		selector: corerp.DelegationCondition{Property: "mode", Equals: "embedded", DelegatesTo: "Test.Storage/buckets"},
		execute: func(incoming []recipes.IncomingReference) *recipes.RecipeOutput {
			out := &recipes.RecipeOutput{Resources: []string{"/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/AWS.S3/Bucket/images"}}
			events := []string{}
			for _, ref := range incoming {
				event := ref.Properties["event"].(string)
				events = append(events, event)
				out.DelegatedOutputs = append(out.DelegatedOutputs, recipes.DelegatedOutput{
					ID: ref.ID, Revision: ref.Revision, Values: map[string]any{"subscriptionId": "images-" + event},
				})
			}
			configurations = append(configurations, events)
			return out
		},
	})
	notification := func(id, event string) map[string]any {
		return map[string]any{"id": id, "type": sourceType, "apiVersion": testVersion, "properties": map[string]any{
			"environment": testEnvID, "application": testAppID, "mode": "embedded", "bucket": bucket, "event": event,
		}}
	}
	send(http.MethodPut, bucket, map[string]any{
		"environment": testEnvID, "application": testAppID,
		"__radiusDelegatingResources": []any{notification(removed, "ObjectRemoved"), notification(created, "ObjectCreated")},
	})
	status := send(http.MethodGet, bucket, nil)["status"].(map[string]any)
	require.Len(t, status["outputResources"], 1)
	for id, event := range map[string]string{created: "ObjectCreated", removed: "ObjectRemoved"} {
		receipt := send(http.MethodPut, id, map[string]any{"__radiusDelegationRevision": status["delegationRevision"]})
		require.Equal(t, "images-"+event, receipt["subscriptionId"])
		require.Empty(t, receipt["status"].(map[string]any)["outputResources"])
		require.True(t, tracked(id))
	}
	require.Equal(t, [][]string{{"ObjectCreated", "ObjectRemoved"}}, configurations)
	send(http.MethodDelete, created, nil)
	require.False(t, tracked(created))
	require.Equal(t, "images-ObjectRemoved", send(http.MethodGet, removed, nil)["subscriptionId"])
	send(http.MethodDelete, removed, nil)
	require.False(t, tracked(removed))
	require.Equal(t, [][]string{{"ObjectCreated", "ObjectRemoved"}, {"ObjectRemoved"}, {}}, configurations)
	require.Empty(t, send(http.MethodGet, bucket, nil)["status"].(map[string]any)["delegatedResources"])
}
