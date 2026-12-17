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

package recipepacks

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/rpctest"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/to"
)

func TestNewCreateOrUpdateRecipePack(t *testing.T) {
	mctrl := gomock.NewController(t)
	defer mctrl.Finish()

	databaseClient := database.NewMockClient(mctrl)
	opts := ctrl.Options{
		DatabaseClient: databaseClient,
	}

	controller, err := NewCreateOrUpdateRecipePack(opts)
	require.NoError(t, err)
	require.NotNil(t, controller)
}

func TestRecipePackRejectsInvalidDelegationBeforeStorage(t *testing.T) {
	t.Parallel()
	for _, recipe := range []string{
		`{"kind":"delegated"}`,
		`{"kind":"delegated","delegatesTo":"containers"}`,
		`{"kind":"delegated","delegatesTo":"Radius.Compute/containers","source":""}`,
		`{"kind":"bicep","source":"module","acceptsDelegationFrom":[null]}`,
	} {
		t.Run(recipe, func(t *testing.T) {
			t.Parallel()
			store := database.NewMockClient(gomock.NewController(t))
			controller, err := NewCreateOrUpdateRecipePack(ctrl.Options{DatabaseClient: store})
			require.NoError(t, err)
			request := httptest.NewRequest(http.MethodPut,
				"/planes/radius/local/resourceGroups/rg/providers/Radius.Core/recipePacks/test?api-version=2025-08-01-preview",
				strings.NewReader(`{"location":"global","properties":{"recipes":{"Radius.Compute/routes":`+recipe+`}}}`))
			request.Header.Set("Content-Type", "application/json")
			ctx := rpctest.NewARMRequestContext(request)
			writer := httptest.NewRecorder()
			response, err := controller.Run(ctx, writer, request)
			if err != nil {
				var clientError *v1.ErrClientRP
				require.ErrorAs(t, err, &clientError)
				require.Equal(t, v1.CodeInvalidRequestContent, clientError.Code)
				return
			}
			require.NoError(t, err)
			require.NoError(t, response.Apply(ctx, writer, request))
			require.Equal(t, http.StatusBadRequest, writer.Code)
		})
	}
}

func TestRecipePackRequiresGroupAuthorizationBeforeStorage(t *testing.T) {
	t.Parallel()
	ctl, err := NewCreateOrUpdateRecipePack(ctrl.Options{
		DatabaseClient: database.NewMockClient(gomock.NewController(t)),
		Authorization:  authz.Options{Mode: authz.ModeEnforce},
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPut,
		"/planes/radius/local/resourceGroups/rg/providers/Radius.Core/recipePacks/test?api-version=2025-08-01-preview",
		strings.NewReader(`{"location":"global","properties":{"recipes":{
			"Radius.Compute/containers":{"kind":"bicep","source":"containers","acceptsDelegationFrom":["Radius.Compute/routes"]},
			"Radius.Compute/routes":{"kind":"bicep","source":"routes","delegateWhen":{"property":"kind","equals":"TCP","delegatesTo":"Radius.Compute/containers"}}
		}}}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := ctl.Run(rpctest.NewARMRequestContext(req), httptest.NewRecorder(), req)
	var denied *authz.DeniedError
	require.ErrorAs(t, err, &denied)
	require.Equal(t, v1.CodeAuthorizationUnavailable, denied.Code)
	require.Nil(t, resp)
}

func TestCreateOrUpdateRecipePackRun_CreateNew(t *testing.T) {
	mctrl := gomock.NewController(t)
	defer mctrl.Finish()

	databaseClient := database.NewMockClient(mctrl)

	recipePackInput, recipePackDataModel, expectedOutput := getTestModels()
	w := httptest.NewRecorder()

	jsonPayload, err := json.Marshal(recipePackInput)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPut, "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/default/providers/Radius.Core/recipePacks/testrecipepack?api-version=2025-08-01-preview", strings.NewReader(string(jsonPayload)))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	ctx := rpctest.NewARMRequestContext(req)

	databaseClient.
		EXPECT().
		Get(gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
			return nil, &database.ErrNotFound{ID: id}
		})

	databaseClient.
		EXPECT().
		Save(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
			obj.ETag = "new-resource-etag"
			obj.Data = recipePackDataModel
			return nil
		})

	opts := ctrl.Options{
		DatabaseClient: databaseClient,
	}

	ctl, err := NewCreateOrUpdateRecipePack(opts)
	require.NoError(t, err)
	resp, err := ctl.Run(ctx, w, req)
	require.NoError(t, err)
	_ = resp.Apply(ctx, w, req)
	require.Equal(t, 200, w.Result().StatusCode)

	actualOutput := &v20250801preview.RecipePackResource{}
	_ = json.Unmarshal(w.Body.Bytes(), actualOutput)
	require.Equal(t, expectedOutput.Properties.Recipes, actualOutput.Properties.Recipes)
	require.Equal(t, v20250801preview.ProvisioningStateSucceeded, *actualOutput.Properties.ProvisioningState)
}

func TestCreateOrUpdateRecipePackRun_UpdateExisting(t *testing.T) {
	mctrl := gomock.NewController(t)
	defer mctrl.Finish()

	databaseClient := database.NewMockClient(mctrl)
	recipePackInput, recipePackDataModel, expectedOutput := getTestModels()
	w := httptest.NewRecorder()

	jsonPayload, err := json.Marshal(recipePackInput)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPut, "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/default/providers/Radius.Core/recipePacks/testrecipepack?api-version=2025-08-01-preview", strings.NewReader(string(jsonPayload)))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	ctx := rpctest.NewARMRequestContext(req)

	databaseClient.
		EXPECT().
		Get(gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
			return &database.Object{
				Data: recipePackDataModel,
			}, nil
		})

	databaseClient.
		EXPECT().
		Save(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
			obj.Data = recipePackDataModel
			return nil
		})

	opts := ctrl.Options{
		DatabaseClient: databaseClient,
	}

	ctl, err := NewCreateOrUpdateRecipePack(opts)
	require.NoError(t, err)
	resp, err := ctl.Run(ctx, w, req)
	require.NoError(t, err)
	_ = resp.Apply(ctx, w, req)
	require.Equal(t, 200, w.Result().StatusCode)

	actualOutput := &v20250801preview.RecipePackResource{}
	_ = json.Unmarshal(w.Body.Bytes(), actualOutput)
	require.Equal(t, expectedOutput.Properties.Recipes, actualOutput.Properties.Recipes)
	require.Equal(t, v20250801preview.ProvisioningStateSucceeded, *actualOutput.Properties.ProvisioningState)
}

func getTestModels() (*v20250801preview.RecipePackResource, *datamodel.RecipePack, *v20250801preview.RecipePackResource) {
	resourceID := "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/default/providers/Radius.Core/recipePacks/testrecipepack"
	resourceName := "testrecipepack"
	location := "global"

	recipePackInput := &v20250801preview.RecipePackResource{
		Location: &location,
		Properties: &v20250801preview.RecipePackProperties{
			Recipes: map[string]*v20250801preview.RecipeDefinition{
				"Applications.Core/extenders": {
					Kind:   to.Ptr(v20250801preview.RecipeKindBicep),
					Source: new("ghcr.io/radius-project/recipes/local-dev/extender-postgresql:0.50.0"),
				},
				"Radius.Resources/postgreSQL": {
					Kind:   to.Ptr(v20250801preview.RecipeKindBicep),
					Source: new("ghcr.io/radius-project/recipes/local-dev/extender-postgresql:0.50.0"),
				},
				"Applications.Datastores/redisCaches": {
					Kind:   to.Ptr(v20250801preview.RecipeKindBicep),
					Source: new("https://github.com/example/recipes/redis-cache.bicep"),
					Parameters: map[string]any{
						"tier": "basic",
					},
				},
			},
		},
	}

	recipePackDataModel := &datamodel.RecipePack{
		ID:       resourceID,
		Name:     resourceName,
		Type:     datamodel.RecipePackResourceType,
		Location: location,
		Properties: datamodel.RecipePackProperties{
			Recipes: map[string]*datamodel.RecipeDefinition{
				"Applications.Core/extenders": {
					Kind:   "bicep",
					Source: "ghcr.io/radius-project/recipes/local-dev/extender-postgresql:0.50.0",
				},
				"Radius.Resources/postgreSQL": {
					Kind:   "bicep",
					Source: "ghcr.io/radius-project/recipes/local-dev/extender-postgresql:0.50.0",
				},
				"Applications.Datastores/redisCaches": {
					Kind:   "bicep",
					Source: "https://github.com/example/recipes/redis-cache.bicep",
					Parameters: map[string]any{
						"tier": "basic",
					},
				},
			},
		},
	}

	expectedOutput := &v20250801preview.RecipePackResource{
		ID:       &resourceID,
		Name:     &resourceName,
		Type:     to.Ptr(datamodel.RecipePackResourceType),
		Location: &location,
		Properties: &v20250801preview.RecipePackProperties{
			ProvisioningState: to.Ptr(v20250801preview.ProvisioningStateSucceeded),
			Recipes: map[string]*v20250801preview.RecipeDefinition{
				"Applications.Core/extenders": {
					Kind:      to.Ptr(v20250801preview.RecipeKindBicep),
					Source:    new("ghcr.io/radius-project/recipes/local-dev/extender-postgresql:0.50.0"),
					PlainHTTP: new(false),
				},
				"Radius.Resources/postgreSQL": {
					Kind:      to.Ptr(v20250801preview.RecipeKindBicep),
					Source:    new("ghcr.io/radius-project/recipes/local-dev/extender-postgresql:0.50.0"),
					PlainHTTP: new(false),
				},
				"Applications.Datastores/redisCaches": {
					Kind:   to.Ptr(v20250801preview.RecipeKindBicep),
					Source: new("https://github.com/example/recipes/redis-cache.bicep"),
					Parameters: map[string]any{
						"tier": "basic",
					},
					PlainHTTP: new(false),
				},
			},
		},
	}

	return recipePackInput, recipePackDataModel, expectedOutput
}
