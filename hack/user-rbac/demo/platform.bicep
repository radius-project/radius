// The platform engineer publishes a Redis recipe pack and the environments
// that use it. Redeploy with a different maxMemory to edit the recipe.
extension radius

@description('OCI reference of the Bicep Redis recipe, without the br: prefix.')
@minLength(1)
param recipeSource string

@description('Redis maxmemory passed to the recipe; change it to edit the recipe pack.')
@minLength(1)
param maxMemory string = '64mb'

resource redisPack 'Radius.Core/recipePacks@2025-08-01-preview' = {
  name: 'redis-pack'
  properties: {
    recipes: {
      'Radius.Data/redisCaches': {
        kind: 'bicep'
        source: recipeSource
        // The demo registry runs inside the cluster without TLS.
        plainHttp: true
        parameters: {
          maxMemory: maxMemory
        }
      }
    }
  }
}

resource staging 'Radius.Core/environments@2025-08-01-preview' = {
  name: 'staging'
  properties: {
    recipePacks: [
      redisPack.id
    ]
    providers: {
      kubernetes: {
        namespace: 'rbac-demo-staging'
      }
    }
  }
}

resource production 'Radius.Core/environments@2025-08-01-preview' = {
  name: 'production'
  properties: {
    recipePacks: [
      redisPack.id
    ]
    providers: {
      kubernetes: {
        namespace: 'rbac-demo-production'
      }
    }
  }
}

output recipePackId string = redisPack.id
output stagingId string = staging.id
output productionId string = production.id
