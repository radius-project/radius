// The developer tries to publish their own recipe pack. Expected: denied with
// Radius.Core/recipePacks/write; nothing is created.
extension radius

@description('OCI reference of the Bicep Redis recipe, without the br: prefix.')
@minLength(1)
param recipeSource string

resource bobPack 'Radius.Core/recipePacks@2025-08-01-preview' = {
  name: 'bob-pack'
  properties: {
    recipes: {
      'Radius.Data/redisCaches': {
        kind: 'bicep'
        source: recipeSource
        plainHttp: true
      }
    }
  }
}
