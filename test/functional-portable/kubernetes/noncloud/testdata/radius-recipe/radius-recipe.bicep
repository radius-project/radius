extension radius

param name string
param environment string
param image string

resource app 'Radius.Core/applications@2025-08-01-preview' = {
  name: '${name}-app'
  properties: {
    environment: environment
  }
}

// The environment's default recipe pack backs this type, so the deployment engine deploys
// the container through a recipe under the template's operation.
resource container 'Radius.Compute/containers@2025-08-01-preview' = {
  name: '${name}-ctnr'
  properties: {
    environment: environment
    application: app.id
    containers: {
      web: {
        image: image
        ports: {
          web: {
            containerPort: 3000
          }
        }
      }
    }
  }
}
