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

The v0.62.0 chart described `global.rbac.enabled` and `global.rbac.dryRun` as reserved settings with no runtime effect. In this chart, setting either one to `true` creates cert-manager Issuers and Certificates, so an upgrade that retains either setting now requires cert-manager v1.20.0 or later. With both settings `false` (the default), the chart does not create these resources and does not require cert-manager.

`rad install kubernetes` and `rad upgrade kubernetes` manage this prerequisite when a non-off mode is selected, including when upgrade reuses saved values. A plain `helm install` or `helm upgrade` does not install cert-manager: install a supported cert-manager, including its CRDs, and wait for its controller and webhook to be ready before applying the Radius chart with either setting enabled. Otherwise the upgrade fails because the cert-manager resource types are missing. See [cert-manager installation troubleshooting](../../docs/contributing/contributing-code/contributing-code-control-plane/troubleshooting-installation.md#cert-manager) for supported versions and ownership rules.

With either setting enabled and the default `radius` TLS provider, ucp, applications-rp, dynamic-rp, and bicep-de also mount their `<component>-spiffe` server certificate Secret at `/var/run/radius/spiffe`, and those components plus controller mount public `ca.crt` (from Secret `radius-ca` by default, or ConfigMap `radius-mtls-ca` with BYO issuance) at `/var/run/radius/ca` as their Radius CA bundle. These are required volumes, so pods wait until cert-manager has issued them. See [server certificate troubleshooting](../../docs/contributing/contributing-code/contributing-code-control-plane/troubleshooting-installation.md#server-certificates-and-the-radius-ca-bundle).

Pre-release builds that authenticated internal calls with client certificates cannot call components that use ServiceAccount tokens, in either direction. Disabling authorization and then re-enabling it is not a supported migration or rollback between those builds: an installed Off release cannot switch back to DryRun or Enforce.

Omit `global.rbac.spiffe.trustDomain` to use `radius.internal`; an explicit empty string or number is invalid for managed TLS. Changing the domain on an enabled installation reissues the managed server certificates and restarts the matching callers, including the engine when enabled, because callers read the expected server identity only at startup. Internal calls fail until cert-manager has issued the new certificates and every caller has restarted. Plan for that interruption rather than disabling authorization.

In the default `global.rbac.certificates.mode=selfSigned`, the chart issues UCP's aggregated API certificate from `radius-apiserver-issuer`, with its own CA, `radius-apiserver-ca`; cert-manager's default approver approves requests for both Radius issuers. The `radius-ca` and aggregation CAs, the receiver `-spiffe` Certificates, and the aggregation serving Certificate mark their Secrets with `radapp.io/release-name` and `radapp.io/release-namespace`. A transient `radius-apiserver-trust` Secret must name the same release; a matching CA alone does not establish ownership. In steady state, cainjector copies `ca.crt` from the `radius-apiserver-ca` Secret into the APIService `caBundle`. It must watch the Radius namespace and have permission to update APIServices. Checking its flags or observing today's bundle does not prove that it will inject the next renewal. Check the bundle after renewal with `kubectl get apiservice v1alpha3.api.ucp.dev -o yaml`. If an earlier release retained a `radius-apiserver-trust` pin marked `selfSigned`, the signer's subject and public key must match it; its serial number and expiry can change. `rad` permits reinstall with an expired signer only when its private key still matches that pinned identity, and waits for cert-manager to renew it. The APIService bundle may contain the expired CA until renewal, but it is never valid for TLS and `rad` never treats it as a current CA. Restore a missing signer from backup and preserve pins owned by other releases. No Radius component uses the aggregation CA as its internal CA.

With `caSecret`, set `global.rbac.certificates.caSecret` to an operator-owned `kubernetes.io/tls` signing Secret in the release namespace. Its `tls.crt` contains the dedicated intermediate followed by its chain and `tls.key` holds the matching key. Separate namespaced issuers reference it for the receiver and aggregation profiles. The chart neither creates this Secret nor mounts it in workloads. With `issuerRef`, set `global.rbac.certificates.issuerRef` to a `cert-manager.io` Issuer in the release namespace or a ClusterIssuer; the signing key stays with that issuer. A connected render checks that the issuer exists, is not being deleted, and is Ready at its current generation. Readiness does not prove which requests it approves.

For `issuerRef`, the operator must restrict approval on the selected issuer to the **actual CertificateRequest namespace** of the Radius release and exactly one allowed receiver URI, `spiffe://<trust-domain>/ns/<release-namespace>/sa/<receiver>`, or the aggregation DNS name `ucp.<release-namespace>.svc`. Reject extra identities and requests from other namespaces even when their requested SAN names the Radius namespace. No other approval path on that CA may grant these identities. Radius does not install or verify an external approver.

With either TLS provider, do not reuse the `caSecret` signing Secret as an active `global.rootCA.secretName` or `global.targetCluster.secretName`. The chart rejects those combinations because the workloads would mount the signing key. Both BYO modes also reserve `radius-apiserver-trust` for the aggregation CA; use separate Secrets for outbound trust, the target kubeconfig, and registry credentials.

For both BYO modes, `global.rbac.certificates.caBundle` is exactly one public PEM certificate: the dedicated signing CA, not the organization root, its whole chain, or a private key. In `caSecret` mode, a connected render checks that this certificate matches the first certificate in the signing Secret's `tls.crt`, ignoring PEM wrapping. An offline render or a missing Secret skips this comparison. The chart uses `radius-mtls-ca` only for Radius-managed component TLS. For aggregation, cainjector uses only `ca.crt` of the kept public Secret `radius-apiserver-trust` with either provider. Do not overwrite or delete a mode-annotated trust Secret to stage overlap. The chart does not verify the signing key or the issuer's ability to issue both profiles. Ordinary `rad` staging does not bootstrap BYO trust or migrate the CA, issuer or mode.

Before applying the Radius chart, `rad` checks that the BYO action renders the selected leaf issuer references and public trust sources. In `caSecret` mode it also checks that each rendered issuer names the selected signing Secret. On a fresh install this check runs after trust publication; dependencies and the bootstrap journal can remain if it fails.

After a failed BYO workload upgrade, `rad` permits a retry or rollback only when the certificate settings, rendered public trust, APIService trust and cert-manager issuers in every newer attempt match the last deployed revision and the target. A new cert-manager object is allowed only when it is a chart receiver certificate, such as `bicep-de-spiffe` when the global mode enables engine authentication, issued like the receiver certificates already deployed. A pending operation or a changed issuer or CA still requires operator recovery; do not delete release history or public pins to bypass the check.

`rad upgrade kubernetes` and `rad install kubernetes --reinstall` can confirm an established BYO selection with `--ca-secret`, `--ca-cert` and `--ca-key`, or `--cert-issuer` and its public `--ca-bundle`. Omitting those flags preserves the installed selection. The CLI validates the dedicated CA, the supplied signing chain and the key when available. It never writes a private key to Helm history: Helm stores every file of a local `--chart` in the release, so `rad` refuses a chart whose loaded files or values contain the `--ca-key` key. Keep the key outside the chart directory or exclude it with `.helmignore`. An imported signing Secret is create-only and retained outside Helm ownership. Use the certificate lifecycle to bootstrap or change BYO trust; ordinary staging cannot do that.

`global.rbac.tls.provider=external` uses HTTP for internal component calls under operator-provided encryption. Both providers use the same receiver-scoped ServiceAccount tokens and caller checks; external components do not mount or read internal certificate Secrets or the Radius CA bundle. UCP's independent aggregated API TLS remains enabled and still requires cert-manager. The Helm key is `global.rbac.tls.provider`; it renders the runtime configuration field `authorization.tlsProvider` only for `external`, because omission means `radius` and older images reject unknown fields. Unknown providers, the retired `global.rbac.mtls` settings, and the unsupported Helm alias `global.rbac.tlsProvider` fail rendering rather than silently selecting Radius TLS.

The chart records the selected provider on the Helm-owned `ucp-config` ConfigMap, including while authorization is Off. A connected upgrade checks that record before rendering a different provider. For older active configurations without the record, it checks `authorization.tlsProvider`. The pre-selector A6 token configuration also identifies Radius: an active mode, the original certificate, CA and token directories, a valid trust domain, and the release namespace, with no extra authorization fields. A missing provider in an ambiguous or pre-token configuration is not sufficient. An older Off configuration with no `authorization` block imposes no provider constraint. Missing or foreign configuration is not an ordinary upgrade baseline. This protects against accidental or plain-Helm provider changes, not a release writer who also rewrites the live ConfigMap. It does not authorize a transition or replace the CLI's loaded-trust gates.

### Changing the authorization mode or upgrading from an mTLS build

An installed Off release can switch back to DryRun or Enforce with `rad install kubernetes --reinstall` or `rad upgrade kubernetes` only if an earlier selfSigned installation with authorization enabled left its certificates in place, as switching to Off does (see below). `rad` checks that the completed `radius-certificate-bootstrap` journal and every root Certificate, Issuer, signer Secret and public trust Secret it pins are unchanged, and that no rotation or other certificate operation is in progress. It then reuses the retained `radius-apiserver-ca`: it stages UCP's serving certificate from that CA and has the API server trust both the Off CA and the retained CA, through the rad-owned Secret `radius-apiserver-transition`, before Helm applies. After Helm applies, the APIService trusts `radius-apiserver-trust` again and `rad` deletes the transition Secret. No new CA is generated and cert-manager is not installed again. Plain Helm does not perform this staging; do not use it to bypass the check. Rollback to an earlier enabled revision cannot turn authorization on from Off; use install or upgrade.

Without that intact retained material, for example an installation that was always Off, a BYO certificate installation, or retained material that changed, `rad` refuses the switch. To enable authorization then, including to run DryRun before Enforce, run `rad uninstall kubernetes --purge`, which deletes all Radius data, and then a fresh `rad install kubernetes --set global.rbac.enabled=true`; add `--set global.rbac.dryRun=true` for DryRun. `rad` reports this path when it refuses the switch.

Fresh enabled CLI installations publish independent public trust before applying Radius. The Radius TLS provider needs internal and aggregation trust; the external provider needs aggregation trust only. The CLI records progress in the public-only `radius-certificate-bootstrap` journal under the identity operation Lease. Restrict write access to this ConfigMap and the Helm release records to trusted installation administrators. The Lease coordinates installers; it does not authenticate earlier checkpoint writes. Retry an interrupted install with the same chart and settings. If Helm already installed Radius, use `--reinstall` to resume verification. A retry cannot clear a pending Helm revision or take over the `radius-identity-operation` Lease. Check for an active installer and coordinate recovery before retrying. Static values are checked before writes, as is a leftover `ucp-config` with foreign ownership or a different provider record; external workloads and applicable hooks are checked in the connected action preview before Helm applies Radius. Dependencies can remain installed after a failure.

If the first Helm revision failed with authorization active, use `--reinstall` with the identical chart and values. The retry requires that failed release's transaction label and the published bootstrap journal to match; it rechecks release history, journal identity and namespace identity under the Lease. If the first action never created `ucp-config`, the connected chart accepts only the published journal after validating its identity, provider, values and pinned trust resources through the same bootstrap guard. A completed journal or unrelated failed release is not a substitute baseline. Serving verification is still required after the retry. A failed Off installation can retry in Off without a bootstrap journal, but cannot bypass an unfinished bootstrap, change provider, or proceed if the failed release changes after preflight. When `ucp-config` is absent, this Off retry additionally requires every earlier revision's Helm Secret record to exist and identify this release with status `failed`, with no bootstrap journal or namespace intent. Pruned history, previously successful revisions, foreign records and other Helm storage drivers cannot establish that exception. These records establish only failed-release history, not the failed revision's provider: the chart cannot decode Helm's release payload. Off renders the provider only in `ucp-config`, so a failed Off revision that never created it never honored a provider, and the retry records the provider it renders. The provider-change refusal above applies once `ucp-config` exists.

For supported transitions to Off, `rad` stages the selected `ucp-cert` Secret and verifies the serving certificate before removing old aggregation trust. After a successful Helm action it retains declared Secrets and live Certificate targets. It removes only eligible, explicitly named orphans, including receiver `-spiffe` Secrets, generated `radius-ca`, and historical component `-mtls` Secrets. cert-manager's `cert-manager.io/certificate-name` annotation names the Certificate that produced a Secret, not its owner, so an orphan is eligible only when it also carries this release's `radapp.io` markers or Helm metadata. `rad` keeps an unmarked orphan, such as a `-mtls` Secret from a chart that predates the markers, and logs the `kubectl delete secret` command to run once you confirm nothing uses it. An uninstall with no release lists unmarked orphans for confirmation and deletes only the confirmed identities. A pre-token rollback uses the target revision's historical chart and values, but cleanup retains the declarations in the manifest that Helm actually applied for the rollback, which can differ from the stored target manifest when templates read live cluster state. Non-purge uninstall performs cleanup before dependency teardown. Each Secret deletion requires the observed UID and resource version; ambiguity or a concurrent replacement leaves the Secret in place. Operator and imported signing CAs are not cleanup targets.

Off transitions refuse rotation, identity-provider and aggregation-bootstrap journals, and an unfinished certificate bootstrap. A completed `radius-certificate-bootstrap` journal does not block Off: an installation that started with authorization enabled, in DryRun or Enforce, can switch to Off in place. Switching to Off leaves the Radius CAs (`radius-ca`, `radius-apiserver-ca`) with their root Certificates and the `radius-selfsigned-bootstrap` Issuer, the public trust Secrets, the bootstrap journal and the cert-manager installation in place, so you can switch back to DryRun or Enforce without generating new CAs or downloading cert-manager again. The Off chart keeps declaring the retained roots unchanged. To remove the retained material, run `rad uninstall kubernetes --purge`, which also deletes Radius data, or `rad uninstall kubernetes`, which retires the journal and the trust it pins. Do not delete the journal by hand. Completed bootstrap uninstall can retire its pinned generated signers and public sources once no live workload, active ReplicaSet, or Pod references them; it removes the journal last so an interrupted cleanup can resume. A transient delete error does not by itself cancel an already confirmed `--purge`. If certificate ownership, identity, or a live Certificate target disputes cleanup, `rad` stops rather than deleting the namespace. An uninstall with no release removes only the leftovers you confirm; it cannot reconstruct a previous purge plan.

New selfSigned installations project only `ca.crt` from the internal signer Secret. A retained schema-4 rotation journal can pin an internal ConfigMap instead. Keep that object and its UID: its CA set must exactly match the pinned signer Secret's `ca.crt`. A historical schema-1 bootstrap journal can likewise require the ConfigMap as its publication record even though its chart mounts the signer Secret. Retry that installation with the recorded chart and settings; do not replace the ConfigMap or edit the journal. Matching PEM does not authorize a source change. Automatic rotation remains blocked without observation that consumers loaded the new trust and authorization for the handoff.

### Internal authentication protocol compatibility

DryRun and Enforce require every UCP, applications RP, dynamic RP and controller to speak internal authentication protocol v1. A chart declares that its own images do by setting the `radius.io/internal-auth-protocol: "1"` annotation in `Chart.yaml`. `rad` does not trust a running pod's report as evidence of support.

- `rad install kubernetes`, `rad upgrade kubernetes` and `rad rollback kubernetes` refuse a chart or revision without the annotation whenever the deployed or target mode is DryRun or Enforce. To leave internal authentication on such a chart, first move to Off with a chart that declares the protocol, then change charts. Moves between Off releases are unchanged.
- In DryRun and Enforce, the chart and `rad` refuse `ucp`, `rp`, `dynamicrp` and `controller` image or tag overrides, because those could select images without the protocol. Use `global.imageRegistry` and `global.imageTag` to pull the chart's images from another registry or build.
- `rad` refuses to roll back while internal authentication is active and another Helm operation is pending, or while release history cannot be read or parsed.
- A `de.image` or `de.tag` override remains allowed, but nothing verifies that the selected Deployment Engine image speaks the protocol. `rad install kubernetes` and `rad upgrade kubernetes` warn that the pairing is unverified.

Plain `helm upgrade` or `helm rollback` to a chart without the annotation is not blocked, because that chart contains no such check. Use `rad` for these operations while internal authentication is active.

### Deployment Engine token authentication integration prerequisite

Deployment engine authentication follows the global authorization mode automatically: both DryRun and Enforce enable it, including when using the default image selection. No separate authentication opt-in is required. The token mode/TLS configuration, inbound token validation and projected-token callback handler are present in the [Deployment Engine v0.63.0 source](https://github.com/azure-octo/deployment-engine/tree/v0.63.0/src/DeploymentEngine/Authentication). CI selects the moving `edge` image; the reviewed engine main revision is [`491be3726ae1c6b2294b67255fc978a5d9060fcc`](https://github.com/azure-octo/deployment-engine/commit/491be3726ae1c6b2294b67255fc978a5d9060fcc). Protocol support alone does not qualify every older image for full Enforce: credential broker and execution support must also match UCP. Rendering does not inspect the selected image or prove which source revision it contains. Radius and engine internal auth remain Off by default.

Default image selection is unchanged: `de.tag` defaults to `global.imageTag`, then the chart's `appVersion`: `edge`, `pr-N`, or a full release/RC version. Custom or older engine image overrides must support the internal-auth protocol before use in DryRun or Enforce. Rendering and CLI preflight verify configuration, not image contents or live deployment readiness.

The deprecated `de.internalAuth.enabled` value is accepted only when it matches the global mode. An explicit or reused stored `false` in a non-Off mode fails rendering and CLI preflight; run `rad upgrade kubernetes --set de.internalAuth.enabled=null` to delete the stored key while preserving certificate settings and unrelated values. A stored `true` can be removed the same way when switching to Off. An omitted value follows the mode, including on upgrades. Retired enabled `de.ucpMTLS` and `de.externalIdentity` settings still fail. These migration checks do not bypass the existing Off-to-enabled trust-observation guard.

User-facing RBAC must call the Go precondition `authz.RequireInternalAuth(mode)` or include the chart template `radius.authz.requireInternalAuth` before enabling its features. Both reject Off with the same actionable error; DryRun and Enforce satisfy the prerequisite because engine authentication follows the Radius mode. These helpers introduce no user-RBAC setting and leave the default Off behavior unchanged.

With `global.rbac.dryRun=true` or `global.rbac.enabled=true`, the chart passes `RADIUS_INTERNAL_AUTH_MODE` and `RADIUS_AUTHZ_MODE` from the global mode, and `RADIUS_INTERNAL_AUTH_NAMESPACE` and `RADIUS_INTERNAL_TLS_PROVIDER` from the release namespace and provider. Engine callbacks use `RADIUSBACKENDURL=https://ucp.<namespace>.svc:9444/apis/api.ucp.dev/v1alpha3` with the Radius provider, or the same URL with `http` for external, and the engine reaches the credential broker at `RADIUS_CREDENTIAL_BROKER_URL`, the same origin without the path. UCP routes engine requests to `https://bicep-de.<namespace>.svc:6443` or `http://bicep-de.<namespace>.svc:6443`, respectively. Port 6443 remains the engine's sole business listener.

Both providers project a 600-second token for the bare audience `ucp` into the engine at `/var/run/radius/tokens/ucp/token`, passed as `RADIUS_INTERNAL_AUTH_UCP_TOKEN_FILE`. UCP receives its own token with audience `bicep-de` at `/var/run/radius/tokens/bicep-de/token`; `routing.authenticateDeploymentEngine` enables the matching downstream transport. Each sender replaces any incoming Authorization header with the receiver's token. Kubernetes API access uses separate credentials: `RADIUS_INTERNAL_AUTH_API_SERVER` (`https://kubernetes.default.svc:443` unless `de.internalAuth.apiServer` names another https endpoint the API server certificate covers), `RADIUS_INTERNAL_AUTH_API_CA_FILE=/var/run/secrets/kubernetes.io/serviceaccount/ca.crt`, and `RADIUS_INTERNAL_AUTH_API_TOKEN_FILE=/var/run/secrets/kubernetes.io/serviceaccount/token`. The API token must not be used for engine/UCP business or proof requests.

In both non-Off modes, that routing setting and the plane's matching `Microsoft.Resources` endpoint construct UCP's root-deployment execution work adapter without enabling `userAuthorization` or supplying a user-policy runtime. An unauthenticated engine cannot supply trusted preflight work. Production execution mutations also require the live provider revocation gate that UCP supplies as its backend-isolation readiness check; an absent or failing check returns `503 AuthorizationUnavailable`. See [Resuming Enforce after Off or DryRun](#resuming-enforce-after-off-or-dryrun) for the separate transition requirements.

For the Radius provider, the engine mounts only its own server certificate and key (`tls.crt`, `tls.key`) from the `bicep-de-spiffe` Secret at `/var/run/radius/spiffe`, and public `ca.crt` separately at `/var/run/radius/ca`. The chart sets `RADIUS_INTERNAL_TLS_CERTIFICATE_DIRECTORY`, `RADIUS_INTERNAL_TLS_CA_DIRECTORY`, and `RADIUS_INTERNAL_TLS_TRUST_DOMAIN` accordingly. Callers verify the dedicated CA and the receiver's exact URI-only SPIFFE identity, `spiffe://<trustDomain>/ns/<namespace>/sa/<receiver>`, without presenting client certificates. The external provider mounts neither internal certificate material nor the CA bundle. Neither provider falls back to the unauthenticated aggregation endpoint after failure. When signing keys are unavailable, DryRun logs the denial and serves the request without caller identity; Enforce returns 503. Managed TLS verification failures still fail closed.

In `enforce`, the chart does not bind the engine ServiceAccount to `cluster-admin`: the engine deploys only with tokens UCP's credential broker issues for each operation, and refuses Kubernetes extension hosts other than its own. In Off and DryRun, the engine ServiceAccount keeps its `cluster-admin` binding for resource provisioning and can therefore read other component Secrets through the Kubernetes API; the scoped mount alone does not establish Kubernetes Secret isolation.

In both non-Off modes, the chart removes the engine's legacy anonymous/plain-HTTP Prometheus scrape annotations. In Enforce mode, the engine accepts only the UCP ServiceAccount on `/metrics`; no supported Prometheus scrape identity exists. A token with audience `bicep-de` alone does not grant access. There is no anonymous health/metrics exception or second business listener. This layer does not configure proof observers or mint their tokens; authenticated observer integration and composed live evidence remain pending.

In Off, the engine mounts no internal component credentials and calls `https://ucp.<namespace>:443/apis/api.ucp.dev/v1alpha3` without an internal token. Non-Off modes never use this anonymous callback path. See [UCP ingress authentication](../../docs/architecture/ucp.md#internal-endpoint) for the forwarded-user identity boundary. These settings alone do not complete execution authorization or qualify a trust/provider transition.

### Namespace authority configuration

Administrator-owned service configuration defines namespace authority under `authorization.namespaceMappings`, which the chart renders from [`global.rbac.namespaceMappings`](#controller-namespace-mappings); that section covers revisions and withdrawal. Keep configuration write access restricted to administrators. See [namespace authority configuration](../../docs/architecture/controller.md#namespace-authority-configuration) for the full format and publication limitations. This does not enable authorization or change the default Off mode.

### Namespaces Radius did not create

In enforce, Radius deploys an environment's resources as that environment's template service account, not as the Radius components. That service account has no cluster-wide permissions: it can act only in a namespace with a RoleBinding from ClusterRole `radius-template` to it. Radius creates that RoleBinding only in the environment and application namespaces it creates for the environment. For any other namespace, such as one that already existed or one that another tool created, a cluster administrator must create the RoleBinding before the environment deploys there. This applies to in-cluster installations and to [target clusters](#target-cluster-prerequisites-under-component-authorization). Off and DryRun deploy as the Radius components and need no RoleBinding.

Radius does not bind these namespaces itself. Otherwise anyone who can create an environment could name an existing namespace, such as `kube-system` or another team's namespace, and gain write access to it. Without the RoleBinding, Radius rejects a Radius.Core environment with HTTP 400 that names the missing RoleBinding and service account, and deployments into an unbound application namespace fail with `Forbidden`.

To let an environment deploy into a namespace Radius did not create for it, an administrator binds that environment's service account there. In enforce, a Radius.Core environment cannot be created until this binding exists. The service account is `radius-template-` followed by the first 20 hex characters of the SHA-256 of the lowercased environment ID, so you can compute it before creating the environment. For example, `printf '%s' '/planes/radius/local/resourcegroups/default/providers/radius.core/environments/dev' | shasum -a 256 | cut -c1-20` prints `8816ee8b8f751ae8e365`, giving `radius-template-8816ee8b8f751ae8e365`. The binding may have any name. Replace `my-namespace` and the service account name:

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
    name: radius-template-0123456789abcdef0123
    namespace: radius-deployers
```

`rad init` creates this binding for the environment it creates, as the user running `rad init`, when Radius enforces component authorization. Plain `rad init` uses the `default` namespace, which Kubernetes creates with the cluster; `rad init --full` uses the namespace you choose. `rad init` never creates the namespace: it fails if the namespace does not exist, as Radius does in every mode. It keeps an existing binding to the environment's service account, and it creates RoleBinding `radius-template-<hash>`, named after the service account, so environments that share a namespace each have their own. If you can't create RoleBindings in the namespace, `rad init` fails and names the binding an administrator must create. With a [target cluster](#target-cluster-prerequisites-under-component-authorization), the namespace is on the target, so `rad init` creates nothing and reminds you to bind it there. Other ways to create an environment, such as `rad env create` or a Bicep template, don't create the binding: the namespace must already exist with it.

Enforce checks a deployment before any resource provider runs, so some deployments that fail in every mode fail earlier, with UCP's error text rather than the resource provider's: an invalid resource ID, a reference to a resource that doesn't exist, or an environment whose namespace doesn't exist. The outcome is the same: the deployment fails and creates nothing. One outcome differs on purpose: enforce accepts `extension kubernetes` resources only in the namespace of an environment the deployment declares or references, so it rejects a template of only Kubernetes resources that Off and DryRun deploy. Add the environment, or an application that references it, to the template.

### Target cluster prerequisites under component authorization

With `global.targetCluster.enabled=true` and `global.rbac.enabled=true`, only UCP's [credential broker](../../docs/architecture/ucp.md#kubernetes-tokens-and-remote-targets) reads the target kubeconfig. This also requires `de.internalAuth.enabled=true`; the chart fails to render without it, because an engine without the broker client would deploy to the control-plane cluster. Applications RP, Dynamic RP and the Deployment Engine deploy with short-lived tokens that the broker requests on the target cluster: for the shared `radius-recipe` service account in `global.targetCluster.identityNamespace` (the release namespace when empty), and for each environment's template service account in `global.rbac.identities.templateNamespace` (`radius-deployers` by default). Internal authorization grants users no Kubernetes RBAC; it needs only the objects below on the target.

When UCP starts in enforce, and again before it issues a target token, it prepares the target cluster through the kubeconfig after it proves that the target is not the control-plane cluster:

- It creates, when the kubeconfig may, the `identityNamespace` namespace, service account `radius-recipe` there, ClusterRoleBinding `radius-recipe-<recipeClusterRole>` (`radius-recipe-cluster-admin` by default) and ClusterRole `radius-template` from the same rules as the control-plane cluster, including `templateAdditionalRules`. It binds `radius-recipe` only if this installation created that service account, and it updates an existing binding only if it carries `app.kubernetes.io/managed-by: ucp`. It updates the rules of `radius-template` only if this installation created it; it records that with annotation `radius.dev/template-install`. Installations that share a target share that ClusterRole, so give them the same template rules: when its rules differ from another installation's, UCP doesn't change them and reports the role missing with this installation's rules. It never creates the ClusterRole named by `recipeClusterRole`.
- It records what it creates. The service account gets annotation `radius.dev/recipe-install`, and each recipe binding gets `radius.dev/recipe-subject-<install>` naming the subject this installation added. `<install>` is derived from the control-plane cluster and release namespace, so installations sharing a target don't claim each other's objects. After `recipeClusterRole` or `identityNamespace` changes, UCP removes only the subject it recorded from its other recipe bindings, deletes a binding left without subjects, and deletes the previous `radius-recipe` service account if this installation created it. It never removes an unrecorded subject or deletes a service account an operator or another installation created, and it never deletes the previous identity namespace: delete that namespace yourself once nothing uses it. UCP repeats this cleanup every 10 minutes, so a grant an old UCP pod recreates during a rollout is removed again. Deleting the previous service account invalidates tokens already issued for it.
- A kubeconfig that may not list ClusterRoleBindings skips the cleanup when it also may not create them, as with the manifest below: it could not have created a grant. One that may create them but not list them is reported as missing `list clusterrolebindings`, because it could hold grants it can't find. A binding the kubeconfig may not update or delete is reported, and UCP doesn't grant the current subject until that grant is removed. Listing is also required when this installation created the current `radius-recipe` service account, because it may have bound it before the kubeconfig was narrowed. If you narrow the kubeconfig and change `identityNamespace` at the same time, UCP can't find the old grant: it stays bound to the previous service account, for which UCP no longer issues tokens, until you delete it.
- It reads each of those objects, and reports a read the kubeconfig may not make as a missing permission, such as `get serviceaccounts radius-recipe in namespace radius-system`, rather than assuming the object exists. An existing binding is accepted under any labels if it binds `radius-recipe` to `recipeClusterRole`. UCP also accepts ClusterRoleBinding `radius-recipe`, which earlier versions of this README described, if it binds `radius-recipe` to `recipeClusterRole` and the kubeconfig may `get clusterrolebindings radius-recipe`. UCP never modifies it.
- It checks each permission the kubeconfig needs with a SelfSubjectAccessReview: `create serviceaccounts/token radius-recipe` in `identityNamespace`; `create serviceaccounts/token` and `get`, `list`, `create` and `delete serviceaccounts` in the template namespace; `get`, `list`, `create`, `update` and `delete rolebindings`; `bind clusterroles radius-template`; and `get`, `create` and `update namespaces`.

Until the target is ready, token and namespace requests fail with HTTP 503 and error code `TargetClusterNotReady` instead of a generic 500. The message names each object UCP could not create and each permission as `<verb> <resource>[.<group>] [<name>] [in namespace <namespace>]`, and UCP logs the same. UCP keeps a successful check and repeats a failed one after 10 seconds, so fixing RBAC on the target takes effect without a restart. A kubeconfig with `cluster-admin` on the target needs no manual step. A narrower kubeconfig cannot create ClusterRole `radius-template` or bind `cluster-admin` unless it holds those permissions, so apply the manifest below for it.

To migrate an existing DryRun target-cluster install, reinstall with `global.rbac.dryRun=false`, `global.rbac.enabled=true`, `de.internalAuth.enabled=true` and the latch token, as in [Resuming Enforce after Off or DryRun](#resuming-enforce-after-off-or-dryrun). An installed Off release cannot switch to DryRun or Enforce, as described above. Moving back to `off` mounts the kubeconfig into the resource providers and the engine again and restores direct-kubeconfig behavior; the objects UCP created on the target stay and are unused.

Through the kubeconfig, UCP manages the rest on the target, as it does in-cluster:

- It creates the template namespace if it is missing, each environment's `radius-template-<hash>` service account there, and RoleBinding `radius-template` in the environment and application namespaces Radius created for that environment. Radius never creates an environment. When a legacy Applications.Core environment is written, Radius creates its namespace if it is missing, as it does without component authorization. A Radius.Core environment, which `rad init` creates, never has its namespace created. The namespace must already exist with its `radius-template` RoleBinding, and Radius rejects the environment when either is missing. A periodic sweep deletes a deleted environment's service account and bindings, so removal is eventual.
- Applications RP asks UCP to create or validate environment and application namespaces, so they are created on the target, and records the UID of each namespace created for an application.
- UCP compares the target's `kube-system` Namespace UID with the control-plane cluster's and refuses a kubeconfig that reaches the control-plane cluster.

Radius never binds a namespace it did not create for that environment, including a pre-existing environment namespace such as `default`, a pre-existing `<environment namespace>-<application>` namespace, the namespace of an environment created before enforce was enabled, or one that was deleted and recreated (it has a new UID). Deployments there fail with `Forbidden` until you create RoleBinding `radius-template` from ClusterRole `radius-template` to the environment's service account, as in [Namespaces Radius did not create](#namespaces-radius-did-not-create). A namespace another environment uses is rejected. Find an environment's service account with `kubectl get serviceaccounts -n radius-deployers -o custom-columns=NAME:.metadata.name,ENVIRONMENT:.metadata.annotations.radius\.dev/environment`. With a target cluster, gateway hostname discovery is skipped, so set `rp.publicEndpointOverride` or give each gateway a hostname.

The following manifest creates the same objects for a kubeconfig that may not and matches the chart defaults. Replace `radius-system` if you set `identityNamespace`, `radius-deployers` if you set `templateNamespace`, and the `User` subject with the kubeconfig's identity (for example a `ServiceAccount` or `Group`). Add any `global.rbac.identities.templateAdditionalRules` to the `radius-template` ClusterRole, and if you changed `global.rbac.identities.recipeClusterRole` from `cluster-admin`, bind `radius-recipe` to that role in ClusterRoleBinding `radius-recipe-<recipeClusterRole>` and use both names in the kubeconfig's `get` rules:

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

Tokens last until the operation record expires, at most one hour by default and at least 10 minutes. Revoking the Radius operation or its approval does not invalidate a Kubernetes token that was already issued; it stays valid until it expires. Deleting the service account invalidates every token issued for it. Removing a RoleBinding or ClusterRoleBinding removes its permissions from later requests, including requests made with tokens already issued. With authorization off or `global.rbac.dryRun=true`, nothing changes: the kubeconfig is mounted into the resource providers and the engine as before, and these objects are not used.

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

`global.rbac.namespaceMappings` is the administrator-owned upper bound on controller (GitOps) execution. Each key is a source Kubernetes namespace, and each value has a required positive integer `revision` and lists the Radius resource-group IDs and exact environment IDs its `DeploymentTemplate`s may target. A namespace without an entry gets no controller authority, and controller authority never requires user-facing role assignments. Only administrators should be able to change these values or the rendered ConfigMaps.

Enforce is deny-by-default: before switching to Enforce, run DryRun, review its would-deny logs and add a mapping for every namespace that holds `DeploymentTemplate`s. Flux GitOps in Enforce also needs a [GitOps source](#controller-gitops-sources) registration. An Off installation reaches DryRun only through a purge and a fresh install; see [changing the authorization mode](#changing-the-authorization-mode-or-upgrading-from-an-mtls-build). See [moving controller namespaces to Enforce](../../docs/architecture/controller.md#moving-controller-namespaces-to-enforce).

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
          - /planes/radius/local/resourceGroups/team-a/providers/Applications.Core/environments/prod
```

Increment an entry's `revision` with every change to it; deleting the entry or lowering its revision makes the configuration stale. `rad upgrade kubernetes` merges new values into the stored release values by default, so an omitted list keeps its old targets. A plain `helm upgrade` does not reuse stored values: pass your complete values file, or add `--reuse-values`. A values file that holds only the withdrawal drops every other override, including `global.rbac.enabled` (rendering the mode off) and the other namespaces' entries (making the configuration stale). To withdraw a namespace's authority, raise its revision and clear both lists explicitly: `team-a: {revision: 2, resourceGroups: [], environments: []}` in a values file, or with `rad upgrade kubernetes`, `--set global.rbac.namespaceMappings.team-a.revision=2,global.rbac.namespaceMappings.team-a.resourceGroups=null,global.rbac.namespaceMappings.team-a.environments=null`. If a revision was already published with the old targets, publish the intended lists at a higher revision. The values schema rejects an entry without a positive integer `revision` or with unknown fields.

When the authorization mode is not off, the chart renders the same mapping into the UCP and controller configs, adds a `checksum/namespace-mappings` pod annotation so a mapping-only upgrade restarts both, and grants UCP `get` on namespaces and `DeploymentTemplate`s; with the mode off, it renders none of these. A UCP whose mapping is older than, or conflicts with, the published one keeps controller authority unavailable and never republishes it. UCP publishes the first mapping state at startup, even if deployments already ran; if that state is later lost from the database, controller authority stays unavailable rather than republishing a possibly stale mapping ([#14239](https://github.com/radius-project/radius/issues/14239)). See the [UCP controller host](../../docs/architecture/controller.md#ucp-controller-host) for publication and current limits.

### Controller GitOps sources

`global.rbac.gitopsSources` lists the Flux `GitRepository` objects that the controller may process in Enforce. Each entry names the repository by namespace and name, pins its URL, requires a positive integer `revision` and lists the namespaces whose `DeploymentTemplate`s the repository's `radius-gitops-config.yaml` may create or update. Each destination also needs a `namespaceMappings` entry, and neither the source nor a destination may be the release namespace.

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

In Enforce, the controller rejects an unregistered repository, a URL that differs from the registration (the path must match exactly, including any `.git`), a repository that uses `spec.include` and an artifact that is not `Ready` for the current generation before it fetches the artifact. It rejects a whole revision, with no partial apply, when any entry targets a namespace that is not a destination, is unmapped or is the release namespace, or when a Bicep file reads a file outside the artifact or names a module, import or extension path with an escape sequence or interpolation. Enforce never prunes: removing a template from the config, a source or a destination stops future Flux writes but never deletes existing templates or resources. Anyone who can push to a registered repository, or edit the `GitRepository`, is trusted for its destinations, so restrict those permissions to administrators and the Flux source-controller. Increment `revision` on every change to an entry.

When the authorization mode is not off, the chart renders the sources into the controller config only and adds a `checksum/gitops-sources` pod annotation so a source-only upgrade restarts the controller. The values schema and the controller reject entries without destinations, without a positive integer `revision` or with unknown fields; the controller also rejects duplicates and invalid names or URLs at startup. Off ignores the list and DryRun logs what Enforce would deny. See [Flux GitOps sources](../../docs/architecture/controller.md#flux-gitops-sources).

### Resuming Enforce after Off or DryRun

A UCP that ran Off or DryRun logs a latch token, and UCP in Enforce rejects execution requests until an operator confirms it. Stop every Off or DryRun UCP and wait for all work it forwarded to resource providers and workers to finish; stopping UCP does not retract already-dispatched mutations. Revoke the resource providers' direct write access to the store and verify the revocation, then set `ucp.executionModeFence.confirmNonEnforceStopped` to the latest logged token in a supported change that switches to Enforce.

`rad install kubernetes` and `rad upgrade kubernetes` confirm the latch for you when the change puts UCP in Enforce and you did not set `ucp.executionModeFence.confirmNonEnforceStopped` in that command. After the release is applied, rad waits until the UCP rollout finishes and no pod of an earlier UCP rollout remains, including terminating pods. It then reads the latch from UCP's store and, if UCP is still latched, applies the release again with the current token, which restarts UCP. rad never prints the token. Automatic confirmation trusts that work an Off or DryRun UCP already dispatched, and writes the resource providers made directly to the store, stopped when the old UCP pods did; if you cannot rely on that, wait for that work to finish before switching, or pass the token yourself once it has. A value you set wins. rad cannot read the latch when UCP stores its data in PostgreSQL (`database.enabled`), so confirm by hand in that case.

The token is not proof of backend isolation. UCP also requires the live [provider revocation check](#store-queue-and-database-isolation) to pass before starting or reusing an enforce epoch; until it does, execution mutation APIs return `503 AuthorizationUnavailable` even with a correct confirmation token. `GET /status` remains available for inspection.

### Dynamic RP resource type ownership

When `global.rbac.enabled` is set, UCP lets Dynamic RP persist only the resource types it owns. In DryRun, Dynamic RP keeps its direct store. Dynamic RP always owns the `Radius.AI`, `Radius.Compute`, `Radius.Data`, `Radius.Messaging`, `Radius.Security` and `Radius.Storage` namespaces.

Dynamic RP also owns each resource type registered in UCP for it, such as one created with `rad resource-type create` after install. On each request UCP checks that the type's record exists and its provider's `global` location lists it without an address, the same rule it uses to route requests to Dynamic RP. A new type works once registered, with no Helm upgrade or UCP restart; deleting the registration or giving the provider an explicit address ends ownership within about 10 seconds. A registration never takes a type from another component: types in namespaces another component owns, or in `System.*`, `Microsoft.*` and `AWS.*`, stay with their owner or unowned. UCP fails closed for an unregistered type.

`dynamicrp.ownedResourceTypes` remains for compatibility. It gives Dynamic RP exact types, registered or not; types registered through UCP no longer need it:

```bash
rad install kubernetes \
  --set global.rbac.enabled=true \
  --set 'dynamicrp.ownedResourceTypes={Contoso.Example/widgets}'
```

The list accepts exact types only, not namespaces or wildcards, and cannot name a type that another component owns, a type in the `System.*`, `Microsoft.*` or `AWS.*` namespaces, or the same type twice. Changing the list rolls the UCP pods so the change takes effect. The setting has no effect when authorization is off.

### Store, queue and database isolation

When `global.rbac.enabled` is set, Applications RP and Dynamic RP hold no store or database credentials. They reach their data through UCP's internal listener, which the chart sets in `ucp.dataAccessEndpoint`, and UCP's configuration names each provider's store in `dataAccess.backends` and queue in `dataAccessQueues`. The providers' service accounts keep only `get`, `list`, `update` and `delete` on `queuemessages` and lose access to `ucp.dev` `resources`. Synchronous writes that have no execution record, such as `Applications.Core` application and environment PUTs, are denied. In DryRun they keep their own stores, queues and database credentials, because DryRun issues no execution records for them to hold. [Provider data access and backend isolation](../../docs/architecture/ucp.md#provider-data-access-and-backend-isolation) describes the design and its remaining gaps.

With `database.enabled`, UCP, Applications RP and Dynamic RP each have their own PostgreSQL role and database. In Enforce, each role also has its own password Secret (`database-ucp`, `database-applications-rp` and `database-dynamic-rp`, key `password`), and `database-secret` holds only the superuser credential. In off and DryRun, every role keeps the shared `database-secret` password that earlier charts used, so rolling back to such a chart keeps database access. To roll back from Enforce, first upgrade with authorization off, which restores the shared password, and then roll back. Each role can use only its own database's `resources` rows, and the superuser owns each database and its `public` schema, so a component role cannot drop them. An upgrade keeps existing passwords, and the database pod reconciles roles on every start. In Enforce, the database pod sets the `applications_rp` and `dynamic_rp` roles to `NOLOGIN` and ends their sessions, and grants the `ucp` role row access to their databases so UCP's data-access service can serve them without the provider Secrets; off and DryRun restore the provider logins and remove that `ucp` access. Switching modes restarts the database pod. UCP's `providerRevocation` configuration and its SubjectAccessReview permission let it confirm that revocation before it activates Enforce.

Applications RP and Dynamic RP keep cluster-wide Secret access in every mode, so recipes that read or list Secrets work as before. Outside off mode, on Kubernetes 1.30 and later, the `radius-control-plane-secrets` ValidatingAdmissionPolicy stops them from creating, updating or deleting the Radius control-plane Secrets, and from creating or updating service-account-token Secrets, in the release namespace and `radius-system` (deny in Enforce, warn and audit in DryRun); they can still get and list them. The `radius-control-plane-objects` policy limits their other writes there to Secrets, Terraform lock Leases (`lock-tfstate-*`), `ucp.dev` objects and the `radius-sha256-migration` status ConfigMap, and blocks all of their writes in the template namespace, `kube-system`, `kube-public`, `kube-node-lease` and `global.rbac.admission.protectedNamespaces` (`cert-manager` by default). Add any other privileged controller's namespace, such as `flux-system`; setting the list replaces the default, so keep `cert-manager`, for example `--set 'global.rbac.admission.protectedNamespaces={cert-manager,flux-system}'`. In Enforce, the encryption-key rotation CronJob runs as its own `radius-key-rotation` ServiceAccount; otherwise it runs as `dynamic-rp`, so in DryRun its key writes produce policy warnings and audit entries.

An external PostgreSQL server (`database.external.host`), with password or Azure Entra sign-in, is supported in off and DryRun. Rendering fails in Enforce, because the chart cannot give each component its own credentials or revoke provider logins on a server it does not manage.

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

### Dashboard access

The dashboard signs users in as a Backstage guest without credentials and sends
every Radius API request through its Kubernetes proxy as the `dashboard`
ServiceAccount, in every authorization mode. Anyone who can reach the dashboard
can therefore act with that ServiceAccount's permissions, until the dashboard
supports real user sign-in
([radius-project/dashboard#492](https://github.com/radius-project/dashboard/issues/492)).
The chart limits that exposure:

- The `dashboard` ClusterRole grants only `get` and `list` on the `radius`
  plane, plus `create` on `planes/local`, which the application graph's `POST`
  needs. Kubernetes cannot scope `create` to one action, so it also allows other
  `POST` actions on the plane, but no resource writes or deletes.
- The dashboard runs with `NODE_ENV=production` (`dashboard.nodeEnv`).
  `dashboard.guestSignIn` (default `true`) sets Backstage's
  `auth.providers.guest.dangerouslyAllowOutsideDevelopment` so guest sign-in
  keeps working; set it to `false` to turn guest sign-in off.
- The `dashboard` NetworkPolicy, enabled by default with
  `dashboard.networkPolicy.enabled`, denies all pod-network ingress to the
  dashboard, independently of `networkPolicies.enabled`. `rad dashboard` and
  `kubectl port-forward` still work because the kubelet delivers port-forwarded
  traffic inside the pod's network namespace. To serve the dashboard through an
  ingress controller, list its pods in `dashboard.networkPolicy.ingressFrom`:

```console
rad install kubernetes \
  --set 'dashboard.networkPolicy.ingressFrom[0].namespaceSelector.matchLabels.kubernetes\.io/metadata\.name=ingress-nginx'
```

As with the other policies, enforcement requires a CNI that implements
NetworkPolicy.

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
