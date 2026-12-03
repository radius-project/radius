// The Radius administrator defines the platform engineer's role and assigns it.
// Deploy into the platform resource group: Bicep assignments must be scoped
// inside the deployment's resource group.
extension radius

@description('Trusted issuer of the people being assigned, from rad auth whoami.')
@minLength(1)
param identityIssuer string

@description('The only environment the developer may deploy to.')
@minLength(1)
param stagingEnvironment string

@description('Subject of the platform engineer.')
@minLength(1)
param platformEngineer string = 'alice'

@description('Subject of the application developer.')
@minLength(1)
param developer string = 'bob'

// Platform engineers own environments and recipe packs. They can see roles
// and assignments but cannot write them, so they cannot grant access.
resource platformEngineerRole 'Radius.Core/roleDefinitions@2025-08-01-preview' = {
  name: 'platform-engineer'
  properties: {
    displayName: 'Platform Engineer'
    description: 'Manage environments and recipe packs in the platform resource group.'
    permissions: [
      'Radius.Core/environments/read'
      'Radius.Core/environments/write'
      'Radius.Core/environments/delete'
      'Radius.Core/environments/use/action'
      'Radius.Core/recipePacks/read'
      'Radius.Core/recipePacks/write'
      'Radius.Core/recipePacks/delete'
      'Radius.Core/recipePacks/use/action'
      'Radius.Core/roleDefinitions/read'
      'Radius.Core/roleAssignments/read'
      'Microsoft.Resources/deployments/read'
      'Microsoft.Resources/deployments/write'
      'System.Resources/resourceGroups/read'
    ]
  }
}

resource platformEngineerAssignment 'Radius.Core/roleAssignments@2025-08-01-preview' = {
  name: guid(platformEngineerRole.id, identityIssuer, platformEngineer)
  properties: {
    roleDefinitionId: platformEngineerRole.id
    principal: {
      type: 'user'
      issuer: identityIssuer
      subject: platformEngineer
    }
  }
}

// The built-in environment-deployer role grants read and use of one
// environment. Scoping it to staging keeps production off limits.
resource stagingDeployerAssignment 'Radius.Core/roleAssignments@2025-08-01-preview' = {
  name: guid(stagingEnvironment, 'environment-deployer', identityIssuer, developer)
  scope: stagingEnvironment
  properties: {
    roleDefinitionId: '/providers/Radius.Core/roleDefinitions/environment-deployer'
    principal: {
      type: 'user'
      issuer: identityIssuer
      subject: developer
    }
  }
}
