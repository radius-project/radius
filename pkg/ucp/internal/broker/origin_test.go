// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
)

func TestKubernetesIdentityFollowsOperationOrigin(t *testing.T) {
	recipe := &model.RecipeReference{Reference: pinnedRecipe}
	t.Run("recipe and template origins", func(t *testing.T) {
		identity, err := kubernetesIdentity(&model.Operation{Origin: model.OperationOrigin{Kind: model.OriginRecipe, Recipe: recipe}})
		require.NoError(t, err)
		require.Equal(t, KubernetesRecipeIdentity, identity)
		identity, err = kubernetesIdentity(&model.Operation{Origin: model.OperationOrigin{Kind: model.OriginTemplate}})
		require.NoError(t, err)
		require.Equal(t, KubernetesTemplateIdentity, identity)
	})

	t.Run("missing or invalid origins fail closed", func(t *testing.T) {
		for name, op := range map[string]*model.Operation{
			"no operation":         nil,
			"zero origin":          {},
			"unknown kind":         {Origin: model.OperationOrigin{Kind: "chart"}},
			"recipe without ref":   {Origin: model.OperationOrigin{Kind: model.OriginRecipe}},
			"recipe with empty":    {Origin: model.OperationOrigin{Kind: model.OriginRecipe, Recipe: &model.RecipeReference{}}},
			"template with recipe": {Origin: model.OperationOrigin{Kind: model.OriginTemplate, Recipe: recipe}},
		} {
			_, err := kubernetesIdentity(op)
			require.Error(t, err, name)
		}
	})
}

// setOrigin rewrites the stored operation's origin, as a corrupt or pre-origin
// store would hold it.
func (f *brokerFixture) setOrigin(t *testing.T, origin any) {
	t.Helper()
	key, err := model.OperationKey(f.grant.Envelope.OperationID)
	require.NoError(t, err)
	obj, err := f.execDB.Get(t.Context(), key)
	require.NoError(t, err)
	raw, err := json.Marshal(obj.Data)
	require.NoError(t, err)
	var data map[string]any
	require.NoError(t, json.Unmarshal(raw, &data))
	if origin == nil {
		delete(data, "origin")
	} else {
		data["origin"] = origin
	}
	require.NoError(t, f.execDB.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: data}))
}

func TestKubernetesTokenIdentityFromHeldOperationOrigin(t *testing.T) {
	recipe := &model.RecipeReference{Reference: pinnedRecipe}
	templateOrigin := map[string]any{"kind": "template"}
	recipeOrigin := map[string]any{"kind": "recipe", "recipe": map[string]any{"reference": pinnedRecipe}}

	for issuerName, newIssuer := range kubernetesIssuers {
		for name, tc := range map[string]struct {
			recipe *model.RecipeReference
			origin any
		}{
			"missing origin on a template record":            {origin: nil},
			"missing origin on a recipe record":              {recipe: recipe, origin: nil},
			"invalid origin":                                 {origin: map[string]any{"kind": "recipe"}},
			"recipe origin cannot widen a template record":   {origin: recipeOrigin},
			"template origin disagrees with a recipe record": {recipe: recipe, origin: templateOrigin},
		} {
			t.Run(issuerName+" "+name, func(t *testing.T) {
				f, requested := newIssuer(t, fixtureConfig{recipe: tc.recipe})
				f.setOrigin(t, tc.origin)
				requireKubernetesDenied(t, f, requested, v1.CodeOperationNotAssigned)
			})
		}

		// A matching origin selects the identity.
		for recipe, account := range map[*model.RecipeReference]string{nil: "radius-template", recipe: "radius-recipe"} {
			t.Run(issuerName+" "+account, func(t *testing.T) {
				f, requested := newIssuer(t, fixtureConfig{recipe: recipe})
				token, err := f.broker.KubernetesToken(f.ctx, f.grant)
				require.NoError(t, err)
				require.True(t, strings.HasSuffix(token.ServiceAccount, ":"+account), token.ServiceAccount)
				require.Equal(t, 1, requested())
			})
		}
	}
}
