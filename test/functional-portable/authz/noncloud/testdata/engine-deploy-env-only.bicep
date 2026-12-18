// An environment and nothing else.
extension radius

@description('The name of the environment.')
param envName string

@description('The Kubernetes namespace of the environment.')
param envNamespace string

resource env 'Radius.Core/environments@2025-08-01-preview' = {
  name: envName
  location: 'global'
  properties: {
    providers: {
      kubernetes: {
        namespace: envNamespace
      }
    }
  }
}
