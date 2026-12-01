# Radius Bicep Argo CD Config Management Plugin (`radius-bicep`)

## Overview

The `radius-bicep` Config Management Plugin (CMP v2) runs as a non-root (`uid 999`) sidecar container inside the `argocd-repo-server` Deployment. When Argo CD syncs an Application whose source directory contains `.bicep` files (or explicitly selects the `radius-bicep` plugin), the CMP server invokes `radius-generate.sh`, which compiles the Bicep templates into `radapp.io/v1alpha3` `DeploymentTemplate` custom resources on `stdout` using `rad bicep generate-kubernetes-manifest --destination-file -`.

The sidecar image packages:

- The Radius CLI (`rad`) and a pinned Bicep CLI binary (`/usr/local/bin/bicep` linked at `/home/argocd/.rad/bin/bicep`).
- Pre-fetched Radius Bicep extensions under `/home/argocd/.bicep` so standard compilations do not require network egress at sync time.
- A fallback `/etc/radius/bicepconfig.json` (and `/bicepconfig.json`) used automatically when the Git repository does not check in its own `bicepconfig.json`.
- The CMP v2 plugin configuration (`/home/argocd/cmp-server/config/plugin.yaml`), the generation script (`/usr/local/bin/radius-generate.sh`), and this reference documentation (`/home/argocd/cmp-server/README.md`).

## Plugin Discovery (`discover.fileName: "*.bicep"`)

`plugin.yaml` configures `spec.discover.fileName: "*.bicep"`:

- **Single `.bicep` file (zero-config discovery):** When `spec.source.path` contains a single `.bicep` file (for example, `app.bicep`), Argo CD automatically selects the `radius-bicep` plugin without requiring a `spec.source.plugin` block on the `Application`. The generated `DeploymentTemplate` resource is named after the Argo CD `Application` (`ARGOCD_APP_NAME`, with any `<namespace>_` prefix stripped), and no `argocd.argoproj.io/sync-wave` annotation is added.
- **Multiple `.bicep` files (`bicepFiles` required):** When `spec.source.path` contains multiple `.bicep` files (for example, `env.bicep` and `app.bicep`), `radius-generate.sh` requires the `bicepFiles` plugin parameter to define the explicit compilation and deployment order. Each file in `bicepFiles` is compiled into its own `DeploymentTemplate` named after the file stem (`env`, `app`, etc.) and annotated with `argocd.argoproj.io/sync-wave: "0"`, `"1"`, and so on so Argo CD reconciles prerequisite resources (such as a Radius Environment) before dependent resources. If `bicepFiles` specifies only a single file, single-file naming (`ARGOCD_APP_NAME`) and no sync-wave annotation are used.

## Configuration Layers

Radius Bicep compilation in Argo CD separates compiler configuration, template parameter values, and CMP invocation options into three distinct layers:

| Layer                     | Mechanism                                       | Purpose                                                                                                                   | Resolution and Precedence                                                                                                                                                                                                                                                      |
|---------------------------|-------------------------------------------------|---------------------------------------------------------------------------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| 1. Bicep compiler config  | `bicepconfig.json`                              | Configures OCI extension registries (`radius`, `aws`, or custom Bicep extensions).                                        | Uses `bicepconfig.json` from the `.bicep` file's directory or any ancestor directory in the Git repo. If none is present, `radius-generate.sh` temporarily copies `/etc/radius/bicepconfig.json` for the compilation and cleans it up on exit.                                 |
| 2. Template parameters    | `<stem>.parameters.json` or `<stem>.bicepparam` | Supplies values for Bicep `param` declarations in `<stem>.bicep`.                                                         | Passed to `rad bicep generate-kubernetes-manifest` via `--parameters @<file>`. Resolved in order: (1) explicit `parametersFile` plugin parameter (must exist if set), (2) `<stem>.parameters.json` alongside `<stem>.bicep`, (3) `<stem>.bicepparam` alongside `<stem>.bicep`. |
| 3. Argo CD CMP parameters | `spec.source.plugin.parameters`                 | Controls target Radius resource group, explicit parameter file selection, multi-file ordering, and cloud provider scopes. | Exposed by Argo CD as `PARAM_<NAME>` environment variables and mapped to `rad bicep generate-kubernetes-manifest` flags as listed below.                                                                                                                                       |

### Supported Plugin Parameters (`spec.source.plugin.parameters`)

| Parameter        | Default                        | Mapped CLI Flag / Behavior                                 | Description                                                                                                                                                                         |
|------------------|--------------------------------|------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `resourceGroup`  | `default`                      | `--group <value>`                                          | Target Radius resource group scope (`/planes/radius/local/resourceGroups/<value>`).                                                                                                 |
| `parametersFile` | *(auto-detected)*              | `--parameters @<file>`                                     | Explicit `.parameters.json` or `.bicepparam` file path (relative to `spec.source.path`). Overrides `<stem>.parameters.json` and `<stem>.bicepparam` auto-detection.                 |
| `bicepFiles`     | *(single-file auto-discovery)* | Positional `<file>.bicep` + `argocd.argoproj.io/sync-wave` | Comma- or whitespace-separated ordered list of `.bicep` files to compile. When more than one file is listed, injects `argocd.argoproj.io/sync-wave: "0"`, `"1"`, ... in list order. |
| `azureScope`     | *(none)*                       | `--azure-scope <value>`                                    | Optional Azure subscription or resource group scope (for example, `/subscriptions/<sub-id>/resourceGroups/<rg>`) added to `spec.providerConfig.az`.                                 |
| `awsScope`       | *(none)*                       | `--aws-scope <value>`                                      | Optional AWS account and region scope (for example, `/planes/aws/aws/accounts/<account-id>/regions/<region>`) added to `spec.providerConfig.aws`.                                   |

In addition, `radius-generate.sh` automatically forwards `ARGOCD_APP_REVISION` as `--source-revision <sha>` (setting `metadata.annotations["radapp.io/source-revision"]`) and, when compiling a single `.bicep` file, forwards `ARGOCD_APP_NAME` as `--name <app-name>`.

## Example Argo CD `Application` Manifests

### 1. Single-file auto-discovered (`app.bicep` + `app.bicepparam`)

When the target directory contains a single `app.bicep` (and an optional `app.bicepparam` or `app.parameters.json`), Argo CD auto-discovers the `radius-bicep` plugin with no `plugin:` stanza required:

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

### 2. Multi-file ordered deployment (`bicepFiles: env.bicep, app.bicep`)

When a directory contains both an environment definition (`env.bicep`) and an application definition (`app.bicep`), specify `bicepFiles` so `env.bicep` is emitted in sync wave `"0"` and `app.bicep` in sync wave `"1"`:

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

### 3. Environment-specific parameter file (`parametersFile` + `resourceGroup`)

To deploy the same `.bicep` template across multiple environments with environment-specific `.bicepparam` or `.parameters.json` files and cloud scopes:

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

## Operator Sidecar Configuration (`argocd-repo-server`)

The `argocd-plugin` image sets `ENTRYPOINT ["/var/run/argocd/argocd-cmp-server"]` and runs as `uid 999`, so operators can attach it to `argocd-repo-server` without overriding `command:`. Mount the shared `var-files` and `plugins` volumes from `argocd-repo-server` along with an `emptyDir` volume at `/tmp`:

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
