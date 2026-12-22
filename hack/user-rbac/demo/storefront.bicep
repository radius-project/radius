// The developer's application: an app and a Redis cache provisioned by the
// platform engineer's recipe. rad deploy supplies the workspace environment.
extension radius

@description('Environment to deploy into, supplied by rad deploy.')
@minLength(1)
param environment string

@description('Application name.')
@minLength(1)
@maxLength(63)
param applicationName string = 'storefront'

resource storefront 'Radius.Core/applications@2025-08-01-preview' = {
  name: applicationName
  properties: {
    environment: environment
  }
}

resource cache 'Radius.Data/redisCaches@2025-08-01-preview' = {
  name: '${applicationName}-cache'
  properties: {
    environment: environment
    application: storefront.id
    size: 'S'
  }
}
