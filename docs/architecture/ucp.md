# UCP Architecture

UCP is the control-plane routing hub for Radius. It accepts ARM-style requests,
identifies the target plane or provider, and either serves UCP behavior,
reverse-proxies the request, or adapts it to an external system.

UCP owns request routing, plane-aware addressing, parts of protocol
translation, and shared control-plane concerns such as API version handling. It
is not the place for resource-type authoring or Kubernetes reconciliation
logic.

## Entry Points

- Binary entry: [cmd/ucpd/main.go](../../cmd/ucpd/main.go)
- Cobra root: [cmd/ucpd/cmd/root.go](../../cmd/ucpd/cmd/root.go)
- Config loading: [pkg/ucp/config.go](../../pkg/ucp/config.go)
- Option construction: [pkg/ucp/options.go](../../pkg/ucp/options.go)
- Server bootstrap: [pkg/ucp/server/server.go](../../pkg/ucp/server/server.go)
- API server wiring: [pkg/ucp/frontend/api/server.go](../../pkg/ucp/frontend/api/server.go)

`cmd/ucpd/cmd/root.go` reads a service config file, constructs UCP options,
creates a logger, builds the server, and hands execution to shared hosting.

## Quick Reference

| Topic            | Start Here                                     |
|------------------|------------------------------------------------|
| Startup          | `cmd/ucpd/cmd/root.go`                         |
| HTTP/API wiring  | `pkg/ucp/frontend/api/server.go`               |
| Top-level routes | `pkg/ucp/frontend/api/routes.go`               |
| Proxy/adaptation | `pkg/ucp/frontend/controller`, `pkg/ucp/proxy` |
| Resource IDs     | `pkg/ucp/resources`                            |

| Test Focus           | Packages                                        |
|----------------------|-------------------------------------------------|
| Unit and route tests | `./pkg/ucp/frontend/...`, `./pkg/ucp/proxy/...` |
| Integration coverage | `./pkg/ucp/integrationtests/...`                |
| Broad safety check   | `./pkg/ucp/...`                                 |

## Core Packages

| Package                    | Responsibility                                 |
|----------------------------|------------------------------------------------|
| `pkg/ucp/frontend`         | HTTP handlers, route registration, API surface |
| `pkg/ucp/proxy`            | request forwarding and proxy helpers           |
| `pkg/ucp/aws`              | AWS-specific adaptation logic                  |
| `pkg/ucp/resources`        | UCP resource ID parsing and construction       |
| `pkg/ucp/datamodel`        | version-agnostic UCP storage model             |
| `pkg/ucp/server`           | service startup and hosting integration        |
| `pkg/ucp/config`           | runtime configuration types                    |
| `pkg/ucp/internal/broker`  | token-only credential broker                   |
| `pkg/ucp/credentialbroker` | credential broker wire types and client        |

## How It Works

The UCP process starts in [cmd/ucpd/cmd/root.go](../../cmd/ucpd/cmd/root.go),
loads config, constructs runtime options, and builds a multi-service host via
[pkg/ucp/server/server.go](../../pkg/ucp/server/server.go).

At request time, the frontend under `pkg/ucp/frontend` decides whether the
request terminates in UCP or is forwarded downstream. The architectural hinge
is `pkg/ucp/resources`: most routing logic is only correct if plane, scope, and
provider segments are parsed consistently.

For UCP-native or ARM-like targets, forwarding can be relatively direct. For
non-ARM targets such as AWS, UCP also performs protocol adaptation rather than
simple proxying.

AWS POST `/:get` reads accept a top-level `name`, which is used as the primary identifier, or, without `name`, the schema's primary identifier or a complete set of `additionalIdentifiers` in the properties. [Read identifier resolution](../../pkg/ucp/frontend/controller/awsproxy/readidentifier.go) sends only the selected secondary identifier set as JSON to Cloud Control `GetResource` and uses the primary identifier returned by AWS for the Radius resource address. It does not construct ARNs or require list permissions for a successful direct read. Only an explicit `UnsupportedActionException` enables paginated `ListResources` fallback, reading candidates whose list properties are incomplete. This compatibility fallback needs list permissions in addition to read permissions and passes request properties as `ResourceModel` for types that require parent scope. No match returns 404; multiple matching resources return 409 and require the caller to supply the primary identifier. Access, validation, and not-found errors from the direct read do not trigger listing. Primary-identifier reads, creates, updates, and deletes do not use this fallback.

GET `.../<alias>` reads UCP's record of the alias, then reads AWS by the identifier in the record. It returns 404 when there is no record. Use POST `/:get` with `name` or named properties to read a resource Radius did not create. See [AWS resource records](../ucp/aws.md#resource-records-and-alias-ids).

UCP calls AWS through Cloud Control, except for types a native handler in `pkg/ucp/aws/native` serves: types with no CloudFormation type, and types Cloud Control can't create in the request's region. Both use the same record and worker. See [Native handlers](../ucp/aws.md#native-handlers).

### Internal endpoint

The Kubernetes APIService endpoint (Service port 443 to container port 9443)
uses the `ucp-cert` certificate. With authorization off, the chart generates it.
Otherwise cert-manager issues it from the namespaced `radius-apiserver-issuer`
as a 24-hour certificate renewed after 16 hours. cert-manager's cainjector
copies `ca.crt` of the `radius-apiserver-ca` Secret, the self-signed CA
certificate, into the APIService `caBundle` and follows each renewal of that CA
without `rad` running; the API server never trusts the `ca.crt` of UCP's
certificate Secret. `rad` writes the current `caBundle` itself, so it verifies
only the current trust, not that cainjector can update the APIService when the
CA renews. On upgrade or rollback from the Helm-generated `ucp-ca`,
`rad` applies `radius-apiserver-ca` and its Issuers with Helm ownership metadata
before the Helm call, waits for cert-manager to issue the CA, and trusts both
CAs through the `radius-apiserver-trust` Secret before Helm reissues UCP's
certificate. It keeps both trusted until every UCP pod serves
a certificate from `radius-apiserver-ca`, and then points the APIService at
`radius-apiserver-ca` and deletes `radius-apiserver-trust`. When authorization
turns off, `rad` instead applies the `ucp-cert` Secret that the target release renders,
trusts its CA alongside `radius-apiserver-ca`, and moves UCP onto it before the
Helm call, so the `ucp-ca` `caBundle` Helm applies matches what UCP serves.
After Helm, once UCP serves `ucp-cert`, `rad` removes its cert-manager inject
annotation and sets the `caBundle` to the CA of `ucp-cert` in one patch guarded
by the APIService's uid and resourceVersion, then deletes the
`radius-apiserver-ca`, `ucp-apiserver-tls` and `radius-apiserver-trust` Secrets,
so cainjector cannot add `radius-apiserver-ca` back. Before that, it deletes
any `radius-apiserver-ca` chain left by an upgrade to authorization on that
stopped before Helm, except objects the applied chart still declares.
`rad` decides which certificate the release serves from the applied
manifest, not from its values, so an older chart that ignores the
authorization values is handled as authorization off. `rad uninstall
kubernetes` deletes the same Secrets after Helm; when that cleanup fails, a
later `rad uninstall kubernetes` finds no Radius release and resumes it. Each delete applies only
when `rad` owns the object and it is unchanged since `rad` read it; otherwise
`rad` leaves it and warns. In the
`selfSigned` certificate mode, the only mode supported today, this CA is
separate from the `radius-ca` that signs component server certificates, and no
Radius component trusts it.
UCP reloads it without a restart. When
the authorization mode is `dryRun` or `enforce`, UCP also serves the same routes
on a separate internal port, 9444 (Service port name `internal`, config
`server.internalPort`), for traffic from other Radius components. That endpoint
uses `mtls.ListenAndServe` with UCP's `ucp-spiffe` server certificate, requires
a ServiceAccount token with audience `ucp`, accepts any Radius component identity,
and reloads certificates without a restart. See
[Shared Runtime And ARM-RPC](shared-runtime-and-armrpc.md#internal-component-authorization).

In `off` mode the aggregation server serves a static certificate and key. In `dryRun` and `enforce`, it reloads the `ucp-cert` certificate and key without reading `ca.crt`. Each handshake captures one generation and preserves the authenticator's request-header client policy. Requests on pooled connections require that their original serving generation is still valid. Replacing the pair retires the old generation: the next request on each pooled connection is still served while the old pair is unexpired, but the response closes the connection (HTTP/1.1) or starts a graceful GOAWAY (HTTP/2), so later requests handshake with the current pair. An expired old pair or an invalid projection fails the request with `503`; repairing the projection cannot revive the old generation. Serving-certificate renewal does not itself migrate the legacy CA or prove aggregator adoption.

Steady-state selfSigned injection follows `radius-apiserver-ca/ca.crt`; BYO uses the public-only `radius-apiserver-trust` Secret. A journal-bound rotation selects its own public source. [Ordinary reconciliation](../../pkg/cli/helm/certificate_aggregation_trust.go) observes the exact selected DER set without deleting this source or racing a merging injector with unconditional patches. It then inventories the actual Service, EndpointSlices, Deployment, ServiceAccount and selected Pods before and after TLS-only serving measurements. This is observed convergence, not protection against future shared-controller writes.

The [schema4 model](../../pkg/cli/helm/certificate_lifecycle.go) pins independent internal and aggregation anchors, issuers, public sources and observed identities. The [chart resolver](../../deploy/Chart/templates/_rotation.tpl) rejects active or legacy journals and accepts only compatible completed snapshots with matching UID, ownership, journal binding and exact bytes. Unrelated metadata updates do not invalidate a completed snapshot; active phases retain their exact observed revision. The executor renders staged issuers from the selected chart under recorded resource intent, then reconciles the original chart after retirement.

The production rotation entrypoint performs read-only A9 target preparation and then fails before Lease, import, journal or source writes. Production authority-specific reporting and authorized acquisition are incomplete, including actual Kubernetes aggregator cache adoption. The wired exact-Pod serving observer cannot substitute for that evidence. The CLI must not mint or extract component tokens, impersonate UCP, forward API credentials to workloads or add an anonymous proof route. Explicit legacy proof configuration also fails UCP startup; the old metrics proof endpoint is not an available observation path.

Fresh enabled CLI bootstrap uses Kubernetes/cert-manager public state to stage roots and permanent public trust before applying the full chart; it does not require workload observer credentials. Legacy rotation/bootstrap implementations are removed, and any legacy journal or namespace creation marker requires recovery with the matching pre-token release. The shared [operation guard](../../pkg/cli/helm/certificate_rotation_operation.go) protects supported writes with ownership, cancellation and conditional-write checks. A11 provider journals remain fail-closed without their full validator. Automatic issuer transitions and expired-anchor recovery remain unsupported. See [the chart's lifecycle limits](../../deploy/Chart/README.md#internal-service-certificate-modes); no local fixture establishes live issuance, compatible-image, HA, compromise-recovery or full incident-response acceptance.

### Execution records and operations

An execution record lets UCP delegate one approved piece of work to other Radius components without giving them standing authority. It pins the approval: the submitter, the initiating subject, the approved actions and targets, the application, the environment and the template digest. An operation is one step of a record, assigned to one component.

Any component can read records through [`pkg/authz/execution`](../../pkg/authz/execution), but only UCP writes them, through [`pkg/ucp/internal/execution`](../../pkg/ucp/internal/execution). Changes to stored fields follow the [reader-before-writer release rule](../contributing/contributing-releases/README.md#prerequisites).

Records expire and cannot be extended, and closing, revoking or expiring a record is terminal. UCP periodically deletes ended records and their operations. Record IDs are not credentials and do not replace backend write isolation between components.

If operation creation commits but approval revalidation fails, `OperationCommittedError` carries the operation ID and ETag for recovery. If revalidation finds that the record ended, creation conditionally cancels the inserted operation, including when it missed the record-end scan; recovery failures remain in the returned error. The caller must reread and revalidate that operation instead of creating another; the error grants no permission to execute. Final results must be valid UTF-8 JSON to preserve their bytes on duplicate reads.

Cleanup reports malformed rows by storage key and continues with unrelated rows and records; listing, storage and cancellation failures stop the pass. Both backends read the inventory in pages of 100. PostgreSQL pagination uses `(created_at, id)` to retain tied rows. The Kubernetes backend reads sweep pages (`database.WithSweepPaging`) of at most 100 objects with a list limit and continue token, so each list response is bounded. Each scan still keeps every due row, payload included, until it has read all pages, so cleanup memory grows with the number and size of overdue records and results. Its pages read one snapshot and return the copy reads return when an entry also has a legacy copy. If a continue token expires during a long pass, the pass continues in the latest snapshot. That snapshot can return a row again, for example one that migration moved to a later name; a row returned again with the same ETag is deleted once. An entry that changed in between is caught on the next pass.

#### Approval checks

The approval library issues a record from the fully expanded plan and stores exact permission and target pairs in `Bounds`. `Routes` contains only the executable pairs, not semantic prerequisites. Callback admission checks the authenticated submitter, active record, resolved deployment bounds, executable route and optional live user policy. Application and environment IDs use canonical lowercase comparison; template digests, recipe pins and recorded identities remain exact. Read permissions may be prerequisites. Only write routes create operations; deployment callbacks admit planned reads without one (see [Deployments](#deployments)).

Operation creation separately requires the operation's action and resource to match a pair in both its owning record's `Routes` and `Bounds`; prerequisites alone cannot authorize executable work. Receivers verify both memberships again and compare the delivered input hash. Callback admission alone does not verify a body or operation input. These are library boundaries; production issuance and dispatch are not installed here.

Input hashes use `input:v2:sha256:` and reject the previous format. They bind the method, literal path, API version, conditional headers, exact `Content-Type` and `X-Ms-Arm-Resource-System-Data` header values, canonical JSON body, immutable recipe pin and canonical resolved recipe parameters. Repeated bound headers are rejected. Numeric token spelling is preserved because provider decoders distinguish `1` from `1.0` and positive from negative zero. A trusted recipe adapter must supply the complete effective parameters, including environment overrides, in `Input.RecipeParameters` on both approval and verification; this layer does not resolve them or wire a recipe worker. Binding system metadata prevents substitution under the same approval, but does not assert its provenance.

#### Work and leases

A worker must claim an operation through UCP before running it, and only the assigned component can claim it. Claim admission checks that the operation's exact action/resource pair is in both the record's `Routes` and `Bounds` before either acquiring a lease or returning a completed result. A lease never outlives its record, and ending a record cancels its open operations in bounded pages on backends that support pagination. Malformed rows are reported by storage key without blocking other rows; storage failures stop the pass. The scan still traverses unrelated operations, and Kubernetes listing remains unbounded; record-scoped indexing and bounded Kubernetes enumeration are follow-up work. The lease holder may read the dependencies UCP extracts from its bound input and add child operations within the approval, and UCP assigns each child to the component that owns its resource type.

Each successful acquisition returns a fresh 256-bit proof only through `Claim.Attempt()`. The lease stores its SHA-256 digest, never the proof. Later holder checks require the exact component, attempt ID, generation and proof; ordinary reads cannot reconstruct a usable attempt. Extension preserves the proof, while reclaim or release followed by a new claim rotates it. Completed replay returns no attempt. If a claim response is lost, the proof cannot be recovered by rereading: wait for reclaim. A claim whose lease expires during persistence returns `ErrLeaseExpired`, not an acquired claim. Workers must also discard responses whose lease expired in transit and recheck before each step. Proofs belong only in transient authenticated holder calls, not queues, results, persisted callback or inventory state, logs or errors.

#### Nested records

A submitter can issue a nested record for a sub-step, such as a nested deployment. The nested record must narrow its parent: a subset of the approval and no later expiry. Ending a record ends its descendants.

#### Ownership and provenance

[`NewControllerAuthority`](../../pkg/ucp/internal/execution/controller_adapter.go) supplies controller-only adapters over the execution core. It requires the token-verified `controller.<namespace>.svc` and derives `{type: workload, issuer: radius-controller, subject: <source namespace>}` from live captured provenance, never caller-asserted JSON or ambient user groups. Trusted UCP authorization options independently exclude the configured control-plane source namespace, even when deployment targets use another cluster. `ControllerSourceFromContext` returns an isolated copy for a trusted work adapter. `CheckNamespace` checks the application group, exact environment and all expanded targets/references against the current administrator mapping. The required bound input loader also supplies the decoded deployment and Radius provider scopes for mandatory mapping checks before expansion, around persistence and during callbacks; omission from expanded targets cannot hide these scopes. Azure/AWS providers, non-Radius scopes and `DeploymentResource` creation remain denied pending trusted input/reference resolution. Optional live user policy may narrow that bound but cannot replace it, including when Disabled or absent. Component Off and DryRun never issue records; identity-free token-verifier bypasses establish no principal.

The controller policy source returns an immutable `NamespacePolicySnapshot{Policy, PolicyGeneration}` pair. The host publishes the pair atomically and holds its mapping fence across authority calls. C2 pins the snapshot for all issuance admission passes and supplies its generation to `Authority.IssueSource`, so the returned record's `PolicyGeneration` belongs to the evaluated mapping. Callbacks check record/store generation before mapping admission and require each mapping snapshot to match the held record's generation, including after callback resolution. Each callback admission pass checks C3's publication metadata against that same snapshot. Missing or unavailable generations fail closed; stale generations retain `ExecutionRecordNotActive`, even when the new mapping denies the old record's targets. C2 does not advance policy generations. C3's publication helpers advance B's persisted generation before publishing the pair and scanning records with canonical `RevokeControllerMappingBefore`. UCP's [controller host](controller.md#ucp-controller-host) calls them at startup and on generation drift; no reload caller exists.
[`kubernetes.NewSourceVerifier`](../../pkg/authz/kubernetes/source.go) constructs an uncached client from trusted cluster configuration. `CaptureSource` and `VerifySource` check exact namespace/source/owner UIDs, version-independent group/kind identity and source generation/spec snapshots; incomplete, cyclic or ambiguous owner chains deny work. [`LoadDeploymentInputs(ctx, provenance)`](../../pkg/authz/kubernetes/deployment.go) loads isolated `DeploymentInputs{Scope, Deployment}` from that exact live template, preserving JSON numeric token spelling and literal CR parameters and validating required bindings and provider scopes. It rejects duplicate logical provider fields before case-insensitive SDK decoding. Namespace admission also requires the declared `Microsoft.Resources` and `Radius` types in their respective provider slots. It rejects nonempty `spec.parameterReferences` with `ErrSecretParameterReferences` (wrapped in `ErrInvalidDeploymentInputs`); resolved Secret values and versions are not bound to the source record. It checks the intermediate snapshot and verifies the whole chain before and after normalization, refusing creation inputs once the template or namespace is terminating. Generic provenance verification still permits inventory cleanup. An initially missing spec is invalid input; removal after capture is a changed source. These separate reads are not atomic; later issuance and callbacks must check the same provenance. Ownership, editable status and Git audit fields grant no authority.

The adapter's `CheckCallback(ctx, CallbackAnchor, request)` validates the held root's transient winning proof before exposing stored source context, runs core callback checks and rechecks the mapping. After the final live input reads, it rechecks record/ancestor activity, policy generation and lease validity. A record ID, queued/child operation, stale attempt, missing proof or stored digest is insufficient. Source admission reserves the canonical controller identity's namespace and rejects conflicting configuration. Malformed bound inputs remain caller errors, not outages. Trusted source-bound work must retain preflight's body pins and read/write separation; C2 tests compose the real preflight callback resolver to reject changed bodies. UCP's [controller host](controller.md#ucp-controller-host) serves that adapter through the [controller source issuance](#controller-source-issuance) route. Complete reference/target admission and Flux lifecycle hooks remain separate integration work. Recipe creation requires resolved registration references; delete-only finalizers require authoritative inventory, not editable template/tracker status.

The [C4 deletion contract](controller.md#source-deletion-authority-and-durable-retry-contract) requires a trusted live terminating-source read, exact-source callbacks and every inventory-derived DELETE partition, with namespace-subject checks independent of optional user policy. The controller host implements its durable marker, creation fence, verified-empty settlement, operation-bound receipts and finalizer release through the [controller source deletion](#controller-source-deletion) route. Canonical B storage, inventory, routes and fences are unchanged.

`routing.componentOwners` maps resource types to the component that owns them, and only the owner receives child work for a type. Records submitted by the Radius controller carry provenance for their source object, so UCP can revoke them when the object changes or goes away. UCP records the outputs a record creates, delete-only records may remove only those outputs, and after a period in `off` or `dryRun` a mode fence blocks stale deletes until an operator [confirms the restart](../../deploy/Chart/README.md#resuming-enforce-after-off-or-dryrun). Cleanup authority follows the full source identity across a same-ID output replacement even when its recorded subject, application, or environment changes; those fields partition cleanup derivation and policy evaluation but are not live ownership predicates.

#### Execution APIs

When component authorization is not `off`, UCP serves these routes under `<pathBase>/internal/execution`:

| Method | Path                                                                     | Purpose                          |
|--------|--------------------------------------------------------------------------|----------------------------------|
| `GET`  | `/status`                                                                | Mode and missing adapters        |
| `POST` | `/records/{recordId}/nested`                                             | Issue a nested record            |
| `POST` | `/operations/children`                                                   | Create a child operation         |
| `POST` | `/leases/claim`, `/leases/extend`, `/leases/release`, `/leases/complete` | Worker leases                    |
| `POST` | `/sources/issue`                                                         | Issue a controller source record |
| `POST` | `/sources/prune`                                                         | Report undeclared source outputs |

The mutation APIs serve requests only in `enforce`, with their adapters present and a successful live `RuntimeOptions.IsolationReadiness` check. An absent or failing check returns `503 AuthorizationUnavailable` before any fence access, including reuse of an existing enforce epoch. In production the check is the provider revocation gate (see [Provider data access and backend isolation](#provider-data-access-and-backend-isolation)), so execution mutations and deployment approvals serve only while provider write isolation verifies; confirming a latch token alone cannot enable them. `GET /status` remains observational and available. After the initial readiness gate, UCP validates the API version and bounded request input before rechecking isolation and activating the fence, so malformed requests cannot create an epoch. UCP passes an operation to its assigned component in the `X-Radius-Execution-Envelope` header, which it strips from inbound requests and attaches only for the approved input. Its destination matching reuses the mTLS service-host matcher, including case, trailing-dot and service cluster-domain aliases. No other route creates a root record; deployment approval and [direct writes](#direct-writes) issue them. Only an acquired `/leases/claim` response includes `attempt`, with its holder proof; completed replay and losing claims do not. Extend, release, complete and child-operation requests must present that attempt with its canonical proof, or UCP rejects them as invalid requests before reading the lease.

The Radius and Azure proxies reject unanchored mutations from the authenticated deployment-engine submitter in `enforce`, independently of user policy. The fallback runtime retains that submitter identity when adapters are absent. GET/HEAD and unanchored other-component requests remain unchanged, and a user's direct write is bound as described in [Direct writes](#direct-writes); `dryRun` reports would-deny instead of rejecting. Named Azure callbacks also enter the binder and fail closed: this layer does not supply Azure work expansion or forwarding of approved Azure execution envelopes. AWS execution binding belongs to the later AWS-plane integration.

#### Direct writes

A user can create, update, delete or act on a single Radius resource without a deployment, for example a direct SDK `PUT`, `PATCH`, `DELETE` or `listSecrets` on an `Applications.Core/secretStores` resource. In `enforce`, providers admit a write only under a UCP-issued operation (see [Provider data access and backend isolation](#provider-data-access-and-backend-isolation)), so the Radius proxy [binds](../../pkg/ucp/internal/execution/direct.go) such a write before forwarding it. A request qualifies when it is a `PUT`, `PATCH`, `DELETE` or `POST` on a `/planes/radius/` path, carries no execution header, is not a deployment approval, and its caller is not a verified component. The deployment engine's unanchored mutations are still rejected, the controller's requests still take the [controller deployment](#controller-deployments) path, and other components' writes are still forwarded unbound for the receiver to deny.

The write must map to exactly one catalog check on a resource whose owner, from `routing.componentOwners`, is a component other than the deployment engine. A write with no single check, such as a collection-level `POST`, and a write of an unowned or engine-owned type are forwarded unbound, as before. UCP then:

1. requires all deployment-approval adapters and verified provider write isolation, and denies a path not in canonical escaped form with `OperationInputMismatch`;
1. requires a verified initiator, then runs the same user-policy overlay a deployment runs for that one check;
1. issues a **direct** root record: `Approval.Direct` is set, `Submitter` is the owning component, `Actions`, `Targets`, `Bounds` and `Routes` hold only the write's pair, and no application, environment, template digest, bodies, recipe, provenance or parent is recorded (`ValidateDirect`). The record is not policy-bound and has the same lifetime as a deployment record, so an asynchronous provider's worker can still complete the operation; and
1. creates the record's one operation, assigned to the owner and bound to the exact input (method, path, API version, bound headers and canonical body), and forwards the request with its envelope. If the operation cannot be created, UCP revokes the record.

A direct record ends with its write. When the provider answers with a final response, a `2xx` without `Azure-AsyncOperation` or `Location` or any error status, the proxy's envelope transport gives the operation that outcome and closes the record. A `202`, a `2xx` with a status header, or an operation the provider has already handed to its worker (queued under a released lease) is left to the worker, and `CompleteOperation` closes the record when the worker completes the operation. A transport failure leaves the outcome unknown, so the record stays active until it expires. Each direct write has its own record and operation and no execution state locks the resource, so a still-held direct operation does not block a later direct write, delete, asynchronous write or deployment of the same resource; the provider's ETag checks order them. A duplicate delivery of a closed direct operation's envelope is refused because its record is no longer active.

A direct operation cannot be widened. It cannot anchor a deployment callback, have a nested record issued beneath it, or create child operations, so the provider can run only the request the user sent. A caller that is not a verified component and has no verified initiator is now refused by UCP with `401 InvalidAuthenticationInfo`, rather than reaching the provider unbound. In `dryRun`, UCP runs the same checks, logs an `Execution approval preview` with `direct=true` and the outcome `enforce` would reach, and forwards the write unbound; `off` does not inspect it.

Child-operation input bodies are limited to 4 MiB before admission; the larger execution API request limit accommodates both the parent and child input plus their metadata. Provider-write isolation and the non-enforce confirmation token are separate prerequisites: the staging gate does not implement credential revocation or infer isolation from the token.

#### Controller source issuance

`POST /sources/issue`, `POST /sources/delete` and `POST /sources/prune` are the only execution routes the `controller` component may call. Component authorization classifies them as their own route family and grants the controller `POST` on them alone. The controller polls its deployments through its Radius read grant and has no worker, lease, child-operation or callback grant. The request names a `radapp.io` `DeploymentTemplate` by namespace, name and UID, and carries the exact deployment `PUT` the controller will send: method, path without the path base, `api-version`, `Content-Type` and body. Its wire types live in [`pkg/authz/kubernetes/issue.go`](../../pkg/authz/kubernetes/issue.go) so both sides share them. UCP accepts only a JSON `PUT` of a `Microsoft.Resources/deployments` path with `api-version=2020-10-01` and a body within `MaxRoutedBodyBytes`. The path must already use the routing segments UCP's path middleware produces, such as `resourcegroups`, because the runtime hashes the normalized request; any other form is `400`. It rebuilds that request with no other header, so its execution input hash is the hash of the request the controller sends when that request adds only unbound headers.

Nothing in the body is authority. [`ControllerHost.Issue`](../../pkg/ucp/internal/execution/controller_issue.go) requires a published controller authority and the token-verified `controller.<namespace>` caller before it activates the enforce epoch, so the isolation readiness gate applies. `IssueSource` then captures the live source, reloads its inputs, checks the namespace mapping and preflights the work through a resolver that first requires the `PUT` to target the template's deployment scope with a body canonically equal to its normalized deployment. After the mapping admits the planned work, and before it writes the record, `IssueSource` creates the deployment's resource group if it is missing, using the same ID, name, type and location as UCP's resource-group `PUT`; it never overwrites an existing group. Creating a missing group also requires the configured user policy to allow `System.Resources/resourceGroups/write` on that exact group for the controller's namespace subject; a denial writes neither the group nor a record, and an existing group needs no write permission. The controller therefore needs no group write, and a group exists only in a scope the mapping and user policy admitted. A group failure returns `503 AuthorizationUnavailable` and issues no record; if issuance fails later, the empty mapped group stays. The response returns the record ID, its expiry and the input hash.

An unpublished host, a missing preflight resolver, slot key or environment reader, or a failed readiness check returns `503 AuthorizationUnavailable`, a mapping denial returns `403 AuthorizationFailed`, and a changed or recreated source returns `403 ExecutionRecordNotActive`. Component authorization rejects other components before the handler, and the host independently rejects any caller other than the controller with `401 InvalidAuthenticationInfo`. Malformed source inputs, including those found while reloading them after capture, are `400` in both issuance and preview, and a source read outage is `503`. A source in the Radius installation namespace or another reserved controller namespace is `403 AdmissionPolicyDenied` before any source read. In `dryRun`, and for a `preview` request, the route runs the caller, source, mapping and request checks, preflight planning, expanded-target admission and user-policy evaluation without writing, and returns only the input hash, marked `dryRun`. In `off`, it rejects every request.

A request with `verify: {recordId, deploymentId}` and no deployment input only checks ownership, in `dryRun` and `enforce`, and never activates the enforce epoch. UCP captures the live source and loads the record; the ID is only a lookup key. It returns `verified` only if the controller submitted the record, its provenance names the live source UID, and its root operation is bound to exactly the named deployment, which must pass the same deployment-ID validator as issuance. A closed record still verifies. A different submitter, source or deployment is `403 AuthorizationFailed`; a revoked record, or a record or root operation that is missing or removed by retention, is `403 ExecutionRecordNotActive`.

This route only issues. Binding the controller's deployment `PUT` with `X-Radius-Execution-Record` to that record (single use, current policy generation, live source and exact input hash) belongs to the execution runtime, which reads the controller identity and live verifier from `ControllerHost.Sources`. Issuance is unavailable without isolation readiness and the authenticated deployment-engine preflight, so controller deployments in Enforce are not functional end to end.

#### Controller source deletion

`POST /sources/delete` takes the same source key as issuance (namespace, name and UID) and optional `vanished` and `preview` flags, and nothing else. In `enforce`, [`ControllerHost.DeleteSource`](../../pkg/ucp/internal/execution/controller_deletion_route.go) requires a published authority and the verified controller caller, activates the enforce epoch, reads the terminating source and its live namespace UID through the kube verifier without reading owners, and advances the source's durable [deletion lifecycle](controller.md#source-deletion-lifecycle) by one step. The response reports `released` only when UCP holds `FinalizerReady` for that exact source UID. A pending step or unavailable dependency returns `503 AuthorizationUnavailable`, and a live, recreated or moved source returns `403 ExecutionRecordNotActive`; neither proves cleanup. With `preview: true`, or in `dryRun`, the route runs the same caller and terminating-source checks, writes nothing and returns `dryRun`. In `off`, it rejects every request.

With `vanished`, `ReleaseVanishedSource` instead confirms that no template with that UID exists and that UCP's stored state for it is settled with no recorded outputs, so the controller may release an [orphan tracker's](controller.md#orphan-trackers) finalizer. If UCP still holds records or recorded outputs for that exact UID, it begins and advances the template's deletion lifecycle instead; a UID that names no stored source writes no marker and revokes nothing.

The host's source verifier accepts the provenance UCP stored at issuance in place of a failed live owner-chain read, but only once the source's deletion marker reaches `Cleanup` and the trusted reader confirms the same incarnation is terminating or gone, so a template with an unreadable owner, or one already gone, can still [derive cleanup](controller.md#stored-provenance). The marker persists the selected provenance for the rest of cleanup. When ready in Enforce, the host also [collects released markers](controller.md#marker-collection) hourly with a bounded, rotating, ETag-conditional sweep.

The host's record store applies the lifecycle's creation fence to every controller source record, so a deleting source, or a source it owns, cannot obtain new work; issuance then returns `409 SourceDeleting`. No production delete executor is installed, so a source that owns recorded outputs stays in cleanup until Stack D supplies one. A pending inventory entry whose holder record retention removed, or an unrecorded delete, cannot be attributed to a source, so it keeps every source deletion pending rather than proving absence.

#### Controller source pruning

`POST /sources/prune` takes the same source key as issuance (namespace, name and UID) and an optional `preview` flag; UCP rejects any other field. In `enforce`, [`ControllerHost.PruneSource`](../../pkg/ucp/internal/execution/controller_prune.go) runs issuance's caller, live-source and published-mapping checks, activates the enforce epoch, and reports the outputs UCP recorded for that source UID that the source's latest completed, successful deployment of the live revision no longer declares. UCP derives that set from its own inventory and records, never from the request or the template's status, and deletes none of them until a declaration fence covers every issuance path. The response lists `pending`, `deferred` and `shared` outputs up to 32 KiB of JSON, with `shared` first, and counts the IDs it omits from each list in `pendingOmitted`, `deferredOmitted` and `sharedOmitted`. It reports `pruned` when no unshared stale output remains, or names why there is no stale set in `blocked`. A deleting source returns `409 SourceDeleting`, and an unavailable dependency returns `503 AuthorizationUnavailable`. With `preview: true`, or in `dryRun`, the route runs the caller, source and namespace checks against the configured mapping, reads no execution state and returns `dryRun`. In `off`, it rejects every request. See [undeclared output pruning](controller.md#undeclared-output-pruning).

#### Controller policy generation

Several controller replicas can share one store without leader election, so UCP persists a single monotonic controller policy generation. `Store.AdvancePolicyGenerationFrom(ctx, expected, next)` is an atomic compare-and-swap on one object: it writes `next` only when the current generation is `expected`, and `next` must be greater than `expected` and within `[1, 2^53]`. If the current value is anything else, including `next` after an earlier success, the call changes nothing and returns the current value with `ErrStalePolicyGeneration`. So among publishers that read the same generation, exactly one wins and the others must reload policy. A `next` that is out of range or not an increase fails with an invalid-argument error. `Store.AdvancePolicyGeneration(ctx, g)` delegates to it, but treats the current value as a no-op. Two publishers could then advance to the same value and publish different policies under it, so only a single publisher may use it. `Store.PolicyGeneration` returns 0 until the first advance. The store writes only conditionally, on the ETag or resourceVersion of the value it read, or create-only before the first advance. The same code therefore covers the PostgreSQL, Kubernetes API server and in-memory backends.

The controller host must advance the generation before installing a changed namespace policy or revoking older work. C3 first commits administrator revisions in a separate C-owned `ControllerMappingState` object using ETag/create-only CAS, then calls `AdvancePolicyGenerationFrom(G, G+1)`. It never adds fields to B's generation object. A source-bound record that is not delete-only stores its issuance generation, and nested records inherit it. UCP checks the current generation at issuance, after the second admission check (otherwise it revokes the written record), on reuse through `FindActiveRecord`, before and after an operation write, at nested creation, during callback admission and on callback status polls. The AWS plane refuses records carrying provenance. B rejects older snapshots as `ExecutionRecordNotActive` wrapping `ErrStalePolicyGeneration`; C3's stricter persisted-mapping gate can reject them earlier as `AuthorizationUnavailable`. Even admitted older records need fresh issuance after an advance; stored active status alone is not authority.

The stale-replica finding is **closed for publication**: C's state pins target generation and namespace revision/digest. Higher revisions publish; identical content is idempotent; conflicting, lower or absent revisions cannot overwrite intent. Revocation needs a higher-revision empty entry. Any replica rolls committed target G+1 forward; target below G or above G+1 is unavailable. Digest-only recovery touches only older-generation non-delete-only work. Ordinary UID replacement additionally requires `ControllerAuthority.VerifyNamespace` to confirm the proposed current UID through a live authoritative read after each candidate is selected. Terminal roots retry their cascades regardless of readmission. Issuance/callbacks require equal state/B generations and matching installed metadata, using one policy snapshot per admission pass. Read-only `ReadPublishedControllerMappings` and `CheckControllerMappingRevision` inspect host startup state. `AdoptControllerMappings` must finish canonical revocation and cancellation within host-supplied, live-verified namespaces, including retired-UID cleanup, then recheck the committed revision and generation before reporting readiness. Missing namespace proof leaves adoption unavailable without touching that namespace. `Store.RecoverControllerMappings` requires namespace identities and a live verifier for generation-capped recovery-only retries without publishing or resource deletion. Off is unchanged; DryRun logs without writes. See the [publication protocol](controller.md#mapping-publication-and-revocation-boundary). UCP's [controller host](controller.md#ucp-controller-host) runs this publication and recovery at startup with background retry; mappings change only on restart, and no live reload exists.

Delete-only records and records without provenance carry no generation and ignore it, so cleanup survives a narrowed mapping. A source record written before generations existed has none: it stays readable, revocable and removable by cleanup, but authorizes nothing. B still has two separate gaps: lease claims and holder checks do not compare the generation, so work already claimed under an older generation is bounded by its lease and by `RevokeNamespace`; and `FindActiveRecord` checks against the current persisted generation, not a caller's pinned snapshot generation. The lookup takes no expected-generation argument and must not be used as evidence that a returned record belongs to the evaluated snapshot. C2's controller issuance uses `CreateSourceRecord` with the pinned generation instead. C3 does not change either B contract.

#### Controller deployments

The controller calls `IssueSource` with the exact deployment PUT it will send. The record pins that request's input hash, covering body, query and headers, in `Approval.RootInputHash`. The controller then sends the same PUT with the record's ID in `X-Radius-Execution-Record`. UCP selects this path from the verified caller component before any callback parsing, for every controller mutation and every controller request with an execution header. It requires exactly one record header, no attempt or envelope header, and a deployment PUT; any other shape from the controller is denied, including a mutation without a record, which would otherwise be forwarded unbound, and the headers are always stripped before forwarding. The [binding](../../pkg/ucp/internal/execution/deployment_source.go) requires an active controller-submitted, policy-bound record at the current generation, rechecks the source object and the controller's admission, and requires the routed input to match the pinned hash exactly. The record is single use: UCP inserts its root operation create-only under an ID derived from the record ID. A failure after a controller record loads revokes it; a record the controller did not submit is denied without revoking it. `dryRun` runs the same checks without writing, logs a would-deny for a refused request and forwards it unbound, and `off` ignores the header. Controller reads are never bound. Deployment-engine callbacks may act under the controller record's root operation, with the same bounds as any other record. The engine may also create a nested deployment under that root operation. The nested record inherits the controller as submitter, its provenance and its policy generation, must narrow its parent as usual, and gets its own root operation under the same derived ID, so engine callbacks and further nested deployments under it follow the same rules. The controller itself can never act as the engine. UCP enables this path only when it is given the controller's cluster ID and a source verifier (`ControllerSource` in [execution.go](../../pkg/ucp/execution.go)); the component is the `controller` workload identity in the authorization namespace. UCP builds the [controller host](controller.md#ucp-controller-host) first and passes its cluster ID and its single live source verifier, so issuance and binding check the source through the same verifier. The host evaluates the configured user policy before it creates a group or writes a record, and the runtime resolves the host's `radius-controller` namespace subject beside the Kubernetes service-account issuer, so callbacks, provider children and nested deployments under a host-issued record check the same subject. When component authorization is `off` or the host cannot be built, UCP passes neither value and controller deployments fail closed.

Issuance accepts only a deployment directly under the source's scope whose name starts with `deploymenttemplate-<uid>-` for the source's UID. That is input validation, not a name reservation: other writers can create deployments with matching names, so only `verify` against the execution record establishes ownership. A request with `preview` set, or any request outside `enforce`, only runs the checks. Issuance and binding share one deployment-ID validator: a canonical path directly under the source's scope whose name is the UID prefix followed by a 1–12 character alphanumeric suffix, with no escapes, query or fragment delimiters. Binding a policy-bound creation record, and later admissions under it, use the creation-aware source check, so a template or namespace that starts terminating after issuance is refused; delete-only work keeps the generic check that allows cleanup. Binding a source record, and every callback, nested deployment or provider child operation under it, also requires the persisted mapping publication to target the record's policy generation; a nested deployment checks it before its record is issued and again before its operation is returned, and revokes a late failure; a mapping change that has not yet advanced the generation is `AuthorizationUnavailable`. Binding repeats the generation and publication check after the live source read and its storage writes, so a change committed during those slow steps still refuses the request and revokes the record; its root operation is never routed. Issuance rechecks the published mapping immediately before it ensures the group; a narrowing that commits after that check can leave an empty group, but binding refuses the record because the publication no longer targets its generation. The deployment engine can never be the executor or the routed component of a provider child operation: an engine-assigned parent is `403` and an engine-routed child is `503`.

#### Provider data access and backend isolation

In `enforce` mode, providers reach stores and queues only through UCP's internal data-access service ([`pkg/ucp/internal/dataaccess`](../../pkg/ucp/internal/dataaccess/service.go)), and the backends themselves deny direct access:

- **Routing.** `dataAccess.backends` maps each provider to its own store, which only UCP can open. UCP routes each record to the backend of the component that owns its type in `routing.componentOwners`, and denies a component with no configured backend. [`NewComponentCatalog`](../../pkg/ucp/componentrouter.go) builds the type vocabulary from the same table; database registrations never extend it, so an unlisted type fails closed with `GrantScopeExceeded`. `dataAccessQueues` maps components to explicit queue providers, with no default.
- **Provider stores.** [`NewComponentStore`](../../pkg/ucp/dataaccess/component.go) serves owned-type reads, single-type lists and holder-checked status deletes, and denies synchronous writes that have no execution record. [`NewOperationStore`](../../pkg/ucp/dataaccess/bound.go) binds writes to the held operation: a save must be create-only or carry an ETag, and `Query` or an unconditional upsert fails locally. `Resolver.Store` returns the direct store outside `enforce` mode and never falls back. [`NewProviderDatabase`](../../pkg/ucp/config/providerdatabase.go) never opens the provider's own database in `enforce` mode. In `off` and `dryRun` modes providers keep their own stores and queues, because `dryRun` issues no execution records for them to hold.
- **Frontend ingress.** [`FrontendIngress`](../../pkg/ucp/dataaccess/ingress.go) captures each routed write (up to `MaxRoutedBodyBytes`), verifies the envelope with `VerifyRequestFromUCP`, and claims it with `ClaimFrontend` before dispatch. A completed claim returns the stored result. A missing, spoofed or other-component envelope, a non-UCP caller or an input mismatch is denied before any claim or store access.
- **Queue.** Enqueue requires the current holder and the exact server-generated Accepted status from `CreateStatus`. Workers claim a new attempt, reject legacy unbound messages and complete through UCP; a bound completion keeps the worker result's properties.

**Conditional deletes.** Every store adapter gives each write a fresh ETag from [`etag.NewVersion`](../../pkg/ucp/util/etag/etag.go), so an identical save or a delete and recreate never repeats an ETag. Data-access `DeleteResource` requires an ETag and makes exactly one conditional backend delete. The inert delete controllers, `DefaultSyncDelete` and UCP's own resource-provider, resource-type, location and API-version deletes pass the ETag they read, so a concurrent replacement returns `Conflict` instead of being deleted. Those UCP delete controllers remember each operation whose delete conflicted, and their [`OwnsResource`](../../pkg/armrpc/asyncoperation/controller/controller.go) check returns false for it, so the worker leaves the replacement's state alone. Child deletes and the provider's summary delete reconcile with bounded ETag retries: a retry happens only when the summary shrank, and an addition or replacement fails with `Conflict`. Each summary write first rechecks the deleted record's ETag, so a delete whose record a PUT replaced fails with `Conflict` and keeps the replacement's summary metadata. No worker waits on child jobs. Operation-status, inventory-entry and secret-store deletes stay unconditional because they remove no addressable resource.

**Provider revocation before enforce.** In `off` mode providers write their stores directly, skip `PrepareDelete`/`FinishDelete` and publish no fence; only UCP publishes the non-enforce latch. `dryRun` behaves the same way. That is safe only because in `enforce` mode no provider, of any binary version, can write a store:

- On Kubernetes, the chart removes the provider ServiceAccounts' `ucp.dev` `resources` and queue `create` RBAC.
- On PostgreSQL, the StatefulSet sets `RADIUS_PROVIDER_DATABASE_LOGIN=revoked`. The `init-db.sh` postStart hook makes the `applications_rp` and `dynamic_rp` roles `NOLOGIN`, ends their sessions with `pg_terminate_backend` and fails until none remain. It also grants the `ucp` role `CONNECT` and row access on both provider databases, which UCP's data-access backends sign in with. Off and `dryRun` modes restore `LOGIN` and revoke that `ucp` access. Each component has its own password.
- External PostgreSQL, including Entra sign-in, is rejected in `enforce` mode because UCP cannot revoke provider logins there.

[`providerrevocation.Gate`](../../pkg/ucp/providerrevocation/revocation.go) checks live backend state rather than a marker or timer: a SubjectAccessReview for each provider ServiceAccount and write verb, and a PostgreSQL query that no provider role can log in or has a session. An unreachable backend, or a review whose authorizer reports an evaluation error without an explicit denial, also fails. `providerRevocation` in UCP's configuration lists the subjects and is required in `enforce` mode and rejected in `off` and `dryRun`. In `enforce`, [`GateEnforceActivation`](../../pkg/ucp/enforcegate.go) runs the gate before the fence write that starts an epoch, so a failure starts no epoch. [`IsolationReadiness`](../../pkg/ucp/enforcegate.go) adapts the same verifier to `RuntimeOptions.IsolationReadiness`, caching a success for `IsolationReadinessInterval` (5 seconds) and never caching a failure. UCP's production construction (`newExecutionServices`, called from `NewOptions`) passes it in `enforce`, so enforce execution mutations and deployment approvals return `503 AuthorizationUnavailable` while the gate fails. `NewExecutionRuntime` alone passes no check and fails them closed. `off` and `dryRun` open no gate. Revocation fences honest and older providers, not a compromised one: provider ClusterRoles still allow cluster-wide Secret reads and pod creation.

**Provider Secret access.** Providers render workload Secrets and secret stores in application namespaces and keep Terraform state in `tfstate-*` Secrets in `radius-system`, and user Terraform recipes may list Secrets with the provider's identity, so the provider ClusterRoles keep all Secret verbs cluster-wide in every mode. Outside `off` mode the chart restricts only writes: the `radius-control-plane-secrets` ValidatingAdmissionPolicy ([`provider-secret-policy.yaml`](../../deploy/Chart/templates/global/provider-secret-policy.yaml)) stops `applications-rp` and `dynamic-rp` from creating, updating or deleting a Secret named in `radius.authz.controlPlaneSecrets` in the release namespace: `Deny` in `enforce`, `Warn` and `Audit` in `dryRun`. `tfstate-*` Secrets are not on that list. `radius-encryption-key` is read-only for the providers, so in `enforce` the rotation CronJob runs as its own `radius-key-rotation` ServiceAccount. The policy renders only when the cluster serves ValidatingAdmissionPolicy (Kubernetes 1.30+). Admission never sees reads, so a provider can still `get`, `list` and `watch` the control-plane Secrets, including credentials and component tokens. Closing that gap needs a dedicated Terraform state namespace with per-namespace bindings, or Kubernetes access brokered through UCP. `off` and `dryRun` modes keep the `dynamic-rp` rotation identity, so in `dryRun` its key writes produce policy warnings and audit entries.

#### Deployments

In `enforce`, UCP uses the deployment engine's side-effect-free preflight endpoint to expand a user's deployment `PUT`, pins its input and expansion digests in a root approval, and binds the forwarded request to the deployment engine's operation. Nested deployments are expanded through the same preflight and must narrow their parent.

Route write permission alone does not authorize environment use, application attachment, or connections. For each property reference in a write, at root and nested issuance and again at each callback, the resolver adds the check the catalog requires of that reference, such as `use/action` on an environment, `write` on an application, or `connect/action` on a connection source. It rejects a reference that no catalog rule checks with `400`. A slot never replaces any of these checks: a value filled in at run time is still checked as a reference when it names one.

A body value the engine fills in at run time from another resource's output is a **runtime slot**. The engine marks it in the preflight body as `{"$runtime":true}` and reports it as `{path, source, output}`: the JSON Pointer of the value in the body, the plan-local operation that produces it, and the JSON Pointer of the value in that resource's terminal representation. The resolver accepts a slot whose source is a Radius write or nested deployment at the same level that the consuming operation depends on, or a list action described below. A slot that overlaps a secure path, or comes from a read, another level, AWS, or a direct Azure resource, is rejected with `ErrRuntimeSlot`. The approved body stores each slot as `Slots[]{Path, Source, Output}`, with `Source` the resource ID of the source write, and its digest is computed with the slot paths masked. When a source write succeeds, UCP pins on that write's callback operation a digest of the value at each slot's `Output`, never the value itself, from the response the engine consumed: the write's own response when it succeeds synchronously, or the first `200` read of the resource through UCP after an asynchronous write succeeded. Later reads do not change the pinned digests, and an output that response lacks stays missing. At each consuming callback, UCP checks that every slot value matches the digest pinned on the latest succeeded callback operation of its source in the same record. A missing value, a missing or failed source, or a value that differs is denied with `GrantScopeExceeded`, and the denial message names the slot path and says its evidence is missing or mismatched, never the value or digest. The comparison is exact: an output whose key case or date format the engine normalized does not match. The AWS plane records no outputs, so a slotted body is always denied there.

A slot's `source` may also be a list action: a `POST .../list*` on a Radius resource, such as `listSecrets`, or `listOutputsWithSecureValues` on a nested deployment at the same level. The action must be a planned operation that the consuming operation depends on, and `output` is a JSON Pointer into the action's response, such as `/password` or `/credential`. Every value a list action returns is treated as secret, and the preflight body holds `{"$runtime":true}` at its slot. The approved body records the source as `Source` (the resource or deployment ID) and `Action` (the action name).

A value the engine builds from text and outputs, with `format()`, `concat()` or string interpolation, is a **combined slot** `{path, parts, render}`. Each part is exactly `{"text":"..."}` or `{"source":"<operation>","output":"<pointer>"}`. A slot has exactly one of `source`/`output` or `parts`/`render`; the decoder rejects mixed or unknown fields, a slot with no output part, two adjacent text parts, more than 32 parts, and more than `MaxBodySlots` outputs across a body. A text part may be empty only under `concat`. `render` names how the engine renders outputs, and is required:

- `format` renders any value: a string as it is, an integer in decimal, a top-level boolean as `True` or `False`, null as the empty string, a float as Newtonsoft does, and an object or array as compact JSON in response key order with each `"` replaced by `'`.
- `concat` renders only a string, an integer or a boolean (`True`/`False`). A slot with no text parts whose first output is an array is instead in array mode: every output must be an array, and the value must be the arrays joined one level deep in part order.

UCP decodes outputs in response order, renders each one once when it records its evidence, and keeps the digest and byte length of each rendering a slot needs, plus the length of an array output. At the consuming callback, a string value is split deterministically, by the approved text parts and the recorded lengths with no search over candidate splits, and each piece is compared with its output's evidence. An array value must have the summed length, and each slice in part order must match its source array. Missing evidence, a wrong type, or a length, text or digest that differs is denied with the same `runtime slot "<path>" evidence missing or mismatched` message, which names only the path.

UCP keeps evidence of a list action's response on the callback operation it recorded: for a Radius `list*` action, the first `200` response of that action; for `listOutputsWithSecureValues`, the first `200` response after the nested deployment's write succeeded. Later responses never replace it. For these secret outputs UCP stores neither the value nor a plain digest. It stores `SecretOutputs`, each an HMAC-SHA256 under a per-installation key, with the record ID, operation ID, output pointer and rendering mode in the MAC input, so evidence from one record, operation or output never matches another. The key is the `radius-execution-slot-key` Secret, which the chart generates once, keeps across upgrades with `lookup`, and mounts read-only into UCP only, at `/var/secrets/execution-slot/key` (`executionSlotKeyFile` overrides the path). It is never written to the execution store. Without a usable key, UCP still starts, and every slot that reads a secret output is denied; other slots are unaffected. Replacing the key invalidates the evidence of deployments in flight, so their secret slots are denied and the deployment must run again.

Runtime slots do not cover every body Radius accepts without internal authorization. A value derived from an output by any other function, a `deferredParameters` value, a copy loop, and a slot whose source is an AWS or direct Azure resource are still rejected at preflight. These are known parity gaps, tracked in [#14097](https://github.com/radius-project/radius/issues/14097). The rendering rules, including floats, string escaping inside objects and arrays, and array mode, follow the deployment engine's combined and secret slot protocol.

Writes that name credentials work as they do without internal authorization. A gateway's `tls.certificateFrom`, a Bicep setting's `basicAuthSecretId` and a Terraform setting's `terraformrc` credential secret are approved as property references that need `connect/action` on the secret, and each referenced secret is planned as a read within the deployment so the resource provider can fetch it. A callback write that names a credential the approval did not reference is refused. An environment write that declares `providers.aws` or `providers.azure` adds `System.AWS/credentials/use/action` or `System.Azure/credentials/use/action` on the plane to the approval's bounds. That check is evaluated only against the user's policy. With user RBAC off, permission to deploy is enough.

The preflight and callback paths accept the deployment shape the engine already accepts without internal authorization: an inline `template` in `Incremental` mode, with only the `mode`, `parameters`, `providerConfig` and `template` properties. Key Vault parameter references are not supported.

#### Cloud deployments

A deployment can write AWS and Azure resources when its environment declares `providers.aws` or `providers.azure`. The resolver plans each cloud route as a pair of the lowercased UCP resource ID and an action `<lowercased type>/read`, `write` or `delete`. ARM `/subscriptions/...` IDs are normalized to `/planes/azure/azure/subscriptions/...`. Each cloud route stays planned and bound to the record, but it isn't limited to the environment's AWS account and region or its Azure subscription and resource group: a route elsewhere, including one a template reaches through `scope()`, is allowed, and the environment's credential is the only limit, so a scope the credential can't reach fails at the cloud provider as it does when enforcement is off. The environment must still declare the provider of each cloud a route targets; a route on an undeclared cloud is denied with `GrantScopeExceeded`. The declaration comes from the environment write in the same deployment when there is one, and otherwise from a read of the existing environment through the downstream resource provider. A deployment whose environment can't be read fails closed. Each cloud plane the approval uses adds the plane-wide credential-use check to its bounds but not its routes, so the engine can never send a request that only credential use authorizes.

An AWS read by identifier, such as a Bicep `existing` resource, is a `POST .../<collection>/:get`. UCP binds it to the approval as a read of the collection, with the request body pinned to the preflight's body, so the same collection with a different identifier is denied. A read carrying `X-Radius-AWS-Resource-ID` stays unbound. A Radius resource that references a cloud resource gets a dependency read of the cloud target in the same scope; a cloud resource that references a Radius resource is refused with `400`.

Preflight runs before any lease, so the engine has no Azure credential to read the subscription and resource group metadata it needs to expand an Azure-scoped deployment. UCP reads that metadata from Azure Resource Manager with the Azure credential registered in UCP, but only after it authorizes the caller: for a root deployment, the caller must hold the deployment write under user policy; a nested deployment's caller is its parent's engine, which UCP authorized with the parent. UCP doesn't compare the pairs with the environment's Azure scope; the credential limits which pairs it can read. When the deployment's `AzureResourceManager` provider configuration names `/subscriptions/<subscription>/resourceGroups/<group>`, UCP reads that pair first and sends it to the engine's preflight as one `X-Radius-Azure-Metadata` header: base64url without padding of `{"version":1,"targets":[...]}`. If the engine needs another pair, it answers `400` with `details[0].code` `AzureMetadataRequired` and an `additionalInfo` entry of type `RadiusAzureMetadataTargets` whose `info.targets` lists each `{subscriptionId, resourceGroupName}` it needs. UCP strictly validates that answer, reads each pair it hasn't sent, and preflights again with all of them, the provider configuration's pair first. It retries at most three times and sends at most 16 pairs; a round that names no new pair, a fourth request for metadata, or any malformed answer fails closed. The engine trusts the header only on UCP's authenticated call and fails a preflight that needs a pair it was not given. UCP removes the header from every request it receives. If UCP isn't configured to use registered credentials, or a read fails, the deployment is denied with `AuthorizationUnavailable` and the engine isn't called again. A provider configuration's resource group requires the environment to declare Azure, even when no route targets Azure. A provider configuration with more than one `AzureResourceManager` entry is rejected. The metadata is sent only to the engine, and a failed read returns only `AuthorizationUnavailable`, never the metadata or the error's details. The residual risk is that any caller who may deploy can make UCP issue one subscription read and one resource group read for each of up to 16 pairs per request, for any pair the credential can see, and can tell from the response whether those reads succeeded. UCP doesn't rate-limit these reads separately; they follow the rate of the deployment requests that cause them.

The engine calls Azure directly with a token for the environment's Azure credential. The token carries that credential's full permissions and is not narrowed to the approval's routes. The only control on those direct calls is that the token is issued only for an approved, leased execution. Routing the engine through UCP's Azure proxy is follow-up [#14059](https://github.com/radius-project/radius/issues/14059).

A delete-only record removes cloud resources by the IDs in UCP's inventory, even after the environment is gone, since the inventory and not the environment's current scope names what to clean up. The record bounds each delete and the credential use on its plane; delete-only validation accepts no other non-delete bound.

In `enforce`, UCP approves each user's deployment `PUT`, writes the root record and an operation for the deployment engine, and forwards the request with its envelope; in `dryRun`, it logs the preview and forwards the request unchanged. A new approval revokes the same user's previous approval of that deployment. Approval passes the same isolation-readiness gate as the execution APIs and validates the route before activating the fence, so until production supplies a readiness check an `enforce` deployment `PUT` returns `503 AuthorizationUnavailable`. Until the deployment engine implements callbacks, the root operation stays queued until the record expires.

The engine claims the root operation and sends each callback through UCP with its envelope and exactly one `X-Radius-Execution-Attempt: v=2;attemptId=<lowercase UUID>;generation=<n>;proof=<base64url>` header. The header must name the attempt and generation of the lease the engine currently holds on the root operation and carry the proof UCP returned only to that claim's winner; a missing, repeated, malformed, proofless (`v=1`), wrong-proof or stale header is denied with `OperationNotAssigned`. UCP keeps the proof in memory only and strips the header before forwarding, so a provider never receives the engine's proof. A callback body must match a digest pinned at preflight, so a changed non-secure value is denied. A value the engine fills in from another resource's output must be an approved runtime slot whose value matches the output UCP recorded for its source. Each callback step is identified by its route and approved body digest, and a route holds at most one open operation. A body that already succeeded on its route is not forwarded again (`409`), and an older body cannot follow newer work on that route, so a redelivered body can't overwrite a later write. A failed step can retry while it is still the route's latest. A callback `GET` is a read: it is admitted when the preflight planned it, or when it reads a resource the approval plans to write, and it is checked but creates no operation. A provider status or result poll whose body cannot be read in full, or is not a JSON object, leaves the operation open.

UCP's AWS plane requires a record for verified deployment-engine mutations in `enforce`, even when the runtime's adapters are unavailable; `dryRun` reports a missing anchor without blocking. A bound AWS PUT must match the approval's secure-masked body pin, and UCP restores the original body for the controller. Unbound user ingress and standing reads are unchanged. A `POST /:get` read binds to the approval's collection read and body pin; other reads and lists by AWS identifier are not record-bound. AWS work binds only a record, AWS resource alias and action, never a lease attempt: AWS resource and status ingress strips any `X-Radius-Execution-Attempt` header without treating its proof as authority.

The AWS async worker rechecks an accepted operation's record before each run, not each poll within an admitted run. Deferred first-send attempts recheck before every attempt. Retrying an unchanged operation token preserves its original binding, even for an unbound or opposite-action retry; only a new token can replace that authority. Native create cleanup can mutate AWS, so it separately rechecks current write authority before calling the cleaner. In `enforce`, legacy unbound work can still finish polling, but cannot run that cleanup without a valid matching write binding; skipped cleanup is logged for a later deploy to retry. After authorization is turned off, an explicit Off-mode worker binder lets queued work continue unbound; a genuinely missing binder still requeues bound first sends and never authorizes cleanup.

### Component standing permissions

Every request from a verified component on the internal port must also match that component's static allow list in [`components.go`](../../pkg/ucp/authorization/components.go). No component may change planes, resource-type metadata or credentials. `dryRun` logs a denial and `enforce` rejects it.

| Component                       | Allowed                                                                                                                        |
|---------------------------------|--------------------------------------------------------------------------------------------------------------------------------|
| `applications-rp`, `dynamic-rp` | Read metadata and credentials; read and write resources; child operations and leases                                           |
| `controller`                    | Read metadata, resource groups and Radius resources; issue source records; `PUT` a deployment carrying one record header       |
| `bicep-de`                      | Read metadata and Azure credentials; read and write resources and the Azure proxy; nested records, child operations and leases |
| `ucp` and unlisted components   | Nothing                                                                                                                        |

The controller has no standing resource or resource-group write: it may mutate only through a resource-group deployment `PUT` with exactly one `X-Radius-Execution-Record`, which the execution runtime then binds to an issued [source record](#controller-deployments). Because the controller mints no records in `dryRun`, its header-less deployment and resource-group `PUT`s are logged as would-deny there and forwarded.

### Credential broker

[`broker.Broker`](../../pkg/ucp/internal/broker/broker.go) is meant to be the only component that resolves registered UCP AWS and Azure credentials for operation work. It is hosted in UCP next to data access and uses the same verified `ComponentIdentity` (in production, `dataaccess.ContextIdentity` over the internal listener's token or mTLS identity). It has no API that returns a registered secret, no anonymous path and no authorization-mode bypass.

A consumer presents a [`credentialbroker.Grant`](../../pkg/ucp/credentialbroker/types.go): the operation envelope, its claimed attempt and the routed work, including every input field the bound hash covers. Each request runs these steps in order, and nothing reaches a cloud issuer before the first three succeed:

1. `AssignedCallerVerifier.VerifyAssignedCaller`: the verified caller is the assigned holder of a running operation with an unexpired lease of the presented attempt and generation, the input matches the bound hash, `CheckWorkScope` admits the work, and the record is active and unexpired.
2. Scope: the broker reads the record's `Applications.Core` or `Radius.Core` environment and takes its AWS account, or requires an Azure provider. An AWS target may be in any account or region, and the token is issued for the target's region; the issued principal must still be in the environment's account. An Azure target may be in any subscription or resource group. A delete-only AWS operation also uses the environment's account. When its environment or the environment's AWS provider is gone, it uses its inventoried target's account instead, so cleanup of a resource in another account is denied once the environment is deleted. A missing environment or provider is otherwise `CredentialIssuanceDenied`; an unreadable one is `AuthorizationUnavailable`.
3. Issuance through the registered credential.

| Provider | Token                                                                                                                                                                                                 | Scope limit                                                                                                                                | Lifetime                                                                                  |
|----------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------|
| AWS      | [`STSIssuer`](../../pkg/ucp/internal/broker/sts.go): `GetFederationToken` with an allow-all session policy for an IAM user access key, or `AssumeRoleWithWebIdentity` with no session policy for IRSA | None beyond the STS limits below: the token carries the registered identity's permissions. The issued account must equal the environment's | Record expiry, at most one hour by default, but never below the STS minimum of 15 minutes |
| Azure    | Azure Resource Manager token from the registered identity (`UCPCredential`); no other scope is issued                                                                                                 | None: the token carries every permission of the registered identity                                                                        | Set by Entra ID, typically 60–90 minutes; the broker cannot shorten it                    |

Authorization happens at issuance. An issued token stays valid until it expires even after the record is revoked, the lease is reclaimed or the operation ends; revocation stops new tokens only. Consumer adapters re-request through the broker on refresh, which repeats the holder check. Neither token is limited to a region, service, action or resource, so a holder can use it for anything the registered identity may do until it expires.

`GetFederationToken` grants nothing without a session policy, so the broker passes one that allows every action on every resource; it also rejects role and root credentials, so an access key credential must belong to an IAM user. AWS restricts federation-token sessions regardless of the policy: they cannot call IAM API operations and cannot call STS operations other than `GetCallerIdentity`. With a registered access key, a brokered token therefore cannot create or change IAM roles, policies or users, and cannot `sts:AssumeRole` into another account, so Terraform recipes that provision IAM resources or configure an `assume_role` fail in `enforce` mode. IRSA tokens are role sessions and have neither restriction. Register an IRSA credential for those recipes.

[`NewHandler`](../../pkg/ucp/internal/broker/handler.go) serves `POST /internal/credentials/aws/token`, `POST /internal/credentials/azure/token` and `POST /internal/credentials/kubernetes/token` with `Cache-Control: no-store`. It accepts a request body of up to two base64-encoded `MaxRoutedBodyBytes` values (the request body and recipe parameters) plus 64 KiB of grant metadata. Denials are ARM errors with the status from `authz.StatusForCode`; issuer failures are a generic HTTP 500. The handler authenticates nothing itself. [`credentialbroker.NewClient(origin, authz.Options)`](../../pkg/ucp/credentialbroker/client.go) mirrors `dataaccess.NewClient`: it takes UCP's internal origin with no path, rejects `off` mode and an origin scheme that does not match the TLS provider, presents the caller's projected token through `mtls.NewClientTransport(options, "ucp", host)` pinned to that exact authority, accepts no token argument and does not follow redirects. `aws.CredentialsProviderForMode` keeps the registered credential in `off` and `dryRun` modes; `enforce` requires a broker and grant and never falls back to registered credentials.

In `enforce` mode, [`initializeCredentialBroker`](../../pkg/ucp/frontend/api/credentialbroker.go) builds the broker over UCP's database, from which it reads both execution records and environments, and `internalServer` routes every path under `/internal/credentials` to it, behind the internal-identity middleware. In `off` and `dryRun` modes UCP builds no broker and ignores its configuration: `dryRun` binds no execution records, so components keep their standing credentials and nothing can be denied. In `off` the paths fall through to the normal routes; in `dryRun` they answer `503 ExecutionEnforcementRequired` with `Cache-Control: no-store`, so a caller with a lease left by an earlier `enforce` epoch is refused rather than issued a token. The paths are never served on the aggregation endpoint.

Any internal component identity (`ucp`, `applications-rp`, `dynamic-rp`, `controller` and `bicep-de`) can call the endpoints, but the holder check limits each token to the operation's assigned component; any other caller gets 403 `OperationNotAssigned`. The deployment engine calls the Kubernetes and Azure endpoints at `RADIUS_CREDENTIAL_BROKER_URL` (`ucp.<namespace>.svc:9444`, which the chart sets with `de.internalAuth.enabled`) with its held grant, revokes its lease on 403 `ExecutionRecordNotActive` or `OperationNotAssigned`, and fails closed on every other non-success response. The UCP configuration must set both cloud issuers explicitly:

```yaml
credentialBroker:
  aws:
    enabled: true
  azure:
    enabled: false
```

In `enforce` mode, startup fails if the `aws` or `azure` block is missing, if the authorization namespace is empty, or if an enabled cloud issuer runs without `identity.authMethod: UCPCredential`. With no enabled issuer UCP builds no broker, and the token paths return HTTP 503. In `enforce` mode the chart enables `aws` and leaves `azure` disabled, because no Azure consumer can use a brokered token. Enabling an issuer grants tokens to whichever component holds an operation.

Terraform recipe execution takes its credential mode and broker client from `TerraformOptions.CloudCredentials`. The Applications RP and Dynamic RP drivers do not set it yet, so they run with the zero value, which is `off`, and keep reading registered credentials. With `CloudCredentials` in `enforce` mode, Terraform recipe execution never reads registered credentials: every AWS request uses a token for the operation the worker installed with `dataaccess.WithOperation`, and each consumer fails before contacting AWS when no operation or broker is present:

- [`providers.GetBrokeredTerraformProviders`](../../pkg/recipes/terraform/config/providers/brokered.go) renders `access_key`, `secret_key` and `token` into the `aws` provider block. The region comes from the Environment's AWS scope, or from the token when the Environment has none.
- [`resolveBackendAuth`](../../pkg/recipes/terraform/backend_credentials.go) gives the S3 backend `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN` in the execution environment, after the same sanitizing as a registered access key.
- S3 state cleanup in [`backend_cleanup.go`](../../pkg/recipes/terraform/backend_cleanup.go) uses a refreshing broker credential provider. Cleanup is best effort, so a refusal leaves the state object in place and is logged.

Terraform does not refresh the static provider or backend credential, so a plan or apply that runs past the token's expiration (at most one hour) fails partway. The `azurerm` provider, the `azurerm` backend and Azure Storage state cleanup fail closed in `enforce` mode: the broker issues only an Azure Resource Manager access token, which the `azurerm` provider cannot consume and which cannot authorize Blob state access. Azure recipes therefore have no brokered path until the broker issues a scope or credential type they accept. A recipe that sets its own `azurerm` provider configuration in the Environment's recipe configuration skips the generated block.

UCP's own AWS plane, which calls Cloud Control, is meant to use [`Broker.AWSPlaneToken`](../../pkg/ucp/internal/broker/awsplane.go) in-process. UCP's record check on AWS-plane requests binds a [`credentialbroker.AWSPlaneWork`](../../pkg/ucp/credentialbroker/types.go) (record ID, AWS-plane resource ID and routed action) to the request context through an `AWSPlaneBinding`. The caller is UCP by construction, so the broker checks no component identity and no operation lease. It re-reads the record and issues only when all of these hold:

- The record and its ancestors are active and not past `expiresAt`.
- The action and resource are an approved pair in the record's `targets`. A delete-only record also needs a current inventory entry.
- The issued principal is in the environment's AWS account. The resource may be in another account or region, and the token is issued for the resource's region.

The token has the same permissions and lifetime as an operation token. [`ConfigureAWSPlaneCredentials`](../../pkg/ucp/aws/awsplanecredentialprovider.go) leaves the registered credential in `off` and `dryRun` modes, because component `dryRun` binds no records. In `enforce` it replaces `aws.Config.Credentials` with an `AWSPlaneCredentialProvider` that returns `ErrNoBoundRecord` for a call with no bound record and never falls back to the registered credential. It is deliberately not wrapped in the SDK's `CredentialsCache`, which every request shares and which would reuse one record's token for another, so each AWS SDK call is a new STS request. Nothing calls `ConfigureAWSPlaneCredentials` yet: UCP's AWS-plane clients keep the registered credential provider.

#### Kubernetes tokens and remote targets

`Broker.KubernetesToken` issues a Kubernetes TokenRequest token instead of handing a kubeconfig to a resource provider or recipe. Only the broker holds the remote target kubeconfig: a [`RemoteTarget`](../../pkg/ucp/internal/broker/kubernetes.go) uses its credential to request tokens, and the response carries only the token, its expiry, the target server, CA and TLS server name. Without a remote target, the [control-plane issuer](#control-plane-kubernetes-identities) issues tokens on the cluster Radius runs on and leaves the endpoint empty. Each request runs these steps in order:

1. `AssignedCallerVerifier.VerifyAssignedCaller`, as for cloud tokens.
2. The identity comes only from the held operation's UCP-written `origin`: `radius-recipe` for a `recipe` origin and `radius-template` for a `template` origin, never from `approval.recipe`. Step 1 already rejects, with `OperationNotAssigned`, an operation whose origin is missing, invalid or different from `OriginFor` of its record's approval; an operation that reaches selection without a valid origin is `AuthorizationUnavailable`.
3. The broker reads the environment's Kubernetes namespace (`properties.compute.kubernetes.namespace` for `Applications.Core`, `properties.providers.kubernetes.namespace` for `Radius.Core`). A missing or invalid namespace is `CredentialIssuanceDenied`; an unreadable environment is `AuthorizationUnavailable`.
4. Target protection calls `kubeutil.DeploymentTargetAuthorization` unchanged, which compares the live `kube-system` Namespace UIDs of the control-plane and target clusters on every request, without a cache. Distinct UIDs are the only proof of a separate cluster; a failed identity read is `AuthorizationUnavailable`. A target that is the control-plane cluster under another name is `CredentialIssuanceDenied` and is then treated as the control-plane cluster. A control-plane namespace is always `CredentialIssuanceDenied`, and a caller's own `TargetClusterIsDistinct` value is ignored.
5. Issuance through the remote target or, without one, the control-plane issuer. Issuer errors are a generic HTTP 500.

The broker never creates service accounts or RBAC on a remote target, including the `radius-template` RoleBindings that the control-plane issuer maintains in-cluster in environment and application namespaces; they must already exist in a fixed namespace (`TargetIdentities`), and the kubeconfig needs only `create` on `serviceaccounts/token` for the two service accounts and `get` on the `kube-system` Namespace. A failed TokenRequest is logged in UCP with the target service account and namespace (a `NotFound` names the missing service account, a `Forbidden` the missing `create`), while the caller receives a generic HTTP 500. Tokens use the target API server's default audience and no bound object. Their lifetime is the record expiry, at most one hour by default (`MaxKubernetesDuration`), and never below the TokenRequest minimum of 10 minutes, so a token can outlive its record by up to 10 minutes; revocation stops new tokens only. Constructing a broker with a remote target outside `enforce` mode is an error.

Consumers use [`credentialbroker.TargetRESTConfigForMode`](../../pkg/ucp/credentialbroker/kubernetes.go). In `off` and `dryRun` modes it returns the mounted kubeconfig unchanged. In `enforce` it requires a grant and broker, and it returns a `rest.Config` whose bearer token is refreshed through the broker two minutes before expiry. It accepts only https targets and rejects an endpoint change between refreshes.

Not yet done: UCP does not build a Kubernetes issuer from its configuration, and no resource provider or recipe driver calls `TargetRESTConfigForMode`. The token uses the environment namespace, not a per-application namespace. A delete-only operation whose environment is gone is denied. The two-cluster test, `TestRemoteTargetTwoClusters`, runs only when `RADIUS_TEST_EXTERNAL_KUBECONFIG` names a second cluster.

#### Control-plane Kubernetes identities

Without a remote target, [`ControlPlaneIssuer`](../../pkg/ucp/internal/broker/controlplane.go) issues tokens on the cluster UCP runs in, for the two chart-created service accounts in the release namespace that [configSettings](../contributing/contributing-code/contributing-code-control-plane/configSettings.md#2-update-shared-service-options) describes:

- **Template** (`radius-template`): before each token, the issuer makes sure RoleBinding `radius-template` in the environment namespace, and in the application's namespace when the record names an application, grants exactly ClusterRole `radius-template` to the template service account. The broker reads the application namespace from the application's `properties.status.compute.kubernetes.namespace` (the default `<environment namespace>-<application>` or a `kubernetesNamespace` override). It skips the application binding when the application does not exist yet or has no resolved namespace, and denies an application in another environment, an invalid namespace and the control-plane namespace. Environment-scoped records bind only the environment namespace, and no other namespace is ever bound. It repairs extra subjects, and refuses a binding to any other role, the Radius namespace and `kube-` namespaces. The role excludes `escalate`, `bind` and `impersonate`, so the token cannot create ClusterRoles, change namespaces or their labels, or edit admission policies. One service account serves every environment, so after it is bound in two namespaces a template token works in both.
- **Recipe** (`radius-recipe`): bound cluster-wide by the chart to `global.rbac.identities.recipeClusterRole`, `cluster-admin` by default.

UCP's chart grants let it create `serviceaccounts/token` for the two accounts, manage RoleBindings that bind only `radius-template`, and read `kube-system`. Because the recipe account is `cluster-admin` by default, UCP can effectively obtain cluster-admin. UCP does not build this issuer from its configuration yet. `bicep-de` keeps its standing `cluster-admin` binding.

Run the focused tests with `go test ./pkg/ucp/internal/broker/... ./pkg/ucp/credentialbroker/... ./pkg/ucp/aws ./pkg/recipes/terraform/...` and `go test ./pkg/ucp/frontend/api -run CredentialBroker`. The API server tests need `KUBEBUILDER_ASSETS`; `make test` sets it.

### User Authorization Policy Lifecycle

`userAuthorization.enabled: true` in the UCP YAML configuration opts into the policy runtime and request-target observations; omission or `false` leaves `Options.UserAuthorization` nil. This switch is separate from internal component `authorization.mode` and does not enable workload enforcement or change caller-authentication requirements. Reserved policy mutations are rejected independently of this switch.

[NewOptions](../../pkg/ucp/options.go) constructs the existing `PolicyStore` and `PolicyCache` through [PolicyRuntime](../../pkg/ucp/authorization/runtime.go), using the configured `database.Client` (Postgres or API server store in production). The UCP host owns one blocking `PolicyRuntime.Run` call. Startup immediately loads policy and recovers pending intent through the existing store; checks repeat every five seconds. Every cache refresh, including explicit local refreshes and post-commit checks, waits at most five seconds for the refresh gate and is bounded by the thirty-second freshness limit overall, because a later result is unusable. A full load slower than one poll interval therefore completes rather than restarting at the anchor; an earlier caller deadline still applies, and a failed or partial load is never published. The mutation itself retains its caller's context rather than inheriting the refresh deadline. Cancellation stops in-flight reads and the refresh loop; the host joins the loop on shutdown. Local callers own their calls to `Refresh` or `Mutate`, which are also cancelled when the runtime stops.

The policy anchor must already have been initialized through `PolicyInitializer` with a trusted initialization verifier. This layer supplies neither bootstrap principals nor a production initializer or initialization endpoint. A missing anchor, corrupt policy, or failed startup recovery leaves the runtime `Unavailable`, logs the refresh error, and retries; it never creates an anchor, substitutes empty policy, or assumes `Disabled`. Construction errors fail startup. The default UCP wiring uses the release permission catalog, without dynamic registration extensions: persisted unregistered permissions remain inert while known permissions still work; new or updated role definitions must contain only known permissions. The runtime supplies no settings-change guard, so settings changes remain unavailable rather than bypassing rollout prerequisites. Existing trusted bootstrap assignments can support additive changes and explicit same-tuple imperative promotion through the store's safety checks; the runtime does not create them.

`Options.UserAuthorization.State()` is safe even on a nil runtime and returns typed `NotConfigured`, `Unavailable`, or `Fresh` status. `LastKnownMode` is distinct from availability: it is empty until a successful load and is diagnostic, potentially stale information while unavailable. `LastError` exposes the most recent refresh failure and clears after recovery. The attempt's context takes precedence over driver errors: cancellation preserves the previous diagnostic, and an expired deadline records only `context.DeadlineExceeded`. A failed check never renews freshness. At exactly thirty seconds since the start of the last successful check, `Ready` fails and `Evaluate` returns `ErrAuthorizationUnavailable` without decisions. Cancellation also makes the runtime unavailable immediately, even for a young cache.

`Mutate` requires fresh policy independently of workload mode, delegates access and safety checks to the existing store, and immediately checks the committed generation after successful or idempotent writes. A post-commit refresh failure returns `ErrAuthorizationUnavailable` with explicit committed-change context, not success; callers must inspect policy/history before retrying. No HTTP policy-write path is added here. Future handlers must derive identity and actor metadata from trusted server context, protect writes in every mode, and translate authorization unavailability to HTTP 503 rather than using a snapshot directly.

**Readiness scope differs from the design's global readiness proposal:** `Ready` describes authorization readiness only; it does not withdraw the pod from discovery or change the Helm readiness probe. Global withdrawal would also block ordinary `DryRun` workloads, contradicting their nonblocking error behavior. The request layer must choose ordinary workload error behavior explicitly while keeping policy writes protected and evaluator data unavailable; stale policy must never become an allowing decision.

### User Authorization Request Observations

[ObserveRequests](../../pkg/ucp/authorization/requests.go) runs after verified caller authentication and before ARM context construction, module routing, and cloud/Radius proxies. It removes the configured path base for mapping, without modifying request bodies, headers, query strings, or downstream responses. The release catalog maps the HTTP method and target to permission checks. Cloud plane paths follow router ownership and the router's literal segment spelling: Azure paths other than the exact local credential routes record `System.Azure/credentials/use/action` on the plane, and AWS paths under `accounts/{id}/regions/{region}/providers` record `System.AWS/credentials/use/action` on the plane. Paths the observer cannot map are recorded as `indeterminate`. The observer maps the escaped path that the router matches, so percent-escaped spellings are also recorded as `indeterminate`. `PolicyRuntime.EvaluateRequest` reads mode, generation, mapping, and target decisions from one fresh snapshot; unavailable policy returns neither a current mode nor decisions.

Fresh `Disabled` skips workload checks. Fresh `DryRun` logs each target check as `allow` or `wouldDeny`, with `coverage: targetOnly`, permission, target, policy generation, and verified principal when present. These are target-check observations, not complete request authorization grants. Unknown types/actions, unidentified callers, mixed-resource lists, operation polling that needs original request context, and denied parent-list checks requiring per-item filtering produce `indeterminate`, not invented allow/deny decisions. Bodies, query strings, credentials, granting assignment IDs, and role IDs are excluded from these events. Observation and protected-rejection logs run before resource-ID logger enrichment; protected policy targets are redacted even for read decisions, while downstream handlers retain their ordinary resource-ID logging. UCP's logger exempts these observations from zap's production sampling, so a burst of `allow` events can't suppress a `wouldDeny`. Discovery has no resource-content check.

**Unavailable configured policy is explicitly observation-only:** startup failure, missing initialization, stale data at the thirty-second boundary, and runtime cancellation log `AuthorizationUnavailable` and continue ordinary requests. The current mode is unknown, not `Disabled`; `LastKnownMode` is never used to decide. This preserves ordinary `DryRun` availability but is not an enforcement guarantee if a previously loaded mode was `Enforce`. Full enforcement rollout is unsupported: a fresh `Enforce` policy returns HTTP 503 `AuthorizationUnavailable` for workload requests instead of claiming partial enforcement. Discovery remains available.

**No public policy writer is installed.** Mutating methods targeting `Radius.Core/roleDefinitions`, `roleAssignments`, `authorizationSettings`, `accessChanges`, or the private `System.Authorization` namespace are rejected before generic/proxy dispatch in every mode, even when the runtime is absent or unavailable. Missing verified identity returns HTTP 401 `InvalidAuthenticationInfo`; verified users, including administrators, receive HTTP 503 `AuthorizationUnavailable` because the safe writer is not available. Radius components verified on the internal listener have no user identity and receive HTTP 403 `AuthorizationFailed` with a redacted target. Unknown actions, extension scopes, and encoded namespace spelling cannot bypass this guard. This intentionally keeps management unavailable rather than exposing generic writes to the policy store. In particular there is no settings bootstrap implementation: a future writer must require the specific Kubernetes SubjectAccessReview `update` on `authorizationsettings/default` in `api.ucp.dev` in `Disabled`/`DryRun`, plus the existing store safety checks; broad provider access is not a substitute.

The protected-target guard checks successive URL parses, matching the Azure proxy's interpretation of encoded separators and query/fragment delimiters rather than only unescaping percent sequences. It rejects protected targets at each step and fails closed if the target still changes after eight passes. A parse error ends inspection: an ordinary resource name containing a literal percent is not itself a policy mutation, and routing retains responsibility for rejecting invalid requests. The guard does not rewrite the forwarded URL.

Ordinary deployments and their payloads continue unchanged. This layer does not implement deployment delegation, template preflight, reference extraction, PATCH effective-state checks, or response filtering, and does not scan templates or promise atomic rejection of mixed workload/policy deployments before workload side effects. Any attempted policy mutation that returns through UCP, including a deployment's subrequest, hits the same protected guard; there is no public writer or mutable generic resource record that commits policy. Direct access to a downstream component or database remains outside this user-facing boundary and requires the separate internal component authorization boundary.

### User Authorization Inspection

[Inspection](../../pkg/ucp/authorization/inspection_http.go) serves `GET /providers/Radius.Core/whoAmI` and `POST {scope}/providers/Radius.Core/checkAccess` with API version `2025-08-01-preview`, before generic resource/proxy routing. These operations require verified caller identity in every workload mode, including `Disabled`. Missing identity returns HTTP 401; absent, stale, starting, or stopped policy returns HTTP 503 `AuthorizationUnavailable`, never a fabricated `Disabled` response. The observer defers only these inspection operations to their explicit handlers, so they also work with fresh `Enforce` policy without enabling workload enforcement. The protected policy-mutation boundary remains unchanged.

Both layers use the same mount-aware inspection matcher. A single trailing slash remains a local inspection request, including on cloud-plane paths; unsupported scopes fail locally rather than reaching a proxy. Off-mount requests do not receive the inspection exemption from workload observation.

`WhoAmI` returns the stable principal, verified groups, issuer, mode, and whether an installation-wide built-in Radius Administrator assignment matches the caller or their groups. Its optional `warnings` field comes from the same fresh policy: disabled/observation-only/unsupported enforcement, bootstrap-only administrators, and unavailable recovery-grant management. Warnings disclose no assignments or other principals. This slice does not create recovery grants or provide recovery management.

`CheckAccess` evaluates every requested permission and concrete target, preserving request order and returning one generation and mode for the complete batch. Both the authorization to inspect someone else and all returned results use the same immutable snapshot, captured under short read locks; evaluation never holds refresh locks. Before publishing any result, inspection rechecks the captured snapshot's freshness and runtime cancellation, not a newer cache timestamp. Decisions reflect real grants even in `Disabled` and `DryRun`. The scope must be a supported assignment scope, and every target must be within it. Invalid scopes, unknown permissions, malformed or oversized JSON, empty batches, and caller-supplied group memberships fail explicitly. Granting role and assignment identifiers are not returned.

Access-check input is limited to 100 checks per request, 256 characters per principal issuer or permission, 512 per principal subject, 128 per display name, and 2048 per scope or target including its leading slash (2047 for the URL's scope parameter without that slash). Lengths count Unicode characters, matching the TypeSpec/OpenAPI constraints. Principal type is a closed enum (`user`, `group`, `workload`). The 128-character display-label bound follows the authorization resource-name convention; the larger subject bound accommodates Kubernetes service-account identities with a 63-character namespace and a 253-character account name. Issuer and permission bounds leave room for trust domains and catalog names; path bounds accommodate hierarchical IDs without permitting unbounded parsing. Batches and fields are validated before policy access in both the HTTP handler and runtime; violations return HTTP 400 `InvalidRequestContent` with the field and limit, including through the CLI. The 1 MiB JSON body cap remains a separate bound. Split larger batches into separate requests; each response has its own generation, not a cross-request consistency guarantee.

Omitting `principal`, or supplying the exact verified principal tuple within the input limits, checks the caller with their current verified groups. Explicit `principal: null` is invalid input, not omission. The `AccessCheckPrincipal` input bounds do not constrain the verified `Principal` output: `WhoAmI` and omitted-principal self checks preserve full subjects, issuers, and groups without truncation. A different principal first requires `Radius.Core/checkAccess/action` at the inspection scope in every mode; denial is HTTP 403. Another group can be evaluated against its own assignments without enumerating members. Another user or workload returns HTTP 503 `AuthorizationIndeterminate`: the forwarded request cannot establish that other identity's memberships, and dropping unknown groups would produce misleading denials. There is no directory resolver or impersonation delegation in this slice.

Request, principal and check properties require exact, unique JSON field names. Unknown keys, including case variants such as `Principal` or `DisplayName`, and duplicate member names return HTTP 400; neither can overwrite a canonical null field. An omitted display name is valid, but explicit `displayName: null` is not. Scope-length bounds apply to access-check inputs only, not existing policy scope properties, policy-change filters or management URL parameters. The inspection permission-length bound does not constrain existing role definitions, catalog entries or effective-access permission lists. Both `checkAccess` operations use `BoundedAccessCheckRequest`; the existing `AccessCheckRequest` used by installation and scoped `explainAccess` retains its original batch, principal and target contracts without these new bounds. This schema separation does not add an explain-access handler.

The read-only [`rad auth` commands](../../pkg/cli/cmd/auth/auth.go) use the current workspace's normal Kubernetes connection and generated authorization clients. All support `--workspace` and `--output json|table`:

```bash
rad auth whoami --output json
rad auth status
rad auth access check --action Radius.Core/applications/read
rad auth access check --scope / --action Radius.Core/applications/read --target /planes/radius/local --action Radius.Core/applications/write --target /planes/radius/local
rad auth access check --scope / --principal group:developers --action Radius.Core/applications/read
```

`access check` defaults scope and target to the workspace resource group. The resolved scope is validated before connecting, including when it comes from workspace configuration; `/` selects installation scope, while query strings, fragments, and dot segments are invalid. Repeat `--action` for a batch; either omit all `--target` flags or supply one per action in the same order. `--principal` takes `user:<subject>`, `group:<subject>`, or `workload:<subject>`; `--issuer` defaults to the current caller's verified issuer. A denied policy check is a successful inspection with `allowed: false`, not a command failure or a workload-enforcement decision. Both output formats require a complete identity response or a complete, ordered result for every requested check. When `--principal` is supplied, the returned principal's type, issuer, and subject must exactly match the request; display names do not affect identity equality. Missing required fields, incomplete batches, or a mismatched explicit principal fail before formatting. Transport, authentication, authorization, unavailable-policy, and indeterminate-membership errors are command failures with no success-shaped output.

Omit `--principal` to check the caller. An explicitly empty `--principal=` is an error before connection, not a self check.

#### Kubernetes access to inspection

The chart creates the unbound `ucp-inspection` ClusterRole for ordinary users of the aggregated API. It grants only `get` on `providers/whoAmI` (used by both `whoami` and `status`) and `create` on `providers/checkAccess`, with resource name `Radius.Core` in API group `api.ucp.dev`. Kubernetes classifies the read-only access-check POST as `create`, like its own access-review APIs; this does not grant policy or workload writes. The chart adds no binding, no `system:authenticated` grant, and no aggregation into Kubernetes' `view` role. A cluster administrator can opt in an existing Kubernetes user explicitly:

```bash
kubectl --context <cluster-context> create clusterrolebinding radius-inspection-alice \
  --clusterrole=ucp-inspection --user=alice
rad auth whoami --output json
rad auth status --output json
rad auth access check --scope / --action Radius.Core/applications/read \
  --target /planes/radius/local/resourceGroups/team-a
```

Replace `<cluster-context>` with the intended cluster; use the matching Radius workspace for the `rad` commands. `--scope /` selects the installation endpoint covered by this role, while `--target` can still select a concrete resource group or descendant. The default workspace-scoped POST is **not** covered: Kubernetes interprets that URL as `create` on `planes/local` named `radius`, which cannot be restricted to the inspection suffix and would grant unrelated plane writes. Such a caller receives Kubernetes HTTP 403 before reaching UCP. Other provider names/subresources and all plane mutations remain forbidden by `ucp-inspection`; an unbound ordinary user receives Kubernetes 403 even for inspection.

This Kubernetes role only permits transport to UCP. It does not configure trusted caller authentication, initialize user policy, assign Radius grants, or bypass the Radius permission required to inspect another principal. Those prerequisites remain separate; successful transport can still return the documented UCP 401/403/503 errors.

## Invariants And Constraints

- UCP should stay focused on routing, identity of targets, and translation.
- Resource-type authoring logic should remain in provider processes, primarily
  `dynamic-rp`.
- Resource ID parsing and plane resolution need to stay consistent across all
  entry points.
- Changes in proxy behavior often require checking call flows, headers, and API
  version handling together.

## Change This Safely

### Packages That Usually Move Together

- `pkg/ucp/frontend/api`, `pkg/ucp/frontend/controller`, and `pkg/ucp/proxy`
  when routing behavior changes
- `pkg/ucp/resources` and controller code when resource ID parsing or provider
  resolution changes
- `pkg/ucp/datamodel` and `pkg/ucp/api` when persisted shape or API version
  conversions change

### Suggested Test Scope

- Deterministic lifecycle and host-wiring checks: `go test -race ./pkg/ucp/authorization ./pkg/ucp ./pkg/ucp/server -short -count=1`. Lifecycle tests use `testing/synctest`, including startup failure/recovery, five-second polling, the exact thirty-second boundary, local refresh, and cancellation.
- `go test ./pkg/ucp/...`
- Pay particular attention to route, proxy, and integration-style tests under:
  `pkg/ucp/frontend/...`, `pkg/ucp/proxy/...`, and `pkg/ucp/integrationtests/...`

## Package Dependency View

```mermaid
graph TD
  Root[cmd/ucpd/cmd]
  Options["pkg/ucp<br/>config and options"]
  Host["pkg/ucp/server<br/>plus hosting/components"]
  Frontend[pkg/ucp/frontend/api]
  Modules[pkg/ucp/frontend/modules]
  PlaneFrontends["pkg/ucp/frontend/aws<br/>pkg/ucp/frontend/azure<br/>pkg/ucp/frontend/radius"]
  FrontendControllers[pkg/ucp/frontend/controller/...]
  Proxy[pkg/ucp/proxy]
  Resources[pkg/ucp/resources]
  DataModel["pkg/ucp/datamodel<br/>and converter"]
  Backend[pkg/ucp/backend]
  BackendControllers[pkg/ucp/backend/controller/...]
  Initializer[pkg/ucp/initializer]
  Shared[pkg/armrpc + pkg/components + middleware]
  SDK[pkg/sdk and downstream clients]

  Root --> Options
  Root --> Host
  Host --> Frontend
  Host --> Backend
  Host --> Initializer
  Host --> Shared
  Frontend --> Modules
  Frontend --> PlaneFrontends
  Frontend --> FrontendControllers
  Frontend --> Resources
  Frontend --> DataModel
  Frontend --> Shared
  PlaneFrontends --> Modules
  PlaneFrontends --> FrontendControllers
  PlaneFrontends --> DataModel
  PlaneFrontends --> Shared
  FrontendControllers --> Resources
  FrontendControllers --> DataModel
  FrontendControllers --> Proxy
  Backend --> BackendControllers
  Backend --> DataModel
  Backend --> Shared
  Backend --> SDK
  BackendControllers --> DataModel
  BackendControllers --> Resources
  BackendControllers --> SDK
  Proxy --> Resources
  Proxy --> Shared
  Initializer --> SDK
  Initializer --> Shared
```

The important static seam is `root -> host -> frontend/api module dispatch`
versus `backend worker` and `initializer`. UCP does not use the builder-driven
namespace model used by the generic provider; it dispatches through plane
modules and then drops into controller, proxy, and resource-ID logic.

## Representative Flow

```mermaid
sequenceDiagram
  participant Client
  participant Router as chi router (configured at startup)
  participant CatchAll as /planes/{planeType} subrouter
  participant Module as plane module handler
  participant Controller as plane controller
  participant Downstream as provider or external plane

  Client->>Router: HTTP request
  Router->>CatchAll: match /planes/{planeType}/...
  CatchAll->>Module: look up handler by planeType
  Module->>Controller: route to controller via module routes
  Controller->>Downstream: proxy or adapt request
```

The representative UCP flow is plane dispatch. The frontend API service builds a
module map, registers a catch-all route under `/planes/{planeType}`, then hands
the request to the selected module handler. After that handoff, the plane module
owns the rest of the path: direct UCP behavior, reverse proxying, or adaptation.

## Related Docs

- [service-interaction-map.md](service-interaction-map.md)
- [state-persistence.md](state-persistence.md)
- [../ucp/overview.md](../ucp/overview.md)
- [../ucp/call_flows.md](../ucp/call_flows.md)
- [../ucp/code_walkthrough.md](../ucp/code_walkthrough.md)
