extension radius

@description('Specifies the location for resources.')
param location string = 'global'

resource env 'Radius.Core/environments@2025-08-01-preview' = {
  name: 'udt-runtimetype-env'
  location: location
  properties: {
    providers: {
      kubernetes: {
        namespace: 'udt-runtimetype-app'
      }
    }
  }
}

resource app 'Radius.Core/applications@2025-08-01-preview' = {
  name: 'udt-runtimetype-app'
  location: location
  properties: {
    environment: env.id
  }
}
