# Radius Applications RP Component Threat Model: v0.62.0

- **Current author**: @nicolejms.
- **Historical author**: @nithyatsu.
- **Status**: Draft; security review pending.
- **Baseline**: Radius v0.62.0, commit `37a8cbd33e990886460f4fd1987d6a4fefd901c5`.
- **Prior model**: [August 2024 Applications RP model](2024-08-applications-rp-component-threat-model.md). The original document and both images remain unchanged.

## Overview

This document provides a threat model for the Radius Applications RP component. It identifies potential security threats, describes the system and its assets, and records existing controls and recommended mitigations.

Applications RP manages core and portable application resources under the permissions of the Radius installation. An application definition can therefore cause Kubernetes and cloud actions beyond the submitting user's direct permissions.

The main risks are untrusted workload code, misuse of shared deployment identities, and exposure of application secrets. The scenarios below describe risks, not confirmed exploits.

## Terms and Definitions

| Term              | Definition                                                                                                 |
|-------------------|------------------------------------------------------------------------------------------------------------|
| RP                | Resource provider.                                                                                         |
| Portable resource | Application-facing resource implemented by the Dapr, Datastores or Messaging providers.                    |
| Target cluster    | Kubernetes cluster receiving application output resources, which can differ from the Radius control plane. |
| Recipe            | Registered infrastructure deployment definition executed for a resource.                                   |
| UCP               | Radius request router and cloud/credential integration point.                                              |
| DE                | Deployment Engine; receives template deployments through UCP.                                              |

## System Description

Applications RP is a Radius control-plane microservice that acts as resource provider for an application and its resources. When users deploy an application using Radius, Applications RP manages the lifecycle of the created resources on the user's behalf.

- Deploying an application may launch the user application's code on the same cluster as Radius, or a different cluster.
- Deploying an application may create resources in the cloud using recipes. These recipes are Bicep or Terraform code responsible for creating application infrastructure components such as databases.
- As a result, Applications RP has access to the user's configured cloud credentials and can manage resources within the permissions of those credentials.

The [Applications RP process][root] hosts core and portable providers. Its [UCP routes][ucp] include `Applications.Core`, `Radius.Core`, `Applications.Dapr`, `Applications.Datastores`, and `Applications.Messaging`. [Dynamic RP](2026-11-dynamic-rp-component-threat-model-v0.62.0.md) handles generic types in a separate process.

Resource providers communicate over HTTP and manage the lifecycle of resources. Users and clients normally communicate with UCP, which forwards relevant requests to Applications RP. This routing arrangement does not prevent direct requests from a client that can reach the RP over the network.

The RP has a datastore for Radius resource records, a message queue for asynchronous requests, and a secret provider for sensitive information. These are configurable shared components. Their credentials and access rules are part of the RP's security boundary.

Assets include application definitions, workload manifests, connection values, TLS materials, cloud credentials, managed identities, operation records, and Kubernetes/cloud permissions. Actors include application authors, trusted recipe publishers, operators, and neighboring workloads.

### Architecture

The RP contains providers for several groups of application resources:

- **Core resources:** `Applications.Core` manages applications, environments, containers, gateways, volumes and secret stores. Core renderers produce Kubernetes objects and related identity/access configuration.
- **Dapr resources:** `Applications.Dapr` manages application-facing Dapr resources.
- **Datastore resources:** `Applications.Datastores` supports portable database resources such as SQL databases, MongoDB and Redis caches.
- **Messaging resources:** `Applications.Messaging` supports messaging resources such as RabbitMQ queues.

Applications RP uses the shared recipe engine to execute recipes. Bicep recipes are fetched from OCI-compliant registries. Terraform recipes use module sources and can download modules and provider binaries. Recipe publishers supply executable infrastructure definitions, not just passive resource data.

The [Terraform executor][execute] runs a subprocess with access to the RP container's environment and files. The [RP Pod][deployment] has a `/terraform` working volume. Chart startup pre-downloads the configured Terraform version, `1.16.5`, by default; the [installer][install] uses a shared binary and per-execution directories. These directories do not isolate recipes from the RP. Recipe outputs are converted into Radius output resources and recorded in the datastore.

To deploy a Bicep recipe, Applications RP sends a request to UCP, which forwards it to the Deployment Engine. The [recipe execution model](2026-11-recipe-execution-threat-model-v0.62.0.md) covers artifact retrieval, execution credentials, state and process access in more detail.

The RP uses a queue to process requests asynchronously. Information about resources that are deployed or being deployed is stored in the datastore.

The [chart][config] listens on `0.0.0.0:5443`; UCP uses an HTTP URL despite the port number. API-server state and queues and Kubernetes Secrets are defaults. PostgreSQL is optional. [Target-cluster configuration][values] is disabled by default; when enabled it supplies a kubeconfig Secret to supported execution paths. It does not move the control-plane queue or Terraform's default state backend to the target cluster.

| Endpoint | Released setting                   | Intended access to verify at installation                     |
|----------|------------------------------------|---------------------------------------------------------------|
| API      | `0.0.0.0:5443`, HTTP               | UCP and required Radius peers; deny untrusted direct callers. |
| Metrics  | Pod `9090`, HTTP `/metrics`        | Approved collectors only.                                     |
| Profiler | Pod `6060`, HTTP profiler listener | Restricted operator diagnostics; deny untrusted workloads.    |

Default profiling exposure is tracked in [#13881](https://github.com/radius-project/radius/pull/13881), which is open and outside the v0.62.0 baseline.

#### Example application deployment

Consider a Bicep application definition with a container that queries a SQL database. A registered SQL recipe supplies the database infrastructure.

1. The CLI compiles the definition and sends a deployment request to UCP.
2. UCP sends the template deployment to the Deployment Engine.
3. The Deployment Engine sends resource requests back through UCP. UCP forwards the core and portable resource operations to Applications RP.
4. For the container, Applications RP renders the Kubernetes Deployment, service account, Role and RoleBinding. It renders a Service when the container declares ports.
5. If the container requires supported Azure workload identity, rendering also creates the managed/federated identity resources and access configuration required for that connection. These actions use the configured cloud credentials; they are not required for every container.
6. For the SQL resource, Applications RP resolves the registered recipe and retrieves its Bicep artifact from the OCI registry.
7. Applications RP requests deployment of that recipe through UCP and records resource and operation state.
8. UCP forwards the recipe deployment to the Deployment Engine. Subsequent resource operations use the relevant cloud or Kubernetes provider.
9. Workers resolve output values and connections and update stored resource state. The container uses its resulting identity and connection configuration to access the database.

The exact output objects depend on the resource definition, environment and recipe. The data-flow diagram below shows the shared boundaries for this example and other application operations.

### Implementation Details

#### Use of Cryptography

The [Terraform Kubernetes backend][backend] hashes the environment, application and resource identity to construct a state-Secret suffix. New suffixes use the Go SHA-256 helper, truncated to 40 hexadecimal characters. Existing SHA-1-named state Secrets are located for compatibility so an upgrade does not abandon their state. The hash identifies the backend; it does not encrypt the state or authorize a caller.

The [container renderer][containerrender] also writes a deterministic digest of generated container secret data to the Deployment pod template annotation `radapp.io/secret-hash`, so a Secret change triggers a rollout. In v0.62.0 this digest is SHA-1 (`kubernetes.HashSecretData`), kept to avoid a rollout of every workload on upgrade. It is separate from the Terraform state-naming hash above. Principals that can read Deployments, but not Secrets, can see the annotation value; the digest is not a credential, but it changes when the secret data changes. A synthetic render test can check that `radapp.io/secret-hash` changes when the secret data changes.

Kubernetes/cloud client transports use their configured credentials and trust stores. TLS certificates and private keys can be application assets. Internal UCP-to-RP traffic is not encrypted by the chart's HTTP endpoint.

Applications RP also uses the shared queue, store and secret-provider libraries. Their cryptography and storage defaults are described in the [UCP model](2026-11-ucp-component-threat-model-v0.62.0.md#implementation-details).

#### Storage of secrets

Applications RP handles both application secrets and credentials used to manage Kubernetes and cloud resources.

##### Managing cloud credentials

Applications RP requires AWS or Azure credentials when a deployment manages resources in those clouds. It reads registered credentials through the shared secret provider. With the default Kubernetes provider, a principal with sufficient Secret read access in the release namespace can read those credentials.

Federated identity is supported for Azure and AWS. Operators should prefer it where supported to avoid storing long-lived cloud secrets. Federation still grants the RP authority to act in the selected cloud scope, so role assignments must remain limited.

##### Managing secrets for applications

[Core secret stores][secretstore] use Kubernetes Secrets to hold application values such as TLS certificates and private keys. The handler validates types and encodings. When a reference omits the namespace, the handler resolves it from the application or environment.

For `Applications.Core/secretStores`, `properties.resource` names a Kubernetes Secret as `namespace/name` or `name`. For example, an application-scoped store can refer to an existing Secret with `properties.resource: 'team-a/db-credentials'` and select its `password` key with `properties.data.password: { encoding: 'base64' }`. Set the encoding explicitly: an empty entry can default to `raw`. The `listSecrets` action base64-decodes the bytes it reads from the backing Secret only when the entry encoding is `raw`, so a `raw` entry needs a backing value that itself holds base64 text. An ordinary `stringData.password` value round-trips unchanged with `base64`. Test the example through PUT and `listSecrets` before relying on it. The handler checks that the referenced Secret and selected key exist. It rejects `properties.data.<key>.valueFrom`; that field is reserved for other secret-store implementations.

###### Managing secrets for datastores

Portable datastore resources can require connection strings, usernames and passwords. The 2024 model described a planned removal of inline secrets. That plan does not establish a release-wide guarantee for v0.62.0; each portable type's secret contract must be checked before supplying credentials.

Values can also enter resource definitions, rendered objects, recipe inputs/outputs, Terraform state and diagnostics. Operators must protect Secret access and configure storage encryption.

#### Access to cluster

The RP can create and manage Kubernetes resources on behalf of the user. For example, it can deploy a container from a user-selected image. That image executes code with the Pod's identity and can access the resources allowed to that identity and network.

The RP authenticates to the control-plane cluster using its configured Kubernetes credentials. Supported external-target paths can instead use the injected target kubeconfig. Operators must scope both identities, protect the kubeconfig Secret, and apply admission policies to the resulting workloads.

#### Exposing User Application to Internet

The [gateway renderer][gateway] creates Contour HTTPProxy objects that expose a Kubernetes Service outside the cluster. Gateways can use HTTP or HTTPS. Operators and application owners must select HTTPS and protect the required certificates when the application's access policy requires encrypted traffic.

#### Bicep Recipe execution

The recipe engine retrieves a Bicep artifact from an OCI-compliant registry, using the configured registry/cloud credentials when authentication is required. After retrieval, the RP requests deployment through UCP. A recipe can create infrastructure within the permissions of the execution identity.

Registry clients use TLS by default. Plain HTTP support for local registries is a separate, weaker configuration; it permits observation or modification of traffic on that path. Transport protection does not by itself establish that the recipe publisher or its infrastructure changes are trusted.

#### Terraform Recipe execution

Terraform retrieves modules and providers and executes them in the RP container. Source authentication and transport depend on the selected module source and configuration; this model does not assume every possible Terraform source is HTTPS-only.

The executor inherits the process environment and adds configured recipe overrides and secrets. Providers have the process's allowed file and network access. The released path is not a separate per-recipe container, and a temporary directory does not isolate a malicious provider from credentials readable by that process.

#### Data Serialization / Formats

Radius resource IDs use a custom string format and a shared parser. JSON resource bodies, image references, connection data, base manifests and recipe artifacts enter through application operations. Go JSON libraries handle resource interchange; Kubernetes and recipe tooling parse their own formats.

### Clients

**UCP** is the intended resource API caller. It forwards application and portable resource operations and returns the RP's responses to the requesting client. A reachable workload may also contact the RP directly unless networking prevents it.

Workers consume asynchronous operations. Kubernetes APIs, registry/cloud endpoints, health probes, metrics clients and profiling clients participate in the other execution and diagnostic flows.

## Trust Boundaries

Applications RP and UCP run in the configured release namespace, normally `radius-system`. Kubernetes RBAC must restrict changes to their Deployments, service accounts, configuration and Secrets.

The workload cluster is a separate boundary even when it is also the control-plane cluster. Applications use their configured namespace, while Radius's own state and queue remain in the control plane. The Kubernetes API server is a trusted dependency; its physical placement need not be a Pod in `kube-system`.

| Boundary                      | Authority or data crossing it                                                                           |
|-------------------------------|---------------------------------------------------------------------------------------------------------|
| Application author to RP      | Desired state interpreted under installation authority.                                                 |
| UCP to RP                     | HTTP resource payloads and operation responses.                                                         |
| RP to workload cluster        | Manifests, service accounts, roles, bindings, Services and ingress objects as required by the resource. |
| RP to identity/cloud services | Credentials and permission to create or connect infrastructure.                                         |
| RP to stores/queue            | Durable desired state and asynchronous operation data.                                                  |
| Recipe publisher to executor  | Executable infrastructure definitions; detailed in the recipe model.                                    |

Application namespaces help scope Kubernetes grants, but do not alone isolate networks, validate container images, or limit Radius cloud authority. Gateway creation can expose workloads outside the cluster and must be treated as an application security decision.

The RP does not implement a separate granular authorization system for each application author. The release's reserved RBAC mode settings do not enforce that boundary. The intended UCP routing path therefore needs Kubernetes access controls and network restrictions; the HTTP listener does not itself prove a request came from UCP.

## Assumptions

This threat model assumes that:

1. The Radius installation, including the RP image and configuration, has not been tampered with.
2. The Kubernetes control plane and the selected cloud APIs are not compromised.
3. Kubernetes authenticates and authorizes requests made through its API. Radius cannot prevent actions by a cluster administrator.
4. Operators protect Radius stores, queues, Secret access and cloud IAM. A store or queue writer can affect the work the RP performs.
5. The intended UCP path is restricted to approved callers. Direct network callers are not considered authorized merely because they can reach the RP.

Application authors need not be trusted to change recipes or grant cloud roles. Other namespace users and workload images are not assumed trusted. Workload-cluster admission, network isolation, trusted-image policies and HTTPS ingress are not assumed to be installed by Radius.

## Data Flows

### Diagram

```mermaid
flowchart LR
    U["UCP"]
    Other["Reachable cluster client"]
    subgraph CP["Radius control plane"]
        RP["Applications RP API"]
        W["Async worker / renderers"]
        Q[("Queue and resource records")]
        S[("Credential / secret provider")]
    end
    Recipe["Shared recipe execution"]
    Cloud["Cloud APIs / identity"]
    K["Workload cluster API"]
    Gateway["Rendered application gateway / workload"]
    Public["External application clients"]
    U -->|"F1: HTTP resource operations"| RP
    Other -.->|"F2: direct request if reachable"| RP
    RP -->|"F3: save / enqueue"| Q
    Q -->|"F4: read / dequeue"| W
    W -->|"F5: resolve credentials / secrets"| S
    W -->|"F6: execute registered definition"| Recipe
    W -->|"F7: apply rendered resources"| K
    K -.->|"F7a: reconciled configuration"| Gateway
    W -->|"F8: identity / cloud operations"| Cloud
    Public -->|"F9: configured gateway protocol"| Gateway
```

F1-F4 convert desired state into worker actions. F5-F8 cross privileged service boundaries. The selected workload cluster can be external, while state remains in the control plane. F9 is application traffic, not the Radius management API.

1. UCP forwards resource operations to Applications RP and receives the corresponding response.
2. The RP saves desired state and queues asynchronous work. By default, both use Kubernetes API-server records.
3. A worker reads the operation and resolves the resource's credentials, secrets and environment configuration.
4. For a recipe-backed resource, the worker retrieves the registered recipe. Bicep deployment goes through UCP; Terraform executes locally and calls the required infrastructure APIs.
5. For a rendered Kubernetes resource, such as a container, the RP applies the generated objects through the selected workload cluster's API.
6. Resource results, output references and operation status are saved for later reads. Gateway traffic follows the application's separately configured HTTP/HTTPS path.

## Threats

**Severity scale:** H (High) means broad infrastructure authority, credential/secret disclosure, cross-application changes, or loss of required recovery data. M (Medium) means bounded service disruption, limited data exposure, or weakened detection. L (Low) means limited, recoverable local effects without sensitive-data or authority loss. Ratings consider the stated attacker access and released controls; optional mitigations are not assumed active. These are qualitative threat-model ratings for review, not CVSS scores or confirmed findings. Shared threats take the rating in their owner's linked definition.

<!-- Preserve links to the previous local threat headings. -->
<!-- markdownlint-disable MD033 -->
<a id="app-01-a-direct-or-spoofed-caller-submits-resource-operations"></a>
<a id="app-02-http-traffic-is-read-or-changed"></a>
<a id="app-04-identity-or-recipe-authority-exceeds-the-authors-intended-scope"></a>
<a id="app-07-deployment-work-consumes-shared-capacity"></a>
<!-- markdownlint-enable MD033 -->

### Shared threats

This model defines Applications RP-owned threats, including those shared with other components. The table links to shared threats owned by other components.

The linked entries own the shared threats' impact, mitigation and status. The [UCP control matrix](2026-11-ucp-component-threat-model-v0.62.0.md#shared-default-control-matrix) owns shared release defaults. Previous local labels are retained here only to map earlier reviews.

| Canonical threat                                                                                                                                            | Applications RP context                                                                                                                                                                                                                                                                                                    | Previous local label        |
|-------------------------------------------------------------------------------------------------------------------------------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-----------------------------|
| [UCP-01: Direct API access](2026-11-ucp-component-threat-model-v0.62.0.md#ucp-01-a-reachable-client-bypasses-the-intended-api-entry-path)                   | F2 reaches the RP without the intended Kubernetes entry checks.                                                                                                                                                                                                                                                            | APP-01, direct-call case    |
| [UCP-02: Redirected service requests](2026-11-ucp-component-threat-model-v0.62.0.md#ucp-02-provider-or-plane-configuration-redirects-privileged-requests)   | Changed discovery/configuration sends F1 payloads to an impersonating RP.                                                                                                                                                                                                                                                  | APP-01, spoofed-server case |
| [UCP-03: Internal traffic interception](2026-11-ucp-component-threat-model-v0.62.0.md#ucp-03-internal-traffic-is-read-or-changed)                           | F1 carries resource operations over HTTP. Kubernetes client TLS protects a different path.                                                                                                                                                                                                                                 | APP-02                      |
| [UCP-05: Shared infrastructure authority](2026-11-ucp-component-threat-model-v0.62.0.md#ucp-05-broad-api-access-becomes-broad-cloud-access)                 | F6/F8 can use installation authority for recipes, managed identities and role assignments. Recipe parameter scope is covered by [RECIPE-02](2026-11-recipe-execution-threat-model-v0.62.0.md#recipe-02-valid-parameters-misuse-shared-infrastructure-authority).                                                           | APP-04                      |
| [UCP-06: Shared request capacity](2026-11-ucp-component-threat-model-v0.62.0.md#ucp-06-expensive-requests-or-auxiliary-endpoints-exhaust-or-disclose-state) | Repeated F3-F8 operations consume queue/worker capacity. RP concurrency/retry and memory settings do not assign per-user quotas; external execution costs were not tested. See [RECIPE-07](2026-11-recipe-execution-threat-model-v0.62.0.md#recipe-07-concurrent-execution-exhausts-shared-capacity) for execution limits. | APP-07                      |

### APP-03: An application definition runs an untrusted workload

**Severity:** M (Medium). A permitted author can affect workload resources; the stated access remains bounded by the admitted Pod identity and policy.

**Starting access:** Resource author.

**Description:** A permitted application author submits an untrusted image or manifest settings through F1, leading to F7. The resulting container executes application-supplied code; Radius does not determine that the code is safe.

**Impact:** Code runs with the resulting Pod identity and its allowed access to secrets, network, CPU and memory. It can disclose accessible credentials, consume cluster capacity, or change resources its identity is permitted to manage.

**Mitigation:** Restrict authorship, enforce workload admission and image policy, scope service accounts, and apply workload resource/network limits.

**Status:** Kubernetes admission/RBAC can enforce operator policies. Radius does not make an arbitrary application image trusted merely by placing it in an application namespace.

### APP-05: Stored or rendered values expose secrets

**Severity:** H (High). Access to retained application credentials can grant cloud or registry permissions.

**Starting access:** Reader.

**Description:** A reader of F3/F5 application state, rendered workload data or RP diagnostics obtains sensitive application values. Shared control-plane credential access is [UCP-04](2026-11-ucp-component-threat-model-v0.62.0.md#ucp-04-store-or-credential-access-exposes-authority-beyond-one-application); Terraform backend state is [RECIPE-04](2026-11-recipe-execution-threat-model-v0.62.0.md#recipe-04-state-leaks-is-replaced-or-is-lost).

**Impact:** Application credential disclosure or use of cloud/registry permissions.

**Mitigation:** For core secret stores, reference an existing Kubernetes Secret through `properties.resource` and select the needed entries in `properties.data`. An ordinary GET omits the value. The `listSecrets` action is a separate read path: `secretstores.ListSecrets.Run` loads the backing Secret with the RP client and returns the selected values to the caller. Restrict who can call `listSecrets` as well as who can read the Secret, resource state and logs. Deployment readers can see the `radapp.io/secret-hash` pod-template annotation (SHA-1 digest of generated container secret data). Test with a synthetic store that GET omits the value and that only intended callers can use the action. Configure cluster storage encryption. Check each portable type's own secret contract before supplying credentials.

**Status:** The core secret-store handler checks references and removes supplied secret values before saving its metadata. That finding applies to this handler, not every portable field. The portable API and diagnostic paths listed in Open Questions still need review.

### APP-06: Target selection or gateway settings cross an unintended boundary

**Severity:** H (High). A configuration writer can cross an application namespace boundary or expose a workload without its intended access controls.

**Starting access:** Kubernetes writer.

**Description:** A configuration writer changes the application namespace or gateway settings used in F7/F9. Changes to the target kubeconfig are covered by [RECIPE-05](2026-11-recipe-execution-threat-model-v0.62.0.md#recipe-05-target-credentials-redirect-execution), including the RP's rendered-resource path.

**Impact:** Resources reach an unintended namespace, or an application becomes reachable without the intended TLS/access controls.

**Mitigation:** Protect application namespace and gateway configuration, restrict workload permissions, and review ingress exposure and certificates. Use RECIPE-05 for target-credential controls.

**Status:** External-target configuration is opt-in. Namespace and ingress choices are not automatic tenant isolation or mandatory HTTPS enforcement.

## Open Questions

- Which legacy portable fields still accept sensitive inline values, and which read/error paths expose them?
- Are target-cluster credentials constrained to the intended namespaces and resource kinds?
- Which workload admission and gateway TLS policies does each installation require?

## Action Items

| Owner       | Follow-up and completion criteria                                                                                                                                                             | Tracking                                                        |
|-------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-----------------------------------------------------------------|
| Operators   | Record approved recipe publishers, cloud roles, target namespaces and gateway exposure. Verify that workload admission rejects an image or manifest outside that policy.                      | [#13928](https://github.com/radius-project/radius/issues/13928) |
| Maintainers | Inventory sensitive fields in the portable APIs. For each field, record its write, storage, read and error paths, with tests for any claimed redaction.                                       | [#13928](https://github.com/radius-project/radius/issues/13928) |
| Maintainers | Apply UCP-01/UCP-02/UCP-03 to the RP paths listed above. Record allowed callers and verify that rejected callers cannot submit operations through direct RP access.                           | [#13928](https://github.com/radius-project/radius/issues/13928) |
| Maintainers | Review the original parser fuzz-testing and least-privilege actions. Record current parser test coverage and the required Kubernetes/cloud grants; add missing cases or remove excess grants. | [#13928](https://github.com/radius-project/radius/issues/13928) |

## Review Notes

Review covers the cited release source. No live cluster or exploit tests were run. Security review is pending.

The 2024 impersonation and arbitrary-API threats map to UCP-01/UCP-02/UCP-05. Sniffing maps to UCP-03. Recipe escalation and managed-identity misuse map to UCP-05/RECIPE-02. Malicious containers remain APP-03, and portable secret handling remains APP-05. APP-06 retains namespace/gateway risks and links target credentials to RECIPE-05. Shared capacity maps to UCP-06/RECIPE-07. The Shared threats table preserves the previous local labels without defining duplicate threats.

The shared recipe model covers OCI/Terraform execution. It replaces the old latest-version download and proposed-containerization account with the released behavior. The cryptography and secret-store sections distinguish current controls from portable API paths that still need review. The historical review does not approve this revision.

## References

- [Process composition][root], [UCP routes][ucp], [RP configuration][config], and [chart defaults][values].
- [Container renderers][containers], [gateway renderer][gateway], and [secret-store implementation][secretstore].
- [Terraform backend naming and compatibility][backend].
- [Terraform process execution][execute], [installer][install], and [RP Pod mounts][deployment].

[root]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/cmd/applications-rp/cmd/root.go
[ucp]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/deploy/Chart/templates/ucp/configmaps.yaml
[config]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/deploy/Chart/templates/rp/configmaps.yaml
[values]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/deploy/Chart/values.yaml
[containers]: https://github.com/radius-project/radius/tree/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/corerp/renderers/container
[gateway]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/corerp/renderers/gateway/render.go
[secretstore]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/corerp/frontend/controller/secretstores/kubernetes.go
[backend]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/recipes/terraform/config/backends/kubernetes.go
[containerrender]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/corerp/renderers/container/render.go
[execute]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/recipes/terraform/execute.go
[install]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/recipes/terraform/install.go
[deployment]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/deploy/Chart/templates/rp/deployment.yaml
