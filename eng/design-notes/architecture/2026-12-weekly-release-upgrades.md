# Upgrades across weekly Radius releases

- **Author**: @nicolejms, with GitHub Copilot assistance
- **Status**: Draft
- **Feature spec**: N/A; extends [Radius Control Plane Upgrades](2025-03-upgrade-design.md).
- **Issue**: N/A; proposed from the weekly-release planning discussion.
- **Authoring notes**: GitHub Copilot drafted all sections from the agreed plan. Code references, the existing release verifier, and test documentation were read to distinguish current behavior from proposed changes. Document validation results belong in the PR. Human verification and design approval are pending. Historical bridge releases, CLI execution compatibility, and cloud compatibility have not been established by runtime tests. The validation-effort estimate in the Appendix comes from a simple model. Only its baseline, the duration of the current upgrade CI leg, was measured.

## Review guide

Review D1-D6 before implementation. The agreed planning direction is a weekly release, automated intermediate upgrades, and direct skips where evidence permits them. The decisions below propose how to build that direction; none records project design approval.

Review the write-pause boundary in D4 and recovery limits in D5 with control-plane owners. Review the artifact contract and publication gate in D2 and D6 with release maintainers. This PR changes no upgrade behavior.

## Decisions for review

| #  | Decision                                                                                       | Options considered                                                 | Recommendation                       | Risk if wrong                                                  | Status |
|----|------------------------------------------------------------------------------------------------|--------------------------------------------------------------------|--------------------------------------|----------------------------------------------------------------|--------|
| D1 | [How are upgrade paths selected?](#d1-select-only-validated-transitions)                       | Fixed skip count / adjacent only / validated hybrid                | Validated hybrid                     | A skipped release contains a required migration.               | Open   |
| D2 | [Where is compatibility recorded?](#d2-publish-a-release-bound-compatibility-contract)         | CLI version rules / chart only / release-bound contract            | Release-bound contract               | Metadata describes artifacts other than those installed.       | Open   |
| D3 | [Which CLI executes intermediate steps?](#d3-use-one-capable-cli-with-per-step-inputs)         | Newest defaults / old CLI per step / one capable CLI               | One capable CLI with per-step inputs | A newer CLI applies incompatible dependency or value defaults. | Open   |
| D4 | [When can the runner advance?](#d4-gate-each-step-on-data-and-writer-safety)                   | Pod readiness / fixed delay / migration and writer barriers        | Migration and writer barriers        | Ready pods hide incomplete or unsafe data changes.             | Open   |
| D5 | [How does an interrupted sequence recover?](#d5-stop-record-state-and-reconcile-before-resume) | Restart / automatic rollback / durable stop and resume             | Durable stop and resume              | Replay corrupts state or rollback loses data.                  | Open   |
| D6 | [What permits a new direct path?](#d6-require-real-release-evidence-before-publication)        | Version arithmetic / adjacent tests / direct-path release evidence | Direct-path release evidence         | An untested path reaches users as an upgrade claim.            | Open   |

## Overview

A weekly release makes manual, one-release-at-a-time upgrades costly for users who miss several releases. Increasing the allowed version gap does not prove that the target can read their stored state.

Add a read-only planner and a resumable runner to `rad upgrade kubernetes`. Start with tested intermediate steps. Later replace parts of a route with independently tested direct steps. The number of releases that can be skipped follows from compatibility evidence, not release age or a fixed count.

The runner stops when a step fails or its outcome is unknown. Applications keep running, but some migrations can require a pause in management writes. The design does not add a product support window or promise automatic recovery of changed data.

## Terms and definitions

| Term              | Definition                                                                                      |
|-------------------|-------------------------------------------------------------------------------------------------|
| Release number    | The second number in `0.N.P`. Each weekly release raises it. Before 1.0 it promises nothing.    |
| Transition        | One allowed source-to-target upgrade, with exact artifacts and installation requirements.       |
| Route             | An ordered set of transitions from the installed release to the requested target.               |
| Bridge release    | An intermediate release that must run and finish required work before a later transition.       |
| Profile           | A tested installation configuration, including storage, dependencies, and relevant settings.    |
| Migration barrier | A check that proves required data changes finished before the next phase.                       |
| Journal           | Durable, non-secret sequence state used to inspect and resume an upgrade.                       |
| Management write  | A request or background action that changes Radius records, recipe state, or managed resources. |

## Objectives

> **Issue Reference:** N/A. The [original upgrade design](2025-03-upgrade-design.md) provides the prior scope, not evidence that its planned recovery features exist.

### Goals

- Reach an explicit target through multiple validated transitions with one invocation.
- Show the route, required pauses, and blocked conditions before changing the cluster.
- Preserve application identities, stored configuration, secret material, and recipe state.
- Advance only after the required rollout, dependency, and migration checks pass.
- Stop and report partial or unknown outcomes; resume only from verified live state.
- Require real release-to-release evidence for every advertised direct transition.

### Non goals

- A fixed skip limit, support window, or guarantee that every historical installation has an automatic route.
- Automatic local CLI replacement or execution of downloaded historical CLIs.
- General backup/restore, automatic data rollback, or a transaction across Helm releases.
- Automatic application redeployment or replacement of installed recipe/type selections.
- General dependency major-version upgrades, CA rotation, or new recipe interfaces.
- A new hosted upgrade service, multi-cluster coordination, or bypass protection against a cluster administrator.

### User scenarios (optional)

#### User story 1

A platform engineer several weekly releases behind runs one upgrade command. It visits only required bridge releases and waits for their migrations.

#### User story 2

A platform engineer loses the terminal after Radius updates but before Contour finishes. A later invocation identifies the completed work and resumes only the incomplete phase.

## User Experience (if applicable)

Keep the existing command and add explicit planning and resume options. The flags and output below are **proposed**, not available today. A-D are hypothetical releases, not claims about published versions.

**Sample Input:**

```text
rad upgrade kubernetes --version <target-version> --preflight-only
rad upgrade kubernetes --version <target-version>
rad upgrade kubernetes --resume <operation-id>
```

**Sample Output:**

```text
Installed release: A
Requested target: D
Route: A -> B -> D
B is required: migrate legacy records before D removes their reader.
C is skipped: B -> D has verified direct-upgrade evidence.
Step 1: compatible writes allowed; wait for migration completion.
Step 2: management writes must pause; running workloads are unchanged.
Future-step live checks: pending until B is installed.
```

On failure, show the operation ID, failed phase, last verified step, actual component versions, and safe next action. Do not report the entire upgrade as complete when Radius succeeded but another required action failed.

**Sample Recipe Contract:**

No recipe input/output contract changes. Existing Bicep and Terraform recipes and installed recipe packs remain selected. Compatibility checks must cover those selections separately from target-release defaults.

## Design

### High Level Design

The planner builds a route from release-owned transition data and observed installation state. The runner executes that pinned route through the existing Helm layer.

The compatibility evaluator is shared by the CLI and the target's pre-upgrade checks. Required data-safety checks are distinct from optional preflight diagnostics. New coordination and migration barriers must be available before transitions that rely on them are enabled.

### Architecture Diagram

Dashed-border components are new. Existing components gain the checks described below.

```mermaid
flowchart LR
    Release["Release verification"] --> Contract["Compatibility contract"]
    CLI["rad upgrade kubernetes"] --> Planner["Route planner"]
    Contract --> Planner
    Cluster["Installed release and state"] --> Planner
    Planner --> Runner["Sequence runner"]
    Runner <--> Journal["Journal and Lease"]
    Runner --> Helm["Existing Helm executor"]
    Helm --> Cluster
    Runner --> Barrier["Migration and writer barriers"]
    Barrier --> Cluster
    classDef proposed stroke-dasharray: 5 5
    class Contract,Planner,Runner,Journal,Barrier proposed
```

### Data flow and sequence

Plan-time checks do not replace checks against each intermediate installation.

```mermaid
sequenceDiagram
    actor User
    participant CLI
    participant Planner
    participant State as Cluster state and journal
    participant Helm as Helm executor
    participant Barrier as Writer and migration barriers
    User->>CLI: upgrade to target
    CLI->>Planner: resolve and pin route
    Planner->>State: read installed state
    Planner-->>CLI: validated route and pending live checks
    CLI->>State: acquire ownership; record operation
    loop Each transition
        CLI->>Barrier: validate source; drain if required
        CLI->>State: record phase before mutation
        CLI->>Helm: execute pinned transition
        CLI->>Barrier: verify images, dependencies and migrations
        CLI->>State: record verified completion
    end
    CLI-->>User: target verified, or stopped with operation ID
```

If a mutation's response is lost, the runner records an unknown outcome if it can still reach the journal. Otherwise the unfinished phase remains durable. Resume reconciles that phase before any replay.

### Detailed Design

#### Decision details

##### D1: Select only validated transitions

**Context:** The [current validator](../../../pkg/upgrade/preflight/version_check.go) permits patch increases, one minor increase, and a special next-major target. These numeric rules do not inspect data formats. Radius ships only `0.N.P` releases, so no number carries a compatibility promise (see [Compatibility](#compatibility)).

**Options:**

| Option           | Advantages                                                             | Disadvantages                                                    |
|------------------|------------------------------------------------------------------------|------------------------------------------------------------------|
| Fixed skip count | Simple rule and bounded recent-version matrix.                         | Release distance does not describe migration safety.             |
| Adjacent only    | Retains potential bridge releases.                                     | Every missed week adds a rollout; adjacency is not itself proof. |
| Validated hybrid | Automates required bridges and later removes proven unnecessary steps. | Requires transition metadata and release evidence.               |

**Proposed Option:** Validated hybrid. Each edge represents a direct transition, even when it connects adjacent releases. No edge is inferred from numeric distance.

**Consequences:** Prefer fewer transitions after excluding unsafe routes. Use a deterministic ordering of exact release identities to break ties. Missing evidence yields a blocked route or a named manual prerequisite.

For A -> B -> D, B must finish its migration before D can remove the old reader. B -> D needs its own evidence; passing A -> B and B -> D never authorizes A -> D.

**How we'll know it's right:** Planner tests require exact routes and refusal before mutation when a required bridge or artifact is absent.

**Outcome:** <!-- Human review only. -->

##### D2: Publish a release-bound compatibility contract

**Context:** A CLI-only allow list becomes stale. Chart metadata alone does not bind source compatibility, target images, and test evidence.

**Options:**

| Option                 | Advantages                                       | Disadvantages                                                               |
|------------------------|--------------------------------------------------|-----------------------------------------------------------------------------|
| CLI version rules      | No extra artifact discovery.                     | New evidence needs a CLI release; numeric rules omit state requirements.    |
| Chart only             | Checks travel with the target chart.             | Publication evidence and historical route discovery need a separate record. |
| Release-bound contract | Binds each transition to artifacts and evidence. | Adds publication and consumption checks.                                    |

**Proposed Option:** Add a new data-only `upgrade-contract.json` release asset. Use the existing [release manifest verification](../../../.github/scripts/verify-release-manifest.mjs) and [published manifest reader](../../../.github/scripts/release-assets.mjs) as integration points, not as proof that this contract already exists.

The contract identifies the target release manifest digest and source commit. The chart carries its target-side transition rules. Verification checks that both describe the same rules. The contract binds target chart/image identities through the manifest; the manifest must not also depend on the final contract digest, avoiding a digest cycle.

**Consequences:** Release publication must authenticate the contract's origin and evidence using the protected release workflow identity. A checksum downloaded beside an asset is not independent proof of origin. The exact attestation verifier is an activation prerequisite in [Open Questions](#open-questions).

Legacy transitions use reviewed entries with immutable artifact identities and real tests. Missing legacy metadata is not permission. Withdrawals may disable an edge but must never silently replace its artifacts or redirect a pinned running operation.

**How we'll know it's right:** Contract tests reject changed identities, mismatched chart rules, unknown schemas, missing evidence, and unauthenticated assets before cluster writes.

**Outcome:** <!-- Human review only. -->

##### D3: Use one capable CLI with per-step inputs

**Context:** [Cluster defaults](../../../pkg/cli/helm/cluster.go) select dependency versions from the executing CLI. Those defaults can be wrong for an older intermediate chart.

**Options:**

| Option                         | Advantages                       | Disadvantages                                                                 |
|--------------------------------|----------------------------------|-------------------------------------------------------------------------------|
| Newest CLI defaults everywhere | Smallest command change.         | Can change dependencies or images before the intended transition.             |
| Old CLI per step               | Reuses historical behavior.      | Runs downloaded executables and complicates configuration, trust, and resume. |
| One capable CLI                | One process and execution model. | Requires declared executor capabilities and tests for each historical step.   |

**Proposed Option:** One capable CLI. Each transition supplies its dependency versions, adapter capability, and value rules. The runner calls the existing [Helm upgrade implementation](../../../pkg/cli/helm/cluster.go), retaining certificate and ownership checks.

**Consequences:** A version bound alone does not establish executor compatibility; the contract also requires an adapter capability implemented by the CLI. An unavailable adapter blocks automation and names the manual bridge. The command never installs another local CLI.

Preserve stored user values at intermediate steps. Apply new `--set` and `--set-file` overrides only to the final target, after validating them against that target. Reject a route when intermediate operation requires an explicit configuration conversion the adapter cannot perform. Detect retained component-image overrides rather than accepting a new chart version with old binaries.

Initially reject multi-step execution with `--chart`, `--reset-values`, or unvalidated component-image overrides. Keep existing single-step options where the transition contract permits them.

**How we'll know it's right:** Tests verify per-step options, actual running images, dependency order, certificate continuity, and no mutation with a missing adapter.

**Outcome:** <!-- Human review only. -->

##### D4: Gate each step on data and writer safety

**Context:** The [hash migration service](../../../pkg/upgrade/hashmigration/hashmigration.go) runs after startup. Its `Done()` can include skipped or conflicting records. Ready pods do not prove that old readers can be removed.

**Options:**

| Option                        | Advantages                      | Disadvantages                                                   |
|-------------------------------|---------------------------------|-----------------------------------------------------------------|
| Pod readiness                 | Existing checks can be reused.  | Misses unfinished migrations and dependencies.                  |
| Fixed delay                   | Simple implementation.          | Cannot prove completion; varies with data size and active work. |
| Migration and writer barriers | Measures actual required state. | Needs explicit completion evidence and writer coordination.     |

**Proposed Option:** Require both component readiness and transition-specific barriers. Evidence must match the installed release artifacts, installation identity, and current deployment revision. A timestamp or version alone is insufficient after rollback.

**Consequences:** Adapt the existing [migration reporter](../../../pkg/upgrade/hashmigration/reporter.go) and [release gate](../../../pkg/upgrade/hashmigration/gate.go). Require zero unresolved legacy records, conflicts, and skipped items before removing the corresponding reader. Permit `NotApplicable` only after a live profile check.

Transitions declare `online` or `drain` write behavior. `online` requires mixed-version and concurrent-write tests. `drain` requires a durable gate understood by the source, bridge, target, request handlers, workers, and reconcilers. Reject new management writes with a retryable maintenance error; let admitted work finish or stop at its documented safe boundary.

The source must acknowledge that all relevant writers are drained before incompatible changes start. A restarted component must honor the gate before accepting work. A lost acknowledgment, active Terraform lock, unknown writer, or source without the gate blocks the transition. Do not force-unlock state or scale away unknown work. The runner keeps the pause across required bridge phases and releases it only after verification or a proven safe stop.

**How we'll know it's right:** Tests cover writes during rollout, old terminating pods, interrupted work, stale evidence after rollback, drain across restarts, and a lost gate acknowledgment.

**Outcome:** <!-- Human review only. -->

##### D5: Stop, record state, and reconcile before resume

**Context:** [UpgradeRadius](../../../pkg/cli/helm/cluster.go) updates Radius, then Contour and gateway configuration. A failed call can leave a partly updated installation.

**Options:**

| Option                  | Advantages                                       | Disadvantages                                                |
|-------------------------|--------------------------------------------------|--------------------------------------------------------------|
| Restart from source     | No durable sequence model.                       | Can replay completed writes or fail same-version validation. |
| Automatic rollback      | Appears to restore the starting state.           | Helm rollback does not restore data or all dependencies.     |
| Durable stop and resume | Preserves observed progress and recovery limits. | Needs reconciliation and explicit uncertain states.          |

**Proposed Option:** Use a new journal ConfigMap and Lease in the installation namespace. Persist the intended phase before each mutation and verified results afterward. Stop on failure, cancellation, ownership loss, or an unknown outcome.

**Consequences:** The Lease serializes cooperating Radius commands; it is not server-side fencing of an already dispatched Helm request. Do not automatically steal ownership solely because the Lease expired. Require evidence that the earlier executor stopped, reconcile pending requests, and refuse takeover while a prior mutation can still run. Raw Helm and older CLIs remain outside this guarantee.

Resume checks live Helm revisions, images, migration evidence, dependencies, stored-input references, and the pinned route. A completed Radius update does not imply Contour completed. Recovery must not replay the whole step merely because its last checkpoint is missing.

There is no automatic rollback across persisted data changes. A transition that requires backup/restore is unavailable until its backend-specific, tested recovery prerequisite is met. A journal or Helm history is not that backup.

**How we'll know it's right:** Fault tests interrupt every phase, including after apply but before checkpoint, and require either safe continuation or a clear refusal.

**Outcome:** <!-- Human review only. -->

##### D6: Require real-release evidence before publication

**Context:** Existing tests include an actual [0.62.0 installation](../../../test/functional-portable/upgrade/rad_upgrade_kubernetes_test.go), but command tests also relabel the current chart. The existing [release verifier](../../../.github/scripts/release-verification.sh) performs a same-version Helm upgrade with version validation disabled.

**Options:**

| Option               | Advantages                         | Disadvantages                                             |
|----------------------|------------------------------------|-----------------------------------------------------------|
| Numeric rule         | Cheap publication.                 | No compatibility evidence.                                |
| Adjacent tests only  | Covers the immediate weekly move.  | Does not establish a direct skip.                         |
| Direct-path evidence | Matches the advertised transition. | Adds release-test cost and retained historical artifacts. |

**Proposed Option:** Gate new compatibility claims on real baseline artifacts upgraded to immutable staged target artifacts. Require the previous-release path, the initial multi-step route, each new direct edge, and affected migration/profile boundaries.

**Consequences:** Keep explicit source identities initially. Avoid all-pairs testing by advertising only tested edges and retaining historical format fixtures. Test direct and stepped routes from equivalent seeded state. Their application and state behavior must match, although Helm revision counts can differ.

Publish the contract only after required checks pass against the same target digests. A failed upgrade gate blocks publication of a release that advertises those transitions. Scheduled tests can widen coverage but cannot be the first evidence for a new claim.

Test a fixed window of recent source releases, not all history. The [Appendix estimate](#validation-effort-for-a-four-release-window) shows the cost of a four-release window for each strategy.

**How we'll know it's right:** Release contract tests reject missing, skipped, failed, or mismatched evidence. Actual baseline-to-candidate runs prove the claim before stable publication.

**Outcome:** <!-- Human review only. -->

### API design (if applicable)

No new public resource type or recipe API is proposed. The maintenance response from D4 is a new, retryable API behavior for mutating management requests. Reads and workload traffic retain existing behavior.

Add these **new internal Go types** under `pkg/upgrade`: `Contract`, `Transition`, `InstallationState`, `Plan`, `StepResult`, and `Journal`. Add data-only `Catalog` and cluster-reading `Inspector` interfaces so the planner can be tested without registry or cluster writes. A `Runner` uses the existing Helm interface, a journal store, and transition-specific barrier adapters.

The versioned contract and journal fields are listed in the [Appendix](#appendix-optional). Reject unknown major schema versions. Contract data names built-in adapters; it must not contain executable commands, scripts, or arbitrary plugin locations.

### CLI Design (if applicable)

Extend the existing command rather than introduce a second upgrade command.

| Input                         | Proposed behavior                                                                                                                              |
|-------------------------------|------------------------------------------------------------------------------------------------------------------------------------------------|
| No `--version`                | Keep the current CLI-release target; keep the existing edge-build resolution behavior outside stable-route claims.                             |
| `--version latest`            | Resolve once and pin the final release and every intermediate artifact.                                                                        |
| `--preflight-only`            | Show the route and run currently possible read-only checks. Label later live checks pending. Do not create a Lease, journal, or Helm revision. |
| New `--resume <operation-id>` | Reconcile and continue the pinned operation. Reject new target/chart/value inputs.                                                             |
| `--skip-preflight`            | Skip only optional diagnostics; never compatibility, certificate, ownership, or data-loss barriers.                                            |
| Same installed target         | Keep normal same-version rejection; use resume to finish a partial operation at that version.                                                  |
| Explicit prerelease           | Require a validated prerelease route; never choose one for a stable route.                                                                     |

Retain the workspace and Kubernetes context rules. Snapshot file-based inputs in process memory for an invocation. Resume requires the user to supply any required secret input again through a local mechanism, validates it without persisting it in the journal, and refuses an input it cannot safely compare.

### Implementation Details

#### Planner and release catalog

The new planner evaluates a directed graph of exact transitions. Read actual published releases, not an arithmetic series of version numbers.

Discover contracts for the selected target and candidate bridge releases. Verify origin, schema, identities, adapter capabilities, and profile predicates. Then select the shortest eligible route with deterministic ties. A required migration can be a bridge precondition, not a removable intermediate version.

Before any writes, verify availability of all route artifacts and validate final-target options. Recheck identity when each artifact is used. Cache only verified data keyed by digest. A missing artifact, unknown source profile, or no route is an explicit error, not a fallback to numeric validation.

Set finite discovery and network deadlines. Reject a plan or journal that exceeds its supported serialized size before execution; never truncate required transitions or evidence.

#### Runner and operation state

The new runner journals progress around the existing Helm executor. It adds phase-level continuation for Radius, Contour, gateway configuration, and migration verification.

```mermaid
stateDiagram-v2
    [*] --> Planned
    Planned --> Running: ownership and checks pass
    Running --> Verifying: mutation outcome known
    Verifying --> Running: next step
    Verifying --> Complete: target and barriers verified
    Running --> Stopped: failure or cancellation
    Running --> Unknown: response or ownership lost
    Verifying --> Stopped: required check fails
    Stopped --> Reconciling: explicit resume
    Unknown --> Reconciling: explicit resume
    Reconciling --> Running: ownership and live state proven
    Reconciling --> Stopped: unsafe or unresolved
```

Journal updates use Kubernetes resource-version checks. A failure to persist the next phase blocks its mutation. A failure to record completion leaves an unfinished phase for reconciliation. The local terminal does not decide which work completed.

Retry reads and repeatable checks within bounded deadlines. Retry mutations only when an adapter proves the prior action did not run or that retry is safe. Renew ownership throughout waits; ownership loss cancels new actions but does not prove an in-flight remote request stopped.

All cooperating install, upgrade, and rollback entry points must check the active operation. An operator must resolve an unknown earlier executor before another can mutate the installation. Do not describe a Lease as protection from older clients or administrator changes.

#### UCP (if applicable)

UCP participates in maintenance admission and async-work draining when a transition requires it.

Add a durable maintenance-generation marker and component acknowledgment protocol, both **new**. UCP rejects new mutating management requests once the gate is active. Its workers acknowledge drain only after admitted operations finish or reach a tested recoverable boundary. A restarted process checks the marker before accepting work.

Do not treat an admission pause as proof that downstream writers stopped. The barrier inventories every participating writer and requires its acknowledgment. A source without this capability can use only a tested online transition or a manual prerequisite.

#### Bicep (if applicable)

Bicep recipe syntax and compiler interfaces do not change. Tests must cover templates compiled before the upgrade and templates compiled with the target CLI's pinned extensions.

Check the target release's extension and API compatibility. Do not silently rebuild or replace a user's stored deployment template to make an otherwise blocked route pass.

#### Deployment Engine (if applicable)

The deployment engine must not receive new deployments during a required drain. Existing deployment operations must finish or reach an explicitly tested safe stop before the barrier acknowledges completion.

Track completion through durable operation state, not the CLI request lifetime. A disconnected request can still own active provider work. If the engine cannot prove it stopped writing, do not advance.

#### Core RP (if applicable)

Existing application, environment, secret-store, and resource metadata must remain readable and manageable through every permitted transition.

Apply the maintenance gate to affected RP writers. Keep schema, owner identity, and encryption compatibility checks separate from pod readiness. Required CRD changes must preserve existing records; Helm's `crds/` directory alone does not perform those migrations.

#### Portable Resources / Recipes RP (if applicable)

Applications RP and Dynamic RP retain recipe selections and stored recipe state. They participate in drain and migration evidence for the data they own.

Preserve Terraform state lineage, managed-resource identities, and locks; do not unlock an active operation to advance a route. Preserve registered custom resource types and recipe packs. New default catalogs can be tested without replacing existing environment selections.

### Error Handling

No error path may turn unknown cluster state into a successful upgrade result.

| Scenario                               | Detection                                      | User sees                                        | Recovery                                                          |
|----------------------------------------|------------------------------------------------|--------------------------------------------------|-------------------------------------------------------------------|
| No route or required artifact missing  | Planner/catalog validation                     | Blocking release and reason; no writes performed | Use a validated manual prerequisite or wait for a tested route.   |
| CLI lacks an adapter                   | Contract capability check                      | Required CLI capability and affected transition  | Install a capable CLI separately.                                 |
| Gate cannot drain writers              | Missing acknowledgment or active operation     | Writer/operation blocking progress               | Finish or resolve the operation; do not force progress.           |
| Radius updated, Contour failed         | Per-component live state and journal           | Actual versions and failed phase                 | Resume the incomplete dependency phase after checks.              |
| Apply response lost                    | Unfinished phase and uncertain live state      | Unknown outcome, operation ID                    | Reconcile; refuse replay while an earlier executor can still act. |
| Migration incomplete or stale          | Required evidence does not match installation  | Migration, counts, and expected generation       | Wait or remediate; do not install the next step.                  |
| Required recovery prerequisite absent  | Transition precondition                        | Upgrade blocked before irreversible change       | Provide the tested backend-specific recovery prerequisite.        |
| Journal or external installation drift | Resource-version, revision, or digest mismatch | Resume refused with changed state                | Operator reconciles actual state; no silent replanning.           |

## Test plan

Test behavior, state preservation, and recovery, not just version acceptance. The [Appendix matrix](#required-test-matrix) names the required coverage.

Extend the existing isolated [upgrade functional group](../../../test/functional-portable/upgrade) and [test instructions](../../../docs/contributing/contributing-code/contributing-code-tests/running-functional-tests.md). Keep relabeled-chart command tests, but do not use them as release compatibility evidence.

Use actual source CLI/API behavior to seed historical fixtures. Run real source and bridge binaries/charts against immutable staged target artifacts with mandatory checks enabled. Candidate edge builds with bypassed version checks remain development tests, not published-route evidence.

Run a continuous workload request probe from before the first step through final verification. Record availability, workload identities, and restart counts. Also verify read, no-op redeploy, intentional update, create, delete, and cleanup after upgrade.

Run Kubernetes-backed and real PostgreSQL storage cases separately, including in-cluster and external PostgreSQL profiles where advertised. Use isolated Azure and AWS fixtures for cloud recipe identity and cleanup. An offline Terraform fixture proves state mechanics, not cloud-provider compatibility.

On relevant PRs, run fast contract, planner, runner, CLI, chart, and focused migration tests. Before weekly publication, require D6's real-release matrix. Use scheduled runs for wider historical, large-data, Kubernetes-version, and cloud coverage, never as the first proof for a new edge.

Size the real-release matrix by a window of recent source releases, not by all historical pairs. The window is a test boundary, not a support promise. See the [Appendix estimate](#validation-effort-for-a-four-release-window).

Parallelize independent clusters, not dependent steps within one installation. Retain the exact source/target digests, step results, migration evidence, sanitized logs, and probe results.

## Security

The runner uses the operator's existing cluster access and adds journal, Lease, and maintenance-state permissions within the installation namespace. This design does not grant application identities new privileges.

| Threat                             | Required mitigation                                                                                                                                           |
|------------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Forged compatibility data          | Authenticate release workflow origin; bind source, target, contract, and evidence identities; reject unknown adapters and executable payloads.                |
| Secret exposure in journals/logs   | Store no secret values, raw Helm values, credentials, or low-entropy secret hashes. Keep only non-secret references; request secret inputs again when needed. |
| Unauthorized pause or resume       | Restrict maintenance-state and operation writes with Kubernetes RBAC; validate installation and operation ownership on every resume.                          |
| Concurrent or stale executor       | Renew and check ownership; persist phase intent; prohibit uncertain takeover. A Lease alone does not fence dispatched writes.                                 |
| Unsafe historical binary execution | Never download and run an old CLI automatically; use built-in tested adapters or block the route.                                                             |
| Unsafe rollback                    | Preserve certificate and trust guards. Block forward-only transitions whose required recovery prerequisites are absent.                                       |

Keep existing CA, external issuer, CRD ownership, and field-ownership safeguards. A platform upgrade is not CA rotation. Runtime enforcement cannot prevent a cluster administrator from bypassing the workflow with raw Kubernetes or Helm writes.

## Compatibility

**Version scheme.** Radius has not shipped 1.0. Every release is `0.N.P`, for example `0.63.0`. Each weekly release raises the release number N. SemVer gives no compatibility promise before 1.0, so any release can change stored data. No rule may call a patch, or a one-step increase of N, safe because of its number.

- Treat every release number, patch, and prerelease as an exact identity. A transition exists only if the contract lists it.
- List each patch, for example `0.61.1`, as its own edge. Do not allow "any higher patch" by number.
- Accept both prerelease spellings that exist in tags, `-rc1` and `-rc.3`. A prerelease target needs its own listed edge.
- The current next-major rule allows `0.N.P` to `1.0.0` by number alone. Replace it with an explicit edge that has real evidence. Add that edge only after a release defines the stable data format.
- Name each mandatory bridge by exact release, for example `0.70.0`. Do not name it by position in a number series.
- Decide at 1.0 which SemVer promises start. Until then, release notes must state for each release whether it changes stored data, chart values, or dependencies.

The command and default target remain familiar. `--preflight-only` gains route output, while `--skip-preflight` loses any ability to bypass mandatory data-safety checks. Multi-step restrictions on local charts, reset behavior, and image overrides are intentional and must be stated in help.

Distinguish three claims: the CLI can run an upgrade from S; normal CLI commands work against S; and old templates/recipes work on T. Test and report each claim independently.

For older control planes, allow only validated historical adapters and online transitions until a tested bridge provides required coordination. Older CLIs cannot consume the new route contract. Target charts add required transition checks independent of the existing optional preflight job, but this is not protection against an administrator disabling hooks. Rollout must test that older clients either complete an explicitly permitted single step or fail before unsafe writes.

There is no automatic update to user recipe packs or application resources. A missing artifact or unknown historical format can require a manual bridge without defining a product support window.

## Monitoring and Logging

Report the operation ID, transition, phase, artifact identities, actual versions, elapsed phase duration, blocking migration, and recovery action. Do not log raw values or secret-bearing resource bodies.

Use the journal for status after CLI exit. Record whether a result is verified, failed, or unknown. A migration log line or component startup message is not completion evidence.

Existing component logging remains the base. New durable status and structured phase events are required; a new metrics service is not. Release jobs attach per-step diagnostics and workload probe results to their existing artifacts.

## Development plan

Keep this design PR separate from implementation. Each implementation stage includes its tests and documentation before its capability is enabled.

| Stage                   | Scope                                                                                                     | Depends on              | Exit condition                                                          |
|-------------------------|-----------------------------------------------------------------------------------------------------------|-------------------------|-------------------------------------------------------------------------|
| Inventory and contract  | Classify data/API/CRD changes; choose actual initial transitions; define contract and trust verification. | Design review           | Every initial edge has requirements, fixtures, and a recovery boundary. |
| Read-only planner       | Add catalog/evaluator and route output to CLI.                                                            | Contract                | Exact route and blocked-case tests pass without cluster mutation.       |
| Migration barriers      | Add mandatory checks, writer drain where needed, fresh evidence, and per-step adapters.                   | Inventory               | Every required writer and migration has a tested completion check.      |
| Durable runner          | Add journal, ownership, phase execution, and resume.                                                      | Planner and barriers    | Fault injection and partial-dependency recovery pass.                   |
| First sequence          | Seed real historical state and execute at least two transitions.                                          | Runner                  | One command preserves workload availability and later management.       |
| Direct skips            | Add explicit direct edges and direct-versus-stepped tests.                                                | First sequence          | Required bridges cannot be skipped; each new edge has real evidence.    |
| Publication integration | Gate staged artifacts and publish matching contracts.                                                     | Applicable tested edges | No compatibility claim publishes without matching required results.     |

## Open Questions

- **Which actual releases form the first baseline and bridges?** Inventory and real artifact runs must answer this. Do not infer the route from chart versions alone.
- **How is the new contract authenticated for CLI consumers?** Select and test a protected-workflow attestation/verifier using the existing release identity. Automatic contract consumption remains disabled until this check exists.
- **Which source releases can acknowledge a complete management-write drain?** Audit request admission, async workers, reconcilers, and recipe execution. Do not advertise a paused transition without this proof.
- **Which initial profiles can one CLI execute safely?** Test historical dependency, certificate, field-ownership, and value behavior. An uncovered profile remains blocked, not implicitly compatible.
- **Which forward-only changes need backup/restore?** Establish the recovery prerequisite per backend and transition. General backup/restore remains outside this design.
- **What is the validated window?** The [estimate](#validation-effort-for-a-four-release-window) assumes the four newest releases are the sources. Choose the window with release owners. Decide whether users will read it as a support promise. Testing every route grows as 2^window − 1.
- **What does 1.0 promise?** Define the stable data format, the bridge release, and the SemVer commitments before adding a 1.0 edge.
- **Where should users request an unavailable historical route?** Agree the issue/diagnostic flow without treating an unknown route as permission to bypass checks.

## Alternatives considered

- Releasing weekly without changing upgrades retains repeated manual commands and does not address interrupted sequences.
- Allowing arbitrary release jumps removes a guard without adding migration evidence.
- A hosted upgrade controller adds a service lifecycle before the local command has a safe per-step contract.
- Automatic whole-sequence rollback cannot restore all persisted data, recipe state, and separate dependency releases.

Per-decision alternatives and their costs are recorded in D1-D6.

## Appendix (optional)

### Current implementation references

These references describe the code read for this proposal, not completed implementation work.

| Reference                                                                                                                                            | Verified behavior                                                                                                                                               |
|------------------------------------------------------------------------------------------------------------------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------|
| [Version compatibility](../../../pkg/upgrade/preflight/version_check.go)                                                                             | Numeric patch/minor/major rules and edge exception.                                                                                                             |
| [Upgrade command](../../../pkg/cli/cmd/upgrade/kubernetes/kubernetes.go)                                                                             | One resolved target and one upgrade call; CLI flags and optional preflight.                                                                                     |
| [Pre-upgrade runner](../../../pkg/upgrade/preupgrade/preupgrade.go) and [hook](../../../deploy/Chart/templates/pre-upgrade/job.yaml)                 | Reuse the version check; hook target comes from chart settings/app version.                                                                                     |
| [Helm executor](../../../pkg/cli/helm/cluster.go) and [action settings](../../../pkg/cli/helm/helmclient.go)                                         | Value preservation, certificate checks, separate dependency actions, and separate rollback methods. No automatic data backup is performed in this upgrade path. |
| [Controller strategy preparation](../../../pkg/cli/helm/controller_upgrade.go) and [CRD schema upgrade](../../../pkg/controller/schema_upgrade.go)   | Transitions outside ordinary chart-default changes.                                                                                                             |
| [Hash migration](../../../pkg/upgrade/hashmigration) and [migration design](../security/2026-06-sha1-to-sha256-migration.md)                         | Background work, release gating, persisted status, and later removal of old readers.                                                                            |
| [State persistence](../../../docs/architecture/state-persistence.md)                                                                                 | Distinct Kubernetes and PostgreSQL storage implementations.                                                                                                     |
| [Default catalog pins](../../../deploy/manifest/defaults.yaml)                                                                                       | Resource-type and recipe-pack versions are independent of Radius versions.                                                                                      |
| [Secret-store upgrade test](../../../test/functional-portable/upgrade/secretstores_test.go)                                                          | Creates old state with released artifacts and checks later lifecycle behavior.                                                                                  |
| [Release verifier](../../../.github/scripts/release-verification.sh) and [release guide](../../../docs/contributing/contributing-releases/README.md) | Existing same-version verification is not previous-release upgrade evidence.                                                                                    |

### Proposed contract and journal fields

These are new internal contracts, not existing public schemas. Use structured data with bounded sizes and explicit validation.

| Contract field                                                | Meaning                                                                                         |
|---------------------------------------------------------------|-------------------------------------------------------------------------------------------------|
| `schemaVersion`                                               | Contract parser version; unknown major versions block consumption.                              |
| `targetRelease`, `targetSourceCommit`, `targetManifestDigest` | Exact target identity, including chart/image identities through the verified release manifest.  |
| `transitions[].source`                                        | Exact source release/artifact identity and profile predicates.                                  |
| `transitions[].executor`                                      | CLI bounds and required built-in adapter capabilities.                                          |
| `transitions[].requirements`                                  | Dependency constraints, source capabilities, input data formats, and prior migration evidence.  |
| `transitions[].writeMode`                                     | `online` or `drain`, with participating writers and required acknowledgments.                   |
| `transitions[].completion`                                    | Required readiness, output formats, migration counters, and evidence-generation checks.         |
| `transitions[].recovery`                                      | Safe retry boundaries, forward-only changes, and required recovery prerequisites.               |
| `transitions[].evidence`                                      | Source/target/profile-bound successful runs and content digests; skipped checks do not qualify. |

| Journal field                                     | Meaning                                                                                                                                   |
|---------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------|
| `schemaVersion`, `operationID`, `installationUID` | Journal format, operation identity, and immutable installation binding.                                                                   |
| `planDigest`, `route`                             | Verified contract identities and exact ordered transitions; resume does not resolve `latest` again.                                       |
| `inputReferences`                                 | Non-secret option identities; no raw values or secret hashes. Secret comparisons require a separately defined safe local input mechanism. |
| `sourceRevision`, `phase`, `stepIndex`            | Initial Helm revision and current durable progress.                                                                                       |
| `owner`, `maintenanceGeneration`                  | Cooperating executor ownership and any active drain generation.                                                                           |
| `observations`                                    | Actual component/revision/digest state and migration evidence used to verify progress.                                                    |
| `results`, `lastError`                            | Bounded phase results, verified/failed/unknown state, and sanitized recovery information.                                                 |

The journal must retain enough state to reconcile every started action. Refuse execution before writes if the planned serialized state cannot fit the chosen Kubernetes object. Archive optional diagnostics in existing log/artifact storage rather than silently dropping required journal fields.

### Required test matrix

| Area                           | Cases and assertions                                                                                                                                                                                                                                                                                 |
|--------------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Contract and planner unit      | Adjacent/direct routes, bridge refusal, missing/withdrawn artifacts, malformed or forged contract, unknown source, deterministic ties, same version, downgrade, patch, release-number and `1.0` forms, prerelease spellings (`-rc1`, `-rc.N`), and edge. Require an exact route or explicit failure. |
| CLI/hook agreement             | Both evaluate the same transition; mismatched chart/app/image identities fail. Required checks survive optional preflight disabling.                                                                                                                                                                 |
| CLI execution                  | Resolve latest once; read-only planning creates no resources; default target retained; final-only overrides; missing adapter; secret input on resume; unsupported multi-step options fail before mutation.                                                                                           |
| Runner faults                  | Interrupt before/after each mutation and checkpoint; inject timeout, lost response, ownership loss, journal failure, and Radius success followed by Contour failure. No later step starts.                                                                                                           |
| Resume and concurrency         | Two new CLIs, old-client interference, stale Lease, pending Helm operation, changed values/artifacts, external rollback, and earlier executor still running. Unknown state never permits automatic takeover.                                                                                         |
| API-server integration         | Historical CRDs, additive schema/ownership transitions, record preservation, conflicts, repeated and interrupted migrations. Mark envtest cases for non-Windows builds.                                                                                                                              |
| Storage integration            | Real Kubernetes store, in-cluster PostgreSQL, external PostgreSQL, credentials, keys, IDs, retained secrets, and Terraform state/lineage. No duplicate or unreadable records.                                                                                                                        |
| Real release sequence          | Baseline-created state, actual bridge artifacts, at least two transitions, mandatory checks, image identity, and migration wait. Relabeled charts do not count.                                                                                                                                      |
| Direct versus stepped          | Equivalent baseline state, same final usable resources, no unplanned replacements; reject direct paths across required bridges before writes.                                                                                                                                                        |
| Writer safety                  | Mixed-version writes, old terminating pods, active Terraform lock, paused admissions, worker drain, restarts, stale acknowledgments, and stale migration evidence after rollback.                                                                                                                    |
| Application lifecycle          | Continuous availability, stable workload identities/restarts, read/list, no-op deployment, intentional update, new resources, delete, and cleanup after all transitions.                                                                                                                             |
| Recipes and types              | Installed/custom packs and types, Bicep and Terraform, old compiled templates/API versions, plus target-default new deployments. No silent replacement of installed selections.                                                                                                                      |
| CLI compatibility              | Upgrade CLI against source/bridge/target; old CLI basic operations only where claimed; target CLI with old state/templates. Distinguish each claim.                                                                                                                                                  |
| Dependencies and configuration | Contour absent/present, shared CRDs, cert-manager, CA continuity, workload identity, custom registries, old image pins, value conversions, and safe single-step reset behavior.                                                                                                                      |
| Recovery prerequisites         | Proven safe chart rollback, forward-only data changes, missing backup prerequisite, unknown apply outcome. Chart rollback is never reported as data restore.                                                                                                                                         |
| Release pipeline               | Evidence tied to staged digests; missing/skipped/failed evidence blocks publication. Resume cannot swap artifacts; origin verification and contract/chart consistency are required.                                                                                                                  |

### Validation effort for a four-release window

This section estimates the cost to test upgrades from the four newest releases (T-1 to T-4) to a new release T. The numbers come from a simple model. They are planning figures, not measured upgrade runs.

**Measured baseline.** The existing `upgrade-noncloud` CI leg ran five times on 2026-12-09. It took 11 to 14.3 minutes in total. The functional test step took 6.6 to 8.5 minutes. Setup took 3 to 5 minutes. This leg installs a real 0.62.0 release and runs the relabeled-chart tests.

**Model assumptions.** One run costs a base time plus a time for each upgrade step. The base time covers the cluster, the source install, seeding, and final checks. The three cases below are assumptions. All times are minutes.

| Case | Base | Per step | Per direct step |
|------|------|----------|-----------------|
| Low  | 10   | 4        | 6               |
| Mid  | 12   | 6        | 8               |
| High | 15   | 8        | 10              |

Five profiles run in full: Kubernetes store, in-cluster PostgreSQL, external PostgreSQL, external issuer with custom values, and the maximum Kubernetes version. Azure and AWS fixtures add about 30 minutes per run. They run only for T-1 and T-4.

**Cost per profile for each new release (CI minutes).**

| Strategy                                                       | Low | Mid | High |
|----------------------------------------------------------------|-----|-----|------|
| Stepped only: four source runs, 10 step executions             | 80  | 108 | 140  |
| Direct for every gap, plus a stepped reference for gaps 2 to 4 | 130 | 170 | 217  |
| Every possible route: 15 routes, 32 step executions            | 278 | 372 | 481  |
| Reduced stepped: T-1 and T-4 only (weaker evidence)            | 40  | 54  | 70   |

**Weekly totals with the cloud fixtures.**

| Strategy                                                   | Low  | Mid  | High |
|------------------------------------------------------------|------|------|------|
| Stepped only (hours)                                       | 10.0 | 12.8 | 16.0 |
| Direct plus reference (hours)                              | 15.7 | 19.6 | 24.2 |
| Longest single run when profiles run in parallel (minutes) | 56   | 66   | 77   |

**Why the sources T-1 to T-4 all need a run.** A run from T-4 passes through every intermediate step. State that was migrated forward is not the same as state that the real T-3 or T-2 release created. Seed each source with the real historical CLI. Tests may download old CLIs. The product must never do this.

**Route permutations.** A gap of g releases has 2^(g−1) possible routes. The gaps 1 to 4 give 1, 2, 4, and 8 routes. This is 15 routes for each target. A window of W releases gives 2^W − 1 routes, so W = 8 gives 255. Testing every route costs about 3.4 to 3.5 times the stepped-only strategy.

Test only the route that the planner selects, plus the stepped reference. If a contract edge is withdrawn, require new evidence for the route that replaces it.

**Pair growth.** The number of source-target pairs inside the window grows by 4 for each release. Test only the pairs for the newest target each week. Evidence for older pairs stays valid only because the contract binds immutable artifact digests. A patch or a rebuild invalidates that evidence.

**Release candidates.** The release 0.62.0 had 6 candidates. The release 0.63.0 has at least 3. Run the full gate on the final candidate. Run a smoke test for each earlier candidate (T-1, core profile only). Six candidates cost about 84, 108, and 138 minutes in the low, mid, and high cases.

**Recurring human effort.** Each release needs an upgrade-impact review of chart values, CRDs, data formats, hash migrations, and dependency defaults. Each new source needs fixture upkeep. The window needs removal of its oldest source.

**One-time build (relative size).**

| Item                                    | Size |
|-----------------------------------------|------|
| Release-seeded fixture harness          | L    |
| Direct-versus-stepped state comparator  | M    |
| Fault-injection harness                 | M    |
| Historical CLI adapters for each source | M–L  |
| Contract attestation verifier           | M    |

### Validation entry points

Use existing tooling when implementing the stages:

```text
go test ./pkg/upgrade/... ./pkg/cli/cmd/upgrade/kubernetes -count=1
make test-validate-cli
make test-helm
make test-functional-upgrade-noncloud
make lint-go-windows
```

Use `make test` with the documented real API-server prerequisites for integration cases. The [test guide](../../../docs/contributing/contributing-code/contributing-code-tests/README.md) and [isolated functional runner](../../../docs/contributing/contributing-code/contributing-code-tests/running-functional-tests.md) describe setup. Real PostgreSQL and cloud cases need their own disposable profiles; a skipped test is not evidence.

The implementation must update the upgrade package README, CLI help, test guide, release guide, and conflicting recovery guidance. Coordinate user-facing documentation in the docs repository. This design-only PR does not claim that those future changes are complete.

## Design Review Notes

<!-- Human author: record review attendees, decision outcomes, and follow-up owners after review. -->
