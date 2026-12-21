extension radius

@description('Specifies the location for resources.')
param location string = 'global'

@description('Specifies the Kubernetes namespace for the environment.')
param namespace string

resource env 'Applications.Core/environments@2023-10-01-preview' = {
  name: 'resource-delete-force-env'
  location: location
  properties: {
    compute: {
      kind: 'kubernetes'
      resourceId: 'self'
      namespace: namespace
    }
  }
}

resource app 'Applications.Core/applications@2023-10-01-preview' = {
  name: 'resource-delete-force-app'
  location: location
  properties: {
    environment: env.id
  }
}
