# Radius Bicep Argo CD Plugin (`radius-bicep`)

The `radius-bicep` Argo CD plugin compiles `.bicep` and `.bicepparam` files in your Git repository into Radius `DeploymentTemplate` Kubernetes resources whenever Argo CD syncs an `Application`.

## Install the Sidecar on `argocd-repo-server`

Add the `radius-bicep-cmp` sidecar container and `cmp-tmp` volume to the `argocd-repo-server` Deployment:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: argocd-repo-server
  namespace: argocd
spec:
  template:
    spec:
      containers:
        - name: radius-bicep-cmp
          image: ghcr.io/radius-project/argocd-plugin:latest
          securityContext:
            runAsNonRoot: true
            runAsUser: 999
            readOnlyRootFilesystem: true
            allowPrivilegeEscalation: false
            capabilities:
              drop:
                - ALL
          volumeMounts:
            - name: var-files
              mountPath: /var/run/argocd
            - name: plugins
              mountPath: /home/argocd/cmp-server/plugins
            - name: cmp-tmp
              mountPath: /tmp
      volumes:
        - name: cmp-tmp
          emptyDir: {}
```

## Configure Your Repository and Argo CD `Application`

### Repository Files

- **`bicepconfig.json` *(optional)*:** You do not need to check a `bicepconfig.json` into your repository for standard Radius and AWS Bicep extensions; the sidecar includes a built-in default configuration. Commit a `bicepconfig.json` only when your templates use custom Bicep extensions.
- **`.bicepparam` / `.parameters.json` *(optional)*:** Place `<stem>.parameters.json` or `<stem>.bicepparam` alongside `<stem>.bicep` (for example, `app.bicepparam` next to `app.bicep`) and the plugin picks it up automatically. If both exist, `<stem>.parameters.json` takes precedence.

### Plugin Parameters (`spec.source.plugin.parameters`)

When a directory contains a single `.bicep` file and uses the default settings below, no `spec.source.plugin` block is needed. Add `spec.source.plugin` on the Argo CD `Application` when you want to set any of these parameters:

| Name             | Default                        | When to use                                                                                                                                                                     |
|------------------|--------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `resourceGroup`  | `default`                      | Deploy into a Radius resource group other than `default`.                                                                                                                       |
| `parametersFile` | *(auto-detected)*              | Select a specific `.bicepparam` or `.parameters.json` file (such as `app.prod.bicepparam`) instead of the auto-detected `<stem>.parameters.json` or `<stem>.bicepparam`.        |
| `bicepFiles`     | *(single-file auto-discovery)* | Required when `spec.source.path` has more than one `.bicep` file. Provide a comma-separated list in deployment order (for example, `env.bicep, app.bicep`) to apply sync waves. |
| `azureScope`     | *(none)*                       | Pass an Azure subscription or resource group scope (for example, `/subscriptions/<sub-id>/resourceGroups/<rg>`) for Azure resources.                                            |
| `awsScope`       | *(none)*                       | Pass an AWS account and region scope (for example, `/planes/aws/aws/accounts/<account-id>/regions/<region>`) for AWS resources.                                                 |

## Usage Examples

### 1. Single `.bicep` File (Zero Plugin Config)

When `apps/my-radius-app` contains one `.bicep` file (such as `app.bicep`, plus an optional `app.bicepparam` or `app.parameters.json`), Argo CD detects the plugin automatically:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-radius-app
  namespace: argocd
spec:
  project: default
  source:
    repoURL: https://github.com/example/my-radius-gitops-repo.git
    targetRevision: main
    path: apps/my-radius-app
  destination:
    server: https://kubernetes.default.svc
    namespace: default
  syncPolicy:
    automated:
      prune: true
      selfHeal: true
```

### 2. Multiple `.bicep` Files in One Folder (`bicepFiles`)

When `apps/retail-store` contains multiple `.bicep` files (for example, `env.bicep` and `app.bicep`), list them in `bicepFiles` in the order they should be deployed:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: retail-store
  namespace: argocd
spec:
  project: default
  source:
    repoURL: https://github.com/example/my-radius-gitops-repo.git
    targetRevision: main
    path: apps/retail-store
    plugin:
      name: radius-bicep
      parameters:
        - name: resourceGroup
          string: retail-rg
        - name: bicepFiles
          string: env.bicep, app.bicep
  destination:
    server: https://kubernetes.default.svc
    namespace: default
  syncPolicy:
    automated:
      prune: true
      selfHeal: true
```

### 3. Environment-Specific `.bicepparam` (`parametersFile` and `resourceGroup`)

To deploy the same `.bicep` file across environments using environment-specific parameter files and scopes:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: payments-prod
  namespace: argocd
spec:
  project: default
  source:
    repoURL: https://github.com/example/my-radius-gitops-repo.git
    targetRevision: main
    path: apps/payments
    plugin:
      name: radius-bicep
      parameters:
        - name: resourceGroup
          string: prod-rg
        - name: parametersFile
          string: app.prod.bicepparam
        - name: azureScope
          string: /subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/prod-az-rg
  destination:
    server: https://kubernetes.default.svc
    namespace: default
```
