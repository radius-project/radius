// A recipe pack, an environment, an application and a container in one template. Each resource
// references the resources before it by symbolic .id, the default Radius pattern.
extension radius

@description('Specifies the image of the container resource.')
param magpieimage string

@description('The name of the environment.')
param envName string

@description('The Kubernetes namespace of the environment.')
param envNamespace string

@description('The name of the application.')
param appName string

@description('Specifies the published resource-types-contrib Recipe tag.')
param recipeTag string = 'edge'

resource recipePack 'Radius.Core/recipePacks@2025-08-01-preview' = {
  name: '${envName}-pack'
  location: 'global'
  properties: {
    recipes: {
      'Radius.Compute/containers': {
        kind: 'bicep'
        source: 'ghcr.io/radius-project/kube-recipes/containers:${recipeTag}'
      }
    }
  }
}

resource env 'Radius.Core/environments@2025-08-01-preview' = {
  name: envName
  location: 'global'
  properties: {
    recipePacks: [
      recipePack.id
    ]
    providers: {
      kubernetes: {
        namespace: envNamespace
      }
    }
  }
}

resource app 'Radius.Core/applications@2025-08-01-preview' = {
  name: appName
  location: 'global'
  properties: {
    environment: env.id
  }
}

resource web 'Radius.Compute/containers@2025-08-01-preview' = {
  name: '${appName}-web'
  location: 'global'
  properties: {
    application: app.id
    environment: env.id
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
