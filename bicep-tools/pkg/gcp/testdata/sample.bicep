extension gcp with {
  project: 'my-project'
}

resource bucket 'GCP.Storage/Bucket@v1' = {
  name: 'my-bucket'
  properties: {
    location: 'US'
    storageClass: 'STANDARD'
    versioning: {
      enabled: true
    }
  }
}

resource topic 'GCP.PubSub/Topic@v1' = {
  name: 'orders'
  properties: {
    labels: {
      team: 'shop'
    }
  }
}

resource subscription 'GCP.PubSub/Subscription@v1' = {
  name: 'orders-worker'
  properties: {
    topic: topic.name
    ackDeadlineSeconds: 20
  }
}

output bucketId string = bucket.properties.id
