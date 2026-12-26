# Credentials in Radius

Radius needs credentials in two very different directions:

1. **Outbound** — Radius itself must call cloud APIs (Azure ARM, AWS CloudControl/CloudFormation, Terraform providers) on behalf of the user when it deploys applications and infrastructure.
2. **Inbound** — A human or tool (the `rad` CLI, the Kubernetes controller, an IT operator's `kubectl`) must connect to a running Radius control plane to read and write resources.

This document walks through both directions for every cluster topology Radius supports. It is grounded in the code under [pkg/ucp/credentials/](../../pkg/ucp/credentials), [pkg/ucp/frontend/controller/credentials/](../../pkg/ucp/frontend/controller/credentials), [pkg/azure/credential/](../../pkg/azure/credential), [pkg/ucp/aws/](../../pkg/ucp/aws), [pkg/components/secret/](../../pkg/components/secret), [pkg/recipes/terraform/config/providers/](../../pkg/recipes/terraform/config/providers), [pkg/cli/credential/](../../pkg/cli/credential), [pkg/cli/workspaces/](../../pkg/cli/workspaces), and the Helm chart at [deploy/Chart/](../../deploy/Chart).

## Summary

Outbound cloud credentials (Azure ServicePrincipal / WorkloadIdentity, AWS AccessKey / IRSA) are stored as Kubernetes `Secret` objects in the `radius-system` namespace, written by UCP. For ServicePrincipal and AccessKey the Secret holds the actual sensitive material (`clientSecret` / `secretAccessKey`). For WorkloadIdentity and IRSA the Secret holds only non-sensitive selectors (clientID/tenantID or roleARN); the real token comes from a projected Service Account token at runtime.

Each outbound credential has two parts: a **UCP credential resource** addressable under a plane (`/planes/azure/azurecloud/providers/System.Azure/credentials/default` or `/planes/aws/aws/providers/System.AWS/credentials/default`) that holds non-secret metadata (kind, clientID, accessKeyID, etc.) and the name of the backing Secret; and a **Kubernetes Secret** in `radius-system` that holds the sensitive value when there is one. The resource is what `rad credential ...` and the API operate on; the Secret is the storage.

Four outbound cloud credential kinds are supported: **ServicePrincipal**, **WorkloadIdentity**, **AccessKey**, and **IRSA** — the first two for Azure and the last two for AWS. IRSA is AWS's workload-identity model, equivalent to Azure WorkloadIdentity. Both work the same way: the cluster issues a projected Service Account JWT, the cloud's IdP trusts the cluster's OIDC issuer, and the pod exchanges the JWT for short-lived cloud credentials. Radius models them as separate kinds because the SDKs and config knobs differ (`azidentity.WorkloadIdentityCredential` vs AWS STS `AssumeRoleWithWebIdentity`).

At deploy time, CoreRP, DynamicRP, and UCP's AWS proxy all resolve credentials through the same `Fetch` flow. The Helm chart also configures the external Bicep deployment engine with `ARM_AUTH_METHOD=UCPCredential` and `RADIUSBACKENDURL`, but that engine's implementation lives in a separate repo.

**Inbound** authentication — how clients connect to Radius — is delegated entirely to the Kubernetes API server. The `rad` CLI authenticates the same way `kubectl` does, by reusing the user's kubeconfig (Azure AD, `aws eks get-token`, client cert, OIDC, etc.). Radius runs as a Kubernetes [aggregated APIService](https://kubernetes.io/docs/tasks/extend-kubernetes/configure-aggregation-layer/) under `api.ucp.dev/v1alpha3`, so requests go to the cluster's API server, are authenticated and authorized there (cluster RBAC), and are then forwarded to UCP. Radius does **not** issue its own user accounts, tokens, or passwords.

Radius does not encrypt credentials at the application layer. Encryption depends on the cluster (etcd encryption, KMS plugins, etc.). The `radius-encryption-key` Secret is for `pkg/crypto/encryption` sensitive-data handling, not for cloud credentials.

### Outbound request limits

Full end-to-end RBAC provides enforced TLS and receiver-bound service tokens for component requests. Those controls are separate from destination checks for URLs supplied through settings, resource registration, or artifact metadata.

The [Azure workload identity registry client](../../pkg/rp/util/authclient/azureworkloadidentity.go) uses the public Azure ACR token audience. It accepts only a login server of the form `<registry>.azurecr.io`, with a 5-50 character lowercase alphanumeric registry name, before it creates an identity credential or requests a token. The environment's exact registry authentication entry still selects the identity; this hostname check does not prove registry ownership. Sovereign-cloud ACR audiences and custom login names are not added by this path.

The [ACR HTTP transport](../../pkg/rp/util/authclient/acrtransport.go) keeps credential-bearing requests on that login server over verified HTTPS. It rejects token-exchange redirects and credential-bearing token-service requests to other hosts. Blob redirects can reach other public hosts only with GET or HEAD, no request body, and download headers from a fixed list. Redirects do not send a referrer header, which could contain a signed blob URL. Each connection resolves and checks all returned addresses, then dials a checked numeric address without another DNS lookup. The transport does not use environment HTTP proxies; deployments must provide direct connectivity for this path. Special-use addresses, loopback, link-local, metadata endpoints, and local destinations for off-origin downloads are blocked. Only the exact ACR login server can resolve to private addresses; TLS must still verify that login server. This is not a private-network exception for other registries or download hosts. A private-link registry can send blob downloads to a separate data host that also resolves privately. That host is not covered by the exception, so those downloads can fail until an operator-approved rule for it exists. Request time limits come from the caller's context, not from the HTTP client.

[Tracked-resource reads](../../pkg/ucp/trackedresource/update.go) retain their component-aware transport and reject all HTTP redirects. Providers must serve the resource at their registered endpoint, not redirect the read.

These are scoped controls, not complete SSRF protection. Azure plane URLs, provider-location addresses, general OCI clients (including basic authentication and PlainHTTP), and Flux archive URLs still need an operator-owned destination policy. Registration permission alone is not that policy. The open design decision is how operators bind each endpoint to approved hosts, ports, and private address ranges without granting a global private-network bypass. A public-address-only default would break in-cluster services and supported private endpoints.

The minimum policy inputs are: exact Azure plane origins and token audiences; provider names mapped to exact service origins, ports, and service identities; the Flux source-controller service origin and permitted artifact redirects; and registry hosts mapped to their identity or secret, token-service origins, and blob download hosts. Each private endpoint also needs explicit approved address ranges and a configuration owner who is separate from recipe authors. Decide where operators store these rules, who can change them, and whether each path uses direct DNS resolution or a trusted egress proxy. These inputs are required before adding private exceptions to the remaining clients; no such configuration API is introduced here.

Terraform module download and provider processes also make outbound requests outside these Go clients. Deployments that need restricted outbound access must enforce it for those processes and the control-plane pods through a tested CNI, firewall, or egress gateway. Start with deny-by-default egress, then allow only the required DNS servers, Kubernetes API, Radius components, selected cloud identity and API endpoints, registries, artifact services, and approved private endpoints. Account for IPv4, IPv6, DNS changes, redirects, proxy resolution, and node-local or cloud-platform endpoints. The chart's [`networkPolicies.enabled`](../../deploy/Chart/templates/networkpolicies.yaml) option restricts ingress only; it does not supply these egress controls. Standard Kubernetes NetworkPolicy behavior alone does not establish that a CNI blocks every node-local or cloud-platform destination.

Before claiming complete coverage, define the remaining endpoint trust policy, add enforcement to those clients, and collect deployment evidence for both allowed traffic and blocked destinations, including subprocess traffic. Policy-owner acceptance and live CNI or firewall evidence are still required; offline unit tests do not provide either.

## High-Level Component View

```mermaid
graph LR
    Client["rad CLI / kubectl<br/>(kubeconfig)"] --> K8sAPI["Kubernetes<br/>API server"]
    K8sAPI -->|aggregated APIService| UCP

    subgraph Radius["Radius control plane (radius-system)"]
        UCP["UCP<br/>(credential authority)"]
        Consumers["Bicep DE<br/>CoreRP<br/>DynamicRP"]
        Storage[("Credential storage<br/>K8s Secret + DB metadata")]
        Consumers -->|Fetch credential| UCP
        UCP <--> Storage
    end

    UCP --> Cloud["Cloud APIs<br/>Azure ARM / AWS"]
    Consumers --> Cloud
```

The **UCP credential resource** is the API surface; the Kubernetes `Secret` behind it is the storage. Every in-repo consumer (CoreRP, DynamicRP, UCP's AWS proxy) calls back into UCP to resolve it. The Helm chart also configures the external Bicep deployment engine for that same UCP credential contract, but the engine code is outside this repository. Per-cloud auth methods, proxy vs. direct-call asymmetry, and exact protocols are detailed in sections 3–5.

---

## 1. The Credential Data Model

UCP stores cloud credentials as ARM-style resources scoped to a plane.

| Plane | Default name | Resource type | Source |
|-------|--------------|---------------|--------|
| `/planes/azure/azurecloud` | `default` | `System.Azure/credentials` | [pkg/ucp/frontend/azure/routes.go](../../pkg/ucp/frontend/azure/routes.go) |
| `/planes/aws/aws` | `default` | `System.AWS/credentials` | [pkg/ucp/frontend/aws/routes.go](../../pkg/ucp/frontend/aws/routes.go) |

The version-agnostic data model is in [pkg/ucp/datamodel/credential.go](../../pkg/ucp/datamodel/credential.go):

```go
type AzureCredentialResourceProperties struct {
    Kind            string                       // ServicePrincipal | WorkloadIdentity
    AzureCredential *AzureCredentialProperties
    Storage         *CredentialStorageProperties // Kind: "Internal" + InternalCredential.SecretName
}

type AWSCredentialResourceProperties struct {
    Kind          string                       // AccessKey | IRSA
    AWSCredential *AWSCredentialProperties
    Storage       *CredentialStorageProperties
}
```

### The Four Credential Kinds

| Kind | Sensitive material | Suitable for |
|------|-------------------|--------------|
| **Azure ServicePrincipal** | `clientID`, `tenantID`, **`clientSecret`** | Any cluster (most common for non-Azure clusters) |
| **Azure WorkloadIdentity** | `clientID`, `tenantID` (no secret — token comes from a projected Service Account token) | AKS or any cluster running the Azure Workload Identity webhook |
| **AWS AccessKey** | `accessKeyId`, **`secretAccessKey`** | Any cluster (most common for non-AWS clusters) |
| **AWS IRSA** | `roleARN` (no secret — token comes from a projected EKS Service Account token at `/var/run/secrets/eks.amazonaws.com/serviceaccount/token`) | EKS or any cluster running the AWS Pod Identity Webhook |

### Two-Tier Storage

The credential resource is split between two backends:

```mermaid
graph LR
    Request["PUT credential<br/>(includes secret values)"] --> Ctrl["CreateOrUpdate controller<br/>pkg/ucp/frontend/controller/credentials"]
    Ctrl -->|"SaveSecret(secretName, fullCredentialBytes)"| K8s[("Kubernetes Secret<br/>radius-system namespace<br/>name = GetSecretName(resourceID)")]
    Ctrl -->|"BLANK out clientSecret /<br/>secretAccessKey<br/>then SaveResource(...)"| DB[("Database<br/>resource metadata only")]
```

Look at [`CreateOrUpdateAzureCredential.Run`](../../pkg/ucp/frontend/controller/credentials/azure/createorupdateazurecredential.go) and [`CreateOrUpdateAWSCredential.Run`](../../pkg/ucp/frontend/controller/credentials/aws/createorupdateawscredential.go). Both controllers:

1. Compute a deterministic secret name with [`credentials.GetSecretName(resourceID)`](../../pkg/ucp/frontend/controller/credentials/utils.go) — e.g. `azure-azurecloud-default` or `aws-aws-default`, normalized for Kubernetes object naming.
2. **Save the full credential** (including secrets) to the secret store via `secret.SaveSecret`.
3. **Blank out** `ClientSecret` / `SecretAccessKey` on the in-memory `newResource` before calling `SaveResource` so the database copy contains no sensitive material.
4. The database copy keeps the non-secret metadata (kind, client ID, tenant ID, access key ID, role ARN, as applicable) plus `properties.storage.internalCredential.secretName`; a later `Fetch` uses that `secretName` to find the backing Secret.

### Secret Storage Backend

The pluggable abstraction is in [pkg/components/secret/](../../pkg/components/secret). Two implementations exist:

| Implementation | When used | File |
|----------------|-----------|------|
| `kubernetes.Client` | Default in production. Stores each credential as a `corev1.Secret` in `radius-system`, with the marshaled JSON under data key `ucp_secret`. | [pkg/components/secret/kubernetes/client.go](../../pkg/components/secret/kubernetes/client.go) |
| `inmemory.Client` | Tests only. | [pkg/components/secret/inmemory/](../../pkg/components/secret/inmemory) |

UCP picks the backend from `secretProvider.provider` in its config ([deploy/Chart/templates/ucp/configmaps.yaml](../../deploy/Chart/templates/ucp/configmaps.yaml) sets `provider: kubernetes`).

Under the covers a Kubernetes Secret looks like this:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: azure-azurecloud-default
  namespace: radius-system
type: Opaque
data:
  ucp_secret: <base64( JSON of AzureCredentialProperties )>
```

> **Encryption at rest.** Radius does **not** add an extra layer of encryption on top of the Kubernetes Secret. Whether the bytes are encrypted in etcd depends on the cluster ([etcd encryption](https://kubernetes.io/docs/tasks/administer-cluster/encrypt-data/), KMS plugins, etc.). The `radius-encryption-key` Secret you may see in the Helm chart ([deploy/Chart/templates/dynamic-rp/secret.yaml](../../deploy/Chart/templates/dynamic-rp/secret.yaml)) is unrelated — it is consumed by [`pkg/crypto/encryption`](../../pkg/crypto/encryption) to encrypt and decrypt sensitive resource data, not UCP credentials.

---

## 2. Registering a Credential

The user-facing path is the `rad credential register` family of commands under [pkg/cli/cmd/credential/register/](../../pkg/cli/cmd/credential/register).

```mermaid
sequenceDiagram
    autonumber
    participant User
    participant CLI as rad CLI
    participant K8sAPI as Kubernetes API server
    participant UCP as UCP
    participant DB as Database
    participant Sec as Kubernetes Secret

  User->>CLI: Run rad credential register azure sp
  CLI->>K8sAPI: PUT credential resource via kubeconfig
  K8sAPI->>UCP: Forward request through APIService
    UCP->>UCP: CreateOrUpdateAzureCredential.Run
  UCP->>Sec: Save AzureCredentialProperties as secret
  UCP->>DB: Save metadata with clientSecret blanked
    UCP-->>CLI: 200 OK
  CLI-->>User: Registration succeeded
```

Note that the CLI never writes the Kubernetes Secret directly. The CLI sends an ARM-style payload (e.g. [serviceprincipal.go](../../pkg/cli/cmd/credential/register/azure/sp/serviceprincipal.go)) through UCP. The controller is the only writer of the Secret.

The corresponding commands are:

| Command | Kind | Sensitive flag |
| --------- | ------ | --------------- |
| `rad credential register azure sp` | ServicePrincipal | `--client-secret` |
| `rad credential register azure wi` | WorkloadIdentity | (none — relies on cluster token) |
| `rad credential register aws access-key` | AccessKey | `--secret-access-key` |
| `rad credential register aws irsa` | IRSA | (none — relies on cluster token) |

---

## 3. Resolving a Credential at Runtime

Every in-repo consumer in the Radius control plane uses the same provider: [`AzureCredentialProvider.Fetch`](../../pkg/ucp/credentials/azure.go) or [`AWSCredentialProvider.Fetch`](../../pkg/ucp/credentials/aws.go).

```mermaid
sequenceDiagram
    autonumber
    participant Caller as Caller<br/>(CoreRP / DynRP / UCP)
    participant Provider as AzureCredentialProvider /<br/>AWSCredentialProvider
    participant UCP as UCP API
    participant DB as Database
    participant Sec as Kubernetes Secret

    Caller->>Provider: Fetch(ctx, "azurecloud" or "aws", "default")
    Provider->>UCP: GET credential resource
    UCP->>DB: read metadata
    UCP-->>Provider: properties (incl. storage.internalCredential.secretName)
    Provider->>Sec: secret.GetSecret(secretName)
    Sec-->>Provider: JSON bytes
    Provider-->>Caller: AzureCredential / AWSCredential struct
```

The Helm chart also configures the external Bicep deployment engine for the same UCP credential contract, but that implementation is outside this repository.

Two important wrappers convert that struct into something cloud SDKs can use:

- **Azure**: [`UCPCredential`](../../pkg/azure/credential/ucpcredentials.go) implements `azcore.TokenCredential`. Its `GetToken` calls `Fetch` (with a 30-second cache controlled by `nextExpiry`), then materializes either an `azidentity.ClientSecretCredential` (ServicePrincipal) or an `azidentity.WorkloadIdentityCredential` (WorkloadIdentity) and delegates `GetToken` to it.
- **AWS**: [`UCPCredentialProvider`](../../pkg/ucp/aws/ucpcredentialprovider.go) implements `aws.CredentialsProvider`. Its `Retrieve` calls `Fetch`, then either returns the access key directly or calls AWS STS `AssumeRoleWithWebIdentity` using the projected EKS service-account token at `/var/run/secrets/eks.amazonaws.com/serviceaccount/token` (IRSA).

### Terraform backend authentication

An optional `Radius.Core/terraformSettings.properties.backend` selects existing S3 or Azure Blob state storage. The Terraform executor uses the same typed UCP credential providers described above, calling `Fetch(ctx, "aws" or "azurecloud", "default")` on **every deploy/update/delete execution**. It does so independently of the recipe's required providers: a Kubernetes-only recipe can use S3 state and still needs registered AWS credentials. Backend configuration contains the state location, locking options, and — for the identity-based credential kinds — non-secret authentication. Secrets are never rendered into it. See [Terraform state backends](terraform-bicep-settings.md#terraform-state-backends) for examples, storage permissions, immutability, and state cleanup.

The delivery mechanism follows the credential, because Terraform's environment is shared by the backend and every provider while the backend block is not:

- **AWS AccessKey** (secret): passes registered access key ID and secret access key via `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`. A secret must not be written to on-disk configuration, so it goes to the environment.
- **AWS IRSA** (no secret): renders `assume_role_with_web_identity` into the backend block with the registered `role_arn`, the shared projection `/var/run/secrets/eks.amazonaws.com/serviceaccount/token` as `web_identity_token_file`, and a `radius-tf-backend-<state-key-hash>` session name for CloudTrail attribution. Terraform performs the STS exchange. Nothing is written to the environment. The block also sets `profile` to a Radius-generated profile name, `shared_config_files` to the Radius-generated file defining it, and `shared_credentials_files` to the null device, so AWS shared configuration selected by the environment cannot redirect state traffic or the token exchange; see **AWS shared configuration** below.
- **Azure ServicePrincipal** (secret): passes registered client ID, tenant ID, and client secret via `ARM_CLIENT_ID`, `ARM_TENANT_ID`, and `ARM_CLIENT_SECRET`.
- **Azure WorkloadIdentity** (no secret): renders `use_oidc`, `client_id`, `tenant_id`, and `oidc_token_file_path = /var/run/secrets/azure/tokens/azure-identity-token` into the backend block. This reuses the supported WorkloadIdentity registration, not a new VM managed identity registration. Nothing is written to the environment.

The token file paths are the same constants the AWS and Azure provider renderers use ([`providers.AWSIRSATokenFilePath`](../../pkg/recipes/terraform/config/providers/aws.go), [`providers.AzureOIDCTokenFilePath`](../../pkg/recipes/terraform/config/providers/azure.go)), so backend and provider authentication cannot drift.

Azure backend rendering always enables `use_azuread_auth`, so Terraform uses Entra Blob data-plane access rather than listing account keys. Azure CLI and MSI fallback are disabled. No secret is placed in backend JSON or backend CLI arguments, and the executor does not mutate global environment variables or log credential values.

The executor merges inherited environment, settings environment variables, resolved legacy environment secrets, and generated `TF_CLI_CONFIG_FILE`, then resolves the registered backend credential **last**.

For the **secret-bearing** kinds, the selected-cloud authentication fields are authoritative: stale AWS static keys, session tokens, profile and web-identity selectors are removed before setting the chosen mode; shared AWS credential/config files and instance metadata are disabled for this execution. Stale Azure client-ID file (`ARM_CLIENT_ID_FILE_PATH`), secret/certificate, storage key/SAS, MSI, and OIDC selectors are cleared or explicitly disabled before setting the selected mode, so inherited or settings-supplied credential file paths cannot override the registered credential. `ARM_ENVIRONMENT` is deliberately preserved: it selects the Azure cloud rather than an authentication mode, and clearing it would silently redirect both the backend and every environment-configured provider to public Azure. Because it determines where the `azurerm` backend writes state, its value is also carried through to post-destroy state cleanup so that cleanup resolves the same storage endpoint and token authority. The other cloud and unrelated environment variables are preserved.

For the **identity-based** kinds nothing is written to or removed from the environment at all, so the recipe's providers see exactly the environment they were configured with. AWS IRSA additionally constrains backend authentication from inside the backend block, which leaves the environment untouched; see **AWS shared configuration** below.

Missing, malformed, or unsupported selected-cloud registrations are errors, not provider-style fallback to host credentials.

**Provider interaction:** Terraform backends and providers share a process environment, so the effect on providers depends on the registered credential kind.

With **IRSA or WorkloadIdentity**, backend authentication lives entirely in the backend block and providers keep the environment they were given. The exception is Azure: because nothing is written to the environment, nothing removes competing Azure authentication either, so variables Terraform would resolve ahead of the rendered identity are rejected before execution (see below).

With **AccessKey or ServicePrincipal**, the backend credential must be delivered through the shared environment. In that execution, providers in the selected cloud that rely on environment authentication will see the backend's registered identity, and AWS providers cannot rely on inherited shared-profile files. To intentionally use a different provider identity, supply complete explicit provider authentication supported by that provider; do not use conflicting global authentication environment variables. Registering an identity-based credential avoids the interference entirely.

The backend credential remains the registered default and is never inferred from provider configuration. Existing explicit provider configuration and Radius's provider configuration precedence remain unchanged, and this feature does not change existing provider credential fallback when no cloud backend is selected.

**AWS endpoint overrides:** With managed S3 state, the executor rejects nonempty global, S3, and STS endpoint overrides in the merged environment before launching Terraform. This prevents redirected state traffic and IRSA token exchanges. Overrides are rejected, not silently removed, to avoid redirecting provider operations intended for custom endpoints to real AWS. See [credentials and permissions](terraform-bicep-settings.md#credentials-and-permissions) for the exact variables and policy; the Kubernetes backend retains its existing endpoint behavior.

**AWS shared configuration:** The same endpoint overrides can also be set in an AWS shared configuration file, which the environment selects by path rather than carries by value, so rejecting variables does not reach them. Each credential kind closes this from the layer it already uses:

- **AccessKey** pins `AWS_SHARED_CREDENTIALS_FILE`, `AWS_CONFIG_FILE`, and `AWS_SHARED_CONFIG_FILE` to the null device. Both config spellings are required: the AWS SDK reads `AWS_CONFIG_FILE`, while the `s3` backend reads `AWS_SHARED_CONFIG_FILE` directly.
- **IRSA** writes nothing to the environment, so it renders `profile`, `shared_config_files`, and `shared_credentials_files` into the backend block instead. `shared_config_files` points at a Radius-generated file in the Terraform working directory that defines a single `radius-backend` profile; `shared_credentials_files` points at the null device. Terraform reads both arguments ahead of the corresponding environment variables, and its `profile` argument has no environment fallback, so a `AWS_PROFILE` left in place for the recipe's providers cannot select a different profile for the backend.

  The generated profile repeats the same `role_arn` and `web_identity_token_file` the backend block renders. Naming a profile makes the AWS SDK resolve credentials from that profile ahead of the environment, so a profile carrying no credentials would fall through to container credentials or instance metadata; a container credentials endpoint the recipe's providers rely on would then fail configuration loading outright, because only loopback, ECS, and EKS hosts are accepted over plain HTTP. Repeating the web identity selects it during loading and avoids that fallback. It holds no secret, and the backend block remains authoritative for the credentials Terraform actually uses.

Provider authentication is unaffected in both cases: the AccessKey pinning is the same environment the mode already owns, and the IRSA isolation never leaves the backend block.

One side effect is visible to users of the IRSA mode. Because a profile is now named and that mode deliberately leaves `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` in place for the recipe's providers, Terraform emits a "Configuration conflict detected" warning when both are present, claiming the profile is used instead of the environment credentials. The warning is inaccurate for this configuration — the web identity rendered into the backend block supplies the credentials Terraform actually uses — and it is a warning rather than an error, so execution is unaffected.

**Azure conflicting authentication:** With managed Azure Blob state and a WorkloadIdentity credential, the executor rejects nonempty shared-key, SAS, client-secret, client-certificate, client-ID-file, and OIDC-token variables in the merged environment before launching Terraform. Terraform resolves each of them ahead of the identity rendered into the backend block — shared key and SAS bypass Entra ID entirely, and certificate and secret authentication are hardcoded as enabled and resolved before OIDC — so any one of them would silently authenticate state access as something other than the registered credential, using the `client_id` and `tenant_id` Radius itself supplies. ServicePrincipal already removes these variables when it installs its own credential and is unaffected. Both modes additionally reject metadata-host overrides, which redirect Azure endpoint discovery; `ARM_ENVIRONMENT` remains the supported way to select a sovereign cloud. See [credentials and permissions](terraform-bicep-settings.md#credentials-and-permissions) for the exact variables.

For in-repo Azure clients, the auth method is selected by configuration: [`armauth.GetAuthMethod`](../../pkg/azure/armauth/auth.go) reads `ARM_AUTH_METHOD` (Helm sets it to `UCPCredential` for the Bicep DE in [deploy/Chart/templates/de/deployment.yaml](../../deploy/Chart/templates/de/deployment.yaml)), and the AWS plane reads `m.options.Config.Identity.AuthMethod` ([pkg/ucp/frontend/aws/routes.go](../../pkg/ucp/frontend/aws/routes.go)), which UCP's chart sets to `UCPCredential` in [ucp-config.yaml](../../deploy/Chart/templates/ucp/configmaps.yaml). The chart also sets `ARM_AUTH_METHOD=UCPCredential` and `RADIUSBACKENDURL` for the Bicep DE, but this repo does not contain the DE implementation itself.

---

## 4. Topologies

Radius supports four broad topologies. The *storage* is identical in all of them — the difference is what kind of credential you put in the Secret and how the cluster supplies pod-level identity.

### Topology A — Non-cloud cluster deploying to AWS

Example: Radius on a developer's `kind` / `k3d` cluster, or any non-AWS Kubernetes, deploying AWS resources.

- **Stored credential kind:** `AccessKey` (because there is no AWS-issued pod identity available).
- **Where:** Kubernetes Secret `aws-aws-default` in `radius-system`, containing `accessKeyId` + `secretAccessKey` JSON.
- **How registered:** `rad credential register aws access-key --access-key-id ... --secret-access-key ...`
- **How used:**

```mermaid
sequenceDiagram
    autonumber
    participant User
    participant CLI as rad CLI
    participant K8sAPI as Kubernetes API server
    participant UCP as UCP
    participant DE as Bicep DE
    participant DynRP as Dynamic RP
    participant Sec as Kubernetes Secret<br/>aws-aws-default
    participant AWSAPI as AWS CloudControl /<br/>CloudFormation

    User->>CLI: rad deploy app.bicep
    CLI->>K8sAPI: PUT deployment
    K8sAPI->>UCP: forward
    UCP->>DE: ARM-style PUT to Microsoft.Resources/deployments
    DE->>UCP: PUT AWS::S3::Bucket /planes/aws/aws/...
    UCP->>UCP: awsproxy controller<br/>(uses AWSClients.CloudControl)
    UCP->>UCP: AWSClients built with<br/>config.WithCredentialsProvider(UCPCredentialProvider)
    UCP->>Sec: Fetch -> read access key
    UCP->>AWSAPI: signed CloudControl call
    AWSAPI-->>UCP: result
    UCP-->>DE: 202
    DE-->>UCP: deployment status
    UCP-->>K8sAPI: status
    K8sAPI-->>CLI: status
```

Key call sites:

- AWS plane wiring: [pkg/ucp/frontend/aws/routes.go](../../pkg/ucp/frontend/aws/routes.go) (`switch m.options.Config.Identity.AuthMethod` → `UCPCredential` → `NewAWSCredentialProvider` + `NewUCPCredentialProvider`).
- Recipe-side equivalent (Terraform driver): the AWS provider is configured with the literal access key/secret read from UCP — see [pkg/recipes/terraform/config/providers/aws.go](../../pkg/recipes/terraform/config/providers/aws.go) (`generateProviderConfigMap` writes `access_key` / `secret_key` into the Terraform provider block).

### Topology B — Non-cloud cluster deploying to Azure

Example: Radius on a developer's local cluster deploying Azure resources.

- **Stored credential kind:** `ServicePrincipal`.
- **Where:** Kubernetes Secret `azure-azurecloud-default` in `radius-system`, containing `tenantId`, `clientId`, `clientSecret` JSON.
- **How registered:** `rad credential register azure sp --client-id ... --client-secret ... --tenant-id ...`
- **How used:** Azure ARM calls inside the control plane go through Azure SDKs that accept a `TokenCredential`. The injected credential is `UCPCredential`, which on first call reads the SP from the Secret and builds an `azidentity.ClientSecretCredential` to mint bearer tokens.

```mermaid
sequenceDiagram
    autonumber
    participant CLI as rad CLI
    participant UCP as UCP
    participant DE as Bicep DE<br/>(ARM_AUTH_METHOD=UCPCredential)
    participant CoreRP as Applications RP
    participant Sec as Secret<br/>azure-azurecloud-default
    participant ARM as Azure ARM<br/>management.azure.com

    CLI->>UCP: rad deploy app.bicep
    UCP->>DE: PUT Microsoft.Resources/deployments
    DE->>UCP: GET credential (UCPCredential auth in DE)
    UCP->>Sec: read SP secret
    Sec-->>UCP: tenantId, clientId, clientSecret
    UCP-->>DE: tenantId, clientId, clientSecret
    DE->>ARM: PUT Microsoft.Storage/storageAccounts/...<br/>Authorization: Bearer [token]
    ARM-->>DE: 201
    Note right of CoreRP: When Radius itself touches ARM<br/>(e.g. role assignment, federated identity)
    CoreRP->>Sec: Fetch (via UCPCredential.GetToken)
    CoreRP->>ARM: bearer-token call via Azure SDK
```

Key call sites:

- Azure SDK clients are constructed by [`armauth.NewArmConfig`](../../pkg/azure/armauth/auth.go), which calls `NewARMCredential` and returns `UCPCredential` when `ARM_AUTH_METHOD=UCPCredential`.
- `armConfig` is then used by code such as [pkg/azure/roleassignment/roleassignment.go](../../pkg/azure/roleassignment/roleassignment.go) and resource clients in [pkg/portableresources/processors/](../../pkg/portableresources/processors).
- The Bicep DE process is configured by this repo's Helm chart with the same `ARM_AUTH_METHOD` convention — see the env block in [deploy/Chart/templates/de/deployment.yaml](../../deploy/Chart/templates/de/deployment.yaml). The chart also sets the in-cluster backend URL `RADIUSBACKENDURL`. The DE implementation itself lives in a separate repo.

> **A subtlety about the Azure proxy.** UCP exposes an `OperationTypeUCPAzureProxy` route that reverse-proxies arbitrary `/planes/azure/azurecloud/...` calls ([pkg/ucp/frontend/controller/planes/proxycontroller.go](../../pkg/ucp/frontend/controller/planes/proxycontroller.go)). That proxy intentionally **does not** attach an Authorization header — the caller (e.g. the Bicep DE or a Radius SDK client) is expected to mint its own bearer token (typically through `UCPCredential`) before the request reaches UCP. UCP's job here is path / addressing, not auth injection.

### Topology C — Cluster with cloud-attached identity (AKS Workload Identity, EKS IRSA)

Example: Radius on AKS using Azure Workload Identity, or on EKS using IRSA.

In this topology each Radius pod already carries a projected token from the cluster's identity webhook. There are still UCP credential resources, but their role is to **point at the federated identity** — they hold no client secret.

```mermaid
graph TD
    subgraph Cluster["AKS or EKS"]
        SA["ServiceAccount<br/>(annotated)"]
        Pod["UCP / CoreRP / DynRP / DE pod"]
        Token["Projected SA token<br/>azure: /var/run/secrets/azure/tokens/azure-identity-token<br/>aws:   /var/run/secrets/eks.amazonaws.com/serviceaccount/token"]
    end

    subgraph Cloud["Cloud IdP"]
        Federated["Federated credential / IAM Role<br/>trusts the cluster's OIDC issuer"]
    end

    UCPRes["UCP credential resource<br/>kind=WorkloadIdentity / IRSA<br/>(clientID+tenantID or roleARN only)"]
    Secret[("Kubernetes Secret<br/>radius-system")]

    SA --> Pod
    Pod --> Token
    Pod -->|"UCPCredential.GetToken<br/>WorkloadIdentityCredential / NewWebIdentityRoleProvider"| Federated
    UCPRes -.-> Secret
    UCPRes -.->|"clientID/tenantID<br/>or roleARN"| Pod
```

Helm wires the projected tokens conditionally:

- `global.azureWorkloadIdentity.enabled=true` adds the `azure.workload.identity/use: "true"` pod label ([deploy/Chart/templates/ucp/deployment.yaml](../../deploy/Chart/templates/ucp/deployment.yaml), same for `rp`, `dynamic-rp`, `de`). The Azure Workload Identity webhook then injects the OIDC token at `/var/run/secrets/azure/tokens/azure-identity-token`.
- `global.aws.irsa.enabled=true` mounts a projected SA token volume named `aws-iam-token` with audience `sts.amazonaws.com` at `/var/run/secrets/eks.amazonaws.com/serviceaccount/token` ([deploy/Chart/templates/ucp/deployment.yaml](../../deploy/Chart/templates/ucp/deployment.yaml), same for `rp` and `dynamic-rp`).
- When authorization is enforced (`global.rbac.enabled=true`), the `rp` and `dynamic-rp` pods get neither, and the `bicep-de` pod doesn't get the workload identity label. Only `ucp` holds the registered credential, and the chart enables the credential broker's Azure issuer so the other pods can get Azure Resource Manager tokens from it. The deployment engine gets Azure Resource Manager tokens from UCP's credential broker at `RADIUS_CREDENTIAL_BROKER_URL`, and UCP reads its preflight metadata. The resource providers' Azure SDK clients use [`BrokeredCredential`](../../pkg/azure/credential/brokered.go), which requests Azure Resource Manager tokens from UCP's credential broker for the operation the worker holds. Terraform recipes use brokered AWS and Kubernetes tokens, and the `azurerm` provider fails closed. Bicep recipe registry authentication of type `azureWorkloadIdentity` or `awsIRSA` fails closed; use `basicAuthentication` registry credentials instead. Off and dry-run modes keep the pod identities.

The flow at runtime:

```mermaid
sequenceDiagram
    autonumber
    participant Caller as Radius pod
    participant Sec as Secret<br/>(WI / IRSA metadata)
    participant Token as Projected token file
    participant IDP as Cloud IdP<br/>(Entra ID / AWS STS)
    participant API as Cloud control plane

    Caller->>Sec: Fetch credential metadata<br/>(clientID, tenantID OR roleARN)
    Caller->>Token: read OIDC JWT
    Caller->>IDP: federated token exchange<br/>(WorkloadIdentityCredential or<br/>AssumeRoleWithWebIdentity)
    IDP-->>Caller: short-lived bearer token / AWS creds
    Caller->>API: signed request
```

  Notice that **the secret in `radius-system` no longer holds anything sensitive** — only the federated identity selectors (clientID/tenantID for Azure, roleARN for AWS). The actual token is minted from the projected SA JWT by the cloud's IdP. This is why the controller paths still call `SaveSecret` for WI/IRSA credentials but the resulting Secret payload is small and non-secret.

### Topology D — Mixed (cloud cluster targeting another cloud)

Examples and what to choose:

| Cluster | Target cloud | Recommended kind | Why |
|---------|--------------|-----------------|-----|
| AKS | Azure | WorkloadIdentity | No long-lived secret; same identity used by every pod |
| AKS | AWS | IRSA only if you have an OIDC trust to AWS, otherwise AccessKey | The cluster's OIDC issuer must be trusted by the AWS IAM role |
| EKS | AWS | IRSA | Native fit |
| EKS | Azure | WorkloadIdentity if Entra ID trusts the EKS OIDC issuer, otherwise ServicePrincipal | Pure-secret fallback always works |
| Local (kind/k3d/etc.) | Anything | ServicePrincipal / AccessKey | No cluster-issued cloud identity |

Each plane is independent — a single Radius install can hold an Azure WI credential **and** an AWS AccessKey credential at the same time.

---

## 5. How a Deployment Actually Uses Them

Putting Sections 3 and 4 together, here is the end-to-end picture for a single `rad deploy` that creates one Azure resource, one AWS resource, and one recipe-driven portable resource. The Azure and AWS control-plane pieces are validated from this repo; the Bicep DE steps reflect the chart contract (`RADIUSBACKENDURL`, `ARM_AUTH_METHOD`) because the DE code lives in a separate repo.

```mermaid
sequenceDiagram
    autonumber
    participant User
    participant CLI as rad CLI
    participant K8sAPI as Kubernetes API server
    participant UCP as UCP
    participant DE as Bicep DE
    participant CoreRP as Applications RP
    participant DynRP as Dynamic RP (recipes)
    participant Sec as radius-system Secrets
    participant Azure
    participant AWS

    User->>CLI: rad deploy app.bicep
    CLI->>K8sAPI: PUT deployment (kubeconfig)
    K8sAPI->>UCP: forward
    UCP->>DE: PUT Microsoft.Resources/deployments
    par Azure resource
        DE->>UCP: GET azure credential (ARM_AUTH_METHOD=UCPCredential)
        UCP->>Sec: Fetch azure-azurecloud-default
        Sec-->>UCP: SP / WI metadata
        UCP-->>DE: SP / WI metadata
        DE->>Azure: PUT resource w/ Bearer token
    and AWS resource
        DE->>UCP: PUT /planes/aws/aws/.../resource
        UCP->>UCP: awsproxy + UCPCredentialProvider
        UCP->>Sec: Fetch aws-aws-default
        Sec-->>UCP: AccessKey / IRSA RoleARN
        UCP->>AWS: signed CloudControl call
    and Portable resource via recipe
        DE->>CoreRP: PUT Applications.X/Y resource
        CoreRP->>DynRP: invoke recipe (Bicep or Terraform)
        DynRP->>Sec: Fetch credential (when recipe touches Azure/AWS)
        DynRP->>Azure: ARM call (Bicep recipe via DE)
        DynRP->>AWS: provider config injects creds (Terraform recipe)
    end
    UCP-->>K8sAPI: Succeeded
    K8sAPI-->>CLI: Succeeded
    CLI-->>User: Succeeded
```

Two important things to observe in the recipe path:

1. **Bicep recipes** are dispatched through the same Bicep DE endpoint. This repo configures that DE for the UCP credential flow via `ARM_AUTH_METHOD=UCPCredential` and `RADIUSBACKENDURL`, although the DE implementation itself lives in a separate repo.
2. **Terraform recipes** do not have a token credential abstraction — the provider config has to contain literal values. For Azure WI/IRSA the provider blocks reference the same projected token paths the SDKs use (e.g. `oidc_token_file_path = "/var/run/secrets/azure/tokens/azure-identity-token"`, `web_identity_token_file = "/var/run/secrets/eks.amazonaws.com/serviceaccount/token"`). See [pkg/recipes/terraform/config/providers/azure.go](../../pkg/recipes/terraform/config/providers/azure.go) and [aws.go](../../pkg/recipes/terraform/config/providers/aws.go).

---

## 6. Client-to-Radius Authentication

This is the most often misunderstood piece. **Radius does not implement its own user authentication.** Authentication and authorization for the Radius control plane are delegated to the Kubernetes API server, because Radius is exposed as a Kubernetes [aggregated APIService](https://kubernetes.io/docs/tasks/extend-kubernetes/configure-aggregation-layer/) under the group/version `api.ucp.dev/v1alpha3`. The Helm chart registers that APIService in [deploy/Chart/templates/ucp/apiservice.yaml](../../deploy/Chart/templates/ucp/apiservice.yaml).

### How the rad CLI Connects

The `rad` CLI's `Workspace.Connect` ([pkg/cli/workspaces/connection.go](../../pkg/cli/workspaces/connection.go)) builds a `KubernetesConnectionConfig`. Its `Connect()` method:

```go
config, err := kubernetes.NewCLIClientConfig(c.Context)
return sdk.NewKubernetesConnectionFromConfig(config)
```

`NewCLIClientConfig` selects the kubeconfig the same way as `kubectl` and Helm. It merges the files listed in `KUBECONFIG`, or it reads `~/.kube/config` when `KUBECONFIG` is not set. Inside a pod, it uses the pod's service account when the kubeconfig selects no cluster server, for example when no kubeconfig exists or it has no current context. Helm does the same. `NewKubernetesConnectionFromConfig` ([pkg/sdk/connection_kubernetes.go](../../pkg/sdk/connection_kubernetes.go)) takes the kubeconfig REST config and overlays the UCP API path (`/apis/api.ucp.dev/v1alpha3`). Every Radius API call from the CLI is then a plain Kubernetes API call, transported with the kubeconfig's existing credentials and TLS settings.

```mermaid
graph LR
    User --> Kubeconfig["kubeconfig (KUBECONFIG or ~/.kube/config)<br/>(token / cert / exec plugin / OIDC / cloud auth)"]
    Kubeconfig --> CLI["rad CLI"]
    CLI -->|"https://kube-apiserver/apis/api.ucp.dev/v1alpha3/..."| K8sAPI[Kubernetes API server]
    K8sAPI -->|aggregation layer| UCPSvc["Service: ucp.radius-system:443"]
    UCPSvc --> UCP[UCP pod]
```

Concretely, that means:

- A laptop user authenticates to Radius however their kubeconfig authenticates to the cluster. On AKS this is usually Azure AD; on EKS it is usually `aws eks get-token`; on a local kind cluster it is a client cert.
- An IT operator who can `kubectl get pods -n radius-system` can also `rad ...` against that workspace, subject to RBAC on the `api.ucp.dev` API group.
- Network policies, mTLS, and OIDC integrations are **all the cluster's responsibility** — Radius does not duplicate them.
- The Kubernetes API server may be exposed via a public LB (AKS / EKS) or reachable only inside a VNet/VPC; either way the CLI uses the same kubeconfig.

### Direct (Non-Aggregated) Connection

For test scenarios you can point a workspace at a direct URL by setting `overrides.ucp` on the workspace. The `KubernetesConnectionConfig.Connect()` branch then calls `sdk.NewDirectConnection` ([pkg/cli/workspaces/connection.go](../../pkg/cli/workspaces/connection.go)). This bypasses the API server and is **unauthenticated** — only use it for local development or port-forwarded debugging.

### How a Tool Other Than rad Connects

Anything that can speak to the Kubernetes API server can speak to Radius:

```bash
kubectl get --raw "/apis/api.ucp.dev/v1alpha3/planes/radius/local/resourceGroups"
```

You can also use the generated TypeSpec / OpenAPI clients from [pkg/sdk](../../pkg/sdk) directly — they take an `sdk.Connection` built the same way the CLI builds it.

### What the Radius Cluster Connection Is *Not*

- **It is not the same as a UCP cloud credential.** A UCP credential authorizes Radius → cloud (outbound). The Kubernetes connection authorizes caller → Radius (inbound).
- **It does not require Radius to be on the same cluster as the user's workload.** Radius can run on cluster A and target deployments to clouds B and C; the operator just needs a kubeconfig for cluster A.
- **Radius adds no extra bearer token of its own.** Aggregated APIService calls travel inside the API server's existing auth pipeline; UCP receives them already authenticated.

---

## 7. Things That Often Confuse People

### "Where do I see my credentials?"

Two places, in this order:

1. **Resource view** (metadata only):

   ```bash
   rad credential show azure
   rad credential show aws
   # or:
   kubectl get --raw "/apis/api.ucp.dev/v1alpha3/planes/azure/azurecloud/providers/System.Azure/credentials/default"
   ```

2. **Secret bytes** (sensitive — only if the cluster lets you):

   ```bash
   kubectl get secret -n radius-system azure-azurecloud-default -o yaml
   kubectl get secret -n radius-system aws-aws-default -o yaml
   ```

The metadata view will show the kind, clientID/tenantID/accessKeyID, and the backing `secretName`, but never the secret value — that is intentionally blanked before it reaches the database ([createorupdateazurecredential.go](../../pkg/ucp/frontend/controller/credentials/azure/createorupdateazurecredential.go), [createorupdateawscredential.go](../../pkg/ucp/frontend/controller/credentials/aws/createorupdateawscredential.go)).

### "How quickly does a credential rotation take effect?"

`UCPCredential` (Azure) caches the materialized credential for `DefaultExpireDuration = 30s` ([pkg/azure/credential/ucpcredentials.go](../../pkg/azure/credential/ucpcredentials.go)). The AWS path caches issued credentials for `DefaultExpireDuration = 15min` ([pkg/ucp/aws/ucpcredentialprovider.go](../../pkg/ucp/aws/ucpcredentialprovider.go)). The CLI prints the same warning: *"Tokens may take up to 30 seconds to refresh."*

### "Are credentials encrypted?"

- **In transit:** Yes — all calls go through TLS (Kubernetes API server, UCP HTTPS endpoint, cloud APIs).
- **At rest in Kubernetes etcd:** Whatever your cluster does (etcd encryption, KMS plugin, cloud provider managed encryption). Radius does not encrypt the Secret payload itself.
- **In the database:** The metadata copy is stripped of secret values before
  it is written. There is no plaintext secret in the database.
- **`radius-encryption-key` secret:** *Not* used for UCP credentials. It is a per-install symmetric key consumed by [`pkg/crypto/encryption`](../../pkg/crypto/encryption) for sensitive-field encryption and decryption, with a separate key-rotation CronJob ([encryption-rotation-cronjob.yaml](../../deploy/Chart/templates/encryption-rotation-cronjob.yaml)).
- **`radius-aws-fingerprint-key` secret:** *Not* used for UCP credentials. It is a per-install HMAC key for fingerprints of write-only AWS property values, such as passwords, so UCP can tell whether a value changed without storing it ([aws-fingerprint-key.yaml](../../deploy/Chart/templates/ucp/aws-fingerprint-key.yaml), [fingerprintkey.go](../../pkg/ucp/aws/fingerprintkey.go)). The chart generates it once, keeps it across upgrades, and mounts it read-only into UCP at `/var/secrets/aws-fingerprint/key`. It is never written to the database and is not rotated. The mount is optional, so UCP still starts when the Secret is missing or unreadable. It logs an error naming the Secret at startup, before any deploy needs the key, and only AWS PUTs that need a fingerprint fail.
  - **Helm release history holds the key.** Helm stores each revision's rendered manifest, including this Secret's data, in its release Secrets (`sh.helm.release.v1.radius.*`). Anyone who can read Helm release history, or backups of it, can recover the key. Protect both like the key itself.
  - **The Secret is immutable.** The key cannot be edited in place. To replace it, delete the Secret and run `rad upgrade kubernetes`, which generates a new key. To recover a key, delete the Secret and create it from the backup with `immutable: true`. A standalone `helm rollback` to a revision with an earlier key fails instead of restoring that key, because it replays the stored manifest; `rad rollback kubernetes` renders against the live Secret and keeps the current key.
  - **Replacing or recovering the key needs a UCP restart.** UCP reads the key once at startup, so after the Secret is created, replaced, or restored, restart UCP: `kubectl rollout restart deployment/ucp -n radius-system`.
  - **`rad shutdown` does not save the key.** Its archive holds only the PostgreSQL databases and Terraform state Secrets, so a control plane restored with `rad startup` gets a new key. Fingerprints made with the old key can no longer be checked.

- **`radius-execution-slot-key` secret:** *Not* used for UCP credentials. It is a per-install HMAC key for the evidence of runtime slots that read secret outputs, such as `listSecrets`, so UCP can check a value the deployment engine submits without storing it ([execution-slot-key.yaml](../../deploy/Chart/templates/ucp/execution-slot-key.yaml)). The chart generates, protects and mounts it like `radius-aws-fingerprint-key`, at `/var/secrets/execution-slot/key`. It is never written to the database. Replacing it denies the secret slots of deployments in flight, which must run again.

### "Why does WorkloadIdentity / IRSA still need a Secret?"

The Secret holds the *selectors* (clientID + tenantID, or roleARN) plus a `Kind` discriminator so consumers can choose the right SDK code path. There is no long-lived credential material — the actual token is minted from the cluster-issued projected SA JWT.

### "Does UCP add Authorization headers when proxying ARM?"

No. The Azure plane proxy ([proxycontroller.go](../../pkg/ucp/frontend/controller/planes/proxycontroller.go)) is a path-rewriting reverse proxy. The caller (Bicep DE, CoreRP, DynamicRP) is expected to attach its own bearer token via `UCPCredential` before the request enters UCP. The AWS plane is different: UCP does sign AWS requests itself, because it constructs the CloudControl/CloudFormation clients with `config.WithCredentialsProvider(UCPCredentialProvider)` ([pkg/ucp/frontend/aws/routes.go](../../pkg/ucp/frontend/aws/routes.go)).

### "What about pulling Radius's own container images?"

That is a separate concern handled by `global.imagePullSecrets` in [deploy/Chart/values.yaml](../../deploy/Chart/values.yaml). Image-pull secrets are never read by UCP and never appear in the credential resource model. They are standard Kubernetes registry credentials referenced by the pod spec.

### "What if I just point a recipe at terraform.tfvars with a service principal?"

That works, but the credential is then opaque to Radius (Radius will not rotate it, surface it via `rad credential show`, or feed it to other Bicep / CoreRP code paths). Prefer registering it via `rad credential register azure sp`; the Terraform driver ([providers/azure.go](../../pkg/recipes/terraform/config/providers/azure.go)) will pick the same credential up automatically and inject it into every generated Azure provider block.

---

## 8. File Map

| Concern | Primary file(s) |
|---------|-----------------|
| Data model | [pkg/ucp/datamodel/credential.go](../../pkg/ucp/datamodel/credential.go) |
| Frontend routes | [pkg/ucp/frontend/azure/routes.go](../../pkg/ucp/frontend/azure/routes.go), [pkg/ucp/frontend/aws/routes.go](../../pkg/ucp/frontend/aws/routes.go) |
| Create/Update controllers | [pkg/ucp/frontend/controller/credentials/azure/createorupdateazurecredential.go](../../pkg/ucp/frontend/controller/credentials/azure/createorupdateazurecredential.go), [pkg/ucp/frontend/controller/credentials/aws/createorupdateawscredential.go](../../pkg/ucp/frontend/controller/credentials/aws/createorupdateawscredential.go) |
| Secret-name derivation | [pkg/ucp/frontend/controller/credentials/utils.go](../../pkg/ucp/frontend/controller/credentials/utils.go) |
| Fetch (server-side providers) | [pkg/ucp/credentials/azure.go](../../pkg/ucp/credentials/azure.go), [pkg/ucp/credentials/aws.go](../../pkg/ucp/credentials/aws.go) |
| Azure SDK adapter | [pkg/azure/credential/ucpcredentials.go](../../pkg/azure/credential/ucpcredentials.go) |
| AWS SDK adapter | [pkg/ucp/aws/ucpcredentialprovider.go](../../pkg/ucp/aws/ucpcredentialprovider.go) |
| `armConfig` factory + auth-method selection | [pkg/azure/armauth/auth.go](../../pkg/azure/armauth/auth.go) |
| Secret storage abstraction | [pkg/components/secret/client.go](../../pkg/components/secret/client.go), [pkg/components/secret/kubernetes/client.go](../../pkg/components/secret/kubernetes/client.go), [pkg/components/secret/secretprovider/](../../pkg/components/secret/secretprovider) |
| Recipe Terraform providers | [pkg/recipes/terraform/config/providers/azure.go](../../pkg/recipes/terraform/config/providers/azure.go), [pkg/recipes/terraform/config/providers/aws.go](../../pkg/recipes/terraform/config/providers/aws.go) |
| CLI client to UCP credential API | [pkg/cli/credential/](../../pkg/cli/credential), [pkg/cli/cmd/credential/](../../pkg/cli/cmd/credential) |
| CLI workspace connection | [pkg/cli/workspaces/connection.go](../../pkg/cli/workspaces/connection.go), [pkg/sdk/connection_kubernetes.go](../../pkg/sdk/connection_kubernetes.go) |
| Helm: workload identity / IRSA toggles | [deploy/Chart/values.yaml](../../deploy/Chart/values.yaml), [deploy/Chart/templates/ucp/deployment.yaml](../../deploy/Chart/templates/ucp/deployment.yaml), [deploy/Chart/templates/rp/deployment.yaml](../../deploy/Chart/templates/rp/deployment.yaml), [deploy/Chart/templates/dynamic-rp/deployment.yaml](../../deploy/Chart/templates/dynamic-rp/deployment.yaml), [deploy/Chart/templates/de/deployment.yaml](../../deploy/Chart/templates/de/deployment.yaml) |
| UCP service config (auth method, secret backend) | [deploy/Chart/templates/ucp/configmaps.yaml](../../deploy/Chart/templates/ucp/configmaps.yaml) |
| APIService registration | [deploy/Chart/templates/ucp/apiservice.yaml](../../deploy/Chart/templates/ucp/apiservice.yaml) |
| Sensitive-data encryption (separate concern) | [pkg/crypto/encryption/keyprovider.go](../../pkg/crypto/encryption/keyprovider.go), [pkg/dynamicrp/frontend/service.go](../../pkg/dynamicrp/frontend/service.go), [pkg/portableresources/backend/controller/createorupdateresource.go](../../pkg/portableresources/backend/controller/createorupdateresource.go), [deploy/Chart/templates/dynamic-rp/secret.yaml](../../deploy/Chart/templates/dynamic-rp/secret.yaml), [deploy/Chart/templates/encryption-rotation-cronjob.yaml](../../deploy/Chart/templates/encryption-rotation-cronjob.yaml) |
