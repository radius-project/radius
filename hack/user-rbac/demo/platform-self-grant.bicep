// The platform engineer tries to create a role and grant it to themselves.
// Expected: denied with Radius.Core/roleDefinitions/write; nothing is created.
extension radius

@description('Trusted issuer of the platform engineer, from rad auth whoami.')
@minLength(1)
param identityIssuer string

@description('Scope the platform engineer tries to take over.')
@minLength(1)
param assignmentScope string

@description('Subject of the platform engineer.')
@minLength(1)
param platformEngineer string = 'alice'

resource selfAdminRole 'Radius.Core/roleDefinitions@2025-08-01-preview' = {
  name: 'alice-self-admin'
  properties: {
    displayName: 'Alice Self Admin'
    permissions: [
      'Radius.Core/roleAssignments/write'
      'Radius.Core/roleDefinitions/write'
    ]
  }
}

resource selfAssignment 'Radius.Core/roleAssignments@2025-08-01-preview' = {
  name: guid(assignmentScope, selfAdminRole.id, identityIssuer, platformEngineer)
  scope: assignmentScope
  properties: {
    roleDefinitionId: selfAdminRole.id
    principal: {
      type: 'user'
      issuer: identityIssuer
      subject: platformEngineer
    }
  }
}
