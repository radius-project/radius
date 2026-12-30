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
	"time"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

func Test_Find(t *testing.T) {
	t.Parallel()
	intent := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	item := func(id, name string, created time.Time) map[string]any {
		return map[string]any{"id": id, "name": name, "created_at": created.Format(time.RFC3339)}
	}
	cases := []struct {
		name  string
		items []any
		want  string
		err   string
	}{
		{"none", []any{item("1", "other", intent.Add(time.Minute))}, "", ""},
		{"one made after the intent", []any{item("1", "web", intent.Add(time.Second)), item("2", "other", intent)}, "1", ""},
		{"one made well before is another resource", []any{item("1", "web", intent.Add(-time.Hour))}, "", ""},
		{"one made around the intent", []any{item("1", "web", intent.Add(-time.Minute))}, "", "1 resources have name"},
		{"several", []any{item("1", "web", intent.Add(time.Second)), item("2", "web", intent.Add(2 * time.Second))}, "", "2 resources have name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api := API{
				Host: "api.example.com", ResourcePath: "namespaces/{name}", CollectionPath: "namespaces",
				ListField: "namespaces", Paging: &PagingAPI{PageParam: "page"}, NameField: "id",
				Find: &FindAPI{Field: "name", CreatedField: "created_at"},
			}
			h, _ := newTestHandler(t, api, map[string][]reply{
				"GET /namespaces": {{200, map[string]any{"namespaces": tc.items}}, {200, map[string]any{"namespaces": []any{}}}},
			})
			h.schema.PrimaryIdentifier = []string{"/properties/id"}
			found, err := h.Find(context.Background(), cloudresource.CreateRequest{Scope: testScope, Properties: map[string]any{"name": "web"}, IntentAt: intent})
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, found)
		})
	}
}
