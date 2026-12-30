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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

var testScope = cloudresource.Scope{PlaneType: "gcp", PlaneName: "gcp", Segments: []resources.ScopeSegment{{Type: "projects", Name: "p"}}}

// fakeAPI answers each "METHOD path" with the next of its replies, and records the bodies it got.
type fakeAPI struct {
	mu      sync.Mutex
	replies map[string][]reply
	bodies  map[string][]map[string]any
}

type reply struct {
	status int
	body   map[string]any
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := r.Method + " " + r.URL.Path
	data, _ := io.ReadAll(r.Body)
	body := map[string]any{}
	_ = json.Unmarshal(data, &body)
	f.bodies[key] = append(f.bodies[key], body)
	replies := f.replies[key]
	if len(replies) == 0 {
		http.Error(w, "unexpected call "+key, http.StatusTeapot)
		return
	}
	next := replies[0]
	if len(replies) > 1 {
		f.replies[key] = replies[1:]
	}
	w.WriteHeader(next.status)
	_ = json.NewEncoder(w).Encode(next.body)
}

func newTestHandler(t *testing.T, api API, replies map[string][]reply) (*Handler, *fakeAPI) {
	t.Helper()
	fake := &fakeAPI{replies: replies, bodies: map[string][]map[string]any{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)

	s := &Schema{API: api}
	s.TypeName = "GCP.Sql/Instance"
	s.PrimaryIdentifier = []string{"/properties/name"}
	s.Properties = map[string]any{"name": map[string]any{"type": "string"}, "tier": map[string]any{"type": "string"}, "labels": map[string]any{"type": "object"}}
	require.NoError(t, s.Validate())
	client := &Client{Endpoint: server.URL, Auth: func(context.Context) (string, string, error) { return "Authorization", "token", nil }}
	return NewHandler(s, client), fake
}

var sqlAPI = API{
	Host:           "sqladmin.googleapis.com",
	BasePath:       "v1",
	ResourcePath:   "projects/{project}/instances/{name}",
	CollectionPath: "projects/{project}/instances",
	Update:         UpdateAPI{Mask: MaskNone},
	Operation:      OperationLongRunning,
	LongRunning:    &LongRunningAPI{StatusField: "status", DoneValue: "DONE", LinkField: "selfLink", ErrorsField: "error.errors"},
}

func sqlOperation(status string) map[string]any {
	return map[string]any{"kind": "sql#operation", "name": "op1", "status": status, "selfLink": "https://sqladmin.googleapis.com/v1/projects/p/operations/op1"}
}

func Test_StatusOperation_PolledAtItsLinkUntilDone(t *testing.T) {
	t.Parallel()
	h, _ := newTestHandler(t, sqlAPI, map[string][]reply{
		"DELETE /v1/projects/p/instances/db": {{200, sqlOperation("PENDING")}},
		"GET /v1/projects/p/operations/op1":  {{200, sqlOperation("RUNNING")}, {200, sqlOperation("DONE")}},
	})
	ctx := context.Background()

	started, err := h.Delete(ctx, testScope, "db")
	require.NoError(t, err)
	require.Equal(t, "https://sqladmin.googleapis.com/v1/projects/p/operations/op1", started.Token)

	request := cloudresource.ProgressRequest{Scope: testScope, Identifier: "db", Operation: cloudresource.OperationDelete, Token: started.Token}
	progress, err := h.Progress(ctx, request)
	require.NoError(t, err)
	require.Equal(t, cloudresource.Progress{State: "RUNNING", Waiting: "done"}, progress)

	progress, err = h.Progress(ctx, request)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.Nil(t, progress.Failure)
}

func Test_StatusOperation_DoneWithErrorsFails(t *testing.T) {
	t.Parallel()
	failed := sqlOperation("DONE")
	failed["error"] = map[string]any{"errors": []any{map[string]any{"code": "INVALID_INSTANCE_PROPERTY", "message": "The instance property is invalid."}}}
	h, _ := newTestHandler(t, sqlAPI, map[string][]reply{
		"GET /v1/projects/p/operations/op1": {{200, failed}},
	})

	progress, err := h.Progress(context.Background(), cloudresource.ProgressRequest{Scope: testScope, Identifier: "db", Operation: cloudresource.OperationUpdate, Token: "https://sqladmin.googleapis.com/v1/projects/p/operations/op1"})
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.NotNil(t, progress.Failure)
	require.Contains(t, progress.Failure.Message, "INVALID_INSTANCE_PROPERTY: The instance property is invalid.")
}

// Compute Engine can answer a create with an operation that already failed, such as for a quota. It is polled like any
// other, so its failure is the operation's result and nobody sends the create again.
func Test_StatusOperation_AlreadyFailedIsPolled(t *testing.T) {
	t.Parallel()
	failed := sqlOperation("DONE")
	failed["error"] = map[string]any{"errors": []any{map[string]any{"code": "QUOTA_EXCEEDED", "message": "Quota 'CPUS' exceeded."}}}
	failed["httpErrorStatusCode"] = 403
	h, _ := newTestHandler(t, sqlAPI, map[string][]reply{
		"POST /v1/projects/p/instances":     {{200, failed}},
		"GET /v1/projects/p/operations/op1": {{200, failed}},
	})
	ctx := context.Background()

	started, err := h.Create(ctx, cloudresource.CreateRequest{Scope: testScope, Identifier: "db", Properties: map[string]any{"name": "db"}})
	require.NoError(t, err)
	progress, err := h.Progress(ctx, cloudresource.ProgressRequest{Scope: testScope, Identifier: "db", Operation: cloudresource.OperationCreate, Token: started.Token})
	require.NoError(t, err)
	require.Equal(t, &cloudresource.Failure{Message: "the operation failed: QUOTA_EXCEEDED: Quota 'CPUS' exceeded.", ClientError: true, Outcome: cloudresource.OutcomeRejected}, progress.Failure)
}

func Test_StatusOperation_LinkOnAnotherHostIsReadOnTheAPIsHost(t *testing.T) {
	t.Parallel()
	h, _ := newTestHandler(t, sqlAPI, nil)

	c, err := h.operationCall(h.valuesOf(testScope, "db", nil), "https://attacker.example.com/v1/projects/p/operations/op1?alt=json")
	require.NoError(t, err)
	require.Equal(t, "sqladmin.googleapis.com", c.host)
	require.Equal(t, "v1/projects/p/operations/op1", c.path)
}

func Test_LongRunning_LostOperationReadsTheResource(t *testing.T) {
	t.Parallel()
	api := sqlAPI
	api.LongRunning = nil
	h, _ := newTestHandler(t, api, map[string][]reply{
		"GET /v1/projects/p/operations/op1": {{404, map[string]any{"error": map[string]any{"code": 404, "message": "not found"}}}},
		"GET /v1/projects/p/instances/db":   {{200, map[string]any{"name": "db", "tier": "small"}}},
	})
	ctx := context.Background()

	// A delete's lost operation isn't taken as the resource being gone: the resource still exists.
	progress, err := h.Progress(ctx, cloudresource.ProgressRequest{Scope: testScope, Identifier: "db", Operation: cloudresource.OperationDelete, Token: "projects/p/operations/op1"})
	require.NoError(t, err)
	require.False(t, progress.Done)
	require.Equal(t, "deleted", progress.Waiting)
}

func Test_Update_PutSendsTheWholeResource(t *testing.T) {
	t.Parallel()
	api := sqlAPI
	api.Operation, api.LongRunning = OperationNone, nil
	api.Update = UpdateAPI{Method: http.MethodPut}
	h, fake := newTestHandler(t, api, map[string][]reply{
		"PUT /v1/projects/p/instances/db": {{200, map[string]any{"name": "db", "tier": "large", "labels": map[string]any{"team": "a"}}}},
	})

	current := map[string]any{"name": "db", "tier": "small", "labels": map[string]any{"team": "a"}}
	desired := map[string]any{"name": "db", "tier": "large", "labels": map[string]any{"team": "a"}}
	_, err := h.Update(context.Background(), cloudresource.UpdateRequest{
		Scope: testScope, Identifier: "db", Current: current, Desired: desired,
		Patch: mustDiff(t, current, desired),
	})
	require.NoError(t, err)
	require.Equal(t, []map[string]any{{"name": "db", "tier": "large", "labels": map[string]any{"team": "a"}}}, fake.bodies["PUT /v1/projects/p/instances/db"])
}

func mustDiff(t *testing.T, from, to map[string]any) jsondiff.Patch {
	t.Helper()
	patch, err := jsondiff.Compare(from, to)
	require.NoError(t, err)
	return patch
}

// Some APIs, such as Service Networking, answer with only an operation's name while it runs.
func Test_LongRunning_OperationWithOnlyAName(t *testing.T) {
	t.Parallel()
	s := &Schema{API: API{Host: "example.googleapis.com", BasePath: "v1", ResourcePath: "projects/{project}/links/{name}", CollectionPath: "projects/{project}/links", Operation: OperationLongRunning}}
	s.PrimaryIdentifier = []string{"/properties/name"}
	h, _ := newHandlerFor(t, s, map[string][]reply{
		"DELETE /v1/projects/p/links/l": {{200, map[string]any{"name": "operations/o1"}}},
		"GET /v1/operations/o1":         {{200, map[string]any{"name": "operations/o1", "done": true, "error": map[string]any{"code": 9, "message": "it is in use"}}}},
	})

	started, err := h.Delete(context.Background(), testScope, "l")
	require.NoError(t, err)
	progress, err := h.Progress(context.Background(), cloudresource.ProgressRequest{Scope: testScope, Identifier: "l", Operation: cloudresource.OperationDelete, Token: started.Token})
	require.NoError(t, err)
	require.ErrorContains(t, progress.Failure, "it is in use")
}
