// A Recipe Pack with only the GCP Pub/Sub Recipe for Radius.Messaging/queues, which kind-up.sh published to the local
// registry. The Recipe reads the environment's GCP scope from context.clouds.gcp.
extension radius

@description('The Recipe\'s OCI reference, as the cluster reaches the local registry.')
param queuesRecipe string

resource pack 'Radius.Core/recipePacks@2025-08-01-preview' = {
  name: 'gcp-queues'
  properties: {
    recipes: {
      'Radius.Messaging/queues': {
        kind: 'bicep'
        source: queuesRecipe
        plainHttp: true
        parameters: {
          namePrefix: 'contoso-dev-radius'
        }
      }
    }
  }
}
