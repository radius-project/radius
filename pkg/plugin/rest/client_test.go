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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

func Test_RefusesCredential(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"401", 401, `{"error": {"code": 401, "status": "UNAUTHENTICATED", "message": "token expired"}}`, true},
		{"403 permission", 403, `{"error": {"code": 403, "status": "PERMISSION_DENIED", "message": "denied"}}`, true},
		{"403 rate limit", 403, `{"error": {"code": 403, "message": "slow down", "errors": [{"reason": "rateLimitExceeded"}]}}`, false},
		{"404", 404, `{"error": {"code": 404, "status": "NOT_FOUND", "message": "gone"}}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, refusesCredential(apiError(tt.status, []byte(tt.body))))
		})
	}
}

// An API whose PATCH replaces each top-level field it gets needs each changed field whole, or a change to one key of a
// map drops the others.
func Test_Update_FieldsSendsEachChangedFieldWhole(t *testing.T) {
	t.Parallel()
	s := &Schema{API: API{
		Host: "api.scaleway.com", ResourcePath: "containers/{name}", CollectionPath: "containers",
		Update: UpdateAPI{Mask: MaskFields},
	}}
	s.PrimaryIdentifier = []string{"/properties/name"}
	s.WriteOnlyProperties = []string{"/properties/secret_environment_variables"}
	h, fake := newHandlerFor(t, s, map[string][]reply{
		"PATCH /containers/web": {{200, map[string]any{"name": "web"}}},
	})
	current := map[string]any{"name": "web", "port": 80, "environment_variables": map[string]any{"MODE": "dev", "REGION": "fr-par"}}
	desired := map[string]any{"name": "web", "port": 80, "environment_variables": map[string]any{"MODE": "prod", "REGION": "fr-par"},
		"secret_environment_variables": map[string]any{"TOKEN": "s3cret"}, "description": nil}
	patch, err := jsondiff.Compare(current, map[string]any{"name": "web", "port": 80, "environment_variables": desired["environment_variables"]})
	require.NoError(t, err)
	current["description"] = "old"
	patch = append(patch, jsondiff.Operation{Type: "remove", Path: "/description"})

	_, err = h.Update(context.Background(), cloudresource.UpdateRequest{Scope: testScope, Identifier: "web", Current: current, Desired: desired, Patch: patch})
	require.NoError(t, err)
	require.Equal(t, []map[string]any{{
		"environment_variables": map[string]any{"MODE": "prod", "REGION": "fr-par"},
		"description":           nil,
	}}, fake.bodies["PATCH /containers/web"])
}

// Go code that signs its own requests sends them with DoHTTP, which takes them to the fake in a test, and leaves the
// headers and the reply as they are.
func Test_DoHTTP_GoesToTheEndpointWithTheHost(t *testing.T) {
	t.Parallel()
	var got *http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte("<ok/>"))
	}))
	t.Cleanup(server.Close)
	client := &Client{Endpoint: server.URL + "/fake"}

	req, err := http.NewRequest(http.MethodPut, "https://s3.example.com/my-bucket?tagging", strings.NewReader("<Tagging/>"))
	require.NoError(t, err)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 signed")
	resp, err := client.DoHTTP(context.Background(), req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	require.Equal(t, "<ok/>", string(body))
	require.Equal(t, "/fake/my-bucket", got.URL.Path)
	require.Equal(t, "tagging", got.URL.RawQuery)
	require.Equal(t, "s3.example.com", got.Header.Get(HostHeader))
	require.Equal(t, "AWS4-HMAC-SHA256 signed", got.Header.Get("Authorization"), "no header of Radius's own replaces the signature")
	require.Equal(t, "https", req.URL.Scheme, "the caller's request is unchanged")
}
