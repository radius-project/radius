# Radius Internal Component Authorization and Secure Communication

- **Author**: [@sk593](https://github.com/sk593)

## Overview

This design describes authorization and secure communication *between Radius components*. Today Radius largely trusts its internal services: a request that appears to come from another Radius component is treated as legitimate. This design gives each component a verifiable identity, limits what each may do, and keeps a user's authorization intact as work moves between services during a deployment.

**RBAC (role-based access control)** answers three questions: who is making the request, what are they allowed to do, and where does that permission apply? This document applies those questions to internal callers — services, controllers, and background workers — rather than end users.

## Motivation

Radius runs several cooperating services, and a deployment fans out into many follow-on requests handled by different components. As Radius is used for production applications across multiple teams, this creates needs the current model does not meet.

- **Verifiable component identity and least privilege.** Internal services largely trust one another and can hold more platform and cluster authority than any single task requires. Components should prove their identity to each other and act with the minimum permissions their role needs, so a single compromised component has a limited blast radius.
- **Authorization that survives the whole request path.** A user's authorization is established at the front door, but deployments continue through callbacks, controllers, and background workers that run after the original request returns. That authorization needs to travel with the work and be re-checked when it executes, rather than being lost partway through.
- **Consistent enforcement beyond the HTTP API.** Components can reach shared storage, queues, and cloud credentials directly, so an API-layer permission check is not sufficient on its own. The same separation of responsibilities must be enforced on these lower-level paths.

## Terms and definitions

- **Authentication:** verify who is calling. For internal callers, use a verified component identity rather than a self-asserted header.
- **Principal:** the component, controller, or worker acting on a request.
- **Action:** an operation on a resource type, such as reading, writing, or deleting it, or a resource-specific action such as `listSecrets`.
- **Scope:** the plane, resource group, or individual resource where an operation applies.
- **ServiceAccount token:** a short-lived token that Kubernetes issues to a pod for one audience. Here it proves which component is calling. It does not decide what that component may do.
- **SPIFFE ID:** a workload identity URI, such as `spiffe://<trust-domain>/ns/<namespace>/sa/<service-account>`, carried in a certificate's URI SAN instead of a DNS name.
- **Hop:** one step where work passes from one component to another, such as the deployment engine calling UCP, UCP forwarding to a resource provider, a worker taking a message from the queue, or a provider calling the data-access service or credential broker. The receiving component checks the caller and the approval at every hop.
- **Execution grant:** UCP's approval of the operations and targets for one deployment. UCP stores it as an **execution record**, and follow-on requests carry only a reference to that record, so a component can confirm the work was authorized by checking the record.

## Objectives

Extend authorization to internal calls, controllers, and asynchronous work, so the authorization decided at the front door cannot be bypassed or exceeded further inside the system.

> **Issue Reference:** #8083

### Goals

- Authenticate internal services and limit each component's authority.
- Preserve authorization across deployment callbacks, controllers, queues, and backend access.
- Restrict direct database, credential, and Kubernetes access so it cannot bypass the API checks.
- Migrate existing installations without silently broadening access.

### Non goals

- The user-facing role model (role definitions and assignments). That is a separate design; this document assumes UCP already produces an authorization decision for a user's request and focuses on carrying and enforcing it internally.
- Human authentication beyond Kubernetes.
- Application-level authorization or replacing Kubernetes RBAC, Azure RBAC, or AWS IAM.
- Hard isolation from the host cluster administrator.
- Runtime isolation between applications that share an environment.

### User scenarios (optional)

#### User story 1

As a platform engineer, I want a compromised or buggy component to be unable to perform work no user authorized, even if it can open a network connection to another service.

#### User story 2

As a platform engineer, I want a deployment's follow-on work — child resources, recipes, controllers, and queued operations — to stay within exactly what the original request was allowed to do.

## User Experience (if applicable)

Application templates must move cluster-wide Kubernetes objects into a recipe registered to the environment (see [Components that run recipes](#components-that-run-recipes)). Operators configure service certificates, controller namespace mappings, and the recipe identity's Kubernetes permissions (see [Implementation Details](#implementation-details)).

## Design

### High Level Design

A user request enters through Kubernetes and UCP, which decides whether the user may perform the operation. This design begins where that decision ends: UCP records the decision as an **execution grant**, stored server-side as an execution record, and passes a reference to it inward. Every downstream component authenticates its caller and confirms that the requested work falls within the recorded approval before acting.

Two problems are addressed together:

- **Who is calling?** Each caller sends a ServiceAccount token over TLS, and callers verify the receiver's server certificate, instead of trusting caller-supplied identity headers.
- **Is this work approved?** Each follow-on request refers to an execution record that names the approved operations and targets, so a component never has to re-derive the user's permissions or take a service's word for it.

The external deployment engine must support this internal protocol before enforcement can be enabled.

### Architecture Diagram

UCP records a bounded execution grant, then checks every later resource request against that record:

```mermaid
sequenceDiagram
    participant UCP
    participant DE as Deployment engine
    participant RP as Resource provider

    UCP->>UCP: Authorize the user's request and write the execution record
    UCP->>DE: TLS + token + execution record reference
    DE->>UCP: Child resource request + record reference
    UCP->>UCP: Check caller, record, user permissions, and target scope
    UCP->>RP: TLS + token + authorization for this operation
    RP-->>UCP: Result or authorized async operation
    UCP-->>DE: Resource result
```

### Detailed Design

#### Verify callers and restrict component permissions

**Today.** When a user deploys, the Kubernetes API server authenticates the user and forwards the request to UCP through API aggregation. UCP terminates TLS but does not request or verify a client certificate from the API server, so it cannot cryptographically confirm that the caller is the aggregation proxy. Rather than trusting forwarded identity headers, UCP strips the `x-remote-user`, `x-remote-group`, and `x-remote-extra-*` headers from incoming requests. Calls between Radius services are not mutually authenticated: a service treats a request that reaches it as coming from a trusted peer, and a resource provider does not verify which component called it or whether the work was approved for a specific user.

**Proposed.** UCP verifies the Kubernetes API server's client certificate before trusting the user and group names in the forwarded headers, so an application cannot impersonate the user; the trusted certificate authority and proxy names come from Kubernetes's aggregation configuration. This is new behavior — it replaces today's header-stripping with authenticated proxy identity — and requires configuring client-certificate verification on the UCP endpoint that serves aggregated requests.

Calls between Radius services use ServiceAccount tokens for the caller and TLS server certificates for the receiver. No component, including UCP, uses a client certificate:

- **Caller identity.** Each Radius component already runs under its own service account (`ucp`, `applications-rp`, `dynamic-rp`, `controller`, `bicep-de`, and so on). Kubernetes mounts a short-lived token (10 minutes, refreshed by the kubelet) for each service the component calls, with that receiver's name as the token's audience, so a receiver cannot replay a token it was sent to another component. The caller sends it as `Authorization: Bearer <token>`. UCP sends tokens the same way when it calls providers and the deployment engine.
- **Verification.** The receiver checks the token offline against the cluster's service account signing keys, which it reads from the API server's OIDC discovery endpoint and caches. If the discovery document points to another host, the receiver reads the keys from the API server's `/openid/v1/jwks` instead and does not follow redirects, so its API server credentials are never sent elsewhere. It refetches them every 5 minutes, and also when it sees an unknown key ID (at most once every 30 seconds), so a signing key removed from the cluster stops being accepted at the next refresh, about 5 minutes later. If the keys cannot be refreshed for 15 minutes, the receiver rejects every request with `AuthorizationUnavailable` until a refresh succeeds, rather than trusting keys that may have been removed. It checks the issuer, its own audience, the expiry, the Radius namespace, and that the service account is in the fixed list, then maps it to the component's canonical `<service>.<namespace>.svc` name, so the rest of this design is unchanged. A missing or invalid token is rejected with `InvalidAuthenticationInfo`.
- **Server identity.** Each receiving service gets a server certificate from a cert-manager `Certificate` that the Helm chart declares for it (see [Issuing and protecting service identities](#issuing-and-protecting-service-identities)). The certificate carries exactly one URI SAN, the service account's SPIFFE ID, and no DNS names. Callers verify the chain against the Radius CA and check that the SPIFFE ID matches the service they meant to call, so a workload that intercepts traffic cannot collect tokens.

The canonical name is the component's identity wherever this design compares callers, including the record's `submitter` and each operation's `assignedComponent`. Services read identity only from the verified token. Identifying a component is not enough — the receiving service still checks what that component may do. The deployment engine, for example, can submit operations for an approved deployment but cannot assign itself an administrator role.

No identity may `create` `serviceaccounts/token` for Radius service accounts except the credential broker, which is limited by `resourceNames` to the application-template and recipe identities, and admission policy stops other pods from running as a Radius service account.

UCP makes the user-facing decision, so resource providers need only verify that an authorized caller sent the request and that the work was approved — not the user's original headers or role logic. Identity can travel with the approval for logging, but identity alone is not permission.

Serve Kubernetes-forwarded and internal requests on separate UCP endpoints so each applies the right authentication.

##### Options for component identity

How a component proves who it is drives the rest of the design. Five realistic options:

Every option needs a certificate authority for server certificates, because a token proves only the caller: without a verified server, a caller could hand its token to an impostor. Tokens remove client certificates, not the CA.

| Option                                        | How it works                                                                                                                                                                                                    | Trade-offs                                                                                                                                                                          |
|-----------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Projected ServiceAccount tokens + TokenReview | Each pod presents its short-lived, audience-bound Kubernetes ServiceAccount token; the receiver validates it through the Kubernetes `TokenReview` API.                                                          | Reuses identities Radius already has, but every validation depends on the API server being reachable and fast, it covers only HTTP calls, and server certificates are still needed. |
| Offline-verified tokens + SPIFFE server certs | Receivers verify audience-bound ServiceAccount tokens against cached signing keys. cert-manager issues each receiving service a server certificate with its SPIFFE ID, from a `Certificate` the chart declares. | No client certificates and no per-call API server dependency. No Radius workload requests certificates, so none needs certificate-request permissions.                              |
| cert-manager-issued X.509 (mTLS)              | An in-cluster certificate authority (for example cert-manager) issues one certificate per service with the service identity in the certificate. Services present it on every mTLS connection.                   | Standard mTLS that verifies **offline** against the CA and also protects non-HTTP paths; Radius must run and rotate a CA.                                                           |
| SPIFFE/SPIRE workload identity                | SPIRE attests each workload and issues a short-lived SPIFFE identity (X.509 or JWT).                                                                                                                            | Purpose-built for workload identity and portable across clusters and clouds, but adds a component to operate.                                                                       |
| Service-mesh mTLS (Istio, Linkerd)            | A sidecar mesh transparently establishes mTLS between pods.                                                                                                                                                     | No application code change, but forces a mesh dependency on every Radius install and still needs an application-level authorization check on top.                                   |

**Recommendation:** use ServiceAccount tokens for every caller, verified offline, and one cert-manager server certificate per receiving service with its SPIFFE ID. It needs no client certificates, no per-call dependency on the Kubernetes API server, and — unlike a service mesh — does not impose a mesh on users. Name **SPIFFE/SPIRE** as the growth path if Radius's own components are hosted across multiple clusters or clouds and must attest each other's identity across that boundary — not merely deploying to remote targets. Do not mandate a service mesh, but let installations that already enforce mTLS with their own network stack use it instead (see [Using the customer's own network encryption](#using-the-customers-own-network-encryption)).

##### Issuing and protecting service identities

Today cert-manager issues only the internal mTLS certificates, and only when the authorization mode is not `off`. The Helm chart still generates UCP's API server certificate itself (`genCA` and `genSignedCert`), with its own CA, a 10-year lifetime, no rotation, and the key stored in a Kubernetes Secret. This design makes [cert-manager](https://cert-manager.io), the CNCF certificate management project for Kubernetes, **the default certificate issuer** for Radius installations, so that every service gets its own certificate from the selected CA and certificates rotate automatically.

Server certificates come from one cert-manager `Certificate` per receiving service (`ucp`, `applications-rp`, and `dynamic-rp`), declared by the Helm chart and issued by the internal issuer `radius-ca-issuer`. Each has one URI SAN, the service account's SPIFFE ID `spiffe://<trust domain>/ns/<radius-namespace>/sa/<service>`, no DNS names, and server-auth usage only. Keys are ECDSA P-256 and replaced on every renewal (`rotationPolicy: Always`). cert-manager stores the certificate and key in a Secret named `<service>-spiffe`, and the service's pod mounts only its own Secret read-only. cert-manager creates the `CertificateRequest`, not the receiver. This layer removes the earlier receiver grant and adds no `CertificateRequest` permission. UCP's aggregated API certificate stays an ordinary cert-manager `Certificate` for `ucp.<radius-namespace>.svc`, because the Kubernetes API server checks it by DNS name. Its CA follows the selected certificate mode (see [Kubernetes API server trust](#kubernetes-api-server-trust)).

**Per-service Secrets, not per-pod keys.** Read access to Secrets in the Radius namespace, or permission to create `CertificateRequest` objects there, is equivalent to holding every Radius identity: a Secret reader can take any service's key, and a requester can ask the internal issuer for any SPIFFE ID. Today `bicep-de` still has a `cluster-admin` binding, and UCP and both resource providers still have cluster-wide Secret access. Later isolation work must narrow those permissions so that only cert-manager can request certificates there and components can access only named Secrets (`resourceNames`). Generating keys inside each pod, for example with cert-manager's [csi-driver-spiffe](https://cert-manager.io/docs/usage/csi-driver-spiffe/), was considered and rejected:

- It protects only against someone who can read Secrets in the Radius namespace but cannot create pods there. In `selfSigned` and `caSecret` modes, the CA key Secret `radius-ca` is in that same namespace, so such a reader can already sign any identity. Anyone who can create pods in the namespace can run as a Radius service account and defeat either design.
- csi-driver-spiffe requests certificates with the workload's own identity, so every Radius ServiceAccount needs `create` on `certificaterequests` (as in its [example application](https://github.com/cert-manager/csi-driver-spiffe/blob/main/deploy/example/example-app.yaml)). A compromised component could then ask any issuer in the namespace that cert-manager's default approver approves for a certificate, including UCP's aggregated API issuer. Closing that requires request-aware admission that must be active on every API server before the permission is usable, which a Helm install cannot guarantee on clusters with several API servers.
- Projects that keep keys inside each pod, such as Istio, Linkerd, and Dapr, run their own CA service to do it. Control-plane projects that use cert-manager, such as Knative, Crossplane, and KEDA, keep each service's certificate in a Secret, as this design does.

Radius leaves cert-manager's `approveSignerNames` unchanged. The default approver may approve requests to the Radius issuers; removing the receiver grant avoids adding a new issuance path rather than closing pre-existing ones. Per-pod keys remain a future option through Kubernetes pod certificates once Radius supports only Kubernetes 1.37 or later (see [Open Questions](#open-questions)).

cert-manager is needed only on the cluster that runs the Radius control plane, not on remote target clusters. A cluster runs one cert-manager, shared by all workloads, so Radius uses an existing installation rather than adding a second one:

| Cluster state                       | Radius behavior                                                                                                                                                                                                                                         |
|-------------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| No cert-manager                     | `rad install` installs a pinned, supported version and upgrades it with Radius, as Cluster API's `clusterctl init` does. The Radius Helm chart does not bundle cert-manager, because it installs cluster-wide resources that other workloads may share. |
| cert-manager at a supported version | Radius uses it and adds the configured issuers, UCP's `Certificate`, and the per-service server `Certificate` objects. Its approval settings are left unchanged. The user remains responsible for upgrading cert-manager.                               |
| cert-manager older than the minimum | Installation stops and reports the minimum version. Radius does not upgrade a cert-manager it did not install.                                                                                                                                          |

Radius services read their certificate, key, and CA bundle from mounted files and reload them when they change, so they do not depend on cert-manager directly. Each receiver mounts the `tls.crt` and `tls.key` items of its `<service>-spiffe` Secret at `/var/run/radius/spiffe`; the chart mounts these today, and Radius pods wait for their Secrets to exist before they start. The CA bundle comes separately: services mount only the `ca.crt` item of the `radius-ca` Secret at `/var/run/radius/ca`, and the CA private key is not mounted. The kubelet replaces a Secret volume's files atomically after cert-manager renews the Secret, and services poll the files, so a renewed certificate is served without a restart. The CA mount and the services that read and reload these files arrive with the change that switches internal calls to tokens; until then, services use the existing `<component>-mtls` Secrets.

##### Certificate options

Operators choose where the signing CA comes from with the Helm value `global.rbac.certificates.mode` or the matching `rad install` flags (see [CLI Design](#cli-design-if-applicable)). The choice applies to internal server certificates and UCP's aggregated API certificate:

| Mode                   | Who signs the service certificates                                                                                | When to use it                                                                |
|------------------------|-------------------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------|
| `selfSigned` (default) | Radius-managed CAs: one for internal SPIFFE certificates and a separate one for UCP's aggregated API certificate. | Development, testing, and production without a corporate PKI requirement.     |
| `caSecret`             | A CA certificate and key the operator provides, usually an intermediate signed by the organization's root CA.     | **Recommended for production.** Certificates chain to the organization's PKI. |
| `issuerRef`            | An existing cert-manager `Issuer` or `ClusterIssuer`, such as Vault, AWS Private CA, or Azure Key Vault.          | The CA key must stay in an external service or HSM.                           |

`selfSigned` is not weaker than the other modes: its CAs are scoped to Radius's internal calls and Kubernetes API aggregation, and their keys are protected like any other CA keys. Production teams usually pick another mode because their policy requires certificates to chain to the organization's PKI, or the CA key to be held in an HSM. Radius-owned CAs are the default, not a requirement when the operator supplies a suitable CA or issuer. Installation fails with an actionable diagnostic if that configuration cannot issue a required identity; it does not silently substitute a Radius-owned CA.

**`caSecret`, bring your own signed CA.** The operator creates a `kubernetes.io/tls` Secret in the Radius namespace whose `tls.crt` holds the CA certificate (followed by its chain) and `tls.key` its private key. Separate namespaced cert-manager `CA` issuers use this Secret for internal SPIFFE certificates and UCP's aggregated API certificate. cert-manager handles requests for both issuers without a new grant to any Radius component. Requirements:

- The certificate is a CA (`basicConstraints: CA:TRUE`), should use `pathLenConstraint: 0`, and should carry name constraints permitting the Radius SPIFFE trust domain and the DNS identity `ucp.<radius-namespace>.svc`. With external transport, only the DNS identity is required. X.509 verification checks every SAN against these constraints. Tests verify both certificate profiles against a CA with these constraints.
- Receivers trust this CA, not the organization root, so a certificate that some other team obtains from the organization root is not accepted as a Radius service.
- The operator owns the CA's renewal. Radius logs a warning and raises an alert 30 days before it expires. Rotate through the coordinated [`rad upgrade kubernetes` procedure](#rotating-the-ca), not by overwriting the active CA Secret; changing it before new trust is loaded can cause TLS failures.

**`issuerRef`.** The provided issuer supplies both certificate profiles: SPIFFE URI SANs for internal servers and `ucp.<radius-namespace>.svc` for the aggregated API. For example, a Vault issuer needs policies covering both identities; ACME issuers cannot issue the SPIFFE profile. With external transport, only the aggregated API profile is required. The issuer is usually shared with other namespaces, so the operator's approval policy must allow Radius SPIFFE IDs and UCP's DNS name only for requests from the Radius namespace; otherwise another namespace that can request from the same issuer could obtain a Radius identity. Installation documentation states this requirement. This mode is an accepted trade-off: the CA key stays off the cluster, but service keys are still stored in Secrets in the Radius namespace, so someone who can read those Secrets can impersonate a service until the copied certificate's `NotAfter`. Radius requests 24 hours, but the issuer can return a longer lifetime, renewing the Secret does not invalidate a copied certificate and key, and callers do not enforce a shorter limit.

The current token stack implements `selfSigned` only; `caSecret` and `issuerRef` remain follow-up implementation work. Their required behavior includes UCP's aggregated API certificate, not just internal certificates.

##### Key algorithm and lifetime

These are fixed, not settings:

- **Key.** Radius generates every service key as ECDSA P-256 in the modes where it issues certificates (`selfSigned`, `caSecret`, `issuerRef`). It is fast, small, and supported by every TLS stack Radius uses.
- **Lifetime.** Radius requests 24-hour certificates with a fixed `renewBefore` of 8 hours, so a 24-hour certificate renews at two-thirds of its lifetime. Short lifetimes limit how long a stolen key works, because Radius relies on expiry rather than revocation lists. If an `issuerRef` issuer returns a different lifetime, the 8-hour window stays fixed: a 12-hour certificate renews after 4 hours, and cert-manager falls back to two-thirds of the issued lifetime only when that lifetime is 8 hours or less. Renewing proportionally to the issued lifetime would need a later change.
- **What receivers accept.** An organization's CA is often RSA, which Radius does not control. So in every mode receivers accept ECDSA P-256 or P-384 and RSA 2048 bits or larger, and reject anything else. `rad install` applies the same check to `--ca-cert`.
- **FIPS.** The fixed key and every accepted key above are FIPS-approved, so a later FIPS mode for Radius needs no certificate changes. FIPS mode itself is out of scope for this design.

##### Kubernetes API server trust

The Kubernetes API server is also a client of UCP. It forwards `rad` and `kubectl` requests to UCP through the `APIService` `v1alpha3.api.ucp.dev`, and it checks UCP's certificate against that APIService's `caBundle`. Today the Helm chart generates a separate `ucp-ca` (10 years, never rotated) for this. If `caBundle` does not hold the CA that signed UCP's current certificate, the APIService becomes unavailable and every `rad` command fails.

In `selfSigned` mode, UCP's certificate comes from a separate Radius-managed API server CA through a namespaced `Issuer`. In `caSecret` or `issuerRef` mode, it comes from the operator's configured CA or issuer. The APIService's `caBundle` trusts the corresponding CA for `ucp.<radius-namespace>.svc`. Internal clients still require an exact SPIFFE identity, even when both certificate profiles share a CA. A component that obtained a certificate for UCP's DNS name could impersonate UCP to the API server; CA ownership or separation alone does not prevent this.

cert-manager's default approver does not check requester identity or SAN ownership, so whoever can create a `CertificateRequest` in the Radius namespace can obtain any certificate a Radius issuer signs, including UCP's DNS identity. Neither plain Helm nor `rad` needs an admission policy to guard a new receiver grant: neither adds that grant. Full component isolation still requires narrowing the existing permissions described under [Issuing and protecting service identities](#issuing-and-protecting-service-identities). The `issuerRef` mode also requires the namespace restriction described under [Certificate options](#certificate-options).

`caBundle` must follow the API server CA:

| When                                  | What changes                                                                                                       |
|---------------------------------------|--------------------------------------------------------------------------------------------------------------------|
| Fresh install                         | The chart stops generating `ucp-ca`. `caBundle` holds the API server CA from the start.                            |
| Upgrade                               | `caBundle` moves from `ucp-ca` to the API server CA. It holds both until UCP serves a certificate from the new CA. |
| CA renewal or certificate-mode switch | If UCP's signing CA changes, `caBundle` holds the old and new CA until UCP serves the replacement certificate.     |

Changing only the internal CA leaves `caBundle` unchanged; changing a shared operator CA or the issuer of UCP's certificate updates it. The chart annotates the APIService with `cert-manager.io/inject-ca-from-secret: <radius-namespace>/radius-apiserver-trust`. This separate trust-bundle Secret contains only public CA certificates in `ca.crt` and carries `cert-manager.io/allow-direct-injection: "true"`.

The trust bundle contains only the selected API server CA, plus the old selected CA during rotation. In `caSecret` mode, this is the provided signing CA certificate, not its ancestor chain or the organization root. Do not copy `ucp-cert`'s `ca.crt`: cert-manager may populate it with the organization root when the signing chain includes that root, allowing certificates from sibling CAs. For an external issuer, the operator supplies the intended trust anchors separately from the issued certificate chain.

Rotation updates this trust-bundle Secret and explicitly reconciles the APIService `caBundle` to the intended CA set, including removal of retired CAs. Overlapping trust remains until UCP has switched certificates; CA injection alone does not coordinate that transition. Any admission webhook Radius adds later follows the same rule.

This applies only to the API server's trust in UCP. UCP's check that a request came from the API server uses the cluster's front-proxy CA, which belongs to Kubernetes and is not changed by these modes.

Server certificates are only as strong as the rule that one service cannot obtain another's. With cert-manager, anyone who can create a `Certificate` or `CertificateRequest` for a Radius issuer, or read the Secret that holds a service's key, can act as that service. The design therefore requires:

| Concern                       | Requirement                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
|-------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| A dedicated issuer            | A Radius-only `Issuer` in the Radius namespace, not a cluster-wide `ClusterIssuer` shared with other workloads, in `selfSigned` and `caSecret` modes, and a separate namespaced API server issuer for UCP's aggregated API certificate. Receivers trust only the configured CA for internal calls.                                                                                                                                                                                                                                                                   |
| Who can request a certificate | Only cert-manager, for the `Certificate` objects the Helm chart declares. No Radius component may create or update `Certificate`, `CertificateRequest`, or `Issuer` objects. A shared external issuer must restrict Radius identities to requests from the Radius namespace.                                                                                                                                                                                                                                                                                         |
| Where private keys live       | Each receiver's server key is stored in its `<service>-spiffe` Secret, and UCP's aggregated API key in its own Secret. Each pod mounts only its own Secret. No Radius component may read Secrets in the Radius namespace except named ones through `resourceNames`, and none may read another service's key. Application pods may not reference these Secrets (see [Admission controls for application workloads](#admission-controls-for-application-workloads)).                                                                                                   |
| Which identities are valid    | A caller accepts only a server certificate from the configured CA (the Radius CA, the provided CA in `caSecret` mode, or the CA bundle the operator sets in `issuerRef` mode) whose only SAN is the SPIFFE ID of the service it meant to call. A certificate with no SAN, more than one SAN, or a different SPIFFE ID is rejected, even if the chain is valid. This check is what stops other workloads when the CA is shared.                                                                                                                                       |
| Rotating the CA               | `rad upgrade kubernetes` publishes the new CA, reissues every service certificate, and only then removes the old CA, as described in [Rotating the CA](#rotating-the-ca). Switching modes on an existing installation, such as `selfSigned` to `caSecret`, is a CA rotation and uses the same steps.                                                                                                                                                                                                                                                                 |
| CA compromise                 | Treat as a full incident: replace the CA as above, reissue all certificates, and revoke all active execution records, because a stolen CA key could have been used to impersonate any receiver and collect tokens to replay as any `submitter` or `assignedComponent`. Recovery uses the rotation steps below but removes the old CA immediately instead of waiting for certificates to be reissued, accepting a short outage until every component has a new certificate. In `caSecret` mode the operator also revokes the intermediate with the organization's CA. |

These are target requirements. The chart's own server-certificate changes meet them, but the existing `bicep-de` `cluster-admin` binding (dropped in Enforce when the engine uses the credential broker) and the cluster-wide Secret access of UCP and the resource providers do not, until the isolation work under [Permissions outside the HTTP API](#permissions-outside-the-http-api) narrows them.

##### Rotating the CA

Updating a CA issuer's Secret does not reissue the certificates it signed, and CA injection alone does not coordinate certificate replacement with overlapping trust. `rad upgrade kubernetes` therefore runs the rotation itself. It is triggered by a new `--ca-cert`/`--ca-key` or `--ca-secret`, a mode switch, or, in `selfSigned` mode, by `rad upgrade kubernetes --rotate-ca`.

Stage the replacement CA without changing active issuance. Supply new certificate/key files to `rad upgrade`, or create a separate Secret and pass its name with `--ca-secret`. Secrets need not be immutable, but out-of-band changes to an active signing Secret can cause outages. For `issuerRef`, the operator must coordinate the external issuer's CA change with the same trust-before-issuance sequence:

1. **Publish new trust.** Add the new CA to each affected component trust bundle, keeping the old CA. If UCP's aggregated API certificate also changes CA, publish overlapping trust in the APIService `caBundle`; otherwise leave it unchanged.
2. **Wait for components to load it.** Each component reports the CA fingerprints it currently trusts. `rad` waits until every pod trusts the new CA, then continues.
3. **Switch issuance and reissue.** Update each affected issuer and have cert-manager reissue every server certificate; services load the new files without a restart. Reissue UCP's aggregated API certificate if its issuer changes. Wait until the affected endpoints serve certificates signed by the new CA and the APIService is available.
4. **Retire old trust.** Remove the old CA from the affected component trust bundles and APIService `caBundle` explicitly, rather than waiting for it to expire.

Each step is idempotent, so rerunning `rad upgrade kubernetes` after an interruption resumes the rotation. For a compromised CA, step 4 runs immediately after step 1, as described under CA compromise.

##### Using the customer's own network encryption

Some organizations already encrypt and authenticate all traffic between pods with their own network stack and do not want Radius to add a second layer. Examples include a service mesh such as Istio (sidecar or ambient) or Linkerd, Cilium's mutual authentication or WireGuard encryption, and Azure networking features that encrypt pod-to-pod traffic. These installations turn off Radius-managed TLS and server certificates with `rad install kubernetes --tls-provider external` (Helm: `global.rbac.tls.provider=external`). The default stays `radius`.

Radius does not depend on any particular stack. It needs two things, and gets them separately:

| Need                                | Where it comes from in `external` mode                                                                                                                        |
|-------------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Encryption and integrity in transit | The customer's network stack. Radius sends plain HTTP inside the cluster and relies on the stack to protect it.                                               |
| Which component called              | A projected Kubernetes ServiceAccount token that each component sends with every internal request. This works on any stack, including ones that only encrypt. |

Radius does not read identity from mesh-specific headers such as Istio's `X-Forwarded-Client-Cert`, because each stack passes identity differently and many, such as Istio ambient mode or WireGuard encryption, pass none.

In `external` mode:

- **Identity.** The same tokens and checks as in `radius` mode (see [Verify callers](#verify-callers-and-restrict-component-permissions)).
- **Trust.** The customer's network stack, rather than Radius server certificates, is trusted to protect tokens in transit. The chart creates no per-service server certificates.
- **The operator owns encryption.** Radius cannot confirm that an arbitrary stack encrypts every connection, so choosing `external` is the operator's statement that it does. `rad install` prints a warning saying so, and the operator must also cover Radius's connections to storage and queues. The operator must enroll the Radius namespace in their stack; Radius user documentation explains how for common stacks such as Istio and Linkerd.
- **UCP's aggregated API port is unchanged.** The Kubernetes API server calls it directly, and the customer's stack cannot protect that call: the API server runs outside the pod network on managed clusters and is not enrolled in a mesh on others, and Kubernetes API aggregation requires TLS checked against `caBundle`. So UCP keeps its cert-manager certificate from the API server CA (see [Kubernetes API server trust](#kubernetes-api-server-trust)). It is the only certificate Radius manages in this mode.
- **Switching** between `radius` and `external` restarts all Radius components together, because callers and receivers must use the same mode.

#### Keep deployment authority limited

Checking the initial request is not enough: as the deployment engine creates the application's resources, its follow-on requests must stay within what the user was allowed to deploy. UCP records that approval as an **execution record** — a permission record for one deployment, not a new role. It names the user, the applications and target environments the deployment touches (zero or more of each, each checked on its own), the exact approved template and recipe versions, permitted operations and targets, the component allowed to submit follow-on requests, and a status.

The deployment proceeds as follows:

1. UCP authorizes the user's request, writes the execution record, and sends the deployment engine a reference to it with the deployment.
2. The engine asks UCP to create a resource and includes the record reference.
3. UCP verifies that the caller is the engine, that the record is open and covers this operation, and that the user still has permission for it. An attempt to target a different environment, such as production, is rejected.
4. UCP forwards the approved operation to the resource provider, which verifies that UCP is the caller before doing the work.

The engine cannot enlarge the grant; nested deployments, retries, and cleanup deletions all stay within the same limits. Recipes add one distinction: a user may request a database without permission to create cloud infrastructure directly. The platform team authorizes the recipe to provision it using the registered cloud credential and the recipe's Kubernetes identity, but only for that recipe's approved inputs and targets — the user cannot substitute an arbitrary template.

##### Options for the execution grant format

The grant must let a receiver confirm approval without trusting an editable header. Three realistic formats:

| Option                                   | How it works                                                                                                                                                                                                                                                                                         | Trade-offs                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
|------------------------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Execution record referenced by ID        | UCP stores the approval as a server-side record and gives callers only its record ID. UCP checks the record for requests it routes, asynchronous workers read it from the store before each step, and the credential broker checks it before issuing a cloud token.                                  | One mechanism for synchronous and asynchronous work, and revocation takes effect on the next check. Approval checks depend on UCP and its store being available. The record is only as trustworthy as the store: a component that can write to the store can forge an approval, so this option requires store write isolation (the data-access service) to be complete. That write access is already an attack point today, so this option adds no new one. It also avoids the new risks of a signing key, bearer tokens, and delayed revocation. |
| Signed JWT (JWS) with a record for async | UCP signs a short-lived token naming the user, application, environment, allowed actions and targets, audience service, operation, expiry, and a unique ID (`jti`). Receivers verify it offline. Asynchronous work falls back to a server-side record keyed by the `jti`, because the token expires. | Receivers can check approval without UCP, but it needs two mechanisms, signing-key rotation, and rules to tell retries from replays. Revoking before expiry relies on short lifetimes.                                                                                                                                                                                                                                                                                                                                                            |
| Macaroons                                | A bearer token with caveats that any holder can **narrow** without contacting UCP, so the engine can derive a tighter grant for a child deployment itself.                                                                                                                                           | Delegation and attenuation are built in, but the format is less familiar, has fewer mature libraries, and lets holders other than UCP decide what a child grant allows.                                                                                                                                                                                                                                                                                                                                                                           |

**Recommendation:** make the **execution record** the only authority, referenced by its record ID on a token-authenticated call, and the operation ID of the current unit of work. This choice fits how requests already move through Radius:

- **Radius resource requests** from the deployment engine already go through UCP, so UCP checks the record before forwarding with no extra network call. Resource providers only need to confirm from the token that UCP is the caller.
- **Asynchronous workers** already read and write operation state in the store on every step, so checking the record adds one read, not a call to UCP.
- **Cloud resources in a template** take two paths. AWS resources go through UCP's AWS plane, which calls AWS Cloud Control. UCP checks the record, then gets a token from the credential broker instead of using the registered credential directly. Azure resources go from the deployment engine directly to Azure Resource Manager, and the credential broker checks the record before it issues a token. That Azure token carries the full permissions of the environment's credential, not only the record's routes, so the only Radius control on those direct calls is that the token is issued for an approved, leased execution; routing them through UCP's Azure proxy is follow-up [#14059](https://github.com/radius-project/radius/issues/14059). Preflight happens before any lease, so the engine has no Azure token then. Once UCP has authorized the caller, it reads the subscription and resource group the deployment names, and any further pair the engine's preflight asks for, with its registered Azure credential, and sends that metadata, and nothing else, in an `X-Radius-Azure-Metadata` header on its own preflight call, which UCP strips from every inbound request. In both cases the cloud provider enforces the registered credential's permissions on each call. Cloud routes aren't limited to the environment's Azure subscription and resource group or its AWS account and region; a template can reach other scopes, including through `scope()`, as far as the environment's credential allows, as it can when enforcement is off. The environment must still declare each cloud's provider. A token already issued stays valid until it expires, so its lifetime sets how quickly a revocation reaches cloud calls.

> [!IMPORTANT]
> The execution record is only as trustworthy as the store that holds it. Any component that can write to that store could forge an approval, so only UCP may create, update, or close records. Store write isolation — the data-access service described under [Permissions outside the HTTP API](#permissions-outside-the-http-api) — is a required part of this design. Components already have this write access today, so the record does not add an attack point; store isolation closes it.

The record names the component allowed to submit requests under it (`submitter`, usually the deployment engine), and each operation names the component UCP routed it to (`assignedComponent`). Checks compare those names with the caller's verified token, so a record ID or operation ID that leaks is not usable by another component. For nested deployments, the engine asks UCP to record a narrower child approval rather than deriving one itself, so UCP stays the single authority on what each grant permits.

**Where checks happen and how quickly a revocation applies.** Only UCP decides whether the user still has permission for an operation, because only UCP holds the user's authorization. Other components check only the record and operation: that both are open, and that the caller is the component named on them. When a user loses permission, UCP marks the affected execution records as revoked. The maximum delay depends on the path:

| Path                                                   | Where the check happens                                                                                                             | Maximum revocation delay                                                                                                                                                                                              |
|--------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Radius requests routed through UCP                     | UCP checks the user's permissions and the record on every request.                                                                  | None. The next request is checked against the user's current permissions.                                                                                                                                             |
| Asynchronous worker steps                              | The worker checks the record's status before each step.                                                                             | The time UCP takes to mark affected records as revoked. The next step sees the revoked status.                                                                                                                        |
| Direct cloud or Kubernetes calls with a brokered token | The broker checks the record before issuing a token, and the cloud provider or Kubernetes API server checks the token on each call. | The token's lifetime at most: as short as 15 minutes on AWS, typically about an hour on Azure, and as short as 10 minutes for a Kubernetes `TokenRequest` token. This is the only path where a revocation is delayed. |

**Approval identity and operation identity.** The design uses two identifiers, and they are never interchangeable:

- The **record ID** identifies an approval: one per approved deployment, plus one for each narrower approval UCP records for a nested deployment. Only UCP writes the execution record. Its status moves from active to closed or revoked, and both are final. Each record also has a hard expiry (`expiresAt`) that UCP sets when it creates the record and never extends, so no record can stay active indefinitely. UCP normally closes the record when the deployment finishes; the hard expiry is a backstop if a deployment hangs or UCP fails to close it, and a deployment that runs past it fails with `ExecutionRecordNotActive`. The deployment engine cannot request a new record, because that would let it extend its own approval; the user reruns `rad deploy`, which creates a new record after UCP rechecks their permissions. Rerunning is safe because resource operations are idempotent PUTs to the desired state: resources that already exist are updated rather than duplicated. Once the record expires the credential broker stops issuing cloud and Kubernetes tokens: on AWS each token also ends by `expiresAt`, but on Azure, where Entra sets the token lifetime, a token issued shortly before expiry can outlive the record. Revocation or expiry stops new steps without undoing completed cloud changes, and cancellation and cleanup use narrowly limited permissions.
- The **operation ID** identifies one unit of work under a record, such as a resource operation or a queued step. Radius already assigns an operation ID to each asynchronous operation. Each operation belongs to exactly one record. Its status moves from queued to running to succeeded, failed, or cancelled, and the last three are final.

Three rules follow from this split:

1. **A retry is the same operation.** Retrying or redelivering a step reuses its operation ID, so it resolves to the same stored operation and its existing status. A retry never creates a new operation or a new record.
2. **A unique ID does not prevent duplicate execution; the claim does.** Before running a step, a worker claims the operation by changing its status to running with a conditional write, using the store's existing ETag-based concurrency control. If another worker already claimed it, the write fails and the worker stops. Handlers must still be idempotent, because a worker can crash after changing cloud state but before recording the result.
3. **Nothing is renewed or reopened.** Records and operations have no renewal. A closed or revoked record, and a succeeded, failed, or cancelled operation, never return to an active state. Work after a revocation or cancellation needs a new approval from UCP, which creates a new record ID. A worker may extend the lease on a queue message it is running, which the queue already supports, but that only prevents redelivery; it does not extend the approval or revive a finished operation.

For asynchronous work, the queue message carries the record ID, the operation ID, and a hash of the approved inputs. The worker checks both statuses before each step, which is how it separates a retry from a duplicate or a replay. The table below lists what the worker may find when it picks up a message and what it does in each case: only a first delivery or a genuine retry runs the step, a duplicate returns the stored result, and everything else is rejected.

| State found by the worker                                                                                         | Meaning                                                          | Worker action                                              |
|-------------------------------------------------------------------------------------------------------------------|------------------------------------------------------------------|------------------------------------------------------------|
| Record closed, revoked, or past `expiresAt`, operation cancelled, or queue-wait limit passed                      | The approval or the work is no longer valid.                     | Reject without running.                                    |
| Operation succeeded or failed                                                                                     | Duplicate delivery or a late resend.                             | Return the stored result without running the step again.   |
| Operation running and its lease still held                                                                        | Another worker is running this step.                             | Stop without running.                                      |
| Operation queued, or running with an expired lease                                                                | First delivery, or a previous attempt crashed or lost its lease. | Claim the operation with a conditional write, then run it. |
| Unknown record or operation ID, operation not under that record, wrong assigned component, or input hash mismatch | A forged, altered, or misdirected message.                       | Reject.                                                    |

#### Permissions per component

Each component gets two kinds of permission, and they are chosen differently:

- **Standing permissions** are fixed per component and describe which parts of the Radius control plane it may call: which UCP routes, resource types, operations, and backends. They do not change between deployments, so they form a short list that can be reviewed with each release.
- **Per-deployment permissions** come from the execution grant and describe what one deployment may create or change. They vary with every request and are never written into a component's standing list.

A request succeeds only when both allow it: the caller's standing permissions allow the call, and the grant covers the target.

UCP enforces the route-level part of these standing permissions with a static allow list in [`components.go`](../../../pkg/ucp/authorization/components.go). The list reflects the routes each component calls today, so it is broader than the table below. It narrows as grants and execution records replace direct calls.

| Component                                  | Standing permissions                                                                                                                                                                               | Not permitted                                                                                   |
|--------------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------|
| UCP                                        | Authorize user requests, issue and validate grants, route operations to resource providers, and manage its own plane and resource-group records.                                                   | Do resource provider work itself or use cloud credentials directly.                             |
| Deployment engine                          | Submit resource operations to UCP that reference a grant, read their results, and apply Kubernetes resources with a broker-issued token for that step's identity (application template or recipe). | Call resource providers directly, assign roles, or access state stores or credentials directly. |
| Applications RP                            | Handle operations on its own resource types when UCP forwards them, and read and write its own records.                                                                                            | Handle other providers' resource types or issue grants.                                         |
| Dynamic RP and portable resource providers | Handle operations on the resource types registered to them, and run the approved recipe using a credential the broker issued.                                                                      | Choose their own cloud credentials or create resources outside the grant's environment scope.   |
| Controller                                 | Reconcile Radius objects in each namespace by submitting operations to UCP on behalf of that namespace.                                                                                            | Target resource groups or environments outside the namespace's administrator mapping.           |
| Asynchronous workers                       | Run the queued operation types assigned to them after re-validating the execution record.                                                                                                          | Run other operation types, or run a step whose execution record is missing or closed.           |
| UCP initializer                            | Write built-in resource definitions at startup under a dedicated administrative permission.                                                                                                        | Run after startup or serve requests.                                                            |

##### Components that run recipes

Dynamic RP and the portable resource providers are the hard case. The platform team chooses each recipe template, and a template can create almost any cloud or Kubernetes resource. A per-provider list of allowed resource types would either be too broad to mean anything or would break legitimate recipes. So the design does not limit what a recipe creates with a per-component list. It uses three limits the platform team already controls:

1. **Which recipe runs.** The recipe pack registered to the environment decides which template fulfills a resource type. The grant fixes the approved recipe and inputs, so neither a user nor a compromised provider can swap in a different template.
2. **Where resources can be created.** The grant names the target environment, and the environment defines the Kubernetes namespace, and UCP rejects Kubernetes requests outside it. AWS deployments may target other accounts and regions, and Azure deployments other subscriptions and resource groups; the registered cloud credential's permissions decide which ones they can reach.
3. **What the identity allows.** The credential broker issues short-lived tokens from the registered cloud credential, for any AWS account and region or Azure subscription and resource group the credential can access. The cloud RBAC or IAM permissions on that credential set the upper limit on which resource types can be created. On Kubernetes, the RBAC bound to the recipe identity sets the same limit. The platform team sets these limits when it registers the credential and binds the recipe identity, as it would for any automation identity.

The provider's standing permission is "run the approved recipe for a granted deployment with a credential the broker issued." What that recipe can create depends on the environment's scope, the registered credential's cloud permissions, and the recipe identity's Kubernetes RBAC. The platform team reviews those limits; Radius does not maintain a list for each service. Platform teams that want a tighter limit can restrict the credential's cloud role or the recipe identity's RBAC to specific resource types.

Most deployments touch only a single namespace, but some need cluster-wide Kubernetes objects such as custom resource definitions. Resources in a developer's application template, including those created through the Bicep Kubernetes extension, run under a Kubernetes identity limited to the target namespace. Cluster-wide objects come only from recipes registered to the environment, which run under a separate Kubernetes identity; the execution record's pinned recipe decides which identity a step uses, and the credential broker issues a short-lived token for only that identity. The platform team's RBAC binding for the recipe identity on the target cluster sets the limit on what recipes can create. It defaults to broad access so existing recipes keep working, and platform teams can narrow it to the kinds their recipes need.

Each environment has its own application-template identity, so one environment's token cannot write to another environment's namespaces. UCP creates a ServiceAccount for the environment in a dedicated Radius namespace and binds it only in namespaces the environment owns. When Applications RP creates a namespace for an environment or application, including one named by the `kubernetesNamespace` extension, it records the owning environment and the namespace's UID. UCP binds only namespaces whose record matches. After the environment is deleted, a periodic UCP sweep removes the ServiceAccount and its bindings, so removal is eventual rather than immediate, and the broker refuses tokens for an environment that no longer exists. Naming a namespace does not grant access to it. The recipe identity stays shared. With a remote target cluster, UCP also creates and validates environment and application namespaces on the target for Applications RP, which has no target credentials, and keeps the template ServiceAccounts there.

> [!IMPORTANT]
> **Administrator action required.** An environment or application that targets an existing namespace that Radius did not create for that environment, including an existing environment namespace such as `default`, fails with a Kubernetes `Forbidden` error until a cluster administrator creates a RoleBinding in that namespace from the application-template ClusterRole to the environment's template ServiceAccount. Flux and Argo CD use the same model.

#### Controllers and asynchronous work

Today, the controller can deploy to any resource group named in a `DeploymentTemplate`'s `spec.providerConfig`. This design gives each namespace a Radius principal whose authority is an administrator-owned namespace mapping (`global.rbac.namespaceMappings`) listing its allowed resource groups and environments. UCP checks the mapping before approving work; the controller checks the source object's ID and ownership. Existing installations must add mappings before enforcement. User-facing role assignments are never required; when user RBAC is enabled they may only narrow the mapping (see [Controllers and GitOps](./2026-10-built-in-rbac-design.md#controllers-and-gitops)).

##### Controller authority

Controller objects (`DeploymentTemplate` and `DeploymentResource` in `pkg/controller/reconciler`) do not come from a request UCP approved, and templates created through GitOps are written by the Flux controller or another tool's service account, not by the user. The controller also calls UCP today without credentials (`AnonymousCredential`). The design therefore bases controller authority on the namespace, not on the person who created the object:

- **Where authority comes from.** Kubernetes RBAC decides who may create Radius objects in a namespace. The administrator's namespace mapping decides what that namespace may target. Together they are the approval. Narrowing is intended behavior and not yet wired: when user RBAC is enabled, the namespace principal's role assignments may narrow the mapping but never widen it. Today the UCP controller host supplies no user-policy overlay, so the mapping alone is the controller's authority.
- **How it becomes a record.** The controller authenticates to UCP with its own ServiceAccount token. For each reconcile, UCP creates an execution record with the controller as `submitter`, the namespace principal as `subject` (for example `{type: workload, issuer: radius-controller, subject: team-a}`), and `actions` and `targets` set to the approved list from the mapping checks and the preflight a user's deployment gets. UCP accepts a namespace principal only from the verified controller. The rest of the design then applies unchanged. An admission webhook may record the user who created or last changed the object for auditing, but that is not used for authorization.
- **When a namespace loses access.** When a mapping change removes a target a namespace's active record needs, UCP revokes the record when it publishes the new mapping, and the controller stops starting new reconciles for objects outside it. Resources already deployed are not deleted automatically, because that would be destructive. The object gets a status condition showing that it is outside its scope, and the administrator decides what to clean up.
- **Deletion and finalizers.** Deleting an object gets a delete-only record limited to the resources UCP recorded as created by earlier records for the same object (matched by the object's UID), not the IDs in the object's status, which a user could edit. This applies even if the namespace has since lost access, because cleaning up is narrower than creating. If UCP is unavailable, the finalizer stays and deletion waits (fail closed); an administrator can remove the finalizer manually.
- **Flux-created templates.** A `DeploymentTemplate` belongs to the namespace it is created in and gets that namespace's mapping. Radius cannot identify the person behind a Git commit, so in `Enforce` Flux processes only administrator-trusted sources (`global.rbac.gitopsSources`). Each entry pins a `GitRepository` by namespace, name and URL and lists the namespaces it may write. The controller verifies the live repository's UID, spec and current `Ready` artifact, then checks every destination in the fetched config against the source's permitted namespaces, the control-plane namespace rule and the namespace mapping, confines each Bicep compile's file reads to the artifact, and rejects the whole revision on any violation before it writes. Updates are limited to templates bound to that source; the binding annotations are editable, so `Enforce` never prunes and narrowing a source never deletes templates. Anyone who can push to a trusted repository is trusted for its destinations. User-facing GitOps provenance and audit forwarding remain with [#13683](https://github.com/radius-project/radius/issues/13683). See [Flux GitOps sources](../../../docs/architecture/controller.md#flux-gitops-sources).
- **Cross-scope references.** An object may reference environments, recipes, and resources only where its namespace mapping allows them. Other references are rejected at reconcile, before any change starts.

#### Permissions outside the HTTP API

Checking UCP requests does not help if a service can make the same change by writing directly to the database. Storage, queues, cloud credentials, and Kubernetes permissions must enforce the same separation of responsibilities.

| Access path               | How it must be restricted                                                                                                                                                                                                                                                                                                                                                                                                                          |
|---------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Resource state and queues | A provider may change only the resources of a deployment it is currently approved to work on, not every resource of the types it owns. Writes go through a data-access service that checks the execution record; providers lose direct write access to the store.                                                                                                                                                                                  |
| Cloud credentials         | A component may use a credential for an approved deployment without being allowed to retrieve every stored credential. Short-lived tokens still need limited cloud permissions; a short lifetime alone is not enough.                                                                                                                                                                                                                              |
| Kubernetes workloads      | Application deployments must not create pods using control-plane service accounts or Secrets. Namespace-scoped RBAC is not enough for this, so admission controls enforce which service accounts, Secrets, and pod security settings application templates may use (see [Admission controls for application workloads](#admission-controls-for-application-workloads)). Installation and Kubernetes-managed pod replacement must continue to work. |
| Startup registration      | UCP's initializer writes built-in resource definitions directly to storage. Give this startup task specific administrative permission rather than leaving it outside the authorization model.                                                                                                                                                                                                                                                      |

##### Options for storage and credential isolation

The table above states the requirement; two decisions need concrete mechanisms.

For **resource state and queues**:

| Option                          | How it works                                                                                                                                        | Trade-offs                                                                                                                                                                                                                                              |
|---------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Per-component store credentials | Each provider connects with its own database/queue credentials scoped to the records and queues it owns (separate schemas, tables, or namespaces).  | Enforced by the store itself with no extra hop, but it isolates providers, not deployments: a compromised provider can still change any deployment's resources of the types it owns. It also only works where the store can express per-caller scoping. |
| Shared data-access service      | Providers stop connecting to the store directly and go through one internal service that checks the caller and the execution record on every write. | Isolates deployments, not just providers, works even when the store cannot scope access, and keeps the rule in one place, but adds a service on the hot path.                                                                                           |

**Recommendation:** route all provider access to resource state through a **shared data-access service**, and remove providers' direct store credentials. Per-component credentials alone are not enough, because isolating providers is not the same as isolating deployments.

The data-access service allows a write only when all of the following hold:

1. The write names an operation, and the caller's token identity equals that operation's `assignedComponent`.
2. The operation's record is active and not past `expiresAt`.
3. The resource being written is the operation's `resourceId`, and the change matches its `action`.
4. The operation is open. For asynchronous work, the caller must also hold the operation's lease.

A compromised provider can therefore change only the resources of deployments that are currently active and assigned to it, and only while it is working on them. It cannot change another team's deployment, a finished deployment, or a resource outside the approved targets. UCP's own writes, including execution records, and the startup initializer use separate administrative permissions.

Reads are limited by component, not by deployment: a provider may read the resource types it owns and the resources its approved deployments connect to. Deployment-level read limits would break connections between applications, and user-facing reads already go through UCP's checks. Queues use per-component queues and credentials over authenticated, encrypted connections, because a worker validates every message against the execution record before running it.

For **cloud credentials**:

Users set up their cloud identity and its permissions before using Radius — an Azure service principal or workload identity with Azure RBAC role assignments, or an AWS IAM role or access key with IAM policies — and register it with `rad credential register`. Radius never creates or widens those permissions. Today every component that needs cloud access resolves the registered credential itself.

| Option                                       | How it works                                                                                                                                                             | Trade-offs                                                                                            |
|----------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------|
| Credential broker issuing short-lived tokens | Only the broker uses the registered credential. For an approved deployment, it issues a short-lived token based on that credential. Components never see the credential. | Tokens are issued only for approved work and are short-lived, but Radius runs and secures the broker. |
| Components use the credential directly       | Each component that needs cloud access resolves the registered credential itself, as today.                                                                              | Simpler, but every such component holds the full credential, so a compromise of any one exposes it.   |

**Recommendation:** issue **short-lived tokens through a credential broker**. The broker issues a token only after it checks that the execution record and operation are open, that the caller is the operation's `assignedComponent`, and that the environment has the registered credential. An AWS token's principal must be in the environment's account. Requests may target any AWS account and region, or Azure subscription and resource group, that the credential can access. On both AWS and Azure, a token carries the registered credential's full permissions; the broker does not narrow it to the deployment's targets, so the permissions the user grants that credential are the limit. Authorization happens at issuance: a token issued before a revocation stays valid until it expires.

##### Admission controls for application workloads

Limiting application templates to one namespace does not limit what the pods they create can do. Anyone who can [create a pod](https://kubernetes.io/docs/concepts/security/rbac-good-practices/#workload-creation) in a namespace can mount any Secret there, run the pod as any service account there, and request privileged settings. Radius containers also accept user-supplied base manifests and pod patches that reach the pod spec (`pkg/corerp/renderers/container`). The Kubernetes API server must therefore enforce these rules at admission, independent of Radius:

| Control                 | Mechanism                                                                                                       | Rule for application templates                                                                                                                                                                                                                                                                                                                                                          |
|-------------------------|-----------------------------------------------------------------------------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Pod security level      | [Pod Security Admission](https://kubernetes.io/docs/concepts/security/pod-security-admission/) namespace labels | Environment namespaces enforce `baseline` by default, which blocks privileged containers, host namespaces, `hostPath` volumes, and capabilities outside Baseline's small default allowlist. Operators who need all added capabilities dropped raise this to `restricted`. Recipes that need privileged workloads deploy them into namespaces the platform team labels for that purpose. |
| Service accounts        | `ValidatingAdmissionPolicy`                                                                                     | A pod's `serviceAccountName` must be none, the service account Radius created for that container, or another service account in the environment namespace, for example one defined in a base manifest. Radius control-plane service accounts are always rejected. Service account tokens are mounted only when the container's identity needs one.                                      |
| Secret references       | `ValidatingAdmissionPolicy`, plus a provider check before applying                                              | Secret volumes, projected volumes, `envFrom`, and `secretKeyRef` may name only Secrets in the environment namespace, including Secrets defined in a base manifest. The provider and the admission policy both reject references to Radius control-plane Secrets.                                                                                                                        |
| Who can relax the rules | Kubernetes RBAC on the policies and namespace labels                                                            | The Radius Helm chart installs the policies and Pod Security labels. The application-template identity cannot edit admission policies or change Pod Security labels on namespaces, so it cannot turn the controls off. The recipe identity can do so only if the platform team's RBAC allows it, as the broad default does.                                                             |

The admission policies match requests from the application-template identity only, so they do not affect recipes or other workloads in the cluster. Recipes are platform-provided, so the recipe identity's RBAC limits them instead. The environment namespace is the runtime isolation boundary: applications in the same environment share it and can use each other's Secrets and service accounts. Radius never places control-plane Secrets or service accounts in an environment namespace, and UCP rejects an environment whose namespace is the Radius control-plane namespace. Teams that need runtime isolation from each other use separate environments. Pod Security labels apply to every pod in the namespace, including containers created by recipes such as the default `Radius.Compute/containers` recipe.

Until these direct access paths are restricted, a compromised provider may still make unauthorized changes even if all its HTTP connections are authenticated.

#### Advantages (of each option considered)

Letting UCP record an approval that other components check means providers confirm approved work rather than independently deciding what every user role means. Verified tokens plus a per-deployment execution record contain a compromised component: it can act only as itself and only on operations assigned to it. Because the data-access service checks the same record, that limit also applies to resource state, so a compromised provider cannot change deployments it is not working on. Direct Kubernetes access is limited by identity (application template or recipe), not per deployment (see [Open Questions](#open-questions)). Using one record for synchronous and asynchronous work avoids token expiry problems and makes revocation take effect on the next check.

#### Disadvantages (of each option considered)

Radius must operate more security infrastructure: service certificates, the execution record store, the data-access service, the credential broker, and re-checks for background work. Every provider write gains a hop through the data-access service. Approval checks depend on UCP and its store being available, and failures in those systems can stop deployments, so recovery needs testing. Simpler alternatives reduce this operational work but leave requests between components insufficiently restricted.

#### Proposed Option

Have each caller send an audience-bound ServiceAccount token that the receiver verifies offline, and have each receiver serve a cert-manager certificate with its SPIFFE ID. Have UCP store each approved deployment as an execution record and pass only its record ID inward, with an operation ID for each unit of work. UCP checks the record for the requests it routes, asynchronous workers check it before each step, and the credential broker checks it before issuing a short-lived cloud or Kubernetes token. Route provider writes to resource state through a data-access service that checks the same record, so a provider can change only deployments currently assigned to it and only UCP can write execution records — as part of the same effort, not a substitute for the API checks. Run application-template resources under a namespace-limited Kubernetes identity, and let only registered recipes create cluster-wide objects, under a recipe identity whose RBAC the platform team controls.

### API design (if applicable)

Internal service-to-service calls need to carry the authorization decision inward so downstream components do not re-derive it. Add an **execution record reference** to the internal request contract between components. Per the [Detailed Design](#options-for-the-execution-grant-format), the reference is a record ID plus the operation ID of the current unit of work, and the authority is the server-side execution record that UCP owns.

The execution record holds at least these fields, and a check rejects the request if any condition fails:

| Field                        | Purpose                                                                                                                                                                               | Check                                                                                                                                |
|------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------|
| `recordId`                   | Identifies the approval.                                                                                                                                                              | Must match an existing record.                                                                                                       |
| `subject`                    | The user the deployment acts for.                                                                                                                                                     | Recorded for logging, and used by UCP to re-check the user's permissions.                                                            |
| `application`, `environment` | The approved application and target environment.                                                                                                                                      | Must match the resource the request targets.                                                                                         |
| `actions`, `targets`         | The operations and resource scopes UCP approved.                                                                                                                                      | The requested operation must be listed; the target must be within scope.                                                             |
| `templateDigest`, `recipe`   | The exact template UCP approved, and the approved recipe as an immutable reference: an OCI digest for a Bicep recipe, or a pinned module version and checksum for a Terraform recipe. | The template and recipe that run must resolve to the same digest. A tag or version that now points to different content is rejected. |
| `submitter`                  | The component allowed to submit requests to UCP under this approval, usually the deployment engine.                                                                                   | Must equal the canonical name from the caller's verified token when a request cites this record.                                     |
| `parentRecordId`             | For a nested deployment, the record it was narrowed from.                                                                                                                             | The child's `actions` and `targets` must be a subset of the parent's, and the parent must be active.                                 |
| `status`, `queueWaitLimit`   | Whether the approval is active, closed, or revoked, and how long queued work may wait.                                                                                                | Closed or revoked records are rejected. Both states are final.                                                                       |
| `expiresAt`                  | A hard cap on the record's total lifetime, set once at creation.                                                                                                                      | Never extended. Past this time the record is treated as closed, and the broker caps tokens at it where the token issuer allows.      |

Each operation under the record holds at least these fields:

| Field                  | Purpose                                                                                                                                                                                                    | Check                                                                                                                                                                    |
|------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `operationId`          | Identifies one unit of work. Retries reuse it.                                                                                                                                                             | Must match an existing operation under `recordId`.                                                                                                                       |
| `recordId`             | The approval this operation belongs to.                                                                                                                                                                    | Must match the record ID in the request or queue message.                                                                                                                |
| `resourceId`, `action` | The one resource and operation this unit of work covers, within the record's `targets` and `actions`.                                                                                                      | Must match the resource and operation the request, queue message, store write, or token request is for.                                                                  |
| `assignedComponent`    | The component UCP routed this operation to, for example `applications-rp.radius-system.svc`. Set by UCP from its routing table, never by the caller.                                                       | Must equal the canonical name from the caller's verified token.                                                                                                          |
| `inputHash`            | A hash of the approved inputs for this operation: the canonical request body UCP authorized, plus the recipe reference and environment-supplied recipe parameters resolved when UCP created the operation. | Checked on both synchronous and queued paths. The request body or queued inputs must hash to the same value, so different parameters for the same resource are rejected. |
| `status`, lease        | Queued, running, succeeded, failed, or cancelled, and which worker holds the operation while it runs.                                                                                                      | Changed only by a conditional write. Succeeded, failed, and cancelled are final; completed operations return the stored result.                                          |

#### Checks at each hop

Every check follows the same rules:

- **Identity comes only from a verified token.** The caller is the component named by its verified ServiceAccount token, in canonical `<service>.<namespace>.svc` form. Identity in headers or request bodies is never trusted.
- **Callers send only IDs.** A request or message carries a record ID and an operation ID. The checker reads the record and operation from UCP's store, so a caller cannot supply its own approval content.
- **Each hop has one named party.** The record names who may submit (`submitter`); each operation names who may run it (`assignedComponent`). UCP sets both; no component can reassign an operation to itself or another component.
- **Inputs are bound, not just targets.** Matching the operation and resource is not enough, because the same resource could be written with different parameters. UCP computes `inputHash` over a canonical form of the body it authorized (for example, JSON with sorted keys and no insignificant whitespace), and every hop that runs or forwards the work recomputes it. The hash lives in the protected record, so it needs no signature: only UCP can write it.
- **Fail closed.** A missing, closed, revoked, or expired record, a final operation, a mismatch, or an unreachable store rejects the work.

| Hop                                              | Checker             | Checks, all of which must pass                                                                                                                                                                                                                                                                                                                                                                     |
|--------------------------------------------------|---------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Deployment engine → UCP (child resource request) | UCP                 | Caller equals the record's `submitter`. Record is active and not past `expiresAt`. The request's resource and operation are within `targets` and `actions`, and match `application`, `environment`, and `recipe`. The user still has permission. UCP then creates the operation, setting `resourceId`, `action`, `inputHash`, and `assignedComponent` to the provider that owns the resource type. |
| Controller → UCP (reconcile)                     | UCP                 | Caller is the controller. The namespace mapping allows the requested resource groups and environment; user role assignments, when enabled, can only narrow it. UCP creates a record with the controller as `submitter` and the namespace principal as `subject`, then applies the same checks as a deployment engine request.                                                                      |
| UCP → resource provider                          | Resource provider   | Caller is UCP. The operation exists, its `assignedComponent` is this provider, its `resourceId` and `action` match the request, and the request body hashes to `inputHash`.                                                                                                                                                                                                                        |
| Queue → worker                                   | Worker              | The operation's `assignedComponent` is this component, the record is active and not past `expiresAt`, the operation is not final, and the queued inputs and recipe reference hash to `inputHash`. The worker then claims the operation with a conditional write.                                                                                                                                   |
| Provider → data-access service (write)           | Data-access service | The four write checks under [Options for storage and credential isolation](#options-for-storage-and-credential-isolation).                                                                                                                                                                                                                                                                         |
| Provider → data-access service (read)            | Data-access service | The target's type is owned by the caller. Otherwise the caller holds the lease of a running operation under an active record (as for the credential broker), and the target is a connection that operation's bound input declares or one of the record's `targets`.                                                                                                                                |
| Provider → UCP (child operation)                 | UCP                 | Caller equals the parent operation's `assignedComponent` and holds its lease. The child stays in the same record, its resource and operation are an exact `bounds` pair, and the user still has permission. UCP sets the child's `inputHash` and `assignedComponent`.                                                                                                                              |
| Provider → credential broker                     | Credential broker   | Caller equals the operation's `assignedComponent`, the operation is running and the caller holds its lease, the record is active and not past `expiresAt`, and the requested scope is the operation's target.                                                                                                                                                                                      |
| Deployment engine → credential broker            | Credential broker   | Caller equals the record's `submitter` and the record is active and not past `expiresAt`. The token is for the namespace of the environment UCP bound to the operation's work item, and for the recipe identity only if the record pins a recipe.                                                                                                                                                  |
| UCP (AWS plane) → credential broker              | Credential broker   | Caller is UCP, the record is active and not past `expiresAt`, and the AWS account, region, and resource are in the record's `targets`.                                                                                                                                                                                                                                                             |
| Deployment engine → UCP (nested deployment)      | UCP                 | Caller equals the parent record's `submitter`, the parent is active, and the requested `actions` and `targets` are a subset of the parent's. UCP writes a child record with `parentRecordId`. Revoking or closing the parent also closes its children.                                                                                                                                             |

The follow-on-approval flow is explicit rather than open-ended:

- **UCP** writes the record after it authorizes the user's request, and is the only component allowed to create, update, or close it.
- The **deployment engine** passes the record ID on each child request. When it needs a *narrower* approval for a nested deployment, it asks UCP to record one; it never edits or widens a record itself.
- **Resource providers** (Core RP and the portable/dynamic providers) accept requests only when the verified token shows that UCP is the caller, because UCP has already checked the record — never trusting caller-supplied identity headers.
- **Asynchronous workers and the controller** store the record ID, operation ID, and input hash with the queued operation, check both statuses, and claim the operation before each step, since the original request has already returned.
- The **credential broker** checks the record before it issues a scoped cloud token.

The internal contract must distinguish "a user requested this deployment" from "the deployment engine is making this resource request on the user's behalf," and must never let a service assert another user's identity to gain that user's permissions. Exact field names are settled during implementation; record retention is covered under [Open Questions](#open-questions).

### CLI Design (if applicable)

No new user-facing CLI commands are introduced. The changes are internal to service-to-service communication. Operators configure certificates at install time, described below. Controller namespaces get access through the administrator-owned `global.rbac.namespaceMappings` value, not Radius role assignments; see the [built-in RBAC design](./2026-10-built-in-rbac-design.md#controllers-and-gitops).

Authorization is on by default once the feature is complete. Operators who do not want it opt out at install time with a new `rad install kubernetes --skip-rbac` flag, which follows the existing `--skip-contour-install` flag. Helm installs set the equivalent value, `global.rbac.enabled=false`. The installation then stays in the Off stage described under [Compatibility](#compatibility-optional), and cert-manager is not required.

`rad install kubernetes` and `rad upgrade kubernetes` get flags for the [certificate options](#certificate-options), so a production install needs no manual Helm values. The flags used decide the mode:

| Flags                                | Mode                   | Effect                                                                          |
|--------------------------------------|------------------------|---------------------------------------------------------------------------------|
| None                                 | `selfSigned` (default) | Radius creates its own CA.                                                      |
| `--ca-cert FILE` and `--ca-key FILE` | `caSecret`             | Creates the CA Secret from the files. Both are required together.               |
| `--ca-secret NAME`                   | `caSecret`             | Uses an existing Secret in the Radius namespace.                                |
| `--cert-issuer KIND/NAME`            | `issuerRef`            | Uses an existing cert-manager issuer, for example `ClusterIssuer/vault-issuer`. |

```bash
# Development or no corporate PKI: selfSigned is the default
rad install kubernetes

# Production: bring your own CA signed by the organization's root
rad install kubernetes --ca-cert ./radius-ca.crt --ca-key ./radius-ca.key

# Production: CA key stays in Vault, an HSM, or a cloud CA
rad install kubernetes --cert-issuer ClusterIssuer/vault-issuer

# Rely on the cluster's own encryption, such as a service mesh
rad install kubernetes --tls-provider external
```

`rad` rejects invalid combinations: `--ca-cert` without `--ca-key` (or the reverse), flags for more than one mode, and any of these flags or `--tls-provider` with `--skip-rbac`. Before installing in `caSecret` mode, `rad` checks that the certificate is a CA, matches the key, and is not expired, and warns if it expires within 30 days. On `rad upgrade kubernetes`, omitting the flags keeps the installation's current mode. A new CA or mode on `rad upgrade kubernetes` runs the [CA rotation](#rotating-the-ca); in `selfSigned` mode, `rad upgrade kubernetes --rotate-ca` replaces the Radius CA the same way.

`--tls-provider` takes `radius` (default) or `external` (see [Using the customer's own network encryption](#using-the-customers-own-network-encryption)). The certificate flags work with either value. With `radius`, they configure internal and aggregated API certificates; with `external`, they apply only to UCP's aggregated API certificate.

### Implementation Details

#### Enforcement entry points

The permissions described in this design are not in the code yet. Each check is added at an existing point in the request path, so every request passes through it:

| Entry point                                                                                                                            | Current role                                                                                                | Check to add                                                                                                                                                                                                                             |
|----------------------------------------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| UCP server middleware chain (`pkg/ucp/frontend/api/server.go`)                                                                         | Wraps every UCP request with request context, logging, and path normalization.                              | Read the caller's identity from its verified token, then reject routes and operations outside that component's standing permissions.                                                                                                     |
| UCP proxy controller (`pkg/ucp/frontend/controller/radius/proxy.go`)                                                                   | Forwards resource requests to the owning resource provider.                                                 | Check the execution record before forwarding: it must be open, name the caller as its assigned component, and cover the operation and target.                                                                                            |
| ARM-RPC frontend server (`pkg/armrpc/frontend/server/server.go`)                                                                       | Builds the router for resource providers that use ARM-RPC, including an optional client-certificate hook.   | Accept requests only with UCP's token, because UCP has already checked the execution record.                                                                                                                                             |
| Async operation message and worker (`pkg/armrpc/asyncoperation/controller/request.go`, `pkg/armrpc/asyncoperation/worker/worker.go`)   | Carries the operation ID, type, and resource ID, then dequeues and runs the operation with a retry limit.   | Add the record ID and approved-input hash to the message, which already carries the operation ID. Before each step, check the record and operation statuses, compare the input hash, and claim the operation with a conditional write.   |
| Controller reconcilers (`pkg/controller/reconciler`)                                                                                   | Turn Kubernetes object changes into UCP requests.                                                           | Authenticate to UCP with a ServiceAccount token and send the source namespace with each request. UCP checks the administrator-owned namespace mapping.                                                                                   |
| Backend storage and queue clients (`pkg/components`)                                                                                   | Connect components to shared state and queues.                                                              | Replace direct store writes with calls to the data-access service, passing the record ID and operation ID, and give each component its own queue credentials.                                                                            |

Recipe output is not limited in Radius code. The permissions on the user's registered cloud credential set that limit, because brokered tokens carry that credential's full permissions on both AWS and Azure, and the recipe identity's Kubernetes RBAC sets it on the cluster.

#### UCP (if applicable)

Add caller authentication and execution records in `pkg/ucp/frontend` and `pkg/ucp/proxy`: verify the calling service's identity, write an execution record when it forwards an authorized deployment, and check the record, caller, and target scope on every later resource request. Apply explicit permissions to startup registration as well.

#### Bicep (if applicable)

No Bicep language change is needed. Authorization information travels between services, not inside user-authored templates. The same application templates remain usable when the caller is authorized, except that cluster-wide Kubernetes objects must come from a recipe.

#### Deployment Engine (if applicable)

Update the external engine to retain UCP's approval and reference it whenever it requests a resource operation. This must work for nested deployments and retries, not only the first request. The engine has no standing Kubernetes permissions. For each step, it asks the credential broker for a short-lived token: the broker checks that the engine is the record's `submitter` and the record is active, then issues a token for the recipe identity if the record pins a recipe, or the environment's application-template identity otherwise. On the control-plane cluster the broker uses the Kubernetes [`TokenRequest`](https://kubernetes.io/docs/reference/kubernetes-api/authentication-resources/token-request-v1/) API for those service accounts; on remote targets it issues target-cluster tokens as described under [Remote target clusters](#remote-target-clusters). The engine never impersonates an identity or holds both at once.

Some request bodies depend on another resource's output, such as a connection that takes a database's host name. The engine reports each such value to UCP at preflight as a runtime slot: where the value goes in the body, which planned write produces it, and where it is in that resource's representation. UCP pins the rest of the body and, when the source write succeeds, records only a digest of the output it returned. At the dependent callback, UCP admits the value only if it matches that digest. A value the engine builds from text and outputs with `format()`, `concat()` or interpolation is a combined slot: UCP pins the text parts, records the rendered length and digest of each output, and checks the submitted string piece by piece. A value from a list action, such as `listSecrets` or a module's secure outputs, is a secret slot: UCP records only an HMAC of the first successful response under a per-installation key mounted only into UCP, so the execution store never holds the secret. Without the key, secret slots are denied. Users keep the deployments they write today, and the engine cannot substitute a value of its own choosing.

#### Core RP (if applicable)

Add a common caller check to the shared ARM-RPC server and integrate it with `pkg/corerp`. The check runs before resource handlers change state and confirms that UCP is the caller for both legacy APIs and current `Radius.Core` resources.

In enforce mode, Applications RP and Dynamic RP have no store, queue, or database credentials of their own. They reach their data only through UCP's data-access service at `ucp.dataAccessEndpoint`, with no fallback to a direct store: reads and lists are limited to owned resource types, writes bind to the operation the caller holds with the stored ETag, and synchronous writes with no execution record are denied. A user's direct write of one resource outside a deployment, such as an SDK `PUT` of an `Applications.Core/secretStores` resource, is not an exception: UCP checks it under the user's policy and binds it to a single-pair direct record and operation before forwarding it ([Direct writes](../../../docs/architecture/ucp.md#direct-writes)). The backends deny direct provider writes, and UCP verifies that revocation on the live backends before it activates enforce. [Provider data access and backend isolation](../../../docs/architecture/ucp.md#provider-data-access-and-backend-isolation) describes the routing, stores, revocation, and gate.

Remaining gaps:

- Kubernetes RBAC cannot scope `queuemessages` by queue name. A provider can therefore read, update, and delete messages in another provider's queue. UCP still rejects any claim of a message whose operation the provider is not assigned.
- Provider ClusterRoles keep every Secret verb cluster-wide in every mode, and admission blocks only writes to the control-plane Secrets. A compromised provider can still get or list the database Secrets, or run a pod as UCP's ServiceAccount, and so regain a store write path. Provider revocation fences honest and older providers, not a compromised one.
- The Kubernetes controller still opens its own store directly.
- Local development scripts still use one shared password. They support off and dryRun modes only.

#### Portable Resources / Recipes RP (if applicable)

Carry the approved deployment information through `pkg/dynamicrp`, portable providers, `pkg/recipes`, and their background workers. When selecting a recipe, verify that the selected version and parameters belong to the approved deployment.

#### Controller and shared backends

In `pkg/controller/reconciler`, send the source namespace with each request so UCP can check the namespace mapping. In `pkg/components` and its storage implementations, prevent a component from reading or changing another component's protected data. Where the backend cannot make that distinction, route access through a service that can.

#### Clients and installation

Update SDK connections to send a ServiceAccount token for the receiving service and the deployment approval, and to verify the receiver's SPIFFE ID. In `pkg/authz/mtls`, replace client-certificate verification with token verification and server SPIFFE ID checks. Update Helm to configure projected token volumes, per-service server certificates and their Secret volumes, UCP's certificate, service-account permissions (including the namespace-limited application-template identity and the recipe identity with its broad default binding), and network restrictions.

#### Remote target clusters

With [multi-cluster deployment](../environments/2026-06-multi-cluster.md) and [Repo Radius](../environments/2026-06-repo-radius-deploy-workflow.md), the Radius control plane runs on a different cluster from the workloads it deploys. Today the workflow stores a kubeconfig for the target cluster in a Secret and mounts it into every component that deploys resources (`RADIUS_TARGET_KUBECONFIG`). That kubeconfig is backed by one broadly privileged identity, so any of those components has full access to the target cluster, and the target cluster cannot tell an application-template step from a recipe step. The design applies to remote targets as follows:

| Area                  | Change                                                                                                                                                                                                                                                                                                                                                                                                                                            |
|-----------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Target identities     | Two service accounts on the target cluster: a namespace-limited one for application templates and one for recipes. The target cluster's RBAC for each sets its limit.                                                                                                                                                                                                                                                                             |
| Access to the cluster | Only the credential broker mounts the target kubeconfig. Its identity on the target cluster needs only permission to create tokens for the two service accounts (`create` on `serviceaccounts/token`, limited by `resourceNames`). For each step, the broker checks the execution record and uses the target cluster's `TokenRequest` API to issue a short-lived token for the identity that step needs, as it does on the control-plane cluster. |
| Admission controls    | The Pod Security labels and admission policies must be installed on the target cluster, matching the application-template identity, by the platform team or the deployment workflow.                                                                                                                                                                                                                                                              |
| Repo Radius workflow  | Creates both service accounts and their RBAC, gives the kubeconfig identity only token-creation permission for them, mounts the kubeconfig into the broker only, installs the admission controls on the target cluster, and installs cert-manager on the temporary control-plane cluster. Execution records do not outlive a workflow run.                                                                                                        |

No other component holds credentials for the target cluster, so a compromised provider or deployment engine can act there only through tokens the broker issues for its approved steps. This works with the injected kubeconfig in v1 of the [multi-cluster design](../environments/2026-06-multi-cluster.md); the cloud-derived cluster access planned for v2 can later replace the kubeconfig the broker uses, without changing how components get tokens.

### Error Handling

Error handling differs by trust boundary, because each boundary fails in a different way and has a different safe fallback. In all cases the rule is to fail closed: when Radius cannot confirm identity or authorization, it refuses the work rather than assuming it is allowed.

#### User edge (Kubernetes to UCP)

If UCP cannot verify the Kubernetes API server's client certificate, it must not trust the user and group names in the forwarded headers, because those headers are only meaningful once the proxy is authenticated. Reject the request rather than treating it as an anonymous or default-privileged user, and never read caller-supplied identity headers from an unverified connection.

#### Component to component (token and grant)

A missing or invalid caller token is rejected with `InvalidAuthenticationInfo`. An invalid server certificate stops the connection on the caller's side before any HTTP response exists, and the caller does not send its token. Clients must never retry a failed authenticated connection using an unauthenticated endpoint.

If a caller is authenticated but the requested work is not covered by a valid grant, reject it rather than performing it. If Radius cannot read the user's permissions or the execution record needed to decide, return `503 Service Unavailable` rather than guessing that the request is allowed.

#### Asynchronous and in-flight work

For work already running, record the failed authorization step and stop starting new operations. Use the limited cleanup permission described earlier where needed; do not silently continue with an old or broader service permission. A worker that cannot re-validate a queued operation against its execution record — because the record is missing, closed, or its inputs no longer match the approved hash — must not run the step; distinguish a legitimate retry of the same approved work from a replayed or altered message and reject only the latter.

#### Backend state and credentials

If a component is denied direct access to a store, queue, or cloud credential it is not scoped for, that denial must be enforced at the backend and surfaced as a failure, not worked around through a broader shared identity. A failure to mint a scoped credential stops the dependent deployment rather than falling back to a standing, more privileged credential.

#### Certificate authority and rotation

If a service certificate cannot be rotated before it expires, fail closed rather than continuing on an unverifiable identity. Because certificates are issued with a lifetime longer than the rotation interval, a rotation failure first enters a grace window in which the current certificate is still valid: during that window, retry issuance with backoff and raise an operator alert, but let in-flight deployments continue and begin refusing new ones so a transient CA problem does not immediately halt the system. Once the certificate actually expires with no valid replacement, TLS connections to that component must fail and its deployments stop; a component must never fall back to an unauthenticated path or accept an expired peer certificate to make progress. Recovery is operator-driven — repair the CA or issuance path, let rotation succeed, and resume — and interrupted deployments rely on the retry and re-validation behavior described for asynchronous work rather than on a weakened identity check.

#### Error codes

Every authorization failure uses a specific error code, so users and automation can tell what failed. Codes follow the existing ARM-style error format (`error.code` in `pkg/armrpc/api/v1/errorcodes.go`); `AuthorizationFailed` and `InvalidAuthenticationInfo` reuse existing codes, and the rest are new.

| Code                        | HTTP status | Meaning                                                                                                                      |
|-----------------------------|-------------|------------------------------------------------------------------------------------------------------------------------------|
| `InvalidAuthenticationInfo` | 401         | The caller's identity could not be verified, for example an unverified Kubernetes proxy certificate.                         |
| `AuthorizationFailed`       | 403         | The user does not have permission for the requested action on the target.                                                    |
| `ExecutionRecordNotActive`  | 403         | The execution record is missing, closed, revoked, or past `expiresAt`.                                                       |
| `GrantScopeExceeded`        | 403         | The request is outside the record's approved `actions` or `targets`.                                                         |
| `OperationNotAssigned`      | 403         | The caller is not the operation's `assignedComponent`, or the operation is already final.                                    |
| `OperationInputMismatch`    | 409         | The work's inputs do not match the operation's approved input hash.                                                          |
| `QueueWaitLimitExceeded`    | 403         | Queued work waited longer than the record's `queueWaitLimit`.                                                                |
| `CredentialIssuanceDenied`  | 403         | The credential broker refused a token because the requested scope is outside the environment or the record.                  |
| `AdmissionPolicyDenied`     | 403         | A Kubernetes admission control rejected an application workload; the message names the rule, such as a control-plane Secret. |
| `AuthorizationUnavailable`  | 503         | Radius could not read the user's permissions or the execution record, so it refused rather than guessed.                     |

A failed TLS handshake has no HTTP response, so the caller logs it with the code `PeerCertificateInvalid` (or `CertificateExpired` when the server's certificate has expired) instead. Deployment errors shown to users include the code, the action, and the target, but never another user's identity or details of resources outside the user's permission.

### Performance

Most checks run on paths that already make network or storage calls, so the added latency per request is expected to be small:

- **TLS** adds a handshake only when a connection is opened. Reused connections pay only encryption overhead.
- **Record checks** add one store read per routed request at UCP and per step at a worker. UCP owns the store and workers already read operation state, so neither adds a network hop.
- **The data-access service** adds one network hop and a record check to every provider write. This is the largest new cost and grows with the number of resources in a deployment.
- **The credential broker** adds one call when a component needs a cloud or Kubernetes token, which can be reused until it expires.
- **Certificate issuance and rotation** happen through cert-manager, not on the request path, but a pod waits for its server certificate Secret before it starts.
- **Record storage** adds reads and writes to UCP's store. With the default Kubernetes API server store, that adds load on the API server.

## Test plan

Unit tests should cover verification of deployment approvals and grant-scope checks. Functional tests should exercise complete requests across services, using scenarios such as:

| Scenario                                                                                                                   | Expected result                                                                                                                           |
|----------------------------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------|
| An application sends a fake user header or calls a provider directly                                                       | It cannot impersonate a user or bypass UCP's approval.                                                                                    |
| The engine uses development approval for a production resource                                                             | UCP rejects the request.                                                                                                                  |
| A controller object targets another team's resource group                                                                  | The controller rejects it before starting the change.                                                                                     |
| A worker receives altered inputs or the same message twice                                                                 | It rejects the changed work and avoids duplicate effects.                                                                                 |
| Permission is removed during deployment                                                                                    | New steps stop; any permitted cleanup stays within its limits.                                                                            |
| A provider tries to access unrelated state or credentials                                                                  | The backend denies access, not just the HTTP API.                                                                                         |
| An application pod uses a control-plane service account or Secret                                                          | Admission rejects it with `AdmissionPolicyDenied`.                                                                                        |
| A record expires during a deployment                                                                                       | The deployment fails with `ExecutionRecordNotActive`, and rerunning `rad deploy` succeeds.                                                |
| Upgrade an existing installation, then rotate the CA                                                                       | `rad` commands keep working throughout; the APIService stays available.                                                                   |
| A server presents an RSA-1024 or otherwise disallowed key                                                                  | The caller fails the handshake and logs `PeerCertificateInvalid`.                                                                         |
| Install with `--ca-cert` and `--ca-key`                                                                                    | Internal SPIFFE certificates and UCP's aggregated API certificate chain to the provided CA. No Radius-owned API server CA is substituted. |
| An internal server presents a certificate signed directly by the organization root rather than the configured intermediate | The client rejects it.                                                                                                                    |
| The provided signing chain includes the organization root                                                                  | The APIService trusts only the configured signing CA; UCP's certificate from that CA is accepted.                                         |
| UCP's DNS name is presented in a certificate signed by a sibling CA or directly by the organization root                   | The Kubernetes API server rejects it, even when the presented chain includes the organization root.                                       |
| Install with a provided issuer supporting both certificate profiles                                                        | Internal and aggregated API certificates use the provided issuer; APIService trust matches UCP's issuing CA.                              |
| The provided CA or issuer cannot issue a required identity                                                                 | Installation fails with an actionable diagnostic, without silently falling back to a Radius-owned CA.                                     |
| A Radius component tries to create a `CertificateRequest` or `Certificate`, for example for UCP's DNS identity or a CA     | Kubernetes RBAC denies it, while cert-manager's issuance of the declared certificates succeeds.                                           |
| Rotate a provided CA shared by internal and aggregated API certificates                                                    | Both trust bundles overlap while certificates are reissued, and the APIService remains available.                                         |
| Rotate using new CA files or a separate mutable CA Secret                                                                  | Issuance stays on the old CA until new trust is loaded; retired CAs are removed from both trust bundles after certificate replacement.    |
| A server presents a valid certificate with another service's SPIFFE ID                                                     | The caller fails the handshake, logs `PeerCertificateInvalid`, and does not send its token.                                               |
| A receiver's server certificate is renewed                                                                                 | The receiver serves the new certificate without a restart.                                                                                |
| A pod with a non-Radius service account calls a provider                                                                   | The receiver rejects it with `InvalidAuthenticationInfo`.                                                                                 |
| A component replays a token it received to another component                                                               | The receiver rejects it with `InvalidAuthenticationInfo` because the audience does not match.                                             |
| A known signing key is removed while the receiver keeps running                                                            | Tokens signed with that key are rejected at the next refresh, about 5 minutes later.                                                      |
| The signing keys cannot be refreshed for 15 minutes                                                                        | The receiver rejects requests with `AuthorizationUnavailable`.                                                                            |
| Service certificates are verified against a CA constrained to the Radius trust domain                                      | Verification succeeds.                                                                                                                    |
| CA rotation is interrupted and `rad upgrade kubernetes` is rerun                                                           | The rotation resumes, and the old CA is removed only after every certificate is reissued.                                                 |

Use cluster integration tests for certificate renewal, protected service accounts, restarts, upgrades, and interrupted deployments. Include the external engine and both legacy and current resource APIs. Test recipes that create cluster-wide objects separately from namespace-limited application templates.

## Security

This design protects against an internal service requesting more work than the user was allowed to start. Verified service identities and limited deployment approvals address it.

Only UCP can create, update, or close execution records. A worker may change only the status of an operation assigned to it, through a conditional write, and cannot change the approval that operation belongs to. Other components get read access at most, through the data-access service, so checking a record never lets a component create or widen one. The data-access service checks every provider write against the record, so a compromised provider cannot change resources of deployments that are not assigned to it. Queue messages carry only the record ID, operation ID, and input hash, never user credentials. Rotate certificates without sharing private keys.

These protections depend on restricting direct infrastructure access too. An encrypted connection does not make a broadly privileged cloud token safe. Likewise, using different Radius plane names does not by itself isolate teams that share a database and credentials. Radius authorization applies per application, but Kubernetes runtime isolation applies per environment, because applications in an environment share its namespace. The Kubernetes cluster administrator remains trusted because that administrator can change the services and their permissions. The credential broker can issue tokens for the registered cloud credentials and both Kubernetes identities, so it is protected like those credentials and is the only component with that access. The recipe identity defaults to broad Kubernetes access, so least privilege for recipes on the cluster depends on the platform team narrowing its RBAC.

## Compatibility (optional)

Before enabling enforcement:

- Developers must move cluster-wide Kubernetes objects from application templates into registered recipes.
- Operators must upgrade every provider and deployment engine to a version that supports the protocol. UCP blocks enforcement until all components report support.
- Operators must configure cert-manager, controller namespace mappings, and recipe-identity permissions. Controller authority is deny-by-default, so every namespace that deploys `DeploymentTemplate`s needs a mapping, and Flux GitOps additionally needs each `GitRepository` registered as a trusted source with its permitted destinations. The migration steps are in the [controller architecture](../../../docs/architecture/controller.md#moving-controller-namespaces-to-enforce).

Enforcement must not be bypassable by talking to an older component or an older endpoint. Rollout follows a one-way sequence per installation:

| Stage   | Behavior                                                                                                                                                                                                                    | Exit condition                                                                                                                                        |
|---------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------|
| Off     | Current behavior. Releases ship here until the feature is complete, and installations that opt out stay here.                                                                                                               | All components, including the deployment engine, run a version that supports the protocol, and the operator has completed the required configuration. |
| Enforce | Every internal listener requires TLS and a verified ServiceAccount token. Plain HTTP listeners are removed from the configuration, not just left unused. Requests without a token, record ID, or operation ID are rejected. | Terminal. A later release removes the legacy listeners and code paths entirely.                                                                       |

**Dry run before Enforce.** Before moving to Enforce, operators run a dry run as a preflight check. It is not a stage: the installation stays in Off, and application authorization failures are reported rather than rejected. Components send tokens and record IDs, every check runs, and each failure is logged with its [error code](#error-codes) instead of rejecting the request. Application admission policies run in `Warn` and `Audit` mode, and Pod Security labels use `warn` and `audit` instead of `enforce`. The chart adds no certificate-request grant for Radius components in dryRun either, because dryRun still distributes credentials that must be protected. The dry run reports what would fail, such as components without protocol support, templates that create cluster-wide Kubernetes objects directly, or pods that reference control-plane Secrets, so the first signal of a problem is a report rather than failed deployments. Operators turn it on with the Helm value `global.rbac.dryRun=true` (`rad install kubernetes --set global.rbac.dryRun=true`). It cannot be combined with Enforce.

Rules that prevent a downgrade:

- **No per-connection fallback.** A component never retries without a token, without TLS, or without a record ID, when a check fails. There is no negotiation that lets a peer choose the older behavior.
- **Enabling enforcement is gated.** UCP enables it only when every registered component reports protocol support.
- **Moving back is an audited administrator action.** Changing from Enforce to Off requires an administrator to change installation configuration, is logged, and raises an alert. Components cannot request it.
- **Version downgrades keep enforcement.** Once enforcement is on, installing a Radius version that does not support it is blocked by a pre-upgrade check in the Helm chart rather than silently turning checks off.

## Monitoring and Logging

An operator should be able to answer: "Which service attempted this step, under which grant, and why was it allowed or denied?" Each decision records the service, requested action, target resource, referenced execution record, and the result of the permission check, including the [error code](#error-codes) for a denial.

Use the same deployment or operation ID in UCP, provider, and worker logs so the operator can follow the request between services. Because each failure has its own code, metrics and alerts can track invalid approvals and expired certificates separately from unavailable permission or record storage. Never log credentials or the tokens the broker issues.

## Development plan

Internal authentication must be available when user checks are enforced elsewhere; otherwise callers could avoid those checks by connecting directly to a provider.

| Stage                                  | Deliverable and exit condition                                                                                                                                                                                                                                 |
|----------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| 1. Identify and authenticate callers   | Document existing service calls and direct backend access. Add verified Kubernetes and component connections, including the external engine. Keep these checks off until every component supports them.                                                        |
| 2. Carry permissions through execution | Add execution grants for engine callbacks and queued work, component permission checks, and controller namespace principals. Test retries and recovery before enforcing these checks.                                                                          |
| 3. Restrict remaining direct access    | Enforce database and credential separation, and run application templates under a namespace-limited Kubernetes identity and recipes under the separate recipe identity. Verify that a compromised provider cannot use these paths to avoid the earlier checks. |

This is a dependency plan, not a claim that each intermediate stage provides complete isolation. Approval for deployment steps and checks on background work must be ready before promising end-to-end authorization. Any unauthenticated local debugging option must be explicitly enabled and accept connections only from the local machine.

## Open Questions

The Detailed Design proposes a specific option for each major decision; what remains are the narrower details to settle during implementation.

**Q: Which CA issues service certificates, and how are they rotated?**

**A:** [cert-manager](https://cert-manager.io) is the default issuer. It issues one server certificate per receiving service from a Radius-only CA, for a `Certificate` the Helm chart declares, and renews each certificate automatically before it expires. Production installations can instead use their own signed CA or an existing issuer (see [Certificate options](#certificate-options)). `rad install` installs cert-manager when the cluster has none and uses an existing supported installation otherwise (see [Issuing and protecting service identities](#issuing-and-protecting-service-identities)). SPIFFE/SPIRE stays the growth path if Radius components later span clusters, and the other issuers considered are listed under [Certificate issuer](#certificate-issuer).

Service certificates last **24 hours** (see [Key algorithm and lifetime](#key-algorithm-and-lifetime)) and are renewed 8 hours before expiry (after about 16 hours, two-thirds of their lifetime, which is cert-manager's default renewal point). That leaves an 8-hour grace window for the retry behavior under [Certificate authority and rotation](#certificate-authority-and-rotation). The 24-hour lifetime matches the workload certificates of Istio, Linkerd, and Dapr. The Radius CA certificate lasts **1 year**, as Dapr's root does, and is also renewed at two-thirds of its lifetime; the CA bundle holds both the old and new CA until every service certificate is reissued.

Local development does not need cert-manager: `--skip-rbac` (see [CLI Design](#cli-design-if-applicable)) leaves the installation in the Off stage without cert-manager or token checks.

Remaining implementation details:

- The supported cert-manager version range.
- Whether to require trust-manager for CA bundle distribution, or implement it another way.
- The Radius trust domain name, and whether operators may set it.
- Whether to use Kubernetes pod certificates (generally available in 1.37) for per-pod server keys once Radius supports only 1.37 or later clusters. The kubelet requests them without giving the workload certificate-request permissions, but they still need a signer controller.

**Q: What are the execution record's limits?**

**A:** The design makes the server-side execution record the only authority. The hard expiry (`expiresAt`) will default to 24 hours for now, in line with existing component timeouts: Dynamic RP allows an asynchronous operation up to 24 hours, UCP allows 12 hours for background processing of tracked resources, and the portable resource providers allow up to 60 minutes. A shorter default could cut off a deployment that Radius would otherwise let finish. The expiry is a backstop, because UCP normally closes the record when the deployment finishes and revokes it when the user loses permission. UCP deletes a record and its operations 7 days after the record is closed, revoked, or expired. The decision logs described in [Monitoring and Logging](#monitoring-and-logging) are the audit history, so the record only needs to last long enough for in-flight workers to see its final state and for debugging. A worker that finds no record rejects the work. Remaining: whether operators can lower the expiry, whether to later derive it per deployment from the timeouts of the operations it contains, the queue-wait limit, and the credential broker's token lifetime (which sets how quickly a revocation reaches direct cloud and Kubernetes calls).

**Q: Which storage and credential mechanism applies to each backend?**

**A:** The design routes all provider access to resource state through a data-access service that checks the execution record on writes, gives each component its own queue credentials, and uses a credential broker for short-lived cloud and Kubernetes tokens. Remaining: where the data-access service runs (inside UCP or as a separate service), its latency budget, and who operates the broker. Radius registers one credential per cloud for the whole installation, so all environments share it; whether to support a separate credential per environment, so a deployment to one environment cannot use another's cloud permissions, is open. Direct Kubernetes access by providers such as Applications RP is still limited per component rather than per deployment; whether to route it through a similar check is open.

**Q: Does the execution record need explicit versioning?**

**A:** Not in the initial design. Callers pass only opaque record and operation IDs, so the wire contract with the deployment engine carries no approval content to version, and the nested-record API uses `api-version` like other UCP APIs. The stored record is read only by Radius components, but old and new versions read it during a rolling upgrade. Until the record has a version, UCP adds a new restrictive field only after every component that checks records has been upgraded to understand it. The PR that adds the execution record also adds this ordering rule to the [release process](../../../docs/contributing/contributing-releases/README.md), so it is checked on every release. Adding a `schemaVersion`, so that a checker fails closed on a record with restrictions it does not understand, is the long-term answer and is tracked in [#13222](https://github.com/radius-project/radius/issues/13222).

**Q: Which clusters can enforce the admission controls?**

**A:** `ValidatingAdmissionPolicy` is generally available from Kubernetes 1.30. Certificate issuance does not depend on it. Remaining: whether to provide an alternative for older clusters, and whether `restricted` should become the default Pod Security level.

**Q: Should recipe packs declare the resource types their recipes may create?**

**A:** Not in the initial design. The registered credential's cloud permissions, and the recipe identity's Kubernetes RBAC set the upper limit on what a recipe can create. A declared-types list on each recipe pack would let UCP reject a recipe whose planned output contains undeclared types. It depends on reliable plan or what-if output from both Bicep and Terraform, so this design keeps it as a possible later addition.

## Alternatives considered

| Option                                              | Assessment                                                                                                                                                                                                                                                                                                                                                                              |
|-----------------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| NetworkPolicy only                                  | Can block network connections, but cannot distinguish an allowed deployment request from a forbidden one sent by the same service.                                                                                                                                                                                                                                                      |
| Shared internal API key                             | Every service would possess the same secret and could impersonate the others. Use separate service identities instead.                                                                                                                                                                                                                                                                  |
| Trust the calling service without a grant           | A compromised component could then perform any work by claiming it was authorized. The grant lets a receiver verify approval independently of the caller.                                                                                                                                                                                                                               |
| Forward the user's original identity headers inward | Providers would each need to re-derive the user's permissions, and editable headers can be forged. A verifiable grant avoids both problems.                                                                                                                                                                                                                                             |
| Signed JWT grant with a record for async work       | Lets receivers check approval without UCP, but needs two mechanisms: a token for synchronous calls and a record for asynchronous work that outlives the token. It adds signing-key rotation and rules to tell retries from replays, and revocation waits for tokens to expire. In Radius, most checks already happen in UCP or next to a store read, so the offline check gains little. |
| Controller impersonation (Flux, Argo CD)            | The model this design is closest to. See the comparison below.                                                                                                                                                                                                                                                                                                                          |

### Comparison with Kubernetes controllers

Kubernetes delivery controllers such as Flux and Argo CD do not pass tokens along with the work. A durable object records who to act as, and each action is checked live:

|                                   | Flux / Argo CD                                                                           | This design                                                                                       |
|-----------------------------------|------------------------------------------------------------------------------------------|---------------------------------------------------------------------------------------------------|
| Durable record                    | The Kustomization or Application object, stored in etcd.                                 | The execution record, stored in UCP's store.                                                      |
| Who to act as                     | `spec.serviceAccountName` on the object, or Argo CD's administrator-owned namespace map. | The user, environment, approved recipe, and scope that UCP recorded when it approved the request. |
| Checked on each action            | The Kubernetes API server checks the impersonated service account's RBAC on every call.  | UCP, the worker, or the credential broker checks the record on every step.                        |
| What travels with the work        | Nothing. Each reconcile reads the object again.                                          | Only the record and operation IDs, with the caller's token.                                       |
| Synchronous and asynchronous work | The same path; asynchronous work is the next reconcile.                                  | The same record for both.                                                                         |
| Revocation                        | Delete the RoleBinding, and the next call fails.                                         | Close the record, and the next check fails.                                                       |

This design follows the same model and tightens two points where the controller model relies on trust:

- **Who writes the record.** In Flux, users write the Kustomization and choose a service account within their namespace, relying on namespace limits to stop them choosing a stronger one. Here only UCP writes the record, based on its own approval decision, so users cannot choose who it acts as.
- **How much the controller is trusted.** Flux's controller holds the `impersonate` permission, so a compromised controller can act as any account it is allowed to impersonate. Here no component gets impersonation rights. Each record names one assigned component, and the verified token confirms the caller is that component.

Cloud access follows the same pattern in both. Flux and Argo CD rely on a workload identity for each tenant or namespace, and the cloud provider enforces what it allows. This design adds a check of the execution record before the credential broker issues a scoped token.

### Certificate issuer

The design needs an issuer that gives each Radius service its own certificate and rotates it automatically. [cert-manager](https://cert-manager.io) is the default. The other issuers considered:

| Option                                                       | Assessment                                                                                                                                                                                                                                                                                                                                                                                             |
|--------------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| cert-manager with per-service `Certificate` objects (chosen) | A CNCF graduated project and the most widely used certificate tool in Kubernetes. It has a built-in CA issuer, automatic renewal, and add-ons for trust bundles and request approval. Many clusters already run it, and other projects such as Cluster API install it when it is missing.                                                                                                              |
| cert-manager csi-driver-spiffe                               | Keeps each key inside its pod, but every Radius ServiceAccount would need permission to create `CertificateRequest` objects, which requires request-aware admission that a Helm install cannot guarantee on every API server. The protection it adds is small while the CA key is in the same namespace (see [Issuing and protecting service identities](#issuing-and-protecting-service-identities)). |
| Built-in Radius CA (like Dapr's Sentry)                      | Needs no extra install, but Radius would build and maintain a security-critical CA service: verifying callers before signing, rotating certificates and the root CA, and protecting the CA key.                                                                                                                                                                                                        |
| SPIFFE/SPIRE                                                 | Stronger workload attestation, but another system to run. Kept as the growth path if Radius components span clusters (see [Options for component identity](#options-for-component-identity)).                                                                                                                                                                                                          |
| Service mesh CA (Istio, Linkerd)                             | Not the default, because it would force a mesh on every Radius installation. Installations that already enforce mTLS, with a mesh or otherwise, can use it instead (see [Using the customer's own network encryption](#using-the-customers-own-network-encryption)).                                                                                                                                   |
| HashiCorp Vault PKI                                          | Suitable for organizations that already run Vault, and usable through a cert-manager Vault issuer. Too heavy to require for every Radius installation.                                                                                                                                                                                                                                                 |
| smallstep step-ca                                            | A lightweight standalone CA that works, but is less widely used in Kubernetes than cert-manager and adds a component Radius would install and support.                                                                                                                                                                                                                                                 |
| Kubernetes pod certificates (`PodCertificateRequest`)        | Generally available in Kubernetes 1.37. The kubelet requests the certificate with the pod's identity and keeps the key in the pod without giving the workload certificate-request permissions, but it needs a signer controller and 1.37 or later clusters. A future option for per-pod keys.                                                                                                          |

## Design Review Notes

Pending maintainer review. The draft incorporates feedback about keeping permissions intact through deployment requests, retries, and direct backend access. The open questions above still require decisions.
