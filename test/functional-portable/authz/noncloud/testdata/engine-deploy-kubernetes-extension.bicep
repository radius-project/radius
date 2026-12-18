// The first deployment of an application, with a ConfigMap written into the environment's
// namespace through the Kubernetes extension. In enforce, UCP approves Kubernetes extension
// resources only in the namespace of an environment the deployment binds.
extension radius
extension kubernetes with {
  namespace: 'default'
  kubeConfig: ''
} as k8s

@description('The resource ID of an existing environment.')
param environment string

@description('The name of the application.')
param appName string

@description('The Kubernetes namespace of the environment.')
param envNamespace string

@description('The name of the ConfigMap.')
param configMapName string

resource app 'Radius.Core/applications@2025-08-01-preview' = {
  name: appName
  location: 'global'
  properties: {
    environment: environment
  }
}

resource configMap 'core/ConfigMap@v1' = {
  metadata: {
    name: configMapName
    namespace: envNamespace
  }
  data: {
    deployedBy: 'authz-engine-deploy'
  }
  // The ConfigMap has no symbolic reference to the application, so the dependency is explicit
  // and the ConfigMap is written as part of the application's first deployment.
  dependsOn: [
    app
  ]
}
