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

package ucp

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	armrpc_controller "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

const outputDeleteResource = "/planes/radius/local/resourceGroups/dev/providers/Applications.Core/containers/web"

func saveOutputDeleteObject(t *testing.T, db database.Client, id string, data any) {
	t.Helper()
	require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: id}, Data: data}))
}

// outputDeleteRegistry stores the plane, resource group, type, location and
// provider summary UCP's proxy and version resolver read for id.
func outputDeleteRegistry(t *testing.T, id resources.ID, address string, summary datamodel.ResourceProviderSummaryPropertiesResourceType) database.Client {
	t.Helper()
	db := inmemory.NewClient()
	saveOutputDeleteObject(t, db, id.PlaneScope(), &datamodel.RadiusPlane{})
	saveOutputDeleteObject(t, db, id.RootScope(), &datamodel.ResourceGroup{})
	typeID, err := datamodel.ResourceTypeIDFromResourceID(id)
	require.NoError(t, err)
	saveOutputDeleteObject(t, db, typeID.String(), &datamodel.ResourceType{})
	locationID, err := datamodel.ResourceProviderLocationIDFromResourceID(id, "global")
	require.NoError(t, err)
	versions := map[string]datamodel.LocationAPIVersionConfiguration{}
	for v := range summary.APIVersions {
		versions[v] = datamodel.LocationAPIVersionConfiguration{}
	}
	saveOutputDeleteObject(t, db, locationID.String(), &datamodel.Location{Properties: datamodel.LocationProperties{
		Address:       &address,
		ResourceTypes: map[string]datamodel.LocationResourceTypeConfiguration{"containers": {APIVersions: versions}},
	}})
	summaryID, err := datamodel.ResourceProviderSummaryIDFromParts(id.PlaneScope(), id.ProviderNamespace())
	require.NoError(t, err)
	saveOutputDeleteObject(t, db, summaryID.String(), &datamodel.ResourceProviderSummary{Properties: datamodel.ResourceProviderSummaryProperties{
		ResourceTypes: map[string]datamodel.ResourceProviderSummaryPropertiesResourceType{"containers": summary},
	}})
	return db
}

func outputDeleteVersions(versions ...string) map[string]datamodel.ResourceProviderSummaryPropertiesAPIVersion {
	out := map[string]datamodel.ResourceProviderSummaryPropertiesAPIVersion{}
	for _, v := range versions {
		out[v] = datamodel.ResourceProviderSummaryPropertiesAPIVersion{}
	}
	return out
}

func TestResolveOutputDeleteAPIVersion(t *testing.T) {
	id := resources.MustParse(outputDeleteResource)
	for name, tc := range map[string]struct {
		id      string
		summary datamodel.ResourceProviderSummaryPropertiesResourceType
		want    string
	}{
		"default": {summary: datamodel.ResourceProviderSummaryPropertiesResourceType{
			DefaultAPIVersion: new("2025-08-01-preview"), APIVersions: outputDeleteVersions("2023-10-01-preview", "2025-08-01-preview"),
		}, want: "2025-08-01-preview"},
		"unsupported default": {summary: datamodel.ResourceProviderSummaryPropertiesResourceType{
			DefaultAPIVersion: new("2030-01-01"), APIVersions: outputDeleteVersions("2025-08-01-preview", "2023-10-01-preview"),
		}, want: "2023-10-01-preview"},
		"stored casing differs": {
			id:      "/planes/radius/local/resourcegroups/dev/providers/applications.core/Containers/web",
			summary: datamodel.ResourceProviderSummaryPropertiesResourceType{APIVersions: outputDeleteVersions("2023-10-01-preview")},
			want:    "2023-10-01-preview",
		},
		"no versions":     {summary: datamodel.ResourceProviderSummaryPropertiesResourceType{}},
		"unregistered":    {id: "/planes/radius/local/resourceGroups/dev/providers/Applications.Core/gateways/g", summary: datamodel.ResourceProviderSummaryPropertiesResourceType{APIVersions: outputDeleteVersions("2023-10-01-preview")}},
		"other provider":  {id: "/planes/radius/local/resourceGroups/dev/providers/Radius.Compute/containers/web"},
		"not radius":      {id: "/planes/aws/aws/accounts/000/regions/us-east-1/providers/AWS.S3/Bucket/b"},
		"not ucp-managed": {id: "/subscriptions/s/resourceGroups/dev/providers/Applications.Core/containers/web"},
	} {
		t.Run(name, func(t *testing.T) {
			db := outputDeleteRegistry(t, id, "http://unused", tc.summary)
			target := id
			if tc.id != "" {
				target = resources.MustParse(tc.id)
			}
			got, err := resolveAPIVersion(t.Context(), db, target)
			if tc.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// outputDeleteDownstream records the requests the provider receives.
type outputDeleteDownstream struct {
	mu       sync.Mutex
	status   int
	requests []string
}

func (d *outputDeleteDownstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.requests = append(d.requests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery+" "+r.Header.Get("X-Bound"))
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodDelete {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(d.status)
}

func TestOutputDeleteDispatcher(t *testing.T) {
	id := resources.MustParse(outputDeleteResource)
	refused := errors.New("bind refused")
	for name, tc := range map[string]struct {
		status  int
		force   bool
		bindErr error
		// forwarded is the DELETE the provider should receive, if any.
		forwarded bool
		wantErr   bool
	}{
		"accepted":         {status: http.StatusOK, forwarded: true},
		"accepted async":   {status: http.StatusAccepted, forwarded: true},
		"forced":           {status: http.StatusAccepted, force: true, forwarded: true},
		"provider refused": {status: http.StatusInternalServerError, forwarded: true, wantErr: true},
		"binder refused":   {status: http.StatusOK, bindErr: refused, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			downstream := &outputDeleteDownstream{status: tc.status}
			server := httptest.NewServer(downstream)
			t.Cleanup(server.Close)
			db := outputDeleteRegistry(t, id, server.URL, datamodel.ResourceProviderSummaryPropertiesResourceType{
				APIVersions: outputDeleteVersions("2023-10-01-preview"),
			})
			// An accepted async delete queues UCP's tracked-resource update.
			status := statusmanager.NewMockStatusManager(gomock.NewController(t))
			status.EXPECT().QueueAsyncOperation(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			d := &outputDeleteDispatcher{
				options: armrpc_controller.Options{
					Address: "localhost:9443", DatabaseClient: db, PathBase: "/apis/api.ucp.dev/v1alpha3", StatusManager: status,
				},
				transport: http.DefaultTransport,
			}
			var paths, queries []string
			err := d.DispatchOutputDelete(t.Context(), id, tc.force, func(req *http.Request, escapedPath string) (*http.Request, error) {
				paths = append(paths, req.Method+" "+escapedPath)
				queries = append(queries, req.URL.RawQuery)
				if tc.bindErr != nil {
					return nil, tc.bindErr
				}
				req.Header.Set("X-Bound", "yes")
				return req, nil
			})
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, []string{"DELETE " + outputDeleteResource}, paths, "the binder sees the exact delete once, without the path base")
			var deletes []string
			for _, r := range downstream.requests {
				if r[:len(http.MethodDelete)] == http.MethodDelete {
					deletes = append(deletes, r)
				}
			}
			if !tc.forwarded {
				require.Empty(t, deletes, "a refused binding is never forwarded")
				return
			}
			query := "api-version=2023-10-01-preview"
			if tc.force {
				query += "&force=true"
			}
			require.Equal(t, []string{query}, queries, "the binder pins the query the provider receives")
			require.Equal(t, []string{"DELETE " + outputDeleteResource + "?" + query + " yes"}, deletes)
		})
	}
}
