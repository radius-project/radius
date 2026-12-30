// A GCP bucket and a Cloud Run service deployed directly, a Radius queue that the GCP Pub/Sub Recipe turns into a
// topic and a subscription, and a container that connects to all three. Radius has no code for GCP: UCP serves the
// GCP types from the GCP cloud definition that rad cloud install stored.
extension radius
extension gcp
extension radiusMessaging

@description('The Radius environment ID.')
param environment string

@description('The environment\'s GCP scope, as rad env update --cloud-scope set it.')
param gcpScope string = '/planes/gcp/gcp/projects/contoso-dev/locations/us-central1'

resource uploads 'GCP.Storage/Bucket@v1' = {
  alias: 'uploads'
  properties: {
    name: 'contoso-uploads-7f3a'
    location: 'us-central1'
    labels: {
      team: 'uploads'
    }
  }
}

resource hello 'GCP.Run/Service@v1' = {
  alias: 'hello'
  properties: {
    name: 'hello'
    template: {
      containers: [
        {
          image: 'us-docker.pkg.dev/cloudrun/container/hello'
        }
      ]
      scaling: {
        maxInstanceCount: 3
      }
    }
  }
}

resource app 'Radius.Core/applications@2025-08-01-preview' = {
  name: 'cloud-demo'
  location: 'global'
  properties: {
    environment: environment
  }
}

resource jobs 'Radius.Messaging/queues@2025-08-01-preview' = {
  name: 'jobs'
  properties: {
    application: app.id
    environment: environment
  }
}

resource frontend 'Radius.Compute/containers@2025-08-01-preview' = {
  name: 'frontend'
  location: 'global'
  properties: {
    application: app.id
    environment: environment
    containers: {
      main: {
        image: 'ghcr.io/radius-project/magpiego:latest'
        env: {
          UPLOADS_BUCKET: {
            value: uploads.properties.name
          }
          HELLO_URL: {
            value: hello.properties.uri
          }
        }
      }
    }
    connections: {
      uploads: {
        source: '${gcpScope}/providers/GCP.Storage/Bucket/uploads'
      }
      hello: {
        source: '${gcpScope}/providers/GCP.Run/Service/hello'
      }
      jobs: {
        source: jobs.id
      }
    }
  }
}

output helloURL string = hello.properties.uri
