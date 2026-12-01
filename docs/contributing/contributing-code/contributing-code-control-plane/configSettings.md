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

| YAML section                     | Source of truth                                                                                                 | Current values or shape                                                                                                                                                                                         |
|----------------------------------|-----------------------------------------------------------------------------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `environment`                    | [`hostoptions.EnvironmentOptions`](../../../../pkg/armrpc/hostoptions/options.go)                               | `name`, `roleLocation`                                                                                                                                                                                          |
| `databaseProvider`               | [`databaseprovider.Options`](../../../../pkg/components/database/databaseprovider/options.go)                   | Provider is `apiserver`, `inmemory`, or `postgresql`; `postgresql.authMode` is `password` (default) or `azure` (Microsoft Entra token)                                                                          |
| `queueProvider`                  | [`queueprovider.QueueProviderOptions`](../../../../pkg/components/queue/queueprovider/options.go)               | Provider is `apiserver` or `inmemory`; includes a queue `name`                                                                                                                                                  |
| `secretProvider`                 | [`secretprovider.SecretProviderOptions`](../../../../pkg/components/secret/secretprovider/options.go)           | Provider is `kubernetes` or `inmemory`                                                                                                                                                                          |
| `metricsProvider`                | [`metricsservice.Options`](../../../../pkg/components/metrics/metricsservice/options.go)                        | `enabled`, `serviceName`, and nested `prometheus.path` / `prometheus.port`                                                                                                                                      |
| `server`, `workerServer`, `ucp`  | [`pkg/armrpc/hostoptions`](../../../../pkg/armrpc/hostoptions/)                                                 | HTTP listener, async worker, and UCP connection settings                                                                                                                                                        |
| `authorization`                  | [`authz.Options`](../../../../pkg/authz/mode.go)                                                                | `mode` is `off` (default), `dryRun`, or `enforce`; also `podSecurityLevel`, `controlPlaneNamespace`, `controlPlaneSecrets`, `certificateDirectory`, `caDirectory`, `tokenDirectory`, `trustDomain`, `namespace` |
| `callerAuthentication`           | [`authorization.RequestHeaderOptions`](../../../../pkg/ucp/authorization/requestheader.go)                      | UCP-only request-header CA file, allowed proxy names, and Kubernetes issuer                                                                                                                                     |
| `kubernetesCallerAuthentication` | [`authorization.KubernetesRequestHeaderOptions`](../../../../pkg/ucp/authorization/kubernetes_requestheader.go) | UCP-only startup discovery of the cluster's request-header trust; enabled by the chart in every internal mode                                                                                                   |
| `sha256Migration`                | [`hashmigration.Config`](../../../../pkg/upgrade/hashmigration/hashmigration.go)                                | `disabled` turns off the automatic SHA-256 migration                                                                                                                                                            |
| `controller`                     | [`hostoptions.ControllerOptions`](../../../../pkg/armrpc/hostoptions/providerconfig.go)                         | `flux.enabled` defaults to `false`; `flux.sources` selects exact namespace/name/UID identities                                                                                                                  |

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

Kubernetes deployments use the chart-rendered UCP connection instead of the local endpoint. When the authorization mode is `off`, the chart renders `kind: kubernetes`. Otherwise it renders a `direct` connection to UCP's internal port, `https://ucp.<namespace>.svc:9444/apis/api.ucp.dev/v1alpha3`, for Applications RP, Dynamic RP, and the controller.

When the authorization mode is not `off`, a `direct` endpoint must use `https`; the service verifies UCP's certificate against `ca.crt` in `authorization.caDirectory` (or `authorization.certificateDirectory` when it is unset) and sends the token from `authorization.tokenDirectory`. Keep the mode `off` for local process debugging over `http`.

The `authorization.mode` setting is read by UCP, Applications RP, Dynamic RP, and the controller, and each logs `authz mode=<mode>` at startup. The chart renders it from `global.rbac.enabled` and `global.rbac.dryRun`: `dryRun=true` renders `dryRun`, `enabled=true` renders `enforce`, and setting both fails rendering. In `off` mode the chart omits the section so older service binaries can still load the config.

> [!NOTE]
> Besides the admission controls below, the mode controls authentication between control-plane components. When the mode is not `off`, UCP, Applications RP, and Dynamic RP mount their `<component>-spiffe` server certificate Secret at `/var/run/radius/spiffe`, callers mount projected ServiceAccount tokens at `/var/run/radius/tokens/<receiver>/token`, and these three plus the controller (not bicep-de) mount only `ca.crt` from the `radius-ca` Secret at `/var/run/radius/ca`. The chart renders `certificateDirectory`, `caDirectory`, `tokenDirectory`, `trustDomain` (`global.rbac.spiffe.trustDomain`), and `namespace` (the release namespace) for each of them. UCP serves internal traffic on port 9444. Its aggregated API on 9443 uses the cert-manager `ucp-cert` certificate from the separate `radius-apiserver-issuer`, whose CA is trusted only by the Kubernetes API server through the APIService `caBundle`, which cert-manager's cainjector copies from the `radius-apiserver-ca` Secret and updates on each renewal (`rad` uses the `radius-apiserver-trust` Secret only while UCP moves from an earlier CA); Radius components never trust it.
>
> In `dryRun`, the internal listeners accept both TLS and plain HTTP and log requests they would deny, including requests that can't be checked while the signing keys are unavailable. In `enforce`, they require TLS and a ServiceAccount token whose audience is the receiver's name. A missing, invalid, or wrong-audience token returns HTTP 401 `InvalidAuthenticationInfo`, and unavailable signing keys return HTTP 503 `AuthorizationUnavailable`. The keys are unavailable when none have loaded yet, when 15 minutes have passed since the last successful fetch, or when the last successful fetch returned no usable key; a failed refresh alone keeps the cached keys in use until that limit. The resource providers accept only UCP's identity and return HTTP 403 `AuthorizationFailed` for any other component. Callers send a token only after verifying the receiver's SPIFFE ID.

When the mode is not `off`, UCP sends its tokens when it calls Applications RP and Dynamic RP over `https`, and the RPs and the controller send theirs when they call UCP on port 9444. The deployment engine still calls UCP through port 9443 without a token.

Before sending a request, component clients close connections whose verified server certificate chain has expired. This can interrupt active HTTP/2 response streams; it is not a timer that closes connections at the exact expiry instant. A successful CA-bundle reload applies to new client handshakes. Removing a server CA from that bundle does not immediately revoke already-open client connections. Clients re-read a token file when it changes, and at least once a minute.

When the mode is not `off`, the chart also renders `podSecurityLevel` (from `global.rbac.podSecurityLevel`, `baseline` by default or `restricted`) and `controlPlaneNamespace` (the release namespace, which is never labeled). `dryRun` adds the `pod-security.kubernetes.io/warn` and `audit` labels; `enforce` also adds `enforce`. Labels that an operator already set on a namespace are never overwritten.

Labeling is additive: changing the mode or level does not rewrite or remove existing labels, including labels Radius previously added. The new setting applies to newly created namespaces and missing label keys when an environment or application is updated. To change the policy on an already labeled namespace, review and update its Pod Security labels explicitly; switching Radius to `off` does not disable existing namespace enforcement.

The chart also installs the `radius-control-plane-isolation` ValidatingAdmissionPolicy when the mode is not `off` and the cluster serves the `admissionregistration.k8s.io/v1` ValidatingAdmissionPolicy API (Kubernetes 1.30+). It checks Deployments and Pods that the identities in `global.rbac.admission.applicationIdentities` (default: the `applications-rp` service account) create with the `radapp.io/resource-type` label, and flags workloads in the control-plane namespace that use a control-plane service account (`control-plane-service-account`), reference a control-plane Secret (`control-plane-secret`), or run there at all (`control-plane-namespace`). `dryRun` binds it with `Warn` and `Audit`; `enforce` with `Deny`, and the message starts with `AdmissionPolicyDenied: <rule>`. The service account and Secret names come from the `radius.authz.controlPlaneServiceAccounts` and `radius.authz.controlPlaneSecrets` chart helpers.

Applications RP applies the same rules itself. It checks an `Applications.Core` or `Radius.Core` environment, or an application `kubernetesNamespace` extension, whose namespace is `controlPlaneNamespace` (rule `control-plane-namespace`), before it creates or labels the namespace. In `enforce`, this namespace check rejects the request immediately with HTTP 403 and `AdmissionPolicyDenied` naming the rule.

Before it applies the output resources of a deployment, Applications RP checks any Kubernetes object in `controlPlaneNamespace`, including a rendered Namespace object with that name: rule `control-plane-secret` when the object is, or its pod spec references, one of `controlPlaneSecrets` (volumes, projected volumes, `envFrom`, `secretKeyRef`, `imagePullSecrets`), otherwise `control-plane-namespace`. It applies the same rules to Secrets that an object in another namespace references in `controlPlaneNamespace`: a Contour HTTPProxy that a gateway renders can name a TLS, client-validation, or upstream-validation Secret as `<namespace>/<name>`. The chart renders `controlPlaneSecrets` from the `radius.authz.controlPlaneSecrets` helper. In `enforce`, this deployment output check fails the asynchronous operation before any outputs are applied; it does not return the denial in the original request's response. Follow the `Azure-AsyncOperation` URL until the operation reaches `Failed` with an `AdmissionPolicyDenied` error naming the rule. For both checks, `dryRun` logs a would-deny and allows the request.

Applications RP also checks the Kubernetes Secret used by a legacy `Applications.Core/secretStores` resource:

- **Checked operations:** PUT and PATCH before namespace or Secret writes; `listSecrets` and DELETE before Secret reads or deletion.
- **Rules:** in `controlPlaneNamespace`, one of `controlPlaneSecrets` violates `control-plane-secret`; any other Secret violates `control-plane-namespace`. Other namespaces are allowed.
- **Modes:** unset or `off` (the default) skips the check. `dryRun` logs a would-deny. `enforce` returns HTTP 403 `AdmissionPolicyDenied`, including for existing stores.
- **Secret values:** they never appear in admission errors, logs, or denials. Allowed `listSecrets` responses still return them.
- **Delete:** `enforce` blocks deletion of stores referencing control-plane Secrets, even if the Secret is missing. For allowed requests in every mode, Radius deletes the backing Secret only when this store recorded its UID at creation and the live UID still matches. A UID precondition protects against replacement during deletion.
- **Existing/adopted Secrets:** without verified ownership, DELETE removes only the Radius record and retains the Secret, including Secrets with a `radapp.io/resource-type` label. Updates do not claim ownership of an existing Secret. Secrets referenced by older records are retained because those records lack ownership evidence; review retained Secrets before removing them directly. A second store referencing a Secret does not become its owner or prevent its creating store from cleaning it up.
- **Targets:** `RADIUS_TARGET_KUBECONFIG` never exempts secret stores because they use the control-plane cluster.

These protections apply to the cluster hosting the control plane, not an unrelated same-named namespace on a deployment target. With `RADIUS_TARGET_KUBECONFIG` configured, Radius compares the live `kube-system` namespace UIDs before exempting a protected-name target namespace. Different kubeconfig files or API-server addresses alone do not establish separation. The control-plane and target credentials must allow reading that namespace for these protected-name checks; a failed identity read fails the request explicitly in `dryRun` and `enforce`. Ordinary application namespaces and `off` mode need no identity lookup. A verified distinct target receives normal Pod Security labels even when its namespace has the control-plane namespace's name. Legacy `Applications.Core` environment namespace creation still uses the control-plane cluster and remains protected, regardless of target configuration.

The Applications RP rollout checksum covers its authorization mode and, when active, its effective Pod Security level, control-plane namespace, and protected Secret names, so changing these settings restarts the provider with the updated policy. Settings omitted from the runtime configuration in `off` mode do not affect its checksum.

UCP reads `aws.fingerprintKeyFile`, the file that holds the HMAC key for fingerprints of write-only AWS property values. It defaults to `/var/secrets/aws-fingerprint/key`, where the chart mounts the `radius-aws-fingerprint-key` Secret, so the chart does not render it. Set it when running UCP as a local process with a key file of at least 32 random bytes. When the file is missing or invalid, UCP still starts and logs an error naming the Secret.

UCP, Applications RP, and Dynamic RP read `sha256Migration.disabled`. Each runs a background migration of values that older versions of Radius derived with SHA-1, and records its progress in the `radius-sha256-migration` ConfigMap in `radius-system`; see the [SHA-256 migration design note](../../../../eng/design-notes/security/2026-06-sha1-to-sha256-migration.md#automatic-migration). The chart does not render the setting, so the migration runs. The in-process test hosts set `disabled: true` so that tests do not record status in the cluster that the local kubeconfig selects. Do not disable it in an installation: a later release requires the migration to have completed.

#### Configure verified Kubernetes caller identity

UCP rejects requests carrying any `X-Remote-*` headers with HTTP 401 `InvalidAuthenticationInfo` unless aggregation-proxy trust is configured and the TLS peer is a verified Kubernetes front proxy. This authentication boundary applies regardless of internal `authorization.mode` or workload authorization mode; `off`, `Disabled`, and `DryRun` do not permit spoofed identities. Headerless requests retain compatibility but have **no authenticated caller identity**. Protected endpoints must require `authorization.IdentityFromContext`; they must never fall back to a claimed user or treat an unidentified request as authenticated.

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

Trust is a startup snapshot. **Restart every UCP replica after rotating the CA bundle or changing allowed names or issuer.** A ConfigMap or projected file update alone does not replace the active trust snapshot. Invalid trust configuration or configured authentication without server TLS fails startup. This slice establishes identity only; it does not add policy endpoints, authorization enforcement, or internal component TLS.

#### Flux source configuration

`controller.flux` is independent of the `authorization` mode. Both chart and local-process configurations default to disabled with an empty source list. Select only installation-trusted publishers, including every accepted executable dependency. This is not a per-namespace execution sandbox; the default deployment engine can manage arbitrary Kubernetes resources.

```yaml
controller:
  flux:
    enabled: true
    sources:
      - namespace: flux-system
        name: applications
        uid: "<read from the existing GitRepository>"
```

Read the live identity and generation with `kubectl get gitrepositories.source.toolkit.fluxcd.io applications -n flux-system -o json`. Do not copy a UID from a deleted object. Only active sources with a current-generation Ready artifact are processed; the controller does not write Flux-owned conditions.

Before enabling, inventory all user/group grants on the selected GitRepository, verification Secrets, included sources, controller ConfigMap, DeploymentTemplate specifications/status, and DeploymentResource specifications/status. Only administrators and the appropriate controllers should be able to modify these objects. Check actual lower-trust principals, including their groups, rather than assuming a namespace implies isolation:

```sh
kubectl auth can-i update gitrepositories.source.toolkit.fluxcd.io -n "$SOURCE_NAMESPACE" --as="$PRINCIPAL"
kubectl auth can-i patch secrets -n "$SOURCE_NAMESPACE" --as="$PRINCIPAL"
kubectl auth can-i patch configmaps -n radius-system --as="$PRINCIPAL"
kubectl auth can-i create deploymenttemplates.radapp.io -n "$TEMPLATE_NAMESPACE" --as="$PRINCIPAL"
kubectl auth can-i patch deploymenttemplates.radapp.io -n "$TEMPLATE_NAMESPACE" --as="$PRINCIPAL"
kubectl auth can-i update deploymenttemplates.radapp.io --subresource=status -n "$TEMPLATE_NAMESPACE" --as="$PRINCIPAL"
```

An administrator running impersonation checks must supply the relevant `--as-group` values and repeat the checks for create/update/patch/delete and resource-status permissions as applicable. Confirm denied mutations in a disposable test installation. A source name, signature, or caller-supplied attribution field does not replace Kubernetes write permissions.

Restart a local controller after configuration changes. Helm changes the controller checksum and uses a non-overlapping `Recreate` rollout, briefly pausing all three reconcilers. Malformed source configuration is a startup error even while disabled; run `helm template` with the intended values before upgrading. Old component image overrides are not compatible with the new settings.

For existing installations, apply the matching additive CRD and explicitly review/associate legacy source-managed templates before enabling Flux. Follow the [chart migration and recovery procedure](../../../../deploy/Chart/README.md#migrating-existing-templates); do not delete/recreate templates or remove held finalizers to bypass migration. `Held` retains operation/tracking state and does not claim a deployment succeeded. Source changes do not cancel previously accepted backend operations.

### 3. Configure supported environment overrides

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

### 4. Render or run the changed configuration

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
- **Flux does not reconcile after an upgrade.** Check the startup source-selection notice, the exact source UID, and current-generation Ready status. An empty or disabled selection performs no Flux work. A legacy template needs a reviewed `sourceRef`; schema errors require the matching chart CRD.
- **A newly added source is not reconciled.** Selection is read at startup. Upgrade the existing release with the complete `controller.flux.sources` list; see [Changing selected sources](../../../../deploy/Chart/README.md#changing-selected-sources).
- **A template remains `Held`.** Inspect its reasoned event and source identity/generation. Restore an approved source or perform a reviewed association. Holds preserve finalizers, including during deletion; avoid rolling back to a binary that predates these settings.
- **Aggregated requests return `InvalidAuthenticationInfo`.** Verify that UCP can read `kube-system/extension-apiserver-authentication` and receives the proxy's TLS client certificate. For a local process, configure `callerAuthentication` from that ConfigMap instead. Restart all replicas after changing trust. Headerless local requests remain unidentified; disabling authorization does not make forwarded identity headers trustworthy.
