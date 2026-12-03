// The Radius administrator defines the developer's role and assigns it.
// Deploy into the team resource group where developers deploy applications.
extension radius

@description('Trusted issuer of the people being assigned, from rad auth whoami.')
@minLength(1)
param identityIssuer string

@description('Subject of the application developer.')
@minLength(1)
param developer string = 'bob'

// Developers own applications and their Redis caches, but cannot create
// environments or recipe packs. Environment use is granted per environment.
resource appDeveloperRole 'Radius.Core/roleDefinitions@2025-08-01-preview' = {
  name: 'app-developer'
  properties: {
    displayName: 'Application Developer'
    description: 'Deploy applications and Redis caches in the team resource group.'
    permissions: [
      'Radius.Core/applications/read'
      'Radius.Core/applications/write'
      'Radius.Core/applications/delete'
      'Radius.Data/redisCaches/read'
      'Radius.Data/redisCaches/write'
      'Radius.Data/redisCaches/delete'
      'Microsoft.Resources/deployments/read'
      'Microsoft.Resources/deployments/write'
      'System.Resources/resourceGroups/read'
    ]
  }
}

resource appDeveloperAssignment 'Radius.Core/roleAssignments@2025-08-01-preview' = {
  name: guid(appDeveloperRole.id, identityIssuer, developer)
  properties: {
    roleDefinitionId: appDeveloperRole.id
    principal: {
      type: 'user'
      issuer: identityIssuer
      subject: developer
    }
  }
}
