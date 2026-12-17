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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"

	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	"github.com/radius-project/radius/pkg/sdk"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
)

func Test_isTrackedOutputResource(t *testing.T) {
	t.Parallel()

	const p = "/planes/radius/local/resourceGroups/g/providers/"
	tests := []struct {
		id      string
		tracked bool
		core    bool
	}{
		{id: p + "Radius.Compute/containers/vote", tracked: true},
		{id: p + "Radius.Data/postgreSqlDatabases/db", tracked: true},
		{id: p + "Applications.Core/applications/app", tracked: true},
		{id: p + "Radius.Core/applications/app", tracked: false, core: true},
		{id: p + "radius.core/Applications/app", tracked: false, core: true},
		{id: p + "radius.core/environments/env", tracked: true, core: true},
		{id: p + "Radius.Core/recipePacks/pack", tracked: true, core: true},
		{id: "not-an-id", tracked: true},
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.tracked, isTrackedOutputResource(tt.id))
			require.Equal(t, tt.core, isCoreInfrastructureResource(tt.id))
		})
	}
}

func Test_outputDeletePriority(t *testing.T) {
	t.Parallel()

	const p = "/planes/radius/local/resourceGroups/g/providers/"
	tests := []struct {
		id       string
		priority int
	}{
		{id: p + "Radius.Compute/containers/vote", priority: 0},
		{id: p + "Applications.Core/applications/app", priority: 1},
		{id: p + "Applications.Core/environments/env", priority: 1},
		{id: p + "Radius.Core/applications/app", priority: 2},
		{id: p + "Radius.Core/environments/env", priority: 3},
		{id: p + "Radius.Core/recipePacks/pack", priority: 4},
		{id: p + "Radius.Core/otherKind/custom", priority: 5},
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			t.Parallel()
			got, err := outputDeletePriority(tt.id)
			require.NoError(t, err)
			require.Equal(t, tt.priority, got)
		})
	}
}

func Test_DeploymentTemplateReconciler_CoordinatorResolvesAPIVersionAndPollsAsyncCoreDeletes(t *testing.T) {
	t.Parallel()

	const (
		prefix         = "/planes/radius/local/resourceGroups/test/providers/"
		packID         = prefix + "Radius.Core/recipePacks/pack"
		voteID         = prefix + "Radius.Compute/containers/vote"
		envID          = prefix + "Radius.Core/environments/env"
		appID          = prefix + "Radius.Core/applications/app"
		coreSummary    = "/planes/radius/local/providers/Radius.Core"
		computeSummary = "/planes/radius/local/providers/Radius.Compute"
	)

	var deletedOrder []string
	gotAPIVersions := map[string]string{}
	opPollCounts := map[string]int{}

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc(coreSummary, func(w http.ResponseWriter, req *http.Request) {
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
	mux.HandleFunc(computeSummary, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name": "Radius.Compute",
			"resourceTypes": map[string]any{
				"containers": map[string]any{"apiVersions": map[string]any{"2025-08-01-preview": map[string]any{}}},
			},
		})
	})
	for _, item := range []struct {
		id     string
		opPath string
	}{
		{id: voteID, opPath: "/planes/radius/local/providers/Radius.Compute/locations/global/operationStatuses/op-vote"},
		{id: appID, opPath: "/planes/radius/local/providers/Radius.Core/locations/global/operationStatuses/op-app"},
		{id: envID, opPath: "/planes/radius/local/providers/Radius.Core/locations/global/operationStatuses/op-env"},
		{id: packID, opPath: "/planes/radius/local/providers/Radius.Core/locations/global/operationStatuses/op-pack"},
	} {
		mux.HandleFunc(item.id, func(w http.ResponseWriter, req *http.Request) {
			require.Equal(t, http.MethodDelete, req.Method)
			deletedOrder = append(deletedOrder, req.URL.Path)
			gotAPIVersions[req.URL.Path] = req.URL.Query().Get("api-version")
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Azure-AsyncOperation", srv.URL+item.opPath+"?api-version=2025-08-01-preview")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "Deleting"})
		})
		mux.HandleFunc(item.opPath, func(w http.ResponseWriter, req *http.Request) {
			opPollCounts[item.opPath]++
			status := "InProgress"
			if opPollCounts[item.opPath] >= 2 {
				status = "Succeeded"
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     item.opPath,
				"name":   "op",
				"status": status,
			})
		})
	}

	srv = httptest.NewServer(mux)
	defer srv.Close()

	conn, err := sdk.NewDirectConnection(srv.URL)
	require.NoError(t, err)
	deploymentsClient, err := sdkclients.NewResourceDeploymentsClient(&sdkclients.Options{
		Cred:             &aztoken.AnonymousCredential{},
		BaseURI:          conn.Endpoint(),
		ARMClientOptions: sdk.NewClientOptions(conn),
	})
	require.NoError(t, err)

	f := newTemplateReconcileFixture(t)
	f.runningPut()
	f.completePut(packID, voteID, envID, appID)
	f.ready()

	// Update template to return no outputs; the real coordinator must mark all outputs PendingDelete,
	// resolve 2025-08-01-preview via UCP provider metadata, poll async DELETE operations, and complete
	// cleanup in dependency order (vote -> app -> env -> pack) before reporting Ready.
	f.changeTemplate(`{"resources":[]}`)
	f.runningPut()
	f.completePut()

	radiusClient := NewRadiusClient(conn)
	for range 60 {
		owner := f.owner()
		if owner.Status.Phrase == radappiov1alpha3.DeploymentTemplatePhraseReady && len(owner.Status.Coordinator.Outputs) == 0 {
			break
		}
		r := &DeploymentTemplateReconciler{
			Client:                    f.client,
			APIReader:                 f.reader,
			Scheme:                    f.scheme,
			Radius:                    radiusClient,
			ResourceDeploymentsClient: deploymentsClient,
			EventRecorder:             record.NewFakeRecorder(100),
		}
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: f.key})
		require.NoError(t, err)
	}

	owner := f.owner()
	require.Equal(t, radappiov1alpha3.DeploymentTemplatePhraseReady, owner.Status.Phrase)
	require.Empty(t, owner.Status.Coordinator.Outputs)
	require.Equal(t, []string{voteID, appID, envID, packID}, deletedOrder)
	for _, id := range []string{voteID, appID, envID, packID} {
		require.Equal(t, "2025-08-01-preview", gotAPIVersions[id])
	}
}
