# Radius Recipe Execution Threat Model: v0.62.0

- **Current author**: @nicolejms.
- **Status**: Draft; security review pending.
- **Baseline**: Radius v0.62.0, commit `37a8cbd33e990886460f4fd1987d6a4fefd901c5`.
- **Related models**: [Applications RP](2026-11-applications-rp-component-threat-model-v0.62.0.md), [Dynamic RP](2026-11-dynamic-rp-component-threat-model-v0.62.0.md), and [UCP](2026-11-ucp-component-threat-model-v0.62.0.md).

## Overview

Recipe execution turns registered infrastructure artifacts and resource parameters into actions under Radius-held identities. A recipe, Terraform provider or build script is executable infrastructure content, not harmless application metadata.

Applications RP and Dynamic RP share this execution path. Dynamic RP also supports opt-in image builds. DE is an external deployment dependency; its internals are outside this model. The scenarios below describe risks, not confirmed exploits.

## Terms and Definitions

| Term               | Definition                                                                |
|--------------------|---------------------------------------------------------------------------|
| OCI                | Registry format used for Bicep artifacts and container images.            |
| Recipe pack        | Registered collection that supplies recipe definitions to an environment. |
| Terraform provider | Executable plugin used by Terraform to operate external APIs.             |
| BuildKit           | Image builder; an optional rootless sidecar in the Dynamic RP Pod.        |
| Target kubeconfig  | Operator-supplied connection file selecting the workload cluster.         |

## System Description

The [engine and drivers][engine] resolve a registered recipe, load environment configuration, and execute Bicep or Terraform. Bicep deployments cross the UCP/DE request boundary. Terraform runs through `terraform-exec`, downloads modules/providers, and writes state through its configured backend.

Assets include cloud/registry credentials, kubeconfigs, module and provider code, inputs/outputs, Terraform state, local files, pushed images, and the authority to create/delete infrastructure. Recipe/type publishers and resource parameter authors are distinct roles.

### Architecture

The [Terraform executor][execute] prepares the process environment and backend settings before fetching modules, then performs init/apply or destroy. It starts with the current process environment and applies configured overrides/secrets. It is not a separate per-tenant container.

The [installer][install] uses a shared Terraform binary and per-execution working directories. Chart startup pre-download is enabled by default and pins Terraform `1.16.5`; a custom download URL can override that source. This replaces the old model's unqualified latest-version download statement, not the need to trust downloaded tools. The default `terraform-init` container downloads the binary with `wget` and unzips it with no checksum or signature check, and the runtime reuses that binary after `terraform version` runs. Only the `hc-install` fallback verifies HashiCorp's signature. Treat the default init path as unverified: it relies on TLS and on the download source.

The [cluster resolver][cluster] uses `RADIUS_TARGET_KUBECONFIG` when supplied, otherwise the local/control-plane strategy. An invalid injected kubeconfig returns an error instead of falling back to another cluster. Terraform's default Kubernetes state backend remains in the control plane.

### Implementation Details

**Is there any use of cryptography?**

Yes. Registry/cloud/Kubernetes clients use their configured transport and credential mechanisms. Kubernetes backend names use SHA-256 with [legacy SHA-1 lookup][backend]. Hashing a state key does not encrypt state. TLS protects transport only where configured and verified; it does not authenticate a recipe publisher or sandbox a module.

**Does the component store secrets?**

Yes. Execution can use cloud credentials, registry credentials, secret references, target kubeconfigs, generated configuration, and state containing sensitive attributes. Backends can include Kubernetes or configured cloud storage. Terraform's `sensitive` marking must not be interpreted as encryption of state.

The [security secret loader][loader] locates backing Kubernetes Secrets from Radius output-resource metadata. [Dynamic RP](2026-11-dynamic-rp-component-threat-model-v0.62.0.md) owns field encryption and managed output-secret rules; they do not erase plaintext from every external state store or process.

**Does the component process untrusted data or does the component parse any custom formats?**

Yes. Recipe references, module source addresses, parameters, downloaded code, provider results, templates, image-build inputs and custom Radius IDs are processed. Approved artifacts can still request broad infrastructure changes.

### Clients

RPs invoke the shared engine. Artifact registries, Terraform sources/providers, cloud APIs, workload clusters and state stores are dependencies. DE is only the external template deployment/callback dependency at the UCP boundary.

## Trust Boundaries

| Boundary                                | Released behavior                                                | Limit                                                             |
|-----------------------------------------|------------------------------------------------------------------|-------------------------------------------------------------------|
| Publisher to registered recipe          | Environment/pack configuration selects executable content.       | Registration is a privileged operation.                           |
| Artifact source to executor             | Modules, Bicep and provider binaries enter a privileged process. | Download transport is not content approval.                       |
| Resource author to execution parameters | Values influence infrastructure actions.                         | Schema validity is not proof of least privilege.                  |
| Executor to cloud/workload API          | Shared service credentials or target kubeconfig are used.        | Author permissions are not automatically delegated.               |
| Executor to state store                 | Resource state and possibly secrets are persisted.               | State needs independent access, integrity and retention controls. |

### Opt-in image build boundary

`dynamicrp.buildkit.enabled=false` by default. When enabled, the [chart][deployment] starts rootless BuildKit listening on `tcp://127.0.0.1:1234` (Pod loopback, no TLS) and shares build tools/state as configured. There is no host Docker socket. Local build contexts can be mounted read-only from an operator-approved PVC.

Two decisions are separate. The chart switch `dynamicrp.buildkit.enabled` only decides whether the bundled BuildKit daemon and build tools exist in the Pod. It does not decide whether the script runs. The Bicep driver runs the script when the resource type is `Radius.Compute/containerImages` and the compiled recipe declares an `imageBuild` output (`hasImageBuildProperty`, covered by `Test_HasImageBuildProperty`). With the switch off, an `imageBuild` recipe can still start the script, but no daemon is listening on `127.0.0.1:1234`, so the build is expected to fail. A Terraform image recipe does not use the Bicep hook; it can use the builder directly when the switch is on.

The [Bicep image hook][imagehook] applies only to `Radius.Compute/containerImages`. It reads a static script from the compiled recipe, constructs command arguments, and runs that script in the Dynamic RP container. Registry and credential Secret settings come from recipe registration, not developer resource overrides. The script can still be malicious if the trusted recipe is malicious.

The sidecar uses Unconfined seccomp/AppArmor profiles, `allowPrivilegeEscalation: true`, and `--oci-worker-no-process-sandbox`. It therefore needs admission settings that permit those choices. Rootless execution and loopback access are useful limits, not per-build tenant isolation.

The [chart][deployment] sets these for the `buildkitd` container (image `moby/buildkit:v0.34.0-rootless`):

| Setting                           | Released value                                              | Reason given in the chart comments                                                                                                |
|-----------------------------------|-------------------------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------|
| `seccompProfile`                  | `Unconfined`                                                | Rootless BuildKit sets up its rootlesskit user-namespace shim (`newuidmap`, `unshare`).                                           |
| `appArmorProfile`                 | `Unconfined` (annotation on Kubernetes before 1.30)         | Same reason.                                                                                                                      |
| `allowPrivilegeEscalation`        | `true`                                                      | `newuidmap` needs file capabilities. The kernel ignores them when `no_new_privs` is set.                                          |
| `runAsUser` / `runAsGroup`        | `1000` / `1000`                                             | The daemon is not root. The `privileged` flag is not set.                                                                         |
| `--oci-worker-no-process-sandbox` | Set                                                         | Build steps run without BuildKit's per-step process sandbox, so they are not separated from the daemon user inside the container. |
| Other containers in the Pod       | `allowPrivilegeEscalation: false`; Dynamic RP runs non-root | The weaker settings apply to the sidecar only. Containers in one Pod still share the network namespace and mounted volumes.       |

The chart comments state that the Pod passes Pod Security Admission (PSA) `privileged` mode but not `baseline`. They also state that the non-rootless image with `hostUsers: false` passes `baseline` but cannot build images, and that this is an upstream BuildKit gap. The namespace therefore must allow the `privileged` PSA level when BuildKit is on. PSA applies per namespace, so turning this sidecar on means `radius-system` cannot enforce `baseline` for any Pod, not only `dynamic-rp`. The sidecar only starts when an operator sets `dynamicrp.buildkit.enabled=true`.

The product management and engineering team leaders accepted this risk. The reviewed source and chart do not record that decision, so this statement comes from the maintainers of this model. The acceptance was recorded in this model on 2026-12-01; the leaders' own decision date is not in the reviewed sources. Reopen the decision when rootless BuildKit passes the PSA `baseline` level, when the chart changes these security settings, or at the yearly model review.

| Process                          | Files and credentials available through the reviewed code/chart                                                                                                                                                                                                                                                                                                               |
|----------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Terraform and its providers      | Inherit the RP environment plus recipe overrides/secrets. They run with the RP container's file permissions and use the selected cloud, Kubernetes and state-backend credentials.                                                                                                                                                                                             |
| Image-build script in Dynamic RP | Inherits the Dynamic RP environment except that `DOCKER_CONFIG` and `RADIUS_EXEC_OUTPUT` are replaced. It shares the container's file access, including `/var/secrets/encryption`, an injected target kubeconfig, and the optional read-only `/var/radius/build-contexts` mount. The driver writes selected registry credentials to a temporary Docker config for the script. |
| BuildKit daemon                  | The chart mounts read-only `/etc/radius/buildkit` and writable `/home/user/.local/share/buildkit`. It does not mount the encryption Secret or local-context PVC into this container. The script sends build context and any requested session data through `buildctl`.                                                                                                        |

These are separate processes with different mounts. They still share Pod networking. The chart does not set `automountServiceAccountToken: false` on the Pod or the ServiceAccount, so Kubernetes mounts the `dynamic-rp` service-account token into `buildkitd` as well. That identity has cluster-wide `create` on Pods and `get` on Secrets (see UCP-05). When Azure Workload Identity is on (`global.azureWorkloadIdentity.enabled`), the webhook also injects its token into every container, including `buildkitd`. This review did not test which session credentials a hostile build step could obtain.

## Assumptions

Operators approve recipe/pack publishers, tool sources, cloud IAM, state backends, target credentials and registry destinations. Cluster/cloud/registry services are dependencies, not systems evaluated internally here.

Resource authors are not automatically trusted recipe publishers. Terraform providers and rootless image builds do not provide isolation between mutually untrusted tenants. Operators must approve artifact sources and manage external target credentials, including refresh and revocation.

## Data Flows

### Diagram

```mermaid
flowchart LR
    RP["Applications RP / Dynamic RP"]
    Config["Environment / recipe pack / secrets"]
    Registry["Artifact / module / provider source"]
    subgraph Exec["Provider process execution"]
        Engine["Recipe engine"]
        TF["Terraform process / providers"]
        Hook["Opt-in image script"]
    end
    U["UCP / DE dependency"]
    API["Cloud / workload APIs"]
    State[("Kubernetes / cloud state")]
    BK["Opt-in BuildKit sidecar"]
    Images["Destination registry"]
    RP -->|"F1: resource inputs"| Engine
    Config -->|"F2: definitions / credentials"| Engine
    Registry -->|"F3: executable artifacts"| Engine
    Engine -->|"F4: Bicep deployment"| U
    Engine -->|"F5: Terraform inputs / environment"| TF
    TF -->|"F6: privileged API operations"| API
    TF -->|"F7: state read/write"| State
    Engine -->|"F8: Bicep only: containerImages type + imageBuild output"| Hook
    Hook -->|"F9: Pod-loopback build requests, only if buildkit.enabled"| BK
    TF -.->|"F9b: Terraform image recipe, only if buildkit.enabled"| BK
    Hook -->|"F10: registry credentials / push orchestration"| Images
```

F1-F3 select executable content and authority. F4 uses the external template-deployment path. F5-F7 run Terraform and persist results. F8-F10 exist only for the Bicep image hook (F8 is gated by resource type and `imageBuild` output, not by the chart switch; F9 needs `dynamicrp.buildkit.enabled`); F9b is the Terraform image recipe path, which skips the hook and also needs the switch; the script coordinates BuildKit and image pushes, and is not constrained by a trust guarantee merely because it uses arguments.

## Threats

**Severity scale:** H (High) means broad infrastructure authority, credential/secret disclosure, cross-application changes, or loss of required recovery data. M (Medium) means bounded service disruption, limited data exposure, or weakened detection. L (Low) means limited, recoverable local effects without sensitive-data or authority loss. Ratings consider the stated attacker access and released controls; optional mitigations are not assumed active. These are qualitative threat-model ratings for review, not CVSS scores or confirmed findings. Shared threats take the rating in their owner's linked definition.

### Shared threats

This model defines recipe execution-owned threats, including those shared with other components. The table links to shared threats owned by other components.

Use the [UCP control matrix](2026-11-ucp-component-threat-model-v0.62.0.md#shared-default-control-matrix) for shared release defaults. The entries below keep execution-specific causes and controls separate from the shared API risks.

| Canonical threat                                                                                                                                                                                                                                                                                    | Recipe context                                                                                                                                                                           |
|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| [UCP-05: Shared infrastructure authority](2026-11-ucp-component-threat-model-v0.62.0.md#ucp-05-broad-api-access-becomes-broad-cloud-access)                                                                                                                                                         | Resource API access can invoke shared execution identities. RECIPE-02 covers scope restrictions in the recipe's parameter contract.                                                      |
| [UCP-07: Shared-identity attribution](2026-11-ucp-component-threat-model-v0.62.0.md#ucp-07-shared-service-identities-weaken-attribution)                                                                                                                                                            | Link operation and source revision to cloud/backend audit records for F4-F10. Attribution across all drivers/backends was not fully reviewed. This was previously included in RECIPE-08. |
| [DYN-05: Dynamic secret-output materialization](2026-11-dynamic-rp-component-threat-model-v0.62.0.md#dyn-05-output-handling-stores-or-discloses-an-unexpected-secret)                                                                                                                               | Dynamic RP stores declared recipe secret outputs. RECIPE-08 covers credentials emitted by the recipe itself in outputs/errors and logs.                                                  |
| [CLI-05: Archive confidentiality](2026-11-cli-component-threat-model-v0.62.0.md#cli-05-archive-readers-obtain-sensitive-infrastructure-state) and [CLI-06: Archive integrity/freshness](2026-11-cli-component-threat-model-v0.62.0.md#cli-06-an-accepted-archive-contains-malicious-or-stale-state) | Apply once live state is exported to a CLI archive. RECIPE-04 owns the live Terraform backend, not a second archive assessment.                                                          |

### RECIPE-01: A publisher or mutable artifact changes infrastructure behavior

**Severity:** H (High). A changed executable artifact can use the execution identity to alter infrastructure or disclose secrets.

**Starting access:** Publisher.

**Description:** A party able to change a selected recipe, module or provider source supplies different executable content at F2/F3.

**Impact:** Arbitrary actions within execution identity permissions, disclosure of accessible secrets, or outage/cost.

**Mitigation:** Restrict registration, approve publishers/revisions, pin artifacts where supported, and constrain IAM/network access.

**Status:** The engine resolves registered artifacts. Bicep OCI recipe paths accept digest references (`repo@sha256:...`, or tag plus digest; covered by the [Bicep driver tests][bicep-test]), so operators can pin a Bicep recipe to immutable content. Pinning is an operator choice: Radius does not require a digest, and the reviewed source does not verify publisher signatures. Publisher approval remains an operator policy.

### RECIPE-02: Valid parameters misuse shared infrastructure authority

**Severity:** H (High). A resource author can use accepted parameters to cause cross-application changes within shared execution permissions.

**Starting access:** Resource author.

**Description:** A resource author selects values that cause the approved recipe to act outside the intended resource group, namespace or cloud scope.

**Impact:** Privilege misuse or cross-application resource changes within the executor's actual permissions.

**Mitigation:** Constrain recipe interfaces and deployment identities; validate scopes and keep operator-only parameters out of developer overrides.

**Status:** Image registry and credential-Secret settings come from recipe registration. Other recipe parameters depend on each recipe's schema and implementation; their scope constraints were not all reviewed.

### RECIPE-03: Executable content reaches process credentials and files

**Severity:** H (High). Executable content shares RP container access to cloud, Kubernetes and registry credentials.

**Starting access:** Publisher.

**Description:** A malicious Terraform module/provider or image-build script reads the environment and files of the RP container where it runs.

**Impact:** Cloud, Kubernetes or registry credential disclosure and lateral actions. Recipe code runs as UID 65532, the same user that writes `/terraform/.terraform-global/terraform` in the shared `emptyDir`. A malicious provider or `local-exec` can replace that binary, and every later recipe in the same Pod then runs the replacement. This gives cross-recipe persistence until the Pod restarts.

**Mitigation:** Limit trusted publishers, identities and environment variables; apply egress policy. Proposed control (not released): run Terraform in a dedicated non-root executor sidecar with narrowly scoped cloud and Kubernetes credentials, only the required mounts, and a permission-restricted Unix-domain socket for execution requests. The aim is that recipes, providers and `local-exec` provisioners do not inherit RP credentials or RP-only files. A sidecar and socket alone are not a sandbox. Shared Pod networking, service-account token mounts and isolation between executions also need design.

**Status:** Terraform runs as a subprocess in the RP container. The non-root `terraform-init` container only downloads the binary and does not isolate execution. The executor and image hook confirm the inherited environment and shared container file access listed above. Temporary working directories do not change those permissions. Bundled NetworkPolicies leave egress open. Actual credential use was not tested. The isolation design is tracked in [#13922](https://github.com/radius-project/radius/issues/13922).

### RECIPE-04: State leaks, is replaced, or is lost

**Severity:** H (High). Backend access or loss can disclose secrets, alter lifecycle actions or remove state needed for recovery.

**Starting access:** Reader.

**Description:** A state-store reader/writer accesses F7 or an operator loses the backend data required for safe lifecycle operations.

**Impact:** Secret disclosure, unintended destroy/update behavior, orphaned infrastructure, or failed recovery.

**Mitigation:** Scope state credentials, enable appropriate storage encryption/access controls, protect integrity and backups, and test restore.

**Status:** Backend selection and native state mechanisms exist. Backend-name hashing and Terraform-sensitive metadata do not encrypt all state. The linked CLI threats own archive confidentiality and integrity controls. Recovery completeness is tracked in the [operator runbook follow-up](https://github.com/radius-project/radius/issues/13905); the archive does not promise whole-cluster or cloud-backend backup.

### RECIPE-05: Target credentials redirect execution

**Severity:** H (High). A target/backend configuration writer can redirect infrastructure operations or disclose credentials to an unintended endpoint.

**Starting access:** Kubernetes writer.

**Description:** A principal able to change the injected target kubeconfig or backend configuration redirects execution at F6/F7. The same target kubeconfig can redirect supported Applications RP rendering paths to an unintended workload cluster.

**Impact:** Deployment to an unintended cluster or exposure of state/credentials to an unintended endpoint.

**Mitigation:** Protect target configuration, certificate trust, kubeconfig Secret access and backend IAM; audit target changes.

**Status:** External-target selection is opt-in and fail-closed on invalid injected configuration. It does not authorize the selected cluster for a given resource author.

### RECIPE-06: Image builds cross a stronger trust boundary than expected

**Severity:** H (High). Opted-in builds run hostile steps without a process sandbox, under `Unconfined` seccomp, in a container that holds the mounted `dynamic-rp` service-account token. A step that reaches that token acts with the RP's cluster-wide Pod and Secret authority. This is a risk rating from released settings, not a demonstrated exploit.

**Starting access:** Publisher.

**Description:** A build source supplies hostile steps to the shared BuildKit daemon at F9. Unlike the script in RECIPE-03, those steps run inside the builder's execution environment.

**Impact:** Hostile steps could interfere with other builds or builder state, consume daemon memory/disk, or expose build/session data supplied to the daemon.

**Mitigation:** Keep BuildKit disabled unless needed; approve sources/recipes; separate trust groups; restrict registry identity and local context PVC contents.

**Status:** The chart runs a rootless daemon with the mounts listed above and a loopback listener. The RP, not the daemon, mounts local build contexts read-only. Registry settings come from recipe registration. Unconfined profiles, privilege escalation and disabled process sandbox remain limitations. BuildKit's rootless documentation says `--oci-worker-no-process-sandbox` lets a build step kill any process in the daemon container, and, with a permissive seccomp profile, use ptrace on it. With `Unconfined` seccomp, a build step can therefore plausibly reach the daemon's mounted `dynamic-rp` token. This path was not exercised in a running cluster.

### RECIPE-07: Concurrent execution exhausts shared capacity

**Severity:** M (Medium). Expensive permitted executions consume shared workers, memory, disk and budget, delaying other operations.

**Starting access:** Resource author.

**Description:** Repeated or expensive recipes, provider downloads or image builds consume RP memory, disk, queue slots or infrastructure budget.

**Impact:** Other resource operations are delayed or fail; costs increase.

**Mitigation:** Bound concurrent executions, provider downloads and image-build resource use, and restrict executable-content publishers/submitters. Repeated API submissions and queue admission use [UCP-06](2026-11-ucp-component-threat-model-v0.62.0.md#ucp-06-expensive-requests-or-auxiliary-endpoints-exhaust-or-disclose-state).

**Status:** BuildKit `maxParallelism` defaults to one worker step. The chart separately sets `dynamicrp.buildkit.resources.limits.memory` to `4Gi`. These are shared worker/daemon limits, not per-user quotas or isolation between builds.

### RECIPE-08: Outputs and diagnostics disclose secrets or obscure actions

**Severity:** H (High). Recipe output, errors or logs can expose emitted credentials to API or diagnostic readers.

**Starting access:** Publisher.

**Description:** A recipe emits a credential as an ordinary output/error or writes it to a log. The shared-identity attribution part previously included here is tracked only as UCP-07 in the Shared threats table.

**Impact:** A resource/API reader or diagnostic/log consumer obtains the emitted credential.

**Mitigation:** Use declared secret outputs/references and review recipe outputs/errors and diagnostic sinks. DYN-05 owns Dynamic RP's output-materialization rules.

**Status:** Opted-in dynamic types use managed secret outputs. The image hook caps log lines and stderr tails at 4096 bytes; truncation does not redact secret text. Other log paths were not fully reviewed. Use UCP-07 for end-user attribution status.

## Open Questions

- Should Radius offer an option to require digest-pinned recipe references or verify publisher signatures?
- What execution isolation is required for mutually untrusted publishers or build sources?
- Which state backends and retention/locking policies are supported by each production environment?

## Action Items

| Owner       | Follow-up and completion criteria                                                                                                                                                                   | Tracking                                                        |
|-------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-----------------------------------------------------------------|
| Operators   | Record approved artifact publishers/revisions and who can register recipes. Verify that resource authors cannot change operator-owned registry settings.                                            | [#13930](https://github.com/radius-project/radius/issues/13930) |
| Operators   | Inventory RP/script/builder mounts, injected tokens and cloud/state/registry permissions. Keep BuildKit off unless those permissions and its admission requirements are accepted.                   | [#13930](https://github.com/radius-project/radius/issues/13930) |
| Maintainers | Define execution limits and isolation requirements for each trust group. Add over-limit execution and secret-output/log tests, and record which actor an operation's audit trail identifies.        | [#13930](https://github.com/radius-project/radius/issues/13930) |
| Maintainers | Design Terraform execution isolation (non-root executor sidecar, scoped credentials, restricted socket, token mounts, egress). Complete when a reviewed design covers each open point in the issue. | [#13922](https://github.com/radius-project/radius/issues/13922) |

## Review Notes

Recipe risks previously embedded in Applications RP are collected here. Security review is pending. No recipe, Terraform provider, build step or cloud operation was run during this review.

The cited source defines process execution, inherited environment, target selection, image-hook restrictions and sidecar mounts. Publisher-signature verification, build-session exposure and live access policies remain review gaps, not confirmed flaws.

## References

- [Recipe engine/drivers][engine], [Terraform executor][execute], [installer][install], and [Kubernetes state naming][backend].
- [Target cluster resolver][cluster], [secret loader][loader], [container image hook][imagehook], [Dynamic RP deployment][deployment], and [chart defaults][values].

[engine]: https://github.com/radius-project/radius/tree/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/recipes
[execute]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/recipes/terraform/execute.go
[install]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/recipes/terraform/install.go
[backend]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/recipes/terraform/config/backends/kubernetes.go
[cluster]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/recipes/kubernetes/clusteraccess/resolver.go
[loader]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/recipes/configloader/security_secrets.go
[imagehook]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/recipes/driver/bicep/containerimages.go
[deployment]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/deploy/Chart/templates/dynamic-rp/deployment.yaml
[bicep-test]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/pkg/recipes/driver/bicep/bicep_test.go#L1497-L1502
[values]: https://github.com/radius-project/radius/blob/37a8cbd33e990886460f4fd1987d6a4fefd901c5/deploy/Chart/values.yaml
