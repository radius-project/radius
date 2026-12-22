// Bicep recipe for Radius.Data/redisCaches, owned by the platform engineer.
// It runs one in-cluster Redis instance in the environment's namespace.
extension kubernetes with {
  namespace: context.runtime.kubernetes.namespace
  kubeConfig: ''
} as kubernetes

@description('Recipe context supplied by Radius.')
param context object

@description('Redis maxmemory setting, set by the recipe pack.')
@minLength(1)
param maxMemory string = '64mb'

var instance = 'redis-${uniqueString(context.resource.id)}'
var labels = {
  app: 'redis'
  resource: context.resource.name
}

resource redis 'apps/Deployment@v1' = {
  metadata: {
    name: instance
  }
  spec: {
    selector: {
      matchLabels: labels
    }
    template: {
      metadata: {
        labels: labels
      }
      spec: {
        containers: [
          {
            name: 'redis'
            image: 'ghcr.io/radius-project/mirror/redis:6.2'
            args: [
              '--maxmemory'
              maxMemory
            ]
            ports: [
              {
                containerPort: 6379
              }
            ]
          }
        ]
      }
    }
  }
}

resource service 'core/Service@v1' = {
  metadata: {
    name: instance
  }
  spec: {
    type: 'ClusterIP'
    selector: labels
    ports: [
      {
        port: 6379
      }
    ]
  }
}

output result object = {
  // The deployment engine omits Kubernetes resources from its output.
  resources: [
    '/planes/kubernetes/local/namespaces/${service.metadata.namespace}/providers/core/Service/${service.metadata.name}'
    '/planes/kubernetes/local/namespaces/${redis.metadata.namespace}/providers/apps/Deployment/${redis.metadata.name}'
  ]
  values: {
    host: '${service.metadata.name}.${service.metadata.namespace}.svc.cluster.local'
    port: 6379
  }
}
