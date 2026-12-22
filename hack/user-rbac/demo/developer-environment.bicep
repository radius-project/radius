// The developer tries to create their own environment. Expected: denied with
// Radius.Core/environments/write; nothing is created.
extension radius

@description('Environment name.')
@minLength(1)
param environmentName string = 'bob-sandbox'

@description('Recipe pack ID. Naming one stops rad deploy adding the default pack.')
@minLength(1)
param recipePack string

resource sandbox 'Radius.Core/environments@2025-08-01-preview' = {
  name: environmentName
  properties: {
    recipePacks: [
      recipePack
    ]
    providers: {
      kubernetes: {
        namespace: 'rbac-demo-sandbox'
      }
    }
  }
}
