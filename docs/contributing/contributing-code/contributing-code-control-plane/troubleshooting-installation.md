# Troubleshooting a Radius installation

This page explains some troubleshooting steps that can help you diagnose installation failures or crashes using a custom build of Radius.

## Verify all Radius pods are up and running

```bash
kubectl get pods -n radius-system
```

The installation includes UCP, Applications RP, Dynamic RP, Controller, Deployment Engine, and the PostgreSQL database. The exact pod names contain generated suffixes. Every pod should become `Running` or complete successfully; use `kubectl describe pod <pod-name> -n radius-system` for a pod that remains pending or repeatedly restarts.

## Examine logs

Read logs by deployment name instead of copying an ephemeral pod name:

```bash
kubectl logs deployment/ucp -n radius-system
kubectl logs deployment/applications-rp -n radius-system
kubectl logs deployment/dynamic-rp -n radius-system
kubectl logs deployment/controller -n radius-system
kubectl logs deployment/bicep-de -n radius-system
```

For a specific pod or container, use:

```bash
kubectl logs <pod-name> -n <namespace>
```

Logs with `severity` set to `error` or `warn` could point to why the pods are not in Running state.

Every `rad` CLI error includes a `traceId` that also appears in the control-plane logs. Search all Radius pod logs for that value:

```bash
kubectl logs -n radius-system -l app.kubernetes.io/part-of=radius --all-containers=true --prefix | grep <traceId>
```

See the [observability documentation](https://docs.radapp.io/guides/operations/control-plane/logs/) for more logging guidance.

## A chart download fails

`rad install kubernetes` and `rad upgrade kubernetes` download the Radius chart from `oci://ghcr.io/radius-project/helm-chart` and the Contour chart from `https://projectcontour.github.io/helm-charts`, unless you install from local charts. When authorization requires installing or upgrading cert-manager, they also download its chart from `https://charts.jetstack.io`. These downloads don't use the Helm repositories you added with `helm repo add` or their cached indexes, so you don't need to run `helm repo update` first, and a missing or broken repository in your Helm configuration doesn't affect them. The Radius chart download still uses your registry credentials from `helm registry login` or `docker login`.

Each request times out after 30 seconds. A download that fails with a temporary error, such as a timeout, a dropped connection, or an HTTP 408, 429, 500, 502, 503, or 504 response, is retried for up to 3 minutes, so it gives up within about 4 minutes. Each retry prints the error that caused it:

```text
Downloading the contour chart failed (attempt 1), retrying: Get "https://...": context deadline exceeded (Client.Timeout exceeded while awaiting headers)
```

GitHub release asset requests include a unique query value on each attempt to avoid cached redirects with expired download tokens (`618 jwt:expired`). An HTTP 618 response from a GitHub release asset is retried within the same limits. Other chart URLs, including signed CDN URLs, are not changed.

When the retries run out, or the error isn't temporary, the command stops with `error downloading helm chart from the registry` followed by the last error. A timeout or connection error means that the machine can't reach the chart host, so check its network, proxy, and firewall settings. A `401` or `403` response points at the registry credentials. For a `403` from `ghcr.io`, the command reports `received 403 unauthorized` instead and suggests running `docker logout ghcr.io`.

On a network that can't reach the chart hosts, download the charts on a machine that can, copy them over, and install from the local files. For the Contour chart, use the version that `ContourChartDefaultVersion` sets in [`pkg/cli/helm/contour.go`](../../../../pkg/cli/helm/contour.go):

```bash
helm pull contour --repo https://projectcontour.github.io/helm-charts --version <version>
rad install kubernetes --reinstall --contour-chart ./contour-<version>.tgz
```

An earlier attempt may have installed Radius before the Contour download failed, and without `--reinstall` the command then stops at `Found existing Radius installation` instead of installing Contour. `--reinstall` upgrades Radius, keeping the values you set before, and installs Contour, and on a cluster without Radius it installs as usual.

The command still downloads the Radius chart. To install Radius from a local chart as well, add `--chart` to it with the path of the Radius chart, such as `deploy/Chart` in your clone.

## The installation times out

`rad install kubernetes` waits for the control-plane resources to become ready and fails with an error like this if they do not:

```text
Error: failed to apply Radius Helm chart, err: failed to run Helm install, err: resource Deployment/radius-system/ucp not ready. status: InProgress, message: Available: 0/1
context deadline exceeded
```

The default budget is 10 minutes, which is ample for a typical install. A cold cluster has to pull every control-plane image before any deployment can become ready, so a slow or throttled network can exceed the default. Allow more time with `--timeout`:

```bash
rad install kubernetes --timeout 30m
```

`--timeout` accepts any Go duration (`30m`, `1h`). Negative values are rejected, and `0` means "use the default".

cert-manager has a separate, fixed 10-minute Helm timeout; `--timeout` does not extend it.

A timed-out install leaves a failed Helm release behind, and `rad install kubernetes` skips a cluster that already has a release. Retrying therefore needs `--reinstall`, otherwise the command reports `Found existing Radius installation` and exits without reapplying the chart:

```bash
rad install kubernetes --reinstall --timeout 30m
```

If the install still times out, check whether the pods are actually healthy using the steps above. Pods that are `Running` and `Ready` while the install reports a resource as `InProgress` point at the readiness watcher rather than your cluster — see [radius-project/radius#12975](https://github.com/radius-project/radius/issues/12975).

## Contour cannot use the Gateway API CRDs in the cluster

`rad install kubernetes` also installs Contour, which needs the Gateway API CRDs. When the cluster already has Gateway API CRDs from another installer, such as the Traefik chart that k3s and k3d install by default, Radius reuses them instead of letting Contour take them over. Before it changes the cluster, Radius checks that they serve the resource versions that Contour watches. The CRDs of k3s Traefik do not, so the command stops with a message like this one, and nothing is installed:

```text
Radius stopped before changing the cluster because Contour 1.32.0 cannot use the Gateway API CRDs in this cluster. Contour needs these resource versions:
  - tlsroutes.gateway.networking.k8s.io v1alpha2 (the CRD is not installed)
  - tcproutes.gateway.networking.k8s.io v1alpha2 (the CRD is not installed)
  - backendtlspolicies.gateway.networking.k8s.io v1alpha3 (the installed CRD serves v1)
```

Contour exits when it cannot watch one of these resources. To continue, either turn off the Contour features that use them, with the `--contour-set` value that the message suggests. Contour then ignores TLSRoute, TCPRoute, and BackendTLSPolicy resources, and `rad upgrade kubernetes` accepts the same value:

```bash
rad install kubernetes --contour-set "contour.extraArgs={--disable-feature=tlsroutes,--disable-feature=tcproutes,--disable-feature=backendtlspolicies}"
```

If you set the Contour arguments with `--contour-set-file`, Radius applies the file after every `--contour-set` value, so the message instead lists the `--disable-feature` entries to add to the list in the file, or tells you to replace the `--contour-set-file` flag with the suggested `--contour-set` value.

Or use a cluster without preinstalled Gateway API CRDs. For example, create the k3d cluster without Traefik:

```bash
k3d cluster create --k3s-arg "--disable=traefik@server:*"
```

Or keep Traefik as your ingress controller and install Radius without Contour. Radius gateways use Contour, so they do not work without it. If you use `rad init`, run this command first, and then run `rad init` again:

```bash
rad install kubernetes --skip-contour-install
```

k3s installs the Traefik CRDs in the background after the cluster starts. When `rad install kubernetes` runs right after the cluster is created, Radius logs `Waiting for k3s to finish installing the Traefik CRDs...` and waits up to three minutes, so that it checks the CRDs that the cluster ends up with. If k3s does not finish in time, the message says what Radius observed, for example that the pod of the k3s job restarted several times and is in `CrashLoopBackOff`, and shows the `kubectl` commands that list the pods of the job and show its logs. Radius does not wait, and logs a warning instead, when k3s cannot install the Traefik CRDs because a Gateway API CRD that they include belongs to something else, such as a `contour` release that an earlier Radius version installed, or when the k3s job finished but the `traefik-crd` release no longer exists, for example after `helm uninstall traefik-crd`.

If an earlier attempt failed while Helm installed Contour, the `contour` release in `radius-system` has a failed revision. Run `rad install kubernetes` again: after the same checks, Radius upgrades the failed release before it installs Radius. When Radius is already installed, the command prints the `rad install kubernetes --reinstall` command that repairs Contour. If the message instead says that the Gateway API CRDs have more than one owner, run the `kubectl annotate` command that it shows, and then run `rad install kubernetes` again.

When you pass `--context` (or the deprecated `--kubecontext`), the `kubectl` and `helm` commands in these messages name that context, so they act on the cluster that Radius checked even when the current context of your kubeconfig selects another one. Without `--context`, install and upgrade capture the current context before their first installation lookup and use that name throughout preflight, cert-manager, Radius, UCP trust, and Contour operations, including suggested recovery commands. Switching the current context does not change the target cluster of a running install or upgrade. If no named context is available, the in-cluster fallback remains available; the pending-release diagnostic tells you to explicitly select and verify the inspected cluster before running any suggested command.

## cert-manager

Radius authorization depends on [cert-manager](https://cert-manager.io/). `rad install kubernetes` and `rad upgrade kubernetes` only manage cert-manager when authorization is enabled, by passing exactly one of `--set global.rbac.dryRun=true` or `--set global.rbac.enabled=true`, or by reusing those values stored on the Radius release during upgrade or `--reinstall`. Current flags override stored values; `rad upgrade kubernetes --reset-values` discards stored values. With authorization off (the default), install and upgrade do not look for, install, or change cert-manager.

Authorization-enabled install and upgrade, and supported Off transitions or cleanup through install, upgrade and rollback, also require `create` on `pods/portforward` in `radius-system` (or the configured Radius namespace) for exact-Pod serving-certificate checks. If the API server rejects the tunnel, ask the cluster administrator to grant this permission to the CLI's Kubernetes identity. Check the selected context with `kubectl --context CONTEXT auth can-i create pods --subresource=portforward -n radius-system`, replacing `CONTEXT` and the namespace as needed. Port-forward access does not supply the missing production loaded-trust observations or enable CA rotation.

Before `rad` deletes a leftover Radius Secret that exists, it checks that no workload still uses it, which requires `list` on `pods`, `deployments`, `statefulsets`, `daemonsets`, `replicasets`, `jobs` and `cronjobs` in the Radius namespace. Without these permissions, `rad uninstall kubernetes` fails after Helm removes Radius and keeps the leftover Secrets; grant the permissions and run the command again.

Cert-manager preflight, certificate Secret operations, and Helm use the same CLI kubeconfig selection: merge the files in `KUBECONFIG`, or use `~/.kube/config` when it is unset, and honor the selected `--context`. Missing entries in a merged list are skipped; malformed configurations and unknown contexts fail explicitly rather than selecting a different cluster. Outside a pod, when the kubeconfig selects no cluster server, such as an empty file or one with no current context, cert-manager preflight and certificate Secret operations fail with a configuration error, while Helm falls back to `http://localhost:8080` and typically reports a connection error instead. Inside a pod, `rad` and Helm use the pod's service account in that case. This CLI behavior does not change server-side kubeconfig loading.

### Supported versions

`rad` installs a pinned cert-manager chart (`CertManagerChartDefaultVersion` in `pkg/cli/helm/cert_manager.go`, currently `v1.21.2`) from `https://charts.jetstack.io` as the Helm release `cert-manager` in the `cert-manager` namespace, with CRDs enabled. An existing cert-manager must be at least `CertManagerMinimumVersion` (currently `v1.20.0`). Both constants track the [cert-manager supported releases](https://cert-manager.io/docs/releases/).

### Existing cert-manager installations

`rad` detects cert-manager by the `certificates.cert-manager.io` CRD and a controller Deployment in any namespace labeled `app.kubernetes.io/name=cert-manager,app.kubernetes.io/component=controller`. It reads the version from the controller's `app.kubernetes.io/version` label, or from its image tag.

Before reusing an installation, `rad` checks that the controller and webhook Deployments have observed their current generation and have the desired updated and available replicas. If either is missing, scaled to zero, or not ready, repair cert-manager or wait for its rollout before retrying Radius.

| What `rad` finds                               | What `rad` does                                                            |
|------------------------------------------------|----------------------------------------------------------------------------|
| No CRD and no controller                       | Installs the pinned version and marks the release as owned by `rad`        |
| A supported version that `rad` did not install | Reuses it; never upgrades, modifies, or removes it                         |
| A version older than the minimum               | Stops before installing Radius and names the minimum version to upgrade to |
| The CRD without a controller (or the reverse)  | Fails; repair or remove the broken installation, then retry                |

### Ownership

`rad` marks a release it installed with the Helm release label `app.kubernetes.io/managed-by=rad`. Helm 4 (used by Radius) shows release labels in `helm get metadata cert-manager -n cert-manager`; Helm 3 does not. You can also inspect the Helm release Secrets:

```bash
kubectl get secret -n cert-manager -l owner=helm,name=cert-manager --show-labels
```

`rad` only upgrades a release it owns, and repairs an owned release that is not `deployed` or whose controller is missing, except while a Helm operation is pending. It never downgrades a release whose chart version is newer than its target pin: a healthy newer installation is reused, and an unhealthy newer installation must be repaired at its current version. Kubernetes API errors are reported rather than silently triggering a repair.

### Uninstall

`rad uninstall kubernetes` skips cert-manager releases it does not own. If an owned release's latest Helm revision is pending when `rad` plans the uninstall, it stops before removing any Helm release or deleting environments with `--purge`. `rad` checks again after each confirmation prompt, including the prompt to finish a previous uninstall, before deleting anything. `rad` removes only the cert-manager revision that the uninstall plan listed. It identifies that revision by its number and by the UID of the Secret in which Helm stores it, because Helm numbers revisions from 1 again after an uninstall and a fresh install. If the release changed to another revision or was replaced by another installation after the plan, `rad` keeps it and tells you to retry against the same kubeconfig context; when the change happens during the prompt, `rad` stops before removing anything. If the check after a `--purge` prompt fails for a release that the plan listed, `rad` stops before deleting environments; retry the uninstall. An owned release that the plan did not list, for example because the ownership check failed, is kept; rerun `rad uninstall kubernetes` to remove it. Follow the diagnostic to inspect the operation, then retry after it finishes. The suggested `helm` commands set `HELM_DRIVER=secret` and clear `HELM_KUBEAPISERVER`, which the `helm` CLI would otherwise apply over the API server of `--kube-context`. They use POSIX shell syntax and quoting; in PowerShell or `cmd.exe`, set `HELM_DRIVER` and clear `HELM_KUBEAPISERVER` first, omit that prefix, and quote the context name for that shell. Otherwise, removing the owned release also deletes the cert-manager CRDs and every Certificate, CertificateRequest, Issuer, ClusterIssuer, ACME Order, and ACME Challenge in the cluster because the chart is installed with `crds.keep=false`. To protect other workloads, `rad` first lists those resources and keeps cert-manager if any exist outside the Radius namespace (ClusterIssuers always count), if an Issuer or Certificate in the Radius namespace is not part of the Radius Helm release or has the `helm.sh/resource-policy: keep` annotation that made Helm leave it, if another resource there is not created, through a chain of controller references matched by kind and UID, by a Certificate of the Radius Helm release, or if ownership or resource checks fail. Missing resource types count as empty lists so an interrupted uninstall can be retried:

```text
Keeping cert-manager: other workloads use it (2 resources, e.g. my-app/Certificate/my-cert)
```

A cert-manager that `rad` did not install is never removed.

Older self-signed upgrades could leave the `radius-selfsigned-bootstrap` and `radius-apiserver-issuer` Issuers and the `radius-apiserver-ca` Certificate behind if they stopped before Helm adopted them. When an installed Off release kept a completed selfSigned bootstrap, turning authorization on again applies the rendered `radius-apiserver-issuer` Issuer and UCP serving Certificate with the release's Helm metadata so that Helm adopts them, and issues from the retained `radius-apiserver-ca`; it does not create new CAs. Otherwise, use the matching `rad uninstall kubernetes` cleanup inventory to inspect historical leftovers. Do not delete an object based on its name alone.

### Recovering from a partial install or uninstall

- **Controller strategy migration failed:** on reinstall or upgrade (including `--reset-values`), `rad` checks the selected chart and certificate settings, and for a dedicated CA or external issuer the UCP APIService ownership and rendered trust, before preparing dependencies. `--preflight-only` runs the same checks. If the controller migration then fails, `rad` has not imported a signing Secret, staged UCP trust, or applied the Radius release. Dependencies prepared earlier may remain. Resolve the reported controller error before retrying. A fresh install skips this migration. To check the full upgrade render without migrating or writing to the cluster, use `rad upgrade kubernetes --preflight-only` with the same chart and overrides. When cert-manager is not installed, preflight reports that the upgrade will install it and skips chart checks that need the cert-manager API; the upgrade repeats them after it installs cert-manager.
- **Rollback reports that cert-manager is missing, too old, or not ready:** if the target revision needs cert-manager, `rad` stops before accessing the signing Secret, changing UCP trust, or applying the revision. Restore cert-manager readiness and retry the same rollback. Rollback does not import a private key from release history.
- **Pending cert-manager Helm release:** install, `--reinstall`, and upgrade stop before changing the configured cert-manager release when its latest revision is `pending-install`, `pending-upgrade`, or `pending-rollback`, whether or not `rad` owns it. The error identifies the release, namespace, revision, state and kubeconfig context, with context-bound `helm status`, `helm history`, and `kubectl` inspection commands. An operation may still be running; pending status alone does not prove it was interrupted. Wait for an active operation to finish. Before recovery, confirm that no Helm operation is active and coordinate with the installation's operator. A pending install may have no successful revision to roll back to, so inspect partially created resources and plan recovery without removing shared resources. For a pending upgrade or rollback, review the history and the resource changes before considering the suggested rollback command; replace `REVISION` with a known-good revision, not the pending one. A rollback can change or delete shared resources and issuer configuration. Back up release history, issuer keys and certificate Secrets first. Do not uninstall cert-manager or delete CRDs or Helm release Secrets as a shortcut: this can destroy other workloads' certificates or orphan resources. `rad` never performs recovery automatically or takes ownership of an operator-managed release. Retry the same `rad` command after the operator resolves the pending state. `rad init` has no `--context` flag, so rerun `rad init --full` and select the context that the error names.
- **cert-manager installed, Radius install failed:** fix the cause and rerun the same `rad install kubernetes` command (add `--reinstall` if a Radius release was left behind). `rad` reuses or repairs the cert-manager it owns. To back out instead, run `rad uninstall kubernetes`.
- **Uninstall interrupted or cert-manager left behind:** rerun `rad uninstall kubernetes`. After Helm removes Radius, `rad` still attempts Contour cleanup if certificate cleanup fails, reports both failures if necessary, and keeps cert-manager for the retry. When Radius is already gone, review the leftover inventory before confirming cleanup. A live Certificate protects the Secret named by its `spec.secretName`, including `radius-apiserver-trust` and a bootstrap public source. If it now targets another Secret, the old Secret is eligible only if no applied or rollback declaration retains it, its ownership and retention checks pass, and its UID and resourceVersion match the confirmation. New or changed objects require a new review. If that is not possible, check for other workloads **before** removing the release manually:

  ```bash
  kubectl get certificates,certificaterequests,issuers,orders.acme.cert-manager.io,challenges.acme.cert-manager.io -A
  kubectl get clusterissuers
  ```

  **Warning:** because `rad` installed the chart with `crds.keep=false`, `helm uninstall` itself deletes all six CRDs and their resources cluster-wide. Do not run it while other workloads use cert-manager; keep the installation instead. Only after confirming that no other workload depends on these resources, remove the release:

  ```bash
  helm uninstall cert-manager -n cert-manager
  ```

  If an interrupted uninstall left CRDs behind, delete only these six cert-manager CRDs, after the same dependency check:

  ```bash
  kubectl delete crd --ignore-not-found \
    certificates.cert-manager.io certificaterequests.cert-manager.io \
    issuers.cert-manager.io clusterissuers.cert-manager.io \
    orders.acme.cert-manager.io challenges.acme.cert-manager.io
  ```

- **Purge failed after Helm removed Radius:** a retried `rad uninstall kubernetes --purge` finds no Radius release, so it does not delete the confirmed Radius data again. The error lists `kubectl delete` commands that delete what remains. These commands delete a namespace only while it has the UID that you confirmed, and never list a namespace that did not exist when you confirmed or that Kubernetes kept because it was replaced afterward. If `rad` refused the purge after Helm removed Radius, for example because a confirmed object changed, the error names the cause; resolve it first, then run the listed commands. `rad` lists no commands if Radius was installed again or a certificate lifecycle started in the meantime.
- **Purge waits for terminating pods:** after Helm removes Radius, pods of the deleted Deployments can still mount the `radius-ca` and trust Secrets until Kubernetes garbage-collects them. `--purge` waits up to two minutes for those references to go before it refuses with `cannot purge namespace containing referenced Secret`. It also waits until the Radius CRDs, which hold Radius data, are deleted, so a later install cannot serve the old data. Helm has already removed the Radius controller, so while it waits `rad` removes the controller's finalizers from the `DeploymentTemplate` and `DeploymentResource` objects that are being deleted. It does not delete what those objects deployed outside the purged namespaces.
- **Application namespaces:** `--purge` deletes `radius-system`, the namespaces of the environments that the Radius API lists, and every namespace labeled `radapp.io/created-by=radius`. Radius sets that label only on namespaces it creates, never on a namespace that existed before Radius used it. Namespaces created by a Radius version without the label are not deleted; remove them yourself after you confirm that they hold only Radius resources.

### Server certificates and the Radius CA bundle

When authorization is enabled with the default `radius` TLS provider (`global.rbac.tls.provider`) and the default self-signed certificate mode, ucp, applications-rp, and dynamic-rp read their server certificate from Secret `<component>-spiffe`, mounted at `/var/run/radius/spiffe`, and ucp, applications-rp, dynamic-rp, and controller read the Radius CA bundle from `ca.crt` of Secret `radius-ca`, mounted at `/var/run/radius/ca`. With `de.internalAuth.enabled=true`, the deployment engine (`bicep-de`) also mounts `bicep-de-spiffe` and the Radius CA bundle. Both are required volumes, so a pod that waits on volume `spiffe` or `radius-ca`, or a component that fails to load `/var/run/radius/spiffe/tls.crt` or `/var/run/radius/ca/ca.crt`, means cert-manager has not issued that Certificate yet. Check it, for example with `kubectl get certificate radius-ca ucp-spiffe applications-rp-spiffe dynamic-rp-spiffe -n radius-system`, adding `bicep-de-spiffe` when the engine gate is on, and look at the cert-manager controller logs for the reason. With the `external` provider the chart creates none of these Certificates or volumes, because the operator's mesh or network layer encrypts internal traffic; their absence is expected.

### UCP API server certificate

For `caSecret` and `issuerRef`, inspect the APIService's injection annotation: it should name `<release-namespace>/radius-apiserver-trust`. This is a kept public CA, not a transient overlap Secret. Do not delete it or point injection to the serving Secret. For managed component TLS check `radius-mtls-ca` and the receiver's `-spiffe` Certificate; the external provider has neither. For issuer readiness and operator approval requirements, see the [chart certificate settings](../../../../deploy/Chart/README.md).

For `selfSigned` component TLS, check `ca.crt` in the signer Secret. A retained bootstrap or rotation journal may also pin `radius-mtls-ca`. Its identity and CA set must still match the recorded contract; do not recreate the ConfigMap, edit the journal, or use matching PEM to switch the workload mount.

With authorization on and self-signed issuance, UCP's aggregated API on port 9443 serves Certificate `ucp-cert` (Secret `ucp-apiserver-tls`) from Issuer `radius-apiserver-issuer` and its own CA, `radius-apiserver-ca`. Only the Kubernetes API server trusts that CA; no Radius component mounts it.

Check the `radapp.io/release-name` and `radapp.io/release-namespace` annotations before diagnosing a missing signer. A matching Certificate name alone does not identify the release. Preserve foreign or unmarked Secrets; do not relabel them to make an upgrade proceed. A clean Off-to-Off upgrade warns and keeps a Secret if it cannot inspect cert-manager references. Uninstall must be able to list Issuers in the release namespace and ClusterIssuers before retiring either CA Secret. A surviving Issuer or ClusterIssuer that names `radius-ca` or `radius-apiserver-ca` in `spec.ca.secretName` still needs that key even if the Certificate is gone. `rad` cannot read the cluster resource namespace in which cert-manager resolves a ClusterIssuer's CA Secret, so it keeps the Secret whenever any live ClusterIssuer names it. A fresh enabled install refuses an existing `ucp-apiserver-tls` rather than adopting or deleting a serving key left by another installation.

- **cert-manager's cainjector is missing or cannot inject the APIService:** with authorization on, cert-manager's cainjector copies `ca.crt` of the `radius-apiserver-ca` Secret, annotated `cert-manager.io/allow-direct-injection: "true"` through its Certificate's `secretTemplate`, into the `v1alpha3.api.ucp.dev` APIService and updates it when cert-manager renews that CA. Without the cainjector, the API server keeps the old CA certificate and stops trusting UCP once it expires. The APIService never takes the `ca.crt` of UCP's certificate Secret, which can hold a root that the API server should not trust. `rad` stops before changing the cluster if the cainjector Deployment is missing or not ready, runs with `--enable-apiservices-injectable=false`, watches only another namespace with `--namespace`, or ignores the Radius namespace with `--ignore-namespaces`. `rad` checks the container whose name, image or command is `cainjector` or `cert-manager-cainjector`, or the only container. If the Deployment has several containers and none matches, `rad` cannot tell which runs cainjector, so it skips the flag checks and prints a warning instead of reading another container's flags.
- **The UCP APIService is not usable after install, upgrade, or rollback:** `rad` waits for cert-manager to issue `radius-apiserver-ca`, points the APIService at it and sets the `caBundle`, checks that the `caBundle` holds no other unexpired certificate, and then waits for the APIService to report `Available=True`. If it has no CA bundle, check the CA with `kubectl describe certificate radius-apiserver-ca -n radius-system` and `kubectl get secret radius-apiserver-ca -n radius-system -o jsonpath='{.data.ca\.crt}'`, and the cainjector logs. Don't print the whole Secret: it holds the CA's private key. If it is not Available, check the ucp pods and run `kubectl get apiservice v1alpha3.api.ucp.dev -o yaml`. If the release's `radius-apiserver-ca` has a `ca.crt` that holds anything other than PEM certificates, `helm install`, `helm upgrade` and `rad` stop without suggesting deletion: the Secret holds the signer's private key, so preserve it and repair `ca.crt` from the verified original signer certificate or restore the signer from backup.
- **Enabling authorization on an installed Off release stops:** `rad` turns authorization on again only when the release kept a completed selfSigned bootstrap whose journal, CAs, trust Secrets, and cert-manager resources still match, and no rotation or provider transition is in progress. It holds the identity-operation Lease for the whole command, reuses the rad-installed cert-manager instead of downloading its chart again, and moves UCP to a certificate from the retained `radius-apiserver-ca` through the rad-owned `radius-apiserver-transition` Secret before Helm. If a check fails, it changes nothing; restore the retained material, or run `rad uninstall kubernetes --purge` and install again. Do not patch the APIService or use plain Helm to bypass that check. If the command stops after UCP moved but before Helm, run it again, or run an Off upgrade, which moves UCP back to `ucp-cert` first.
- **The upgrade or rollback that turns authorization off stops while UCP moves to `ucp-cert`:** with authorization off, the chart serves UCP from the `ucp-cert` Secret signed by the Helm-generated `ucp-ca` and sets the APIService `caBundle` to `ucp-ca` alone. Before calling Helm, `rad` applies the `ucp-cert` Secret that the target release renders, labeled for adoption by the Radius Helm release, adds its CA to the APIService `caBundle` next to `radius-apiserver-ca`, mounts it in the `ucp` Deployment, and waits until every UCP pod serves it. Helm then keeps that Secret, or a rollback applies the same one, so the `caBundle` it sets trusts what UCP serves. If UCP does not roll out within five minutes, `rad` fails before calling Helm with both CAs trusted. Fix the rollout, check it with `kubectl rollout status deployment/ucp -n radius-system`, and run the command again.
- **After authorization turns off, the APIService still trusts `radius-apiserver-ca`:** after Helm, `rad` waits until every UCP pod serves `ucp-cert`, removes the injection annotations, and sets the `caBundle` to the Off CA. It retains private Secrets targeted by live Certificates and resources whose ownership or revision changed. A `radius-apiserver-trust` Secret marked `radius.io/certificate-mode` is a retained pin, not a disposable overlap Secret. Preserve it; if its selfSigned signer is missing, restore the original signer from backup. Retry the same Off operation to finish interrupted cleanup. A plain `rad install kubernetes` on an existing release does not finish it. Check the result with `kubectl get apiservice v1alpha3.api.ucp.dev -o yaml`. This cleanup keeps the CAs, trust Secrets, bootstrap journal, and cert-manager, so a later upgrade can turn authorization on again without new CAs or a cert-manager download. To remove them, run `rad uninstall kubernetes --purge`.
