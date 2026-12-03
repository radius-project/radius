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

### Upgrading with component authorization settings

The v0.62.0 chart described `global.rbac.enabled` and `global.rbac.dryRun` as reserved settings with no runtime effect. In this chart, setting either one to `true` creates cert-manager Issuers and Certificates, so an upgrade that retains either setting now requires cert-manager v1.20.0 or later. With both settings `false` (the default), the chart does not create these resources and does not require cert-manager.

`rad install kubernetes` and `rad upgrade kubernetes` manage this prerequisite when a non-off mode is selected, including when upgrade reuses saved values. A plain `helm install` or `helm upgrade` does not install cert-manager: install a supported cert-manager, including its CRDs, and wait for its controller and webhook to be ready before applying the Radius chart with either setting enabled. Otherwise the upgrade fails because the cert-manager resource types are missing. See [cert-manager installation troubleshooting](../../docs/contributing/contributing-code/contributing-code-control-plane/troubleshooting-installation.md#cert-manager) for supported versions and ownership rules.

With either setting enabled and the default `radius` TLS provider, ucp, applications-rp, and dynamic-rp also mount their `<component>-spiffe` server certificate Secret at `/var/run/radius/spiffe`, and ucp, applications-rp, dynamic-rp, and controller mount public `ca.crt` (from Secret `radius-ca` by default, or ConfigMap `radius-mtls-ca` with BYO issuance) at `/var/run/radius/ca` as their Radius CA bundle. The engine mounts its own `bicep-de-spiffe` Secret and the public CA only when `de.internalAuth.enabled=true`. These are required volumes, so pods wait until cert-manager has issued them. See [server certificate troubleshooting](../../docs/contributing/contributing-code/contributing-code-control-plane/troubleshooting-installation.md#server-certificates-and-the-radius-ca-bundle).

Pre-release builds that authenticated internal calls with client certificates cannot call components that use ServiceAccount tokens, in either direction. To move an installation with either setting enabled across that change, or to roll back across it, first upgrade with both settings `false` on the current chart, then change the chart version, then re-enable the setting. If `de.internalAuth.enabled` is `true`, set it to `false` in the same upgrade, because the engine gate requires an enabled authorization setting, and turn it back on after re-enabling authorization. With both settings `false`, components use the Kubernetes API connection and plain HTTP, so old and new pods interoperate during the rollout.

Omit `global.rbac.spiffe.trustDomain` to use `radius.internal`; an explicit empty string or number is invalid for managed TLS. Changing the domain on an enabled installation reissues the managed server certificates and restarts the matching callers, including the engine when enabled, because callers read the expected server identity only at startup. Internal calls fail until cert-manager has issued the new certificates and every caller has restarted. Change it in a maintenance window, or upgrade with both settings `false`, change the domain, then re-enable. If `de.internalAuth.enabled` is `true`, set it to `false` in the same upgrade, because the engine gate requires an enabled authorization setting, and turn it back on after re-enabling authorization.

In the default `global.rbac.certificates.mode=selfSigned`, the chart issues UCP's aggregated API certificate from `radius-apiserver-issuer`, with its own CA, `radius-apiserver-ca`; cert-manager's default approver approves requests for both Radius issuers. The APIService takes its `caBundle` from `ca.crt` of the `radius-apiserver-ca` Secret, the self-signed CA certificate, through cert-manager's cainjector, so the API server follows each renewal of that CA without `rad` or Helm running. The cainjector must run with APIService injection enabled, watch the Radius namespace, and be allowed to update APIServices. `rad` checks the cainjector Deployment's flags, but it writes the current `caBundle` itself, so it cannot prove that cainjector updates the APIService. If cainjector cannot, the APIService keeps the earlier CA certificate after cert-manager renews `radius-apiserver-ca`, which works until that certificate expires, because the renewal keeps the key; check that the `caBundle` changes after a renewal with `kubectl get apiservice v1alpha3.api.ucp.dev -o yaml`. Only while UCP moves from an earlier CA does the APIService trust the `radius-apiserver-trust` Secret instead, as shown below. No Radius component trusts `radius-apiserver-ca`. The chart and `rad` use an existing `radius-apiserver-ca` Secret only when its `radapp.io/release-name` and `radapp.io/release-namespace` annotations name this release; otherwise the install or upgrade fails without changing the APIService.

With `caSecret`, set `global.rbac.certificates.caSecret` to an operator-owned `kubernetes.io/tls` signing Secret in the release namespace. Its `tls.crt` contains the dedicated intermediate followed by its chain and `tls.key` holds the matching key. Separate namespaced issuers reference it for the receiver and aggregation profiles. The chart neither creates this Secret nor mounts it in workloads. With `issuerRef`, set `global.rbac.certificates.issuerRef` to a `cert-manager.io` Issuer in the release namespace or a ClusterIssuer; the signing key stays with that issuer. A connected render checks that the issuer exists, is not being deleted, and is Ready at its current generation. Readiness does not prove which requests it approves.

For `issuerRef`, the operator must restrict approval on the selected issuer to the **actual CertificateRequest namespace** of the Radius release and exactly one allowed receiver URI, `spiffe://<trust-domain>/ns/<release-namespace>/sa/<receiver>`, or the aggregation DNS name `ucp.<release-namespace>.svc`. Reject extra identities and requests from other namespaces even when their requested SAN names the Radius namespace. No other approval path on that CA may grant these identities. Radius does not install or verify an external approver.

With either TLS provider, do not reuse the `caSecret` signing Secret as an active `global.rootCA.secretName` or `global.targetCluster.secretName`. The chart rejects those combinations because the workloads would mount the signing key. Both BYO modes also reserve `radius-apiserver-trust` for the aggregation CA; use separate Secrets for outbound trust, the target kubeconfig, and registry credentials.

For both BYO modes, `global.rbac.certificates.caBundle` is exactly one public PEM certificate: the dedicated signing CA, not the organization root, its whole chain, or a private key. In `caSecret` mode, a connected render checks that this certificate matches the first certificate in the signing Secret's `tls.crt`, ignoring PEM wrapping. An offline render or a missing Secret skips this comparison. The chart uses `radius-mtls-ca` only for Radius-managed component TLS. For aggregation, cainjector uses only `ca.crt` of the kept public Secret `radius-apiserver-trust` with either provider. Never replace or delete a mode-annotated trust Secret using the self-signed overlap procedure below. The chart does not verify the signing key or the issuer's ability to issue both profiles. Ordinary `rad` staging does not bootstrap BYO trust or migrate the CA, issuer or mode.

After a failed BYO workload upgrade, `rad` permits a retry or rollback only when the certificate settings, rendered public trust, APIService trust and cert-manager issuers in every newer attempt match the last deployed revision and the target. A new cert-manager object is allowed only when it is a chart receiver certificate, such as `bicep-de-spiffe` when `de.internalAuth.enabled` is turned on, issued like the receiver certificates already deployed. A pending operation or a changed issuer or CA still requires operator recovery; do not delete release history or public pins to bypass the check.

`rad upgrade kubernetes` and `rad install kubernetes --reinstall` can confirm an established BYO selection with `--ca-secret`, `--ca-cert` and `--ca-key`, or `--cert-issuer` and its public `--ca-bundle`. Omitting those flags preserves the installed selection. The CLI validates the dedicated CA, the supplied signing chain and the key when available. It never writes a private key to Helm history. An imported signing Secret is create-only and retained outside Helm ownership. Use the certificate lifecycle to bootstrap or change BYO trust; ordinary staging cannot do that.

`global.rbac.tls.provider=external` uses HTTP for internal component calls under operator-provided encryption. Both providers use the same receiver-scoped ServiceAccount tokens and caller checks; external components do not mount or read internal certificate Secrets or the Radius CA bundle. UCP's independent aggregated API TLS remains enabled and still requires cert-manager. The Helm key is `global.rbac.tls.provider`; it renders the runtime configuration field `authorization.tlsProvider` only for `external`, because omission means `radius` and older images reject unknown fields. Unknown providers, the retired `global.rbac.mtls` settings, and the unsupported Helm alias `global.rbac.tlsProvider` fail rendering rather than silently selecting Radius TLS.

### Changing the authorization mode or upgrading from an mTLS build

Turning authorization on or off, and upgrading from an edge build that authenticated components with client certificates, changes how every component authenticates. Helm rolls ucp, applications-rp, dynamic-rp, and the controller one at a time, so for about the time the rollout takes, calls between an old and a new pod fail TLS verification or authentication and return errors. Radius does not fall back to weaker authentication to avoid this window. Plan these changes for a maintenance window:

1. Pause deployments that call Radius, such as `rad deploy` pipelines.
1. Run `rad upgrade kubernetes` with the new settings, or `rad rollback kubernetes` to return to an earlier revision. To turn authorization off while `de.internalAuth.enabled` is `true`, set `de.internalAuth.enabled=false` in the same upgrade; otherwise rendering fails. The following staging and cleanup behavior applies to `selfSigned` issuance only. The command waits for the Radius workloads and, when authorization is on, points the APIService at `radius-apiserver-ca`. When authorization turns on, it first applies the `radius-apiserver-ca` Certificate and its Issuers with the release's Helm ownership metadata, waits for cert-manager to issue the CA, and trusts it alongside the earlier UCP CA before Helm reissues UCP's certificate, so the API server can reach UCP throughout. It keeps any earlier UCP CA trusted through the `radius-apiserver-trust` Secret until every UCP pod serves a certificate from `radius-apiserver-ca`, and waits for the `v1alpha3.api.ucp.dev` APIService to have its CA bundle and become Available. It fails with diagnostics if any of these does not happen. When authorization turns off, it first applies the `ucp-cert` Secret that the off release uses, trusts its CA alongside `radius-apiserver-ca`, and waits until every UCP pod serves it, so the `ucp-ca` `caBundle` that Helm then applies matches what UCP serves. After Helm, it removes the `cert-manager.io/inject-ca-from-secret` annotation it set, sets the `caBundle` to the `ucp-cert` CA alone, and deletes the `radius-apiserver-ca`, `ucp-apiserver-tls` and `radius-apiserver-trust` Secrets, which the off release no longer uses, but only when `rad` owns them and they are unchanged since it read them; otherwise it leaves them and prints a warning.
1. Retry any deployment that failed during the window.

A plain `helm upgrade --wait` waits only for the workloads; check the APIService with `kubectl get apiservice v1alpha3.api.ucp.dev` before resuming.

#### SelfSigned only: plain Helm overlap and cleanup

These steps apply only to `global.rbac.certificates.mode=selfSigned`. In `caSecret` and `issuerRef` modes, `radius-apiserver-trust` is the permanent aggregation trust source. Do not replace or delete it.

If a previous release kept a `radius-apiserver-trust` Secret marked `selfSigned`, a connected render requires the `radius-apiserver-ca` signer to have the same subject and public key. A renewed certificate can have a different serial number and expiry. `rad` permits reinstall with an expired signer only when its private key still matches that pinned identity, and waits for cert-manager to renew it. The APIService bundle may contain the expired CA until renewal, but it is never valid for TLS and `rad` never treats it as a current CA. If the signer is missing, restore it from backup. Preserve pins owned by other releases. If the namespace contains a `radius-ca-rotation` journal, finish the certificate lifecycle before running Helm, even when turning authorization off.

With selfSigned issuance and authorization on, a fresh plain Helm install needs no extra step. The plain-Helm steps below apply only to a release that plain Helm installed and upgraded. For a release that `rad` installed or last upgraded, use `rad upgrade kubernetes`: `rad` runs Helm, and makes its own changes, with server-side apply field manager `rad`, so a plain `helm upgrade` of that release fails with conflicts against field manager `rad`.

When upgrading from authorization off with plain Helm, keep the Helm-generated `ucp-ca` trusted while UCP rolls. Put only public CA certificates in the trust Secret, never the `ca.crt` of `ucp-apiserver-tls`. The chart and `rad` use the Secret only when its annotations name the release, `radius` in `radius-system` below:

```bash
kubectl get apiservice v1alpha3.api.ucp.dev -o jsonpath='{.spec.caBundle}' | base64 -d > ca.crt
kubectl create secret generic radius-apiserver-trust -n radius-system --from-file=ca.crt
kubectl annotate secret radius-apiserver-trust -n radius-system cert-manager.io/allow-direct-injection=true \
  radapp.io/release-name=radius radapp.io/release-namespace=radius-system
```

Save the release's values to a file, edit it to the new settings, and pass it with `-f` to every `helm upgrade` below. Do not use `--reuse-values`: it takes the values of the last deployed revision, so after a failed upgrade a retry drops the settings that the failed upgrade added. If an earlier attempt failed, find the last `deployed` revision with `helm history radius -n radius-system` and add `--revision` with its number:

```bash
helm get values radius -n radius-system -o yaml > radius-values.yaml
```

The commands below use the published chart, `oci://ghcr.io/radius-project/helm-chart/radius`; replace `<version>` with the chart version you upgrade to. Use `deploy/Chart` instead only from a source checkout of that version: it is the source chart, whose `appVersion` is `edge`, and `helm get values` returns only the values you set, so upgrading a published-chart release with it moves Radius to `edge` images.

Then run `helm upgrade radius oci://ghcr.io/radius-project/helm-chart/radius --version <version> -n radius-system -f radius-values.yaml`. UCP serves its new certificate only after cert-manager issues `radius-apiserver-ca`, and the `radius-api-readiness` post-upgrade hook fails the revision if the API server still cannot reach UCP, so append the `tls.crt` of `radius-apiserver-ca` to the Secret's `ca.crt` while Helm waits. In a second terminal, as soon as `helm upgrade` starts, run:

```bash
until kubectl get secret radius-apiserver-ca -n radius-system >/dev/null 2>&1; do sleep 2; done
kubectl get secret radius-apiserver-ca -n radius-system -o jsonpath='{.data.tls\.crt}' | base64 -d >> ca.crt
kubectl create secret generic radius-apiserver-trust -n radius-system --from-file=ca.crt --dry-run=client -o yaml | kubectl replace -f -
kubectl annotate secret radius-apiserver-trust -n radius-system cert-manager.io/allow-direct-injection=true \
  radapp.io/release-name=radius radapp.io/release-namespace=radius-system
```

If the hook fails anyway, run the same `helm upgrade` command again once the Secret holds both CAs. Then wait until the `ucp` Deployment has rolled out and the APIService reports `Available`. Delete the `radius-apiserver-trust` Secret and run `helm upgrade` again only if both commands succeed, so the APIService trusts only `radius-apiserver-ca` and follows its renewals:

```bash
kubectl rollout status deployment/ucp -n radius-system --timeout=5m &&
  kubectl wait --for=condition=Available apiservice/v1alpha3.api.ucp.dev --timeout=5m &&
  kubectl delete secret radius-apiserver-trust -n radius-system &&
  helm upgrade radius oci://ghcr.io/radius-project/helm-chart/radius --version <version> -n radius-system -f radius-values.yaml
```

With Helm 4 server-side apply, cainjector co-owns the APIService's `spec.caBundle`. If that last `helm upgrade` fails with a field-manager conflict on `caBundle`, retry only the upgrade with `--force-conflicts`:

```bash
helm upgrade radius oci://ghcr.io/radius-project/helm-chart/radius --version <version> -n radius-system -f radius-values.yaml --force-conflicts
```

A failed revision can leave objects that it created, such as the release's Certificates and Issuers. A later successful upgrade with the same chart adopts them. If you abandon the upgrade instead, find the failed revision and the last `deployed` revision with `helm history radius -n radius-system`, and save the kind, namespace and name of each object they declare. The manifests hold rendered Secret data, such as the private key of `ucp-cert`, so these commands keep only those fields, using [`yq`](https://github.com/mikefarah/yq), and never write the manifests to disk. Set `failed` and `deployed` to the two revision numbers, for example `failed=7 deployed=6`, then run:

```bash
for revision in "failed:$failed" "deployed:$deployed"; do
  if ! (set -o pipefail
    helm get manifest radius -n radius-system --revision "${revision#*:}" |
      yq -N 'select(.kind != null) | .kind + " " + (.metadata.namespace // "radius-system") + " " + .metadata.name' |
      LC_ALL=C sort > "${revision%%:*}.txt"); then
    echo "Could not list revision ${revision#*:}, so do not compare the revisions" >&2
    rm -f failed.txt deployed.txt
    break
  fi
done
```

If either revision fails to list, an empty or partial `deployed.txt` would make every object the release still uses look like a candidate, so the loop removes both files.

The failed revision may already have moved UCP to its new certificate and the APIService to `radius-apiserver-ca`, so restore the last `deployed` revision's workloads and APIService trust before you delete anything. Roll back to it, unless it is the first of these upgrades, which the next paragraph explains not to roll back to; in that case run the final `helm upgrade` above again instead. Then confirm that UCP rolled out and the APIService is `Available`:

```bash
helm rollback radius <deployed> -n radius-system --wait
kubectl rollout status deployment/ucp -n radius-system --timeout=5m &&
  kubectl wait --for=condition=Available apiservice/v1alpha3.api.ucp.dev --timeout=5m
```

Delete nothing until both checks succeed. The rollback removes objects of the failed revision that the `deployed` revision does not declare, unless they have `helm.sh/resource-policy: keep`. Any that remain are candidates: the objects in `failed.txt` that `deployed.txt` does not list, which `LC_ALL=C comm -23 failed.txt deployed.txt` prints as kind, namespace and name. Before you delete a candidate, print only its release annotations, never its data, using the candidate's namespace:

```bash
kubectl get <kind> <name> -n <namespace> \
  -o jsonpath='{.metadata.annotations.meta\.helm\.sh/release-name}{"\n"}{.metadata.annotations.meta\.helm\.sh/release-namespace}{"\n"}{.metadata.annotations.helm\.sh/resource-policy}{"\n"}'
```

Delete the candidate only if the first line is `radius`, the second is `radius-system`, and the third is not `keep`. Leave any object that fails these checks, because it belongs to another release or to you.

cainjector adds certificates to the `caBundle` but removes only expired ones, so skipping the second upgrade leaves `ucp-ca` trusted and stops the bundle from following renewals. With plain Helm, the API server cannot reach UCP from when UCP serves its new certificate until you append `radius-apiserver-ca`. `rad` does these steps itself and avoids that gap by issuing `radius-apiserver-ca` and trusting it before the Helm upgrade.

Do not `helm rollback` to the first of these upgrades. Helm recorded that revision's APIService with the `radius-apiserver-trust` Secret, which you have since deleted and which held only the earlier CA when Helm rendered it, so the rollback restores a `caBundle` that UCP may not serve. To return to that configuration, run `helm upgrade` with the target chart and your saved values instead, or, for a release that `rad` manages, use `rad rollback kubernetes`, which stages the CAs itself.

### Deployment Engine token authentication integration prerequisite

`de.internalAuth.enabled` defaults to `false` independently of the global authorization mode. Enabling it requires a non-default `de.image` or an explicit `de.tag`; global registry and tag overrides alone do not qualify. The operator must verify that the selected engine implements the token/server-TLS contract in [azure-octo/deployment-engine#714](https://github.com/azure-octo/deployment-engine/pull/714). Because the gate requires `global.rbac.enabled` or `global.rbac.dryRun`, disable it in the same upgrade that turns both off; otherwise rendering fails. This chart does not select or claim a compatible published default image. Image publication, a paired image reference, and composed live deployment verification remain integration prerequisites; source tests and chart rendering do not establish them.

Enabling the gate requires `global.rbac.dryRun=true` or `global.rbac.enabled=true`. The chart passes `RADIUS_INTERNAL_AUTH_MODE`, `RADIUS_INTERNAL_AUTH_NAMESPACE`, and `RADIUS_INTERNAL_TLS_PROVIDER` from the global mode, release namespace, and provider. Engine callbacks use `RADIUSBACKENDURL=https://ucp.<namespace>.svc:9444/apis/api.ucp.dev/v1alpha3` with the Radius provider, or the same URL with `http` for external. UCP routes engine requests to `https://bicep-de.<namespace>.svc:6443` or `http://bicep-de.<namespace>.svc:6443`, respectively. Port 6443 remains the engine's sole business listener.

Both providers project a 600-second token for the bare audience `ucp` into the engine at `/var/run/radius/tokens/ucp/token`, passed as `RADIUS_INTERNAL_AUTH_UCP_TOKEN_FILE`. UCP receives its own token with audience `bicep-de` at `/var/run/radius/tokens/bicep-de/token`; `routing.authenticateDeploymentEngine` enables the matching downstream transport. Each sender replaces any incoming Authorization header with the receiver's token. Kubernetes API access uses separate credentials: `RADIUS_INTERNAL_AUTH_API_SERVER` (`https://kubernetes.default.svc:443` unless `de.internalAuth.apiServer` names another https endpoint the API server certificate covers), `RADIUS_INTERNAL_AUTH_API_CA_FILE=/var/run/secrets/kubernetes.io/serviceaccount/ca.crt`, and `RADIUS_INTERNAL_AUTH_API_TOKEN_FILE=/var/run/secrets/kubernetes.io/serviceaccount/token`. The API token must not be used for engine/UCP business or proof requests.

For the Radius provider, the engine mounts only its own server certificate and key (`tls.crt`, `tls.key`) from the `bicep-de-spiffe` Secret at `/var/run/radius/spiffe`, and public `ca.crt` separately at `/var/run/radius/ca`. The chart sets `RADIUS_INTERNAL_TLS_CERTIFICATE_DIRECTORY`, `RADIUS_INTERNAL_TLS_CA_DIRECTORY`, and `RADIUS_INTERNAL_TLS_TRUST_DOMAIN` accordingly. Callers verify the dedicated CA and the receiver's exact URI-only SPIFFE identity, `spiffe://<trustDomain>/ns/<namespace>/sa/<receiver>`, without presenting client certificates. The external provider mounts neither internal certificate material nor the CA bundle. Neither provider falls back to the unauthenticated aggregation endpoint after failure. When signing keys are unavailable, DryRun logs the denial and serves the request without caller identity; Enforce returns 503. Managed TLS verification failures still fail closed.

The scoped mount does not establish Kubernetes Secret isolation: the engine ServiceAccount retains its existing `cluster-admin` binding for resource provisioning and can therefore read other component Secrets through the Kubernetes API. Restricting that provisioning authority is separate from this transport wiring.

When the gate is active, the chart removes the engine's legacy anonymous/plain-HTTP Prometheus scrape annotations. In Enforce mode, the engine accepts only the UCP ServiceAccount on `/metrics`; no supported Prometheus scrape identity exists. A token with audience `bicep-de` alone does not grant access. There is no anonymous health/metrics exception or second business listener. This layer does not configure proof observers or mint their tokens; authenticated observer integration and composed live evidence remain pending.

Without the opt-in, the engine mounts no internal component credentials and calls the aggregation endpoint on port 443: `https://ucp.<namespace>:443/apis/api.ucp.dev/v1alpha3` with authorization off, or `https://ucp.<namespace>.svc:443/apis/api.ucp.dev/v1alpha3` in DryRun or Enforce. Explicitly enabled `de.ucpMTLS.enabled` is rejected with a migration diagnostic, not silently disabled. Select a compatible image and migrate during a maintenance window, since changing the provider or gate rolls UCP and the engine separately. UCP verifies aggregation-proxy credentials before trusting forwarded user headers, while its headerless engine compatibility path remains open pending verified migration. A component's TLS identity is not an aggregation-proxy credential. These settings alone do not complete execution authorization.

### Upgrading the controller rollout strategy

The controller now uses `Recreate` to prevent old and new dispatchers from running concurrently during an upgrade. Existing installations, including v0.62.0, used the API-defaulted `RollingUpdate` strategy. Helm 4 server-side apply cannot remove those defaulted fields merely by applying `rollingUpdate: null`, so an unprepared upgrade fails with `rollingUpdate: Forbidden: may not be specified when strategy type is Recreate`.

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

| Service | Value | Port |
| --- | --- | --- |
| UCP | `ucp.profilerEnabled=true` | 6060 |
| Applications RP | `rp.profilerEnabled=true` | 6060 |
| Dynamic RP | `dynamicrp.profilerEnabled=true` | 6062 |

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
