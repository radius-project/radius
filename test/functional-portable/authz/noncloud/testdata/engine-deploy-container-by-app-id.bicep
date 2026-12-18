// A container in an existing application and environment, which the template names only by
// their resource IDs.
extension radius

@description('Specifies the image of the container resource.')
param magpieimage string

@description('The resource ID of an existing application.')
param application string

@description('The resource ID of the application\'s environment.')
param environment string

@description('The name of the container.')
param containerName string

resource web 'Radius.Compute/containers@2025-08-01-preview' = {
  name: containerName
  location: 'global'
  properties: {
    application: application
    environment: environment
    containers: {
      web: {
        image: magpieimage
        ports: {
          web: {
            containerPort: 3000
          }
        }
      }
    }
  }
}
