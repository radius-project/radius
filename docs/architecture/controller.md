# Controller Architecture

The `controller` binary runs the Kubernetes controller-manager-based workflows
for Radius. It watches cluster resources, reconciles them, and drives Radius
APIs where Kubernetes-native automation is required.

The controller owns Kubernetes reconciliation for template deployment and Flux GitOps. It is not the primary home of resource-type authoring or UCP routing logic.

## Entry Points

- Binary entry: [cmd/controller/main.go](../../cmd/controller/main.go)
- Cobra root: [cmd/controller/cmd/root.go](../../cmd/controller/cmd/root.go)
- Main service: [pkg/controller/service.go](../../pkg/controller/service.go)
- Reconcilers: [pkg/controller/reconciler](../../pkg/controller/reconciler)
- API types: [pkg/controller/api](../../pkg/controller/api)

## Quick Reference

| Topic            | Start Here                   |
|------------------|------------------------------|
| Startup          | `cmd/controller/cmd/root.go` |
| Manager setup    | `pkg/controller/service.go`  |
| Reconciler logic | `pkg/controller/reconciler`  |
| CRD types        | `pkg/controller/api`         |

| Test Focus         | Packages                          |
|--------------------|-----------------------------------|
| Reconcile behavior | `./pkg/controller/reconciler/...` |
| Broad safety check | `./pkg/controller/...`            |

## Core Packages

| Package                     | Responsibility                                                 |
|-----------------------------|----------------------------------------------------------------|
| `pkg/controller/service.go` | controller manager bootstrap                                   |
| `pkg/controller/reconciler` | deployment template, deployment resource, and Flux reconcilers |
| `pkg/controller/api`        | CRD-backed Kubernetes API types                                |
| `pkg/sdk`                   | clients used to call back into Radius APIs                     |

## How It Works

The root command builds shared host options, creates the logger, and starts a
single `controller.Service` through shared hosting.

Inside [pkg/controller/service.go](../../pkg/controller/service.go), the service creates a controller-runtime manager, registers API schemes, configures metrics and health probes, then registers `DeploymentTemplateReconciler`, `DeploymentResourceReconciler`, and `FluxController`. The template reconciler is the sole dispatcher of deployment and output deletion requests. The resource reconciler maintains passive inventory objects; it cannot call the deployment client.

Some reconcilers call back into Radius APIs using SDK clients configured with
the current UCP connection. That is the main architectural bridge between the
controller and the rest of the control plane.

[`controllerConnection`](../../pkg/controller/connection.go) preserves the supplied connection in `off` mode. In `dryRun` and `enforce`, it requires a direct connection to `ucp.<namespace>.svc` or `ucp.<namespace>.svc.cluster.local` and a projected ServiceAccount token at `<tokenDirectory>/ucp/token` with the `ucp` audience. Host matching ignores ASCII case and accepts an optional trailing dot on these Service forms, but rejects short aliases and every other suffix. The supported FQDN contract is `cluster.local`; clusters with another DNS domain must use the `.svc` form. The default Radius TLS provider requires HTTPS and verifies UCP's SPIFFE server identity against the Radius CA. The explicitly selected external provider requires HTTP under operator-provided encryption and restricts tokens to the configured UCP authority without loading internal certificates. Both shared transports follow token rotation and present no client certificate. The template's deployment and Radius SDK clients use this guarded connection, including polling, rather than an injected ambient Kubernetes-user connection. `AnonymousCredential` remains an SDK placeholder, not authentication.

### Secret-backed deployment inputs (draft)

[Shared parameter translation](../../pkg/controller/parameters/parameters.go) converts compiled Bicep external inputs into `DeploymentTemplate.spec.parameterReferences`. Flux and `rad bicep generate-kubernetes-manifest` use this translation without reading Secrets. Argo CD can sync the same generated manifest without installing Flux; there is no separate Argo CD resolver. Existing literal parameters remain unchanged, including their existing visibility in the manifest.

Keep `radius-gitops-config.yaml` selecting the linked parameter file through `params: app.bicepparam`. Use Bicep 0.37.4 or newer (the repository pins 0.46.1). Declare the template input as `@secure()` with no default, then bind it in the parameter file:

```bicep
using './app.bicep'

param databasePassword = externalInput('radius.secretKeyRef', {
  name: 'database-credentials'
  key: 'password'
})
```

For CLI generation, run `rad bicep generate-kubernetes-manifest app.bicep -g default -p @app.bicepparam -d app.yaml`, then sync/apply the manifest in the destination namespace. Only direct references to declared secure strings are supported; compositions, unsupported kinds, namespace fields, defaults, literal/reference conflicts, and unused or missing definitions fail explicitly. Provision Secrets separately using SOPS, an external operator, or another existing mechanism; Radius does not decrypt source artifacts.

**Trust boundary:** repository authors and deployment templates must be trusted. Radius automatically processes watched `GitRepository` objects containing `radius-gitops-config.yaml`, so registering or modifying a source is deployment authority. A central source in `flux-system` may deploy to `my-app`; no source/destination namespace equality restriction is imposed. Destination reader RBAC is not source authorization and does not provide hostile multi-tenant isolation. Platform operators must control sources, destination namespaces, service accounts, and RBAC. Deployment authors in a namespace share all Secret access approved for its reader identity, and trusted templates can expose inputs through downstream resources.

The [shared resolver](../../pkg/controller/reconciler/secret_inputs.go) verifies a platform-managed `radius-deployer` service account exists in the destination namespace, then performs uncached, impersonated Secret GETs as that account. The controller never falls back to its own Secret credentials. Each Secret is fetched once per resolution attempt; no Secret informer, list, or watch is used. Missing accounts, denied access, missing Secrets/keys, invalid UTF-8, and constraint failures set `Failed` and retry without changing previously deployed resources. Present empty keys are empty strings, not missing keys; whitespace is preserved.

Operators provision the following namespace-local permissions, changing `radius-system` if the Radius controller is installed elsewhere. These are deliberately not blanket permissions in the Helm controller ClusterRole:

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: radius-deployer
  namespace: my-app
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: radius-secret-inputs
  namespace: my-app
rules:
  - apiGroups: [""]
    resources: ["secrets"]
    resourceNames: ["database-credentials"]
    verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: radius-secret-inputs
  namespace: my-app
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: radius-secret-inputs
subjects:
  - kind: ServiceAccount
    name: radius-deployer
    namespace: my-app
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: radius-reader-impersonation
  namespace: my-app
rules:
  - apiGroups: [""]
    resources: ["serviceaccounts"]
    resourceNames: ["radius-deployer"]
    verbs: ["get", "impersonate"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: radius-reader-impersonation
  namespace: my-app
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: radius-reader-impersonation
subjects:
  - kind: ServiceAccount
    name: controller
    namespace: radius-system
```

Ready deployments poll inputs on a 60-second baseline with up to 20% jitter. `InputPollInterval` is injectable on the reconciler; a user-facing configuration option is not yet wired. Controller concurrency remains bounded by controller-runtime's default single worker, and lookup errors use the coordinator's persisted retry deadline. Revisions hash the desired spec plus Secret UID/resourceVersion metadata, never resolved Secret bytes. Metadata-only changes can redeploy. `attemptedInputRevision` accompanies an operation; `appliedInputRevision` advances only after successful deployment and output tracking. Inputs changing during an operation are handled after that operation finishes.

Reference-bound PUTs persist a value-free deployment ID in `status.coordinator.resourceID` with phase `PutDispatching` before submission, then track that deployment through GET rather than SDK resume tokens. A lost acknowledgement or status-write failure therefore resumes tracking the same deployment, not a second PUT. Existing draft objects with `pendingSubmission` are adopted into coordinator tracking. A deployment GET returning 204 or 404 blocks the coordinator: it cannot distinguish a request that was never sent from a lost record for a PUT that created outputs. Other read failures retain the tracked operation and emit a safe warning while polling continues. Failed terminal deployments retain partial output inventory through the coordinator before retrying fresh authorized inputs, even when the spec matches an earlier successful deployment. Deletion waits for tracked operations but does not resolve inputs or modify externally managed Secrets.

Successful deployment GETs must also return an explicit `outputResources` list, including an explicit empty array when there are no outputs. An omitted or null list keeps the operation in `PutRunning` and preserves the previous inventory and applied revision while polling continues; it does not authorize output cleanup.

**Draft limits and release gates:** at most 64 references, 64 KiB per resolved value, and 256 KiB total resolved inputs are accepted; these conservative proof-of-concept limits have not been scale-qualified. Upgrade CRDs and controller together before using references; do not run mixed controller versions or downgrade with reference-bound objects present. Before downgrade, migrate and converge those objects under the new controller, considering the disclosure risk of inline values. Rotate any credentials previously stored inline; this feature does not erase historical Git, manifests, status, backups, or engine records. Full deployment-engine persistence/diagnostic/provider redaction and memory erasure are not verified. Full SOPS/operator and Argo CD sync scenarios, multi-replica recovery, production load, and a user-facing recovery/configuration workflow remain release gates. This is not a complete security audit or production-readiness claim.

### Flux Archive Limits

The [Flux archive fetcher](../../pkg/controller/reconciler/archivefetcher.go) accepts compressed artifacts up to 100 MiB (104,857,600 bytes) and limits the sum of extracted tar entry sizes to 100 MiB. Both limits use Flux's `tar.DefaultMaxUntarSize`: its existing extraction default also provides a finite download budget instead of the HTTP fetcher's unlimited default. An artifact exactly at either limit is allowed. Larger artifacts return an error through Flux reconciliation; download overflow fails before digest verification or extraction, and extraction overflow fails before writing the entry that would exceed the total. Digest verification and the nine HTTP retries remain unchanged.

These are per-artifact byte limits, not a complete resource budget. The Flux HTTP fetcher stores at most 100 MiB in its temporary archive file, but drains excess response bytes before returning a size error, so the limit does not bound total network traffic or transfer time. Extraction can leave earlier entries until the reconciler removes its temporary directory. These limits do not bound file count, Bicep compilation time, or every other source-processing cost. Repositories whose artifacts exceed either limit must reduce the artifact size.

### Deployment Coordination

The authoritative output inventory is `DeploymentTemplate.status.coordinator.outputs`, with full resource IDs and explicit `Current` or `PendingDelete` state. A completed PUT commits this inventory before creating any `DeploymentResource` projections. `status.outputResources` remains the latest successful PUT's output list, and `status.statusHash` is only a spec hash, not a lifecycle marker. `Radius.Core/applications` remains in `status.outputResources` and `status.coordinator.outputs`, but the controller omits a child `DeploymentResource` tracker CR for it so GitOps resource trees (Flux and Argo CD) show the application's resources rather than the application itself. Every other output, including other `Radius.Core/*` resources such as `Radius.Core/environments` and `Radius.Core/recipePacks`, gets a tracker. Tracked `DeploymentResource` CRs carry display labels (`radapp.io/resource-type` with `/` replaced by `.`, and `radapp.io/phrase`) plus a transient `radapp.io/deploying-generation` annotation while their parent `DeploymentTemplate` has a PUT in flight (`Updating`), cleared once the PUT completes or fails. New tracker names hash the full output identity, so resources sharing a name across kinds or namespaces do not collide. Identity matching and hashing fold Radius IDs to match storage semantics but preserve exact Kubernetes and AWS identities. Existing owned trackers are found by this identity rather than renamed. A tracker whose edited spec conflicts with its protected identity blocks cleanup instead of redirecting deletion to another output. Reads bypass informer lag, and existing trackers are checked before Create to avoid duplicate POSTs failing quota admission.

Before each PUT or DELETE request, the coordinator persists and verifies a dispatch intent containing its phase and target. SDK mutation calls disable automatic retries so a lost response cannot be hidden behind a later rejection; read and polling calls retain their normal retry policy. The submitted spec hash is captured before a PUT; a spec edit while the HTTP request is outstanding cannot change which spec its result acknowledges. Resume tokens remain in the template's existing `status.operation`, except reference-bound PUTs store only their deployment ID. Responses are attached only to the same persisted intent, using optimistic concurrency; a spec-only edit does not discard the response or cause the request to be sent again.

| Coordinator phase     | Meaning and next action                                                                                                        |
|-----------------------|--------------------------------------------------------------------------------------------------------------------------------|
| `Idle`                | Plan cleanup, submit a changed deployment, or project current inventory into trackers.                                         |
| `PutDispatching`      | PUT intent is durable; do not replay. Reference-bound and Enforce attempts recover by deployment GET; other attempts block.    |
| `PutRunning`          | Poll the saved PUT token or reference-bound deployment ID; commit returned inventory before projecting trackers.               |
| `PutInventoryPending` | A PUT failed; read partial output inventory by its durable deployment ID before clearing recovery state or permitting cleanup. |
| `DeleteDispatching`   | DELETE intent and target are durable; do not infer safety from a missing token.                                                |
| `DeleteRunning`       | Poll the saved UCP token, or issue the next Kubernetes DELETE after its persisted poll deadline.                               |
| `RetryWaiting`        | A request was definitively rejected or an operation ended in failure. Retain inventory and wait for `retryAfter`.              |
| `Blocked`             | The request outcome or legacy state is uncertain. Report `Failed` with a message and warning event; dispatch nothing further.  |

PUTs do not overlap an active DELETE. Both template updates that omit an output and full template deletions mark removed outputs `PendingDelete` (including the untracked `Radius.Core/applications` output) and clean them up in dependency priority order using the complete inventory: leaf outputs (`0`), `Applications.Core/applications` and `Applications.Core/environments` (`1`), `Radius.Core/applications` (`2`), `Radius.Core/environments` (`3`), `Radius.Core/recipePacks` (`4`), and any other `Radius.Core/*` resource (`5`). For `Radius/*` plane resources, DELETE resolves the resource type's supported API version dynamically via UCP provider metadata (`ResolveAPIVersion`). A pending dependency DELETE that has not been dispatched may wait while a changed template removes its retained dependents. Reintroducing that dependency changes its inventory state back to `Current` without deleting it or repeatedly submitting PUTs. A tracker deletion request first becomes durable inventory state; the passive tracker can then be retired without losing cleanup responsibility. If the requested output remains desired, clearing the spec hash requires a repair PUT after cleanup. Until the current spec has been applied (deleting a tracker clears the spec hash, and a failed PUT leaves it stale), a pending dependency output (priority above `0`) is not deleted while any lower-priority output is `Current`. This holds even for partial outputs from a failed PUT that never entered `status.outputResources`. So deleting an environment's tracker cannot delete the environment from under its application, and the next successful PUT restores it to `Current`.

Template deletion marks its inventory for cleanup and retains the template finalizer until that inventory drains. Namespace termination uses exactly the same path; no new child objects are needed to record or delete outputs in a terminating namespace. Local Kubernetes outputs use DELETE/discovery handling with background propagation, including cross-namespace and cluster-scoped outputs. The exception is an output Namespace containing the template: once confirmed terminating, it can leave inventory so namespace content deletion does not form a finalizer cycle. Removed APIs require fresh discovery; DELETE uses the discovered group/version/resource endpoint directly rather than resolving the kind through a stale mapper again. Unrelated partial discovery failures are tolerated, but target-group and global failures remain retryable. No arbitrary output GET permission is required.

On upgrade, the coordinator imports the old template output list and eligible owned children. Controller owner references must match API version, kind, name, and UID. Kubernetes legacy provenance uses controller-written `status.provisionedResourceID`, or the old protected inventory when that field is absent; a recorded mismatch never falls back to another output. Adopting a legacy child DELETE token requires an existing protected target identity matching its spec. If that identity is absent, adoption blocks for operator recovery: neither today's editable spec nor membership in template inventory proves which resource the older token targets. The coordinator does not manufacture provenance for an existing token. Verified tokens are polled serially before any new operation. Completion clears matching tokens independently of mutable tracker specs before retirement, so identity edits or another finalizer cannot cause repeated adoption. Tokenless legacy trackers already marked `Deleting` or `Failed` also block adoption because their requests may already have been sent. Orphan trackers cannot authorize external deletion.

The Helm controller Deployment uses `Recreate` with one replica, preventing the old independent child dispatcher from overlapping the new coordinator during an upgrade. Custom installations must likewise stop the old controller before starting the new one and establish the outcome of outstanding old requests. Requests that an older controller never recorded cannot be reconstructed automatically.

Before upgrading an existing Radius release, `rad upgrade kubernetes` and `rad install kubernetes --reinstall` render the effective target chart and migrate the release-owned controller Deployment to `Recreate` when needed. The guarded, atomic strategy patch removes API-defaulted `rollingUpdate` fields that Helm server-side apply cannot clear with null, without replacing the Deployment or changing its pod template or replicas. Migration errors stop the upgrade; retries are idempotent and preflight-only checks remain read-only. Direct Helm users and older CLIs must follow the [manual strategy migration](../../deploy/Chart/README.md#upgrading-the-controller-rollout-strategy).

An ambiguous transport failure, or a restart between dispatch intent and response persistence, deliberately trades availability for safety: `Blocked` prevents a late DELETE from removing a replacement output. Operator recovery must establish the outstanding request's outcome, preserve the full inventory, and resume any known operation with the matching target and token. Never blindly clear the coordinator or its finalizer to retry. Polling failures preserve existing tokens. Failed Azure SDK pollers return no deployment inventory, so the coordinator reads the deployment resource through the SDK. A transient read failure or omitted/null `outputResources` retains `PutInventoryPending`; a missing deployment (204 or 404) enters `Blocked`. Both retain the deployment ID, token, existing inventory, and template finalizer. Only an explicit output list, including an explicit empty array, allows recovery to finish. Backends that omit failed-deployment inventory therefore leave recovery pending until authoritative inventory is supplied; this controller guard prevents lost cleanup responsibility but does not add a backend partial-output contract. Definitive failures and accepted Kubernetes deletes waiting on finalizers use persisted retry/poll deadlines so self-generated status events cannot bypass the delay. The retry delay starts at 30s, doubles with each consecutive failure up to 4m, adds up to 20% jitter, and resets after a success or a spec change. A spec change resets it when the coordinator first observes the new generation. Pending output deletes run before that, so a delete that is already failing keeps its delay across a spec edit.

Helm does not upgrade CRDs shipped under `crds/`. Before starting its reconcilers, the controller performs an additive migration of both deployment CRDs in [schema_upgrade.go](../../pkg/controller/schema_upgrade.go). It adds resource provenance and the template coordinator schema without replacing unrelated fields or versions. Migration failures prevent startup. Each dispatch also verifies its intent survived the status round trip, so schema pruning cannot silently remove coordination state. The migration grants `patch` only on the named `deploymentresources.radapp.io` and `deploymenttemplates.radapp.io` CRDs.

Generic templates can provision arbitrary built-in or custom Kubernetes resource types, including across namespaces and at cluster scope. The controller's ClusterRole therefore grants `delete` across resource types for cleanup, but does not add wildcard read, create, update, patch, list, or watch permissions. Namespace termination checks use the existing Namespace read grant; generic cleanup does not require reading Secret values. This is a privileged capability: deployments must restrict writes to `deploymentresources/status` and `deploymenttemplates/status` to trusted controllers, independently of access to the ordinary resources. Ordinary create/update requests cannot set or overwrite status provenance. A fixed resource allowlist would change which template outputs Radius supports rather than safely implementing generic cleanup.

### Namespace authority configuration

Administrator-owned service YAML accepts `authorization.namespaceMappings` through shared [`authz.Options`](../../pkg/authz/mode.go). Each Kubernetes source namespace has independent allowlists for full Radius resource-group IDs and exact environment IDs:

```yaml
authorization:
  mode: off
  namespace: release-radius
  namespaceMappings:
    team-a:
      revision: 1
      resourceGroups:
        - /planes/radius/local/resourceGroups/team-a
      environments:
        - /planes/radius/local/resourceGroups/platform/providers/Radius.Core/environments/dev
```

Only administrators may write this configuration or its backing ConfigMap and change service mounts. Workload authors must not have those permissions. An annotation, object spec or editable status cannot grant authority. The schema alone cannot establish that the configuration's writer is an administrator; deployment RBAC and file permissions enforce that boundary. The mapping is an internal upper bound, not a user-facing role assignment. Roles can narrow that bound, never expand it.

For a custom Helm release namespace, replace `release-radius` above with the actual release namespace in each service's configuration. The chart supplies `authorization.namespace` in DryRun and Enforce, but omits it in Off mode. Administrators configuring mappings in Off mode must set it explicitly; otherwise loaders know only the default `radius-system` namespace (and any explicit `controlPlaneNamespace`) and cannot exclude the custom release namespace.

[`authz.Options.NewNamespacePolicy`](../../pkg/authz/namespace.go) validates and copies an immutable snapshot. Its shared `IsControllerSourceNamespace` helper reserves `radius-system`, `controlPlaneNamespace`, and the identity `namespace` (the Helm release namespace). Distinct deployment targets never relax source restrictions. UCP, shared host options and Dynamic RP validate complete installation options after decoding, regardless of YAML field order or authorization mode; the standalone constructor knows only the default namespace. Unknown fields, invalid namespace names and noncanonical targets fail loading. Resource IDs must be ASCII; ASCII case variants compare equally. Empty mappings grant nothing. Environment and resource-group grants are independent, including across groups. Both `Radius.Core/environments` and legacy `Applications.Core/environments` IDs are supported. YAML aliases may share grant lists or complete entries without bypassing validation.

Every configured namespace requires an administrator-set positive signed 64-bit integer `revision`, including entries that grant nothing. Missing, zero, negative, fractional or overflowing revisions fail configuration validation. Increase the revision whenever that namespace's mapping changes. To remove its permissions, retain an entry containing only a higher revision; do not delete the version history or reset the number. `NamespaceMapping.Revision` exposes the configured value and `NamespacePolicy.MappingRevision` preserves it in the immutable snapshot. The publisher must reject older revisions and different content at the same revision; this configuration layer validates the value but does not implement publication or compare replicas.

`NamespacePolicy.Check` checks a requested resource group, optional environment and all supplied cross-scope references without I/O. Callers must resolve and supply every reference, verify controller identity and source namespace/UID/ownership, and check before creating even a resource group. Apply the result through `authz.Apply`: `off` (the default) preserves behavior; `dryRun` logs would-be denials and continues; `enforce` rejects denials.

The [UCP controller adapter](../../pkg/ucp/internal/execution/controller_adapter.go) derives a group-free namespace workload principal only from a token-verified `controller.<namespace>.svc` and live source provenance. Compile each published policy with trusted UCP options through `Options.NewNamespacePolicy`, including after mapping changes. Independently, the adapter excludes the canonical controller identity's namespace before capture and during approval checks, rejects conflicting configured namespaces and ignores distinct-target exemptions for sources. Current mapping checks bound issuance and callbacks; live user policy may narrow but never expand authority. Component Off and DryRun never issue records; identity-free token-verifier bypasses establish no authority. `CheckCallback` requires the active root's exact lease attempt and transient winning proof, not a record ID or stored proof digest. After its final live mapping/input reads, it rechecks the record, ancestors, policy generation and lease.

`NamespacePolicySource` must return the published `NamespacePolicySnapshot{Policy, PolicyGeneration}` atomically. The integrating host must hold its mapping fence across authority calls. C2 pins that immutable pair for issuance admission and passes its nonzero generation to the execution core; it never accepts a generation from the controller request or advances the store itself. A missing, invalid or unavailable snapshot/generation returns `AuthorizationUnavailable`; a mismatch with the persisted generation retains the core's `ExecutionRecordNotActive` error. Public mapping checks acquire the current snapshot. Callbacks first check the held record against the persisted generation, then require each mapping snapshot's generation to match that record before evaluating its grants; a narrowed mapping cannot hide a stale-record error. Advancing generations and ordering mapping publication/revocation remain C3 integration work.

[`kubernetes.SourceVerifier`](../../pkg/authz/kubernetes/source.go) uses uncached namespace/source/owner reads, exact UIDs and API-version-independent group/kind identity. Spec/generation changes, recreated objects and changed ownership deny future work; read failures remain unavailable. Ownership and Git audit metadata grant no permission. [`LoadDeploymentInputs`](../../pkg/authz/kubernetes/deployment.go) loads isolated SDK inputs from the captured `DeploymentTemplate` generation/spec digest, preserves JSON numbers and literal string parameters, validates required bindings and provider scopes, rejects case-variant duplicate provider fields and verifies the source chain before and after normalization. Omitted nullable or defaulted parameters remain valid. Creation-input reads reject terminating templates and namespaces; generic provenance capture/verification still permits inventory cleanup while those objects remain live. Nonempty `spec.parameterReferences` returns `ErrSecretParameterReferences`, wrapped in `ErrInvalidDeploymentInputs`, because source records do not bind resolved Secret values or versions. Malformed or ambiguous content, including an initially absent spec, returns `ErrInvalidDeploymentInputs`, a caller error rather than an authorization outage. A previously captured spec disappearing remains `ErrSourceChanged`. These reads are not atomic; later record and callback checks remain necessary.

The adapter requires this source-bound input loader. Before expansion, before and after record persistence, and at callback checks, it derives the deployment scope and optional Radius provider scope from decoded inputs and checks both against the current mapping independently of resolver-reported targets. Creation admission requires the `deployments` provider's declared type to be `Microsoft.Resources` and the optional `radius` provider's type to be `Radius`, compared case-insensitively. Missing, unknown or cloud types in those slots fail before expansion. Non-Radius scopes and Azure/AWS provider configurations cannot receive creation authority until trusted reference resolution exists. `DeploymentResource` creation likewise remains denied without an equivalent bound input loader. The acquisition-only loader still preserves cloud inputs for existing non-enforce workflows; loading them is not permission to execute them.

The deployment engine's `PreflightResolver` expands a supplied deployment request, not the captured live CR. The [UCP controller host](#ucp-controller-host) therefore wraps it in a source-bound work resolver, and UCP serves a controller-only issuance route; see [controller-source deployment](#controller-source-deployment). An artifact URL is not a recipe registration reference; this adapter still rejects recipe-bound work rather than guessing authority. See [ownership and provenance](ucp.md#ownership-and-provenance).

### Moving controller namespaces to Enforce

Enforce is deny-by-default for `DeploymentTemplate`s: UCP grants the controller no automatic authority, so a template whose namespace has no administrator `authorization.namespaceMappings` entry (Helm `global.rbac.namespaceMappings`) gets `Authorized=False` with reason `AuthorizationFailed` and deploys nothing. These steps prepare mappings; they do not make an installation Enforce-capable. An installed Off release can switch to DryRun in place only when it retains the certificates of an earlier enabled selfSigned installation; otherwise, to run DryRun, purge Radius with `rad uninstall kubernetes --purge`, which deletes its data, and install again with DryRun. Enforce execution APIs stay unavailable until Stack D; see the chart's [mode-change](../../deploy/Chart/README.md#changing-the-authorization-mode-or-upgrading-from-an-mtls-build) and [resuming Enforce](../../deploy/Chart/README.md#resuming-enforce-after-off-or-dryrun) prerequisites.

1. Run DryRun.
1. Review the would-deny logs: mapping preflight logs `authorization check would deny request` with `authzWouldDeny=true`, controller records log `DryRun: execution record would be refused.`, and UCP logs `DryRun:` lines for mapping publication and revocation.
1. Add a mapping with a `revision` for every namespace that holds `DeploymentTemplate`s, listing its resource groups and environments. Check that representative templates that dispatched afterwards report `Authorized=True` and `ExecutionRecord` reason `DryRunIssuable`; up-to-date templates do not dispatch. UCP logs no would-deny for a successful preview's follow-up requests (see below). Coverage lasts at most an hour in one UCP process, so deleting a template last previewed earlier, or by another replica, still logs a would-deny for each output delete; those lines are not Enforce denials. Neither result proves Enforce readiness.
1. For Flux GitOps, register each `GitRepository` that Radius should process in `authorization.gitopsSources` (Helm `global.rbac.gitopsSources`) with its URL and permitted destination namespaces, and let each source reconcile at least once in DryRun so its existing templates carry its binding. See [Flux GitOps sources](#flux-gitops-sources).
1. Drain deletions ([deletion lifecycle](#source-deletion-lifecycle)) before a supported switch to Enforce.

A mapping alone does not enable Flux GitOps in Enforce: an unregistered `GitRepository` is rejected before Radius fetches its artifact.

### Reconcile preflight and rollout limits

The service wires [`ReconcileAuthorization`](../../pkg/controller/reconciler/authorization.go) into the sole `DeploymentTemplate` dispatcher after its uncached source read and before every coordinator transition: finalizer changes, legacy token adoption, `PutInventoryPending` recovery, polling, cleanup and resource-group creation. An unmapped target receives `Authorized=False` with reason `AuthorizationFailed` and no external calls. A mapped source receives an independent uncached UID/spec/generation/owner-reference continuity check and source namespace read. Changed sources report `ExecutionRecordNotActive`; failed reads report `AuthorizationUnavailable`. These reads establish continuity only, not authority. Mapped work with a configured UCP issuer receives `Authorized=True`, but that grants nothing: UCP decides every deployment when it issues a record. A mapped template without an issuer remains `AuthorizationUnavailable`.

**Enforce dispatches a deployment only under a UCP-issued record and sends no `DELETE` from status.** A deleting template is released only through UCP's [source deletion lifecycle](#source-deletion-lifecycle). Denials preserve coordinator state, inventory, tokens and finalizers; only authorization diagnostics change. Enforce polls a running PUT only by reading its confined, UID-prefixed deployment ID, never the resume token. Off clears this controller's stale `Authorized` condition. DryRun records warnings and continues without an execution record. Diagnostic status-write failures are logged but cannot block either compatibility mode; Enforce still propagates them. Ordinary lifecycle writes retain their error handling. A template with Secret `parameterReferences` cannot be bound to a record, because the record binds the spec rather than Secret values resolved at dispatch, so Enforce refuses it before resolving inputs: it neither impersonates `radius-deployer` nor reads a Secret. Off and DryRun still resolve these inputs.

`DeploymentResource` stays passive: no UCP client, independent polling or deletion. Enabled modes report the live template's mapping or owner-UID failure without adopting child tokens or IDs, refreshing at least every 30 seconds so owner-only changes do not leave stale conditions. Enforce retains tracker deletion finalizers; DryRun emits the corresponding would-deny decision before compatibility cleanup. A template released by the [source deletion lifecycle](#source-deletion-lifecycle) retires its own trackers, and an [orphan tracker](#orphan-trackers) is released only when UCP confirms its vanished template is settled. Condition messages fit the CRD's 32,768-character bound, and rejected advisory changes are restored in memory before lifecycle status writes. The additive CRD migration installs the generated condition validation, rejects incompatible existing constraints and preserves unrelated properties; migration errors stop startup.

### Controller-source deployment

In Enforce, each deployment the template coordinator dispatches runs under a single-use execution record that UCP issues for one exact request:

1. The reconciler builds the deployment `PUT` from the template's current spec, with the same normalization UCP applies to the inputs it loads from the live source. The deployment is named `deploymenttemplate-<uid>-<suffix>` from the template UID, and UCP issues only for names with that prefix. The path's routing segments, such as `resourceGroups`, are normalized as UCP's path middleware rewrites them before it hashes the routed request; resource names are unchanged.
1. Before any mutation, it posts `{source: {namespace, name, uid}, request: {method, path, apiVersion, contentType, body}}` to UCP's `/internal/execution/sources/issue` route as the `controller.<namespace>` component. The wire types are shared in [`issue.go`](../../pkg/authz/kubernetes/issue.go). The source fields only select a template; UCP captures its provenance and inputs from the cluster. Once the namespace mapping admits the deployment, and before it writes the record, UCP creates the mapped resource group if it is missing.
1. On a record, it sends the same method, path, `api-version`, `Content-Type` and body bytes through `CreateOrUpdateRaw`, with exactly one `X-Radius-Execution-Record` header and no attempt or envelope header. It adds no `If-Match`, `If-None-Match` or system-data header, so the execution input hash of the sent request equals the issued one.
1. It polls by reading the stored deployment ID with `GET`; Enforce never uses the editable resume token. Because status is editable, Enforce reads or recovers a deployment only if its ID is exactly a canonical deployment path in the template's mapped group whose name is the template's UID prefix followed by a 1–12 character alphanumeric suffix; escapes, query or fragment delimiters and anything else block the coordinator before any `GET`. Issuance applies the same validator. After a successful `PUT`, Enforce always reads the deployment back by this ID, so a response that omits `outputResources` keeps polling instead of retiring previous outputs. This check is input validation only. Radius does not reserve the prefix, and other writers can create deployments with matching names, so the name never proves ownership. Only UCP's verification against the execution record decides ownership, so the coordinator also stores the attempt's record ID in its status as `recordID`. The startup migration adds `recordID` to an older CRD's coordinator schema, so the API server does not prune it. If saving the coordinator fails after issuance, the controller abandons the record without sending it, and the record expires unused, and the next attempt issues a fresh one.
1. Before Enforce adopts a deployment's outputs, from a successful read or from the partial inventory of a failed one, it posts the source with `verify: {recordId, deploymentId}` to the same issuance route. The record ID is only a lookup key. UCP captures the live source again, loads the record and confirms that the controller submitted it, that its provenance names the live source UID, and that its root operation is bound to exactly that deployment. Anything else is `403`. A refusal, including a record that retention has already removed, fails the attempt without adopting its outputs or deleting anything, sets `ExecutionRecord=False` with the refusal reason, and the next attempt issues a fresh record. An outage or transport failure keeps polling and keeps the finalizer. Output deletes still derive only from UCP-owned inventory.

The template's `ExecutionRecord` condition reports the outcome. A refusal, transport failure or response without a record sets it to `False` with reason `AuthorizationFailed`, `ExecutionRecordNotActive`, `SourceDeleting` or `AuthorizationUnavailable`. `SourceDeleting` (`409`) means the deletion lifecycle's creation fence rejected the record because the source, or a source that owns it, is being deleted. The coordinator then enters `RetryWaiting` with backoff before any `PUT` or deletion, and keeps its finalizer. A failure to create the group is `AuthorizationUnavailable` and leaves no record. A rejected `PUT` also retries. An uncertain Enforce `PUT` outcome, such as a `503`, timeout or lost connection, and a restart from `PutDispatching` read the confined deployment the `PUT` named. If that deployment is found, the attempt resolves by its own deployment. If the read returns `404` or `204`, the coordinator enters `Blocked`, keeping its ledger, finalizer, deployment ID and `recordID`, and needs [manual recovery](#recovering-a-stalled-template): a missing deployment does not prove UCP never bound the record, so the controller neither replays the record nor issues a fresh one. Any other read failure keeps polling. As for reference-bound attempts, this relies on the engine's durable `GET` contract. Records are never reused: every attempt, including the one after a revoked, failed or rejected record, issues a new one, so a spec change always gets a new record. A spec edit while issuance is in flight fails the coordinator's status write, so that record is never sent and expires. [`SourceIssuer`](../../pkg/controller/reconciler/source_issuer.go) does not retry issuance, because a lost response may have issued a record, and bounds each call with a 30-second timeout.

Enforce never sends a `DELETE` for an output that a live template stops declaring; it asks UCP to [report it](#undeclared-output-pruning) and retains it. A deleting template runs UCP's [source deletion lifecycle](#source-deletion-lifecycle). Enforce also keeps the finalizer on a terminating owned tracker whose output is still recorded, rather than retiring it, and keeps the spec hash, so an unchanged template is not redeployed while that delete is deferred. DryRun sends the issuance request with `preview: true`, so even an Enforce server only checks it, and reports `ExecutionRecord` as `DryRunIssuable` (UCP's source, mapping, preflight planning, target admission and user-policy checks passed) or the would-deny reason; a template the controller cannot express as a bindable request, such as one with resolved Secret references, reports `AuthorizationFailed` without contacting UCP. It then creates the resource group and sends the legacy request without a record. Since DryRun issues no records, UCP keeps successful DryRun previews in a bounded, short-lived, in-memory cache ([`preview_coverage.go`](../../pkg/ucp/internal/execution/preview_coverage.go)); a group `PUT` of the previewed source's group, and a deployment `PUT` whose input hash matches the preview's pinned hash while the source is still live (as Enforce's record check requires), log no would-deny. A preview fails, and covers nothing, if the source's resource group is missing and user policy would not let the source namespace create it. It covers a legacy output delete only if the previewed deployment would write the target, a [source deletion](#source-deletion-lifecycle) preview of the same source succeeded (Enforce deletes outputs only while their source terminates), and the preview's subject still holds the output's delete permission (as Enforce's delete-only record requires). DryRun has no ownership inventory, so this also covers a delete of a target the deployment updated but did not create, such as a preexisting environment; Enforce deletes only outputs its source created and would keep that target. Anything else, such as a refused preview's requests, a changed deployment body or a live template's stale-output delete, still logs a would-deny. Enforce never consults the cache; a lost entry (expired, or on another replica) only causes a would-deny log. Off makes no issuance or deletion call, sends no header and creates the group itself.

In Enforce, UCP limits the controller to reads, the issuance, deletion and prune routes and record-bearing deployment `PUT`s. It has no standing Radius resource write or resource-group `PUT`, and the execution runtime refuses any controller mutation without a valid record. A mutation in a group the mapping does not admit therefore fails in UCP even if the controller is compromised. See [controller deployments](ucp.md#controller-deployments).

**This is the controller half only.** UCP's execution runtime [binds controller source records](ucp.md#controller-deployments) on the deployment `PUT` (single use, current policy generation, live source and exact input hash) with the controller host's own source verifier. Enforce controller deployments stay non-functional until isolation readiness is installed (UCP returns `503` for Enforce execution until then), and the authenticated deployment-engine preflight is configured. Runtime binding has in-process unit coverage with fake dependencies, including a host-issued record bound through the runtime with its callbacks, provider children and nested deployments, and the controller's tests use fake UCP endpoints. The full host, controller and engine Enforce path is untested, and there is no envtest or end-to-end coverage.

### Undeclared output pruning

When a live template in Enforce redeploys without an output it used to declare, the coordinator marks that output `PendingDelete` and posts `{source: {namespace, name, uid}}` to UCP's `/internal/execution/sources/prune` route. It sends no output list: the request names only the template, and UCP ignores the template's editable status. [`ControllerHost.PruneSource`](../../pkg/ucp/internal/execution/controller_prune.go) runs the same checks as issuance before it reads any execution state. It verifies the controller caller, activates the enforce epoch, captures and verifies the live source, and checks that the published namespace mapping still admits the source. A source whose deletion lifecycle has started, or that a deleting source owns, returns `409 SourceDeleting`.

UCP then derives the stale set from its own state:

1. **Basis.** UCP takes the latest root deployment record it issued for that exact source UID. Its root operation must be final and succeeded, its source snapshot (generation and spec digest) must equal the live source's, and no other operation of the source may be pending, running or holding a lease. Otherwise UCP reports `blocked` with `NoCompletedDeployment`, `DeploymentInProgress`, `DeploymentNotSucceeded` or `DeploymentOutdated`. A failed, cancelled or in-flight deployment may declare only part of the template, and an older generation's declares another template, so neither yields a stale set.
1. **Declared.** The basis record's non-delete routes, and those of every record issued under it, are the declared outputs.
1. **Stale.** A stale output is an inventory entry the source owns, recorded under the source's namespace subject, whose resource is not declared.
1. **Shared.** A stale output that another source's latest retained deployment declares, or that any active record of another source or of no source routes to, is reported in `shared`.
1. **Report.** An output whose create or delete is still in flight, or that lies outside the active enforce epoch, is reported in `pending`. Every other stale output is reported in `deferred`. UCP deletes none of them.
1. **Bound.** UCP lists output IDs up to 32 KiB of JSON, `shared` first, then `pending`, then `deferred`. It counts the IDs each list leaves out in `sharedOmitted`, `pendingOmitted` and `deferredOmitted`. The response therefore stays within the controller's 64 KiB limit for UCP responses, and every stale output is still counted.

UCP computes the declared and shared outputs in one pass over its records, grouping each record's routes under its root record.

The response reports `pruned` once no stale output remains except shared ones. The coordinator handles each answer as follows. Condition messages give counts that include omitted IDs and name at most 10 outputs, so they stay within the CRD's 32,768-character limit for condition messages.

| UCP answer                              | Template status                                                                                                                                                                                                                                                                                                                                                                                             |
|-----------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `deferred` or `pending`                 | `ReadyPendingCleanup`, `DeletionAuthorized=False/AuthorizationUnavailable` with the retained count, and the coordinator polls.                                                                                                                                                                                                                                                                              |
| `blocked`                               | `ReadyPendingCleanup`, `DeletionAuthorized=False` with the blocked reason, and the coordinator polls.                                                                                                                                                                                                                                                                                                       |
| `pruned`                                | Drops every `PendingDelete` output that is not shared. If none remains, the phase returns to `Ready` and `DeletionAuthorized` is removed. Outputs UCP never recorded, such as those deployed before Enforce, are retained and reported in an `OutputsRetained` event.                                                                                                                                       |
| `pruned` with `shared`                  | Keeps the shared outputs as `PendingDelete`, and sets `DeletionAuthorized=False/OutputShared` with their count and up to 10 of them. If `sharedOmitted` is not zero, it drops no output, because it cannot tell which outputs are shared.                                                                                                                                                                   |
| `pruned` with a declared output         | Keeps a `PendingDelete` output that `status.outputResources` still lists, such as one whose tracker was deleted, because UCP reports only outputs the latest deployment no longer declares. Enforce keeps the spec hash, so the template is not redeployed. It sets `DeletionAuthorized=False/AuthorizationUnavailable`, and the tracker keeps its finalizer until a deployment stops declaring the output. |
| Error, refusal, `dryRun` or no response | Keeps every `PendingDelete` output and the finalizer, sets `DeletionAuthorized=False` with the reason, and retries with backoff.                                                                                                                                                                                                                                                                            |

Off and DryRun do not call the route; the controller still deletes undeclared outputs itself. A request with `preview: true`, or any request while UCP is in `dryRun`, runs the caller, source and namespace checks against the configured mapping, reads no execution state and returns `dryRun`.

**Limitation: prune is preview-only.** UCP deletes no output of a live source. Deletion waits for Stack D's delete executor together with an issuance-wide declaration fence in Stack B that `CreateRecord`, `CreateNestedRecord` and `CreateSourceRecord` write and delete admission checks. Without that fence, a record issued after the scan, by this source or another, could declare a stale output again, a newer source revision could change the declared set, and retention can remove the record that made an output shared. Until then, a template with a stale output stays in `ReadyPendingCleanup` with `DeletionAuthorized=False/AuthorizationUnavailable`, and it keeps its `PendingDelete` outputs and finalizer. Argo CD therefore reports it as `Progressing`.

### Source deletion authority and durable retry contract

[`controller_deletion.go`](../../pkg/ucp/internal/execution/controller_deletion.go) adds authenticated adapters over B's canonical inventory and execution checks. `DeriveSourceDeletion` first reads the exact incarnation through the trusted reader (terminating, or for a template, vanished), then takes the provenance UCP verified and stored when it issued that source's records (see [stored provenance](#stored-provenance)). Only when UCP holds no record for the source does it capture the live terminating source and owner chain; a vanished source with nothing stored is refused with `403 GrantScopeExceeded`. It returns every subject/application/environment partition separately, never using editable spec/status IDs or tracker lists as authority. Every inventory list used during issuance and reuse must carry the captured namespace's workload subject, even when optional user policy is Disabled; a foreign or malformed subject rejects the whole derivation with `GrantScopeExceeded`, not `AuthorizationUnavailable`. Only current, non-pending owned outputs for the exact cluster, namespace UID and source UID supply DELETE routes. `CheckSourceDeletionCallback` checks the stored record's namespace subject and exact source and requires a held root `CallbackAnchor`. B rechecks live ownership by source reference, not the replacement output's subject, alongside its source, lease, route and policy checks; the adapter rechecks the active record and held lease after those final live reads. Mapping narrowing neither prevents inventory-derived cleanup nor triggers deletion automatically.

[`ReconcileSourceDeletion`](../../pkg/ucp/internal/execution/controller_deletion_lifecycle.go) defines the lifecycle; the [source deletion lifecycle](#source-deletion-lifecycle) below implements it. A `SourceDeletionLifecycle` implementation must serialize by exact `SourceRef` and revision: durably install a source/owner creation fence and `Revoking` marker; complete canonical revocation of a sealed work set; settle creation and freeze exact owned inventory in `Cleanup`; persist per-output operation-bound deletion receipts; then record `FinalizerReady` and release only the matching namespace/source UID's finalizer. Retries must finish the sealed revocation set without revoking fresh delete-only records. B's inventory epoch/delete fences and terminal-root cascade retries remain unchanged; they do not implement this per-source lifecycle marker or source-creation fence. An error, ambiguous result, pending inventory or unauthorized/unknown 404 never proves cleanup.

Every delete entry rejects default and configured control-plane source namespaces before reading the source. Deletion then begins from a trusted `DeletingSourceReader` read of the exact live source's `DeletionTimestamp`, UID and live namespace UID, through UCP's existing `get` grant on templates and namespaces. It does not read owners, so an owner that UCP cannot read, or one already deleted, never blocks deletion. Owner bindings come from the provenance UCP verified when it issued each stored record, not from a new owner read. The read grants nothing by itself: it only names the incarnation whose stored work is revoked and whose stored inventory must be empty before release. Live non-deleting sources cannot revoke work, enter cleanup callbacks or begin lifecycle markers. Missing reader capability or failed reads retain finalizers; editable status and annotations cannot supply this check. A stored record bound to the source UID under another namespace UID fails closed. The record-only callback is private, so coordinator callers must use `CheckSourceDeletionCallback`.

`BeginSourceDeletion` pins the owner chain in the marker when deletion begins and never rebinds it on retry. The chain is the stored provenance UCP verified at issuance or, with none stored, a live verified capture of the terminating source. When neither verifies, deletion still begins with no pinned owners. If the current chain is unverifiable or differs from the pinned one, or a live verified capture of the chain differs from it, `DeleteSourceOutput` runs in recovery-only mode: it may recover already verified operation results or receipts but cannot issue a fresh DELETE, and the finalizer stays. `DeriveSourceDeletion` refuses a chain, stored or live, that differs from the marker's pinned chain with `ExecutionRecordNotActive`; an unreadable live chain is no evidence of change, and B reverifies the chain on issuance. Recovery may also complete from an authenticated `VerifiedEmpty` settlement. Authentication and B's callback checks are never bypassed. Cleanup follows the template coordinator's leaf-first order, keeping applications, environments and recipe packs until their dependent tiers finish, regardless of inventory ordering or retries. `VerifiedEmpty` must prove completed revocation, fencing and absence of owned, pending, ambiguous or in-flight creation, including older enforcement epochs; an empty filtered list is insufficient. Output and receipt IDs use lowercase keys matching `model.SameID`.

Tests use real B record/inventory/held-operation checks with trusted source/work fixtures, and a simulated durable lifecycle backend for crash/restart, failure, receipt and verified-empty cases.

### Source deletion lifecycle

[`ControllerSourceDeletions`](../../pkg/ucp/internal/execution/controller_deletion_store.go) is UCP's durable `SourceDeletionLifecycle`. It stores one C-owned marker per source under `UCP.Internal/controllerSourceDeletions`, keyed by cluster, namespace UID and source UID, and advances it with ETag checks so a stale step returns a concurrency error. The controller host's record store wraps `CreateSourceRecord` with its creation fence before and after B's admission:

1. **Revoking.** The marker seals the source's bound records, excluding descendants' delete-only cleanup, and revokes exactly that set. The fence rejects all new work for the source or any source it owns, and the source's own delete-only records, with `409 SourceDeleting`, so the sealed set cannot miss one. A retry finishes the sealed set and never revokes records issued later. A mapped-group ensure that admission started before the fence may still finish; the group stays inside the namespace's mapping. A create still pending keeps the marker here.
1. **Cleanup.** Every operation of the source's ended records must be final, and a cancelled one must also be past its lease, because B's cancel keeps the lease and its holder may act until `expiresAt` plus `LeaseReclaimMargin`. An open operation left by an ended record, for example when B's record-end cascade failed, is cancelled with an ETag-conditional write once its lease has passed `expiresAt` plus B's `LeaseReclaimMargin`. An ended record denies every claim and lease extension, so its holder cannot still act after that point. A running lease is honored until then. B records no source on an inventory holder, so a pending entry whose holder record retention removed, or an unrecorded delete with no holder, cannot be attributed to any source. Such an entry may belong to the source, so it never proves absence: every source's deletion stays in `Revoking`, and every vanished confirmation stays pending, with `503 AuthorizationUnavailable` until an operator resolves the entry. Once no create is pending, ambiguous or in flight, the marker freezes the exact `ListOwnedOutputs` inventory, or stores `VerifiedEmpty`. Each output needs a receipt: a delete under the source's own delete-only record, created after the freeze, whose operation recorded a finished delete and whose inventory entry no longer holds the frozen owner. A failed, ambiguous, pending or still-held delete is never a receipt. Receipts are stored in the marker, so retention of the delete's operation or record does not invalidate them. UCP's [output delete executor](ucp.md#controller-source-deletion) deletes each frozen output through its owning provider, one per step. A step that starts a delete, or finds one accepted and unfinished, reports progress rather than an error. An output outside a Radius plane, such as an AWS or Azure resource, has no routed delete, so it stays here and returns `503 AuthorizationUnavailable`.
1. **FinalizerReady.** The stored receipts and the source's whole inventory are rechecked before the marker records it. Release then reports `released` for that exact source UID until the source is gone.

`POST /internal/execution/sources/delete` serves the lifecycle on the authenticated internal listener, beside [issuance](ucp.md#controller-source-deletion). Each call verifies the controller caller, reads the source through the kube verifier's `CaptureDeletingSource`, which requires a live `DeletionTimestamp` and the live namespace UID from the API server, and advances at most one step. A request with `preview: true` runs the same caller and terminating-source checks, writes nothing and reports `dryRun`, whatever UCP's mode. A live, recreated or moved source returns `403 ExecutionRecordNotActive`. In Enforce the call activates the enforce epoch first, so it is unavailable until Stack D's isolation readiness is installed.

The [template reconciler](../../pkg/controller/reconciler/deploymenttemplate_deletion.go) uses it as follows:

| Mode    | Deleting `DeploymentTemplate`                                                                                                                                                                                                                                                                                                                                                    |
|---------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Off     | Unchanged legacy deletion. No UCP call.                                                                                                                                                                                                                                                                                                                                          |
| DryRun  | One preview request per generation, bounded to 10 seconds, sets `DeletionAuthorized` to `True/DryRunDeletable` or `False` with the would-deny reason, then the legacy deletion runs. The preview does not check cleanup readiness. Its status write is advisory: a failure is logged and the next reconcile previews again.                                                      |
| Enforce | No `DELETE` is sent from status. While UCP works, `DeletionAuthorized=True/CleanupInProgress` and the controller polls. An error, refusal or preview response sets `False` with the reason, keeps the finalizer and retries with backoff. Only `released` retires the template's own trackers, each under UID and resourceVersion preconditions, and then removes its finalizer. |

UCP deletes only outputs it recorded for that source UID. Outputs listed in status that UCP never recorded, such as those deployed before Enforce, are retained and reported in an `OutputsRetained` warning event.

An inventory entry still pending under an ended record never settles: neither its create nor an unrecorded delete can finish without Stack D's executor, so that template stays in `Revoking` and keeps its finalizer. B's `PrepareUnrecordedDelete`/`FinishUnrecordedDelete` do not help here: finishing one without an executor would record a delete that never ran.

#### Stored provenance

B's `DeriveDeleteOnly` and callback admission call the controller's source verifier, which re-reads the live owner chain. UCP's RBAC grants only `get` on namespaces and templates, so an owner UCP cannot read, or a template already gone, would otherwise block cleanup of recorded outputs forever. The host therefore wraps its live verifier in [`deletionVerifier`](../../pkg/ucp/internal/execution/controller_deletion_provenance.go). It runs the live verifier first, and accepts stored provenance in its place only when all of these hold:

- the provenance has no snapshot or audit, as `StoredSourceProvenance` returns it, so a live capture that failed verification never falls back;
- UCP's deletion marker for that exact source is in `Cleanup` or `FinalizerReady`, so creation is fenced and the source's work is revoked and settled;
- the cluster, namespace UID, source and owner bindings equal the provenance stored for that source;
- the trusted reader confirms the same incarnation is terminating or, for a template, gone.

`StoredSourceProvenance` takes the latest non-delete-only record issued to the controller for the source UID, whose provenance UCP verified against the live source and owner chain at issuance. Only when no such record remains does it use the earliest delete-only record, which later derivations cannot displace. Once the marker is sealed, the first read persists that selection in the marker with an ETag-conditional write, and the rest of cleanup reuses it, so retention of the selected record cannot change the owner bindings mid-cleanup. It fails closed with `403 GrantScopeExceeded` if any record or inventory entry binds the source UID to another namespace UID, source key or owner key, or if a record naming it was not issued to the controller. `DeriveDeleteOnly` still binds each derived record to exactly the source's recorded outputs. RBAC is unchanged and nothing is deleted directly; deletion still needs Stack D's executor.

#### Marker collection

When the controller host is ready in Enforce, it removes released markers at most once an hour, with at most 100 trusted reads per run, in age order. Each run resumes after the last marker the previous run read and wraps around, so markers whose source cannot be read do not starve later ones. It removes a `FinalizerReady` marker of a `DeploymentTemplate` only when:

- no execution record names the source UID as its source or an owner;
- no operation or pending inventory mutation remains under the marker's sealed or receipt records;
- no inventory entry records an output of the source UID;
- the trusted reader confirms the template with that UID is gone.

It deletes only at the ETag it read, so a marker that changed is kept until the next run. A source that still exists keeps its marker silently; any other read failure keeps it and is logged once with a count, then retried. A gone UID with no stored records can never get new ones: live issuance needs the live source, and stored-provenance derivation needs a stored record. A recreated template has a new UID and therefore its own marker. Markers of sources in a deleted namespace, which UCP cannot confirm gone, and of other kinds are kept.

#### Orphan trackers

A terminating `DeploymentResource` whose controlling template is missing, or was recreated under another UID, sends `POST /internal/execution/sources/delete` with `vanished: true` and the owner reference's name and UID. UCP never trusts that reference: it reads the namespace and the named template itself, through the kube verifier's `CaptureVanishedSource`, and refuses if a template with that UID still exists, live or terminating, or if any read fails. It then requires its own stored state for that source to be settled: a marker must have reached `FinalizerReady`; without one, every record bound to the source must have ended with its operations final and no inventory entry may be owned by the source or pending under its work. If that state is not settled and UCP holds records or recorded outputs for that exact source UID, UCP begins and advances the source's deletion lifecycle as for a terminating template, deriving cleanup from [stored provenance](#stored-provenance), and releases only at `FinalizerReady`. A UID that names no stored source writes no marker and revokes nothing, so a forged owner reference cannot fence a template. Only a `released` response removes the tracker's finalizer, and nothing is deleted. Off makes no call. DryRun previews the same checks and keeps the legacy release. A tracker with no controlling template, or one whose template is still live, keeps its finalizer in Enforce.

**Moving from Off or DryRun to Enforce.** Drain deletions first. In Off or DryRun, delete the templates you intend to remove and wait for their finalizers and trackers to go, then switch to Enforce. After the switch:

- A template whose outputs were deployed before Enforce leaves them in place on deletion.
- A template whose owner UCP cannot read, or a vanished template, derives delete-only records for its recorded outputs from [stored provenance](#stored-provenance) once it reaches `Cleanup`. If retention already removed every stored record of the source while recorded outputs remain, a terminating template needs its live owner chain and a vanished one is refused, so it keeps its finalizer.
- An inventory entry pending under an ended record keeps the finalizer until that operation is final and past its lease.
- An inventory entry pending under a record that retention removed, or an unrecorded delete, cannot be attributed and keeps every deleting template's finalizer. Before switching, wait for pending creates and deletes to finish so none is left unattributed.
- A tracker with no controlling template keeps its finalizer.
- A recorded AWS or Azure output keeps the finalizer, because UCP deletes only Radius-plane outputs.

For these cases, verify the outputs, remove them manually, then remove the finalizers. Enforce output deletion also needs the runtime's isolation readiness; while the provider revocation check fails, a template deletion with recorded outputs stays `DeletionAuthorized=False` with `AuthorizationUnavailable` and keeps its finalizer.

In Enforce, [`Test_Boundary_ControllerSourceDeletion`](../../test/functional-portable/authz/noncloud/boundaries_test.go) runs against a live DeploymentTemplate. It checks that UCP refuses a non-terminating template, a live template claimed to have vanished, a stale UID and another component's token, that none of those release the finalizer, and that a Kubernetes delete then releases it. Exact-UID output deletion, held-lease and pending-create recovery, and retry after a UCP failure need UCP fault injection, so the `controller_deletion_*` unit and envtest suites in `pkg/ucp/internal/execution` cover them.

### Flux GitOps sources

Radius cannot tell which person wrote a template that Flux delivers. In Enforce, a Flux-created `DeploymentTemplate` therefore gets authority from two administrator-owned settings: the namespace mapping of the namespace it is written to, and a registered GitOps source. A mapping bounds what any template in that namespace can deploy. The source registry bounds which namespaces a Git repository's `radius-gitops-config.yaml` may write, so a repository cannot place templates in another team's namespace.

The controller config's `authorization.gitopsSources` (Helm `global.rbac.gitopsSources`) lists the trusted sources. Each entry names a `GitRepository` by namespace and name, pins its URL and lists the destination namespaces it may write, with a required positive integer `revision` that denial events report. [`pkg/authz/gitops.go`](../../pkg/authz/gitops.go) validates the list strictly at startup: unknown fields, duplicate sources or destinations, empty destination lists, invalid namespace names, URLs with a password, query, fragment or unclean path, and the control-plane namespace as a source or destination all stop the controller. URL comparison lowercases the scheme and host and drops a default port; the user name and path must match exactly, so `platform` and `platform.git` differ. Denials, logs and events never include the URL. The registry is read only at startup; a Helm change rolls the controller through the `checksum/gitops-sources` annotation. UCP does not read it, and it adds no UCP authority.

In Enforce, the [`FluxController`](../../pkg/controller/reconciler/flux_controller.go) processes a `GitRepository` in these steps. A denial records a warning event on the `GitRepository` that names the reason and returns without error; the decision repeats when the source changes or the controller restarts.

1. **Source.** The `GitRepository` must match a registered namespace, name and URL, and must not use `spec.include`, whose content the registry does not pin. Otherwise Radius does not fetch the artifact and writes nothing.
1. **Continuity.** [`flux_authorization.go`](../../pkg/controller/reconciler/flux_authorization.go) compares the live repository's UID, spec, generation, owner references and artifact through uncached reads and reads its namespace UID. A change returns an error, so the reconcile retries against the new object. If the repository or its namespace is gone, the reconcile stops without an error, a denial or a retry, in every mode. The controller repeats this check before each template write and each prune delete, so a deletion mid-reconcile keeps earlier writes and skips the rest.
1. **Current artifact.** Flux keeps serving the previous artifact while it reconciles a changed spec, so the artifact must have `Ready=True` for the current generation. Otherwise Radius does not fetch it; the reconcile runs again when the artifact becomes current.
1. **Whole-revision preflight.** After the fetch and config parse, and before any Bicep build or write, every config entry's destination must be permitted for the source, pass the shared `control-plane-namespace` and `system-namespace` admission rules and be mapped to the entry's resource group. Each Bicep and parameters file may read only files inside the artifact: the Bicep JSON-RPC server's `getFileReferences` lists every file the compile reads (`load*` targets, modules, `using` targets and `bicepconfig.json`), and any path outside the artifact, other than a `bicepconfig.json` in an ancestor directory, rejects the revision. That list omits local ARM JSON modules, compile-time imports and direct `extension` paths, so the controller also scans each listed file for `module`, `import ... from`, `using` and `extension` paths and requires each to resolve inside the artifact. A path with an escape sequence or interpolation rejects the revision, because the scan cannot resolve it. If the reference checker fails or times out, the reconcile returns an error and retries the same revision. A template that already exists at a destination must be bound to this source. One violation rejects the whole revision: Radius builds, creates and updates nothing.
1. **Writes.** Radius creates or updates the namespaces and `DeploymentTemplate`s and binds each template to the source. The templates deploy only through the existing execution-record path; the source grant gives Flux no standing UCP authority.
1. **No prune.** Enforce never deletes a template. Binding annotations and `spec.repository` are editable, so they cannot authorize a delete. A bound template that is missing from the config is logged and gets a `TemplateRetained` warning event that asks for an explicit delete. It stays under its namespace mapping until an operator deletes it.

Templates record the repository namespace, repository UID and source namespace UID as binding annotations. Users who can edit a template can edit these annotations. That is acceptable because the binding only lets a source update a template inside a namespace the administrator already permits for that source, and every deployment is still checked against the namespace mapping. A recreated `GitRepository` has a new UID, so templates bound to the old object block the new one's revisions. To adopt them, update their `radapp.io/repository-uid` annotation to the new UID, or delete and let Flux recreate them.

Removing a source or one of its destinations stops future Flux creates and updates there and never deletes templates or deployed resources. Existing templates stay under their namespace mapping until an operator changes or deletes them.

Off ignores the registry and keeps the legacy behavior, including prune. DryRun runs every check, logs and records each would-deny decision as a warning event, and continues with the legacy behavior. Both retain legacy repository-name indexing, filename-only prune membership and same-name update compatibility, and both bind templates they create or update. Foreign template identities and foreign mappings go only to operator logs, never tenant Events. Flux reports through events only and does not write another controller's status.

Known limits:

- The registry pins the repository URL, not its branch, tag, commit or path. Anyone who can push to a trusted repository, or who can edit the `GitRepository` object, is trusted for that source's destinations. Restrict `GitRepository` writes in each source namespace to administrators and the Flux source-controller.
- Local extension paths in an artifact's `bicepconfig.json` and registry module downloads are not confined. The path scan treats every listed file as Bicep, so a non-Bicep `load*` file whose text resembles a declaration with an outside path can be rejected. Bicep still runs in the controller container.
- Kubernetes Flux sources other than `GitRepository` are not processed.
- The preflight reads are not atomic with the writes. A template that appears at a destination after preflight and is not bound to the source is still refused at write time, but entries written earlier in that reconcile stay applied.
- User-facing provenance, per-user authorization and audit forwarding for GitOps changes are tracked in [#13683](https://github.com/radius-project/radius/issues/13683).
- There is no runtime, envtest or Enforce end-to-end coverage of Flux; unit tests use fake clients, and one test runs a locally installed Bicep CLI when present.

### Mapping publication and revocation boundary

Configuration remains a startup snapshot, not a live watch. The [UCP controller host](#ucp-controller-host) publishes through [`RevokeMappingChanges`](../../pkg/ucp/internal/execution/controller_mapping.go) for one or more namespaces. Administrators increase each namespace's positive `revision` on every change. Revocation keeps an empty mapping at a higher revision; deleting a published entry is not revocation.

[`PlanMappingRevocation`](../../pkg/ucp/internal/execution/controller_mapping.go) takes the installation's trusted `authz.Options`, validates and copies two C1 snapshots into an advisory diff and a replacement policy through `Options.NewNamespacePolicy()`. Both the default and custom control-plane source namespace are excluded, even when deployment targets use a distinct cluster. Controller startup uses that same options-aware constructor. The executor compiles the replacement again using this adapter's own trusted source options before logging or publishing it; a plan built for another installation cannot bypass the custom namespace exclusion. The executor does not trust the caller's `before` value: it computes narrowing against the snapshot this adapter last published. It also enumerates persisted source-record namespace names from B's canonical store on **every publication**, including first publish, restart, empty diffs and retries. This revalidates existing active work against current policy even when mappings narrowed while the host was down; retained terminal roots also receive canonical cascade recovery. Additions, reordered targets and case-only changes do not themselves remove authority.

[`ControllerMappingState`](../../pkg/ucp/internal/execution/controller_mapping_state.go) stores C-owned metadata separately from B's unchanged generation object: a target generation and each namespace's revision and canonical content digest. Revisions use decimal strings in storage to preserve all positive `int64` values through JSON backends. Strict decoding rejects malformed metadata. A higher revision can publish; the same revision and digest is idempotent, while different content at the same revision returns `ErrMappingRevisionConflict`. A lower or absent local entry returns `ErrMappingRevisionStale` and cannot overwrite the stored intent. Target case, ordering and duplication do not affect the digest.

The state ETag/create-only CAS is the commit point. A publisher reads B generation G and state S, conditionally commits the merged namespace metadata with target G+1, then advances B through `AdvancePolicyGenerationFrom(G, G+1)` before installing the compiled snapshot and revoking affected older records. CAS losers reread and compare revisions again, for at most four attempts. Any replica finding committed target G+1 rolls B forward and retries cleanup, even with stale local configuration. A state target below G or above G+1 fails closed as `ErrMappingStateUnavailable`; it is never rewritten from local config. A recovering or stale replica may conservatively revoke only non-delete-only records **below** the committed target generation. It cannot cancel records or operations issued at that target. Recovery uses B's canonical revoke/cascade retry engine, never resource deletion.

`RevokeMappingChanges` requires independently verified namespace identities, the issuance store and a protected publisher. It verifies the exact installed policy/generation pair. Configure `ControllerAuthority.VerifyNamespace` before use: its uncached authoritative read must match the supplied namespace UID. Replacement cleanup checks this proof **after selecting each immutable candidate ID**; a delayed observation cannot revoke the replacement namespace's records. Verified replacement still revokes retired-UID records, including delete-only work. Terminal roots always retry canonical cascades, even after readmission. Stale/digest-only recovery instead revokes only older-generation, non-delete-only work. Identity/storage failures require retry without rolling back publication or blocking other verified namespaces.

Off does nothing; DryRun logs would-deny and would-revoke without generation advancement, publication or record writes. Enforce preserves admitted older records' stored active status during ordinary revalidation; conservative crash recovery may revoke them. B's generation is global: every advance makes **all** older policy-bound records ineffective at issuance, reuse and callback checks, even when still admitted by the replacement mapping. They need fresh issuance; active status alone is not authority. Delete-only cleanup remains C4's separate lifecycle. `SetMappingRevocationCondition` changes only a caller-owned condition slice: `WouldRevoke`, `RevocationPending` or `MappingRevoked`; it does not persist Kubernetes status.

Publication and adoption share a process-local fence with issuance and callbacks. Each admission pass checks targets and publication against one captured policy snapshot. Both paths additionally require persisted state target equal to B's generation, matching local revision/digest for the source namespace and the exact installed compiled policy pointer. Missing metadata, stale local config or publication/recovery failure denies as `AuthorizationUnavailable`; user-policy bypass never replaces this check. Read-only host helpers are `ReadControllerMappingState`, `ReadPublishedControllerMappings` and `CheckControllerMappingRevision`. `AdoptControllerMappings` takes trusted raw mappings and current namespace identities, replays canonical recovery, rechecks the exact committed revision and generation, then installs the snapshot. It never advances mapping state or B's generation. Recovery failures keep the adapter unavailable, including on the publisher that originally failed. The recovery-only `Store.RecoverControllerMappings(ctx, clusterID, generation, namespaces, verify)` also supports host retries: its captured generation cap cannot exceed the committed generation. Recovery progresses only within host-supplied, live-verified namespaces; missing identities fail readiness without cancelling their work. It preserves current-UID work issued at or above that cap and current-UID delete-only work, but completes retired-UID revocation with fresh replacement proof. It never deletes resources. The [UCP controller host](#ucp-controller-host) adopts matching state or calls `RevokeMappingChanges` to finish recovery and publish.

Missing mapping state permits publication only at B generation 0. Only mapping publication advances B, and it commits the state first, so generation 0 proves no state was ever published. Execution records, operations or inventory written before the first publication, for example after a failed first attempt or while the host could not be constructed, do not block it. UCP bootstraps the state from its own administrator-owned configuration through the same create-only commit and advance to generation 1, so no earlier record gains mapping authority; a crash between the two steps rolls forward like any other publication. Existing mode-fence startup metadata does not establish a mapping history. Missing mapping state at a later generation means the row was lost: UCP fails closed without advancing B or recreating the row, because recreating it could replay a stale configuration ([#14239](https://github.com/radius-project/radius/issues/14239)). `CheckControllerMappingPublication` applies the same read-only eligibility check for compatibility diagnostics: Off and DryRun log unavailable storage as unavailable, not as a policy would-deny, and eligible first publication produces no would-deny. Neither mode writes.

**Finding #2 is closed for publication**, including stale configuration replay, by persisted administrator revisions and the two-record roll-forward protocol, not the process-local mutex. Tests cover conflicting and stale revisions, idempotency, concurrent highest-revision publication, interrupted generation advance, malformed/inconsistent state, adoption, and stale recovery leaving current-generation records and operations intact. The [UCP controller host](#ucp-controller-host) owns startup recovery and retry from UCP's own configuration.

B's remaining gaps are separate: lease claim and holder checks do not compare policy generations. Already claimed work is bounded by its lease and by canonical `RevokeNamespace`; advancing alone does not cancel it. Also, `FindActiveRecord` compares records against the **current persisted generation**, not a caller's pinned snapshot generation, and accepts no expected-generation argument. Hosts must not treat a lookup result as proof that it belongs to their evaluated snapshot. C2's controller issuance passes its pinned generation through `CreateSourceRecord` instead. Neither gap is repaired by C3's publication CAS.

### UCP controller host

When component authorization is not `off`, UCP runs a [`ControllerHost`](../../pkg/ucp/internal/execution/controller_host.go) built by [`controllerhost.go`](../../pkg/ucp/controllerhost.go). Its `ControllerAuthority` uses the canonical execution store, a `kubernetes.SourceVerifier` on an uncached client for UCP's own cluster (cluster ID `radius-control-plane`, in-cluster service-account credentials only, with a 30-second request timeout), the `controller.<namespace>.svc` identity and an atomically replaced `NamespacePolicySource` snapshot. Its only grant is the administrator-owned `authorization.namespaceMappings` in UCP's configuration, which the chart renders from `global.rbac.namespaceMappings` into both UCP and the controller. No user policy overlay is installed, so controller authority never requires user-facing role assignments. An invalid mapping fails `LoadConfig`, so UCP does not start. A UCP outside a pod never uses a local kubeconfig, whose current context may name another cluster, so it has no controller authority. Later host-construction or publication failures are logged and leave UCP serving with controller authority unavailable.

`Authority` returns `ErrControllerAuthorityUnavailable` until a publication completes. Each attempt resolves stored and configured namespace identities through the uncached live reader, then runs `RevokeMappingChanges`, or `AdoptControllerMappings` after this process's first complete scan. A missing identity keeps the host unavailable. A stale (lower or missing revision) or conflicting (same revision, different content) configuration never publishes, and the whole replica stays unavailable. Each retry still rolls forward committed intent and revokes older-generation, non-delete-only work, so a newer publisher that crashed before its scan cannot leave old work claimable. Otherwise `RevokeMappingChanges` rolls forward committed intent, commits and advances only for a higher revision, publishes the snapshot and scans every namespace with stored records or a mapping. An unchanged restart writes nothing but still scans. The first publication succeeds at B generation 0 even when execution work already exists; a lost mapping state at a later generation stays unavailable (see [mapping publication](#mapping-publication-and-revocation-boundary)). Failures retry with backoff from 1 second to 1 minute. Every 30 seconds afterwards, the host compares B's generation and the committed state target with its snapshot. On drift or a failed read it becomes unavailable, then adopts matching state (replaying recovery, without state or generation writes) or reruns `RevokeMappingChanges`, which also completes intent left by a publisher that died before advancing. Mappings are read only at startup; the `checksum/namespace-mappings` pod annotation restarts UCP and the controller when they change. DryRun only logs.

Namespace identities are read live before the scan. Only the API server's `NotFound` status for that core namespace means deletion; it resolves to a fresh UID, so all its work is revoked. Any other error, including a generic 404 from a proxy or a read that exceeds the host's 30-second bound, leaves the host unavailable and retries. The host also sets `VerifyNamespace` to the same uncached read, so C3 rechecks each mismatched record's namespace live before revoking it; a namespace recreated during the scan keeps its newly admitted records.

The UCP ClusterRole grants `get` only on core `namespaces` and `radapp.io` `deploymenttemplates` in non-off modes. These are read permissions, not an owner allowlist: the verifier follows any readable owner chain, and an owner UCP cannot read fails closed. Source deletion reads the terminating template and its namespace through the same grant. No runtime watcher, revocation route or mapping CRD is installed, and source changes remain denied by `SourceVerifier.ErrSourceChanged`.

The host serves [controller issuance](#controller-source-deployment) through [`controller_issue.go`](../../pkg/ucp/internal/execution/controller_issue.go). `Issue` requires a published authority and the verified controller caller, then calls `IssueSource`; `Preview` runs the same caller, source, mapping and request checks without minting a record; the route previews whenever the request sets `preview` or UCP is not in Enforce. `IssueSource` requires this replica's published mapping state to match the persisted state before it checks the request and again in admission, before it creates the resource group, so a stale or conflicting replica neither issues nor creates a group. The host's work resolver accepts only work carrying a captured controller source. It reloads that template's inputs, requires the `PUT` to target the template's deployment scope with a body canonically equal to its normalized deployment, and only then delegates to the deployment-engine `PreflightResolver`. The host plans that work with the execution runtime's slot key, read only from the mounted `radius-execution-slot-key` Secret, and the same environment scope reader, so a controller record is planned as the runtime plans other work. Without the resolver, a valid slot key or the environment reader, issuance is `AuthorizationUnavailable` while publication and revocation continue. `ControllerHost.Sources` exports the controller component, cluster ID and live verifier, and UCP passes the cluster ID and verifier to the execution runtime, which binds the controller's deployment `PUT` against the same source. The host also uses the runtime's Azure metadata lookup, so it plans work as the runtime does. Unit tests use fake sources and the in-memory store; they do not establish runtime Enforce or envtest coverage.

## Invariants And Constraints

- Reconciler logic should stay idempotent.
- Only the template coordinator dispatches external operations; passive tracker removal is not proof of output deletion.
- Persist operation intent before dispatch and preserve uncertain outcomes rather than replaying them.
- Do not deploy replacements while an earlier DELETE can still affect their resource ID.
- Cluster watch logic should stay in reconcilers, not in provider HTTP layers.
- Radius API calls from reconcilers should use the configured UCP connection.
- Manager registration is the single place to confirm which controllers are part
  of the binary.

## Change This Safely

### Upgrading Before Enabling Secret References

Helm does not upgrade CRDs under `crds/`, and the startup migration adds coordinator/provenance fields only, not the Secret-reference fields. Do not enable references through a normal Helm upgrade alone: an older schema can prune `spec.parameterReferences` before the controller receives the object. Use the CRDs and controller image from the same implementation revision. The following commands run from that revision's repository root and require `kubectl` and `jq`; select the affected cluster explicitly.

1. Pause Flux, Argo CD, and other writers of DeploymentTemplates. Save existing templates and trackers in restricted storage and establish the outcome of in-flight operations before upgrading. Stop every controller instance; for the standard chart:

   ```bash
   CONTEXT=your-cluster
   CONTROL_NAMESPACE=radius-system
   NAMESPACE=your-application-namespace
   kubectl --context "$CONTEXT" -n "$CONTROL_NAMESPACE" scale deployment/controller --replicas=0
   kubectl --context "$CONTEXT" -n "$CONTROL_NAMESPACE" rollout status deployment/controller
   kubectl --context "$CONTEXT" -n "$CONTROL_NAMESPACE" wait --for=delete pod \
     -l app.kubernetes.io/name=controller --timeout=120s
   ```

2. With the old controllers stopped, apply both generated CRDs. Do not delete/recreate the CRDs or clear existing status/finalizers. If server-side apply reports ownership conflicts, stop and have the platform administrator review the conflicting schema changes rather than forcing ownership.

   ```bash
   kubectl --context "$CONTEXT" apply --server-side --field-manager=radius-secret-input-upgrade \
     -f deploy/Chart/crds/radius/radapp.io_deploymenttemplates.yaml \
     -f deploy/Chart/crds/radius/radapp.io_deploymentresources.yaml
   kubectl --context "$CONTEXT" wait --for=condition=Established --timeout=60s \
     crd/deploymenttemplates.radapp.io crd/deploymentresources.radapp.io
   ```

3. Verify the served `v1alpha3` schemas before starting the new controller or applying reference-bound objects. The checks must exit successfully; `Established` alone does not establish that the new fields exist.

   ```bash
   kubectl --context "$CONTEXT" get crd deploymenttemplates.radapp.io -o json |
     jq -e '.spec.versions[] | select(.name == "v1alpha3" and .served) |
       .schema.openAPIV3Schema.properties as $p |
       ($p.spec.properties.parameterReferences.additionalProperties.properties.secretKeyRef.properties as $r |
         $r.name.type == "string" and $r.key.type == "string") and
       $p.status.properties.attemptedInputRevision.type == "string" and
       $p.status.properties.appliedInputRevision.type == "string" and
       $p.status.properties.pendingSubmission.type == "string" and
       $p.status.properties.coordinator.type == "object" and
       $p.status.properties.operation.properties.deploymentId.type == "string"'
   kubectl --context "$CONTEXT" get crd deploymentresources.radapp.io -o json |
     jq -e '.spec.versions[] | select(.name == "v1alpha3" and .served) |
       .schema.openAPIV3Schema.properties.status.properties as $p |
       $p.operation.properties.deploymentId.type == "string" and
       $p.provisionedResourceID.type == "string"'
   ```

4. Start only the matching new controller, with the standard single replica. Provision namespace-local Secrets, reader accounts, and RBAC before resuming writers. Apply a reference-bound manifest first with server-side dry run (`kubectl --context "$CONTEXT" -n "$NAMESPACE" apply --dry-run=server -f app.yaml -o yaml`) and confirm `spec.parameterReferences` survives unchanged. Reapply any manifests previously sent to an old schema; updating a CRD cannot restore pruned fields. Resume writers only after confirming the deployed template retains its references and the controller reports the expected input/deployment state. Do not put credential values into schema-verification commands.

### Recovering A Stalled Template

If a PUT operation status disappears, the controller retains the token and follows the original deployment ID. If that deployment record is also missing, the coordinator enters `Blocked` rather than treating unknown inventory as empty. A missing DELETE operation status also blocks cleanup: an operation-status 404 does not establish that the target is gone or that a late DELETE cannot remove its replacement. In both cases the controller retains the output ledger and finalizer for recovery.

In Enforce, the coordinator's `resourceID` and `recordID` name the confined deployment and the single-use execution record the `PUT` carried. When establishing the outcome, check UCP's server-side records for whether that execution record's root operation was bound to that deployment ID. A record that was never bound admitted nothing; a bound record means UCP forwarded the request to the engine, which may have created outputs. The controller never replays the record, so a repaired attempt issues a fresh one.

There is no automatic reset command for `Blocked`. Restarting the controller or editing the template does not unblock it. Recovery is an administrator operation requiring status-subresource access and evidence about the original external request, not just the current existence of an output.

1. Select the affected cluster explicitly. Save the template and its tracker objects in restricted local storage; resume tokens are sensitive operational data. Record the template UID, resource version, coordinator message, target/deployment ID, submitted hash, operation kind/token, complete ledger, and tracker provenance. For example:

   ```bash
   CONTEXT=your-cluster
   CONTROL_NAMESPACE=radius-system
   NAMESPACE=your-application-namespace
   TEMPLATE=your-template
   umask 077
   kubectl --context "$CONTEXT" -n "$NAMESPACE" get deploymenttemplate "$TEMPLATE" -o json > template-before.json
   kubectl --context "$CONTEXT" -n "$NAMESPACE" get deploymentresources -o json > trackers-before.json
   ```

2. Pause GitOps and other writers for the affected deployment and controller. Stop every controller instance before any manual status repair, including custom installations; with the standard chart, scale `deployment/controller` in the control-plane namespace to zero and wait for its Pods to exit. This stops reconciliation, not requests already running in UCP or Kubernetes. Keep the saved inventory and finalizers intact.
3. Establish the request outcome using the deployment/operation APIs and server-side request records for the exact target and operation. Check Kubernetes output identities in their actual namespaces and clusters where applicable. A missing object, an empty token, or membership in the template's inventory does not prove a request was never accepted or cannot complete later. Account for all outputs created before a failed PUT, and preserve the union of existing ledger entries and newly established outputs; do not replace the ledger with only the objects visible in one read.
4. Choose the recovery path below. If evidence cannot establish the target, outcome, and complete inventory, leave the template stopped in its recovery state and involve a Radius maintainer. There is no supported generic repair for that uncertainty.
5. After a reviewed repair, restart only the current coordinator version, restore the standard single replica, and keep other writers paused until verification completes. For a saved DELETE token, confirm polling continues without a replacement PUT until deletion finishes. For a PUT, confirm its inventory is committed before trackers appear. For a live template, verify `Ready`, a current spec hash, no outstanding operation or pending cleanup, and matching tracker provenance and external outputs. For a deleting template, verify its recorded outputs are gone before its finalizer/template disappears. Check events and logs for renewed recovery errors before resuming writers.

**Saved token example.** Suppose a `Blocked` template retains a verified Radius DELETE token and its original target remains `PendingDelete`. A maintainer has confirmed from the original request records that the token belongs to that target, and that no other blocking identity/schema issue needs repair. After stopping the controller, take a fresh snapshot and change only the phase to `DeleteRunning`; retain the operation, target, ledger, hash, and finalizers. The following guarded status patch illustrates this narrow case; it is not appropriate for Kubernetes DELETEs, tokenless requests, or unverified legacy tokens. It requires `jq` and a `kubectl` version supporting `--subresource=status`.

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" get deploymenttemplate "$TEMPLATE" -o json > template-recovery.json
jq -e '
  .status.coordinator.phase == "Blocked" and
  .status.operation.operationKind == "DELETE" and
  ((.status.operation.resumeToken | length) > 0) and
  (.status.coordinator.resourceID | startswith("/planes/radius/")) and
  (.status.coordinator.resourceID as $target |
    any(.status.coordinator.outputs[]; .id == $target and .state == "PendingDelete"))
' template-recovery.json &&
jq '[
  {op:"test", path:"/metadata/uid", value:.metadata.uid},
  {op:"test", path:"/metadata/resourceVersion", value:.metadata.resourceVersion},
  {op:"test", path:"/status/coordinator", value:.status.coordinator},
  {op:"test", path:"/status/operation", value:.status.operation},
  {op:"replace", path:"/status/coordinator/phase", value:"DeleteRunning"}
]' template-recovery.json > recovery-patch.json &&
kubectl --context "$CONTEXT" -n "$NAMESPACE" patch deploymenttemplate "$TEMPLATE" \
  --subresource=status --type=json --patch-file=recovery-patch.json
```

The JSON checks protect against concurrent edits; they do not prove token provenance. If a check fails, investigate and repeat the evidence review rather than removing the checks. Read the object back before restarting the controller and verify that only the phase changed. A verified PUT token similarly belongs with `PutRunning`, its original deployment ID, submitted hash, and intact inventory, but requires a separately reviewed repair rather than reusing the DELETE example.

**Interrupted dispatch without a saved token.** Do not change `Blocked` to `Idle` to try the request again. Find the original request using the saved target/deployment ID and server-side records. If its matching resume token can be recovered, use a maintainer-reviewed status repair that binds that token to the original intent. Otherwise, a maintainer must establish terminal completion or definitive nonacceptance and reconcile the complete inventory before planning a repair. This version has no general-purpose tool for that procedure. If an earlier mutation might still complete, resuming new mutations is unsupported.

**Failed PUT with missing inventory.** `PutInventoryPending` is distinct from `Blocked`: it retries the deployment GET automatically while preserving the original token and ID. Repair read permissions/connectivity if those reads fail. If the backend omits or returns null `outputResources`, automatic recovery cannot proceed until it exposes authoritative inventory. Do not insert an empty array, clear the token, or remove the template finalizer just to make deletion finish. Once the backend supplies the complete explicit list, normal reconciliation retains those outputs and proceeds; confirm that transition and subsequent cleanup using the checks above.

### Downgrading The Controller

`Recreate` prevents concurrent controller versions during forward upgrade; it does not migrate coordinator state back to the old model. Older controllers do not understand `status.coordinator.outputs`. Downgrade during any active operation, `Blocked`/`PutInventoryPending` recovery, pending cleanup, template deletion, or incomplete tracker projection is unsupported and can lose cleanup responsibility.

This change provides no in-place downgrade procedure that preserves coordinator-managed workloads. For a planned rollback, use the current controller to drain the managed templates and verify their external outputs, outstanding operations, and tracker objects have been removed before installing an older controller. Deleting templates to drain them is destructive to their workloads, not a zero-downtime rollback. Unresolved recovery prevents a safe drain; do not bypass it by removing finalizers. Pause writers throughout the drain and version change, and do not strip the additive CRD status fields to force compatibility. If workloads must remain, obtain a separately reviewed state-migration procedure from a maintainer rather than using `helm rollback` alone. Runtime downgrade behavior has not been validated by the chart's rollout assertions.

### Packages That Usually Move Together

- `pkg/controller/service.go` and `pkg/controller/reconciler` when adding or
  removing controllers
- `pkg/controller/api` and reconcilers when CRD shape or status handling changes
- SDK client usage and reconciler tests when Radius API calls change

### Suggested Test Scope

- `go test ./pkg/controller/...`
- Pay particular attention to deployment template, deployment resource, and Flux tests in `pkg/controller/reconciler/...`.

## Package Dependency View

```mermaid
graph TD
  Root[cmd/controller/cmd]
  Host[hosting.Host + hostoptions]
  Service[pkg/controller/service.go]
  API[pkg/controller/api]
  Reconcilers[pkg/controller/reconciler]
  SDK[pkg/sdk + pkg/sdk/clients]
  CLIHelpers[pkg/cli/bicep + pkg/cli/filesystem]
  K8S[controller-runtime + client-go + Kubernetes API schemes]
  Flux[fluxcd source-controller API]
  Trace[pkg/components/trace]

  Root --> Host
  Root --> Service
  Root --> Trace
  Service --> API
  Service --> Reconcilers
  Service --> SDK
  Service --> CLIHelpers
  Service --> K8S
  Service --> Flux
  Reconcilers --> API
  Reconcilers --> SDK
  Reconcilers --> CLIHelpers
  Reconcilers --> K8S
  Reconcilers --> Flux
```

The important static seam is `root -> service -> manager/reconcilers`. The
service package owns manager assembly and registration, while the reconciler
packages own the real cluster automation logic.

## Representative Flow

```mermaid
sequenceDiagram
  participant K8S as Kubernetes API
  participant Rec as DeploymentTemplateReconciler
  participant Radius as Radius client / UCP
  participant Deploy as ResourceDeploymentsClient
  participant Status as DeploymentTemplate status
  participant Out as DeploymentResource objects

  K8S->>Rec: reconcile DeploymentTemplate
  Rec->>Status: read coordinator inventory and phase
  alt operation in progress
    Rec->>Deploy: poll token or reference-bound deployment ID
    Deploy-->>Rec: done or still running
    Rec->>Status: update phase, outputs, operation state
    Rec->>Out: project committed inventory into passive trackers
  else update path
    Rec->>Status: persist PUT intent, target, submitted hash
    Rec->>Deploy: create deployment if desired state changed
    Deploy-->>Rec: poller + resume token
    Rec->>Status: store token, or pre-submit intent then deployment ID
  else delete path
    Rec->>Status: persist DELETE intent and output target
    Rec->>Deploy: delete scoped Radius output (Kubernetes outputs use Kubernetes API)
    Deploy-->>Rec: completion or resume token
    Rec->>Status: retain inventory until cleanup completes
    Rec->>Out: retire passive trackers
    Rec->>Status: remove finalizer after inventory drains
  end
```

The representative controller flow is the `DeploymentTemplateReconciler` state
machine. It shows the controller's real role in the system: reconcile cluster
state, use Radius deployment APIs as the backend executor, and project outputs
back into Kubernetes resources.

## Related Docs

- [service-interaction-map.md](service-interaction-map.md)
- [rad-cli.md](rad-cli.md)
