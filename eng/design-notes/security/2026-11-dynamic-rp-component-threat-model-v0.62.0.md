# Radius Dynamic RP Component Threat Model: v0.62.0

- **Current author**: @nicolejms.
- **Status**: Draft; security review pending.
- **Baseline**: Radius v0.62.0, commit `37a8cbd33e990886460f4fd1987d6a4fefd901c5`.
- **Related models**: [UCP](2026-11-ucp-component-threat-model-v0.62.0.md) and [recipe execution](2026-11-recipe-execution-threat-model-v0.62.0.md).

## Overview

Dynamic RP implements resource lifecycle operations for registered Radius types. Type schemas and recipe configuration control how user data is validated, protected, and turned into infrastructure actions. Their authors are therefore part of the security boundary.

The frontend encrypts schema-marked inputs; the worker reads them for execution and removes them from stored resource properties. Managed secret outputs follow a separate path. These controls cover specific fields, not every property or artifact. The scenarios below describe risks, not confirmed exploits.

## Terms and Definitions

| Term            | Definition                                                                                  |
|-----------------|---------------------------------------------------------------------------------------------|
| Dynamic type    | Registered resource type handled through generic provider routes.                           |
| Sensitive field | Field selected by the schema's `x-radius-sensitive` annotation.                             |
| Associated data | Authenticated context bound to ciphertext without itself being encrypted.                   |
| Managed secret  | `Radius.Security/secrets` resource created for a resource's declared recipe secret outputs. |
| Recipe pack     | Registered collection used to resolve infrastructure definitions for types.                 |

## System Description

UCP's [default downstream endpoint][ucp] points to Dynamic RP. The [service configuration][config] uses an HTTP listener, API-server state/queue by default, Kubernetes Secrets, and shared worker settings. Type/schema lookup and recipe resolution use UCP APIs.

| Endpoint | Released setting                                   | Intended access to verify at installation                     |
|----------|----------------------------------------------------|---------------------------------------------------------------|
| API      | `0.0.0.0:8082`, HTTP; Service `8082` to Pod `8082` | UCP and required Radius peers; deny untrusted direct callers. |
| Metrics  | Pod `9092`, HTTP `/metrics`                        | Approved collectors only.                                     |
| Profiler | Pod `6062`, HTTP profiler listener                 | Restricted operator diagnostics; deny untrusted workloads.    |

The chart also declares the container port `5443` and the BuildKit loopback port `1234`; the configuration above sets the API listener. Metrics and profiling are enabled in the v0.62.0 [configuration][config]. Default profiling exposure is tracked in [#13881](https://github.com/radius-project/radius/pull/13881), which is open and outside the baseline.

Assets include schemas, desired resource state, protected inputs awaiting execution, managed secret references, output resources, keys, graph data and execution authority. Actors include resource authors, type/recipe publishers, operators, backend dependencies, and cluster clients.

### Architecture

The [route setup][routes] applies defaults, validates plaintext, then encrypts marked fields before asynchronous PUT persistence. GET and LIST have [redaction controllers][get]. Schema lookup or handler failures return errors instead of exposing sensitive values.

The worker uses shared [recipe-resource processing][worker]. For resources with schema-sensitive inputs, it decrypts an execution copy and persists a redacted resource before recipe execution. Failure after that redaction is handled as terminal where retry would require removed inputs. An empty/redacted input is not a retained encrypted secret that callers can recover later.

[Dynamic output processing][processor] copies permitted computed properties and handles declared secret outputs. Types opt into managed secrets through a schema `secrets` block. For those types, all recipe secret outputs are materialized, including additional keys; the owner exposes a secret-name reference rather than the values. Without that block, secret outputs are dropped rather than persisted on the owner. Empty outputs or removal of the block cause cleanup of the prior managed secret and its reference. Materialization returns after the API accepts the PUT; a stored reference does not prove that the backing Kubernetes Secret is already ready.

### Implementation Details

**Is there any use of cryptography?**

Yes. The [encryptor][crypto] uses ChaCha20-Poly1305 with 32-byte keys and random nonces. The [field handler][sensitive] binds associated data to the resource ID and field path. Versioned keys come from `radius-encryption-key` through a [Kubernetes key provider][keyprovider]. Ciphertext authentication is not caller authorization.

The chart enables the [rotation CronJob][rotation] by default. Its [settings][values] are `encryption.rotation.schedule: "0 0 1 */3 *"`, `intervalDays: 90`, and `gracePeriodDays: 1`. The schedule runs at midnight on the first day of every third month in the CronJob's effective time zone. Each run creates a new key with an expiry 90 days later; expiry alone does not trigger a run.

When more than two versions exist, the job drops an older version once its expiry is at least one day in the past. It always retains the current and immediately previous versions. Pruning happens only when the job runs, so these settings do not imply an exact 91-day retention period. The job patches the key Secret; it does not re-encrypt resource records.

The [frontend][frontend] creates its field handler at startup. That handler keeps the encryption key it loaded then; it does not refresh the key for new requests after rotation. Decryption fetches the ciphertext's named version from the key provider. Once pruning removes the startup version, a still-running frontend can therefore accept new sensitive inputs that the worker cannot decrypt. This confirmed limitation is tracked in [#13910](https://github.com/radius-project/radius/issues/13910).

**Does the component store secrets?**

Yes. Sensitive PUT inputs are encrypted while awaiting the worker's consume/redact path. Plaintext is needed in memory for execution and can enter external deployment state. [Managed secret materialization][materializer] submits sensitive values to `Radius.Security/secrets`; the [secret loader][loader] later locates its backing Kubernetes Secret through recorded output resources.

Protect backing Secrets, keys, resource records, pending operations, external state and backups separately. Redacting the owner is not deleting data from all those locations.

**Does the component process untrusted data or does the component parse any custom formats?**

Yes. JSON properties, resource IDs, schemas and schema paths, defaults, recipe outputs, references and operation responses are processed. Schema/type publishers can change what counts as sensitive. Validation is not a guarantee that a recipe is safe to execute.

### Clients

UCP, deployment clients, controllers, recipe callbacks and internal workers participate. Other cluster workloads can be callers if direct networking allows access. Probes and observability use additional endpoints.

## Trust Boundaries

| Boundary                          | Security responsibility                                                                            |
|-----------------------------------|----------------------------------------------------------------------------------------------------|
| Caller to generic API             | Authenticate/authorize the entry path; shared UCP controls do not protect every direct connection. |
| Publisher to schema/defaults      | Trust publishers to constrain data and mark sensitive paths correctly.                             |
| Schema to encryption/redaction    | Protection applies only to recognized annotated paths.                                             |
| Worker to execution copy          | Plaintext leaves encrypted-at-rest handling and enters execution memory.                           |
| Output to managed secret          | Separate owner metadata from values and protect the backing Kubernetes Secret.                     |
| Live records to graph/API readers | Apply path-specific redaction and do not assume all metadata is public.                            |

The in-process frontend and worker are not separate tenant sandboxes. A cluster principal able to read both keys and records is outside the confidentiality benefit of field encryption.

## Assumptions

Operators protect type/recipe registration, worker configuration, key access and backing Secrets. Standard Kubernetes and cloud identities are external trust dependencies.

Schema annotations and output declarations can be wrong. Pending operations and backups can outlive a key version. Resource users and schema publishers are separate trust roles even where the current authorization checks cannot enforce that separation.

## Data Flows

### Diagram

```mermaid
flowchart LR
    U["UCP / resource caller"]
    Type["Type and recipe publisher"]
    subgraph Dynamic["Dynamic RP process"]
        Front["Defaults / validation / encryption"]
        Worker["Decrypt execution copy / redact record"]
        Out["Output processing"]
    end
    Store[("Resource records and queue")]
    Key[("Versioned key Secret")]
    Recipe["Shared recipe execution"]
    Managed["Managed Radius.Security/secrets"]
    Reader["API / graph readers"]
    Type -->|"F1: schema / recipe configuration via UCP"| Front
    U -->|"F2: resource JSON"| Front
    Key -->|"F3: key version"| Front
    Front -->|"F4: persist / enqueue"| Store
    Store -->|"F5: read pending resource"| Worker
    Key -->|"F6: decrypt by version"| Worker
    Worker -->|"F7: persist redacted properties"| Store
    Worker -->|"F8: plaintext inputs"| Recipe
    Recipe -->|"F9: computed / secret outputs"| Out
    Out -->|"F10: secret values via UCP"| Managed
    Out -->|"F11: public properties / reference"| Store
    Store -->|"F12: read path redaction"| Reader
```

F1 defines the protection rules for F2-F7. F8 is the handoff to executable infrastructure content. F9-F11 separate declared secret outputs from owner properties. F12 represents controller-mediated API/graph reads, not a direct reader connection to storage. F12 redacts only for records that are not `Succeeded`. For `Succeeded` records, GET and LIST skip schema lookup and return the stored properties, so protection depends on the worker removing sensitive inputs (F7) before success.

## Threats

**Severity scale:** H (High) means broad infrastructure authority, credential/secret disclosure, cross-application changes, or loss of required recovery data. M (Medium) means bounded service disruption, limited data exposure, or weakened detection. L (Low) means limited, recoverable local effects without sensitive-data or authority loss. Ratings consider the stated attacker access and released controls; optional mitigations are not assumed active. These are qualitative threat-model ratings for review, not CVSS scores or confirmed findings. Shared threats take the rating in their owner's linked definition.

<!-- Preserve links to the previous local threat headings. -->
<!-- markdownlint-disable MD033 -->
<a id="dyn-01-a-reachable-caller-performs-generic-resource-operations"></a>
<a id="dyn-07-hostile-inputs-or-retries-consume-shared-capacity"></a>
<!-- markdownlint-enable MD033 -->

### Shared threats

This model defines Dynamic RP-owned threats, including those shared with other components. The table links to shared threats owned by other components.

The linked entries own the shared threats' impact, mitigation and status. Use the [UCP control matrix](2026-11-ucp-component-threat-model-v0.62.0.md#shared-default-control-matrix) for shared release defaults.

| Canonical threat                                                                                                                                                   | Dynamic RP context                                                                                                                                                                                                         | Previous local label            |
|--------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|---------------------------------|
| [UCP-01: Direct API access](2026-11-ucp-component-threat-model-v0.62.0.md#ucp-01-a-reachable-client-bypasses-the-intended-api-entry-path)                          | A reachable workload can submit generic operations at F2 without the intended Kubernetes entry checks.                                                                                                                     | DYN-01                          |
| [UCP-06: Shared request capacity](2026-11-ucp-component-threat-model-v0.62.0.md#ucp-06-expensive-requests-or-auxiliary-endpoints-exhaust-or-disclose-state)        | Expensive schemas/properties or repeated F2 operations amplify lookups and worker work. Worker settings, memory limits and the 24-hour operation timeout are not per-user quotas or limits on all parsing/execution costs. | DYN-07                          |
| [RECIPE-03: Execution credential/file access](2026-11-recipe-execution-threat-model-v0.62.0.md#recipe-03-executable-content-reaches-process-credentials-and-files) | Plaintext at F8 enters the recipe process boundary. DYN-03 retains the distinct encryption-key and pending-ciphertext risk.                                                                                                | DYN-03, executable-content part |
| [CLI-04: Graph/output disclosure](2026-11-cli-component-threat-model-v0.62.0.md#cli-04-graphs-parameters-or-diagnostics-disclose-secrets)                          | Live/modelled graph consumers must not assume every property is secret-free. DYN-06 retains the API read-redaction contract.                                                                                               | DYN-06, graph-consumer part     |

### DYN-02: A schema change weakens validation or sensitive-field protection

**Severity:** H (High). A schema publisher can remove secret protection or change the contract governing privileged infrastructure inputs.

**Starting access:** Publisher.

**Description:** A schema publisher removes an annotation, supplies unsafe defaults or changes the shape governing F1-F4/F12.

**Impact:** A secret can be treated as ordinary data, or infrastructure can receive inputs outside the intended contract.

**Mitigation:** Treat schema/default/recipe-pack changes as privileged code changes. Test sensitive nested maps/arrays and schema version changes. Require review by the schema owners before registration and on every update. The review covers the schema, its sensitive-field annotations and the consuming recipes together. Reviewers give extra attention to intentionally permissive fields, such as schema-valued `additionalProperties` and `platformOptions.additionalProperties` with `type: any`.

**Status:** Validation and annotation-based protection are implemented. They depend on correct, trusted schemas and are not an independent authorization policy. Permissive fields support required use cases, for example Azure Container Instances platform options, and are not a defect. Automated validation cannot show that arbitrary values are safe for the consuming recipe, and it cannot find every secret inside them. Owner review is the control. This review is a process control; no release enforces it.

### DYN-03: Key or execution-memory access exposes protected inputs

**Severity:** H (High). Matching key/ciphertext access or control of a decrypting worker can disclose deployment credentials.

**Starting access:** Reader.

**Description:** A principal reads encryption keys plus pending records or controls the worker process while it decrypts protected inputs. Access by executable recipes to plaintext at F8 is covered by RECIPE-03 in the Shared threats table.

**Impact:** Disclosure of deployment secrets or credentials.

**Mitigation:** Restrict key/record/Pod access, minimize plaintext lifetime, and constrain execution identities and diagnostics.

**Status:** Authenticated field encryption and redaction are implemented on their named paths. A principal that obtains the matching keys and ciphertext is outside that protection; recipe process isolation is assessed under RECIPE-03. The chart scopes the key Secret with `radius-encryption-key-role`, but the `applications-rp` and `dynamic-rp` ClusterRoles already grant `get` and `list` on every Secret cluster-wide and read access to `resources.ucp.dev`. By default, those two identities, and any recipe code running under them, can therefore read the key Secret and the stored ciphertext. The role scoping does not narrow that access.

### DYN-04: Key loss or pruning makes pending work or backups unusable

**Severity:** H (High). Loss of a required key version can make pending data or restored ciphertext permanently unreadable.

**Starting access:** Operator.

**Description:** A required key version disappears before ciphertext at F5 or in a restored archive is consumed. A still-running frontend can also encrypt new requests with its cached startup key after pruning removes that version.

**Impact:** Decryption fails and resource operations or recovery can fail.

**Mitigation:** Preserve required key versions with matching recovery data; monitor frontend key versions, pending work and rotation; validate recovery before removing keys. Coordinate frontend refresh with key retention. Restarting a frontend does not recover old ciphertext without its matching key.

**Status:** The job does not check live writers, pending operations or backups before pruning. A local reproduction using the production handler, Kubernetes key provider, a fake Secret client and the chart's actual pruning filter confirmed that both old pending ciphertext and new requests from a stale frontend fail after their key is removed. Recreating the handler restores new encryption with the current key. Restoring the matching historical key store recovered the test ciphertext, so backup failure is conditional on missing required keys, not inevitable for every backup. The defect is tracked in [#13910](https://github.com/radius-project/radius/issues/13910); the safe retention and recovery policy remains unresolved. No live-cluster reproduction was run.

### DYN-05: Output handling stores or discloses an unexpected secret

**Severity:** H (High). A misclassified output or overexposed backing Secret can disclose credentials beyond the intended application.

**Starting access:** Publisher.

**Description:** A recipe/schema incorrectly labels sensitive output as an ordinary computed property, or a backing Secret is readable outside the intended application. [RECIPE-08](2026-11-recipe-execution-threat-model-v0.62.0.md#recipe-08-outputs-and-diagnostics-disclose-secrets-or-obscure-actions) covers recipe output/error production; this entry covers Dynamic RP's schema-driven storage and materialization of that output.

**Impact:** Secret disclosure through resource APIs, graphs, Kubernetes reads or external state.

**Mitigation:** Use the schema secret contract, review computed outputs, and protect managed/backing Secrets and their readers.

**Status:** Declared secret output materialization and owner references are implemented. They do not automatically classify every arbitrary computed value as sensitive.

### DYN-06: Graph or list data bypasses assumed redaction

**Severity:** M (Medium). Authorized API readers can propagate sensitive metadata or author-supplied values outside the named redaction contract; a credential-redaction bypass is not established.

**Starting access:** Reader.

**Description:** A consumer assumes every API version, resource type and read path has the same secret-removal behavior. Graph-file and diagnostic disclosure is covered by CLI-04 in the Shared threats table.

**Impact:** Sensitive metadata or author-supplied values can be copied into a display, file or archive.

**Mitigation:** Keep schema-based API redaction, restrict API readers, and test each API version/type's read surfaces. Use CLI-04 for graph-consumer sanitization and artifact access.

**Status:** GET/LIST apply schema-based redaction only to records whose provisioning state is not `Succeeded`. For `Succeeded` records, both controllers skip schema lookup and return the stored properties, and rely on the worker to remove sensitive inputs before success (`TestGetResourceWithRedaction_SucceededSkipsRedaction` expects a stored fixture value to come back unchanged). Worker-side protection and read-time redaction are separate controls. This does not establish equivalent protection for every API version or type. The scoped [graph helper][graph] is described under CLI-04 rather than counted as a second graph threat here.

## Open Questions

- What key-retention policy covers pending ciphertext and the supported archive recovery period?
- Which schema changes are allowed while operations are pending?
- Which graph/API/error paths need additional sensitive-value tests?

## Action Items

| Owner       | Follow-up and completion criteria                                                                                                                                                                                                        | Tracking                                                        |
|-------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-----------------------------------------------------------------|
| Operators   | Record who can change schemas/recipes, read encryption keys and read backing Secrets. Verify that each grant matches its intended role.                                                                                                  | [#13925](https://github.com/radius-project/radius/issues/13925) |
| Maintainers | Refresh frontend encryption keys across rotation and coordinate pruning with live writers, pending operations and supported recovery data. Test new requests without restarting the frontend and recovery with matching historical keys. | [#13910](https://github.com/radius-project/radius/issues/13910) |
| Maintainers | Test malformed schemas, nested sensitive fields, execution failures and extra recipe secret outputs. Complete when expected API/graph output omits secrets and required backing values remain usable.                                    | [#13925](https://github.com/radius-project/radius/issues/13925) |

## Review Notes

Security review is pending. No runtime exploit or cluster access-control tests were run.

The cited source defines the filter order, read redaction, worker input handling, key rotation and managed secret outputs. Remaining questions concern schema changes, recovery lifetimes and read paths outside those controls. External recipes and arbitrary metadata require their own review.

## References

- [Generic routes and filter order][routes], [encryption filter][filter], [GET redaction][get], and [LIST redaction][list].
- [Consume/redact worker][worker], [output processor][processor], [materializer][materializer], and [secret loader][loader].
- [Encryptor][crypto], [field handler][sensitive], [key rotation][rotation], and [graph sanitization][graph].
- [UCP routing][ucp] and [Dynamic RP configuration][config].

[routes]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/dynamicrp/frontend/routes.go
[frontend]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/dynamicrp/frontend/service.go
[filter]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/dynamicrp/frontend/encryptionfilter.go
[get]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/dynamicrp/frontend/getresource.go
[list]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/dynamicrp/frontend/listresources.go
[worker]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/portableresources/backend/controller/createorupdateresource.go
[processor]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/dynamicrp/backend/processor/dynamicresource.go
[materializer]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/dynamicrp/backend/secret/materializer.go
[loader]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/recipes/configloader/security_secrets.go
[crypto]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/crypto/encryption/encryption.go
[sensitive]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/crypto/encryption/sensitive.go
[keyprovider]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/crypto/encryption/keyprovider.go
[rotation]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/deploy/Chart/templates/encryption-rotation-cronjob.yaml
[values]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/deploy/Chart/values.yaml
[graph]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/graph/sanitization/properties.go
[ucp]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/deploy/Chart/templates/ucp/configmaps.yaml
[config]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/deploy/Chart/templates/dynamic-rp/configmaps.yaml
