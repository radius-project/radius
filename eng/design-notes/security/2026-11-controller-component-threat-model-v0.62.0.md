# Radius Controller Component Threat Model: v0.62.0

- **Current author**: @nicolejms.
- **Historical author**: ytimocin.
- **Status**: Draft; security review pending.
- **Baseline**: Radius v0.62.0, commit `37a8cbd33e990886460f4fd1987d6a4fefd901c5`.
- **Prior model**: [August 2024 Controller model](2024-08-controller-component-threat-model.md). The original document and both images remain unchanged.

## Overview

This document provides a threat model for the Radius Controller component. It describes the system, its assets, potential threats and recommended mitigations.

The controller turns Kubernetes objects and Flux source artifacts into Radius deployments. Permission to submit those inputs can cause actions under the controller's broader service identity.

The released controller registers DeploymentTemplate, DeploymentResource and Flux reconcilers. The original model's Recipe/Deployment reconcilers and validating webhook no longer describe this service. The scenarios below describe risks, not confirmed exploits.

## Terms and Definitions

| Term               | Definition                                                                             |
|--------------------|----------------------------------------------------------------------------------------|
| Reconciler         | Loop that compares desired state with observed state and performs updates.             |
| DeploymentTemplate | Radius Kubernetes resource carrying deployment template information.                   |
| DeploymentResource | Radius Kubernetes resource used in deployment resource reconciliation.                 |
| Flux artifact      | Source Controller archive referenced by a GitRepository status, with a URL and digest. |
| UCP                | Radius API routing service.                                                            |

## System Description

The Controller component enables users to manage Radius resources through the Kubernetes API. Users and automation submit desired state as Kubernetes resources. Reconciliation loops monitor those objects and take the actions needed to bring Radius and Kubernetes into that state.

The 2024 model described Recipe and Deployment controllers and a Recipe validating webhook. In v0.62.0, these are replaced by DeploymentTemplate, DeploymentResource and Flux reconcilers. Kubernetes still authenticates and authorizes object writes, but those checks do not automatically restrict every downstream action to the submitting user's privileges.

[Service registration][service] creates a controller-runtime manager and registers the three reconcilers. The manager also serves health checks and optional configured metrics. There is no Recipe validating webhook registered in this service setup.

Kubernetes admission still applies to objects submitted through the API. Installed admission controllers can validate or mutate those objects before persistence. They are cluster controls, not evidence that the removed Radius webhook is running. See the [Kubernetes controller documentation](https://kubernetes.io/docs/concepts/architecture/controller/) and [admission controller documentation](https://kubernetes.io/docs/reference/access-authn-authz/admission-controllers/) for those platform mechanisms.

Assets include desired deployment state, source contents, template parameters, generated objects, and the controller's Kubernetes/UCP authority. Inputs can be changed by Kubernetes object writers and approved source contributors. Cluster administrators and maintainers of approved source repositories are distinct trust roles.

### Architecture

The Controller component consists of these key parts:

- **Flux reconciler:** Watches Flux GitRepository objects and reads their source artifacts. It loads `radius-gitops-config.yaml`, compiles the selected Bicep inputs, and creates or updates DeploymentTemplate objects. Source configuration can select a target namespace and resource group; the controller can create namespaces.
- **DeploymentTemplate reconciler:** Watches DeploymentTemplate objects containing a compiled template, parameters and provider configuration. It submits create/update operations to Radius, records the long-running operation, and polls it on later reconciliations. Successful results are compared with previously recorded output resources to create or remove the corresponding DeploymentResource objects. Owner references and finalizers coordinate cleanup when a template is deleted.
- **DeploymentResource reconciler:** Tracks individual output resources and handles their deletion through Radius. Before starting a delete, it checks that the owning DeploymentTemplate exists with the expected UID and that the resource ID is within that template's deployment scope. It polls an outstanding delete and updates status/finalizers when it completes. These deletion guards are not a general authorization check on every create/update target.
- **Health checks:** The manager registers `healthz` and `readyz` checks. Kubernetes probes use them to determine whether the controller process is responding. They do not authenticate deployment inputs or verify that a recipe is safe.
- **Metrics:** The manager serves metrics when the metrics provider is enabled. Access to that listener is a separate network decision.

| Endpoint | Released setting                    | Intended access to verify at installation                  |
|----------|-------------------------------------|------------------------------------------------------------|
| Health   | Pod `3000`, HTTP `healthz`/`readyz` | Kubelet probes only; the chart creates no Service.         |
| Metrics  | Pod `9090`, HTTP `/metrics`         | Approved collectors only.                                  |
| Profiler | Pod `6060`, HTTP profiler listener  | Restricted operator diagnostics; deny untrusted workloads. |

The controller has no API listener. The chart creates no Service for it. Default profiling exposure is tracked in [#13881](https://github.com/radius-project/radius/pull/13881), which is open and outside the v0.62.0 baseline.

The reconcilers coordinate Radius operations through UCP and update Kubernetes state. Their [ClusterRole][rbac] includes broad access to deployment CRDs, namespace operations, Flux reads, and wildcard verbs/resources for `api.ucp.dev`. A source or CRD author's own cloud identity is not automatically used for the resulting operations.

### Implementation Details

#### Use of Cryptography

The controller uses Kubernetes client authentication and TLS for API-server calls. Operators must protect its credentials and API trust configuration.

Flux artifact retrieval delegates digest verification to the archive fetcher. A matching digest confirms the bytes named in Flux status; it does not independently authenticate their author. Someone who can change both the artifact and its trusted digest can supply different content.

The registered DeploymentTemplate reconciler still uses a hash: it stores a hash of the template spec in `status.statusHash` and compares it to decide whether to deploy again. It writes SHA-256 (`hashutil.Hex`) and also accepts the legacy SHA-1 value (`hashutil.LegacyHex`) so a v0.62 upgrade does not redeploy an unchanged spec. This is an active change-detection contract, not authentication, and is separate from the retired hashes in the next sentence. Proposed test: an unchanged spec with a legacy status hash should not submit a deployment.

The old SHA-1 configuration and connection-Secret hashes belonged to the removed Recipe/Deployment reconcilers. Replacing those hashes is not an outstanding migration task for these registered reconcilers. The current model instead considers integrity of source status, downloaded artifacts, templates and API requests.

#### Storage of secrets

The old model's per-Recipe and Deployment connection-Secret lifecycle is not a description of the registered reconcilers. Current templates, parameters, generated objects, status, events, and logs must still be treated as potentially sensitive. A template can include sensitive inputs even if its API field is not named `secret`.

DeploymentTemplate objects persist deployment input and operation state through Kubernetes. DeploymentResource objects persist resource IDs, ownership and deletion state. Anyone who can read these objects or their diagnostics may learn application topology or supplied values.

Secret access remains subject to Kubernetes RBAC and storage configuration. The presence of a Kubernetes Secret does not by itself provide encryption at rest. The source review did not establish redaction for every template field, failure message or event.

#### Data Serialization / Formats

The controller reads CRDs and Flux status through Kubernetes clients, downloads and extracts source archives, parses YAML/JSON, and compiles Bicep. Radius resource IDs use a shared custom parser. Standard-format parsers do not establish that a syntactically valid deployment is authorized or inexpensive.

[Archive fetcher construction][fetcher] supplies retries and digest handling. Archive byte limits are tracked separately in [#13906](https://github.com/radius-project/radius/issues/13906). The open fix PR [#13908](https://github.com/radius-project/radius/pull/13908) adds 100 MiB limits for stored downloads and cumulative extracted file sizes; those changes are not active in the v0.62.0 baseline.

### Clients

1. **Kubernetes API Server:** Users and automation create, update or delete watched objects through the API. The controller initiates authenticated watches and reads to observe those changes. API-server watch delivery is not a separate unauthenticated inbound controller API.
2. **Flux Source Controller:** Publishes GitRepository status and serves source artifacts. Approved source contributors can change the content compiled into a deployment, even when they cannot edit the controller Pod.
3. **Health Check Probes:** Kubernetes calls the controller manager's health and readiness endpoints.
4. **Metrics Scrapers:** Monitoring clients can scrape the configured metrics listener.

UCP is a downstream dependency. The controller submits resource deployments and polls operations using its configured Radius connection.

## Trust Boundaries

The controller normally runs in `radius-system` with UCP and the other Radius services. A different Helm release namespace changes that location, not the need to protect its service account and configuration.

Namespaces separate object names and provide a scope for grants and admission rules. They do not automatically isolate network traffic or prevent a controller with cluster-wide grants from writing elsewhere. The Kubernetes API server is a trusted dependency; managed clusters need not host it as a Pod in `kube-system`.

| Boundary                                | Protection                                                        | Limit                                                                                      |
|-----------------------------------------|-------------------------------------------------------------------|--------------------------------------------------------------------------------------------|
| User to watched Kubernetes object       | Kubernetes authentication, RBAC and installed admission policies. | The operator must restrict who can submit deployment/source inputs.                        |
| Flux source to downloaded bytes         | Artifact digest supplied to the fetcher.                          | Source status and the party producing that digest must be trusted.                         |
| Artifact to compiler/controller process | Libraries parse the archive and files.                            | Compilation and extraction consume controller resources; this is not a sandbox claim.      |
| Controller to UCP                       | SDK connection configured from the installation.                  | Radius authorization mode settings do not supply user-level checks.                        |
| Controller to output namespaces         | ClusterRole grants enable writes.                                 | Namespace selection is not evidence that a source author is authorized for that namespace. |

The [UCP model](2026-11-ucp-component-threat-model-v0.62.0.md) lists shared transport and network defaults. The removed webhook's mTLS connection does not protect the current controller-to-UCP path.

### Key Points of Namespaces

1. **Resource scope:** Source and deployment objects belong to namespaces, but the controller can act with permissions beyond an individual object's author.
2. **Access controls:** Operators must configure Kubernetes grants and admission for deployment CRDs, GitRepository objects, status writers and controller credentials.
3. **Separation of teams:** Separate namespaces and approved sources help organize trust groups. Source-selected target namespaces/resource groups still need an explicit policy.

## Assumptions

This threat model assumes that:

1. The Radius installation and controller image/configuration have not been tampered with.
2. The Kubernetes control plane and approved Flux Source Controller are not compromised.
3. Kubernetes authenticates and authorizes API requests. Radius cannot prevent actions taken by a cluster administrator.
4. Operators protect the controller service account and restrict approved source selection and status writes.

Namespace users, source contributors and cluster administrators are separate trust roles. A matching digest does not make an artifact safe to compile or deploy. Operators must review source changes and permitted deployment targets.

## Data Flows

### Diagram

```mermaid
flowchart LR
    User["Kubernetes writer"]
    Repo["Approved Git source"]
    Flux["Flux Source Controller"]
    K["Kubernetes API / CRDs"]
    subgraph Controller["Controller process"]
        F["Flux reconciler / compiler"]
        R["Template and resource reconcilers"]
    end
    U["UCP dependency"]
    Target["Namespaces / generated objects"]
    User -->|"F1: authenticated object writes"| K
    Repo -->|"F2: source revision"| Flux
    Flux -->|"F3: artifact status"| K
    K -->|"F4: watch / read"| F
    Flux -->|"F5: archive bytes + digest check"| F
    F -->|"F6: compiled DeploymentTemplate"| K
    K -->|"F7: watch / read"| R
    R -->|"F8: deployment requests / polling"| U
    F -->|"F9: service-identity writes via API"| Target
    R -->|"F10: status / events via API"| K
```

F1 admits desired state under the submitting user's Kubernetes permissions. F2-F6 translate repository content into deployment inputs. F7-F8 act on those inputs under the controller's identity. F9-F10 return objects and operational information. Direct DeploymentTemplate submission can bypass the Flux path but not Kubernetes API controls.

1. **A user changes a source or deployment object:** Kubernetes authenticates and authorizes the object write and applies installed admission controls before saving it.
2. **Flux publishes an artifact:** Source Controller fetches an approved repository revision, publishes an archive, and records its URL and digest in GitRepository status.
3. **The Flux reconciler creates a template:** It downloads and checks the archive against the supplied digest, extracts it, reads `radius-gitops-config.yaml`, compiles the selected Bicep and writes DeploymentTemplate objects.
4. **The DeploymentTemplate reconciler starts a Radius operation:** It compares desired and observed state, submits the template and parameters through UCP, records the operation, and polls on subsequent reconciliations.
5. **The controller records results:** Successful output resources are represented by owned DeploymentResource objects. Status and Kubernetes events describe progress or failure.
6. **Deletion is reconciled:** The DeploymentResource reconciler validates ownership and deployment scope before requesting deletion through Radius. It polls for completion and removes the finalizer. Template finalizers coordinate dependent cleanup.

The controller communicates with Kubernetes to read watched objects, create namespaces and generated objects, and update status, events, ownership and finalizers. It communicates with UCP to submit deployments, query their results and delete eligible resources. Kubernetes authorizes the controller identity on these calls, not the original Git contributor's cloud identity.

## Threats

**Severity scale:** H (High) means broad infrastructure authority, credential/secret disclosure, cross-application changes, or loss of required recovery data. M (Medium) means bounded service disruption, limited data exposure, or weakened detection. L (Low) means limited, recoverable local effects without sensitive-data or authority loss. Ratings consider the stated attacker access and released controls; optional mitigations are not assumed active. These are qualitative threat-model ratings for review, not CVSS scores or confirmed findings. Shared threats take the rating in their owner's linked definition.

<!-- Preserve links to the previous local threat headings. -->
<!-- markdownlint-disable MD033 -->
<a id="ctrl-01-a-narrow-object-write-causes-broad-deployment-actions"></a>
<a id="ctrl-07-reconciliation-is-misattributed"></a>
<!-- markdownlint-enable MD033 -->

### Shared threats

This model defines controller-owned threats, including those shared with other components. The table links to shared threats owned by other components.

The linked entries own the shared threats' impact, mitigation and status. Use the [UCP control matrix](2026-11-ucp-component-threat-model-v0.62.0.md#shared-default-control-matrix) for shared release defaults.

| Canonical threat                                                                                                                                                                                                                                                                                | Controller context                                                                                                                                                                                           | Previous local label         |
|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------------------------|
| [UCP-05: Shared infrastructure authority](2026-11-ucp-component-threat-model-v0.62.0.md#ucp-05-broad-api-access-becomes-broad-cloud-access)                                                                                                                                                     | Kubernetes checks the F1 CRD write, but F6/F8 use the controller's broad Radius role. Restrict CRD/GitRepository writers and approved source contributors/revisions. CTRL-02 covers source-selected targets. | CTRL-01                      |
| [UCP-07: Shared-identity attribution](2026-11-ucp-component-threat-model-v0.62.0.md#ucp-07-shared-service-identities-weaken-attribution)                                                                                                                                                        | Link F8 operations to the Git revision and F1 object writer using reconciliation logs/events, Kubernetes audit and source review history. This installation-specific correlation was not tested.             | CTRL-07                      |
| [UCP-02: Redirected service requests](2026-11-ucp-component-threat-model-v0.62.0.md#ucp-02-provider-or-plane-configuration-redirects-privileged-requests) and [UCP-03: Internal traffic interception](2026-11-ucp-component-threat-model-v0.62.0.md#ucp-03-internal-traffic-is-read-or-changed) | Apply to the Radius connection at F8. CTRL-05 retains the distinct Kubernetes API identity/trust risk at F4.                                                                                                 | CTRL-05, Radius-service part |

### CTRL-02: Source configuration targets another namespace or resource group

**Severity:** H (High). An approved source contributor can direct controller authority toward a namespace or resource group outside the contributor's intended scope.

**Starting access:** Kubernetes writer.

**Description:** A contributor changes namespace/resource-group selections in the Flux configuration consumed at F5-F6.

**Impact:** Desired state could be created in a scope that the contributor could not write directly, subject to controller and backend permissions.

**Mitigation:** Treat approved source configuration as privileged, validate permitted targets through operator policy, and separate sources by trust group.

**Status:** Follow-up is tracked through the [private security process](https://github.com/radius-project/internal-issues/issues/37). Investigation and remediation remain pending; this model does not claim that every downstream backend permits unintended access.

### CTRL-03: An artifact source is substituted

**Severity:** H (High). Control of the trusted artifact status or producer can substitute deployment content executed under controller/backend authority.

**Starting access:** Publisher.

**Description:** A party able to change Flux artifact status or its trusted producer supplies a malicious archive and corresponding digest.

**Impact:** Unexpected template execution, deployment changes, or compiler exposure to hostile input.

**Mitigation:** Protect Source Controller, status write permissions and repository credentials; approve source revisions and publishers.

**Status:** Digest checking is implemented through the fetcher. It does not authenticate a publisher independently of the trusted status/source path.

### CTRL-05: Configuration or network changes spoof a dependency

**Severity:** M (Medium). The scenario requires changes to protected Kubernetes connection or trust configuration and affects reconciliation data and availability.

**Starting access:** Operator.

**Description:** An actor able to change the controller's Kubernetes API endpoint, credentials or certificate trust directs F4 toward an unintended API server. Radius-service redirection and internal HTTP traffic at F8 use UCP-02/UCP-03 in the Shared threats table.

**Impact:** Template/parameter disclosure, false reconciliation results, or outage.

**Mitigation:** Protect Kubernetes connection configuration and credentials and preserve API-server TLS verification. Apply network access controls from the linked UCP matrix.

**Status:** Kubernetes client authentication/TLS applies to API-server calls. Changing this trust configuration is distinct from observing the internal HTTP paths in UCP-03.

### CTRL-06: Deployment data leaks through Kubernetes state or diagnostics

**Severity:** H (High). A reader of generated state or diagnostics can obtain embedded deployment credentials when those values are present.

**Starting access:** Reader.

**Description:** A reader of generated template objects, status, events, logs, or diagnostics obtains values supplied at F1/F5/F10.

**Impact:** Exposure of application metadata, deployment parameters, or embedded credentials.

**Mitigation:** Use references rather than inline secrets where supported, limit read access, and review diagnostic sinks and retention.

**Status:** Operators control reads of generated objects and diagnostics. This review did not check every template field or error path for redaction.

## Open Questions

- Which target namespace/resource-group policies will operators require for Flux inputs?
- What compilation-time limits are acceptable for approved repositories?
- Which template fields and failure paths can reach logs, status, and events without redaction?

## Action Items

| Owner       | Follow-up and completion criteria                                                                                                                                                                             | Tracking                                                                        |
|-------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|---------------------------------------------------------------------------------|
| Operators   | List approved CRD/source writers and target namespaces/resource groups. Verify that object grants and source review rules match that list.                                                                    | [#13926](https://github.com/radius-project/radius/issues/13926)                 |
| Maintainers | Define permitted source-to-target mappings and add tests that reject disallowed targets.                                                                                                                      | [Private tracking](https://github.com/radius-project/internal-issues/issues/37) |
| Maintainers | Define compilation-time limits and test inputs that exceed the approved limits.                                                                                                                               | [#13926](https://github.com/radius-project/radius/issues/13926)                 |
| Operators   | Restrict template/status/log readers and record a source revision, Kubernetes change and Radius operation for one deployment. Complete when the records can be joined without exposing secret values.         | [#13926](https://github.com/radius-project/radius/issues/13926)                 |
| Maintainers | Review the original least-privilege, NetworkPolicy and non-root actions against the released controller Pod and role. Record required grants, allowed peers and process UID; test the accepted configuration. | [#13926](https://github.com/radius-project/radius/issues/13926)                 |

## Review Notes

<!-- Preserve the earlier review link without keeping CTRL-04 in the threat list. -->
<!-- markdownlint-disable MD033 -->
<a id="ctrl-04-downloads-extraction-or-compilation-exhaust-resources"></a>
<!-- markdownlint-enable MD033 -->

CTRL-04 is removed from the threat list at the author's request. Archive byte-limit work is tracked in [#13906](https://github.com/radius-project/radius/issues/13906) and the open fix PR [#13908](https://github.com/radius-project/radius/pull/13908), outside the v0.62.0 baseline. These byte limits do not bound total network traffic, transfer time, compilation time or every other source-processing cost.

Review covers the released source. No live controller tests were run. Security review is pending.

The 2024 spoofed UCP/API-server threats map to UCP-02/UCP-03 and CTRL-05. The old webhook spoofing threat is retired because that webhook is not registered. The former CTRL-04 archive-size item is tracked in the separate follow-up above. Secret disclosure remains CTRL-06 without assuming payloads contain no secrets. Kubernetes privilege delegation maps to UCP-05 and the distinct source-target checks in CTRL-02. CTRL-07 is now a local reference to UCP-07, not a separate attribution threat.

Old SHA-1 deployment-hash migration work does not apply to the removed reconcilers. The least-privilege, non-root and network-policy actions remain installation/source checks, not completed controls inferred from the age of the original model. The original PNGs are preserved but not reused as current diagrams.

## References

- [Controller service and registration][service].
- [Controller ClusterRole][rbac] and [chart deployment][deployment].
- [Flux reconciliation][flux] and [archive fetcher][fetcher].
- [DeploymentTemplate reconciler][template] and [DeploymentResource reconciler][resource].
- [Released CRDs][crds].

[service]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/controller/service.go
[rbac]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/deploy/Chart/templates/controller/rbac.yaml
[deployment]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/deploy/Chart/templates/controller/deployment.yaml
[flux]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/controller/reconciler/flux_controller.go
[fetcher]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/controller/reconciler/archivefetcher.go
[template]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/controller/reconciler/deploymenttemplate_reconciler.go
[resource]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/controller/reconciler/deploymentresource_reconciler.go
[crds]: https://github.com/radius-project/radius/tree/37a8cbd33e990886460f4fd1987d6a4fefd901c5/deploy/Chart/crds/radius
