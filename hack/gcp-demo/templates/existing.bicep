// References the topic app.bicep deployed, without managing it, and subscribes to it by the full name it reads.
extension gcp

resource jobs 'GCP.PubSub/Topic@v1' existing = {
  alias: 'jobs-ref'
  properties: {
    name: 'jobs'
  }
}

resource audit 'GCP.PubSub/Subscription@v1' = {
  alias: 'jobs-audit'
  properties: {
    name: 'jobs-audit'
    topic: jobs.properties.id
    labels: {
      team: jobs.properties.labels.team
    }
  }
}
