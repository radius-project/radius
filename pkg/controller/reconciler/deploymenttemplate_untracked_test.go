/*
Copyright 2023 The Radius Authors.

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

package reconciler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/sdk"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
)

func Test_isTrackedOutputResource(t *testing.T) {
	t.Parallel()

	tests := []struct {
		id      string
		tracked bool
	}{
		{id: "/planes/radius/local/resourceGroups/g/providers/Radius.Compute/containers/vote", tracked: true},
		{id: "/planes/radius/local/resourceGroups/g/providers/Radius.Data/postgreSqlDatabases/db", tracked: true},
		{id: "/planes/radius/local/resourceGroups/g/providers/Applications.Core/applications/app", tracked: true},
		{id: "/planes/radius/local/resourceGroups/g/providers/Radius.Core/applications/app", tracked: false},
		{id: "/planes/radius/local/resourceGroups/g/providers/radius.core/environments/env", tracked: false},
		{id: "not-an-id", tracked: true},
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.tracked, isTrackedOutputResource(tt.id))
			require.Equal(t, !tt.tracked, isCoreInfrastructureResource(tt.id))
		})
	}
}

func Test_untrackedDeleteOrder(t *testing.T) {
	t.Parallel()

	const p = "/planes/radius/local/resourceGroups/g/providers/"
	got := untrackedDeleteOrder([]string{
		p + "Radius.Core/recipePacks/pack",
		p + "Radius.Compute/containers/vote",
		p + "Radius.Core/environments/env",
		p + "Radius.Core/applications/app",
	})
	require.Equal(t, []string{
		p + "Radius.Core/applications/app",
		p + "Radius.Core/environments/env",
		p + "Radius.Core/recipePacks/pack",
	}, got)
}

func Test_deleteUntrackedResources_ResolvesAPIVersionAndOrdersDeletes(t *testing.T) {
	t.Parallel()

	const (
		prefix  = "/planes/radius/local/resourceGroups/test-rg/providers/"
		packID  = prefix + "Radius.Core/recipePacks/pack"
		voteID  = prefix + "Radius.Compute/containers/vote"
		envID   = prefix + "Radius.Core/environments/env"
		appID   = prefix + "Radius.Core/applications/app"
		summary = "/planes/radius/local/providers/Radius.Core"
	)

	var deletedOrder []string
	gotAPIVersions := map[string]string{}

	mux := http.NewServeMux()
	mux.HandleFunc(summary, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name": "Radius.Core",
			"resourceTypes": map[string]any{
				"applications": map[string]any{"apiVersions": map[string]any{"2025-08-01-preview": map[string]any{}}},
				"environments": map[string]any{"apiVersions": map[string]any{"2025-08-01-preview": map[string]any{}}},
				"recipePacks":  map[string]any{"apiVersions": map[string]any{"2025-08-01-preview": map[string]any{}}},
			},
		})
	})
	for _, id := range []string{appID, envID, packID} {
		mux.HandleFunc(id, func(w http.ResponseWriter, req *http.Request) {
			require.Equal(t, http.MethodDelete, req.Method)
			deletedOrder = append(deletedOrder, req.URL.Path)
			gotAPIVersions[req.URL.Path] = req.URL.Query().Get("api-version")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{})
		})
	}

	srv := httptest.NewServer(mux)
	defer srv.Close()

	conn, err := sdk.NewDirectConnection(srv.URL)
	require.NoError(t, err)
	deploymentsClient, err := sdkclients.NewResourceDeploymentsClient(&sdkclients.Options{
		Cred:             &aztoken.AnonymousCredential{},
		BaseURI:          conn.Endpoint(),
		ARMClientOptions: sdk.NewClientOptions(conn),
	})
	require.NoError(t, err)

	r := &DeploymentTemplateReconciler{
		Radius:                    NewRadiusClient(conn),
		ResourceDeploymentsClient: deploymentsClient,
	}

	err = r.deleteUntrackedResources(context.Background(), nil, []string{packID, voteID, envID, appID})
	require.NoError(t, err)
	require.Equal(t, []string{appID, envID, packID}, deletedOrder)
	for _, id := range []string{appID, envID, packID} {
		require.Equal(t, "2025-08-01-preview", gotAPIVersions[id])
	}
}
