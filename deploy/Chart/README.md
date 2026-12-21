# Introduction

The Radius helm chart deploys the Radius services on a Kubernetes cluster using Helm.

## Prerequisites

- Kubernetes cluster with RBAC enabled
- Helm 3

## Installing the Chart

To install the chart with the release name `radius` from a source checkout:

```console
helm upgrade --wait --install radius deploy/Chart -n radius-system
```

### Changing values with standalone Helm 4 after a rad install

New `rad` installs apply chart resources under the `helm` field manager, the default for a Helm 4 executable named `helm`. You can change chart values with an ordinary `helm upgrade`; conflicts with independent field owners still surface. Helm 3 client-side releases do not need a field-manager handoff.

Older `rad` installs can leave chart fields owned by `rad`. An unchanged-values Helm upgrade does not transfer exclusive ownership. If a changed-value upgrade reports `conflict with "rad"`, either continue using `rad upgrade kubernetes` or hand off the named chart object before retrying standalone Helm. For example, from a source checkout with Bash, `kubectl` and `jq`:

```bash
bash deploy/migrate-helm-field-manager.sh "$CONTEXT" radius-system radius configmap/applications-rp-config
```

Set `CONTEXT` to the intended Kubernetes context; the helper rejects an empty context. It checks the release name and namespace and updates only the legacy `rad` apply entry, leaving values, direct updates, subresources and other managers alone. If `helm` already has an apply entry, the helper removes the old entry only when `helm` owns every field `rad` still owns. On refusal, or a conflict with another manager, inspect the ownership before proceeding; do not use `--force-conflicts` as a release-wide migration. If the object changed concurrently, review it and rerun. Repeat only for affected chart objects.

When upgrading a v0.62.0 installation, `rad upgrade kubernetes` automatically hands off the old `dynamic-rp` Deployment port (TCP 5443) so Helm can replace it with TCP 8082. A plain Helm upgrade does not run this step. If another manager also owns the old port, coordinate with that owner before retrying; the automatic handoff does not remove its fields.

### Upgrading with component authorization settings

**Start here:** [Enable component DryRun or Enforce](../../docs/contributing/contributing-code/contributing-code-control-plane/configSettings.md#3-enable-component-dryrun-or-enforce) walks through installing, preparing namespaces, reviewing DryRun logs, and moving to Enforce.

Choose at most one global authorization flag (setting both fails chart rendering):

- **Off (default):** `global.rbac.enabled=false`, `global.rbac.dryRun=false`. No cert-manager requirement, component tokens, or execution approvals.
- **DryRun:** `global.rbac.dryRun=true`. Enables internal authentication across Radius and the Deployment Engine (DE) and logs would-deny decisions without blocking requests.
- **Enforce:** `global.rbac.enabled=true`. Rejects failed component checks, enforces per-operation execution approvals, deploys workloads with per-environment Kubernetes identities, and isolates provider stores and credentials.

For a fresh Enforce install with default Radius-managed TLS:

```bash
rad install kubernetes --set global.rbac.enabled=true
```

Use `--set global.rbac.dryRun=true` instead for DryRun. Both active modes automatically enable DE authentication as well as UCP, Applications RP, Dynamic RP, and the controller.

Active modes require cert-manager v1.20.0 or later (CRDs, controller, and webhook). `rad install kubernetes` and `rad upgrade kubernetes` install and verify cert-manager automatically; plain `helm install` or `helm upgrade` requires you to install a supported cert-manager first. Unlike v0.62.0 (where these flags were inactive), retaining either flag on upgrade activates certificate creation, so inspect saved Helm values before upgrading. See [cert-manager troubleshooting](../../docs/contributing/contributing-code/contributing-code-control-plane/troubleshooting-installation.md#cert-manager).

#### Internal service certificate modes

`global.rbac.tls.provider` selects how internal component traffic is encrypted:

- **`radius` (default):** Components verify SPIFFE server TLS (`spiffe://<trustDomain>/ns/<namespace>/sa/<receiver>`, with `global.rbac.spiffe.trustDomain` defaulting to `radius.internal`) and send receiver-scoped ServiceAccount tokens. `ucp`, `applications-rp`, `dynamic-rp`, and `bicep-de` mount `<component>-spiffe` server Secrets at `/var/run/radius/spiffe`, and those components plus `controller` mount public `ca.crt` at `/var/run/radius/ca` (pods wait until cert-manager issues them). Changing `trustDomain` reissues certificates and restarts callers, causing a brief interruption.
- **`external`:** Internal listeners use HTTP (`authorization.tlsProvider: external`) under **customer-provided authenticated encryption** while keeping the same receiver-scoped ServiceAccount tokens and caller checks. External components mount no Radius internal certificate Secrets or CA bundle, while UCP's aggregated API on port 9443 keeps its independent HTTPS certificate and cert-manager requirement. Read the [external-mode operator contract](../../docs/contributing/contributing-code/contributing-code-control-plane/configSettings.md#external-mode-operator-contract) before selecting it. Retired `global.rbac.mtls` settings and `global.rbac.tlsProvider` fail rendering.

`global.rbac.certificates.mode` selects how cert-manager issues certificates:

- **`selfSigned` (default):** Generates independent CAs for UCP aggregation (`radius-apiserver-ca`, with either TLS provider) and, with the `radius` provider, internal server TLS (`radius-ca`), marked with `radapp.io/release-name` and `radapp.io/release-namespace`. cert-manager's cainjector copies `ca.crt` from `radius-apiserver-ca` into the `v1alpha3.api.ucp.dev` APIService `caBundle`; verify `kubectl get apiservice v1alpha3.api.ucp.dev -o yaml` after CA renewal.
- **`caSecret`:** Set `global.rbac.certificates.caSecret` to an operator-owned `kubernetes.io/tls` Secret in the release namespace (`tls.crt` with the dedicated intermediate followed by its chain, and matching `tls.key`). Never reuse this Secret for `global.rootCA.secretName` or `global.targetCluster.secretName`.
- **`issuerRef`:** Set `global.rbac.certificates.issuerRef` to a Ready `cert-manager.io` Issuer in the release namespace or a ClusterIssuer. Restrict CertificateRequest approval on that CA to the actual release namespace and exactly one allowed SAN (`spiffe://<trust-domain>/ns/<release-namespace>/sa/<receiver>` or `ucp.<release-namespace>.svc`), rejecting extra identities or requests from other namespaces; Radius does not install an external approver.

Both BYO modes (`caSecret` and `issuerRef`) require `global.rbac.certificates.caBundle` set to a single public PEM certificate for the dedicated signing CA (not the root chain or private key) and reserve `radius-apiserver-trust` for aggregation trust. `rad upgrade kubernetes` and `rad install kubernetes --reinstall` preserve an established BYO selection (or confirm it via `--ca-secret`/`--ca-cert`+`--ca-key` or `--cert-issuer`+`--ca-bundle`), and refuse local `--chart` files or values containing `--ca-key` so private keys never enter Helm history. See [server certificate troubleshooting](../../docs/contributing/contributing-code/contributing-code-control-plane/troubleshooting-installation.md#server-certificates-and-the-radius-ca-bundle) for BYO retry and pin rules.

### Changing the authorization mode or upgrading from an mTLS build

Use `rad` (not plain Helm) whenever changing authorization modes or TLS providers so trust staging and safety checks run:

- **`DryRun` to `Enforce`:** Run `rad upgrade kubernetes --set global.rbac.dryRun=false --set global.rbac.enabled=true` (explicitly clearing `dryRun` because upgrades merge saved values), then drain non-Enforce work and confirm the latch token as described in [Resuming Enforce after Off or DryRun](#resuming-enforce-after-off-or-dryrun).
- **`DryRun` or `Enforce` to `Off`:** Supported in place with `rad upgrade kubernetes` (provided no rotation, provider transition, or unfinished bootstrap is active). Switching to Off stages UCP onto `ucp-cert`, removes eligible release-owned `-spiffe` Secrets, and retains the CAs the installation created (`radius-apiserver-ca`, plus `radius-ca` with the `radius` provider), `radius-selfsigned-bootstrap`, public trust Secrets, the `radius-certificate-bootstrap` journal, and `cert-manager` so you can re-enable authorization later without regenerating CAs. To remove retained material, run `rad uninstall kubernetes` (keeps data) or `rad uninstall kubernetes --purge` (deletes Radius data). Never delete the bootstrap journal by hand.
- **`Off` to `DryRun` or `Enforce`:** Supported in place with `rad upgrade kubernetes` or `rad install kubernetes --reinstall` **only** when an earlier `selfSigned` enabled installation left its intact bootstrap journal, CAs, Issuers, and trust Secrets in place (`rad` stages UCP's serving certificate through `radius-apiserver-transition`; `rad rollback` cannot re-enable authorization from Off). If the installation was always Off, used BYO certificates, or has altered retained material, run `rad uninstall kubernetes --purge` (deletes Radius data) and perform a fresh `rad install kubernetes` with DryRun or Enforce.
- **Changing TLS provider (`radius` and `external`):** The selected provider is recorded on `ucp-config` even in Off. Change it with `rad upgrade kubernetes --tls-provider <radius|external> --confirm-tls-provider-outage` (incurs an outage until the new provider is verified; `--recover-tls-provider-transition` abandons an interrupted transition before apply). A transition requires DryRun or Enforce to be active already, cannot change the authorization mode in the same upgrade, and from `external` to `radius` supports only `selfSigned` certificates, not `caSecret` or `issuerRef`. `--reset-values` requires restating a stored provider with `--tls-provider` or `--set global.rbac.tls.provider`.
- **CA rotation and interrupted installs:** `--ca-rotation-phase` (`publish`, `adopt`, `issue`, `retire`, or `recover` before issuance) gates on component loaded-trust reports; rotating internal trust remains blocked until DE reports loaded trust ([#14047](https://github.com/radius-project/radius/issues/14047)). Retry an interrupted fresh install with the same chart and settings (`--reinstall` if Helm already created the release) under the `radius-identity-operation` Lease; restrict `radius-certificate-bootstrap` and Helm release Secrets to cluster administrators. Pre-release client-certificate mTLS builds are incompatible with ServiceAccount token authentication. See [partial-install recovery](../../docs/contributing/contributing-code/contributing-code-control-plane/troubleshooting-installation.md#recovering-from-a-partial-install-or-uninstall).

### Internal authentication protocol compatibility

DryRun and Enforce require every Radius control-plane image (`ucp`, `applications-rp`, `dynamic-rp`, and `controller`) to speak internal authentication protocol v1, declared by `radius.io/internal-auth-protocol: "1"` in `Chart.yaml`:

- `rad install kubernetes`, `rad upgrade kubernetes`, and `rad rollback kubernetes` refuse any chart or revision lacking that annotation when the deployed or target mode is DryRun or Enforce (switch to Off first before moving to an older chart, and do not bypass with plain `helm upgrade` or `helm rollback`).
- Per-component image or tag overrides on `ucp`, `rp`, `dynamicrp`, and `controller` are refused in DryRun and Enforce; use `global.imageRegistry` and `global.imageTag` instead.
- `de.image` and `de.tag` overrides remain allowed, and `rad install`/`rad upgrade` warn that custom DE image compatibility is unverified.

### Deployment Engine token authentication integration prerequisite

DE internal authentication follows the global mode automatically: setting `global.rbac.dryRun=true` or `global.rbac.enabled=true` enables it, including with the default image tag (`global.imageTag`, then `Chart.AppVersion`). Token validation and projected-token callbacks are included from [Deployment Engine v0.63.0](https://github.com/azure-octo/deployment-engine/tree/v0.63.0/src/DeploymentEngine/Authentication) (reviewed main commit [`491be3726ae1c6b2294b67255fc978a5d9060fcc`](https://github.com/azure-octo/deployment-engine/commit/491be3726ae1c6b2294b67255fc978a5d9060fcc)). If you override `de.image` or `de.tag`, ensure the image supports both protocol v1 and UCP's credential-broker and execution contracts.

In DryRun and Enforce:

- DE calls `ucp.<namespace>.svc:9444/apis/api.ucp.dev/v1alpha3` (`RADIUSBACKENDURL`) and `ucp.<namespace>.svc:9444` (`RADIUS_CREDENTIAL_BROKER_URL`) with a projected 600-second token for audience `ucp`, and UCP calls `bicep-de.<namespace>.svc:6443` with a token for audience `bicep-de` (`https` for `radius`, `http` for `external`). Kubernetes API credentials stay separate (`RADIUS_INTERNAL_AUTH_API_*`). In Off, DE calls `https://ucp.<namespace>:443/apis/api.ucp.dev/v1alpha3` without an internal token.
- In Enforce, the chart removes `bicep-de`'s `cluster-admin` ClusterRoleBinding (DE deploys only with per-operation broker tokens) and restricts `/metrics` on port 6443 to `ucp` (anonymous Prometheus scrape annotations are removed in both active modes). In Off and DryRun, `bicep-de` retains `cluster-admin`.
- The deprecated `de.internalAuth.enabled` value is optional; if set (or left in stored Helm values from an earlier install), it must match the global mode. Clear a stored override with `rad upgrade kubernetes --set de.internalAuth.enabled=null`. Retired enabled `de.ucpMTLS` and `de.externalIdentity` values fail rendering.

### Namespace authority configuration

Administrator-owned service configuration defines GitOps namespace authority under `authorization.namespaceMappings`, rendered from [`global.rbac.namespaceMappings`](#controller-namespace-mappings). Restrict write access to administrators; see [namespace authority configuration](../../docs/architecture/controller.md#namespace-authority-configuration).

### Namespaces Radius did not create

In Enforce, Radius deploys template resources as an environment-specific ServiceAccount (`radius-template-<hash>` in `radius-deployers`, configurable via `global.rbac.identities.templateNamespace`) rather than using standing component credentials. That ServiceAccount has permissions only in namespaces with a `RoleBinding` granting `ClusterRole/radius-template` to it:

- **Namespaces Radius creates** (new legacy `Applications.Core` environment namespaces and `<env-ns>-<app>` application namespaces) receive `RoleBinding/radius-template` automatically.
- **Any namespace Radius did not create for that environment** — including `default`, pre-existing namespaces, namespaces created before Enforce without Radius ownership, or namespaces deleted and recreated (new UID) — **must be bound before deploying there** (both in-cluster and on [target clusters](#target-cluster-prerequisites-under-component-authorization)). Off and DryRun use component credentials and need no binding.

Compute `<hash>` as the first 20 hex characters of the SHA-256 of the lowercased environment ID. For example, `printf '%s' '/planes/radius/local/resourcegroups/default/providers/radius.core/environments/dev' | shasum -a 256 | cut -c1-20` outputs `8816ee8b8f751ae8e365`:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: radius-template
  namespace: my-namespace
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: radius-template
subjects:
  - kind: ServiceAccount
    name: radius-template-8816ee8b8f751ae8e365
    namespace: radius-deployers
```

How common workflows behave in Enforce:

- **`rad init` and `rad init --full` (in-cluster):** Creates `RoleBinding/radius-template-<hash>` automatically in the existing target namespace (`default` for plain `rad init`) using your Kubernetes user credentials. If the namespace is missing, `rad init` fails and asks you to create it. If you lack RBAC to create RoleBindings, `rad init` fails and prints the binding an administrator must create. An existing RoleBinding that already grants `ClusterRole/radius-template` to the ServiceAccount is reused. With a remote [target cluster](#target-cluster-prerequisites-under-component-authorization), `rad init` reminds you to create the binding on the target.
- **`rad env create` or Bicep `Radius.Core/environments`:** Never creates the namespace or RoleBinding. Both must exist beforehand, or Radius rejects the environment with HTTP 400 naming the missing RoleBinding and ServiceAccount.
- **Unbound application or recreated namespaces:** Deployments into an unbound existing namespace fail with `Forbidden` until an administrator creates the RoleBinding. Find an existing environment's ServiceAccount with `kubectl get serviceaccounts -n radius-deployers -o 'custom-columns=NAME:.metadata.name,ENVIRONMENT:.metadata.annotations.radius\.dev/environment'`.
- **Templates with only `extension kubernetes` resources:** Enforce approves `extension kubernetes` operations only in a bound environment's or application's namespace, so templates containing only Kubernetes resources must declare or reference a Radius environment (or an application referencing one).

### Target cluster prerequisites under component authorization

With `global.targetCluster.enabled=true` and `global.rbac.enabled=true`, only UCP's [credential broker](../../docs/architecture/ucp.md#kubernetes-tokens-and-remote-targets) mounts the target kubeconfig (after verifying the target's `kube-system` Namespace UID differs from the control-plane cluster's). Applications RP, Dynamic RP, and DE deploy using short-lived target tokens for `radius-recipe` in `global.targetCluster.identityNamespace` (release namespace by default) and `radius-template-<hash>` in `global.rbac.identities.templateNamespace` (`radius-deployers` by default). With authorization Off or DryRun, components mount the target kubeconfig directly as before.

When UCP runs in Enforce:

- **With a `cluster-admin` target kubeconfig:** UCP automatically creates `identityNamespace`, `radius-deployers`, `ServiceAccount/radius-recipe`, `ClusterRoleBinding/radius-recipe-<recipeClusterRole>` (`radius-recipe-cluster-admin` by default), `ClusterRole/radius-template` (including `global.rbac.identities.templateAdditionalRules`), each environment's `radius-template-<hash>` ServiceAccount, and RoleBindings in namespaces Radius creates on the target. Periodic sweeps clean up deleted environments' ServiceAccounts/bindings and installation-recorded `radius-recipe` subjects after `identityNamespace` or `recipeClusterRole` changes.
- **With a least-privilege target kubeconfig:** Until required objects and permissions exist on the target, requests return HTTP 503 `TargetClusterNotReady` listing every missing object or `<verb> <resource>` check (retried every 10 seconds without restarting UCP). Apply the manifest below, and pre-bind any namespace Radius did not create as shown in [Namespaces Radius did not create](#namespaces-radius-did-not-create). With a target cluster, gateway hostname discovery is skipped, so set `rp.publicEndpointOverride` or specify a gateway hostname.

The manifest below sets up a least-privilege target kubeconfig matching chart defaults. Adjust `radius-system` (`identityNamespace`), `radius-deployers` (`templateNamespace`), `radius-target-deployer` (your kubeconfig's identity), `templateAdditionalRules`, and `recipeClusterRole` if customized:

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: radius-system
---
apiVersion: v1
kind: Namespace
metadata:
  name: radius-deployers
  labels:
    app.kubernetes.io/name: radius-template
    app.kubernetes.io/part-of: radius
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: radius-recipe
  namespace: radius-system
  labels:
    app.kubernetes.io/name: radius-recipe
    app.kubernetes.io/part-of: radius
automountServiceAccountToken: false
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: radius-template
  labels:
    app.kubernetes.io/name: radius-template
    app.kubernetes.io/part-of: radius
rules:
  - apiGroups: [""]
    resources:
      - configmaps
      - endpoints
      - events
      - persistentvolumeclaims
      - pods
      - pods/attach
      - pods/eviction
      - pods/exec
      - pods/log
      - pods/portforward
      - podtemplates
      - replicationcontrollers
      - replicationcontrollers/scale
      - secrets
      - serviceaccounts
      - serviceaccounts/token
      - services
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"]
  - apiGroups: [""]
    resources: ["namespaces"]
    verbs: ["get"]
  - apiGroups: ["rbac.authorization.k8s.io"]
    resources: ["roles", "rolebindings"]
    verbs: ["create", "get", "update", "patch", "delete"]
  - apiGroups:
      - apps
      - autoscaling
      - batch
      - coordination.k8s.io
      - discovery.k8s.io
      - events.k8s.io
      - networking.k8s.io
      - policy
    resources: ["*"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"]
  - apiGroups: ["projectcontour.io"]
    resources: ["httpproxies"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"]
  - apiGroups: ["secrets-store.csi.x-k8s.io"]
    resources: ["secretproviderclasses"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"]
  - apiGroups: ["dapr.io"]
    resources: ["components"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"]
  - apiGroups: ["gateway.networking.k8s.io"]
    resources: ["httproutes", "tlsroutes", "tcproutes", "udproutes"]
    verbs: ["get", "create", "patch", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: radius-recipe-cluster-admin
  labels:
    app.kubernetes.io/name: radius-recipe
    app.kubernetes.io/part-of: radius
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: cluster-admin
subjects:
  - kind: ServiceAccount
    name: radius-recipe
    namespace: radius-system
---
# Rules for the kubeconfig's identity.
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: radius-ucp-token-issuer
  namespace: radius-system
rules:
  - apiGroups: [""]
    resources: ["serviceaccounts/token"]
    resourceNames: ["radius-recipe"]
    verbs: ["create"]
  - apiGroups: [""]
    resources: ["serviceaccounts"]
    resourceNames: ["radius-recipe"]
    verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: radius-ucp-token-issuer
  namespace: radius-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: radius-ucp-token-issuer
subjects:
  - kind: User
    name: radius-target-deployer
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: radius-ucp-template-identities
  namespace: radius-deployers
rules:
  - apiGroups: [""]
    resources: ["serviceaccounts"]
    verbs: ["get", "list", "create", "delete"]
  - apiGroups: [""]
    resources: ["serviceaccounts/token"]
    verbs: ["create"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: radius-ucp-template-identities
  namespace: radius-deployers
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: radius-ucp-template-identities
subjects:
  - kind: User
    name: radius-target-deployer
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: radius-ucp-target-identity
rules:
  - apiGroups: ["rbac.authorization.k8s.io"]
    resources: ["rolebindings"]
    verbs: ["create", "get", "list", "update", "delete"]
  - apiGroups: ["rbac.authorization.k8s.io"]
    resources: ["clusterroles"]
    resourceNames: ["radius-template"]
    verbs: ["get", "bind"]
  - apiGroups: ["rbac.authorization.k8s.io"]
    resources: ["clusterroles"]
    resourceNames: ["cluster-admin"]
    verbs: ["get"]
  - apiGroups: ["rbac.authorization.k8s.io"]
    resources: ["clusterrolebindings"]
    resourceNames: ["radius-recipe-cluster-admin"]
    verbs: ["get"]
  - apiGroups: [""]
    resources: ["namespaces"]
    verbs: ["get", "create", "update"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: radius-ucp-target-identity
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: radius-ucp-target-identity
subjects:
  - kind: User
    name: radius-target-deployer
```

The broker requests each Kubernetes token for the operation record's remaining lifetime, capped at 1 hour by default and never less than the 10-minute TokenRequest minimum; the expiration timestamp that Kubernetes returns governs the token, so it can outlive a record that is about to expire. An issued token stays valid until that expiration even if the Radius operation is revoked early. Deleting the ServiceAccount invalidates all tokens issued for it, and removing a RoleBinding or ClusterRoleBinding immediately removes permissions for subsequent requests.

### Upgrading the controller rollout strategy

The controller now uses `Recreate` to prevent old and new dispatchers from running concurrently during an upgrade. Existing installations, including v0.62.0, used the API-defaulted `RollingUpdate` strategy. Helm 4 server-side apply cannot remove those defaulted fields, so an unprepared upgrade fails with `rollingUpdate: Forbidden: may not be specified when strategy type is Recreate`.

The current `rad upgrade kubernetes` and `rad install kubernetes --reinstall` migrate the controller strategy automatically when the target chart requests `Recreate`. The migration preserves the Deployment, replica count, and pod template; `--preflight-only` does not perform it. A failed migration stops the upgrade, and retrying an already-migrated installation is safe.

For plain Helm or older CLIs, select the intended cluster and release namespace, verify that `deployment/controller` belongs to the Radius release, and patch the strategy before upgrading to this chart:

```sh
CONTEXT=your-cluster
NAMESPACE=radius-system
kubectl --context "$CONTEXT" -n "$NAMESPACE" get deployment controller \
  -o jsonpath='{.metadata.annotations.meta\.helm\.sh/release-name}{"\n"}{.metadata.annotations.meta\.helm\.sh/release-namespace}{"\n"}'
kubectl --context "$CONTEXT" -n "$NAMESPACE" patch deployment controller \
  --type=merge -p '{"spec":{"strategy":{"type":"Recreate","rollingUpdate":null}}}'
```

The ownership output must match your release name and namespace. This atomic patch does not change the pod template or restart the controller by itself. Then run the normal upgrade against the same cluster and namespace; `Recreate` stops the old controller before starting its replacement. Do not delete the Deployment, use force replacement, or revert to `RollingUpdate`. If a previous attempt left a failed Helm revision, apply the patch and retry the upgrade. This is a strategy migration, not a supported downgrade procedure for coordinator-managed workloads.

## Configuration Options

### Control plane profiling

Profiling is now off by default on installs and upgrades for the control plane services that can start a profiler: UCP, the applications RP, and the dynamic RP. The controller does not start a profiler listener. For temporary diagnostics, add one of these values to your Helm upgrade:

| Service         | Value                            | Port |
|-----------------|----------------------------------|------|
| UCP             | `ucp.profilerEnabled=true`       | 6060 |
| Applications RP | `rp.profilerEnabled=true`        | 6060 |
| Dynamic RP      | `dynamicrp.profilerEnabled=true` | 6062 |

This restarts the service with a listener on all pod interfaces. The listener has no authentication or authorization. Before enabling it, restrict network access to trusted operators and do not expose the port through a Service or Ingress.

After diagnosis, upgrade with the same value set to `false` and wait for the rollout to finish. If you use a values file, reset the setting there too so a later upgrade does not re-enable it.

### In-Cluster Container Image Builds

The `Radius.Compute/containerImages` resource type requires the opt-in rootless BuildKit sidecar:

```console
rad install kubernetes \
  --set dynamicrp.buildkit.enabled=true
```

Git build sources require no additional storage. To enable local filesystem build sources, create a PVC in the Radius release namespace containing the approved source directories, then configure the chart to mount it read-only:

```console
rad install kubernetes \
  --set dynamicrp.buildkit.enabled=true \
  --set dynamicrp.buildkit.localContexts.existingClaim=build-contexts
```

The chart does not create or populate the PVC. It mounts the claim only into `dynamic-rp` at `/var/radius/build-contexts`; local source paths must resolve beneath that directory.

`dynamic-rp` reads the mount as user ID `65532` and the Pod sets no `fsGroup`, so every directory and file on the claim must be readable by that user or world-readable. The Deployment runs a single replica with the default rolling update, so a `ReadWriteOnce` claim can block a rollout when the replacement Pod is scheduled to another node. Prefer a `ReadOnlyMany` or `ReadWriteMany` claim where the storage class supports it.

BuildKit defaults to one parallel OCI worker step across all image builds sharing the `dynamic-rp` Pod. This protects the sidecar's memory limit when multiple `containerImages` resources are deployed together. `dynamicrp.buildkit.maxParallelism` must be an integer between `1` and `2147483647`; BuildKit treats non-positive values as unlimited, so the chart rejects them before rendering the daemon configuration.

Increase `dynamicrp.buildkit.maxParallelism` only after profiling representative cold builds. Size `dynamicrp.buildkit.resources.requests` for the sustained working set and `dynamicrp.buildkit.resources.limits` with enough headroom for the configured parallelism. The limit bounds concurrent build steps but cannot make an individual build fit within an undersized memory limit.

Do not lower the global `workerServer.maxOperationConcurrency` to control image-build memory. That setting governs every Dynamic RP operation and does not constrain parallel steps within a single BuildKit solve.

### Async worker polling

UCP, Applications RP and Dynamic RP poll their queue for async operations. With the default API server queue, each poll is a request to the Kubernetes API server, so an idle installation polls about five times per second per component. Set `ucp.workerServer.dequeueInterval`, `rp.workerServer.dequeueInterval` or `dynamicrp.workerServer.dequeueInterval` to a duration such as `2s` to poll an empty queue less often. An empty value or a non-positive duration keeps the 200ms default.

The interval applies only after a poll finds the queue empty or fails; a worker polls again immediately after it dequeues an operation. A longer interval therefore delays the start of the first operation after an idle period by up to that interval, but does not slow down a burst of operations. The components read the setting at startup, so restart their Deployments after changing it on an existing installation.

### Controller namespace mappings

In Enforce, controller (`DeploymentTemplate`) execution is deny-by-default: add an administrator-owned `global.rbac.namespaceMappings.<namespace>` entry for every Kubernetes namespace containing `DeploymentTemplate`s, listing a positive integer `revision` plus allowed `resourceGroups` and exact `environments` (no user-facing role assignment is needed). Before switching to Enforce, run DryRun and review would-deny logs; see [moving controller namespaces to Enforce](../../docs/architecture/controller.md#moving-controller-namespaces-to-enforce).

```yaml
global:
  rbac:
    enabled: true
    namespaceMappings:
      team-a:
        revision: 1
        resourceGroups:
          - /planes/radius/local/resourceGroups/team-a
        environments:
          - /planes/radius/local/resourceGroups/team-a/providers/Radius.Core/environments/prod
```

Increment `revision` on every change; deleting an entry or lowering its revision makes the mapping stale and leaves controller authority unavailable. To withdraw a namespace's authority, raise `revision` and clear both lists explicitly (`team-a: {revision: 2, resourceGroups: [], environments: []}`, or `--set global.rbac.namespaceMappings.team-a.revision=2,global.rbac.namespaceMappings.team-a.resourceGroups=null,global.rbac.namespaceMappings.team-a.environments=null` with `rad upgrade kubernetes`; pass `--reuse-values` or your complete values file if using plain `helm upgrade`). Changing mappings rolls UCP and the controller automatically; see the [UCP controller host](../../docs/architecture/controller.md#ucp-controller-host).

### Controller GitOps sources

In Enforce, register each Flux `GitRepository` that the controller may process in `global.rbac.gitopsSources` (with `namespace`, `name`, `url`, positive integer `revision`, and allowed `destinations`). The controller compares normalized URLs: it lowercases the scheme and host and drops a default port, but compares the repository path exactly, so include any `.git`. Every destination namespace must also have a [`namespaceMappings`](#controller-namespace-mappings) entry, and neither the source nor any destination may be the release namespace or `radius-system`. Radius does not reject other system namespaces such as `kube-system` here; restrict them with your own policy.

```yaml
global:
  rbac:
    enabled: true
    gitopsSources:
      - namespace: flux-system
        name: platform
        url: https://github.com/example/platform
        revision: 1
        destinations: [team-a, team-b]
```

In Enforce, the controller rejects unregistered repositories, mismatched URLs, `spec.include`, unready artifacts, unmapped or disallowed destinations, and Bicep files referencing paths outside the artifact or using interpolated/escaped module, import, or extension paths (failing the whole revision with no partial apply). Enforce never auto-prunes removed templates: removing an entry stops future Flux writes while keeping existing `DeploymentTemplate`s and resources until an operator deletes them. Restrict push access and `GitRepository` edits to trusted administrators, and increment `revision` on every change. Off ignores the list and DryRun logs would-deny decisions; see [Flux GitOps sources](../../docs/architecture/controller.md#flux-gitops-sources).

### Resuming Enforce after Off or DryRun

Each time UCP starts in Off or DryRun, it records a new latch token in the database, replacing any earlier one, and logs it. Enforce UCP refuses execution mutations until an operator confirms the current token and the live [provider revocation check](#store-queue-and-database-isolation) passes; `GET /status` stays available. To switch to Enforce:

1. Run `rad upgrade kubernetes --set global.rbac.dryRun=false --set global.rbac.enabled=true`. The rollout replaces the non-Enforce UCP pods.
2. Confirm that no non-Enforce UCP pod is still running and wait for all already-dispatched provider and worker operations to finish; stopping UCP does not retract them.
3. Read the current token from the Enforce UCP log, which records an unconfirmed latch at startup: `kubectl -n radius-system logs deployment/ucp | grep 'Execution APIs stay closed'`.
4. Run `rad upgrade kubernetes --set ucp.executionModeFence.confirmNonEnforceStopped=<token>`. The changed value restarts UCP.

Until both gates pass, execution mutation APIs return one of two errors:

- **`503 ExecutionModeFenced`:** the confirmed token does not match the current latch, for example because a non-Enforce UCP restarted after you read it. Read the token from the newest Enforce UCP log and repeat step 4.
- **`503 AuthorizationUnavailable`:** the provider revocation check cannot confirm that provider ServiceAccounts and PostgreSQL roles lost direct store write access. Investigate provider permissions and database role revocation; a correct token does not bypass this check.

### Dynamic RP resource type ownership

In Enforce, Dynamic RP can persist only owned resource types: it always owns `Radius.AI`, `Radius.Compute`, `Radius.Data`, `Radius.Messaging`, `Radius.Security`, and `Radius.Storage`, while any user-defined resource type must be listed by exact `Namespace.Name/type` in `dynamicrp.ownedResourceTypes` (wildcards, whole namespaces, duplicates, and types in `System.*`, `Microsoft.*`, `AWS.*`, or owned by another component are rejected):

```bash
rad install kubernetes \
  --set global.rbac.enabled=true \
  --set 'dynamicrp.ownedResourceTypes={Contoso.Example/widgets}'
```

Registering a custom type with `rad resource-type create` does not add it automatically; UCP fails closed until `dynamicrp.ownedResourceTypes` includes it (changing the list rolls UCP). In Off and DryRun, Dynamic RP uses its direct store and ignores this list.

### Store, queue and database isolation

In Enforce, Applications RP and Dynamic RP hold no direct store, database, or cloud workload credentials:

- **Store and queue proxy:** Providers reach stores and queues only through UCP's internal data-access endpoint (`ucp.dataAccessEndpoint`), keeping only `queuemessages` `get`/`list`/`update`/`delete` and losing `ucp.dev` `resources` RBAC; unbound writes without a UCP execution record are denied. In Off and DryRun, providers keep direct store, queue, and database access. See [provider data access and backend isolation](../../docs/architecture/ucp.md#provider-data-access-and-backend-isolation).
- **PostgreSQL isolation (`database.enabled`):** In Enforce, each component gets its own password Secret (`database-ucp`, `database-applications-rp`, `database-dynamic-rp`), the database pod sets `applications_rp` and `dynamic_rp` to `NOLOGIN` (terminating active sessions) and grants `ucp` row access to their databases, and UCP verifies live revocation via `providerRevocation` before activating Enforce. Off and DryRun restore provider logins and the shared `database-secret` password (switch to Off before rolling back to an older chart). External PostgreSQL (`database.external.host`, password or Entra) is supported in Off and DryRun only; chart rendering fails in Enforce because Radius cannot revoke provider logins on an unmanaged server.
- **Cloud credentials and Kubernetes Secrets:** In Enforce, only `ucp` receives Azure Workload Identity or AWS IRSA mounts (`applications-rp`, `dynamic-rp`, and `bicep-de` obtain per-operation cloud tokens from UCP's credential broker), and UCP's Kubernetes Secret RBAC is narrowed to Role `ucp-secrets` in the release namespace. Applications RP and Dynamic RP retain cluster-wide Secret reads for recipes, while on Kubernetes 1.30+ `radius-control-plane-secrets` prevents them from mutating control-plane Secrets in the release namespace (deny in Enforce, warn/audit in DryRun; key rotation runs as `radius-key-rotation` in Enforce).

### Custom Container Registry

By default, Radius pulls container images from GitHub Container Registry (ghcr.io). For air-gapped environments or when using private registries, you can configure a custom container registry using the `global.imageRegistry` parameter.

### Custom Image Tag

**Default image tags are version-pinned.** Final and patch charts use the full `Chart.AppVersion` (for example, `0.61.0` or `0.61.2`), including the Deployment Engine, dashboard, Bicep, readiness and pre-upgrade images. RC charts continue to use their full RC version. Historical charts keep their original tag behavior.

**Patch updates require a chart upgrade.** Restarting pods no longer picks up a later patch through the moving `major.minor` alias. Upgrade the Radius CLI and run `rad upgrade kubernetes`, or upgrade to the desired chart version with Helm. Channel aliases remain published for existing consumers.

An upgrade adopts the new defaults when the previous installation used chart defaults. Explicit `global.imageTag`, component tags, and tagged or digest-pinned image paths remain respected. To remove a stored global channel override while preserving other user settings, use `rad upgrade kubernetes --set global.imageTag=`. Clear component-specific tag overrides the same way. An empty image value renders an invalid image reference, so restore each overridden image to its default name from `values.yaml` instead, for example `--set rp.image=applications-rp`. `--reset-values` restores every default but also discards unrelated stored settings.

You can specify a custom tag for all Radius images using the `global.imageTag` parameter. This is useful when you want to deploy a specific version across all components or use custom-built images.

Main-branch Radius images use the mutable `edge` tag. The `latest` tag points to the most recent stable release. Use `edge` when you need builds from `main`.

The Deployment Engine and dashboard follow the same convention: edge charts use `edge`, and the Radius release finalizer promotes their `latest` aliases to the newest stable release. The Deployment Engine explicitly uses `imagePullPolicy: Always` for resolved `:edge` images so pod restarts do not reuse a stale main build; release-tag and digest-pinned pull behavior is unchanged.

#### Using a Custom Registry

```console
# Using Azure Container Registry
helm upgrade --wait --install radius deploy/Chart -n radius-system \
  --set global.imageRegistry=myregistry.azurecr.io

# Using AWS Elastic Container Registry
helm upgrade --wait --install radius deploy/Chart -n radius-system \
  --set global.imageRegistry=123456789.dkr.ecr.us-west-2.amazonaws.com

# Using a private registry with custom port
helm upgrade --wait --install radius deploy/Chart -n radius-system \
  --set global.imageRegistry=private.registry.com:5000
```

#### Using a Custom Image Tag

```console
# Use a specific version for all components
helm upgrade --wait --install radius deploy/Chart -n radius-system \
  --set global.imageTag=0.48

# Combine custom registry with custom tag
helm upgrade --wait --install radius deploy/Chart -n radius-system \
  --set global.imageRegistry=myregistry.azurecr.io \
  --set global.imageTag=0.48

# Override specific component while using global tag for others
# (authorization Off only; DryRun and Enforce refuse ucp, rp, dynamicrp and controller overrides)
helm upgrade --wait --install radius deploy/Chart -n radius-system \
  --set global.imageTag=0.48 \
  --set controller.tag=0.49
```

#### With rad CLI commands

The custom registry and tag configuration is also supported in rad CLI commands:

```console
# During initial installation with custom registry
rad install kubernetes \
  --set global.imageRegistry=myregistry.azurecr.io

# During initial installation with custom tag
rad install kubernetes \
  --set global.imageTag=0.48

# Combine custom registry and tag
rad install kubernetes \
  --set global.imageRegistry=myregistry.azurecr.io \
  --set global.imageTag=0.48

# During upgrade
rad upgrade kubernetes \
  --set global.imageRegistry=myregistry.azurecr.io \
  --set global.imageTag=0.48

# During initialization
rad init \
  --set global.imageRegistry=myregistry.azurecr.io \
  --set global.imageTag=0.48
```

#### Using with Private Registries and Certificates

For private registries that require custom CA certificates:

```console
# Install with custom CA certificate
rad install kubernetes \
  --set global.imageRegistry=private.registry.com \
  --set-file global.rootCA.cert=/path/to/ca-certificate.pem

# Or using Helm directly
helm upgrade --wait --install radius deploy/Chart -n radius-system \
  --set global.imageRegistry=private.registry.com \
  --set-file global.rootCA.cert=/path/to/ca-certificate.pem
```

#### Using with Private Registries and Authentication

For private registries that require authentication:

1. Create the docker-registry secret in the `radius-system` namespace:

```bash
kubectl create secret docker-registry regcred \
  --docker-server=myregistry.azurecr.io \
  --docker-username=<username> \
  --docker-password=<password> \
  --docker-email=<email> \
  -n radius-system
```

1. Reference the secret in your Helm values:

```console
helm upgrade --wait --install radius deploy/Chart -n radius-system \
  --set global.imageRegistry=myregistry.azurecr.io \
  --set-string 'global.imagePullSecrets[0].name=regcred'

# Or using values file:
# values.yaml:
# global:
#   imageRegistry: myregistry.azurecr.io
#   imagePullSecrets:
#     - name: regcred
```

1. With rad CLI:

```console
rad install kubernetes \
  --set global.imageRegistry=myregistry.azurecr.io \
  --set 'global.imagePullSecrets[0].name=regcred'
```

#### Air-gapped Environment Setup

For completely air-gapped environments, you'll need to:

1. Mirror all Radius images to your private registry
2. Configure Radius to use your private registry
3. Create and reference image pull secrets if authentication is required

Example of mirroring images (requires access to both registries):

```bash
# List of Radius images
IMAGES=(
  "controller"
  "ucpd"
  "applications-rp"
  "dynamic-rp"
  "deployment-engine"
  "dashboard"
  "bicep"
)

SOURCE_REGISTRY="ghcr.io/radius-project"
TARGET_REGISTRY="myregistry.azurecr.io"
VERSION="0.60"

# Mirror each image
for IMAGE in "${IMAGES[@]}"; do
  docker pull ${SOURCE_REGISTRY}/${IMAGE}:${VERSION}
  docker tag ${SOURCE_REGISTRY}/${IMAGE}:${VERSION} ${TARGET_REGISTRY}/${IMAGE}:${VERSION}
  docker push ${TARGET_REGISTRY}/${IMAGE}:${VERSION}
done
```

Then install Radius using your private registry:

```console
rad install kubernetes \
  --set global.imageRegistry=myregistry.azurecr.io
```

**Note:** When using a custom registry, images are pulled directly from `<registry>/<image-name>:<tag>` format. For example, with `myregistry.azurecr.io`, the controller image will be pulled from `myregistry.azurecr.io/controller:0.60`.

### Terraform Binary Pre-downloading

By default, Radius downloads Terraform binaries at runtime when Terraform recipes are executed. You can optionally configure Radius to pre-download Terraform binaries during pod startup to improve performance.

To enable Terraform pre-downloading:

```console
helm upgrade --wait --install radius deploy/Chart -n radius-system \
  --set global.terraform.enabled=true
```

This automatically downloads the latest Terraform version. For custom sources (private repositories, proxies, etc.), specify a complete download URL:

```console
helm upgrade --wait --install radius deploy/Chart -n radius-system \
  --set global.terraform.enabled=true \
  --set global.terraform.downloadUrl="https://my-artifactory.com/terraform_1.5.7_linux_amd64.zip"
```

#### Terraform Logging Configuration

You can configure the log level for Terraform execution to control verbosity:

```console
helm upgrade --wait --install radius deploy/Chart -n radius-system \
  --set global.terraform.loglevel="DEBUG"
```

Valid log levels are: `TRACE`, `DEBUG`, `INFO`, `WARN`, `ERROR`, `OFF`. Default is `ERROR`.

### Network Policies

Radius can optionally install Kubernetes `NetworkPolicy` resources that lock down
ingress to the control-plane namespace (`radius-system`). They are **disabled by
default** and gated behind `networkPolicies.enabled`.

When enabled, three policies are applied:

- `radius-default-deny-ingress` — denies all ingress to `radius-system` pods.
- `radius-allow-internal` — re-permits east-west traffic between Radius
  components (intra-namespace), matched by the immutable
  `kubernetes.io/metadata.name` namespace label.
- `radius-allow-control-plane` — allows the Kubernetes API server to reach UCP (APIService aggregation) on port `9443`, from the CIDRs in `networkPolicies.controlPlaneCIDRs`.

Only ingress is restricted; egress is left open so UCP can reach the Kubernetes
API server and pods can resolve DNS.

> **Enforcement requires a CNI that implements NetworkPolicy** (e.g. Calico,
> Cilium, Antrea). On CNIs that do not (e.g. kindnet, flannel, the default EKS
> VPC CNI) these objects are accepted by the API server but silently **not**
> enforced.

#### Setting `controlPlaneCIDRs`

The kube-apiserver reaches UCP (APIService aggregation) over the host network, so this traffic arrives with the **node's** IP rather than a pod IP and cannot be matched by a namespace/pod selector. You must supply the source CIDR(s) via `networkPolicies.controlPlaneCIDRs` — **this is required when `networkPolicies.enabled=true`; Helm rendering fails if it is empty** — otherwise the default-deny policy would block API aggregation and break the control plane.

Use your cluster's node/control-plane subnet(s), **not** individual node IPs
(a `/32` would exclude other control-plane addresses):

- **Managed clusters (AKS/EKS/GKE):** the node pool's VPC/subnet CIDR(s).
- **kubeadm / on-prem:** the node network CIDR.
- **KinD:** the Docker network subnet, e.g.
  `docker network inspect kind -f '{{range .IPAM.Config}}{{.Subnet}} {{end}}'`.

```console
helm upgrade --wait --install radius deploy/Chart -n radius-system \
  --set networkPolicies.enabled=true \
  --set 'networkPolicies.controlPlaneCIDRs={10.0.0.0/16}'
```

```console
# With the rad CLI
rad install kubernetes \
  --set networkPolicies.enabled=true \
  --set 'networkPolicies.controlPlaneCIDRs={10.0.0.0/16}'
```

## Verify the installation

Verify that the controller is running in the radius-system namespace:

```bash
kubectl get pods -n radius-system
```

## Uninstalling the Chart

To uninstall/delete the `radius` deployment:

```console
helm delete radius
```

The command removes all the Kubernetes components associated with the chart and deletes the release.

Uninstalling the chart will not delete any data stored by Radius. To clean up any remaining data, delete the radius-system namespace.
