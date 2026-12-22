// The running example: uploads in a Cloud Storage bucket, jobs on a Pub/Sub topic, and a worker subscription.
extension gcp

@description('The bucket name, which is globally unique.')
param bucketName string = 'contoso-uploads-7f3a'

@description('The bucket location, which GCP can\'t change after create.')
param bucketLocation string = 'US-CENTRAL1'

@description('The team label on the topic.')
param team string = 'uploads'

@description('The worker subscription\'s ack deadline.')
param ackDeadlineSeconds int = 20

resource uploads 'GCP.Storage/Bucket@v1' = {
  alias: 'uploads'
  properties: {
    name: bucketName
    location: bucketLocation
    iamConfiguration: {
      uniformBucketLevelAccess: {
        enabled: true
      }
    }
  }
}

resource jobs 'GCP.PubSub/Topic@v1' = {
  alias: 'jobs'
  properties: {
    name: 'jobs'
    labels: {
      team: team
    }
  }
}

resource worker 'GCP.PubSub/Subscription@v1' = {
  alias: 'jobs-worker'
  properties: {
    name: 'jobs-worker'
    topic: jobs.properties.id
    ackDeadlineSeconds: ackDeadlineSeconds
  }
}

output topicId string = jobs.properties.id
