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

package dynamic

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	componentstesthost "github.com/radius-project/radius/pkg/components/testhost"
	"github.com/radius-project/radius/pkg/dynamicrp"
	"github.com/radius-project/radius/pkg/dynamicrp/testhost"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/recipes/configloader"
	"github.com/radius-project/radius/pkg/recipes/driver"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// A manually provisioned resource has no recipe run that removes its encrypted value from the database, so the value
// must be removed from everything that is read from it: API responses, and the recipe of a resource that connects to it.
func Test_Dynamic_Resource_EncryptedValueIsNeverReturned(t *testing.T) {
	mctrl := gomock.NewController(t)
	mockDriver := driver.NewMockDriver(mctrl)
	loader := configloader.NewMockConfigurationLoader(mctrl)
	loader.EXPECT().LoadConfiguration(gomock.Any(), gomock.Any()).Return(&recipes.Configuration{}, nil).AnyTimes()
	loader.EXPECT().LoadRecipe(gomock.Any(), gomock.Any()).Return(&recipes.EnvironmentDefinition{Name: "default", Driver: "test"}, nil).AnyTimes()
	_, ucp := testhost.Start(t, testhost.TestHostOptionFunc(func(options *dynamicrp.Options) {
		options.Recipes.ConfigurationLoader = loader
		options.Recipes.Drivers = map[string]func(*dynamicrp.Options) (driver.Driver, error){
			"test": func(*dynamicrp.Options) (driver.Driver, error) { return mockDriver, nil },
		}
	}))

	createRadiusPlane(ucp)
	createResourceProvider(ucp)
	createInertResourceType(ucp)
	createRecipeResourceType(ucp)
	createAPIVersion(ucp, inertResourceTypeName, map[string]any{
		"type": "object",
		"properties": map[string]any{
			"username": map[string]any{"type": "string"},
			"password": map[string]any{"type": "string", "x-radius-sensitive": true},
		},
	})
	createAPIVersion(ucp, recipeResourceTypeName, map[string]any{
		"type": "object",
		"properties": map[string]any{
			"environment": map[string]any{"type": "string"},
			"password":    map[string]any{"type": "string", "x-radius-sensitive": true},
			"connections": map[string]any{"type": "object", "additionalProperties": map[string]any{
				"type": "object", "properties": map[string]any{"source": map[string]any{"type": "string"}},
			}},
		},
	})
	versions := map[string]*v20231001preview.LocationResourceTypeAPIVersion{apiVersion: {}}
	poller, err := ucp.UCP().NewLocationsClient().BeginCreateOrUpdate(t.Context(), radiusPlaneName, resourceProviderNamespace, locationName, v20231001preview.LocationResource{
		Properties: &v20231001preview.LocationProperties{ResourceTypes: map[string]*v20231001preview.LocationResourceType{
			inertResourceTypeName:  {APIVersions: versions},
			recipeResourceTypeName: {APIVersions: versions},
		}},
	}, nil)
	require.NoError(t, err)
	_, err = poller.PollUntilDone(t.Context(), nil)
	require.NoError(t, err)
	createResourceGroup(ucp)

	requireRedacted := func(response *componentstesthost.TestResponse, resource map[string]any) {
		t.Helper()
		properties, ok := resource["properties"].(map[string]any)
		require.Truef(t, ok, "unexpected response: %s", response.Body.String())
		require.Contains(t, properties, "password")
		require.Nil(t, properties["password"])
	}
	requireBodyRedacted := func(response *componentstesthost.TestResponse) {
		t.Helper()
		resource := map[string]any{}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &resource))
		requireRedacted(response, resource)
	}

	response := ucp.MakeTypedRequest(http.MethodPut, testInertResourceURL, map[string]any{"properties": map[string]any{"username": "admin", "password": "p@ss"}})
	requireBodyRedacted(response)
	response.WaitForOperationComplete(nil)

	requireBodyRedacted(ucp.MakeRequest(http.MethodGet, testInertResourceURL, nil))

	list := ucp.MakeRequest(http.MethodGet, testResourceGroupID+"/providers/"+resourceProviderNamespace+"/"+inertResourceTypeName+"?api-version="+apiVersion, nil)
	items := struct {
		Value []map[string]any `json:"value"`
	}{}
	require.NoError(t, json.Unmarshal(list.Body.Bytes(), &items))
	require.Len(t, items.Value, 1)
	requireRedacted(list, items.Value[0])

	// The recipe gets its own resource's value, but not the value of the resource it connects to.
	// The driver runs on the worker's goroutine, where a failed require would leave the operation unfinished.
	mockDriver.EXPECT().Execute(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, options driver.ExecuteOptions) (*recipes.RecipeOutput, error) {
		assert.Equal(t, "own-p@ss", options.Recipe.Properties["password"])
		connected := options.Recipe.ConnectedResourcesProperties["db"].Properties
		assert.Equal(t, "admin", connected["username"])
		assert.Nil(t, connected["password"])
		return recipeOutput(), nil
	})
	response = ucp.MakeTypedRequest(http.MethodPut, testRecipeResourceURL, map[string]any{"properties": map[string]any{
		"environment": testEnvironmentID,
		"password":    "own-p@ss",
		"connections": map[string]any{"db": map[string]any{"source": testInertResourceID}},
	}})
	requireBodyRedacted(response)
	response.WaitForOperationComplete(nil)
	require.Equal(t, "Succeeded", getRecipeResourceProperties(t, ucp)["provisioningState"])

	requireBodyRedacted(ucp.MakeRequest(http.MethodDelete, testInertResourceURL, nil))
}
