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
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// vmReplies are the replies of a VM whose resize GCP refuses after it stopped.
func vmReplies(resize reply) map[string][]reply {
	operation := func(name, status string) map[string]any { return map[string]any{"name": name, "status": status} }
	return map[string][]reply{
		"POST /projects/p/disks/d/stop":   {{200, operation("stop", "RUNNING")}},
		"GET /stop":                       {{200, operation("stop", "RUNNING")}, {200, operation("stop", "DONE")}},
		"POST /projects/p/disks/d/resize": {resize},
		"GET /resize":                     {{200, operation("resize", "DONE")}},
		"POST /projects/p/disks/d/start":  {{200, operation("start", "RUNNING")}},
		"GET /start":                      {{200, operation("start", "DONE")}},
		"GET /projects/p/disks/d":         {{200, map[string]any{"name": "d", "fingerprint": "f2"}}},
	}
}

func Test_Send_StepsSurviveARestartAndTheLastCallIsAlwaysSent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		resize  reply
		failure string
	}{
		{"every call works", reply{200, map[string]any{"name": "resize", "status": "RUNNING"}}, ""},
		{"the second call is refused", reply{400, map[string]any{"error": map[string]any{"message": "no such size"}}}, "no such size"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			h, fake := newHandlerFor(t, diskSchema(), vmReplies(tt.resize))
			started, err := h.Send(ctx, cloudresource.UpdateRequest{Scope: testScope, Identifier: "d", Current: map[string]any{"fingerprint": "f1"}},
				Call{Path: "projects/{project}/disks/{name}/stop"},
				Call{Path: "projects/{project}/disks/{name}/resize", Body: map[string]any{"size": 2}, SendBack: map[string]string{"print": "fingerprint"}},
				Call{Path: "projects/{project}/disks/{name}/start", Always: true})
			require.NoError(t, err)

			token := started.Token
			for range 20 {
				// Each step runs in a new handler, as it does when the plugin restarted after the last one.
				restarted := NewHandler(h.schema, h.client)
				progress, err := restarted.Progress(ctx, cloudresource.ProgressRequest{Scope: testScope, Identifier: "d", Operation: cloudresource.OperationUpdate, Token: token})
				require.NoError(t, err)
				if progress.Done {
					require.Len(t, fake.bodies["POST /projects/p/disks/d/stop"], 1)
					require.Equal(t, []map[string]any{{"size": float64(2), "print": "f2"}}, fake.bodies["POST /projects/p/disks/d/resize"])
					require.Len(t, fake.bodies["POST /projects/p/disks/d/start"], 1)
					if tt.failure == "" {
						require.Nil(t, progress.Failure)
						return
					}
					require.NotNil(t, progress.Failure)
					require.Contains(t, progress.Failure.Message, tt.failure)
					require.Equal(t, cloudresource.OutcomePartial, progress.Failure.Outcome)
					return
				}
				if progress.Next != "" {
					token = progress.Next
				}
			}
			t.Fatal("the update didn't finish")
		})
	}
}

// A read may still show a resource after its delete, so the step is sent again, and a 404 then means it is gone.
func Test_Send_ADeleteSentAgainFindsNothing(t *testing.T) {
	t.Parallel()
	shown := map[string]any{"name": "d"}
	h, _ := newHandlerFor(t, diskSchema(), map[string][]reply{
		"PATCH /projects/p/disks/d":  {{200, shown}},
		"DELETE /projects/p/disks/d": {{200, map[string]any{}}, {404, map[string]any{}}},
		"GET /projects/p/disks/d":    {{200, shown}, {404, map[string]any{}}},
	})
	path := "projects/{project}/disks/{name}"
	started, err := h.Send(t.Context(), cloudresource.UpdateRequest{Scope: testScope, Identifier: "d"}, Call{Method: "PATCH", Path: path, Body: map[string]any{"disabled": true}}, Call{Method: "DELETE", Path: path})
	require.NoError(t, err)

	request := cloudresource.ProgressRequest{Scope: testScope, Identifier: "d", Operation: cloudresource.OperationDelete, Token: started.Token}
	for range 5 {
		progress, err := h.Progress(t.Context(), request)
		if err != nil {
			require.ErrorIs(t, err, cloudresource.ErrNotFound)
			return
		}
		require.Nil(t, progress.Failure)
		if progress.Next != "" {
			request.Token = progress.Next
		}
	}
	t.Fatal("the delete didn't finish")
}

func Test_Changes_GivesTheNewValueOfEachChangedField(t *testing.T) {
	t.Parallel()
	changed, err := Changes(cloudresource.UpdateRequest{
		Current: map[string]any{"size": 1, "labels": map[string]any{"a": "b", "c": "d"}, "note": "x"},
		Patch:   jsondiff.Patch{{Type: "replace", Path: "/labels/a", Value: "z"}, {Type: "remove", Path: "/note"}},
	})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"labels": map[string]any{"a": "z", "c": "d"}, "note": nil}, changed)
}

// A type that is an entry of a list has no path of its own. Its Go code says how to read it, and the handler does so after
// an operation too.
func Test_ReadWith_ReplacesTheReadAfterAnOperation(t *testing.T) {
	t.Parallel()
	h, _ := newHandlerFor(t, diskSchema(), map[string][]reply{
		"POST /projects/p/entries": {{200, map[string]any{"name": "op1", "status": "RUNNING"}}},
		"GET /op1":                 {{200, map[string]any{"name": "op1", "status": "DONE"}}},
	})
	reads := 0
	h.ReadWith(func(context.Context, cloudresource.Scope, string) (map[string]any, error) {
		reads++
		return map[string]any{"name": "d"}, nil
	})
	ctx := context.Background()

	started, err := h.Send(ctx, cloudresource.UpdateRequest{Scope: testScope, Identifier: "d"}, Call{Path: "projects/{project}/entries", Body: map[string]any{"key": "d"}})
	require.NoError(t, err)
	progress, err := h.Progress(ctx, cloudresource.ProgressRequest{Scope: testScope, Identifier: "d", Operation: cloudresource.OperationCreate, Token: started.Token})
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.Equal(t, 1, reads)
}

func Test_Then_SendsACallAfterTheCreate(t *testing.T) {
	t.Parallel()
	h, fake := newHandlerFor(t, diskSchema(), map[string][]reply{
		"POST /projects/p/disks":          {{200, map[string]any{"name": "op1", "status": "RUNNING"}}},
		"GET /op1":                        {{200, map[string]any{"name": "op1", "status": "DONE"}}},
		"POST /projects/p/disks/d/enable": {{200, map[string]any{"name": "op2", "status": "DONE"}}},
		"GET /projects/p/disks/d":         {{200, map[string]any{"name": "d"}}},
	})
	ctx := context.Background()

	started, err := h.Create(ctx, cloudresource.CreateRequest{Scope: testScope, Identifier: "d", Properties: map[string]any{"name": "d"}})
	require.NoError(t, err)
	token := h.Then(testScope, "d", started, Call{Path: "projects/{project}/disks/{name}/enable"}).Token
	require.Empty(t, fake.bodies["POST /projects/p/disks/d/enable"], "it waits for the create")
	for range 10 {
		progress, err := h.Progress(ctx, cloudresource.ProgressRequest{Scope: testScope, Identifier: "d", Operation: cloudresource.OperationCreate, Token: token})
		require.NoError(t, err)
		if progress.Done {
			require.Len(t, fake.bodies["POST /projects/p/disks/d/enable"], 1)
			return
		}
		if progress.Next != "" {
			token = progress.Next
		}
	}
	t.Fatal("the create didn't finish")
}
