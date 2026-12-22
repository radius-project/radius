extension radius

@description('Specifies the image the recipe deploys.')
param magpieimage string

@description('Specifies the Terraform module server URL.')
param moduleServer string

@description('Specifies the Kubernetes namespace the environment provisions into.')
param namespace string

// The recipe pack's containers recipe deploys a Deployment that never becomes ready, so a
// Radius.Compute/containers resource created in this environment stays in a non-terminal
// provisioning state while Terraform waits for the rollout.
resource recipePack 'Radius.Core/recipePacks@2025-08-01-preview' = {
  name: 'resource-delete-force-pack'
  location: 'global'
  properties: {
    recipes: {
      'Radius.Compute/containers': {
        kind: 'terraform'
        source: '${moduleServer}/never-ready-deployment.zip'
        parameters: {
          image: magpieimage
        }
      }
    }
  }
}

resource environment 'Radius.Core/environments@2025-08-01-preview' = {
  name: 'resource-delete-force-env'
  location: 'global'
  properties: {
    recipePacks: [
      recipePack.id
    ]
    providers: {
      kubernetes: {
        namespace: namespace
      }
    }
  }
}

resource application 'Radius.Core/applications@2025-08-01-preview' = {
  name: 'resource-delete-force-app'
  location: 'global'
  properties: {
    environment: environment.id
  }
}
