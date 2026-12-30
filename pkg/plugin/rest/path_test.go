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

package rest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// regionScope is a scope with a location, which a type's defaults can take.
var regionScope = cloudresource.Scope{PlaneType: "gcp", PlaneName: "gcp", Segments: []resources.ScopeSegment{{Type: "projects", Name: "p"}, {Type: "locations", Name: "us-central1"}}}

func newHandlerFor(t *testing.T, s *Schema, replies map[string][]reply) (*Handler, *fakeAPI) {
	t.Helper()
	fake := &fakeAPI{replies: replies, bodies: map[string][]map[string]any{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	s.TypeName = "GCP.Test/Widget"
	require.NoError(t, s.Validate())
	return NewHandler(s, &Client{Endpoint: server.URL, Auth: func(context.Context) (string, string, error) { return "Authorization", "token", nil }}), fake
}

func Test_Parents_AreInThePathAndNotTheBody(t *testing.T) {
	t.Parallel()
	s := &Schema{API: API{
		Host: "bigquery.googleapis.com", ResourcePath: "projects/{project}/datasets/{dataset}/tables/{name}", CollectionPath: "projects/{project}/datasets/{dataset}/tables",
		NameField: "tableReference.tableId", Body: map[string]string{"tableReference.datasetId": "{dataset}"},
	}}
	s.PrimaryIdentifier = []string{"/properties/dataset", "/properties/name"}
	stored := map[string]any{"tableReference": map[string]any{"datasetId": "d", "tableId": "t"}, "description": "x"}
	h, fake := newHandlerFor(t, s, map[string][]reply{
		"POST /projects/p/datasets/d/tables":  {{200, stored}},
		"GET /projects/p/datasets/d/tables/t": {{200, stored}},
	})
	properties := map[string]any{"dataset": "d", "name": "t", "description": "x"}

	_, err := h.Create(context.Background(), cloudresource.CreateRequest{Scope: testScope, Identifier: "d|t", Properties: properties})
	require.NoError(t, err)
	require.Equal(t, stored, fake.bodies["POST /projects/p/datasets/d/tables"][0])

	read, err := h.Read(context.Background(), testScope, "d|t")
	require.NoError(t, err)
	require.Equal(t, "d", read["dataset"])
	require.Equal(t, "t", read["name"])
}

func Test_Create_WrapsTheResource(t *testing.T) {
	t.Parallel()
	s := &Schema{API: API{
		Host: "bigtableadmin.googleapis.com", ResourcePath: "projects/{project}/instances/{name}", CollectionPath: "projects/{project}/instances",
		Create: CreateAPI{BodyField: "instance", IDField: "instanceId", Beside: []string{"clusters"}},
	}}
	s.PrimaryIdentifier = []string{"/properties/name"}
	h, fake := newHandlerFor(t, s, map[string][]reply{"POST /projects/p/instances": {{200, map[string]any{}}}})

	_, err := h.Create(context.Background(), cloudresource.CreateRequest{Scope: testScope, Identifier: "i", Properties: map[string]any{"name": "i", "type": "PRODUCTION", "clusters": map[string]any{"c": map[string]any{}}}})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"instanceId": "i", "instance": map[string]any{"type": "PRODUCTION"}, "clusters": map[string]any{"c": map[string]any{}}}, fake.bodies["POST /projects/p/instances"][0])
}

func Test_CloudPickedName_KeepsTheParentsOfTheReply(t *testing.T) {
	t.Parallel()
	s := &Schema{API: API{
		Host: "{location}-aiplatform.googleapis.com", BasePath: "v1", FullName: true, Operation: OperationLongRunning,
		ResourcePath: "projects/{project}/locations/{location}/datasets/{name}", CollectionPath: "projects/{project}/locations/{location}/datasets",
		ListField: "datasets", Find: &FindAPI{Field: "displayName", CreatedField: "createTime"},
	}}
	s.PrimaryIdentifier = []string{"/properties/location", "/properties/name"}
	s.Defaults = map[string]string{"/properties/location": "{location}"}
	s.ServerAssignedName = true
	operation := "projects/123/locations/europe-west1/operations/7"
	h, _ := newHandlerFor(t, s, map[string][]reply{
		"POST /v1/projects/p/locations/europe-west1/datasets":   {{200, map[string]any{"name": operation}}},
		"GET /v1/" + operation:                                  {{200, map[string]any{"name": operation, "done": true, "response": map[string]any{"name": "projects/123/locations/europe-west1/datasets/42"}}}},
		"GET /v1/projects/p/locations/europe-west1/datasets/42": {{200, map[string]any{"name": "projects/123/locations/europe-west1/datasets/42"}}},
	})
	ctx := context.Background()

	started, err := h.Create(ctx, cloudresource.CreateRequest{Scope: regionScope, Properties: map[string]any{"location": "europe-west1", "displayName": "d"}})
	require.NoError(t, err)
	require.Equal(t, operation, started.Token)

	progress, err := h.Progress(ctx, cloudresource.ProgressRequest{Scope: regionScope, Operation: cloudresource.OperationCreate, Token: started.Token})
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.Equal(t, "europe-west1|42", progress.Identifier)
}

// diskAPI has one field with a call of its own and one with the usual patch, and both need a fingerprint.
func diskSchema() *Schema {
	s := &Schema{API: API{
		Host: "compute.googleapis.com", ResourcePath: "projects/{project}/disks/{name}", CollectionPath: "projects/{project}/disks",
		Operation: OperationLongRunning, LongRunning: &LongRunningAPI{StatusField: "status", DoneValue: "DONE"},
		Update: UpdateAPI{Mask: MaskNone, SendBack: []string{"fingerprint"}, Calls: map[string]FieldCallAPI{
			"labels": {Path: "projects/{project}/disks/{name}/setLabels", SendBack: []string{"labelFingerprint"}},
		}},
	}}
	s.PrimaryIdentifier = []string{"/properties/name"}
	return s
}

func Test_Update_SendsAFieldsOwnCallThenTheRestWithAFreshFingerprint(t *testing.T) {
	t.Parallel()
	running := func(name string) map[string]any { return map[string]any{"name": name, "status": "RUNNING"} }
	done := func(name string) map[string]any { return map[string]any{"name": name, "status": "DONE"} }
	h, fake := newHandlerFor(t, diskSchema(), map[string][]reply{
		"POST /projects/p/disks/d/setLabels": {{200, running("op1")}},
		"GET /op1":                           {{200, done("op1")}},
		"GET /projects/p/disks/d":            {{200, map[string]any{"name": "d", "fingerprint": "f2"}}},
		"PATCH /projects/p/disks/d":          {{200, running("op2")}},
		"GET /op2":                           {{200, done("op2")}},
	})
	ctx := context.Background()
	request := cloudresource.UpdateRequest{Scope: testScope, Identifier: "d",
		Current: map[string]any{"name": "d", "size": 1, "fingerprint": "f1", "labelFingerprint": "l1"},
		Patch:   jsondiff.Patch{{Type: "add", Path: "/labels", Value: map[string]any{"a": "b"}}, {Type: "replace", Path: "/size", Value: 2}},
	}

	started, err := h.Update(ctx, request)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"labels": map[string]any{"a": "b"}, "labelFingerprint": "l1"}, fake.bodies["POST /projects/p/disks/d/setLabels"][0])
	require.Empty(t, fake.bodies["PATCH /projects/p/disks/d"], "the rest waits for the first call to finish")

	// Radius saves each step, so a plugin that restarts here goes on from the last one.
	token := started.Token
	for range 10 {
		progress, err := h.Progress(ctx, cloudresource.ProgressRequest{Scope: testScope, Identifier: "d", Operation: cloudresource.OperationUpdate, Token: token})
		require.NoError(t, err)
		require.Nil(t, progress.Failure)
		if progress.Done {
			require.Len(t, fake.bodies["PATCH /projects/p/disks/d"], 1)
			require.Equal(t, map[string]any{"size": float64(2), "fingerprint": "f2"}, fake.bodies["PATCH /projects/p/disks/d"][0])
			return
		}
		if progress.Next != "" {
			token = progress.Next
		}
	}
	t.Fatal("the update didn't finish")
}

func Test_Read_TreatsADeleteTimeAsNotFound(t *testing.T) {
	t.Parallel()
	s := &Schema{API: API{Host: "apikeys.googleapis.com", ResourcePath: "projects/{project}/keys/{name}", CollectionPath: "projects/{project}/keys", Gone: &GoneAPI{Field: "deleteTime"}}}
	s.PrimaryIdentifier = []string{"/properties/name"}
	h, _ := newHandlerFor(t, s, map[string][]reply{
		"GET /projects/p/keys/k": {{200, map[string]any{"uid": "1"}}, {200, map[string]any{"uid": "1", "deleteTime": "2026-12-29T00:00:00Z"}}},
	})

	_, err := h.Read(context.Background(), testScope, "k")
	require.NoError(t, err)
	_, err = h.Read(context.Background(), testScope, "k")
	require.ErrorIs(t, err, cloudresource.ErrNotFound)
}

func Test_Read_TreatsAGoneStateAsNotFound(t *testing.T) {
	t.Parallel()
	s := &Schema{API: API{
		Host: "serviceusage.googleapis.com", ResourcePath: "projects/{project}/services/{name}", Create: CreateAPI{Path: "projects/{project}/services/{name}:enable", NoBody: true},
		Delete: &CallAPI{Method: "POST", Path: "projects/{project}/services/{name}:disable"}, Gone: &GoneAPI{Field: "state", Values: []string{"DISABLED"}},
	}}
	s.PrimaryIdentifier = []string{"/properties/name"}
	h, fake := newHandlerFor(t, s, map[string][]reply{
		"GET /projects/p/services/run.googleapis.com":          {{200, map[string]any{"state": "DISABLED"}}, {200, map[string]any{"state": "ENABLED"}}},
		"POST /projects/p/services/run.googleapis.com:enable":  {{200, map[string]any{}}},
		"POST /projects/p/services/run.googleapis.com:disable": {{200, map[string]any{}}},
	})
	ctx := context.Background()

	_, err := h.Read(ctx, testScope, "run.googleapis.com")
	require.ErrorIs(t, err, cloudresource.ErrNotFound)
	_, err = h.Create(ctx, cloudresource.CreateRequest{Scope: testScope, Identifier: "run.googleapis.com", Properties: map[string]any{"name": "run.googleapis.com"}})
	require.NoError(t, err)
	read, err := h.Read(ctx, testScope, "run.googleapis.com")
	require.NoError(t, err)
	require.Equal(t, "ENABLED", read["state"])
	_, err = h.Delete(ctx, testScope, "run.googleapis.com")
	require.NoError(t, err)
	require.Len(t, fake.bodies["POST /projects/p/services/run.googleapis.com:disable"], 1)
}

func Test_Update_RefusesToSaveAWriteOnlyValueForALaterCall(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		settings map[string]any
		refused  bool
	}{
		"the deploy sets it":   {settings: map[string]any{"size": 2, "password": "x"}, refused: true},
		"the deploy leaves it": {settings: map[string]any{"size": 2}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := diskSchema()
			s.WriteOnlyProperties = []string{"/properties/settings/password"}
			h, fake := newHandlerFor(t, s, map[string][]reply{
				"POST /projects/p/disks/d/setLabels": {{200, map[string]any{"name": "op1", "status": "RUNNING"}}},
			})
			labels := map[string]any{"a": "b"}

			_, err := h.Update(context.Background(), cloudresource.UpdateRequest{Scope: testScope, Identifier: "d",
				Current: map[string]any{"name": "d", "settings": map[string]any{"size": 1}, "fingerprint": "f1", "labelFingerprint": "l1"},
				Desired: map[string]any{"name": "d", "settings": tt.settings, "labels": labels},
				Patch:   jsondiff.Patch{{Type: "add", Path: "/labels", Value: labels}, {Type: "replace", Path: "/settings/size", Value: 2}},
			})
			if tt.refused {
				require.ErrorContains(t, err, "doesn't save between steps")
				require.Empty(t, fake.bodies["POST /projects/p/disks/d/setLabels"], "nothing is sent")
				return
			}
			require.NoError(t, err)
			require.Len(t, fake.bodies["POST /projects/p/disks/d/setLabels"], 1)
		})
	}
}

func Test_Update_SendsTheWholeResourceWithAMask(t *testing.T) {
	t.Parallel()
	s := &Schema{API: API{
		Host: "monitoring.googleapis.com", ResourcePath: "projects/{project}/checks/{name}", CollectionPath: "projects/{project}/checks", Update: UpdateAPI{Mask: MaskInQuery},
	}}
	s.PrimaryIdentifier = []string{"/properties/name"}
	s.WriteOnlyProperties = []string{"/properties/http/auth/password"}
	h, fake := newHandlerFor(t, s, map[string][]reply{"PATCH /projects/p/checks/c": {{200, map[string]any{}}}})

	// Some APIs clear the labels when the body leaves them out, though the mask doesn't name them. And the cloud replaces
	// http as a whole, so an update of its path without the password would remove the password.
	_, err := h.Update(context.Background(), cloudresource.UpdateRequest{Scope: testScope, Identifier: "c",
		Current: map[string]any{"name": "c", "labels": map[string]any{"a": "b"}, "http": map[string]any{"path": "/", "auth": map[string]any{"user": "u"}}},
		Desired: map[string]any{"name": "c", "http": map[string]any{"path": "/live", "auth": map[string]any{"user": "u", "password": "x"}}},
		Patch:   jsondiff.Patch{{Type: "replace", Path: "/http/path", Value: "/live"}},
	})
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"name": "c", "labels": map[string]any{"a": "b"}, "http": map[string]any{"path": "/live", "auth": map[string]any{"user": "u", "password": "x"}},
	}, fake.bodies["PATCH /projects/p/checks/c"][0])
}

func Test_Create_OfASettingThatDoesNotExistYetUpdatesIt(t *testing.T) {
	t.Parallel()
	s := &Schema{API: API{Host: "accessapproval.googleapis.com", BasePath: "v1", ResourcePath: "projects/{project}/accessApprovalSettings", Create: CreateAPI{Target: CreateNever}, Update: UpdateAPI{Method: "PATCH", Mask: MaskInQuery}, FullName: true}}
	s.PrimaryIdentifier = []string{"/properties/name"}
	s.CreateOnlyProperties = []string{"/properties/name"}
	h, fake := newHandlerFor(t, s, map[string][]reply{"PATCH /v1/projects/p/accessApprovalSettings": {{200, map[string]any{}}}})

	_, err := h.Create(context.Background(), cloudresource.CreateRequest{Scope: testScope, Identifier: "accessApprovalSettings", Properties: map[string]any{"name": "accessApprovalSettings", "notificationEmails": []any{"a@example.com"}}})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"name": "projects/p/accessApprovalSettings", "notificationEmails": []any{"a@example.com"}}, fake.bodies["PATCH /v1/projects/p/accessApprovalSettings"][0])
}

func Test_Update_LeavesOutSecretsOfFieldsTheMaskDoesNotName(t *testing.T) {
	t.Parallel()
	s := &Schema{API: API{Host: "agentidentity.googleapis.com", ResourcePath: "projects/{project}/providers/{name}", CollectionPath: "projects/{project}/providers", Update: UpdateAPI{Mask: MaskInQuery}}}
	s.PrimaryIdentifier = []string{"/properties/name"}
	s.WriteOnlyProperties = []string{"/properties/auth/apiKey"}
	h, fake := newHandlerFor(t, s, map[string][]reply{"PATCH /projects/p/providers/c": {{200, map[string]any{}}}})

	_, err := h.Update(context.Background(), cloudresource.UpdateRequest{Scope: testScope, Identifier: "c",
		Current: map[string]any{"name": "c", "auth": map[string]any{"kind": "key"}},
		Desired: map[string]any{"name": "c", "auth": map[string]any{"kind": "key", "apiKey": "x"}, "note": "n"},
		Patch:   jsondiff.Patch{{Type: "add", Path: "/note", Value: "n"}},
	})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"name": "c", "auth": map[string]any{"kind": "key"}, "note": "n"}, fake.bodies["PATCH /projects/p/providers/c"][0])
}

func Test_Paths_KeepTheSlashesOfAFullName(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		location, resource, path string
		host                     string
	}{
		"a name with slashes":              {location: "us-central1", resource: "custom.googleapis.com/orders", path: "projects/p/locations/us-central1/metrics/custom.googleapis.com/orders", host: "us-central1-m.googleapis.com"},
		"a name that would leave its path": {location: "us-central1", resource: "../secrets/s", path: "projects/p/locations/us-central1/metrics/..%2Fsecrets%2Fs", host: "us-central1-m.googleapis.com"},
		"the global location's host":       {location: "global", resource: "m", path: "projects/p/locations/global/metrics/m", host: "m.googleapis.com"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &Schema{API: API{Host: "{location}-m.googleapis.com", GlobalHost: "m.googleapis.com", ResourcePath: "projects/{project}/locations/{location}/metrics/{name}", CollectionPath: "projects/{project}/locations/{location}/metrics", FullName: true}}
			s.PrimaryIdentifier = []string{"/properties/location", "/properties/name"}
			h := NewHandler(s, &Client{})
			v := h.valuesOf(testScope, tt.location+"|"+tt.resource, nil)
			require.Equal(t, tt.path, h.path(s.API.ResourcePath, v))
			require.Equal(t, tt.host, h.host(v))
			if !strings.Contains(tt.path, "%") {
				require.Equal(t, tt.location+"|"+tt.resource, h.identifierInName(tt.path, v))
			}
		})
	}
}

func Test_Host_OfAPathWithNoLocationIsGlobal(t *testing.T) {
	t.Parallel()
	s := &Schema{API: API{Host: "{location}-m.googleapis.com", GlobalHost: "m.googleapis.com", ResourcePath: "projects/{project}/agent"}}
	require.Equal(t, "m.googleapis.com", NewHandler(s, &Client{}).host(values{"location": "us-central1", "project": "p"}))
}

func Test_Path_EscapesTheSlashesOfAParent(t *testing.T) {
	t.Parallel()
	s := &Schema{API: API{ResourcePath: "metrics/{metric}/overrides/{name}", FullName: true}}
	s.PrimaryIdentifier = []string{"/properties/metric", "/properties/name"}
	h, v := NewHandler(s, &Client{}), values{"metric": "m.googleapis.com/cpus", "name": "a/b"}
	path := h.path(s.API.ResourcePath, v)
	require.Equal(t, "metrics/m.googleapis.com%2Fcpus/overrides/a/b", path)
	require.Equal(t, "m.googleapis.com/cpus|a/b", h.identifierInName(path, v))
}

func Test_ReadFromAList_SendsTheReadsQuery(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/v1/projects/p/tables?view=FULL" {
			http.Error(w, "unexpected call "+r.URL.RequestURI(), http.StatusTeapot)
			return
		}
		_, _ = w.Write([]byte(`{"tables": [{"name": "projects/p/tables/orders", "tier": "small"}]}`))
	}))
	t.Cleanup(server.Close)
	s := &Schema{API: API{Host: "t.googleapis.com", BasePath: "v1", ResourcePath: "projects/{project}/tables/{name}", CollectionPath: "projects/{project}/tables", FullName: true, ListField: "tables", Read: &CallAPI{FromList: true, Query: map[string]string{"view": "FULL"}}}}
	s.PrimaryIdentifier = []string{"/properties/name"}
	s.Properties = map[string]any{"name": map[string]any{"type": "string"}, "tier": map[string]any{"type": "string"}}
	h := NewHandler(s, &Client{Endpoint: server.URL, Auth: func(context.Context) (string, string, error) { return "Authorization", "token", nil }})

	got, err := h.Read(t.Context(), testScope, "orders")
	require.NoError(t, err)
	require.Equal(t, "small", got["tier"])
	_, err = h.Read(t.Context(), testScope, "none")
	require.ErrorIs(t, err, cloudresource.ErrNotFound)
}

// An API that ignores a null gets the value the type says to send for a dropped field, and only when it is dropped.
func Test_Update_SendsAValueForADroppedField(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		patch jsondiff.Patch
		body  map[string]any
	}{
		"dropped":           {patch: jsondiff.Patch{{Type: jsondiff.OperationRemove, Path: "/retentionDays"}, {Type: jsondiff.OperationRemove, Path: "/log"}}, body: map[string]any{"retentionDays": float64(30), "log": nil}},
		"dropped in object": {patch: jsondiff.Patch{{Type: jsondiff.OperationRemove, Path: "/log/rate"}}, body: map[string]any{"log": map[string]any{"rate": float64(1)}}},
		"kept":              {patch: jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/description", Value: "new"}}, body: map[string]any{"description": "new"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &Schema{API: API{
				Host: "logging.googleapis.com", ResourcePath: "projects/{project}/buckets/{name}", CollectionPath: "projects/{project}/buckets",
				Update: UpdateAPI{Mask: MaskNone, Dropped: map[string]any{"retentionDays": 30, "log.rate": 1}},
			}}
			s.PrimaryIdentifier = []string{"/properties/name"}
			h, fake := newHandlerFor(t, s, map[string][]reply{"PATCH /projects/p/buckets/b": {{200, map[string]any{}}}})
			current := map[string]any{"name": "b", "description": "old", "retentionDays": float64(90), "log": map[string]any{"rate": float64(5), "enable": true}}

			_, err := h.Update(t.Context(), cloudresource.UpdateRequest{Scope: testScope, Identifier: "b", Current: current, Desired: map[string]any{"name": "b"}, Patch: tt.patch})
			require.NoError(t, err)
			require.Equal(t, []map[string]any{tt.body}, fake.bodies["PATCH /projects/p/buckets/b"])
		})
	}
}

func Test_Update_DeepMaskNamesTheChangedFields(t *testing.T) {
	t.Parallel()
	text, number := map[string]any{"type": "string"}, map[string]any{"type": "number"}
	object := func(fields map[string]any) map[string]any {
		return map[string]any{"type": "object", "properties": fields}
	}
	s := &Schema{API: API{
		Host: "f.googleapis.com", ResourcePath: "projects/{project}/groups/{name}", CollectionPath: "projects/{project}/groups",
		Update: UpdateAPI{Mask: MaskInQuery, DeepMask: true},
	}}
	s.PrimaryIdentifier = []string{"/properties/name"}
	s.ReadOnlyProperties = []string{"/properties/monitoring/state"}
	s.WriteOnlyProperties = []string{"/properties/auth/secret"}
	s.Properties = map[string]any{
		"name": text, "labels": map[string]any{"type": "object", "additionalProperties": text},
		"bigQuery":   object(map[string]any{"dense": map[string]any{"type": "boolean"}, "columns": map[string]any{"type": "array", "items": text}}),
		"monitoring": object(map[string]any{"threshold": object(map[string]any{"value": number}), "state": text}),
		"auth":       object(map[string]any{"scope": text, "secret": text}),
	}
	h, fake := newHandlerFor(t, s, map[string][]reply{"PATCH /projects/p/groups/g": {{200, map[string]any{}}}})
	request := cloudresource.UpdateRequest{
		Scope: testScope, Identifier: "g",
		Current: map[string]any{"name": "g", "labels": map[string]any{"team": "a"}, "bigQuery": map[string]any{"dense": true, "columns": []any{"a", "b"}}, "monitoring": map[string]any{"threshold": map[string]any{"value": 1.0}, "state": "ON"}, "auth": map[string]any{"scope": "read"}},
		Desired: map[string]any{"name": "g", "labels": map[string]any{"team": "b"}, "bigQuery": map[string]any{"dense": false, "columns": []any{"b", "c"}}, "auth": map[string]any{"scope": "write", "secret": "s3cret"}},
		Patch: jsondiff.Patch{
			{Type: "replace", Path: "/labels/team", Value: "b"}, {Type: "replace", Path: "/bigQuery/dense", Value: false},
			{Type: "replace", Path: "/bigQuery/columns/0", Value: "b"}, {Type: "replace", Path: "/bigQuery/columns/1", Value: "c"},
			{Type: "remove", Path: "/monitoring"}, {Type: "replace", Path: "/auth/scope", Value: "write"},
		},
	}
	require.Equal(t, []string{"auth.scope", "bigQuery.columns", "bigQuery.dense", "labels", "monitoring.threshold.value"}, h.deepFields(request, []string{"labels", "bigQuery", "monitoring", "auth"}))

	// A secret the mask doesn't name stays out of the body.
	_, err := h.Update(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"scope": "write"}, fake.bodies["PATCH /projects/p/groups/g"][0]["auth"])
}

// A query parameter that holds a Radius-only property goes out only when the template sets it.
func Test_CallOf_SendsARadiusOnlyPropertyAsAQueryParameter(t *testing.T) {
	t.Parallel()
	s := &Schema{API: API{Host: "bigtableadmin.googleapis.com", ResourcePath: "projects/{project}/appProfiles/{name}", CollectionPath: "projects/{project}/appProfiles", Delete: &CallAPI{Query: map[string]string{"ignoreWarnings": "{ignoreWarnings}", "view": "FULL"}}}}
	s.PrimaryIdentifier = []string{"/properties/name"}
	s.Properties = map[string]any{"ignoreWarnings": map[string]any{"type": "boolean"}}
	s.RadiusOnlyProperties = []string{"/properties/ignoreWarnings"}
	h, _ := newHandlerFor(t, s, nil)
	for _, tt := range []struct {
		set  map[string]any
		want string
	}{{nil, "view=FULL"}, {map[string]any{"ignoreWarnings": true}, "ignoreWarnings=true&view=FULL"}} {
		v := h.withRadiusOnly(cloudresource.WithRadiusOnly(t.Context(), tt.set), h.valuesOf(testScope, "a", nil))
		require.Equal(t, tt.want, h.callOf(h.api().Delete, "DELETE", v).query.Encode())
	}
}
