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

package initializer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/cli/manifest"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/defaults"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeploymentEngineEndpointCanonicalPlane(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		plane string
		valid bool
	}{
		{plane: "/PLANES/RADIUS/LOCAL", valid: true},
		{plane: "/plane\u017f/radius/local"},
	} {
		t.Run(tc.plane, func(t *testing.T) {
			config := &ucp.Config{}
			config.Initialization.Planes = []ucp.Plane{{
				ID: tc.plane,
				Properties: ucp.PlaneProperties{ResourceProviders: map[string]string{
					"Microsoft.Resources": "http://bicep-de.radius-system:6443",
				}},
			}}
			endpoint, err := deploymentEngineEndpoint(config)
			if tc.valid {
				require.NoError(t, err)
				require.Equal(t, "http://bicep-de.radius-system:6443", endpoint)
				return
			}
			require.ErrorContains(t, err, "requires a Microsoft.Resources endpoint")
			require.Empty(t, endpoint)
		})
	}
}

func Test_registerResourceProviderDirect(t *testing.T) {
	t.Parallel()

	t.Run("registers all resources for a simple manifest", func(t *testing.T) {
		t.Parallel()
		dbClient := inmemory.NewClient()

		rp := createTestResourceProvider()
		err := registerResourceProviderDirect(t.Context(), dbClient, "local", rp)
		require.NoError(t, err)

		// Verify resource provider was saved
		obj, err := dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/MyCompany.Resources")
		require.NoError(t, err)

		rpModel := &datamodel.ResourceProvider{}
		require.NoError(t, obj.As(rpModel))
		assert.Equal(t, "MyCompany.Resources", rpModel.Name)
		assert.Equal(t, datamodel.ResourceProviderResourceType, rpModel.Type)
		assert.Equal(t, v1.ProvisioningStateSucceeded, rpModel.InternalMetadata.AsyncProvisioningState)
		assert.Equal(t, "global", rpModel.Location)

		// Verify resource type was saved
		obj, err = dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/MyCompany.Resources/resourceTypes/widgets")
		require.NoError(t, err)

		rtModel := &datamodel.ResourceType{}
		require.NoError(t, obj.As(rtModel))
		assert.Equal(t, "widgets", rtModel.Name)
		assert.Equal(t, datamodel.ResourceTypeResourceType, rtModel.Type)
		assert.Equal(t, v1.ProvisioningStateSucceeded, rtModel.InternalMetadata.AsyncProvisioningState)

		// Verify API version was saved
		obj, err = dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/MyCompany.Resources/resourceTypes/widgets/apiVersions/2023-10-01-preview")
		require.NoError(t, err)

		avModel := &datamodel.APIVersion{}
		require.NoError(t, obj.As(avModel))
		assert.Equal(t, "2023-10-01-preview", avModel.Name)
		assert.Equal(t, datamodel.APIVersionResourceType, avModel.Type)

		// Verify location was saved
		obj, err = dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/MyCompany.Resources/locations/global")
		require.NoError(t, err)

		locModel := &datamodel.Location{}
		require.NoError(t, obj.As(locModel))
		assert.Equal(t, "global", locModel.Name)
		assert.Equal(t, "http://localhost:8080", *locModel.Properties.Address)
		assert.Contains(t, locModel.Properties.ResourceTypes, "widgets")
		assert.Contains(t, locModel.Properties.ResourceTypes["widgets"].APIVersions, "2023-10-01-preview")

		// Verify summary was saved
		obj, err = dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviderSummaries/MyCompany.Resources")
		require.NoError(t, err)

		summaryModel := &datamodel.ResourceProviderSummary{}
		require.NoError(t, obj.As(summaryModel))
		assert.Contains(t, summaryModel.Properties.Locations, "global")
		assert.Contains(t, summaryModel.Properties.ResourceTypes, "widgets")
		assert.Contains(t, summaryModel.Properties.ResourceTypes["widgets"].APIVersions, "2023-10-01-preview")
	})

	t.Run("registers provider with multiple types and versions", func(t *testing.T) {
		t.Parallel()
		dbClient := inmemory.NewClient()

		rp := createTestResourceProviderMultiType()
		err := registerResourceProviderDirect(t.Context(), dbClient, "local", rp)
		require.NoError(t, err)

		// Verify both resource types exist
		for _, typeName := range []string{"typeA", "typeB"} {
			_, err := dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/Multi.Provider/resourceTypes/"+typeName)
			require.NoError(t, err, "expected resource type %s to exist", typeName)
		}

		// Verify typeA has two API versions
		for _, version := range []string{"2023-01-01", "2024-01-01"} {
			_, err := dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/Multi.Provider/resourceTypes/typeA/apiVersions/"+version)
			require.NoError(t, err, "expected API version %s to exist for typeA", version)
		}

		// Verify summary has both types
		obj, err := dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviderSummaries/Multi.Provider")
		require.NoError(t, err)

		summaryModel := &datamodel.ResourceProviderSummary{}
		require.NoError(t, obj.As(summaryModel))
		assert.Len(t, summaryModel.Properties.ResourceTypes, 2)
		assert.Len(t, summaryModel.Properties.ResourceTypes["typeA"].APIVersions, 2)
		assert.Len(t, summaryModel.Properties.ResourceTypes["typeB"].APIVersions, 1)
	})

	t.Run("registers provider with no location defaults to global", func(t *testing.T) {
		t.Parallel()
		dbClient := inmemory.NewClient()

		rp := createTestResourceProvider()
		rp.Location = nil
		err := registerResourceProviderDirect(t.Context(), dbClient, "local", rp)
		require.NoError(t, err)

		// Location should default to "global"
		obj, err := dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/MyCompany.Resources/locations/global")
		require.NoError(t, err)

		locModel := &datamodel.Location{}
		require.NoError(t, obj.As(locModel))
		assert.Equal(t, "global", locModel.Name)
		assert.Nil(t, locModel.Properties.Address) // No address when location is nil
	})

	t.Run("is idempotent", func(t *testing.T) {
		t.Parallel()
		dbClient := inmemory.NewClient()

		rp := createTestResourceProvider()

		// Register twice
		err := registerResourceProviderDirect(t.Context(), dbClient, "local", rp)
		require.NoError(t, err)

		err = registerResourceProviderDirect(t.Context(), dbClient, "local", rp)
		require.NoError(t, err)

		// Should still be readable
		obj, err := dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/MyCompany.Resources")
		require.NoError(t, err)
		require.NotNil(t, obj)
	})

}

const (
	testRootScope  = "/planes/radius/local"
	testProviderID = testRootScope + "/providers/System.Resources/resourceProviders/Radius.Test"
	testLocationID = testProviderID + "/locations/global"
	testSummaryID  = testRootScope + "/providers/System.Resources/resourceProviderSummaries/Radius.Test"
	testAPIVersion = "2026-01-01-preview"
)

func Test_registerResourceProviderDirect_UserTypes(t *testing.T) {
	t.Parallel()

	t.Run("lists a user type again after an earlier release dropped it", func(t *testing.T) {
		t.Parallel()
		dbClient := inmemory.NewClient()
		register(t, dbClient, builtInProvider("widgets"))
		saveUserTypeRecords(t, dbClient, testProviderID, "gadgets")
		// A leftover from a built-in type of the same name that an earlier release shipped.
		require.NoError(t, saveResource(t.Context(), dbClient, testProviderID+"/resourceTypes/gadgets/apiVersions/2020-01-01", datamodel.APIVersion{Name: "2020-01-01"}))
		require.ElementsMatch(t, []string{"widgets"}, listedTypes(t, dbClient))

		register(t, dbClient, builtInProvider("widgets"))

		require.ElementsMatch(t, []string{"widgets", "gadgets"}, listedTypes(t, dbClient))
		location := getRecord[datamodel.Location](t, dbClient, testLocationID)
		require.Equal(t, map[string]datamodel.LocationAPIVersionConfiguration{testAPIVersion: {}}, location.Properties.ResourceTypes["gadgets"].APIVersions)
		summary := getRecord[datamodel.ResourceProviderSummary](t, dbClient, testSummaryID)
		require.Equal(t, datamodel.ResourceProviderSummaryPropertiesResourceType{
			DefaultAPIVersion: new(testAPIVersion),
			Capabilities:      []string{datamodel.CapabilityManualResourceProvisioning},
			Description:       new("user type"),
			Icon:              new("<svg/>"),
			IconHash:          new("hash"),
			APIVersions: map[string]datamodel.ResourceProviderSummaryPropertiesAPIVersion{
				testAPIVersion: {Schema: map[string]any{"type": "object"}},
			},
		}, summary.Properties.ResourceTypes["gadgets"])
	})

	t.Run("built-in type wins over a user type of the same name", func(t *testing.T) {
		t.Parallel()
		dbClient := inmemory.NewClient()
		register(t, dbClient, builtInProvider("widgets"))
		addUserType(t, dbClient, "Gadgets")

		register(t, dbClient, builtInProvider("widgets", "gadgets"))

		require.ElementsMatch(t, []string{"widgets", "gadgets"}, listedTypes(t, dbClient))
		resourceType := getRecord[datamodel.ResourceType](t, dbClient, testProviderID+"/resourceTypes/gadgets")
		require.Equal(t, "built-in type", *resourceType.Properties.Description)
		location := getRecord[datamodel.Location](t, dbClient, testLocationID)
		require.NotContains(t, location.Properties.ResourceTypes["gadgets"].APIVersions, testAPIVersion)

		// The release owns the type from now on, so it goes away when a later release drops it.
		register(t, dbClient, builtInProvider("widgets"))
		require.ElementsMatch(t, []string{"widgets"}, listedTypes(t, dbClient))
	})

	t.Run("a dropped built-in type stays gone until a user registers it", func(t *testing.T) {
		t.Parallel()
		dbClient := inmemory.NewClient()
		register(t, dbClient, builtInProvider("widgets", "gadgets"))

		register(t, dbClient, builtInProvider("widgets"))
		require.ElementsMatch(t, []string{"widgets"}, listedTypes(t, dbClient))

		addUserType(t, dbClient, "gadgets")
		register(t, dbClient, builtInProvider("widgets"))
		require.ElementsMatch(t, []string{"widgets", "gadgets"}, listedTypes(t, dbClient))
	})

	t.Run("keeps one entry when its casing differs from the type's record", func(t *testing.T) {
		t.Parallel()
		dbClient := inmemory.NewClient()
		register(t, dbClient, builtInProvider("widgets"))
		addUserType(t, dbClient, "Gadgets")
		saveUserTypeRecords(t, dbClient, testProviderID, "gadgets")

		register(t, dbClient, builtInProvider("widgets"))

		require.ElementsMatch(t, []string{"widgets", "Gadgets"}, listedTypes(t, dbClient))
	})

	for _, state := range []v1.ProvisioningState{v1.ProvisioningStateAccepted, v1.ProvisioningStateFailed} {
		t.Run(fmt.Sprintf("keeps a listed type in state %s but does not list an unlisted one", state), func(t *testing.T) {
			t.Parallel()
			dbClient := inmemory.NewClient()
			register(t, dbClient, builtInProvider("widgets"))
			addUserType(t, dbClient, "gadgets")
			saveUserTypeRecords(t, dbClient, testProviderID, "gizmos")
			for _, typeName := range []string{"gadgets", "gizmos"} {
				require.NoError(t, updateRecord(t.Context(), dbClient, testProviderID+"/resourceTypes/"+typeName, func(resourceType *datamodel.ResourceType) error {
					resourceType.AsyncProvisioningState = state
					return nil
				}))
			}

			register(t, dbClient, builtInProvider("widgets"))

			require.ElementsMatch(t, []string{"widgets", "gadgets"}, listedTypes(t, dbClient))
		})
	}

	t.Run("does not route a listed type that the location leaves out", func(t *testing.T) {
		t.Parallel()
		dbClient := inmemory.NewClient()
		register(t, dbClient, builtInProvider("widgets"))
		addUserType(t, dbClient, "gadgets")
		require.NoError(t, updateRecord(t.Context(), dbClient, testLocationID, func(location *datamodel.Location) error {
			delete(location.Properties.ResourceTypes, "gadgets")
			return nil
		}))

		register(t, dbClient, builtInProvider("widgets"))

		require.NotContains(t, getRecord[datamodel.Location](t, dbClient, testLocationID).Properties.ResourceTypes, "gadgets")
		require.Contains(t, getRecord[datamodel.ResourceProviderSummary](t, dbClient, testSummaryID).Properties.ResourceTypes, "gadgets")
	})

	t.Run("replaces or skips records that cannot be read", func(t *testing.T) {
		t.Parallel()
		dbClient := inmemory.NewClient()
		saveUserTypeRecords(t, dbClient, testProviderID, "gadgets")
		for _, id := range []string{testProviderID, testLocationID, testSummaryID, testProviderID + "/resourceTypes/gizmos"} {
			require.NoError(t, saveResource(t.Context(), dbClient, id, "unreadable"))
		}

		register(t, dbClient, builtInProvider("widgets"))

		require.ElementsMatch(t, []string{"widgets", "gadgets"}, listedTypes(t, dbClient))
	})

	t.Run("ignores user types of a namespace with the same prefix", func(t *testing.T) {
		t.Parallel()
		dbClient := inmemory.NewClient()
		saveUserTypeRecords(t, dbClient, testProviderID+"ing", "gadgets")

		register(t, dbClient, builtInProvider("widgets"))

		require.ElementsMatch(t, []string{"widgets"}, listedTypes(t, dbClient))
	})

	t.Run("keeps tags and other locations but not the address", func(t *testing.T) {
		t.Parallel()
		dbClient := inmemory.NewClient()
		register(t, dbClient, builtInProvider("widgets"))
		require.NoError(t, updateRecord(t.Context(), dbClient, testProviderID, func(provider *datamodel.ResourceProvider) error {
			provider.Tags = map[string]string{"team": "messaging"}
			return nil
		}))
		require.NoError(t, updateRecord(t.Context(), dbClient, testSummaryID, func(summary *datamodel.ResourceProviderSummary) error {
			summary.Properties.Locations["east"] = datamodel.ResourceProviderSummaryPropertiesLocation{}
			return nil
		}))
		require.NoError(t, updateRecord(t.Context(), dbClient, testLocationID, func(location *datamodel.Location) error {
			location.Properties.Address = new("http://dynamic-rp.radius-system:8082")
			return nil
		}))

		register(t, dbClient, builtInProvider("widgets"))

		require.Equal(t, map[string]string{"team": "messaging"}, getRecord[datamodel.ResourceProvider](t, dbClient, testProviderID).Tags)
		locations := getRecord[datamodel.ResourceProviderSummary](t, dbClient, testSummaryID).Properties.Locations
		require.Len(t, locations, 2)
		require.Contains(t, locations, "east")
		require.Nil(t, getRecord[datamodel.Location](t, dbClient, testLocationID).Properties.Address)
	})
}

func Test_registerResourceProviderDirect_Errors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// failOn is the ID that Get fails on, or the resource type that Query fails on.
		failOn   string
		expected string
	}{
		{name: "provider", failOn: testProviderID, expected: "failed to save resource provider Radius.Test: database is down"},
		{name: "summary of a lost type", failOn: testSummaryID, expected: "failed to save location Radius.Test/global: database is down"},
		{
			name:     "resource types",
			failOn:   datamodel.ResourceTypeResourceType,
			expected: "failed to save location Radius.Test/global: failed to list System.Resources/resourceProviders/resourceTypes of " + testProviderID + ": database is down",
		},
		{
			name:     "API versions",
			failOn:   datamodel.APIVersionResourceType,
			expected: "failed to list System.Resources/resourceProviders/resourceTypes/apiVersions of " + testProviderID + "/resourceTypes/gadgets: database is down",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := inmemory.NewClient()
			saveUserTypeRecords(t, db, testProviderID, "gadgets")

			err := registerResourceProviderDirect(t.Context(), &interceptingClient{Client: db, failOn: tc.failOn}, "local", builtInProvider("widgets"))
			require.ErrorContains(t, err, tc.expected)
		})
	}
}

func Test_registerResourceProviderDirect_SaveErrors(t *testing.T) {
	t.Parallel()

	// setup lists three user types, of which gizmos takes the most space.
	setup := func(t *testing.T) *inmemory.Client {
		db := inmemory.NewClient()
		register(t, db, builtInProvider("widgets"))
		for _, typeName := range []string{"gadgets", "gizmos", "gears"} {
			addUserType(t, db, typeName)
		}
		require.NoError(t, updateRecord(t.Context(), db, testSummaryID, func(summary *datamodel.ResourceProviderSummary) error {
			entry := summary.Properties.ResourceTypes["gizmos"]
			entry.Description = new(strings.Repeat("a", 1000))
			summary.Properties.ResourceTypes["gizmos"] = entry
			return nil
		}))
		return db
	}
	// failSummarySave returns err when the summary lists more than limit types.
	failSummarySave := func(limit int, err error) func(obj *database.Object) error {
		return func(obj *database.Object) error {
			if summary, ok := obj.Data.(*datamodel.ResourceProviderSummary); ok && len(summary.Properties.ResourceTypes) > limit {
				return err
			}
			return nil
		}
	}
	tooLarge := &database.ErrTooLarge{Err: errors.New("etcdserver: request is too large")}

	t.Run("leaves out the largest user type when the record is too large", func(t *testing.T) {
		t.Parallel()
		db := setup(t)
		var logs []string
		ctx := logr.NewContext(t.Context(), funcr.New(func(_, args string) { logs = append(logs, args) }, funcr.Options{}))

		client := &interceptingClient{Client: db, saveErr: failSummarySave(3, tooLarge)}
		require.NoError(t, registerResourceProviderDirect(ctx, client, "local", builtInProvider("widgets")))

		summary := getRecord[datamodel.ResourceProviderSummary](t, db, testSummaryID)
		require.ElementsMatch(t, []string{"widgets", "gadgets", "gears"}, slices.Collect(maps.Keys(summary.Properties.ResourceTypes)))
		require.Contains(t, getRecord[datamodel.Location](t, db, testLocationID).Properties.ResourceTypes, "gizmos")
		require.Len(t, logs, 1)
		require.Contains(t, logs[0], `"error"="the resource is too large to store: etcdserver: request is too large"`)
		require.Contains(t, logs[0], `"resourceProvider"="`+testProviderID+`"`)
		require.Contains(t, logs[0], `"resourceTypes"=["gizmos"]`)

		// The type's own record stays, so it is listed again once the record fits.
		register(t, db, builtInProvider("widgets"))
		require.ElementsMatch(t, []string{"widgets", "gadgets", "gears", "gizmos"}, listedTypes(t, db))
	})

	t.Run("leaves a type out of both records when the location is too large", func(t *testing.T) {
		t.Parallel()
		db := setup(t)
		client := &interceptingClient{Client: db, saveErr: func(obj *database.Object) error {
			if location, ok := obj.Data.(*datamodel.Location); ok && len(location.Properties.ResourceTypes) > 3 {
				return tooLarge
			}
			return nil
		}}
		require.NoError(t, registerResourceProviderDirect(t.Context(), client, "local", builtInProvider("widgets")))
		require.ElementsMatch(t, []string{"widgets", "gears", "gizmos"}, listedTypes(t, db))

		register(t, db, builtInProvider("widgets"))
		require.ElementsMatch(t, []string{"widgets", "gadgets", "gears", "gizmos"}, listedTypes(t, db))
	})

	t.Run("fails when the built-in types alone are too large", func(t *testing.T) {
		t.Parallel()
		db := setup(t)
		client := &interceptingClient{Client: db, saveErr: failSummarySave(0, tooLarge)}

		err := registerResourceProviderDirect(t.Context(), client, "local", builtInProvider("widgets"))
		require.ErrorIs(t, err, tooLarge)
		require.ElementsMatch(t, []string{"widgets", "gadgets", "gears", "gizmos"}, listedTypes(t, db))
	})

	t.Run("fails and keeps user types on any other error", func(t *testing.T) {
		t.Parallel()
		db := setup(t)
		attempts := 0
		client := &interceptingClient{Client: db, saveErr: func(obj *database.Object) error {
			if obj.ID != testSummaryID {
				return nil
			}
			attempts++
			return errors.New("etcdserver: request timed out")
		}}

		err := registerResourceProviderDirect(t.Context(), client, "local", builtInProvider("widgets"))
		require.EqualError(t, err, "failed to save resource provider summary Radius.Test: etcdserver: request timed out")
		require.Equal(t, 1, attempts)
		require.ElementsMatch(t, []string{"widgets", "gadgets", "gears", "gizmos"}, listedTypes(t, db))
	})
}

func Test_registerResourceProviderDirect_ConcurrentWrites(t *testing.T) {
	t.Parallel()

	// Each case runs another UCP replica's registration, followed by a user adding a type, right before this replica
	// saves one of the shared records. Both replicas restore gizmos, a user type that an earlier release dropped.
	for _, id := range []string{testLocationID, testSummaryID} {
		for _, firstInstall := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s first install %t", filepath.Base(filepath.Dir(id)), firstInstall), func(t *testing.T) {
				t.Parallel()
				db := inmemory.NewClient()
				if !firstInstall {
					register(t, db, builtInProvider("widgets"))
				}
				saveUserTypeRecords(t, db, testProviderID, "gizmos")

				interrupted := false
				replica := &interceptingClient{Client: db, beforeSave: func(saving string) {
					if saving == id && !interrupted {
						interrupted = true
						register(t, db, builtInProvider("widgets", "sprockets"))
						addUserType(t, db, "gadgets")
					}
				}}
				register(t, replica, builtInProvider("widgets", "sprockets"))

				require.True(t, interrupted)
				require.ElementsMatch(t, []string{"widgets", "sprockets", "gadgets", "gizmos"}, listedTypes(t, db))
			})
		}
	}

	t.Run("built-in type wins when a user registers it during startup", func(t *testing.T) {
		t.Parallel()
		db := inmemory.NewClient()
		register(t, db, builtInProvider("widgets"))
		interrupted := false
		replica := &interceptingClient{Client: db, beforeSave: func(saving string) {
			if saving == testLocationID && !interrupted {
				interrupted = true
				addUserType(t, db, "widgets")
			}
		}}
		register(t, replica, builtInProvider("widgets"))

		location := getRecord[datamodel.Location](t, db, testLocationID)
		require.Equal(t, map[string]datamodel.LocationAPIVersionConfiguration{"2025-08-01-preview": {}}, location.Properties.ResourceTypes["widgets"].APIVersions)
		summary := getRecord[datamodel.ResourceProviderSummary](t, db, testSummaryID)
		require.Equal(t, "built-in type", *summary.Properties.ResourceTypes["widgets"].Description)
	})

	t.Run("does not list a type that is deleted while it is restored", func(t *testing.T) {
		t.Parallel()
		db := inmemory.NewClient()
		register(t, db, builtInProvider("widgets"))
		saveUserTypeRecords(t, db, testProviderID, "gadgets")
		deleted := false
		replica := &interceptingClient{Client: db, beforeSave: func(saving string) {
			if saving == testSummaryID && !deleted {
				// The delete does not change the summary, because it does not list the type yet.
				deleted = true
				typeID := testProviderID + "/resourceTypes/gadgets"
				require.NoError(t, db.Delete(t.Context(), typeID+"/apiVersions/"+testAPIVersion))
				require.NoError(t, db.Delete(t.Context(), typeID))
			}
		}}
		register(t, replica, builtInProvider("widgets"))

		require.True(t, deleted)
		summary := getRecord[datamodel.ResourceProviderSummary](t, db, testSummaryID)
		require.ElementsMatch(t, []string{"widgets"}, slices.Collect(maps.Keys(summary.Properties.ResourceTypes)))
	})

	t.Run("gives up when a record never stops changing", func(t *testing.T) {
		t.Parallel()
		db := inmemory.NewClient()
		register(t, db, builtInProvider("widgets"))
		replica := &interceptingClient{Client: db, beforeSave: func(saving string) {
			if saving == testLocationID {
				require.NoError(t, saveResource(t.Context(), db, testLocationID, datamodel.Location{}))
			}
		}}

		err := registerResourceProviderDirect(t.Context(), replica, "local", builtInProvider("widgets"))
		require.ErrorContains(t, err, testLocationID+" kept changing while it was being updated")
	})
}

// interceptingClient runs beforeSave before every Save and fails the ones that saveErr returns an error for. It fails a
// Get of the ID failOn and a Query for the resource type failOn.
type interceptingClient struct {
	database.Client
	beforeSave func(id string)
	saveErr    func(obj *database.Object) error
	failOn     string
}

func (c *interceptingClient) Get(ctx context.Context, id string, options ...database.GetOptions) (*database.Object, error) {
	if id == c.failOn {
		return nil, errors.New("database is down")
	}
	return c.Client.Get(ctx, id, options...)
}

func (c *interceptingClient) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	if c.beforeSave != nil {
		c.beforeSave(obj.ID)
	}
	if c.saveErr != nil {
		if err := c.saveErr(obj); err != nil {
			return err
		}
	}
	return c.Client.Save(ctx, obj, options...)
}

func (c *interceptingClient) Query(ctx context.Context, query database.Query, options ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	if query.ResourceType == c.failOn {
		return nil, errors.New("database is down")
	}
	return c.Client.Query(ctx, query, options...)
}

func builtInProvider(typeNames ...string) manifest.ResourceProvider {
	rp := manifest.ResourceProvider{Namespace: "Radius.Test", Types: map[string]*manifest.ResourceType{}}
	for _, typeName := range typeNames {
		rp.Types[typeName] = &manifest.ResourceType{
			Description: new("built-in type"),
			APIVersions: map[string]*manifest.ResourceTypeAPIVersion{"2025-08-01-preview": {Schema: map[string]any{}}},
		}
	}
	return rp
}

func register(t *testing.T, dbClient database.Client, rp manifest.ResourceProvider) {
	t.Helper()
	require.NoError(t, registerResourceProviderDirect(t.Context(), dbClient, "local", rp))
}

// saveUserTypeRecords saves a resource type and an API version as the API stores them.
func saveUserTypeRecords(t *testing.T, dbClient database.Client, providerID string, typeName string) (datamodel.ResourceType, datamodel.APIVersion) {
	t.Helper()
	resourceType := datamodel.ResourceType{
		Name:                   typeName,
		UpdatedAPIVersion:      v20231001preview.Version,
		AsyncProvisioningState: v1.ProvisioningStateSucceeded,
		Properties: datamodel.ResourceTypeProperties{
			Capabilities:      []string{datamodel.CapabilityManualResourceProvisioning},
			DefaultAPIVersion: new(testAPIVersion),
			Description:       new("user type"),
			Icon:              new("<svg/>"),
			IconHash:          new("hash"),
		},
	}
	apiVersion := datamodel.APIVersion{
		Name:              testAPIVersion,
		UpdatedAPIVersion: v20231001preview.Version,
		Properties:        datamodel.APIVersionProperties{Schema: map[string]any{"type": "object"}},
	}
	typeID := providerID + "/resourceTypes/" + typeName
	require.NoError(t, saveResource(t.Context(), dbClient, typeID, resourceType))
	require.NoError(t, saveResource(t.Context(), dbClient, typeID+"/apiVersions/"+testAPIVersion, apiVersion))
	return resourceType, apiVersion
}

// addUserType saves a user's type and lists it in the location and summary, like `rad resource-type create`.
func addUserType(t *testing.T, dbClient database.Client, typeName string) {
	t.Helper()
	resourceType, apiVersion := saveUserTypeRecords(t, dbClient, testProviderID, typeName)
	apiVersions := []datamodel.APIVersion{apiVersion}
	require.NoError(t, updateRecord(t.Context(), dbClient, testSummaryID, func(summary *datamodel.ResourceProviderSummary) error {
		summary.Properties.ResourceTypes[typeName] = newSummaryEntry(resourceType, apiVersions)
		return nil
	}))
	require.NoError(t, updateRecord(t.Context(), dbClient, testLocationID, func(location *datamodel.Location) error {
		location.Properties.ResourceTypes[typeName] = newLocationEntry(resourceType, apiVersions)
		return nil
	}))
}

// listedTypes returns the names of the types that the summary lists, and checks that the location lists the same.
func listedTypes(t *testing.T, dbClient database.Client) []string {
	t.Helper()
	listed := slices.Sorted(maps.Keys(getRecord[datamodel.ResourceProviderSummary](t, dbClient, testSummaryID).Properties.ResourceTypes))
	routed := slices.Sorted(maps.Keys(getRecord[datamodel.Location](t, dbClient, testLocationID).Properties.ResourceTypes))
	require.Equal(t, listed, routed)
	return listed
}

func getRecord[T any](t *testing.T, dbClient database.Client, id string) *T {
	t.Helper()
	record, err := database.GetResource[T](t.Context(), dbClient, id)
	require.NoError(t, err)
	return record
}

func Test_Run(t *testing.T) {
	t.Parallel()

	t.Run("no manifest directory skips initialization", func(t *testing.T) {
		t.Parallel()
		svc := newTestService("")
		err := svc.Run(t.Context())
		require.NoError(t, err)
	})

	t.Run("authenticated engine requires a configured endpoint", func(t *testing.T) {
		t.Parallel()
		svc := newTestService("../../../deploy/manifest/built-in-providers/self-hosted")
		svc.options.Config.Routing.AuthenticateDeploymentEngine = true
		err := svc.Run(t.Context())
		require.ErrorContains(t, err, "routing.authenticateDeploymentEngine requires a Microsoft.Resources endpoint on /planes/radius/local")
	})

	// The engine endpoint matches the provider namespace by its lowercased key, as the
	// preflight does, so the address UCP registers is the one it authenticates the engine at.
	t.Run("authenticated engine endpoint matches the namespace without ASCII case", func(t *testing.T) {
		t.Parallel()
		const endpoint = "http://bicep-de.radius-system:6443"
		svc := newTestService("../../../deploy/manifest/built-in-providers/self-hosted")
		svc.options.Config.Routing.AuthenticateDeploymentEngine = true
		svc.options.Config.Initialization.Planes = []ucp.Plane{{
			ID:         "/planes/radius/local",
			Properties: ucp.PlaneProperties{ResourceProviders: map[string]string{"microsoft.resources": endpoint}},
		}}
		dbClient, err := svc.options.DatabaseProvider.GetClient(t.Context())
		require.NoError(t, err)
		require.NoError(t, svc.Run(t.Context()))

		obj, err := dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/Microsoft.Resources/locations/global")
		require.NoError(t, err)
		location := &datamodel.Location{}
		require.NoError(t, obj.As(location))
		require.NotNil(t, location.Properties.Address)
		require.Equal(t, endpoint, *location.Properties.Address)
	})

	t.Run("authenticated engine endpoint under two spellings is ambiguous", func(t *testing.T) {
		t.Parallel()
		svc := newTestService("../../../deploy/manifest/built-in-providers/self-hosted")
		svc.options.Config.Routing.AuthenticateDeploymentEngine = true
		svc.options.Config.Initialization.Planes = []ucp.Plane{{
			ID: "/planes/radius/local",
			Properties: ucp.PlaneProperties{ResourceProviders: map[string]string{
				"Microsoft.Resources": "http://bicep-de.radius-system:6443",
				"microsoft.resources": "http://other.radius-system:6443",
			}},
		}}
		require.ErrorContains(t, svc.Run(t.Context()), "declares Microsoft.Resources under more than one spelling")
	})

	t.Run("authenticated engine rejects repeated local planes before registration", func(t *testing.T) {
		t.Parallel()
		local := ucp.Plane{
			ID:         "/planes/radius/local",
			Properties: ucp.PlaneProperties{ResourceProviders: map[string]string{"microsoft.resources": "http://bicep-de.east:6443"}},
		}
		for _, other := range []ucp.Plane{
			{ID: "/planes/radius/LOCAL", Properties: ucp.PlaneProperties{ResourceProviders: map[string]string{"Microsoft.Resources": "http://bicep-de.west:6443"}}},
			{ID: "/planes/radius/local", Properties: ucp.PlaneProperties{ResourceProviders: map[string]string{"Microsoft.Resources": "http://bicep-de.west:6443", "MICROSOFT.RESOURCES": "http://bicep-de.other:6443"}}},
			{ID: "/planes/radius/local"},
		} {
			for _, planes := range [][]ucp.Plane{{local, other}, {other, local}} {
				svc := newTestService("../../../deploy/manifest/built-in-providers/self-hosted")
				svc.options.Config.Routing.AuthenticateDeploymentEngine = true
				svc.options.Config.Initialization.Planes = planes
				dbClient, err := svc.options.DatabaseProvider.GetClient(t.Context())
				require.NoError(t, err)
				require.ErrorContains(t, svc.Run(t.Context()), "declares /planes/radius/local more than once")
				_, err = dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/Microsoft.Resources/locations/global")
				var notFound *database.ErrNotFound
				require.ErrorAs(t, err, &notFound, "no engine location is registered")
			}
		}
	})

	t.Run("unrelated repeated planes do not block engine registration", func(t *testing.T) {
		t.Parallel()
		svc := newTestService("../../../deploy/manifest/built-in-providers/self-hosted")
		svc.options.Config.Routing.AuthenticateDeploymentEngine = true
		svc.options.Config.Initialization.Planes = []ucp.Plane{
			{ID: "/planes/radius/local", Properties: ucp.PlaneProperties{ResourceProviders: map[string]string{"Microsoft.Resources": "http://bicep-de.radius-system:6443"}}},
			{ID: "/planes/radius/other"},
			{ID: "/planes/radius/OTHER"},
		}
		require.NoError(t, svc.Run(t.Context()))
	})

	t.Run("missing manifest directory returns error", func(t *testing.T) {
		t.Parallel()
		svc := newTestService("/nonexistent/path")
		err := svc.Run(t.Context())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "manifest directory does not exist")
	})

	t.Run("registers manifests from directory", func(t *testing.T) {
		t.Parallel()

		// Create a temp directory with a test manifest
		tempDir := t.TempDir()
		manifestContent := `
namespace: Test.Provider
location:
  global: "http://localhost:9090"
types:
  myType:
    apiVersions:
      "2025-01-01":
        schema: {}
`
		err := os.WriteFile(filepath.Join(tempDir, "test.yaml"), []byte(manifestContent), 0600)
		require.NoError(t, err)

		svc := newTestService(tempDir)
		dbClient, err := svc.options.DatabaseProvider.GetClient(t.Context())
		require.NoError(t, err)

		err = svc.Run(t.Context())
		require.NoError(t, err)

		// Verify the resource provider was registered
		obj, err := dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/Test.Provider")
		require.NoError(t, err)
		require.NotNil(t, obj)
	})

	t.Run("errors on duplicate type across manifest files", func(t *testing.T) {
		t.Parallel()

		tempDir := t.TempDir()

		// Two manifest files with the same namespace and same type name.
		manifest1 := `
namespace: Radius.Compute
types:
  containers:
    apiVersions:
      "2025-08-01-preview":
        schema: {}
`
		manifest2 := `
namespace: Radius.Compute
types:
  containers:
    apiVersions:
      "2025-08-01-preview":
        schema: {}
`
		err := os.WriteFile(filepath.Join(tempDir, "a-containers.yaml"), []byte(manifest1), 0600)
		require.NoError(t, err)
		err = os.WriteFile(filepath.Join(tempDir, "b-containers.yaml"), []byte(manifest2), 0600)
		require.NoError(t, err)

		svc := newTestService(tempDir)
		err = svc.Run(t.Context())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "duplicate resource type Radius.Compute/containers")
	})

	t.Run("merges types from multiple files sharing a namespace", func(t *testing.T) {
		t.Parallel()

		tempDir := t.TempDir()

		manifest1 := `
namespace: Radius.Compute
types:
  containers:
    apiVersions:
      "2025-08-01-preview":
        schema: {}
`
		manifest2 := `
namespace: Radius.Compute
types:
  routes:
    apiVersions:
      "2025-08-01-preview":
        schema: {}
`
		err := os.WriteFile(filepath.Join(tempDir, "containers.yaml"), []byte(manifest1), 0600)
		require.NoError(t, err)
		err = os.WriteFile(filepath.Join(tempDir, "routes.yaml"), []byte(manifest2), 0600)
		require.NoError(t, err)

		svc := newTestService(tempDir)
		dbClient, err := svc.options.DatabaseProvider.GetClient(t.Context())
		require.NoError(t, err)

		err = svc.Run(t.Context())
		require.NoError(t, err)

		// Verify both types are registered under the same namespace.
		_, err = dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/Radius.Compute/resourceTypes/containers")
		require.NoError(t, err)
		_, err = dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/Radius.Compute/resourceTypes/routes")
		require.NoError(t, err)

		// Verify the location contains both types.
		obj, err := dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/Radius.Compute/locations/global")
		require.NoError(t, err)
		location := &datamodel.Location{}
		require.NoError(t, obj.As(location))
		assert.Contains(t, location.Properties.ResourceTypes, "containers")
		assert.Contains(t, location.Properties.ResourceTypes, "routes")
	})

	t.Run("hydrates Radius.Core schemas from embedded OpenAPI", func(t *testing.T) {
		t.Parallel()

		tempDir := t.TempDir()
		manifestPath := filepath.Join("..", "..", "..", "deploy", "manifest", "built-in-providers", "dev", "radius_core.yaml")
		manifestContent, err := os.ReadFile(manifestPath)
		require.NoError(t, err)
		err = os.WriteFile(filepath.Join(tempDir, "radius_core.yaml"), manifestContent, 0600)
		require.NoError(t, err)

		svc := newTestService(tempDir)
		dbClient, err := svc.options.DatabaseProvider.GetClient(t.Context())
		require.NoError(t, err)

		err = svc.Run(t.Context())
		require.NoError(t, err)

		obj, err := dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviderSummaries/Radius.Core")
		require.NoError(t, err)

		summaryModel := &datamodel.ResourceProviderSummary{}
		require.NoError(t, obj.As(summaryModel))
		require.Len(t, summaryModel.Properties.ResourceTypes, len(radiusCoreTypeOpenAPIDefinitions))

		expectedDescriptionPrefixes := map[string]string{
			"applications":      "The `Radius.Core/applications` Resource Type represents a Radius Application",
			"bicepSettings":     "The `Radius.Core/bicepSettings` Resource Type holds reusable Bicep engine settings",
			"environments":      "The `Radius.Core/environments` Resource Type represents a Radius Environment",
			"recipePacks":       "The `Radius.Core/recipePacks` Resource Type represents a Recipe Pack",
			"terraformSettings": "The `Radius.Core/terraformSettings` Resource Type holds reusable Terraform CLI settings",
		}
		require.Len(t, expectedDescriptionPrefixes, len(radiusCoreTypeOpenAPIDefinitions))
		for typeName, expectedDescriptionPrefix := range expectedDescriptionPrefixes {
			resourceType := summaryModel.Properties.ResourceTypes[typeName]
			require.NotNil(t, resourceType, "resource type %q should be registered", typeName)
			require.NotNil(t, resourceType.Description, "resource type %q should have a description", typeName)
			assert.True(t, strings.HasPrefix(*resourceType.Description, expectedDescriptionPrefix),
				"resource type %q description should start with %q, got %q", typeName, expectedDescriptionPrefix, *resourceType.Description)

			apiVersion := resourceType.APIVersions["2025-08-01-preview"]
			require.NotNil(t, apiVersion, "resource type %q should have API version 2025-08-01-preview", typeName)
			assert.Equal(t, "object", apiVersion.Schema["type"])
			requireRenderableResourceTypeSchema(t, apiVersion.Schema)
		}

		applications := summaryModel.Properties.ResourceTypes["applications"]
		applicationSchema := applications.APIVersions["2025-08-01-preview"].Schema

		applicationProperties := requireSchemaProperties(t, applicationSchema)
		environmentProperty := requireSchemaProperty(t, applicationProperties, "environment")
		assert.Equal(t, "string", environmentProperty["type"])

		statusProperty := requireSchemaProperty(t, applicationProperties, "status")
		assert.NotContains(t, statusProperty, "$ref")
		assert.Equal(t, "object", statusProperty["type"])

		environments := summaryModel.Properties.ResourceTypes["environments"]
		environmentSchema := environments.APIVersions["2025-08-01-preview"].Schema
		environmentProperties := requireSchemaProperties(t, environmentSchema)
		providersProperty := requireSchemaProperty(t, environmentProperties, "providers")
		assert.NotContains(t, providersProperty, "$ref")
		assert.Equal(t, "object", providersProperty["type"])

		recipePacks := summaryModel.Properties.ResourceTypes["recipePacks"]
		recipePackSchema := recipePacks.APIVersions["2025-08-01-preview"].Schema
		recipePackProperties := requireSchemaProperties(t, recipePackSchema)
		recipesProperty := requireSchemaProperty(t, recipePackProperties, "recipes")
		additionalProperties, ok := recipesProperty["additionalProperties"].(map[string]any)
		require.True(t, ok)
		recipeDefinitionProperties := requireSchemaProperties(t, additionalProperties)
		kindProperty := requireSchemaProperty(t, recipeDefinitionProperties, "kind")
		assert.NotContains(t, kindProperty, "$ref")
		assert.Equal(t, "string", kindProperty["type"])

		sourceProperty := requireSchemaProperty(t, recipeDefinitionProperties, "source")
		assert.NotContains(t, sourceProperty, "$ref")
		assert.Equal(t, "string", sourceProperty["type"])

		terraformSettings := summaryModel.Properties.ResourceTypes["terraformSettings"]
		terraformSettingsSchema := terraformSettings.APIVersions["2025-08-01-preview"].Schema
		terraformSettingsProperties := requireSchemaProperties(t, terraformSettingsSchema)
		terraformrcProperty := requireSchemaProperty(t, terraformSettingsProperties, "terraformrc")
		assert.NotContains(t, terraformrcProperty, "$ref")
		assert.Equal(t, "object", terraformrcProperty["type"])

		bicepSettings := summaryModel.Properties.ResourceTypes["bicepSettings"]
		bicepSettingsSchema := bicepSettings.APIVersions["2025-08-01-preview"].Schema
		bicepSettingsProperties := requireSchemaProperties(t, bicepSettingsSchema)
		registryAuthenticationsProperty := requireSchemaProperty(t, bicepSettingsProperties, "registryAuthentications")
		assert.NotContains(t, registryAuthenticationsProperty, "$ref")
		assert.Equal(t, "object", registryAuthenticationsProperty["type"])

		obj, err = dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/Radius.Core/resourceTypes/applications/apiVersions/2025-08-01-preview")
		require.NoError(t, err)

		apiVersionModel := &datamodel.APIVersion{}
		require.NoError(t, obj.As(apiVersionModel))
		assert.Equal(t, applicationSchema, apiVersionModel.Properties.Schema)
	})
}

func Test_hydrateBuiltInResourceProviderMetadata(t *testing.T) {
	t.Parallel()

	t.Run("fails when mapped Radius.Core type is missing expected API version", func(t *testing.T) {
		t.Parallel()

		rp := &manifest.ResourceProvider{
			Namespace: "Radius.Core",
			Types: map[string]*manifest.ResourceType{
				"applications": {
					APIVersions: map[string]*manifest.ResourceTypeAPIVersion{
						"2024-01-01-preview": {Schema: map[string]any{}},
					},
				},
			},
		}

		err := hydrateBuiltInResourceProviderMetadata(rp)
		require.Error(t, err)
		require.Contains(t, err.Error(), "mapped Radius.Core type applications is missing API version 2025-08-01-preview")
	})

	t.Run("fails when Radius.Core manifest type has no OpenAPI metadata mapping", func(t *testing.T) {
		t.Parallel()

		rp := &manifest.ResourceProvider{
			Namespace: "Radius.Core",
			Types: map[string]*manifest.ResourceType{
				"widgets": {
					APIVersions: map[string]*manifest.ResourceTypeAPIVersion{
						"2025-08-01-preview": {Schema: map[string]any{}},
					},
				},
			},
		}

		err := hydrateBuiltInResourceProviderMetadata(rp)
		require.Error(t, err)
		require.Contains(t, err.Error(), "Radius.Core type widgets has no OpenAPI metadata mapping")
	})

	t.Run("ignores non Radius.Core providers", func(t *testing.T) {
		t.Parallel()

		rp := &manifest.ResourceProvider{
			Namespace: "MyCompany.Resources",
			Types: map[string]*manifest.ResourceType{
				"applications": {
					APIVersions: map[string]*manifest.ResourceTypeAPIVersion{},
				},
			},
		}

		err := hydrateBuiltInResourceProviderMetadata(rp)
		require.NoError(t, err)
	})
}

func Test_saveResource(t *testing.T) {
	t.Parallel()

	dbClient := inmemory.NewClient()
	data := &datamodel.ResourceProvider{
		ID:   "/planes/radius/local/providers/System.Resources/resourceProviders/Test",
		Name: "Test",
		Type: datamodel.ResourceProviderResourceType,
	}

	err := saveResource(t.Context(), dbClient, data.ID, data)
	require.NoError(t, err)

	obj, err := dbClient.Get(t.Context(), data.ID)
	require.NoError(t, err)

	result := &datamodel.ResourceProvider{}
	require.NoError(t, obj.As(result))
	assert.Equal(t, "Test", result.Name)
}

// newTestService creates a Service with in-memory database for testing.
func newTestService(manifestDir string) *Service {
	return &Service{
		options: &ucp.Options{
			Config: &ucp.Config{
				Initialization: ucp.InitializationConfig{
					ManifestDirectory: manifestDir,
				},
			},
			DatabaseProvider: databaseprovider.FromMemory(),
		},
	}
}

func createTestResourceProvider() manifest.ResourceProvider {
	return manifest.ResourceProvider{
		Namespace: "MyCompany.Resources",
		Location: map[string]string{
			"global": "http://localhost:8080",
		},
		Types: map[string]*manifest.ResourceType{
			"widgets": {
				APIVersions: map[string]*manifest.ResourceTypeAPIVersion{
					"2023-10-01-preview": {
						Schema: map[string]any{},
					},
				},
			},
		},
	}
}

func createTestResourceProviderMultiType() manifest.ResourceProvider {
	return manifest.ResourceProvider{
		Namespace: "Multi.Provider",
		Location: map[string]string{
			"global": "http://localhost:8080",
		},
		Types: map[string]*manifest.ResourceType{
			"typeA": {
				APIVersions: map[string]*manifest.ResourceTypeAPIVersion{
					"2023-01-01": {Schema: map[string]any{}},
					"2024-01-01": {Schema: map[string]any{}},
				},
			},
			"typeB": {
				APIVersions: map[string]*manifest.ResourceTypeAPIVersion{
					"2024-01-01": {Schema: map[string]any{}},
				},
			},
		},
	}
}

func requireSchemaProperties(t *testing.T, schema map[string]any) map[string]any {
	t.Helper()

	properties, ok := schema["properties"].(map[string]any)
	require.True(t, ok)
	require.NotEmpty(t, properties)
	return properties
}

func requireSchemaProperty(t *testing.T, properties map[string]any, name string) map[string]any {
	t.Helper()

	property, ok := properties[name].(map[string]any)
	require.True(t, ok)
	require.NotEmpty(t, property)
	return property
}

func requireRenderableResourceTypeSchema(t *testing.T, schema map[string]any) {
	t.Helper()

	properties := requireSchemaProperties(t, schema)
	for name, property := range properties {
		propertySchema, ok := property.(map[string]any)
		require.True(t, ok, "property %q should be an object schema", name)
		require.NotContains(t, propertySchema, "$ref", "property %q should have expanded refs", name)
		require.IsType(t, "", propertySchema["type"], "property %q should have a concrete type", name)

		if propertySchema["type"] == "object" {
			requireRenderableNestedObjectSchema(t, name, propertySchema)
		}
	}
}

func requireRenderableNestedObjectSchema(t *testing.T, path string, schema map[string]any) {
	t.Helper()

	nestedSchema := schema
	if _, ok := nestedSchema["properties"].(map[string]any); !ok {
		additionalProperties, ok := schema["additionalProperties"].(map[string]any)
		if !ok {
			return
		}
		nestedSchema = additionalProperties
	}

	properties, ok := nestedSchema["properties"].(map[string]any)
	if !ok {
		return
	}
	require.NotEmpty(t, properties)
	for name, property := range properties {
		propertyPath := path + "." + name
		propertySchema, ok := property.(map[string]any)
		require.True(t, ok, "property %q should be an object schema", propertyPath)
		require.NotContains(t, propertySchema, "$ref", "property %q should have expanded refs", propertyPath)
		require.IsType(t, "", propertySchema["type"], "property %q should have a concrete type", propertyPath)

		if propertySchema["type"] == "object" {
			requireRenderableNestedObjectSchema(t, propertyPath, propertySchema)
		}
	}
}

// validIconSVG is a minimal SVG that passes datamodel.ValidateIcon; used across
// the icon-related tests below.
var validIconSVG = []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect/></svg>`)

// invalidIconSVG contains a <script> element, which datamodel.ValidateIcon
// rejects.
var invalidIconSVG = []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script/></svg>`)

// iconManifestYAML is a single-type manifest used by the icon tests. Kept
// separate from the test bodies so the tests are easy to read.
const iconManifestYAML = `
namespace: Test.Provider
location:
  global: "http://localhost:9090"
types:
  widgets:
    apiVersions:
      "2025-01-01":
        schema: {}
`

const iconMultiTypeManifestYAML = `
namespace: Test.Provider
location:
  global: "http://localhost:9090"
types:
  widgets:
    apiVersions:
      "2025-01-01":
        schema: {}
  gadgets:
    apiVersions:
      "2025-01-01":
        schema: {}
`

func Test_loadTypeIcon(t *testing.T) {
	t.Parallel()

	t.Run("returns nil when no <typeName>.svg exists", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()

		icon, err := loadTypeIcon(dir, "widgets")
		require.NoError(t, err)
		assert.Nil(t, icon)
	})

	t.Run("returns bytes when <typeName>.svg exists and is valid", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "widgets.svg"), validIconSVG, 0600))

		icon, err := loadTypeIcon(dir, "widgets")
		require.NoError(t, err)
		require.NotNil(t, icon)
		assert.Equal(t, string(validIconSVG), *icon)
	})

	t.Run("returns error when <typeName>.svg fails validation", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "widgets.svg"), invalidIconSVG, 0600))

		icon, err := loadTypeIcon(dir, "widgets")
		require.Error(t, err)
		assert.Nil(t, icon)
		assert.Contains(t, err.Error(), "invalid icon file")
	})

	t.Run("only <typeName>.svg is considered, not the manifest basename", func(t *testing.T) {
		t.Parallel()

		// A file named after the manifest (types.svg) must NOT be applied to
		// individual types — the loader keys strictly on the type name.
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "types.svg"), validIconSVG, 0600))

		icon, err := loadTypeIcon(dir, "widgets")
		require.NoError(t, err)
		assert.Nil(t, icon)
	})
}

func Test_Run_Icons(t *testing.T) {
	t.Parallel()

	sum := sha256.Sum256(validIconSVG)
	expectedHashHex := hex.EncodeToString(sum[:])

	t.Run("applies <typeName>.svg to the matching type and stores server-computed hash", func(t *testing.T) {
		t.Parallel()

		tempDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "widgets.yaml"), []byte(iconManifestYAML), 0600))
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "widgets.svg"), validIconSVG, 0600))

		svc := newTestService(tempDir)
		dbClient, err := svc.options.DatabaseProvider.GetClient(t.Context())
		require.NoError(t, err)

		require.NoError(t, svc.Run(t.Context()))

		// Verify the resource type record carries the icon and hash.
		obj, err := dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/Test.Provider/resourceTypes/widgets")
		require.NoError(t, err)

		rt := &datamodel.ResourceType{}
		require.NoError(t, obj.As(rt))
		require.NotNil(t, rt.Properties.Icon)
		assert.Equal(t, string(validIconSVG), *rt.Properties.Icon)
		require.NotNil(t, rt.Properties.IconHash)
		assert.Equal(t, expectedHashHex, *rt.Properties.IconHash)

		// Verify the summary mirrors the same icon and hash.
		obj, err = dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviderSummaries/Test.Provider")
		require.NoError(t, err)

		summary := &datamodel.ResourceProviderSummary{}
		require.NoError(t, obj.As(summary))
		require.Contains(t, summary.Properties.ResourceTypes, "widgets")
		summaryType := summary.Properties.ResourceTypes["widgets"]
		require.NotNil(t, summaryType.Icon)
		assert.Equal(t, string(validIconSVG), *summaryType.Icon)
		require.NotNil(t, summaryType.IconHash)
		assert.Equal(t, expectedHashHex, *summaryType.IconHash)
	})

	t.Run("in a multi-type manifest, <typeName>.svg applies only to the matching type", func(t *testing.T) {
		t.Parallel()

		tempDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "types.yaml"), []byte(iconMultiTypeManifestYAML), 0600))
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "widgets.svg"), validIconSVG, 0600))

		svc := newTestService(tempDir)
		dbClient, err := svc.options.DatabaseProvider.GetClient(t.Context())
		require.NoError(t, err)

		require.NoError(t, svc.Run(t.Context()))

		// widgets got the icon.
		obj, err := dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/Test.Provider/resourceTypes/widgets")
		require.NoError(t, err)
		widgets := &datamodel.ResourceType{}
		require.NoError(t, obj.As(widgets))
		require.NotNil(t, widgets.Properties.Icon)
		assert.Equal(t, string(validIconSVG), *widgets.Properties.Icon)
		require.NotNil(t, widgets.Properties.IconHash)
		assert.Equal(t, expectedHashHex, *widgets.Properties.IconHash)

		// gadgets did NOT get the sibling icon bytes, but registration-time
		// hash substitution fills in the product default icon's hash so every
		// registered type has a non-nil IconHash.
		obj, err = dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/Test.Provider/resourceTypes/gadgets")
		require.NoError(t, err)
		gadgets := &datamodel.ResourceType{}
		require.NoError(t, obj.As(gadgets))
		assert.Nil(t, gadgets.Properties.Icon)
		require.NotNil(t, gadgets.Properties.IconHash)
		assert.Equal(t, defaults.DefaultIcon().Hash, *gadgets.Properties.IconHash)
	})

	t.Run("manifest without <typeName>.svg substitutes the default icon hash", func(t *testing.T) {
		t.Parallel()

		tempDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "widgets.yaml"), []byte(iconManifestYAML), 0600))

		svc := newTestService(tempDir)
		dbClient, err := svc.options.DatabaseProvider.GetClient(t.Context())
		require.NoError(t, err)

		require.NoError(t, svc.Run(t.Context()))

		obj, err := dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/Test.Provider/resourceTypes/widgets")
		require.NoError(t, err)

		// Icon bytes are not stored on the record (kept in the binary via
		// deploy/manifest) but the hash is the product default, so consumers
		// can render the default without a null check.
		rt := &datamodel.ResourceType{}
		require.NoError(t, obj.As(rt))
		assert.Nil(t, rt.Properties.Icon)
		require.NotNil(t, rt.Properties.IconHash)
		assert.Equal(t, defaults.DefaultIcon().Hash, *rt.Properties.IconHash)
	})

	t.Run("skips stray svg files during directory scan", func(t *testing.T) {
		t.Parallel()

		tempDir := t.TempDir()
		// An .svg with no matching .yaml — Run must ignore it rather than try to parse it as a manifest.
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "orphan.svg"), validIconSVG, 0600))

		svc := newTestService(tempDir)
		require.NoError(t, svc.Run(t.Context()))
	})

	t.Run("invalid <typeName>.svg fails startup", func(t *testing.T) {
		t.Parallel()

		tempDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "widgets.yaml"), []byte(iconManifestYAML), 0600))
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "widgets.svg"), invalidIconSVG, 0600))

		svc := newTestService(tempDir)
		err := svc.Run(t.Context())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid icon file")
	})
}

func Test_registerResourceProviderDirect_Icon(t *testing.T) {
	t.Parallel()

	svg := "<svg xmlns=\"http://www.w3.org/2000/svg\"><rect/></svg>"
	sum := sha256.Sum256([]byte(svg))
	expectedHashHex := hex.EncodeToString(sum[:])

	dbClient := inmemory.NewClient()
	rp := createTestResourceProvider()
	rp.Types["widgets"].Icon = to.Ptr(svg)

	require.NoError(t, registerResourceProviderDirect(t.Context(), dbClient, "local", rp))

	// The resource type record carries the icon and its server-computed SHA-256 hash.
	obj, err := dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviders/MyCompany.Resources/resourceTypes/widgets")
	require.NoError(t, err)

	rt := &datamodel.ResourceType{}
	require.NoError(t, obj.As(rt))
	require.NotNil(t, rt.Properties.Icon)
	assert.Equal(t, svg, *rt.Properties.Icon)
	require.NotNil(t, rt.Properties.IconHash)
	assert.Equal(t, expectedHashHex, *rt.Properties.IconHash)

	// The summary mirror carries the same icon and hash.
	obj, err = dbClient.Get(t.Context(), "/planes/radius/local/providers/System.Resources/resourceProviderSummaries/MyCompany.Resources")
	require.NoError(t, err)

	summary := &datamodel.ResourceProviderSummary{}
	require.NoError(t, obj.As(summary))
	require.Contains(t, summary.Properties.ResourceTypes, "widgets")
	summaryType := summary.Properties.ResourceTypes["widgets"]
	require.NotNil(t, summaryType.Icon)
	assert.Equal(t, svg, *summaryType.Icon)
	require.NotNil(t, summaryType.IconHash)
	assert.Equal(t, expectedHashHex, *summaryType.IconHash)
}
