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

package v20250801preview

import (
	"encoding/json"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/test/testutil"
	"github.com/stretchr/testify/require"
)

func TestRecipePackConvertVersionedToDataModel(t *testing.T) {
	// Load test data
	data := testutil.ReadFixture("recipepackresource.json")

	// Unmarshal into versioned resource
	var versionedResource RecipePackResource
	err := json.Unmarshal(data, &versionedResource)
	require.NoError(t, err)

	// Convert to data model
	dm, err := versionedResource.ConvertTo()
	require.NoError(t, err)
	require.NotNil(t, dm)

	// Verify it's the right type
	recipePack, ok := dm.(*datamodel.RecipePack)
	require.True(t, ok)

	// Basic validations
	require.Equal(t, *versionedResource.ID, recipePack.ID)
	require.Equal(t, *versionedResource.Name, recipePack.Name)
	require.Equal(t, *versionedResource.Type, recipePack.Type)
	require.Equal(t, *versionedResource.Location, recipePack.Location)

	// Validate API version metadata
	require.Equal(t, Version, recipePack.InternalMetadata.CreatedAPIVersion)
	require.Equal(t, Version, recipePack.InternalMetadata.UpdatedAPIVersion)

	// Validate recipe definitions, including the renamed kind/source fields and the outputs mapping.
	require.Len(t, recipePack.Properties.Recipes, 2)

	container := recipePack.Properties.Recipes["Applications.Core/containers"]
	require.NotNil(t, container)
	require.Equal(t, "bicep", container.Kind)
	require.Equal(t, "br:ghcr.io/radius-project/recipes/kubernetes-container:latest", container.Source)
	// A recipe without an outputs mapping should leave Outputs unset.
	require.Nil(t, container.Outputs)

	stateStore := recipePack.Properties.Recipes["Applications.Dapr/stateStores"]
	require.NotNil(t, stateStore)
	require.Equal(t, "terraform", stateStore.Kind)
	require.Equal(t, "oci://ghcr.io/radius-project/recipes/terraform/redis:latest", stateStore.Source)
	// The outputs mapping is converted onto the datamodel recipe definition.
	require.Equal(t, map[string]string{"host": "redis_host", "port": "redis_port"}, stateStore.Outputs)
	// The secretOutputs mapping is converted onto the datamodel recipe definition.
	require.Equal(t, map[string]string{"connectionString": "redis_connection_string"}, stateStore.SecretOutputs)
	// A recipe without a secretOutputs mapping should leave SecretOutputs unset.
	require.Nil(t, container.SecretOutputs)
}

func TestRecipePackConvertDataModelToVersioned(t *testing.T) {
	// Load test data
	data := testutil.ReadFixture("recipepackresourcedatamodel.json")

	// Unmarshal into datamodel
	var dataModel datamodel.RecipePack
	err := json.Unmarshal(data, &dataModel)
	require.NoError(t, err)

	// Convert to versioned resource
	var versionedResource RecipePackResource
	err = versionedResource.ConvertFrom(&dataModel)
	require.NoError(t, err)

	// Basic validations
	require.Equal(t, dataModel.ID, *versionedResource.ID)
	require.Equal(t, dataModel.Name, *versionedResource.Name)
	require.Equal(t, dataModel.Type, *versionedResource.Type)
	require.Equal(t, dataModel.Location, *versionedResource.Location)
	require.NotNil(t, versionedResource.Properties)

	// Validate recipe definitions round-trip, including the renamed kind/source fields and the outputs mapping.
	require.Len(t, versionedResource.Properties.Recipes, 2)

	stateStore := versionedResource.Properties.Recipes["Applications.Dapr/stateStores"]
	require.NotNil(t, stateStore)
	require.NotNil(t, stateStore.Kind)
	require.Equal(t, RecipeKind("terraform"), *stateStore.Kind)
	require.Equal(t, "oci://ghcr.io/radius-project/recipes/terraform/redis:latest", *stateStore.Source)
	// The outputs mapping round-trips onto the versioned recipe definition, with the datamodel's
	// SecretOutputs nested back under the reserved `secrets` key.
	require.Equal(t, map[string]any{
		"host": "redis_host",
		"port": "redis_port",
		"secrets": map[string]any{
			"connectionString": "redis_connection_string",
		},
	}, stateStore.Outputs)

	container := versionedResource.Properties.Recipes["Applications.Core/containers"]
	require.NotNil(t, container)
	// A recipe without an outputs mapping should leave Outputs unset.
	require.Nil(t, container.Outputs)
}

func TestRecipePackConvertInvalidModel(t *testing.T) {
	t.Run("invalid model type", func(t *testing.T) {
		var versionedResource RecipePackResource

		// Try to convert from wrong model type
		invalidModel := &datamodel.Environment{}
		err := versionedResource.ConvertFrom(invalidModel)
		require.Error(t, err)
		require.Equal(t, v1.ErrInvalidModelConversion, err)
	})
}

func TestRecipePackDelegationRoundTrip(t *testing.T) {
	t.Parallel()
	var pack RecipePackResource
	require.NoError(t, json.Unmarshal([]byte(`{"properties":{"recipes":{
		"Radius.Compute/routes":{"kind":"delegated","delegatesTo":"Radius.Compute/containers"},
		"Test.Network/routes":{"kind":"bicep","source":"http","delegateWhen":{"property":"kind","equals":"TCP","delegatesTo":"Radius.Compute/containers"}},
		"Radius.Compute/containers":{"kind":"bicep","source":"module","acceptsDelegationFrom":["Radius.Compute/routes"]}
	}}}`), &pack))
	model, err := pack.ConvertTo()
	require.NoError(t, err)
	var roundTrip RecipePackResource
	require.NoError(t, roundTrip.ConvertFrom(model))
	encoded, err := json.Marshal(roundTrip.Properties.Recipes)
	require.NoError(t, err)
	var recipes map[string]map[string]any
	require.NoError(t, json.Unmarshal(encoded, &recipes))
	require.NotContains(t, recipes["Radius.Compute/routes"], "source")
	require.NotContains(t, recipes["Radius.Compute/routes"], "plainHttp")
	require.Equal(t, "Radius.Compute/containers", recipes["Radius.Compute/routes"]["delegatesTo"])
	require.Equal(t, []any{"Radius.Compute/routes"}, recipes["Radius.Compute/containers"]["acceptsDelegationFrom"])
	require.Equal(t, "http", recipes["Test.Network/routes"]["source"])
	require.Equal(t, map[string]any{"property": "kind", "equals": "TCP", "delegatesTo": "Radius.Compute/containers"}, recipes["Test.Network/routes"]["delegateWhen"])
}

func TestRecipePackDelegationRejectsProvisioningFieldPresence(t *testing.T) {
	t.Parallel()
	for _, field := range []string{`"source":""`, `"plainHttp":false`, `"parameters":{}`, `"outputs":{}`, `"acceptsDelegationFrom":[]`, `"delegateWhen":{}`} {
		var pack RecipePackResource
		require.NoError(t, json.Unmarshal([]byte(`{"properties":{"recipes":{"Radius.Compute/routes":{"kind":"delegated","delegatesTo":"Radius.Compute/containers",`+field+`}}}}`), &pack))
		_, err := pack.ConvertTo()
		require.ErrorContains(t, err, "cannot specify provisioning fields")
	}
}
