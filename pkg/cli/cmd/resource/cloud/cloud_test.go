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

package cloud

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	corerpv20250801 "github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/to"
)

func Test_ScopeIn(t *testing.T) {
	providers := &corerpv20250801.Providers{Clouds: map[string]*corerpv20250801.ProvidersCloud{
		"gcp": {Scope: to.Ptr("/planes/gcp/gcp/projects/p/locations/l")},
	}}

	scope, cloud := ScopeIn(providers, "GCP.PubSub/Topic")
	require.Equal(t, "/planes/gcp/gcp/projects/p/locations/l", scope)
	require.Equal(t, "GCP", cloud)

	scope, _ = ScopeIn(providers, "AWS.S3/Bucket")
	require.Empty(t, scope)

	scope, _ = ScopeIn(nil, "GCP.PubSub/Topic")
	require.Empty(t, scope)
}

func Test_GetAndList(t *testing.T) {
	const scope = "/planes/gcp/gcp/projects/p/locations/l"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, APIVersion, r.URL.Query().Get("api-version"))
		switch r.URL.Path {
		case scope + "/providers/GCP.Storage/Bucket/uploads":
			_, _ = w.Write([]byte(`{"id": "` + scope + `/providers/GCP.Storage/Bucket/uploads", "name": "uploads", "type": "GCP.Storage/Bucket", "properties": {"location": "US"}}`))
		case scope + "/providers/GCP.Storage/Bucket":
			_, _ = w.Write([]byte(`{"value": [{"name": "uploads", "type": "GCP.Storage/Bucket"}, {"name": "logs", "type": "GCP.Storage/Bucket"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	connection, err := sdk.NewDirectConnection(server.URL)
	require.NoError(t, err)
	env := &Environment{Scope: scope, Cloud: "GCP"}

	resource, err := Get(t.Context(), connection, env, "GCP.Storage/Bucket", "uploads")
	require.NoError(t, err)
	require.Equal(t, "uploads", *resource.Name)
	require.Equal(t, "US", resource.Properties["location"])

	resource, err = Get(t.Context(), connection, env, "GCP.Storage/Bucket", "missing")
	require.NoError(t, err)
	require.Nil(t, resource)

	list, err := List(t.Context(), connection, env, "GCP.Storage/Bucket")
	require.NoError(t, err)
	require.Len(t, list, 2)
}
