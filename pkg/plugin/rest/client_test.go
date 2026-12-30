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
