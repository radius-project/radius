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

package api

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/hostoptions"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
)

const (
	awsPlaneID    = "/planes/aws/aws"
	azurePlaneID  = "/planes/azure/azurecloud"
	radiusPlaneID = "/planes/radius/local"
)

// planeStore is a database client that lets a test act between the calls that configure the default planes.
type planeStore struct {
	database.Client
	afterGet func()
	save     func() error
}

func (s *planeStore) Get(ctx context.Context, id string, options ...database.GetOptions) (*database.Object, error) {
	obj, err := s.Client.Get(ctx, id, options...)
	if s.afterGet != nil {
		s.afterGet()
	}
	return obj, err
}

func (s *planeStore) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	if s.save != nil {
		return s.save()
	}
	return s.Client.Save(ctx, obj, options...)
}

// planeSettings returns the default planes of a release. Like in the Helm chart, only the settings of the Radius plane
// differ between releases.
func planeSettings(release string) []ucp.Plane {
	return []ucp.Plane{
		{ID: radiusPlaneID, Properties: ucp.PlaneProperties{Kind: "UCPNative", ResourceProviders: map[string]string{
			"Radius.Core":         "http://applications-rp." + release + ":5443",
			"Microsoft.Resources": "http://bicep-de." + release + ":6443",
		}}},
		{ID: awsPlaneID, Properties: ucp.PlaneProperties{Kind: "AWS"}},
		{ID: azurePlaneID, Properties: ucp.PlaneProperties{Kind: "Azure", URL: "https://management.azure.com"}},
	}
}

func startPlanes(ctx context.Context, client database.Client, planes []ucp.Plane) error {
	service := &Service{options: &ucp.Options{
		Config: &ucp.Config{
			Environment:    hostoptions.EnvironmentOptions{RoleLocation: v1.LocationGlobal},
			Initialization: ucp.InitializationConfig{Planes: planes},
		},
		DatabaseProvider: databaseprovider.FromClient(client),
	}}
	return service.configureDefaultPlanes(ctx)
}

func storedPlanes(t *testing.T, client database.Client) map[string]*database.Object {
	t.Helper()
	stored := map[string]*database.Object{}
	for _, id := range []string{radiusPlaneID, awsPlaneID, azurePlaneID} {
		obj, err := client.Get(t.Context(), id)
		require.NoError(t, err)
		stored[id] = obj
	}
	return stored
}

func requirePlaneSettings(t *testing.T, client database.Client, planes []ucp.Plane) {
	t.Helper()
	for id, obj := range storedPlanes(t, client) {
		require.Equal(t, string(v1.ProvisioningStateSucceeded), obj.Data.(map[string]any)["provisioningState"], id)
	}

	radius, err := database.GetResource[datamodel.RadiusPlane](t.Context(), client, radiusPlaneID)
	require.NoError(t, err)
	require.Equal(t, planes[0].Properties.ResourceProviders, radius.Properties.ResourceProviders)
	azure, err := database.GetResource[datamodel.AzurePlane](t.Context(), client, azurePlaneID)
	require.NoError(t, err)
	require.Equal(t, planes[2].Properties.URL, azure.Properties.URL)
}

// Test_ConfigureDefaultPlanes_AnotherCopyStarts starts a second copy of UCP after the first one has read the Radius
// plane and before it saves it, which can happen when both start at the same time.
func Test_ConfigureDefaultPlanes_AnotherCopyStarts(t *testing.T) {
	tests := []struct {
		name   string
		stored string
		copy   string
		other  string
		want   string
	}{
		{name: "first install", copy: "v1", other: "v1", want: "v1"},
		{name: "restart", stored: "v1", copy: "v1", other: "v1", want: "v1"},
		{name: "upgrade", stored: "v1", copy: "v2", other: "v2", want: "v2"},
		{name: "new version while the old version starts", stored: "v1", copy: "v2", other: "v1", want: "v2"},
		{name: "old version while the new version starts", stored: "v1", copy: "v1", other: "v2", want: "v2"},
		{name: "last copy to save wins", stored: "v0", copy: "v1", other: "v2", want: "v1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := inmemory.NewClient()
			if tt.stored != "" {
				require.NoError(t, startPlanes(t.Context(), client, planeSettings(tt.stored)))
			}

			store := &planeStore{Client: client, afterGet: sync.OnceFunc(func() {
				require.NoError(t, startPlanes(t.Context(), client, planeSettings(tt.other)))
			})}
			require.NoError(t, startPlanes(t.Context(), store, planeSettings(tt.copy)))
			requirePlaneSettings(t, client, planeSettings(tt.want))
		})
	}
}

func Test_ConfigureDefaultPlanes_ManyCopiesStart(t *testing.T) {
	const copies = 10
	client := inmemory.NewClient()
	require.NoError(t, startPlanes(t.Context(), client, planeSettings("v1")))

	var allRead sync.WaitGroup
	allRead.Add(copies)
	errs := make(chan error, copies)
	for i := range copies {
		go func() {
			store := &planeStore{Client: client, afterGet: sync.OnceFunc(func() {
				allRead.Done()
				allRead.Wait()
			})}
			errs <- startPlanes(t.Context(), store, planeSettings([]string{"v1", "v2"}[i%2]))
		}()
	}
	for range copies {
		require.NoError(t, <-errs)
	}
	requirePlaneSettings(t, client, planeSettings("v2"))
}

func Test_ConfigureDefaultPlanes_SavesOnlyChanges(t *testing.T) {
	client := inmemory.NewClient()
	require.NoError(t, startPlanes(t.Context(), client, planeSettings("v1")))
	created := storedPlanes(t, client)
	require.NoError(t, startPlanes(t.Context(), client, planeSettings("v1")))
	require.Equal(t, created, storedPlanes(t, client))

	changes := []struct {
		name  string
		id    string
		field string
		value any
	}{
		{name: "resource providers", id: radiusPlaneID, field: "properties", value: map[string]any{"resourceProviders": map[string]any{"Radius.Core": "http://changed"}}},
		{name: "URL", id: azurePlaneID, field: "properties", value: map[string]any{"URL": "http://changed"}},
		{name: "tags", id: awsPlaneID, field: "tags", value: map[string]any{"changed": "true"}},
		{name: "provisioning state", id: awsPlaneID, field: "provisioningState", value: string(v1.ProvisioningStateFailed)},
	}
	for _, change := range changes {
		t.Run(change.name, func(t *testing.T) {
			obj, err := client.Get(t.Context(), change.id)
			require.NoError(t, err)
			data := obj.Data.(map[string]any)
			original := data[change.field]
			data[change.field] = change.value
			require.NoError(t, client.Save(t.Context(), obj))

			require.NoError(t, startPlanes(t.Context(), client, planeSettings("v1")))
			restored := storedPlanes(t, client)[change.id].Data.(map[string]any)
			require.Equal(t, original, restored[change.field])
		})
	}
}

func Test_ConfigureDefaultPlanes_SaveFails(t *testing.T) {
	unavailable := errors.New("the database is unavailable")
	tests := []struct {
		name  string
		err   error
		saves int
	}{
		{name: "save error", err: unavailable, saves: 1},
		{name: "conflict that does not clear", err: &database.ErrConcurrency{}, saves: maxPlaneAttempts},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			saves := 0
			store := &planeStore{Client: inmemory.NewClient(), save: func() error {
				saves++
				return tt.err
			}}
			err := startPlanes(t.Context(), store, planeSettings("v1"))
			require.ErrorIs(t, err, tt.err)
			require.ErrorContains(t, err, radiusPlaneID)
			require.Equal(t, tt.saves, saves)
		})
	}
}
