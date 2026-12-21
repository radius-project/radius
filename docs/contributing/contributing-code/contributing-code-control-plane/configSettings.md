# Radius control-plane configuration

## Purpose

This guide explains where Radius control-plane configuration lives and how to change it for local development or a Helm-based installation. The Go option types are the schema source of truth; the checked-in development YAML and Helm templates show complete configurations.

## Prerequisites

- Complete the [repository prerequisites](../contributing-code-prerequisites/README.md).
- For local process debugging, complete the setup in [Running and debugging the control plane locally](../contributing-code-debugging/radius-os-processes-debugging.md).
- For Kubernetes configuration changes, install Helm.

## Steps

### 1. Choose the configuration surface

Use the development YAML for a service that runs as a local process:

| Service         | Development configuration                      |
|-----------------|------------------------------------------------|
| UCP             | `cmd/ucpd/ucp-dev.yaml`                        |
| Applications RP | `cmd/applications-rp/applications-rp-dev.yaml` |
| Dynamic RP      | `cmd/dynamic-rp/dynamicrp-dev.yaml`            |
| Controller      | `cmd/controller/controller-dev.yaml`           |

For Kubernetes installations, configuration is rendered from `deploy/Chart/templates/<service>/configmaps.yaml` with values from `deploy/Chart/values.yaml`. Do not add configuration under `deploy/Chart/charts`; that directory does not exist.

### 2. Update shared service options

The development files combine shared host options with service-specific settings. Use the option types linked below instead of treating this page as a manually duplicated schema:

| YAML section                     | Source of truth                                                                                                 | Current values or shape                                                                                                                                                                                                                                                                                                               |
|----------------------------------|-----------------------------------------------------------------------------------------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `environment`                    | [`hostoptions.EnvironmentOptions`](../../../../pkg/armrpc/hostoptions/options.go)                               | `name`, `roleLocation`                                                                                                                                                                                                                                                                                                                |
| `databaseProvider`               | [`databaseprovider.Options`](../../../../pkg/components/database/databaseprovider/options.go)                   | Provider is `apiserver`, `inmemory`, or `postgresql`; `postgresql.authMode` is `password` (default) or `azure` (Microsoft Entra token)                                                                                                                                                                                                |
| `queueProvider`                  | [`queueprovider.QueueProviderOptions`](../../../../pkg/components/queue/queueprovider/options.go)               | Provider is `apiserver` or `inmemory`; includes a queue `name`                                                                                                                                                                                                                                                                        |
| `secretProvider`                 | [`secretprovider.SecretProviderOptions`](../../../../pkg/components/secret/secretprovider/options.go)           | Provider is `kubernetes` or `inmemory`                                                                                                                                                                                                                                                                                                |
| `metricsProvider`                | [`metricsservice.Options`](../../../../pkg/components/metrics/metricsservice/options.go)                        | `enabled`, `serviceName`, and nested `prometheus.path` / `prometheus.port`                                                                                                                                                                                                                                                            |
| `server`, `workerServer`, `ucp`  | [`pkg/armrpc/hostoptions`](../../../../pkg/armrpc/hostoptions/)                                                 | HTTP listener, async worker, and UCP connection settings                                                                                                                                                                                                                                                                              |
| `authorization`                  | [`authz.Options`](../../../../pkg/authz/mode.go)                                                                | `mode` is `off` (default), `dryRun`, or `enforce`; also `podSecurityLevel`, `controlPlaneNamespace`, `controlPlaneSecrets`, `certificateDirectory`, `caDirectory`, `tokenDirectory`, `trustDomain`, `namespace`, and administrator-owned [`namespaceMappings`](../../../architecture/controller.md#namespace-authority-configuration) |
| `callerAuthentication`           | [`authorization.RequestHeaderOptions`](../../../../pkg/ucp/authorization/requestheader.go)                      | UCP-only request-header CA file, allowed proxy names, and Kubernetes issuer                                                                                                                                                                                                                                                           |
| `kubernetesCallerAuthentication` | [`authorization.KubernetesRequestHeaderOptions`](../../../../pkg/ucp/authorization/kubernetes_requestheader.go) | UCP-only startup discovery of the cluster's request-header trust; enabled by the chart in every internal mode                                                                                                                                                                                                                         |
| `sha256Migration`                | [`hashmigration.Config`](../../../../pkg/upgrade/hashmigration/hashmigration.go)                                | `disabled` turns off the automatic SHA-256 migration                                                                                                                                                                                                                                                                                  |

For example, local services commonly use Kubernetes API server storage and expose Prometheus settings in this shape:

```yaml
databaseProvider:
  provider: apiserver
  apiserver:
    context: ""
    namespace: radius-testing

queueProvider:
  provider: apiserver
  name: radius
  apiserver:
    context: ""
    namespace: radius-testing

secretProvider:
  provider: kubernetes

metricsProvider:
  enabled: false
  serviceName: ucp
  prometheus:
    path: /metrics
    port: 9091
```

For local process debugging with authorization mode `off`, use a `direct` UCP connection to the local HTTP endpoint:

```yaml
ucp:
  kind: direct
  direct:
    endpoint: http://localhost:9000/apis/api.ucp.dev/v1alpha3
```

Kubernetes deployments use the chart-rendered UCP connection instead of the local endpoint. When the authorization mode is `off`, the chart renders `kind: kubernetes`. Otherwise it renders a `direct` connection to `ucp.<namespace>.svc:9444/apis/api.ucp.dev/v1alpha3` for Applications RP, Dynamic RP, and the controller.

For a non-Off `direct` connection, `authorization.tlsProvider` (chart value `global.rbac.tls.provider`) determines the required scheme. With `radius` (the default), use `https`: the caller verifies UCP's server identity against `ca.crt` in `authorization.caDirectory` (or `authorization.certificateDirectory` when unset). With `external`, use `http` only over operator-provided authenticated encryption. Both providers send the receiver's token from `authorization.tokenDirectory`.

The `authorization.mode` setting is read by UCP, Applications RP, Dynamic RP, and the controller, and each logs `authz mode=<mode>` at startup. The chart renders it from `global.rbac.enabled` and `global.rbac.dryRun`: `dryRun=true` renders `dryRun`, `enabled=true` renders `enforce`, and setting both fails rendering. In `off` mode the chart omits the section so older service binaries can still load the config.

> [!NOTE]
> In both non-Off modes, callers mount projected ServiceAccount tokens at `/var/run/radius/tokens/<receiver>/token`. Only the `radius` provider mounts server certificate Secrets at `/var/run/radius/spiffe` in UCP, Applications RP, Dynamic RP, and the deployment engine, and the public `ca.crt` from Secret `radius-ca` (selfSigned) or ConfigMap `radius-mtls-ca` (BYO) at `/var/run/radius/ca` in callers including the controller. The `external` provider uses neither mount. UCP serves internal traffic on port 9444. With either provider, its aggregated API on 9443 uses the cert-manager `ucp-cert` certificate for `ucp.<namespace>.svc`. With selfSigned issuance, cainjector copies the independent aggregation CA from `radius-apiserver-ca` into the APIService `caBundle`; both BYO modes use the dedicated public signing CA in `radius-apiserver-trust` instead.
>
> With `radius`, internal listeners accept TLS and plain HTTP in `dryRun` and require TLS in `enforce`. Callers verify the receiver's SPIFFE ID in exactly one URI SAN before sending a token; certificates with additional DNS, IP, or email SANs are rejected. With `external`, internal listeners use HTTP in both modes. Both providers log authentication failures in `dryRun`, including unavailable keys, and serve those requests without a caller identity. In `enforce`, a missing, invalid, or wrong-audience token returns HTTP 401 `InvalidAuthenticationInfo`; unavailable keys return HTTP 503 `AuthorizationUnavailable`. The keys are unavailable when none have loaded yet, when 15 minutes have passed since the last successful fetch, or when the last successful fetch returned no usable key; a failed refresh alone keeps the cached keys in use until that limit. The resource providers accept only UCP's identity and return HTTP 403 `AuthorizationFailed` for any other component in `enforce`.

Deployment engine authentication follows the global mode automatically in `dryRun` and `enforce`: the engine calls UCP on port 9444 with a token for `ucp`, and UCP calls the engine on port 6443 with a token for `bicep-de` (`https` with `radius`, `http` with `external`). In `off`, the engine calls UCP's aggregation Service on port 443 (target port 9443) without an internal token. See the [deployment engine authentication contract](../../../../deploy/Chart/README.md#deployment-engine-token-authentication-integration-prerequisite) for image prerequisites, stored-value cleanup (`de.internalAuth.enabled=null`), and independent execution-readiness gates.

Certificate flags on `rad install kubernetes` and `rad upgrade kubernetes` do not select a different TLS provider. The CLI checks the CA against the selected receiver URI profiles only for `radius`; both providers require the UCP aggregation DNS profile. For key custody, issuer readiness and the operator approval requirements, see the [chart certificate settings](../../../../deploy/Chart/README.md#internal-service-certificate-modes).

On a fresh installation, `rad install kubernetes --tls-provider external --set global.rbac.dryRun=true` selects operator-managed encryption without changing token authentication or aggregation certificates. The operator must protect every connection, including storage and queues; see the [external-mode operator contract](#external-mode-operator-contract). An explicit `--tls-provider` on an existing installation requires `--reinstall` or the provider-transition flag below; it is not silently ignored. Reinstall and upgrade preserve an omitted selector and compare the deployed chart and saved overrides with the target. `--reset-values` cannot discard a provider setting that the deployed chart honored unless `--tls-provider` or `--set global.rbac.tls.provider` restates that same provider. Both rollback forms also reject a provider change before staging trust or acquiring a Lease, even if the target disables authorization. The old `--mtls-provider` and `global.rbac.mtls.provider` selectors are not aliases.

`rad upgrade kubernetes --tls-provider <provider> --confirm-tls-provider-outage` changes an installation's TLS provider with an outage until the new provider is verified. The installation must already run DryRun or Enforce, the same upgrade cannot change the authorization mode, and `external` to `radius` supports only `selfSigned` certificates, not `caSecret` or `issuerRef`. `--recover-tls-provider-transition` abandons an interrupted transition before apply; see [Changing the authorization mode](../../../../deploy/Chart/README.md#changing-the-authorization-mode-or-upgrading-from-an-mtls-build). In non-Off modes every Go component reports its loaded trust to UCP (`--ca-rotation-phase` gates CA rotation barriers on those reports, while internal-CA rotation stays blocked until the deployment engine also reports loaded trust); see [loaded-trust reports and observation](../../../architecture/ucp.md#loaded-trust-reports-and-observation).

`GET /healthz/internal-identity` on the existing internal UCP and RP listeners requires a valid receiver token even in DryRun. The schema1 receipt binds a canonical UUID challenge to the Pod, process, provider, mode and full verified ServiceAccount subject. RP receipts require a fresh exchange with UCP through the configured direct client; Kubernetes API server connections return HTTP 503 rather than forwarding credentials. The trust-only controller has no receipt listener. These receipts do not prove CA adoption or authorize a provider change.

Before sending a request, component clients close connections whose verified server certificate chain has expired or no longer chains to the loaded trust generation. This can interrupt active HTTP/2 response streams; it is not a timer that closes connections at the exact expiry instant. Invalid projected material fails closed, and repairing it does not restore invalidated pooled connections. Each TLS handshake uses one coherent snapshot. Serving requests also check their original handshake certificate chain against current trust and validity, rather than substituting a renewed certificate. Clients re-read a token file when it changes, and at least once a minute.

When the mode is not `off`, the chart also renders `podSecurityLevel` (from `global.rbac.podSecurityLevel`, `baseline` by default or `restricted`) and `controlPlaneNamespace` (the release namespace, which is never labeled). `dryRun` adds the `pod-security.kubernetes.io/warn` and `audit` labels; `enforce` also adds `enforce`. Labels that an operator already set on a namespace are never overwritten. If Radius cannot read or patch an existing namespace to add the labels, for example because the target identity has no namespace `patch` permission, `dryRun` logs a would-deny with code `AuthorizationUnavailable` and rule `pod-security-labels` and continues without them; `enforce` fails the request, because the `enforce` label is the control.

Labeling is additive: changing the mode or level does not rewrite or remove existing labels, including labels Radius previously added. The new setting applies to newly created namespaces and missing label keys when an environment or application is updated. To change the policy on an already labeled namespace, review and update its Pod Security labels explicitly; switching Radius to `off` does not disable existing namespace enforcement.

When the mode is not `off` and the cluster serves the `admissionregistration.k8s.io/v1` ValidatingAdmissionPolicy API (Kubernetes 1.30+), the chart renders the `radius-control-plane-isolation` policy. Older clusters can install without this policy; component authentication does not require that API. The policy checks Pods, ReplicationControllers, Deployments, StatefulSets, ReplicaSets, DaemonSets, Jobs and CronJobs that the broker-issued per-environment `radius-template-` service accounts, the identities in `global.rbac.admission.applicationIdentities`, and the `applications-rp` and `dynamic-rp` service accounts, which render Applications.Core containers and run recipes for user-defined types, create or update, whatever their labels. It flags workloads in the control-plane namespace that use a control-plane service account (`control-plane-service-account`), reference a control-plane Secret (`control-plane-secret`), or run there at all (`control-plane-namespace`), and workloads in `kube-system`, `kube-public` or `kube-node-lease` (`system-namespace`) unless that namespace is the control-plane namespace. `dryRun` binds it with `Warn` and `Audit`; `enforce` with `Deny`, and the message starts with `AdmissionPolicyDenied: <rule>`. The service account and Secret names come from the `radius.authz.controlPlaneServiceAccounts` and `radius.authz.controlPlaneSecrets` chart helpers.

When the mode is `enforce`, the UCP credential broker issues short-lived TokenRequest tokens for the identities below. None of them mounts a token. The chart creates `radius-recipe` in the release namespace and the template namespace (`global.rbac.identities.templateNamespace`, `radius-deployers` by default); UCP creates each environment's template service account there on first use and, after the environment is deleted, removes it and its bindings in a periodic sweep.

| Identity                 | Deploys          | Grant                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
|--------------------------|------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `radius-template-<hash>` | Templates        | ClusterRole `radius-template`, one service account per environment (the hash is the first 20 hex characters of the SHA-256 of the lowercased environment ID). UCP binds it with RoleBinding `radius-template` only in the environment and application namespaces Radius created for that environment; an administrator binds any other namespace, including a pre-existing environment namespace such as `default`. It lists namespaced resources, `get` on its bound namespace objects, and namespaced Roles and RoleBindings without `escalate` or `bind`, so it can grant only permissions it holds, plus the custom resources the resource providers render (Contour `httpproxies`, CSI `secretproviderclasses`, Dapr `components`, and `get`, `create`, `patch` and `delete` on Gateway API routes). Add rules for custom resources with `global.rbac.identities.templateAdditionalRules` |
| `radius-recipe`          | Approved recipes | `global.rbac.identities.recipeClusterRole`, `cluster-admin` by default, bound cluster-wide. A narrower role must still grant `get` on `namespaces`, plus the resources recipes create                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |

[Control-plane Kubernetes identities](../../../architecture/ucp.md#control-plane-kubernetes-identities) describes how UCP issues these tokens, its grants and the remaining limits.

Applications RP applies the same rules itself. It checks an `Applications.Core` or `Radius.Core` environment, or an application `kubernetesNamespace` extension, whose namespace is `controlPlaneNamespace` (rule `control-plane-namespace`) or a Kubernetes system namespace, `kube-system`, `kube-public` or `kube-node-lease` (rule `system-namespace`, applied even when the deployment target is a different cluster), before it creates or labels the namespace. In `enforce`, this namespace check rejects the request immediately with HTTP 403 and `AdmissionPolicyDenied` naming the rule.

Before it applies the output resources of a deployment, Applications RP checks any Kubernetes object in `controlPlaneNamespace`, including a rendered Namespace object with that name: rule `control-plane-secret` when the object is, or its pod spec references, one of `controlPlaneSecrets` (volumes, projected volumes, `envFrom`, `secretKeyRef`, `imagePullSecrets`), otherwise `control-plane-namespace`. It applies the same rules to Secrets that an object in another namespace references in `controlPlaneNamespace`: a Contour HTTPProxy that a gateway renders can name a TLS, client-validation, or upstream-validation Secret as `<namespace>/<name>`. Any object in `kube-system`, `kube-public` or `kube-node-lease`, including a rendered Namespace object with one of those names, or any Secret reference into one of them, violates `system-namespace` on every target cluster. When outputs violate several rules, the denial names the most specific one: `control-plane-secret`, then `control-plane-namespace`, then `system-namespace`. The chart renders `controlPlaneSecrets` from the `radius.authz.controlPlaneSecrets` helper. In `enforce`, this deployment output check fails the asynchronous operation before any outputs are applied; it does not return the denial in the original request's response. Follow the `Azure-AsyncOperation` URL until the operation reaches `Failed` with an `AdmissionPolicyDenied` error naming the rule. For both checks, `dryRun` logs a would-deny and allows the request.

In `enforce`, the controller's Flux preflight applies the `control-plane-namespace` and `system-namespace` rules to every destination namespace in a GitOps revision and rejects the whole revision, recording a warning event that names the namespace; the denial logged by the controller names the rule.

Applications RP also checks the Kubernetes Secret used by a legacy `Applications.Core/secretStores` resource:

- **Checked operations:** PUT and PATCH before namespace or Secret writes; `listSecrets` and DELETE before Secret reads or deletion.
- **Rules:** in `controlPlaneNamespace`, one of `controlPlaneSecrets` violates `control-plane-secret`; any other Secret violates `control-plane-namespace`. Any Secret in `kube-system`, `kube-public` or `kube-node-lease` violates `system-namespace`. Other namespaces are allowed.
- **Modes:** unset or `off` (the default) skips the check. `dryRun` logs a would-deny. `enforce` returns HTTP 403 `AdmissionPolicyDenied`, including for existing stores.
- **Secret values:** they never appear in admission errors, logs, or denials. Allowed `listSecrets` responses still return them.
- **Delete:** `enforce` blocks deletion of stores referencing control-plane Secrets, even if the Secret is missing. For allowed requests in every mode, Radius deletes the backing Secret only when this store recorded its UID at creation and the live UID still matches. A UID precondition protects against replacement during deletion.
- **Existing/adopted Secrets:** without verified ownership, DELETE removes only the Radius record and retains the Secret, including Secrets with a `radapp.io/resource-type` label. Updates do not claim ownership of an existing Secret. Secrets referenced by older records are retained because those records lack ownership evidence; review retained Secrets before removing them directly. A second store referencing a Secret does not become its owner or prevent its creating store from cleaning it up.
- **Targets:** `RADIUS_TARGET_KUBECONFIG` never exempts secret stores because they use the control-plane cluster.

The `control-plane-namespace` and `control-plane-secret` rules protect the cluster hosting the control plane, not an unrelated same-named namespace on a deployment target. The `system-namespace` rule has no such exemption: it applies on every target cluster. With `RADIUS_TARGET_KUBECONFIG` configured, Radius compares the live `kube-system` namespace UIDs before exempting a protected-name target namespace. Different kubeconfig files or API-server addresses alone do not establish separation. The control-plane and target credentials must allow reading that namespace for these protected-name checks; a failed identity read fails the request explicitly in `enforce`. In `dryRun` it logs a would-deny with code `AuthorizationUnavailable` and treats the target as the control-plane cluster, so the request proceeds as it would in `off` mode. Ordinary application namespaces, Kubernetes system namespaces and `off` mode need no identity lookup. A verified distinct target receives normal Pod Security labels even when its namespace has the control-plane namespace's name. Legacy `Applications.Core` environment namespace creation still uses the control-plane cluster and remains protected, regardless of target configuration.

The Applications RP rollout checksum covers its authorization mode and, when active, its effective Pod Security level, control-plane namespace, and protected Secret names, so changing these settings restarts the provider with the updated policy. Settings omitted from the runtime configuration in `off` mode do not affect its checksum.

UCP reads `aws.fingerprintKeyFile`, the file that holds the HMAC key for fingerprints of write-only AWS property values. It defaults to `/var/secrets/aws-fingerprint/key`, where the chart mounts the `radius-aws-fingerprint-key` Secret, so the chart does not render it. Set it when running UCP as a local process with a key file of at least 32 random bytes. When the file is missing or invalid, UCP still starts and logs an error naming the Secret.

UCP reads `executionSlotKeyFile`, the file that holds the HMAC key for the evidence of runtime slots that read secret outputs, such as `listSecrets`. It defaults to `/var/secrets/execution-slot/key`, where the chart mounts the `radius-execution-slot-key` Secret, so the chart does not render it. Set it when running UCP as a local process with a key file of at least 32 random bytes. When the file is missing or invalid, UCP still starts and logs an error naming the Secret, and every runtime slot that reads a secret output is denied.

UCP, Applications RP, and Dynamic RP read `sha256Migration.disabled`. Each runs a background migration of values that older versions of Radius derived with SHA-1, and records its progress in the `radius-sha256-migration` ConfigMap in `radius-system`; see the [SHA-256 migration design note](../../../../eng/design-notes/security/2026-06-sha1-to-sha256-migration.md#automatic-migration). The chart does not render the setting, so the migration runs. The in-process test hosts set `disabled: true` so that tests do not record status in the cluster that the local kubeconfig selects. Do not disable it in an installation: a later release requires the migration to have completed.

UCP's `routing.componentOwners` lists which component owns each resource type for internal component authorization. Each entry names a canonical `<service>.<namespace>.svc` `component` and the `namespaces` or exact `resourceTypes` it owns. Names match without regard to ASCII case, and an exact type takes precedence over its namespace. Other duplicates, `System.*` namespaces, UCP as an owner and owners that are not verified Radius components fail validation. A type no entry covers is unowned. UCP validates the table at startup when `authorization.mode` is not `off`; an invalid table does not stop startup, but execution requests that need routing fail closed. UCP's data-access service, execution runtime and controller host build their type catalog from this table, so a listed custom type can be approved, issued and persisted, and an unlisted one fails closed. With an invalid table the runtime and controller host keep the release catalog. When the authorization mode is not `off`, the chart renders `applications-rp` as the owner of its five namespaces and `bicep-de` as the owner of `Microsoft.Resources`, and `dynamic-rp` as the owner of `Radius.AI`, `Radius.Compute`, `Radius.Data`, `Radius.Messaging`, `Radius.Security` and `Radius.Storage` plus the exact types in the Helm value `dynamicrp.ownedResourceTypes`. Changing the table requires a restart; the chart rolls UCP when `dynamicrp.ownedResourceTypes` changes.

#### Configure verified Kubernetes caller identity

UCP rejects requests carrying any `X-Remote-*` headers with HTTP 401 `InvalidAuthenticationInfo` unless aggregation-proxy trust is configured and the TLS peer is a verified Kubernetes front proxy. This authentication boundary applies regardless of internal `authorization.mode` or workload authorization mode; `off`, `Disabled`, and `DryRun` do not permit spoofed identities. Headerless aggregation requests retain compatibility but have **no authenticated user identity**. Protected user endpoints must require `authorization.IdentityFromContext`; they must never fall back to a claimed user or treat an unidentified request as authenticated. The internal component listener on port 9444 rejects all forwarded identity headers and announced identity trailers, including requests with a valid component token. Internal TLS does not request client certificates. Verified tokens establish a separate `authz.Identity`, never a Kubernetes user identity.

The Helm chart configures `kubernetesCallerAuthentication` in every authorization mode, including the default install. At startup, UCP uses its in-cluster ServiceAccount to read `kube-system/extension-apiserver-authentication` once. The chart grants `get` on that named ConfigMap, not general ConfigMap access. UCP uses `requestheader-client-ca-file` and `requestheader-allowed-names`, never the general `client-ca-file`. Missing, unreadable or malformed trust fails startup without a fallback. Only the canonical username/group/extra header configuration (`X-Remote-User`, `X-Remote-Group`, `X-Remote-Extra-`, case-insensitive) is supported; another header configuration fails startup explicitly.

Set the Helm value `ucp.kubernetesIssuer` to a stable `kubernetes:<trust-domain>` issuer; its default is `kubernetes:local`. Choose distinct trust domains when policies distinguish clusters. The issuer is an identity label, not a CA trust source. Changing this value rolls UCP. The rendered configuration is:

```yaml
kubernetesCallerAuthentication:
  kubernetesIssuer: kubernetes:local
```

For a local process or explicitly managed trust, configure UCP with a TLS server certificate directory and the cluster's dedicated request-header trust instead. `callerAuthentication` and `kubernetesCallerAuthentication` are mutually exclusive:

```yaml
server:
  tlsCertificateDirectory: /etc/radius/tls
callerAuthentication:
  caFile: /etc/radius/requestheader-ca.crt
  allowedNames:
    - front-proxy-client
  kubernetesIssuer: kubernetes:<cluster-id>
```

For file-based configuration in a Pod, copy the `requestheader-client-ca-file` PEM bundle from the `kube-system/extension-apiserver-authentication` ConfigMap into a ConfigMap in UCP's Helm release namespace, then mount that copy at `caFile`. ConfigMap volumes can only reference ConfigMaps in the Pod's own namespace; UCP cannot directly mount the source in `kube-system`. For a local UCP process, export the bundle to a local file instead and set `caFile` to that file's path. Copy the source ConfigMap's JSON `requestheader-allowed-names` array into `allowedNames`. Do **not** substitute the general Kubernetes client CA: its clients must not be able to assert other users. Names are exact, case-sensitive certificate common names. An empty allowed-name list follows Kubernetes semantics: any client certificate name signed by the dedicated request-header CA is accepted. Copy the cluster configuration deliberately rather than guessing a proxy name. Use a stable, cluster-specific issuer, normally `kubernetes:` followed by the UID of the `kube-system` namespace; a bare `kubernetes` issuer is rejected. Default Helm installs use in-cluster discovery and need no manual CA copy.

UCP requests a TLS client certificate and independently validates its chain, validity period, client-authentication usage, and allowed name before consuming `X-Remote-User` and each `X-Remote-Group` value. The leaf certificate must explicitly include the `clientAuth` extended key usage (EKU); an absent EKU or `anyExtendedKeyUsage` alone is rejected. This is stricter than Kubernetes' own certificate check; kubeadm and standard front-proxy client certificates already include `clientAuth`. Service-account user names become workload principals; other names become user principals. Anonymous and `system:unauthenticated` identities are rejected. Verified identities use the configured issuer; consumed `X-Remote-*` headers do not reach downstream handlers. Component certificates and forwarded certificate headers do not establish Kubernetes user identity.

Identity assertions in request trailers are never accepted. An announced `X-Remote-*` trailer is rejected with HTTP 401 `InvalidAuthenticationInfo` before body consumption or proxying, including HTTP/1.1 chunked and HTTP/2 requests from verified peers in every mode. Trailer names are checked case-insensitively; they are never used to authenticate a caller. Unrelated trailers remain supported.

Both trust loaders require at least one valid X.509 `CERTIFICATE` PEM block, no PEM headers, and only whitespace outside the blocks. Each closing `-----END CERTIFICATE-----` delimiter must end its line, so adjacent blocks on one line are rejected. Each `-----BEGIN CERTIFICATE-----` line must start at the beginning of its line; an indented block is rejected because Go's certificate pool would ignore it. Multiple valid certificates are supported for rotation. A malformed block, a different block type, or other data rejects the entire bundle even if another certificate is valid.

Aggregation-proxy trust is a startup snapshot. **Restart every UCP replica after rotating the proxy CA bundle or changing allowed names or issuer.** A ConfigMap or projected file update alone does not replace the active proxy trust snapshot. Invalid trust configuration or configured authentication without server TLS fails startup. The aggregation listener requests, but does not require, a client certificate: in `off` mode, headerless deployment-engine access on port 9443 remains available, while in `dryRun` and `enforce` the engine uses the internal listener on port 9444 with receiver tokens. Serving-certificate reloads preserve the aggregation proxy's client-certificate policy. Verified Kubernetes user identity feeds the separate user-authorization runtime and inspection operations; component tokens never establish that identity.

### 3. Enable component DryRun or Enforce

These settings control **internal component authorization** across the Radius control plane and Deployment Engine (DE), separate from user-facing role policies (`Disabled`, `DryRun`, `Enforce`). Set at most one global Helm flag (setting both fails chart rendering); the rendered [`authz.Mode`](../../../../pkg/authz/mode.go) value is case-sensitive:

- **Off (default):** `global.rbac.enabled=false` and `global.rbac.dryRun=false` (`authorization.mode` omitted, defaulting to `off`).
- **DryRun:** `global.rbac.enabled=false` and `global.rbac.dryRun=true` (`authorization.mode: dryRun`). Enables component authentication and UCP execution-approval previews, logging would-deny decisions without blocking requests while components retain standing stores and credentials.
- **Enforce:** `global.rbac.enabled=true` and `global.rbac.dryRun=false` (`authorization.mode: enforce`). Rejects unauthenticated or unauthorized component calls, binds every write and deployment to a UCP execution record, deploys templates with per-environment Kubernetes identities, and isolates provider stores, queues, databases, and cloud credentials.

#### Prerequisites and component coverage

Enabling DryRun or Enforce configures all five control-plane components automatically: **UCP, Applications RP, Dynamic RP, the controller, and the Deployment Engine (`bicep-de`)**.

- **cert-manager v1.20.0+:** Required in both DryRun and Enforce (CRDs, controller, and webhook). `rad install kubernetes` and `rad upgrade kubernetes` install and verify cert-manager automatically; plain Helm requires installing cert-manager first.
- **Protocol v1 chart and image rules:** Charts supporting DryRun and Enforce carry `radius.io/internal-auth-protocol: "1"` in `Chart.yaml`. In active modes, the chart and `rad` refuse per-component image or tag overrides on `ucp`, `rp`, `dynamicrp`, and `controller`; use `global.imageRegistry` and `global.imageTag` when installing a custom build (see [generating and installing a custom build](./generating-and-installing-custom-build.md)). Custom `de.image` or `de.tag` overrides remain allowed with an unverified-pairing warning and must support both the [DE v0.63.0 token protocol](https://github.com/azure-octo/deployment-engine/tree/v0.63.0/src/DeploymentEngine/Authentication) and UCP's credential-broker/execution contract.
- **Deprecated `de.internalAuth.enabled`:** No longer needed because DE follows the global mode automatically. If an earlier installation stored `de.internalAuth.enabled=false` (or `true` before switching to Off), remove it with `rad upgrade kubernetes --set de.internalAuth.enabled=null`.

#### Install and switch modes

For a **fresh DryRun installation** (default `radius` TLS provider and `selfSigned` certificates):

```bash
rad install kubernetes --set global.rbac.dryRun=true
```

For a **fresh Enforce installation**:

```bash
rad install kubernetes --set global.rbac.enabled=true
```

To **move from DryRun to Enforce** on an existing installation:

1. Exercise your environments, deployments, and GitOps templates in DryRun and resolve any `authzWouldDeny` or `Execution approval preview` findings (see [Verify configuration and read DryRun or denial logs](#verify-configuration-and-read-dryrun-or-denial-logs)).
2. Upgrade to Enforce, explicitly clearing `global.rbac.dryRun` because `rad upgrade kubernetes` merges saved values. The rollout replaces the DryRun UCP pods; until you confirm the latch, Enforce UCP refuses execution APIs:

   ```bash
   rad upgrade kubernetes --set global.rbac.dryRun=false --set global.rbac.enabled=true
   ```

3. Confirm that no DryRun UCP pod is still running and that already-dispatched provider and worker operations have finished; stopping UCP does not retract them.
4. Read the current latch token. Every non-Enforce UCP startup replaces the token, and Enforce UCP logs the current unconfirmed token at startup:

   ```bash
   kubectl -n radius-system logs deployment/ucp | grep 'Execution APIs stay closed'
   ```

5. Confirm the token. The changed value restarts UCP:

   ```bash
   rad upgrade kubernetes --set "ucp.executionModeFence.confirmNonEnforceStopped=$LATCH_TOKEN"
   ```

Execution mutation APIs stay closed until both gates pass, and each gate has its own error:

- **`503 ExecutionModeFenced`:** the confirmed token does not match the current latch, for example because a non-Enforce UCP restarted after you read it. Read the token again from the newest Enforce UCP log and repeat step 5.
- **`503 AuthorizationUnavailable`:** the live [provider revocation check](../../../../deploy/Chart/README.md#store-queue-and-database-isolation) cannot confirm that provider ServiceAccounts and PostgreSQL roles can no longer write stores directly. Investigate provider permissions and database role revocation; a correct token does not bypass this check.

To **switch between Off and DryRun/Enforce**:

- **DryRun or Enforce to Off:** Run `rad upgrade kubernetes --set global.rbac.enabled=false --set global.rbac.dryRun=false`. An installation that started with `selfSigned` authorization retains the CAs it created (`radius-apiserver-ca`, plus `radius-ca` with the `radius` TLS provider), public trust Secrets, `radius-certificate-bootstrap` journal, and `cert-manager` so you can re-enable DryRun or Enforce later in place (`rad uninstall kubernetes` or `--purge` removes retained material).
- **Off to DryRun or Enforce:** Supported in place with `rad upgrade kubernetes` or `rad install kubernetes --reinstall` **only** when an earlier `selfSigned` enabled installation left its intact bootstrap journal and CAs in place. If the installation was always Off, used BYO certificates, or has altered retained material, run `rad uninstall kubernetes --purge` (deletes Radius data) and perform a fresh `rad install kubernetes` with DryRun or Enforce. Never use plain Helm or `rad rollback` to bypass this check.

#### What changes in DryRun and Enforce

DryRun leaves component credentials and user workflows non-blocking so you can audit logs first; Enforce activates the runtime and setup requirements below:

- **Namespace `RoleBinding` setup for environments and applications (Enforce):** Instead of deploying with cluster-wide component credentials, Radius deploys template resources as per-environment ServiceAccount `radius-template-<hash>` in `radius-deployers` (`global.rbac.identities.templateNamespace`), where `<hash>` is the first 20 hex characters of the SHA-256 of the lowercased environment ID (`printf '%s' '/planes/radius/local/resourcegroups/default/providers/radius.core/environments/dev' | shasum -a 256 | cut -c1-20`). Radius creates `RoleBinding/radius-template` to `ClusterRole/radius-template` automatically **only** in namespaces Radius itself created for that environment:
  - **`rad init` and `rad init --full` (in-cluster):** Automatically creates `RoleBinding/radius-template-<hash>` in the chosen existing namespace (`default` for plain `rad init`) using your Kubernetes user credentials. If the namespace does not exist, `rad init` fails and asks you to create it. If you cannot create RoleBindings there, `rad init` fails and prints the binding an administrator must create. An existing RoleBinding that already binds `ClusterRole/radius-template` to the ServiceAccount is reused. With a remote [target cluster](../../../../deploy/Chart/README.md#target-cluster-prerequisites-under-component-authorization), create the binding on the target cluster first.
  - **`rad env create` or Bicep `Radius.Core/environments`:** Never creates the Kubernetes Namespace or RoleBinding. An administrator must create the Namespace and bind `ClusterRole/radius-template` to `radius-template-<hash>` before creating the environment, or Radius rejects it with HTTP 400. See [Namespaces Radius did not create](../../../../deploy/Chart/README.md#namespaces-radius-did-not-create) for the exact RoleBinding manifest.
  - **Legacy `Applications.Core/environments` and `<env-ns>-<app>` namespaces:** Radius creates and binds missing namespaces automatically, except pre-existing namespaces (such as `default`), namespaces created without Radius ownership, deleted-and-recreated namespaces (new UID), or an `extension kubernetes` resource deployed in parallel in the same template that creates a new `Applications.Core` environment — pre-bind those namespaces or deployments fail with `Forbidden`.
  - **Kubernetes-only Bicep templates (`extension kubernetes`):** Enforce approves `extension kubernetes` resources only in a bound environment's or application's namespace, so a template of only Kubernetes resources must declare or reference a Radius environment (or an application referencing one). Add extra CRD permissions beyond `ClusterRole/radius-template` via `global.rbac.identities.templateAdditionalRules`.
- **Pod Security and control-plane namespace isolation (DryRun and Enforce):** Radius applies Pod Security labels (`global.rbac.podSecurityLevel`, `baseline` by default or `restricted`) to namespaces it creates or updates (`warn` and `audit` in DryRun; `enforce` as well in Enforce; labels are additive and remain if you later switch Radius to Off). Environments, applications, Secret references, and `secretStores` targeting the control-plane namespace (`radius-system`) are blocked with `AdmissionPolicyDenied` in Enforce (logged as would-deny in DryRun). On Kubernetes 1.30+, `ValidatingAdmissionPolicy` (`radius-control-plane-isolation` and `radius-control-plane-secrets`) also blocks Radius deployment identities from creating workloads in the control-plane namespace and in `kube-system`, `kube-public`, and `kube-node-lease`; Radius never applies Pod Security labels to those three namespaces. Other `kube-` namespaces are not protected by Radius; restrict them with your own policy. In Enforce, UCP's own Secret RBAC is restricted to `Role/ucp-secrets` in `radius-system`.
- **GitOps `DeploymentTemplate` and Flux configuration (DryRun and Enforce):** Controller execution is deny-by-default in Enforce. Configure [`global.rbac.namespaceMappings.<namespace>`](../../../../deploy/Chart/README.md#controller-namespace-mappings) (`revision`, `resourceGroups`, `environments`) for every namespace running `DeploymentTemplate`s, and [`global.rbac.gitopsSources`](../../../../deploy/Chart/README.md#controller-gitops-sources) (`namespace`, `name`, `url`, `revision`, `destinations`; the controller compares normalized URLs, lowercasing the scheme and host and dropping a default port, but compares the repository path exactly, so include any `.git`) for every Flux `GitRepository` (`spec.include` is rejected, and removing a template from Flux config retains existing resources until deleted manually). In Enforce, `DeploymentTemplate` `spec.parameterReferences` (Secret-backed inputs) are refused, and deleting a `DeploymentTemplate` deletes recorded Radius-plane outputs through UCP (unrecorded pre-Enforce outputs are retained with `OutputsRetained`).
- **Custom resource types (Enforce):** Dynamic RP owns `Radius.AI`, `Radius.Compute`, `Radius.Data`, `Radius.Messaging`, `Radius.Security`, and `Radius.Storage` automatically. List any custom resource type (`rad resource-type create`) in [`dynamicrp.ownedResourceTypes`](../../../../deploy/Chart/README.md#dynamic-rp-resource-type-ownership) (for example `--set 'dynamicrp.ownedResourceTypes={Contoso.Example/widgets}'`) so UCP permits approving and persisting it.
- **Cloud credentials, recipes, and external databases (Enforce):** Only `ucp` receives cloud workload identity mounts (Azure Workload Identity or AWS IRSA); `applications-rp`, `dynamic-rp`, and `bicep-de` obtain per-operation tokens from UCP's credential broker (`aws`, `azure`, and `kubernetes` issuers). Consequently, in Enforce: Bicep recipe registries must use `basicAuthentication` rather than `azureWorkloadIdentity` or `awsIRSA`; Terraform `azurerm` providers/backends fail closed because the broker issues ARM tokens only; AWS IAM-user access keys use STS `GetFederationToken` (use IRSA on UCP if recipes call `iam:*` or `sts:AssumeRole`); and external PostgreSQL (`database.external.host`) is rejected at render time because Radius cannot revoke provider logins on an unmanaged server.

#### External-mode operator contract

Select external mode on a fresh install with `--tls-provider external` (Helm `global.rbac.tls.provider=external`, runtime `authorization.tlsProvider: external`) together with an active authorization mode, for example `rad install kubernetes --tls-provider external --set global.rbac.dryRun=true` or `--set global.rbac.enabled=true`. Switch an existing installation with `rad upgrade kubernetes --tls-provider external --confirm-tls-provider-outage`; the installation must already run DryRun or Enforce, and the same upgrade cannot change the authorization mode. External mode shifts internal transport encryption to the operator while keeping the same authorization modes, receiver-scoped ServiceAccount tokens, and UCP aggregation HTTPS requirement.

**Operator responsibility:** Provide authenticated encryption, peer authentication, and network access policies for every connection carrying Radius requests, tokens, state, or queued work. Radius and DE speak plain HTTP on external-mode internal listeners; they do not install a service mesh or verify that encryption and bypass blocks are active. Without those operator controls, external mode exposes bearer tokens and request payloads on the cluster network.

##### Connections to protect

Protect the actual Pod and Service destinations below (application-facing ports shown; a mesh may use different wire ports):

| Connection                                             | External-mode endpoint                                                                  | Required protection                                                                                                            |
|--------------------------------------------------------|-----------------------------------------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------|
| Applications RP, Dynamic RP, controller, and DE to UCP | `http://ucp.<namespace>.svc:9444`                                                       | Authenticated encryption to UCP; audience `ucp`                                                                                |
| UCP to Applications RP                                 | `http://applications-rp.<namespace>.svc:5443` (also protect exposed port `5444`)        | Authenticated encryption to the provider; audience `applications-rp`                                                           |
| UCP to Dynamic RP                                      | `http://dynamic-rp.<namespace>.svc:8082`                                                | Authenticated encryption to the provider; audience `dynamic-rp`                                                                |
| UCP to DE                                              | `http://bicep-de.<namespace>.svc:6443`                                                  | Authenticated encryption to DE; audience `bicep-de`                                                                            |
| Kubernetes API server to UCP aggregation               | Service `443`, Pod `9443`, HTTPS                                                        | Retain UCP's independent serving certificate and verified aggregation-proxy identity                                           |
| Components to Kubernetes APIs, storage, and queues     | Configured control-plane and target API servers; configured database and queue backends | Verified server TLS or equivalent authenticated encryption on each hop, with backend-specific authentication and authorization |

Also protect outbound connections to cloud APIs, recipe registries, and remote targets, and restrict diagnostic, probe, and metrics ports (DE has no anonymous `/metrics` exception in active modes).

##### Prevent plaintext bypass

Configure your mesh, tunnel, or network layer to **require** (not merely prefer) authenticated encryption and expected peer workload identity:

- Block direct unprotected traffic to Pod IPs, ClusterIPs, alternate Services/ports, host networking, ingress, and load balancers, and authenticate outbound destinations before sending tokens. Allow plaintext application-to-sidecar hops only inside the isolated pod boundary.
- Fail closed during startup, rollout, sidecar restart, missing sidecar injection, or mesh certificate expiry so traffic is dropped rather than sent as plain HTTP. Restrict RBAC for editing mesh policies, Services, workloads, ServiceAccount token issuance, `pods/portforward`, `pods/exec`, and node access.
- Do not rely on `networkPolicies.enabled` alone: external-mode listeners accept HTTP, tokens are replayable bearer credentials rather than channel-bound proofs, and built-in NetworkPolicies allow same-namespace ingress without encrypting traffic.

##### Token audience and caller identity

The chart projects a separate token per receiver at `/var/run/radius/tokens/<receiver>/token` whose sole audience is the bare receiver name (`ucp`, `applications-rp`, `dynamic-rp`, or `bicep-de` — never a URL, SPIFFE ID, or Kubernetes API audience). Senders replace any incoming `Authorization` header with the destination's token and keep Kubernetes API credentials separate.

Receivers validate the hosting cluster's ServiceAccount signing keys, issuer, single expected audience, `exp`/`nbf` bounds, and `system:serviceaccount:<namespace>:<account>` subject (`ucp`, `applications-rp`, `dynamic-rp`, `controller`, or `bicep-de` in the release namespace, mapped to `<component>.<namespace>.svc`). Resource providers and DE (`bicep-de` audience) accept **only `ucp`** as caller; UCP enforces per-component route and method grants. Because external mode skips Radius SPIFFE server-certificate checks, your transport layer must authenticate the destination workload before a caller sends its token. Forwarded `X-Remote-*` headers are rejected on UCP port 9444 and stripped by DE.

##### Rotation and revocation expectations

- **Token lifetime and reload:** The chart mounts `expirationSeconds: 600` projected tokens refreshed by kubelet (keep projected mounts rather than copying static tokens). Go callers reread changed token files (and at least once per minute) and allow 1 minute of clock skew; DE reads the token file on every request and allows zero clock skew, so keep node clocks synchronized. Unreadable or empty token files fail the outbound request instead of sending unauthenticated traffic.
- **Offline verification (no immediate token revocation):** Receivers verify JWTs offline without `TokenReview` or live Pod/ServiceAccount/UID lookups. Deleting a Pod or ServiceAccount, removing RBAC, or rotating a projected file does **not** revoke already-issued tokens at UCP, RPs, or DE until the token's `exp` claim passes.
- **Signing-key caching and incident response:** Radius and DE refresh cluster signing keys every 5 minutes (Radius rate-limits unknown-key refreshes to 30 seconds) and retain cached keys across failed refreshes for up to 15 minutes after the last valid fetch (an empty/unusable fetched key set makes Radius unavailable immediately, while DE treats an empty/malformed fetch as a failed refresh within the 15-minute window). On suspected compromise, isolate the workload in your mesh/network policy immediately, stop the pod, revoke its token-minting access, and wait out or rotate signing keys before restoring traffic.

##### Fail-closed behavior and acceptance checks

- **Enforce (fail-closed):** Radius returns `401 InvalidAuthenticationInfo` for missing/invalid tokens, `403 AuthorizationFailed` for disallowed callers or routes, and `503 AuthorizationUnavailable` when signing keys are unavailable; DE returns `401` for non-UCP or invalid tokens and `503` when signing keys are unavailable. Neither falls back to UCP's aggregation port.
- **DryRun (audit-only):** Radius logs would-deny decisions (including unavailable keys) and continues without a verified caller identity, while DE logs invalid-token would-deny warnings (still returning `503` if signing keys are unavailable) and `/healthz/internal-identity` and `/internal/loaded-trust/v1/reports` always require a valid token (loaded-trust reports require a pod-bound token). Never treat a successful DryRun call as proof of Enforce readiness, and keep full mesh encryption enabled in DryRun.
- **Operator acceptance checklist:** Before production use, verify from mesh telemetry and an isolated test pod that encrypted calls succeed, direct plaintext calls to Pod IPs/ports are blocked even with a valid receiver token, missing/untrusted sidecar identity fails closed, invalid/expired/wrong-audience/wrong-caller tokens return `401`/`403` in Enforce, and token rotation works cleanly without logging raw tokens. Reference implementations: [Go token verifier](../../../../pkg/authz/token/), [outbound client](../../../../pkg/authz/mtls/client.go), [receiver middleware](../../../../pkg/authz/mtls/serve.go), [UCP component permissions](../../../../pkg/ucp/authorization/components.go), and [DE Authentication source](https://github.com/azure-octo/deployment-engine/tree/v0.63.0/src/DeploymentEngine/Authentication).

#### Verify configuration and read DryRun or denial logs

Inspect the rendered configuration, DE environment, and component startup logs:

```bash
kubectl -n radius-system get configmap ucp-config -o yaml
kubectl -n radius-system get deployment bicep-de -o yaml
kubectl -n radius-system logs deployment/ucp
kubectl -n radius-system logs deployment/applications-rp
kubectl -n radius-system logs deployment/dynamic-rp
kubectl -n radius-system logs deployment/controller
kubectl -n radius-system logs deployment/bicep-de
```

Confirm that:

- `ucp-config` sets `authorization.mode` to `dryRun` or `enforce` and `routing.authenticateDeploymentEngine: true` (plus `authorization.tlsProvider: external` when using external mode).
- `bicep-de` sets matching `RADIUS_INTERNAL_AUTH_MODE`, `RADIUS_AUTHZ_MODE`, and `RADIUSBACKENDURL` (`https://ucp.radius-system.svc:9444/apis/api.ucp.dev/v1alpha3` for `radius`, or `http://...` for `external`).
- Every Radius component logs `authz mode=<mode>` at startup.
- In DryRun or when diagnosing an Enforce rejection, check UCP and component logs for `authzWouldDeny`, `Execution approval preview` (`wouldIssue=false`), `authzCaller`, `authzReason` (such as `body-not-approved`, `route-not-planned`, or `input-differs`), and `authzFields` (mismatched field names; secret values are never logged). `rad` also prints authorization hints on CLI errors and points to UCP logs on `503 AuthorizationUnavailable`. For certificate or rollout issues, see [installation troubleshooting](./troubleshooting-installation.md).

### 4. Configure supported environment overrides

Some behavior is read directly from the process environment:

| Environment variable                 | Purpose                                                                         |
|--------------------------------------|---------------------------------------------------------------------------------|
| `SKIP_ARM`                           | Set to `true` to disable Azure Resource Manager integration                     |
| `ARM_AUTH_METHOD`                    | Selects `UCPCredential`, `Managed`, `ServicePrincipal`, or `Cli` authentication |
| `AZURE_CLIENT_ID`                    | Service-principal client ID                                                     |
| `AZURE_CLIENT_SECRET`                | Service-principal client secret                                                 |
| `AZURE_TENANT_ID`                    | Service-principal tenant ID                                                     |
| `MSI_ENDPOINT` / `IDENTITY_ENDPOINT` | Signals that managed identity is available                                      |
| `RADIUS_LOGGING_JSON`                | Selects the `development` or `production` log profile                           |
| `RADIUS_LOGGING_LEVEL`               | Overrides the configured log level                                              |

The logging environment variables take precedence over the equivalent `logging.json` and `logging.level` YAML values. See [Logging](./logging.md) for logging conventions.

### 5. Render or run the changed configuration

For a Helm change, render the chart and inspect the generated ConfigMaps:

```bash
helm template radius deploy/Chart
```

For a local development change, restart the affected process through the debug workflow:

```bash
make debug-stop
make debug-start
make debug-status
```

## Verification

- `helm template radius deploy/Chart` succeeds after a chart configuration change.
- `make debug-start` starts every local component after a development configuration change.
- `make debug-status` reports the affected component as running.
- The service log contains no YAML decoding or unknown-provider errors.

## Troubleshooting

- **The service rejects a provider name.** Check the provider constants linked in [Update shared service options](#2-update-shared-service-options); provider names are lowercase.
- **A local service cannot reach UCP.** Compare its `ucp.direct.endpoint` with `cmd/ucpd/ucp-dev.yaml`; the development endpoint includes `/apis/api.ucp.dev/v1alpha3`.
- **A Helm edit does not change the installed configuration.** Confirm you changed the appropriate `deploy/Chart/templates/<service>/configmaps.yaml` template or the value that feeds it, then render the chart before reinstalling.
- **Logging ignores the YAML value.** Unset `RADIUS_LOGGING_JSON` or `RADIUS_LOGGING_LEVEL`; environment values take precedence.
- **Aggregated requests return `InvalidAuthenticationInfo`.** Verify that UCP can read `kube-system/extension-apiserver-authentication` and receives the proxy's TLS client certificate. For a local process, configure `callerAuthentication` from that ConfigMap instead. Restart all replicas after changing trust. Headerless local requests remain unidentified; disabling authorization does not make forwarded identity headers trustworthy.
