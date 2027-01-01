# Application Graph

The application graph is a read-only, on-demand view of every resource that
belongs to a Radius application, including their interconnections and the
underlying infrastructure (output resources) backing each one. It is computed
at query time from data already persisted in storage — there is no separate
graph database or materialized view.

The graph is exposed at two API versions. The stable
`Applications.Core/applications/getGraph@2023-10-01-preview` endpoint returns
the resources/connections/output-resources view described throughout most of
this document. The newer
`Radius.Core/applications/getGraph@2025-08-01-preview` endpoint reuses the same
computation and additionally attaches per-node icon metadata resolved from the
UCP resource-type registry; see [Radius.Core preview: icon
enrichment](#radiuscore-preview-icon-enrichment) for the delta.

`rad app graph` calls only the Radius.Core endpoint. The Applications.Core
endpoint remains on the server for API clients but has no `rad app` command
surface. The diagram below shows the deployed `rad app graph <name>` path.

```mermaid
sequenceDiagram
    participant CLI as rad CLI
    participant SDK as CLI SDK Client
    participant K8s as Kubernetes API Server
    participant UCP as UCP (Proxy)
    participant RP as Applications RP<br/>(GetGraphv20250801preview Controller)
    participant DB as Database<br/>(APIServer / PostgreSQL)

    CLI->>SDK: ApplicationsClient.GetGraph(scope, appName, body)
    SDK->>K8s: POST .../Radius.Core/applications/{name}/getGraph
    K8s->>UCP: Aggregated API forward
    UCP->>UCP: Resolve downstream for<br/>Radius.Core
    UCP->>RP: Proxy POST getGraph
    RP->>DB: Get Application resource
    RP->>DB: List resource types and API versions
    RP->>DB: List resources in the application scope
    opt Environment in a different root scope
        RP->>DB: List resources in the environment scope
    end
    RP->>RP: computeGraph() + icon enrichment
    RP-->>UCP: 200 ApplicationGraphResponse
    UCP-->>K8s: Forward response
    K8s-->>SDK: JSON body
    SDK-->>CLI: ApplicationGraphResponse
    CLI->>CLI: display() or JSON output
```

## Key Components

| Component | Location | Responsibility |
|---|---|---|
| `rad app graph` command | `pkg/cli/cmd/app/graph/graph.go` | CLI entry point; selects modeled mode (`.bicep` path only), enriched deployed mode (`.bicep` path plus `-a`), or deployed mode (application name), owns the `--include-icons` flag, and calls the Radius.Core client for deployed modes |
| `display()` | `pkg/cli/cmd/app/graph/display.go` | Formats graph resources into human-readable text |
| `ApplicationsClient.GetGraph()` | `pkg/corerp/api/v20250801preview/zz_generated_applications_client.go` (used by `rad app graph`), `pkg/corerp/api/v20231001preview/zz_generated_applications_client.go` | Auto-generated ARM clients (one per API version); build the HTTP POST request |
| UCP Proxy | `pkg/ucp/frontend/controller/radius/proxy.go` | Routes request to the Applications RP based on registered provider |
| `GetGraph` controller (Applications.Core) | `pkg/corerp/frontend/controller/applications/getgraph.go` | Server-side entry point for the stable API; orchestrates resource listing and graph computation |
| `GetGraphv20250801preview` controller (Radius.Core) | `pkg/corerp/frontend/controller/applications/v20250801preview/getgraph.go` | Preview handler; wraps the shared computation with icon enrichment |
| `fetchIcons` / `attachIconHashes` | `pkg/corerp/frontend/controller/applications/v20250801preview/graphicons.go` | Preview icon pipeline: one `GetProviderSummary` call per distinct namespace, then attaches per-node `iconHash` and optionally builds the deduped `icons` map |
| `computeGraph()` | `pkg/corerp/frontend/controller/applications/graph_util.go` (Applications.Core) and `pkg/corerp/frontend/controller/applications/v20250801preview/graph_util.go` (Radius.Core) | Core algorithm that builds the graph from raw resource data. Each API version keeps its own copy so the two versions can evolve independently. |
| `database.Client` | `pkg/components/database/client.go` | Storage interface for all resource CRUD |

## How Data Gets Into Storage

The application graph is **not** populated by deployment. Instead, each resource
is stored individually during its normal create/update lifecycle. The graph
computation reads these resources at query time.

### Resource Persistence During Deployment

```mermaid
graph TD
    subgraph Deployment["Resource Deployment (per resource)"]
        PUT["PUT /resource"] --> Frontend["Frontend: DefaultAsyncPut"]
        Frontend -->|"Save (provisioningState=Accepted,<br/>empty outputResources)"| DB["Database"]
        Frontend -->|"Enqueue"| Queue["Message Queue"]
        Queue --> Worker["Async Worker"]
        Worker -->|"Get resource"| DB
        Worker --> Render["Render: resolve connections,<br/>compute output resources"]
        Render --> Deploy["Deploy: create K8s objects,<br/>cloud resources"]
        Deploy --> Apply["ApplyDeploymentOutput:<br/>set status.outputResources"]
        Apply -->|"Save (provisioningState=Succeeded,<br/>outputResources populated)"| DB
    end
```

After deployment completes, each resource in the database contains:

- **`properties.connections`** — user-defined connections to other resources
  (e.g., a container connecting to a Redis cache). These are set by the user in
  the Bicep/ARM template and stored verbatim.
- **`properties.status.outputResources`** — the underlying infrastructure
  resources created during deployment (e.g., Kubernetes Deployments, AWS
  MemoryDB clusters). These are populated by the async backend after the
  `DeploymentProcessor` finishes.
- **`properties.application`** — the resource ID of the parent application.
- **`properties.environment`** — the resource ID of the parent environment.

### Storage Implementations

| Provider     | Backend                                                                      | Usage                              |
|--------------|------------------------------------------------------------------------------|------------------------------------|
| `apiserver`  | Kubernetes CRDs (truncated SHA-256 names; SHA-1 names are read and migrated) | Default for Kubernetes deployments |
| `postgresql` | PostgreSQL (via `pgx/v5`)                                                    | Alternative persistent store       |
| `inmemory`   | Go `map` with mutex                                                          | Testing and development            |

All implementations share the `database.Client` interface
(`Get`, `Save`, `Delete`, `Query`) and store resources as `database.Object`
with the full ARM-style resource ID as the key.

## Server-Side Graph Computation

The `GetGraph` controller in
`pkg/corerp/frontend/controller/applications/getgraph.go` is registered as a
custom action on the `applications` resource type:

```go
// pkg/corerp/setup/setup.go
Custom: map[string]builder.Operation[datamodel.Application]{
    "getGraph": {
        APIController: func(opt apictrl.Options) (apictrl.Controller, error) {
            return app_ctrl.NewGetGraph(opt, *recipeControllerConfig.UCPConnection)
        },
    },
},
```

### Step 1: Fetch the Application and Environment

`GetGraph.Run()` first loads the Application resource from storage to obtain
the linked environment ID. It needs both scopes because Radius resources can
be either application-scoped or environment-scoped.

### Step 2: Discover All Resource Types

The controller calls `ListAllResourceTypesNames()` which queries UCP's resource
provider registry for every registered resource type (e.g.,
`Applications.Core/containers`, `Applications.Datastores/redisCaches`). It
excludes internal types like `Microsoft.Resources/deployments`,
`Radius.Core/environments`, and `Radius.Core/applications`.

The Radius.Core preview controller calls `ListAllResourceTypesAPIVersions()` instead. It reads the same provider list and also returns the API version to use for each type, so it does not send a request for each type to find its API version.

### Step 3: List Resources by Application and Environment

For each discovered resource type, the controller lists resources using the
generic ARM client (`GenericResourcesClient.ListByRootScope`). Resources
are filtered:

- **Application resources**: resources whose `properties.application` matches
  the target application name.
- **Environment resources**: resources whose `properties.environment` matches
  the linked environment name.

The Applications.Core controller lists each resource type two times: one time in the application's root scope and one time in the environment's root scope. The Radius.Core preview controller lists each type one time in the application's root scope. It lists the environment's root scope only if that scope is different, with a case-insensitive comparison. If the scopes are the same, it applies both filters to each resource in the same list. It filters each page before it requests the next page and keeps only the matching resources. If a page request fails, the graph request fails.

### Step 4: Compute the Graph

The `computeGraph()` function in `graph_util.go` is the core algorithm. It
does not return errors — it silently skips corrupted or missing data to produce
partial results rather than failing entirely.

```mermaid
graph TD
    subgraph Input["Input Data"]
        AppRes["Application Resources<br/>(scoped to this app)"]
        EnvRes["Environment Resources<br/>(scoped to linked environment)"]
    end

    subgraph Merge["1. Merge & Deduplicate"]
        AppRes --> Merged["Combined resource list"]
        EnvRes --> Merged
        Merged --> InAppMap["resourcesByIDInApplication map<br/>app resources → true<br/>env-only resources → false"]
    end

    subgraph Resolve["2. Resolve Connections"]
        InAppMap --> ForEachRes["For each resource"]
        ForEachRes --> ConnResolver["connectionsResolver:<br/>parse properties.connections"]
        ForEachRes --> RouteResolver["routesPathResolver:<br/>parse properties.routes<br/>(Gateways)"]
        ConnResolver --> Outbound["Outbound connections"]
        RouteResolver --> Outbound
        ForEachRes --> OutputRes["outputResourcesFromAPIData:<br/>parse status.outputResources"]
    end

    subgraph BFS["3. Breadth-First Expansion"]
        Outbound --> Queue["Queue: start with app-scoped resources"]
        Queue --> Visit["Visit resource, follow connections"]
        Visit -->|"Cloud resource referenced"| CreateEntry["Create graph entry,<br/>mark in-application"]
        Visit -->|"Env resource referenced"| MarkInApp["Mark in-application,<br/>add to queue"]
        Visit --> BiDir["Build bidirectional<br/>adjacency maps"]
    end

    subgraph Build["4. Build Response"]
        BiDir --> FilterInApp["Filter to in-application only"]
        FilterInApp --> AddInbound["Attach inbound connections"]
        AddInbound --> Response["ApplicationGraphResponse"]
    end
```

#### Connection Resolution

Two resolver functions handle different connection types:

- **`connectionsResolver`**: Parses `properties.connections` — a map of named
  connection objects each with a `source` field pointing to a resource ID or
  hostname. Used by containers and similar resources.
- **`routesPathResolver`**: Parses `properties.routes` — an array of route
  objects with a `destination` field. Used by `Applications.Core/gateways`.

The `findSourceResource()` helper supports three resolution strategies:

1. Direct resource ID parsing (if `source` is a valid ARM ID)
2. Hostname lookup (if `source` is a URL, extract hostname and match by
   resource name)
3. Fallback to the raw string (marked as `ErrInvalidSource`)

#### Edge Sources and `Kind`

Every edge on the `Radius.Core/2025-08-01-preview` wire carries a `kind`
discriminator (`ApplicationGraphConnection.kind`, values `Connection` or
`Dependency`). Two sources feed it:

- **`properties.connections`** — author-declared. Every edge emitted from
  this source is tagged `Kind: Connection`.
- **`dependsOn`** — implicit dependencies inferred from Bicep's compiled
  `dependsOn` list. Every edge emitted from this source is tagged `Kind:
  Dependency`. When the same `(source, target)` pair is signaled by both
  the connections block and `dependsOn`, **Connection wins** — exactly
  one edge is emitted, tagged `Connection`.

Today the two producers differ in which sources they consume:

- **Server-side runtime handler**
  (`pkg/corerp/frontend/controller/applications/v20250801preview/graph_util.go`)
  — sees `properties.connections` on stored resources and emits every
  resulting edge as `Kind: Connection`. It also accepts an optional
  `dependsOnEdges` map on `GetGraphRequest` (see below) and merges those
  edges as `Kind: Dependency` through the shared
  [`edges.MergeDependencyEdges`](../../pkg/graph/edges/edges.go) helper.
  Applications.Core (stable) is unchanged and does not carry `kind` on
  the wire.
- **CLI static-graph builder** (`rad app graph app.bicep`,
  [`pkg/cli/graph/modeled.go`](../../pkg/cli/graph/modeled.go)) — also
  reads Bicep's `dependsOn`, so it emits both `Kind: Connection` and
  `Kind: Dependency` edges. Templates that reference another resource
  only via `secretKeyRef` (no `properties.connections` block) still
  surface an implicit dependency edge.
- **CLI enriched deployed mode** (`rad app graph -a <name>
  <path>.bicep`) — combines the two: the CLI compiles the Bicep file,
  extracts its `dependsOn` edges via
  [`cligraph.ExtractDependsOnEdges`](../../pkg/cli/graph/modeled.go), and
  attaches the map to `GetGraphRequest.DependsOnEdges`. The server
  computes the connection-only deployed graph as usual, then merges the
  caller-supplied edges as `Kind: Dependency`.

Both producers share the same extraction primitive
([`pkg/graph/edges/`](../../pkg/graph/edges/)): exclusion of
control-plane types (`Radius.Core/applications`, `Radius.Core/environments`,
`Radius.Core/recipePacks`, plus the legacy `Applications.Core/applications`
and `Applications.Core/environments`), Connection-wins de-duplication, and
reciprocal `Outbound`/`Inbound` mirroring. Excluded types are neither
graph nodes nor edge targets. The server-side exclusion set lives on
`dependsOnExclusionSet` in
[`graph_util.go`](../../pkg/corerp/frontend/controller/applications/v20250801preview/graph_util.go)
and is kept in sync with the CLI-side `excludeResourceTypes` in
[`modeled.go`](../../pkg/cli/graph/modeled.go) by a pinning test.

#### Breadth-First Expansion

The algorithm starts with resources known to be in the application and
traverses outbound connections to discover:

- **Cloud resources** referenced by application resources (e.g., an Azure Redis
  cache) — these get new graph entries created for them.
- **Environment-scoped resources** connected to application resources — these
  are marked as "in the application" and added to the queue for further
  traversal.

This ensures the graph captures the full transitive closure of resources
reachable from the application.

#### Output Resources

For each Radius resource, the algorithm extracts `properties.status.outputResources`
— the underlying infrastructure resources (Kubernetes Deployments, cloud
resources, etc.) that were created during deployment. These are parsed from the
weakly-typed property bag returned by the API.

#### Property Sanitization

Modeled graphs and runtime `Radius.Core/2025-08-01-preview` graphs unconditionally omit `properties.containers[*].env` from `Radius.Compute/containers` nodes. Environment variables can contain credentials or other sensitive values, so this omission is part of the graph projection contract regardless of whether an individual value is marked as secret. Both producers use [`sanitization.OmitContainerEnvironment`](../../pkg/graph/sanitization/properties.go), which returns a deep copy before removing the environment maps so the source resource properties are not mutated.

Modeled graphs are built from the template, so they also remove secrets that the template can hold as text:

- The values in the `data` of `Radius.Security/secrets` and `Applications.Core/secretStores` resources. The names remain. The `diffHash` of these resources covers the redacted properties, so a change to only a value does not mark them as modified.
- The `env` of `Applications.Core/containers`.
- Any property at any depth named `secrets` or `initSql`, or another name in `sensitiveKeyBlocklist` in [`modeled.go`](../../pkg/cli/graph/modeled.go). A container that has one of these names is hidden too.

These rules do not cover a secret written in any other property.

### Data Model

```mermaid
classDiagram
    class ApplicationGraphResponse {
        +resources: ApplicationGraphResource[]
    }
    class ApplicationGraphResource {
        +id: string
        +type: string
        +name: string
        +provisioningState: string
        +connections: ApplicationGraphConnection[]
        +outputResources: ApplicationGraphOutputResource[]
    }
    class ApplicationGraphConnection {
        +id: string
        +direction: Direction
        +kind: ConnectionKind
    }
    class ApplicationGraphOutputResource {
        +id: string
        +type: string
        +name: string
    }
    class Direction {
        <<enum>>
        Outbound
        Inbound
    }
    class ConnectionKind {
        <<enum>>
        Connection
        Dependency
    }

    ApplicationGraphResponse "1" --> "*" ApplicationGraphResource : resources
    ApplicationGraphResource "1" --> "*" ApplicationGraphConnection : connections
    ApplicationGraphResource "1" --> "*" ApplicationGraphOutputResource : outputResources
    ApplicationGraphConnection --> Direction : direction
    ApplicationGraphConnection --> ConnectionKind : kind
```

The types are defined in TypeSpec at `typespec/Radius.Core/applications.tsp`
and generated into `pkg/corerp/api/v20231001preview/` (stable Applications.Core)
and `pkg/corerp/api/v20250801preview/` (Radius.Core preview). The `kind`
field and the `ConnectionKind` enum only exist on the Radius.Core preview
surface; the stable Applications.Core wire is unchanged.

## CLI Display

The `rad app graph` command supports two output formats, driven by the
`--output` flag.

### Text Output (default)

The `display()` function in `pkg/cli/cmd/app/graph/display.go` renders a
human-readable text representation:

1. **Sort** resources: `Applications.Core/containers` first, then alphabetically
   by type, name, and ID.
2. **For each resource**, print:
   - `Name: {name} ({type})`
   - `Connections:` — each connection shown as `source -> destination` with
     direction indicated by the `Direction` field.
   - `Resources:` — each output resource shown as `{name} ({type})`. Azure
     resources are rendered as clickable console hyperlinks to the Azure Portal,
     and AWS resources to the AWS console: the resource's own page when it has
     an ARN, otherwise its service's list page when the type is known.

Example output:

```
Displaying application: test-app

Name: webapp (Applications.Core/containers)
Connections:
  webapp -> redis (Applications.Datastores/redisCaches)
Resources:
  demo (kubernetes: apps/Deployment)

Name: redis (Applications.Datastores/redisCaches)
Connections:
  webapp (Applications.Core/containers) -> redis
Resources:
  redis-aqbjixghynqgg (aws: AWS.MemoryDB/Cluster)
```

### JSON Output (`--output json`)

When `--output json` is specified, the raw `ApplicationGraphResponse` is
serialized directly to JSON via `Output.WriteFormatted()`, preserving the full
API response structure including all resource IDs, types, connections, and
output resources.

## API Wire Format

The graph endpoint is a **custom action** on the Application resource. Two API
versions are live; both flow through the Kubernetes aggregated API
(`api.ucp.dev/v1alpha3`) to UCP, which proxies to the appropriate Applications
RP handler based on the registered resource provider.

### `Applications.Core` (stable)

| Field | Value |
|---|---|
| HTTP Method | `POST` |
| URL | `{rootScope}/providers/Applications.Core/applications/{name}/getGraph?api-version=2023-10-01-preview` |
| Request Body | `{}` (empty JSON object) |
| Response | `ApplicationGraphResponse` (200 OK) |

### `Radius.Core` (preview)

| Field | Value |
|---|---|
| HTTP Method | `POST` |
| URL | `{rootScope}/providers/Radius.Core/applications/{name}/getGraph?api-version=2025-08-01-preview` |
| Request Body | `GetGraphRequest` — `{ "includeIcons": false, "dependsOnEdges": null }` (both fields and the object itself are optional; missing or empty bodies are equivalent to a zero-value request). `dependsOnEdges` is a map keyed by source resource ID, each entry a list of outbound `Kind: Dependency` edges; when present, the server merges them onto the connection-only deployed graph. |
| Response | `ApplicationGraphResponse` (200 OK) — same resources/connections/output-resources as the stable version, plus per-node `iconHash` and (when `includeIcons: true`) a top-level `icons` map from hash to verbatim SVG bytes. Every `ApplicationGraphConnection` also carries a `kind` discriminator (`Connection` or `Dependency`) not present on the Applications.Core wire; see [Edge Sources and Kind](#edge-sources-and-kind). |

## Radius.Core Preview: Icon Enrichment

The Radius.Core handler ([`GetGraphv20250801preview`](../../pkg/corerp/frontend/controller/applications/v20250801preview/getgraph.go))
reuses the shared `ComputeGraphPayload` and then attaches icon metadata before
returning the response.

```mermaid
graph TD
    Request["POST getGraph<br/>body: { includeIcons: bool,<br/>dependsOnEdges?: map }"] --> Compute["computeGraphPayload<br/>(local to v20250801preview)"]
    Compute --> Merge["edges.MergeDependencyEdges<br/>(merges dependsOnEdges as<br/>Kind: Dependency, filtered by<br/>dependsOnExclusionSet)"]
    Merge --> Namespaces["Collect distinct namespaces<br/>from graph.Resources[].type"]
    Namespaces --> ForEachNS["For each namespace"]
    ForEachNS --> GPS["UCP GetProviderSummary<br/>/planes/radius/local/providers/&lt;ns&gt;"]
    GPS -->|"200 with iconHash"| BuildLookup["Build lookup<br/>&lt;ns&gt;/&lt;typeName&gt; → { hash, bytes? }"]
    GPS -->|"404 — provider not in local registry"| Skip["Skip namespace<br/>(nodes fall back to the<br/>product default iconHash)"]
    GPS -->|"Other error"| Fail["Fail the getGraph request"]
    BuildLookup --> Attach["attachIconHashes:<br/>set node.iconHash from lookup<br/>or product default fallback"]
    Skip --> Attach
    Attach -->|"includeIcons: true"| BuildMap["buildIconsMap:<br/>dedupe icons by hash"]
    Attach -->|"includeIcons: false"| Response["ApplicationGraphResponse<br/>(no icons map)"]
    BuildMap --> Response
```

### Fetch, Batch, Dedupe

- **Batching**: `fetchIcons` collects the distinct provider namespaces
  referenced by the graph and issues one `GetProviderSummary` per namespace —
  not one per resource type or per node.
- **Hash vs bytes**: `GetProviderSummary` is called with `IncludeIcons: true`
  only when the caller set `includeIcons: true` on the request. In the default
  hash-only path the UCP client does not fetch icon bytes.
- **Response dedupe**: When `includeIcons: true`, `buildIconsMap` emits at
  most one entry in the top-level `icons` map per distinct `iconHash`,
  regardless of how many nodes reference it. Clients can render every
  referenced icon by iterating `icons` and looking each hash up.

### External Nodes and Missing Providers

`computeGraph` deliberately synthesizes graph entries for connected external
cloud nodes such as `Microsoft.Storage/storageAccounts`. Those namespaces are
not registered in the local Radius resource-type registry, so
`GetProviderSummary` returns 404 for them. `fetchIcons` treats a 404 as "no
icons for this namespace" and continues — the corresponding nodes fall
back to the product default icon's hash (see [Default icon and FR-011
substitution](#default-icon-and-fr-011-substitution) below) so every node
in the response carries a resolvable `iconHash`. Non-404 errors still surface
and fail the graph request. This behavior applies regardless of the
`includeIcons` value.

### Default icon and FR-011 substitution

Every Radius binary embeds a single product-shipped default SVG at
[`deploy/manifest/default-icon.svg`](../../deploy/manifest/default-icon.svg).
The [`pkg/defaults`](../../pkg/defaults/icons.go) Go package exposes
it as `DefaultIcon()` alongside `LookupIcon(resourceType)` for the per-type
icons that `make sync-resource-types` mirrors from `resource-types-contrib` into
[`deploy/manifest/built-in-providers/self-hosted/*.svg`](../../deploy/manifest/built-in-providers/self-hosted/).
The assets themselves are embedded by the assets-only
[`deploy/manifest`](../../deploy/manifest/embed.go) package, because a
`//go:embed` pattern cannot name a path outside its own directory.
The package is imported by three consumers:

1. **Resource-type registration (control plane).** When a manifest arrives
   with no `icon`, both [`initializer/service.go`](../../pkg/ucp/initializer/service.go)
   (built-in manifests) and [`resourcetype_conversion.go`](../../pkg/ucp/api/v20231001preview/resourcetype_conversion.go)
   (CLI-driven ARM PUT) store the product default's hash on the record.
   Bytes are **not** stored — they live in the binary.
2. **Runtime graph icons map.** When `includeIcons: true`, `buildIconsMap`
   in [`getgraph.go`](../../pkg/corerp/frontend/controller/applications/v20250801preview/getgraph.go)
   substitutes the embedded default bytes into the response's `icons` map for
   any hash that matches the default, so the response is self-contained even
   for defaulted types.
3. **Icon endpoint (FR-018).** [`geticon.go`](../../pkg/ucp/frontend/controller/resourceproviders/geticon.go)
   serves the embedded default bytes when the requested URL hash matches the
   stored `IconHash` and the record's `Icon` field is nil — the case that
   holds for every type registered without an icon.

Net effect (happy path): **every registered resource type exposes a non-null
`iconHash`**, and every hash in the response has resolvable bytes (either
from the record or from the embedded default).

### Design decision: icon absence is not an error

The embedded default icon is compiled into every Radius binary from
[`deploy/manifest/default-icon.svg`](../../deploy/manifest/default-icon.svg),
so under normal conditions the fallback above always succeeds. If that
embedded asset ever fails to load (malformed SVG, empty file, unparsable
`defaults.yaml`, or a broken build), the [`pkg/defaults`](../../pkg/defaults/icons.go)
package **logs the failure to stderr and continues** rather than panicking
at process start. Downstream callers then treat "no default available" the
same way they treat "no icon registered for this type": they set
`iconHash` to `nil` on the affected node or record.

Rationale:

- **Icons are cosmetic.** A missing icon degrades the visualization; it does
  not break resource-type registration, graph queries, or CLI graph output.
  Refusing to start the control plane or serve a graph because a decorative
  asset is broken would be a strictly worse experience.
- **One code path, two graphs.** The same rule holds for the control plane's
  runtime graph and the CLI's static graph — both share
  `defaults.DefaultIconHash()`, which returns `nil` when the default is
  unavailable. Callers uniformly forward that `nil` to their output rather
  than substituting an empty-string hash.
- **Failures are still observable.** The init-time log line (`defaults: ...`)
  surfaces in CI logs, `kubectl logs` for `ucpd`/`applications-rp`, and the
  CLI's stderr, so a broken build never fails silently.

The [`pkg/defaults`](../../pkg/defaults/icons.go) package
documents the concrete fallback chain (per-type icon → product default →
`nil`) and the graceful-degradation contract; `DefaultIconHash()` is the single
spelling of that contract used across the registration path
([`resourcetype_conversion.go`](../../pkg/ucp/api/v20231001preview/resourcetype_conversion.go),
[`initializer/service.go`](../../pkg/ucp/initializer/service.go)), the
runtime graph pipeline
([`graphicons.go`](../../pkg/corerp/frontend/controller/applications/v20250801preview/graphicons.go)),
and the static graph builder
([`modeled.go`](../../pkg/cli/graph/modeled.go)).

### Data Model Delta

```mermaid
classDiagram
    class GetGraphRequest {
        +includeIcons?: bool
        +dependsOnEdges?: Map~string,ApplicationGraphConnection[]~
    }
    class ApplicationGraphResponse {
        +resources: ApplicationGraphResource[]
        +icons?: Map~string,string~
    }
    class ApplicationGraphResource {
        +id: string
        +type: string
        +name: string
        +provisioningState: string
        +iconHash?: string
        +connections: ApplicationGraphConnection[]
        +outputResources: ApplicationGraphOutputResource[]
    }

    GetGraphRequest ..> ApplicationGraphResponse : produces
    ApplicationGraphResponse "1" --> "*" ApplicationGraphResource : resources
```

The types are defined in TypeSpec at `typespec/Radius.Core/applications.tsp`
and generated into `pkg/corerp/api/v20250801preview/`. On the happy path
`iconHash` is non-nil for every node — registered types carry their per-type
or defaulted hash from the record, and unregistered types (external cloud
namespaces returning 404 in `fetchIcons`) fall back to the product default.
When the embedded default itself is unavailable, `iconHash` is `nil` for the
affected nodes; see [Design decision: icon absence is not an error](#design-decision-icon-absence-is-not-an-error).

### CLI

`rad app graph` uses this endpoint for deployed and enriched modes. The `--include-icons` flag
threads through to `GetGraphRequest.IncludeIcons`; without it the CLI sends
`nil` and the server defaults to `false`. Text output does not render SVGs;
the flag is intended for programmatic consumers using `-o json`.

The positional argument selects the mode:

| Invocation                                          | Mode              | Behavior                                                                                                                                                                                    |
|-----------------------------------------------------|-------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `rad app graph <name>` or `rad app graph -a <name>` | Deployed          | Calls the Radius.Core `getGraph` endpoint.                                                                                                                                                  |
| `rad app graph <path>.bicep -a <name>`              | Enriched deployed | Compiles the template locally, extracts its `dependsOn` edges, and attaches them to `GetGraphRequest.DependsOnEdges`. The server merges them onto the deployed graph as `Kind: Dependency`. |
| `rad app graph <path>.bicep`                        | Modeled           | Builds the graph offline from the template without contacting the control plane. The modeled graph is type-agnostic, so it covers `Applications.Core` and `Radius.*` templates alike.       |

An explicitly empty `-a`/`--application` value is rejected rather than
falling back to modeled mode.

```bash
# Hash-only: nodes carry iconHash; clients fetch bytes separately by hash.
rad app graph my-app -o json

# Bytes inline: response also includes a deduped icons map (hash → SVG bytes).
rad app graph my-app -o json --include-icons

# Enriched: deployed graph plus dependsOn edges from a local app.bicep.
rad app graph -a my-app ./app.bicep

# Modeled: offline graph built from a local app.bicep.
rad app graph ./app.bicep
```

### Client-side rendering and sanitization boundary

The control plane validates every icon at ingress
([`ValidateIcon`](../../pkg/ucp/datamodel/icon_validation.go) — rejects
`<script>`, `<style>`, `<foreignObject>`, SMIL animation elements
(`<animate>`, `<animateMotion>`, `<animateTransform>`, `<set>`,
`<discard>`), `on*` handlers, `style=` attributes, external
`href` / `xlink:href`, external `url(...)` in
`fill` / `stroke` / `filter` / `mask` / `clip-path` /
`marker` / `marker-start` / `marker-mid` / `marker-end` / `cursor`
(only intra-document `url(#foo)` fragments accepted), CSS escape
sequences (backslashes) in any URL-bearing attribute value,
non-`<svg>` roots, malformed XML, and payloads larger than 32 KiB) and
serves the direct icon endpoint with
`X-Content-Type-Options: nosniff` and a strict CSP
(`default-src 'none'; style-src 'unsafe-inline'; sandbox`). Those headers
neutralize active content in the browser _only when the SVG is loaded as
its own HTTP response_ — for example via `<img src="…/icons/{hash}">` or
by navigating to the URL top-level. Because the paint-server rule
requires every gradient, pattern, filter, mask, and clip-path reference
to point inside the same `<svg>`, an icon that passes validation is a
**closed document**: rendering it never triggers a network fetch, even
when a client renders the bytes inline in the DOM outside the endpoint's CSP.

The graph response's inline `icons` map is a different boundary. When a
client (dashboard, browser extension, third-party UI) pulls SVG bytes out
of that map and injects them into the DOM — `innerHTML`, `dangerouslySetInnerHTML`,
`document.write`, or any equivalent — **no HTTP-level CSP applies to
those bytes**. `ValidateIcon` is intentionally a small allowlist, not a
full SVG sanitizer: it does not attempt to strip every CSS property, URL
form, or presentation attribute that a determined attacker could abuse
against a permissive renderer.

Clients that inline SVG bytes from the `icons` map are therefore
responsible for sanitizing before insertion. The recommended shape:

- Prefer rendering via `<img src="data:image/svg+xml;base64,…">` or via
  the dedicated icon endpoint — the browser treats the SVG as an image
  and does not execute embedded script even if one slipped past ingress.
- If you must inline the markup (e.g. to inherit CSS `currentColor`), run
  the bytes through a well-maintained sanitizer such as [DOMPurify](https://github.com/cure53/DOMPurify)
  configured for SVG before assigning to `innerHTML`.
- Do not treat `ValidateIcon` acceptance as a guarantee of DOM safety.
  Treat every icon byte as untrusted at the render boundary, regardless
  of provenance (user-attached, built-in, or product default).

This split — server validates the ingress contract, client sanitizes at
the render boundary — is the same layering used for user-generated
Markdown, HTML fragments, and every other rich-text surface in the
product.

## Static (modeled) graph

The modeled graph is built locally in the CLI from a Bicep application
definition (`rad app graph app.bicep`) with no control-plane call — see
[`pkg/cli/graph/modeled.go`](../../pkg/cli/graph/modeled.go). Because there
is no registry to query, icons are resolved from the embedded
[`pkg/defaults`](../../pkg/defaults/icons.go) package that both the CLI
and the control plane share:

1. **Per-node `iconHash`**: `buildModeledResource` calls `resolveIconHash`,
   which prefers a per-type hit from `defaults.LookupIcon(type)`, then
   falls back to `defaults.DefaultIconHash()`. The helper returns `nil`
   when neither is available so the node simply appears without an icon —
   see [Design decision: icon absence is not an error](#design-decision-icon-absence-is-not-an-error).
2. **Response `icons` map**: `collectStaticGraphIcons` dedupes by hash and
   emits SVG bytes from the same embedded package. The map has the same
   shape as the runtime graph's, so downstream consumers (the browser
   extension, JSON tooling) treat both flavors uniformly.

Divergence caveat: a CLI shipped in one release may embed different SVGs
than the control plane in another release, so the same type can resolve to
different hashes across the static vs runtime graphs. Icons still render
correctly — they just don't hash-compare across the two graphs. The static
graph's icon set reflects the CLI's build-time snapshot.

### Resources in the template

`readEntry` reads each resource of the compiled template:

| Resource                                                        | Node name           | Shows `properties` |
|-----------------------------------------------------------------|---------------------|--------------------|
| Radius type, or a custom type that a Bicep extension defines    | `properties.name`   | Yes, redacted      |
| AWS type, such as `AWS.S3/Bucket`                               | `properties.alias`  | No                 |
| Azure type, or any other type that no Bicep extension defines   | `name` on the entry | No                 |
| Bicep module                                                    | Not a node          |                    |

An AWS resource can also set `properties.name`, which is the AWS identifier of a resource to take over. The alias still names the node, because it ends the [ID of a resource that Radius deploys](../ucp/aws.md#resource-records-and-alias-ids).

The control plane isn't involved, so every node ID uses a placeholder Radius scope. An Azure resource that the template places in another resource group, or that extends another resource, has that place in its ID, so two resources with the same name stay apart. The ID of a cloud resource therefore doesn't match its ID in the deployed graph, and enriched mode drops `dependsOn` edges to cloud resources.

Only a type that a Bicep extension defines, and that has no alias, shows its `properties`. For any other type the graph can't tell which properties are secret, and the graph can be published where the template is not. The `diffHash` of those nodes also leaves out text, except in `type`, `name`, `alias`, `kind`, `location`, and `sku`. A change to other text in an AWS or Azure resource, such as an instance class, therefore does not mark the node as modified. A change to a number, or an added or removed property, does.

A connection to a resource whose name is an expression is resolved only when its source is the ID expression that Bicep writes for a resource in the same template. Anything else is left out, such as an ID in another resource group, unless `dependsOn` also names the resource. A resource loop is one node, and resources inside a Bicep module are not in the modeled graph.

### Modeled graph output and archival

Outside GitHub Actions, `rad app graph app.bicep` writes `./app-graph.json` without a registry or control-plane connection. With `GITHUB_ACTIONS=true`, it saves to the `radius-graph` OCI archive instead and requires `RADIUS_GRAPH_REGISTRY` plus registry authentication. Missing configuration or persistence failures return an error rather than falling back to a file.

The CLI uses `GITHUB_HEAD_REF`, falling back to `GITHUB_REF_NAME`, as the source-branch namespace and applies `url.QueryEscape` before saving `<encoded-source-branch>/app-graph.json`. The [graph archive adapter](../../pkg/graph/persistence/archive/store.go) requires explicit `statearchive.Archive` injection and provides JSON save/load/list/delete operations, traversal checks, and `persistence.ErrNotFound`. See [durable state archive](state-archive.md) for OCI configuration.

## Notable Details

- **No persistent deployed-graph store**: The deployed graph is computed on every request. There is no caching, materialized view, or graph database for the API query; its latency scales with resource types and resources. Modeled graph artifacts use the separate local-output or OCI archive path described above.

- **Partial results over errors**: `computeGraph()` never returns errors. If a
  resource ID is invalid or data is corrupted, that entry is silently skipped.
  This design prioritizes displaying whatever information is available.

- **Bidirectional connections**: Connections in the API response include both
  `Outbound` (the resource defines the connection) and `Inbound` (another
  resource connects to this one). The algorithm builds an adjacency map in both
  directions during traversal.

- **Transitive inclusion**: Environment-scoped resources that aren't directly
  part of the application are included in the graph if any application-scoped
  resource connects to them (transitively).

- **Cloud resources declared in the template**: An AWS or Azure resource that
  `app.bicep` declares directly is in the modeled graph, but it is in the
  deployed graph only when a Radius resource connects to it by resource ID. The
  controller lists Radius resources only, and finds the ones in the application
  by their `application` property, which cloud resources do not have. Resources
  that a recipe creates are shown as output resources.

- **Resource type discovery**: The controller queries UCP's resource provider
  registry to enumerate all known types, rather than hard-coding a list.
  This allows user-defined types (UDTs) to appear in the graph automatically.

- **API version resolution**: Each resource type is listed with its own API version, so queries succeed even when resource types use different API versions. The Applications.Core controller gets the provider summary of each resource type from UCP and uses the default API version, or the first available version. The Radius.Core preview controller reads the versions from the provider list that it already has and uses the default API version, or the lowest version in sorted order.

- **Cloud portal hyperlinks**: The text display generates console escape
  sequences (`\x1b]8;;`) for clickable hyperlinks from each output resource's
  `portalUrl`. Azure resources link to the resource in the Azure Portal. An AWS
  resource links to its own page in the AWS console, through
  `https://<console host>/go/view?arn=<ARN>`, when its `providerResourceId` is
  an ARN in a partition with a known console: commercial (`aws`), GovCloud
  (`aws-us-gov`), China (`aws-cn`), or European Sovereign Cloud (`aws-eusc`).
  The console host is the one for the ARN's partition. This covers both `AWS.*`
  types and `Terraform.AWS/*` types from Terraform recipes. AWS does not
  document this redirect. A type found not to work is added to
  `resourcePageDenyList` in `pkg/ucp/resources/aws/console.go`. Every other AWS
  resource, including resources with no ARN, deny-listed types, and ARNs in
  other partitions, links to its service's list page in the AWS console, in the
  resource's region. The list page mapping lives in the same file and covers
  both `AWS.*` and `Terraform.AWS/*` types. Resources in the `global` region
  get a list page link only when their console page is global (S3 and IAM).
  GovCloud, China, and European Sovereign Cloud resources link to their own
  partition's console. Resources in the ISO partitions, and types with no
  mapping, get no link.
