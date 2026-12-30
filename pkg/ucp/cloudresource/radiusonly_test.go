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

package cloudresource

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/armrpc/rpctest"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// settingHandler records the properties and the Radius-only ones of each call.
type settingHandler struct {
	*testHandler
	sent, settings map[string]map[string]any
}

func (h *settingHandler) Create(ctx context.Context, request CreateRequest) (Started, error) {
	h.sent["create"], h.settings["create"] = request.Properties, RadiusOnly(ctx)
	return h.testHandler.Create(ctx, request)
}

func (h *settingHandler) Update(ctx context.Context, request UpdateRequest) (Started, error) {
	h.sent["update"], h.settings["update"] = request.Desired, RadiusOnly(ctx)
	h.exists[request.Identifier] = request.Desired
	return Started{Token: "op-1"}, nil
}

func (h *settingHandler) Delete(ctx context.Context, _ Scope, _ string) (Started, error) {
	h.settings["delete"] = RadiusOnly(ctx)
	return Started{Token: "op-1"}, nil
}

// A Radius-only property reaches the handler apart from the cloud's properties, also on a delete, and setting, changing,
// or dropping one changes nothing in the cloud.
func TestEngine_RadiusOnlyProperties(t *testing.T) {
	h := &settingHandler{testHandler: &testHandler{exists: map[string]map[string]any{}}, sent: map[string]map[string]any{}, settings: map[string]map[string]any{}}
	h.done.Store(true)
	schema := &Schema{
		TypeName:             "GCP.Test/Widget",
		Properties:           map[string]any{"name": map[string]any{"type": "string"}, "size": map[string]any{"type": "string"}, "force": map[string]any{"type": "boolean"}},
		PrimaryIdentifier:    []string{"/properties/name"},
		RadiusOnlyProperties: []string{"/properties/force"},
	}
	require.NoError(t, schema.Validate())
	registry, err := NewRegistry(&Type{Schema: schema, Handler: h})
	require.NoError(t, err)
	plane := &Plane{Type: "gcp", DisplayName: "GCP", ScopeSegments: []string{"projects", "locations"}, Registry: registry}
	db, sm := inmemory.NewClient(), &queued{}
	e := NewEngine(plane, db, sm, "")
	finish := func(method v1.OperationMethod) {
		request := &ctrl.Request{ResourceID: testID, OperationID: sm.ops[len(sm.ops)-1].OperationID}
		_, err := NewWorker(ctrl.Options{DatabaseClient: db}, func(context.Context, string) *Plane { return plane }, method).Run(t.Context(), request)
		require.NoError(t, err)
	}

	w := put(t, e, `{"properties": {"name": "w1", "size": "small", "force": false}}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	finish(v1.OperationPut)
	require.Equal(t, map[string]any{"name": "w1", "size": "small"}, h.sent["create"])
	require.Equal(t, map[string]any{"force": false}, h.settings["create"])

	for _, template := range []string{
		`{"properties": {"name": "w1", "size": "small", "force": false}}`,
		`{"properties": {"name": "w1", "size": "small", "force": true}}`,
		`{"properties": {"name": "w1", "size": "small"}}`,
	} {
		w = put(t, e, template)
		require.Equal(t, http.StatusOK, w.Code, "%s: %s", template, w.Body.String())
	}
	require.Empty(t, h.sent["update"])

	w = put(t, e, `{"properties": {"name": "w1", "size": "large", "force": true}}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	finish(v1.OperationPut)
	require.Equal(t, map[string]any{"name": "w1", "size": "large"}, h.sent["update"])
	require.Equal(t, map[string]any{"force": true}, h.settings["update"])

	req := httptest.NewRequest(http.MethodDelete, testID, nil)
	req.Header.Set(sdkclients.AWSResourceOwnerHeader, "owner")
	req = req.WithContext(rpctest.NewARMRequestContext(req))
	_, err = e.Delete(req.Context(), req)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"force": true}, h.settings["delete"])
	id, err := resources.ParseResource(testID)
	require.NoError(t, err)
	rec, _, err := NewStore(db).Get(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, OperationDelete, rec.Properties.PendingOperation)
}
