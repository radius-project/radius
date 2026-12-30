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

package cloudplane

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/plugin/folder"
	"github.com/radius-project/radius/pkg/plugin/rest"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

func Test_BreakingChanges(t *testing.T) {
	schema := func(change func(s *rest.Schema)) *rest.Schema {
		s := &rest.Schema{Schema: cloudresource.Schema{
			TypeName:          "GCP.Compute/Instance",
			PrimaryIdentifier: []string{"/properties/name"},
		}}
		if change != nil {
			change(s)
		}
		return s
	}
	tests := []struct {
		name   string
		scope  []string
		next   *rest.Schema
		reason string
	}{
		{"a new rule", nil, schema(func(s *rest.Schema) { s.ReadOnlyProperties = []string{"/properties/status"} }), ""},
		{"a new primary identifier", nil, schema(func(s *rest.Schema) { s.PrimaryIdentifier = []string{"/properties/id"} }), "its primary identifier changes"},
		{"the cloud picks the identifier", nil, schema(func(s *rest.Schema) { s.ServerAssignedName = true }), "whether the cloud picks its identifier changes"},
		{"a new identity scope", nil, schema(func(s *rest.Schema) { s.Metadata.IdentityScope = "project" }), "its identity scope changes"},
		{"a new plugin scope", []string{"projects"}, schema(nil), "the plugin's scope changed"},
		{"dropped", nil, nil, "it is dropped"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Manager{options: &ucp.Options{DatabaseProvider: databaseprovider.FromMemory()}}
			old := &TypeProperties{Plugin: "gcp", TypeName: "GCP.Compute/Instance", Digest: "d1", Schema: schema(nil)}
			require.NoError(t, m.saveTypes(t.Context(), "gcp", []*TypeProperties{old}, nil))

			current := &Installed{Plugin: &folder.Plugin{Scope: []string{"projects", "zones"}}, Types: map[string]string{"GCP.Compute/Instance": "d1"}}
			scope := current.Plugin.Scope
			if tt.scope != nil {
				scope = tt.scope
			}
			next := &Installed{Plugin: &folder.Plugin{Scope: scope}, Types: map[string]string{}}
			types := []*TypeProperties{}
			if tt.next != nil {
				types = append(types, &TypeProperties{Plugin: "gcp", TypeName: "GCP.Compute/Instance", Digest: "d2", Schema: tt.next})
			}
			breaking, err := m.breakingChanges(t.Context(), "gcp", current, next, types)
			require.NoError(t, err)
			if tt.reason == "" {
				require.Empty(t, breaking)
			} else {
				require.Equal(t, map[string]string{"GCP.Compute/Instance": tt.reason}, breaking)
			}
		})
	}
}
