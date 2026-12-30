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

package replay

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/plugin/rest"
)

func newScenario() *Scenario {
	return &Scenario{
		Type:    "GCP.PubSub/Topic",
		Sources: []string{"https://cloud.google.com/pubsub/docs/reference/rest/v1/projects.topics"},
		Steps: []Step{{
			Deploy: map[string]any{"name": "${topic}"},
			Calls: []Call{
				{Request: Request{Method: "PUT", URL: "https://pubsub.googleapis.com/v1/projects/${project}/topics/${topic}", Body: map[string]any{"labels": nil}}, Reply: Reply{Status: 200, Body: map[string]any{"name": "projects/${project}/topics/${topic}"}}},
				{Request: Request{Method: "GET", URL: "https://pubsub.googleapis.com/v1/projects/${project}/topics/${topic}"}, Reply: Reply{Status: 200, Body: map[string]any{"name": "projects/${project}/topics/${topic}"}}},
			},
		}},
	}
}

func call(t *testing.T, f *Fake, method, path, body string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set(rest.HostHeader, "pubsub.googleapis.com")
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func Test_Fake_RepliesInOrderWithVariables(t *testing.T) {
	t.Parallel()
	s := newScenario()
	f := New(s)
	f.Bind(s, map[string]string{"project": "p1"})
	f.Step(s, 0)

	// An unbound variable takes the value the first call gives it, and replies use it.
	status, body := call(t, f, http.MethodPut, "/v1/projects/p1/topics/orders-1a2b", `{"name": "orders-1a2b"}`)
	require.Equal(t, 200, status)
	require.Equal(t, "projects/p1/topics/orders-1a2b", body["name"])

	status, _ = call(t, f, http.MethodGet, "/v1/projects/p1/topics/orders-1a2b", "")
	require.Equal(t, 200, status)
	require.Empty(t, f.Failures())
	require.Empty(t, f.Unused(s, 0))
}

func Test_Fake_UnexpectedCallFails(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, method, path, body, message string
	}{
		{"another project", http.MethodPut, "/v1/projects/other/topics/t", `{}`, "unexpected call PUT /v1/projects/other/topics/t"},
		{"a field the example says is absent", http.MethodPut, "/v1/projects/p1/topics/t", `{"labels": {"a": "b"}}`, `whose body differs: the call has labels: {"a":"b"}, and the example says it doesn't`},
		{"out of order", http.MethodGet, "/v1/projects/p1/topics/t", "", "unexpected call GET /v1/projects/p1/topics/t"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newScenario()
			f := New(s)
			f.Bind(s, map[string]string{"project": "p1"})
			f.Step(s, 0)

			status, _ := call(t, f, tc.method, tc.path, tc.body)
			require.Equal(t, http.StatusNotImplemented, status)
			failures := f.Failures()
			require.Len(t, failures, 1)
			require.Contains(t, failures[0], tc.message)
			require.Len(t, f.Unused(s, 0), 2)
		})
	}
}

func Test_ServingFake_SkipsAheadAndReadsBackWhatWasWritten(t *testing.T) {
	t.Parallel()
	s := newScenario()
	s.Steps = append(s.Steps, Step{Delete: true, Calls: []Call{
		{Request: Request{Method: "DELETE", URL: "https://pubsub.googleapis.com/v1/projects/${project}/topics/${topic}"}, Reply: Reply{Status: 200, Body: map[string]any{}}},
	}})
	f := NewServing(s)

	// The body differs from the example's, and the read gets the labels the create wrote.
	status, _ := call(t, f, http.MethodPut, "/v1/projects/p1/topics/t", `{"labels": {"team": "a"}}`)
	require.Equal(t, 200, status)
	status, body := call(t, f, http.MethodGet, "/v1/projects/p1/topics/t", "")
	require.Equal(t, 200, status)
	require.Equal(t, map[string]any{"team": "a"}, body["labels"])
	require.Equal(t, "projects/p1/topics/t", body["name"])

	status, _ = call(t, f, http.MethodGet, "/v1/projects/p1/topics/t", "")
	require.Equal(t, 200, status)
	status, _ = call(t, f, http.MethodDelete, "/v1/projects/p1/topics/t", "")
	require.Equal(t, 200, status)
	require.Empty(t, f.Failures())
}

func Test_Scenario_CloudVars(t *testing.T) {
	s := &Scenario{
		Vars: map[string]string{"name": "images", "id": "7b2c0f6a", "unused": "x"},
		Steps: []Step{{
			Deploy: map[string]any{"name": "${name}"},
			Calls: []Call{
				{Request: Request{Method: "POST", URL: "https://api.example.com/namespaces", Body: map[string]any{"name": "${name}"}},
					Reply: Reply{Status: 200, Body: map[string]any{"id": "${id}", "name": "${name}"}}},
				{Request: Request{Method: "GET", URL: "https://api.example.com/namespaces/${id}"},
					Reply: Reply{Status: 200, Body: map[string]any{"id": "${id}"}}},
			},
		}},
	}
	require.Equal(t, map[string]string{"id": "7b2c0f6a"}, s.CloudVars())
}

// A read that takes two calls is made again after the step, such as to check its want, and both calls get replies.
func Test_Fake_RepeatsAReadOfSeveralCalls(t *testing.T) {
	t.Parallel()
	s := newScenario()
	s.Steps[0].Calls = append(s.Steps[0].Calls, Call{
		Request: Request{Method: "GET", URL: "https://pubsub.googleapis.com/v1/projects/${project}/topics/${topic}:getIamPolicy"},
		Reply:   Reply{Status: 200, Body: map[string]any{"bindings": []any{}}},
	})
	f := New(s)
	f.Bind(s, map[string]string{"project": "p1", "topic": "orders"})
	f.Step(s, 0)

	status, _ := call(t, f, http.MethodPut, "/v1/projects/p1/topics/orders", `{}`)
	require.Equal(t, 200, status)
	for range 2 {
		status, _ = call(t, f, http.MethodGet, "/v1/projects/p1/topics/orders", "")
		require.Equal(t, 200, status)
		status, _ = call(t, f, http.MethodGet, "/v1/projects/p1/topics/orders:getIamPolicy", "")
		require.Equal(t, 200, status)
	}
	require.Empty(t, f.Failures())
}

// A host whose writes replace each top-level field reads back only what the last write sent for that field, so a test
// server shows a map whose other keys an update dropped.
func Test_ServingFake_ReplacesFieldsForAHost(t *testing.T) {
	t.Parallel()
	s := &Scenario{Steps: []Step{{Calls: []Call{
		{Request: Request{Method: "POST", URL: "https://api.example.com/things"}, Reply: Reply{Status: 200, Body: map[string]any{"id": "1"}}},
		{Request: Request{Method: "PATCH", URL: "https://api.example.com/things/1"}, Reply: Reply{Status: 200, Body: map[string]any{"id": "1"}}},
		{Request: Request{Method: "GET", URL: "https://api.example.com/things/1"}, Reply: Reply{Status: 200, Body: map[string]any{"id": "1", "env": map[string]any{"EXAMPLE": "x"}}}},
	}}}}
	f := NewServing(s)
	f.ReplaceFields = []string{"api.example.com"}
	send := func(method, path, body string) map[string]any {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set(rest.HostHeader, "api.example.com")
		w := httptest.NewRecorder()
		f.ServeHTTP(w, r)
		out := map[string]any{}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	send("POST", "/things", `{"env": {"MODE": "dev", "REGION": "fr-par"}}`)
	send("PATCH", "/things/1", `{"env": {"MODE": "prod"}}`)
	require.Equal(t, map[string]any{"MODE": "prod"}, send("GET", "/things/1", "")["env"])
}

// An API that isn't JSON, such as S3, matches its requests by text and headers, and gets its replies as text.
func Test_Fake_TextBodiesAndHeaders(t *testing.T) {
	t.Parallel()
	s := &Scenario{Steps: []Step{{Calls: []Call{{
		Request: Request{Method: "PUT", URL: "https://s3.example.com/${bucket}?tagging", Text: "<Tagging><Tag>${tag}</Tag></Tagging>", Headers: map[string]string{"X-Amz-Target": "Tag"}},
		Reply:   Reply{Status: 200, Text: "<Done>${bucket}</Done>", Headers: map[string]string{"Content-Type": "application/xml"}},
	}}}}}
	f := New(s)
	f.Bind(s, map[string]string{"bucket": "b1"})
	f.Step(s, 0)
	send := func(target, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("PUT", "/b1?tagging", strings.NewReader(body))
		r.Header.Set(rest.HostHeader, "s3.example.com")
		if target != "" {
			r.Header.Set("X-Amz-Target", target)
		}
		w := httptest.NewRecorder()
		f.ServeHTTP(w, r)
		return w
	}

	require.Equal(t, http.StatusNotImplemented, send("", "<Tagging><Tag>t1</Tag></Tagging>").Code, "a header is missing")
	require.Equal(t, http.StatusNotImplemented, send("Tag", "<Other/>").Code, "the text differs")
	f.Failures()
	w := send("Tag", "\n<Tagging><Tag>t1</Tag></Tagging>\n")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "<Done>b1</Done>", w.Body.String())
	require.Equal(t, "application/xml", w.Header().Get("Content-Type"))
	require.Empty(t, f.Failures())
}
