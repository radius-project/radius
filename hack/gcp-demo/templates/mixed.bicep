// One deployment with a GCP resource and a Radius container, so the Deployment Engine routes to both UCP planes.
extension radius
extension gcp

@description('The Radius environment ID.')
param environment string

resource events 'GCP.PubSub/Topic@v1' = {
  alias: 'events'
  properties: {
    name: 'events'
  }
}

resource app 'Radius.Core/applications@2025-08-01-preview' = {
  name: 'gcp-mixed'
  location: 'global'
  properties: {
    environment: environment
  }
}

resource publisher 'Radius.Compute/containers@2025-08-01-preview' = {
  name: 'publisher'
  location: 'global'
  properties: {
    application: app.id
    environment: environment
    containers: {
      main: {
        image: 'ghcr.io/radius-project/magpiego:latest'
        env: {
          TOPIC: {
            value: events.properties.id
          }
        }
      }
    }
  }
}
