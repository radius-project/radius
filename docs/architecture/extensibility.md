# Radius Extensibility Architecture

Radius is extended by registering **resource types** (the API surface) and,
for recipe-backed dynamic types, **recipes** (the implementation that
provisions infrastructure for those types). A Bicep deployment that references
a registered type is routed by UCP according to that type's `Location` record.
When the location has no custom downstream address, UCP uses its default
downstream, which is configured as dynamic-rp. dynamic-rp then either runs the
selected recipe or uses an inert controller for types that declare manual
resource provisioning.

This document covers the three flows that make extensibility work:

1. How resource types are registered.
2. How recipes are registered.
3. How types and recipes are invoked during deployment.

## High-Level View

```mermaid
graph TD
  Author[Resource type author]
  RecipeAuthor[Recipe author / operator]
  CLI["rad CLI<br/>pkg/cli/cmd/resourcetype<br/>pkg/cli/cmd/recipepack"]
  Manifest["Manifest YAML<br/>Radius.&lt;Category&gt;/&lt;type&gt;.yaml"]
  Initializer["UCP initializer<br/>pkg/ucp/initializer"]
  UCP["UCP frontend<br/>pkg/ucp/frontend"]
  DB["Database<br/>System.Resources + Radius resources"]
  Env["Environment<br/>Applications.Core recipes map<br/>or Radius.Core recipePacks refs"]
  RecipePack["Radius.Core/recipePacks<br/>(stores recipe definitions)"]
  Proxy["UCP ProxyController<br/>radius/proxy.go"]
  Location["Location metadata<br/>downstream address + API versions"]
  DynRP["dynamic-rp<br/>pkg/dynamicrp"]
  DynFrontend["dynamic-rp frontend<br/>DefaultAsyncPut/Delete"]
  Queue["Status manager + async queue"]
  Worker["dynamic-rp backend worker"]
  DynCtrl["DynamicResourceController<br/>dynamicrp/backend/controller"]
  Engine["Recipe engine<br/>pkg/recipes/engine"]
  Drivers["Drivers<br/>bicep / terraform"]
  DeploymentEngine["Deployment engine<br/>(Bicep driver)"]
  Infra[Target infrastructure]

  Author --> Manifest
  Manifest --> CLI
  Manifest --> Initializer
  CLI --> UCP
  UCP --> DB
  Initializer --> DB
  RecipeAuthor --> CLI
  CLI --> Env
  Env --> DB
  RecipeAuthor --> RecipePack
  RecipePack --> DB
  Env --> RecipePack

  UCP --> Proxy
  Proxy --> Location
  Location --> DB
  Proxy --> DynRP
  DynRP --> DynFrontend
  DynFrontend --> Queue
  Queue --> Worker
  Worker --> DynCtrl
  DynCtrl --> Engine
  Engine --> Env
  Engine --> Drivers
  Drivers --> DeploymentEngine
  Drivers --> Infra
```

### Key Components

- **Resource type manifest** — YAML describing the namespace
  (`Radius.<Category>`), one or more types, API versions, OpenAPI schemas, and
  capabilities. Source of truth for the type.
- **UCP `System.Resources` provider** — internal provider that owns the
  `resourceProviders`, `resourceTypes`, `apiVersions`, and `locations`
  resources used for routing and validation.
- **dynamic-rp** — the generic resource provider that handles registered
  resource types routed to the default downstream instead of to a dedicated RP
  ([dynamic-rp.md](dynamic-rp.md)).
- **Environment** — holds the recipe references used by the engine. The
  `Applications.Core/environments` path uses a per-type recipe map
  (`properties.recipes[<type>][<recipeName>]`); the newer
  `Radius.Core/environments` path uses `properties.recipePacks` references and
  optional `properties.recipeParameters` overrides.
- **Recipe pack** — `Radius.Core/recipePacks` resource whose
  `properties.recipes[<type>]` entries store recipe kind, location,
  parameters, and `plainHttp` for the `Radius.Core` environment path.
- **Recipe engine** — selects a driver and runs the recipe to produce
  resources, values, and secrets.

## Resource Type Registration

A resource type is registered by writing its manifest into UCP under the
`System.Resources` provider. There are two paths to do this. They produce
equivalent database records but are not interchangeable: Path A
(`rad resource-type create`) registers custom, user-defined types against a
running cluster, while Path B (the UCP initializer) runs only at UCP pod
startup and registers the built-in and bundled types that ship with Radius.

### Path A: `rad resource-type create`

Used by authors registering types into an existing cluster.

- Command: [pkg/cli/cmd/resourcetype/create/create.go](../../pkg/cli/cmd/resourcetype/create/create.go)
- Manifest parse / validate: [pkg/cli/manifest/validation.go](../../pkg/cli/manifest/validation.go), [pkg/cli/manifest/parser.go](../../pkg/cli/manifest/parser.go)
- Provider + types + API versions + location calls: [pkg/cli/manifest/registermanifest.go](../../pkg/cli/manifest/registermanifest.go)
- UCP client: `pkg/ucp/api/v20231001preview`

`rad resource-type create` calls UCP through the generated client factory in
this order:

1. `EnsureResourceProviderExists` — fetch the namespace (e.g.
  `Radius.Compute`), or create the resource provider and an empty location if
  it does not exist.
2. `RegisterType` — register each selected type from the manifest.
3. `ResourceTypesClient.BeginCreateOrUpdate` — create the type (e.g.
   `containers`) with its capabilities, default API version, and description.
4. `APIVersionsClient.BeginCreateOrUpdate` — create one entry per API version
   with the OpenAPI schema attached.
5. `LocationsClient.BeginCreateOrUpdate` — update the location resource so the
   type appears under that location, optionally with a downstream `address`
   that points UCP at a specific RP. If no address is set, UCP routes to its
   default downstream (dynamic-rp).

All types in a namespace share one location record, and UCP startup or another
user can save it at the same time. So the CLI reads the location, adds its
types, and saves it with an `If-Match` header, or with `If-None-Match: *` if the
location does not exist yet. If something else saved the location in between,
UCP rejects the save, and the CLI reads the location again and retries. The CLI
never removes other types from the location, and it keeps the location's
`address` when the manifest does not set one. The hidden
`rad resource-provider create` command updates the location in the same way.

### Path B: UCP initializer

Used during control-plane startup to seed built-in and bundled types.

- Service: [pkg/ucp/initializer/service.go](../../pkg/ucp/initializer/service.go)
- Built-in core schemas: [pkg/ucp/initializer/radius_core_openapi.go](../../pkg/ucp/initializer/radius_core_openapi.go)

The initializer scans a manifest directory, merges files by namespace (so
`containers.yaml` and `persistentVolumes.yaml` collapse into one
`Radius.Compute` provider), and writes `ResourceProvider`, `ResourceType`,
`APIVersion`, `Location`, and `ResourceProviderSummary` records **directly to
the database**, bypassing the HTTP API and async queue. This path exists so
the cluster boots into a known good state without going through itself.

The initializer runs on every start, not only on the first install, and users
can add their own types to a built-in namespace. Each start applies these rules:

- The release owns the types in its manifests and the location `address`.
  Startup overwrites them, so a change to a built-in type made through Path A
  lasts until the next restart.
- A type that a user added stays registered. API writes set `updatedApiVersion`
  on the type's record and the initializer leaves it empty, which is how startup
  tells a user's type from a built-in one.
- When a release drops a type but still ships others in its namespace, startup
  removes the type from the `Location` and `ResourceProviderSummary` records. It
  stays if a user registered it through Path A since the last start.

The provider, location, and summary records are saved with an ETag check, so
startup does not discard a write by an API request or another UCP replica. If a
record becomes too large to store, startup leaves out the largest user types and
logs an error that names them.

### Storage Layout

All records live under the local Radius plane:

```text
/planes/radius/local/providers/System.Resources/resourceProviders/<Namespace>
  /resourceTypes/<typeName>
    /apiVersions/<version>
  /locations/<locationName>
```

The `Location` resource is what UCP consults at request time to decide where
to proxy a request for that type.

### Registration Flow

```mermaid
sequenceDiagram
  participant Dev as Author
  participant CLI as rad CLI
  participant UCP as UCP frontend
  participant DB as Database (System.Resources)
  participant Init as UCP initializer

  Note over Dev,Init: Path A — interactive
  Dev->>CLI: rad resource-type create --from-file foo.yaml
  CLI->>CLI: ValidateManifest
  CLI->>UCP: ResourceProviders.Get
  opt Provider missing
    CLI->>UCP: ResourceProviders.CreateOrUpdate
    CLI->>UCP: Locations.CreateOrUpdate (empty location)
  end
  CLI->>UCP: ResourceTypes.CreateOrUpdate
  CLI->>UCP: APIVersions.CreateOrUpdate (per version)
  CLI->>UCP: Locations.Get
  CLI->>UCP: Locations.CreateOrUpdate with If-Match (attach type)
  UCP->>DB: persist records

  Note over Dev,Init: Path B — startup seed
  Init->>Init: read manifest directory, merge by namespace
  Init->>DB: write ResourceProvider / Type / APIVersion / Location directly
```

## Recipe Registration

`Applications.Core/environments` resources store recipes as entries on the
environment itself, keyed by the resource type the recipe targets. That is not
the only recipe storage model in the current code: `Radius.Core/recipePacks`
are first-class resources, and `Radius.Core/environments` reference them
through `properties.recipePacks`.

- Environment client: `pkg/cli/clients` (`CreateOrUpdateEnvironment`)
- Environment data model / properties: `pkg/corerp/datamodel`, `pkg/corerp/api/v20231001preview`
- Recipe pack resource model: [pkg/corerp/datamodel/recipepack.go](../../pkg/corerp/datamodel/recipepack.go), [pkg/corerp/setup/setup.go](../../pkg/corerp/setup/setup.go)

Registering a recipe on an `Applications.Core/environments` resource means
including it in a PUT of the whole environment resource: the API replaces
`properties.recipes` wholesale rather than merging entries. Each entry under
`properties.recipes[<resourceType>][<recipeName>]` is a `BicepRecipeProperties`
or `TerraformRecipeProperties` value carrying `TemplateKind`, `TemplatePath`,
optional `TemplateVersion` / `PlainHTTP`, and any `Parameters`.

The resulting `Applications.Core/environments` shape stores a single recipe per
resource type under `properties.recipes[<type>].default`:

```yaml
properties:
  recipes:
    Radius.Data/redisCaches:
      default:
        templateKind: bicep
        templatePath: ghcr.io/.../redis:1.0.0
        parameters: { ... }
```

The same `properties.recipes` map is edited directly — for example by Bicep
that defines an `Applications.Core` environment, or through the environment
API. There is no longer a CLI command that performs the merge and update;
`rad recipe-pack` commands operate on the `Radius.Core/recipePacks` model
described below.

For the `Radius.Core` environment path, recipe definitions are stored on
`Radius.Core/recipePacks` resources. An environment references those packs by
ID and optionally overrides their parameters per resource type:

```yaml
# Radius.Core/environments
properties:
  recipePacks:
    - /planes/radius/local/resourceGroups/default/providers/Radius.Core/recipePacks/data-recipes
  recipeParameters:
    Radius.Data/redisCaches:
      size: standard
```

```yaml
# Radius.Core/recipePacks (referenced above)
properties:
  recipes:
    Radius.Data/redisCaches:
      kind: bicep
      source: ghcr.io/.../redis:1.0.0
      plainHttp: false
      parameters: { ... }
```

During recipe loading,
[configloader.LoadRecipe](../../pkg/recipes/configloader/environment.go)
fetches the environment's recipe pack IDs, finds the first pack with a recipe
whose key matches the resource type, and reconciles that recipe's parameters
with environment-level `recipeParameters` for the same type.

Recipe names are selected by the resource being deployed. For dynamic
resources, omitting `properties.recipe` does not disable recipes;
[DynamicResource.GetRecipe](../../pkg/dynamicrp/datamodel/dynamicresource.go)
returns a recipe named `default` when the property is absent. That means an
environment recipe named `default` is the implicit convention for resource
types that should work without an explicit recipe block.

## Deployment Invocation

Once the type exists and its selected dynamic-rp path has the required backing
configuration, a user deploys a Bicep file that references the type. For a
recipe-backed type this means an environment recipe map entry or recipe pack
definition exists; for a manual-provisioning type no recipe is required. For
example:

```bicep
resource cache 'Radius.Data/redisCaches@2025-08-01-preview' = {
  name: 'mycache'
  properties: {
    environment: env.id
    application: app.id
    recipe: { name: 'default' }
  }
}
```

The full invocation chain is:

```mermaid
sequenceDiagram
  participant User
  participant DE as Deployment engine
  participant UCP as UCP ProxyController
  participant DB as Database
  participant DynFE as dynamic-rp frontend
  participant Async as Status manager / Queue
  participant Worker as dynamic-rp backend worker
  participant DynCtrl as DynamicResourceController
  participant RecipeCtrl as RecipePutController / portableresources CreateOrUpdate
  participant CfgLoader as configloader
  participant Eng as Recipe engine
  participant Drv as bicep or terraform driver
  participant Infra as Target infra

  User->>DE: rad deploy app.bicep
  DE->>UCP: PUT /planes/radius/local/.../Radius.Data/redisCaches/mycache?api-version=...
  UCP->>DB: lookup Location for Radius.Data/redisCaches
  DB-->>UCP: Location (address = dynamic-rp URL or empty)
  UCP->>DynFE: proxy PUT (default downstream when no address)
  DynFE->>DB: save accepted resource
  DynFE->>Async: queue async PUT operation
  DynFE-->>UCP: 201/202 ARM async response
  UCP-->>DE: proxied ARM async response
  Async->>Worker: dequeue operation
  Worker->>DynCtrl: dispatch to default controller
  DynCtrl->>DynCtrl: validate body against APIVersion schema
  DynCtrl->>DynCtrl: select controller from capabilities
  alt ManualResourceProvisioning
    DynCtrl->>DynCtrl: NewInertPutController (no recipe run)
  else default (recipe-backed)
    DynCtrl->>RecipeCtrl: NewRecipePutController
    RecipeCtrl->>CfgLoader: LoadConfiguration(environmentID, applicationID, resourceID)
    RecipeCtrl->>Eng: Execute(ResourceMetadata, PrevState)
    Eng->>CfgLoader: LoadConfiguration(ResourceMetadata)
    Eng->>CfgLoader: LoadRecipe(environmentID, resourceType, recipeName)
    CfgLoader-->>Eng: EnvironmentDefinition (Driver, TemplatePath, ...)
    Eng->>Eng: lookup driver by EnvironmentDefinition.Driver
    Eng->>Drv: driver.Execute
    Drv->>Infra: provision (Bicep via deployment engine / Terraform via tf binary)
    Drv-->>Eng: RecipeOutput (resources, values, secrets)
    Eng-->>RecipeCtrl: RecipeOutput
    RecipeCtrl->>DB: apply recipe output and save updated resource/status
  end
```

### How UCP Routes The Request

[pkg/ucp/frontend/controller/radius/proxy.go](../../pkg/ucp/frontend/controller/radius/proxy.go)
implements `ProxyController.Run`. For every request to a Radius-plane resource
it calls
[resourcegroups.ValidateDownstream](../../pkg/ucp/frontend/controller/resourcegroups/util.go),
which loads the `Location` for the resource type and reads
`location.Properties.Address`. If the address is set, UCP proxies to that URL;
otherwise it falls back to the `defaultDownstream` configured at startup,
which in practice is dynamic-rp ([pkg/ucp/config.go](../../pkg/ucp/config.go)).

This is the extension point that allows both dynamic and dedicated resource
providers. A location with no address uses dynamic-rp; a location with an
address routes to the RP implementation at that URL. UCP still validates the
registered type and API version in both cases before forwarding the request.

After proxying a mutating top-level resource request that
`ProxyController.ShouldTrackRequest` accepts, UCP may also update tracked
resource state. If the downstream response is terminal it tries to update the
tracked resource synchronously; otherwise it queues a background tracked
resource update. This is separate from the dynamic-rp recipe operation queue.

### How dynamic-rp Picks A Path

[pkg/dynamicrp/backend/controller/dynamicresource.go](../../pkg/dynamicrp/backend/controller/dynamicresource.go)
hosts the generic async controller. It:

1. Looks up the `ResourceType` / `APIVersion` and validates the incoming body
   against the schema.
2. Reads the type's capabilities and the operation method (PUT / DELETE).
3. Returns an inert controller when the type declares
   `ManualResourceProvisioning` (resources whose state is provided by the
   caller, not provisioned by a recipe), or a recipe-backed controller
   otherwise:
   - PUT → [putrecipe.go](../../pkg/dynamicrp/backend/controller/putrecipe.go) →
     `portableresources/backend/controller.NewCreateOrUpdateResource`
   - DELETE → [deleterecipe.go](../../pkg/dynamicrp/backend/controller/deleterecipe.go)

The dynamic-rp frontend handles the first half of the async operation. Its PUT
route uses `defaultoperation.NewDefaultAsyncPut`, which converts the request,
runs update filters, saves the accepted resource, queues the async operation,
and returns the ARM async response. The backend worker later dispatches that
queued operation to the default controller registered in
[pkg/dynamicrp/backend/service.go](../../pkg/dynamicrp/backend/service.go).

Dynamic resources also use schema annotations for sensitive input handling.
The frontend encryption filter fetches the resource schema, finds fields marked
with `x-radius-sensitive`, and encrypts those property values before the
accepted resource is stored. During backend processing,
`CreateOrUpdateResource` decrypts a recipe-only copy of those values, persists
a redacted resource, and passes the decrypted copy to the recipe engine. This
keeps recipe input usable without storing sensitive plaintext.

### How The Recipe Runs

[pkg/portableresources/backend/controller/createorupdateresource.go](../../pkg/portableresources/backend/controller/createorupdateresource.go)
assembles a `recipes.ResourceMetadata` (environment ID, application ID, the
resource's own ID and properties, and any connected-resource metadata) and
calls `engine.Execute`.

The engine
([pkg/recipes/engine/engine.go](../../pkg/recipes/engine/engine.go)) then:

1. Loads runtime configuration for the environment via
   [`configloader.LoadConfiguration`](../../pkg/recipes/configloader/environment.go).
2. Skips driver execution when the environment is simulated.
3. Loads the recipe definition via
   [`configloader.LoadRecipe`](../../pkg/recipes/configloader/environment.go).
   For `Applications.Core` environments, this fetches the environment, looks
   up `Properties.Recipes[resourceType][recipeName]`, and returns an
   `EnvironmentDefinition` whose `Driver` field is the `TemplateKind` string.
   For `Radius.Core` environments, this fetches the referenced recipe packs,
   finds the definition keyed by the resource type, applies matching
   environment-level recipe parameter overrides, and maps `Kind` /
   `Source` into the same `EnvironmentDefinition` shape.
4. Selects the driver from the engine's `Drivers` map keyed by
   `EnvironmentDefinition.Driver`
   (see
   [pkg/recipes/controllerconfig/config.go](../../pkg/recipes/controllerconfig/config.go) —
   `recipes.TemplateKindBicep` maps to the bicep driver, `TemplateKindTerraform`
   to the terraform driver).
5. Loads any driver-required secrets through `DriverWithSecrets` and the
    environment's configured secret stores.
6. Calls `driver.Execute`. The bicep driver hands the template to the
   deployment engine; the terraform driver shells out to the terraform binary.
7. Returns a `RecipeOutput` (`Resources`, `Values`, `Secrets`) to the
  controller.

The dynamic resource processor records deployed resources and computed values
under status. It uses the registered schema as a filter when copying computed
values back into top-level resource properties, so recipe output only becomes
user-visible when the property name exists in the schema and is not one of the
basic Radius properties. The processor does not currently validate dynamic
recipe output against the full registered schema;
[pkg/dynamicrp/backend/processor/dynamicresource.go](../../pkg/dynamicrp/backend/processor/dynamicresource.go)
contains a TODO noting that schema-driven output validation is bypassed.

### Bicep Recipe Resource Deletion

For Azure resources, the [resource client](../../pkg/portableresources/processors/resourceclient.go) gets API versions for the exact resource type, including child and extension types. Provider metadata does not list many nested child types, such as `storageAccounts/fileServices/shares`. If the exact type is not listed, Radius uses the nearest listed parent type, such as `storageAccounts/fileServices` and then `storageAccounts`. It tries the default version first only if that version is in the provider's supported version list. It then tries the other listed versions in provider order, without duplicates or empty entries. A missing or unlisted default does not prevent fallback.

Before each DELETE, Radius sends a read-only GET with the candidate version to the exact resource ID. This uses the target resource's ARM route, not the cluster or control-plane region. It also works for global resources and child resources that do not return their own location. The provider's separate `apiVersions` and `locations` lists do not prove version-specific regional support. A successful GET checks the read route; it does not guarantee that DELETE will accept the same version. If the initial GET or DELETE returns HTTP 400 with ARM code `NoRegisteredProviderFound` or `InvalidApiVersionParameter`, Radius tries the next candidate. It never changes versions after Azure accepts a deletion operation. If all candidates fail, Radius returns the last rejection with resource context.

This check requires resource read permission as well as delete permission. Permission errors, network errors, unknown routes, and other failures stop the operation instead of selecting another version. A GET or initial DELETE with HTTP 404 and code `ResourceNotFound`, `ResourceGroupNotFound`, `ParentResourceNotFound`, or `RoleAssignmentNotFound` means cleanup is already complete. For `Microsoft.Network` resources, HTTP 404 with code `NotFound` also confirms absence. Other errors do not prove absence.

If deletion polling returns HTTP 404, or an HTTP 200 operation result with code `Canceled` or `CanceledAndSupersededDueToAnotherOperation`, Radius checks the target resource with the same API version. A missing or superseded operation does not prove that the target is gone. Cleanup succeeds only if that GET confirms resource absence. If the resource remains, Radius returns the polling error. If the GET fails for another reason, Radius retains both errors. This check does not send another DELETE or switch API versions.

The Bicep driver starts one delete worker per distinct managed output resource. Explicit recipe outputs and deployment inventory can list the same resource; duplicate entries must not start overlapping deletes. The driver removes duplicates at deletion time, so this also covers saved state and redeploy garbage collection. Azure IDs match without case and with or without an Azure plane prefix. Other resource IDs retain case-sensitive matching.

The workers run in parallel without dependency ordering, so the driver retries most deletion failures. Dependency failures can have many HTTP statuses, for example `400 InUseSubnetCannotBeDeleted` from Azure, or `200` from a long-running operation that ends in the `Failed` state. Only permanent authentication and authorization failures stop retries at once with `RecipeDeletionFailed`: HTTP 401 and 403 responses from Azure or Kubernetes, and the ARM error codes `AuthenticationFailed`, `AuthorizationFailed`, `InvalidAuthenticationToken`, `InvalidAuthenticationTokenTenant`, and `LinkedAuthorizationFailed`. Context cancellation and deadline errors also stop retries. `deleteRetryCount` limits retries after the first attempt, and `deleteRetryDelaySeconds` sets the delay between attempts. The driver does not wait after the last attempt, and cancellation interrupts a pending delay. Retry logs include the resource ID, attempt number, delay, and last error. Each output resource retries on its own, so a failure on one resource does not stop the deletion of the others. When any deletion fails, the `RecipeDeletionFailed` error lists every failed resource with its attempt count and last error.

The Bicep driver deletes tracked recipe resources on resource deletion and removes obsolete resources after an update. If removing obsolete resources fails after a successful update, the driver still returns the deployment output with a `RecipeGarbageCollectionFailed` error. The driver also reports which previous output resources it failed to delete. The resource controller saves the new output resources together with only those, then fails the operation, so the next deployment or delete retries the deletion without touching resources that were already deleted. For Azure Key Vault, ARM does not support direct deletion of `Microsoft.KeyVault/vaults/secrets`. When the same deletion batch contains both a secret and its Radius-managed parent vault, the driver deletes the vault instead of sending a separate secret DELETE. The batch waits for vault deletion to finish and reports a failure if vault deletion fails. Azure soft-delete retention still applies; this operation does not purge the vault or its secrets.

The parent match uses ARM-form paths, so a plain ARM ID can match an Azure UCP-qualified ID for the same resource. Only Azure plane prefixes are removed; subscription and resource group scopes remain part of the match. This rule does not apply if the vault remains in the current recipe output, is unmanaged, or is absent from the deletion batch. It does not ignore HTTP 405 errors, change secret values, or transfer resource ownership. Removing a tracked secret while retaining its vault still uses the existing direct deletion path.

AWS creates some resource types on its own, such as `AWS::EC2::Image` and `AWS::Bedrock::FoundationModel`. These read-only types are listed in [`pkg/aws/awstypes`](../../pkg/aws/awstypes/). When a recipe returns an output resource of a listed read-only type, Radius still tracks it as an output resource but marks it as not managed by Radius. The type match ignores case. Radius therefore leaves the resource in AWS on resource deletion, and also when a redeploy drops it from the recipe output. Other AWS types and non-AWS resources are unchanged.

### Recipe Secret Outputs

Recipe **secret** outputs (`RecipeOutput.Secrets`) are handled separately from
computed values, and are never persisted on the owning resource — not as
plaintext and not as ciphertext. A resource type declares its recipe secrets with
a top-level `secrets` object property in its schema. The block reserves a
read-only `name` sub-property (the reference to the managed secret) and declares
one read-only sub-property per secret key the recipe produces:

```yaml
properties:
  host:
    type: string
    readOnly: true
  secrets:
    type: object
    properties:
      name:
        type: string
        readOnly: true
      connectionString:
        type: string
        readOnly: true
```

The `secrets` block itself is intentionally not marked `readOnly`, so it can hold
both recipe secret outputs (read-only, materialized) and, in future, writable
secret inputs; each sub-property's own `readOnly` flag is the discriminator.

After a recipe runs, the dynamic processor
([pkg/dynamicrp/backend/processor/dynamicresource.go](../../pkg/dynamicrp/backend/processor/dynamicresource.go)):

1. Reads the schema's `secrets` block via
   [`schema.GetSecretsBlock`](../../pkg/schema/secrets.go) to determine whether
   the resource type opts into secret materialization. Declaring a `secrets`
   block is what makes `secrets.name` a referenceable read-only property; the
   declared read-only sub-properties (excluding the reserved `name`) document
   the type's expected secret surface but do not filter what is materialized.
2. If the type declares a `secrets` block, materializes **all** of the recipe's
   secret outputs — not just those whose keys are declared. The declared keys
   are advisory, so a recipe (for example a direct AVM module) that emits an
   additional sensitive output the type author did not anticipate is not
   silently dropped. When the type declares no `secrets` block, recipe secret
   outputs are dropped, never stored.
3. Materializes a single Radius-managed `Radius.Security/secrets` resource for
   the owner via
   [pkg/dynamicrp/backend/secret](../../pkg/dynamicrp/backend/secret). The
   managed secret's name is derived deterministically from the owner via
   [`secret.ManagedSecretName`](../../pkg/dynamicrp/backend/secret/materializer.go)
   as `<owner-name>-<short-hash>-secrets`, where the short hash of the owner's
   fully-qualified resource ID disambiguates owners that share a name but differ
   in resource type or scope within a resource group. The managed secret carries
   the owner's environment and application, and holds the secret key/values as
   its sensitive `data`. Because it is a normal `Radius.Security/secrets`
   resource, it flows through the usual encrypt-at-rest → recipe → Kubernetes
   Secret → redact path, so the plaintext lives only in the backing Kubernetes
   Secret.
4. Sets the reserved `secrets.name` reference on the owner
   (`properties.secrets.name`) to the managed secret's name. The secret data
   values are never populated on the owner.

A recipe produces secret outputs in one of two ways. A wrapped recipe returns them
under `result.secrets`. A direct module (for example an AVM Bicep or Terraform
module) maps them with a nested `secrets` object inside the recipe pack's `outputs`
field, for example `outputs: { host: 'name', secrets: { connectionString: 'primaryConnectionString' } }`.
An entry under `secrets` always routes its named module output to the recipe's
secrets regardless of whether the module itself declared it sensitive, whereas a
top-level (non-`secrets`) `outputs` entry only routes an output to secrets when the
module marks it sensitive (`@secure()` in Bicep, `sensitive = true` in Terraform).
The API models `outputs` as an untyped map; the versioned-to-datamodel converter and
the recipe config loader split the nested `secrets` object back out via
`v20250801preview.SplitRecipeOutputs`, and `pkg/recipes/util.ApplyOutputsMapping`
applies the resulting mappings.

The dynamic processor preserves string secret outputs unchanged and skips nil outputs. It encodes non-string outputs as JSON before passing them to the managed secret. Consumers of object and array outputs must parse JSON rather than Go-formatted text. If JSON encoding fails, processing stops with an error before secret materialization.

A consuming Recipe receives each connection as `context.resource.connections.<name>`. Normal resource properties remain under `properties`, while managed output references are exposed separately under `secrets.<key>.source` and `secrets.<key>.key`. When building this context, Radius follows the producer's `properties.secrets.name` reference, reads the managed `Radius.Security/secrets` resource from the database, and derives one `{ source, key }` reference from each `properties.data` key. The managed Secret remains the source of truth; Radius does not persist a duplicate reference map or decrypt its values. This lets Container Recipes generate normal and secret-backed connection variables from a single connection to the producer without reading plaintext from owner state. Older Recipes safely ignore the additional `secrets` map.

The public resource contract remains unchanged: `properties.secrets.name` is the managed Secret name for an explicitly authored custom `secretKeyRef`, and the declared secret-key properties remain read-only schema metadata. There is no `properties.secrets.id`; Radius derives the full source ID while constructing Recipe connection context. For example:

```bicep
env: {
  KAFKA_CONNECTIONSTRING: {
    valueFrom: {
      secretKeyRef: { key: 'connectionString', secretName: kafka.properties.secrets.name }
    }
  }
}
```

When the owner resource is deleted, its delete controller cascade-deletes the
managed secret. `secrets` is treated as a framework-owned basic property (see
`pkg/resourceutil.BasicProperties`) so it is never overwritten by generic
recipe-output copying.

**Binding is lazy, and materialization is non-blocking.** The materializer
issues an accepted PUT for the managed secret and returns without waiting for
that secret's own asynchronous provisioning to finish — it deliberately does not
poll to completion, because that would hold a processing worker while the managed
secret's provisioning waits for another worker from the same pool (a starvation /
deadlock hazard). As a result the owner's operation can reach `Succeeded` before
the backing Kubernetes Secret exists. This is safe for the normal case: a
consuming container references the secret via `secretKeyRef`, which Kubernetes
resolves lazily and retries until the Secret appears, so a brief materialization
lag self-heals. The residual gap is a *permanent* managed-secret provisioning
failure — the owner is already `Succeeded`, nothing reconciles it, and the error
only surfaces when the consumer tries to bind at connect time. Making the owner's
success depend on the managed secret being deployed, without blocking a worker
(an async reconcile / requeue that verifies the secret before marking the owner
`Succeeded`), is a planned follow-up.

Secret **inputs** (Scenario 1) are unrelated and already handled by the
`x-radius-sensitive` encryption filter described under
[How dynamic-rp Picks A Path](#how-dynamic-rp-picks-a-path). Re-fetching a
secret's live value from a cloud provider at bind time (Scenario 2) is not yet
supported: `SecretValueReference` currently carries only a stored value.

## Delete Invocation

DELETE follows the same UCP routing, dynamic-rp frontend, async queue, and
`DynamicResourceController` selection path as PUT. The recipe-backed branch
delegates to [deleterecipe.go](../../pkg/dynamicrp/backend/controller/deleterecipe.go),
which constructs the shared `DeleteResource` controller.

```mermaid
sequenceDiagram
  participant UCP as UCP ProxyController
  participant DynFE as dynamic-rp frontend
  participant Async as Status manager / Queue
  participant Worker as dynamic-rp backend worker
  participant DynCtrl as DynamicResourceController
  participant DeleteCtrl as RecipeDeleteController / DeleteResource
  participant Eng as Recipe engine
  participant Drv as bicep or terraform driver
  participant DB as Database

  UCP->>DynFE: proxy DELETE
  DynFE->>Async: queue async DELETE operation
  DynFE-->>UCP: ARM async response
  Async->>Worker: dequeue operation
  Worker->>DynCtrl: dispatch to default controller
  DynCtrl->>DynCtrl: select controller from capabilities
  alt ManualResourceProvisioning
    DynCtrl->>DB: NewInertDeleteController deletes resource record
  else default (recipe-backed)
    DynCtrl->>DeleteCtrl: NewRecipeDeleteController
    DeleteCtrl->>DB: load stored resource and output resources
    DeleteCtrl->>Eng: Delete(ResourceMetadata, OutputResources, PendingDeployments)
    Eng->>Drv: driver.Delete
    opt Pending Bicep deployments
      Drv->>Drv: recover final owned-resource inventory
      Drv->>DeleteCtrl: PersistCleanup
      DeleteCtrl->>DB: save recovered IDs and remaining pending entries
    end
    Drv->>Drv: delete stored output resources
    Drv-->>Eng: deletion complete
    DeleteCtrl->>DB: delete resource record
  end
```

`DeleteResource` skips driver deletion after a recipe setup failure only when no stored output resources or pending deployments remain. Otherwise it passes both cleanup fields to the driver. Before deleting infrastructure, the Bicep driver must recover final, explicit inventory for pending deployments and save the recovered IDs through the controller. Unknown inventory blocks deletion; a missing list is not an empty inventory. A forced delete skips pending deployments it can't recover and reports them in the operation status as `properties.skippedRecipeDeployments`. The Radius resource record is removed only after cleanup succeeds. See [failed deployment inventory](deployment-engine.md) for how redeploys and forced deletes handle pending deployments.

## Invariants

- The contract between UCP and any RP (built-in or dynamic) is `Location`
  routing on the resource type — never type-specific switching in UCP.
- dynamic-rp must remain type-agnostic. Schema validation and capability
  inspection drive behavior; there is no per-type code path here.
- For the `Applications.Core` path, recipes are owned by the environment, not
  the type. A type with no recipe registered for the environment fails at
  `LoadRecipe` with `RecipeNotFoundFailure`. For the `Radius.Core` path,
  recipes are stored on `Radius.Core/recipePacks`, and the environment owns
  the list of recipe pack references and per-type parameter overrides.
- Dynamic resources default to recipe name `default` when `properties.recipe`
  is omitted.
- The driver lookup key is the recipe's `templateKind` for
  `Applications.Core` recipes and the mapped `kind` for
  `Radius.Core` recipe packs. Adding a new driver means registering it in the
  engine's `Drivers` map.
- Dynamic recipe output only becomes user-visible resource properties when
  those properties exist in the registered schema and are not basic Radius
  properties such as `application` or `environment`.
- Recipe **secret** outputs are never stored on the owning resource. They are
  materialized into a managed `Radius.Security/secrets` resource, and the owner
  exposes only the reserved read-only `secrets.name` reference. A resource type
  opts in by declaring a `secrets` block in its schema; once it does, **all** of
  the recipe's secret outputs are materialized (the declared keys are advisory
  and do not filter). A type that declares no `secrets` block has its recipe
  secret outputs dropped.
- Sensitive input fields marked by schema annotations are encrypted by the
  frontend filter when the accepted resource is first stored. During backend
  processing the recipe controller decrypts an in-memory copy for recipe
  execution and then persists a redacted resource with those fields set to
  `nil`, so the durable resource record retains neither plaintext nor
  ciphertext for sensitive fields.

## Change This Safely

- Adding a new built-in resource type: add a manifest, register it through the
  CLI or initializer, and (if it has default recipe-backed behavior) wire a
  recipe through the environment recipe map or a recipe pack used by tests.
- Adding a new recipe driver: implement `recipes/driver.Driver`, register it
  in [controllerconfig/config.go](../../pkg/recipes/controllerconfig/config.go),
  and pick a stable driver key used by `templateKind` or `kind`.
- Adding a new capability that changes the deployment path: extend
  `DynamicResourceController.selectController` and add the corresponding
  controller under
  [pkg/dynamicrp/backend/controller](../../pkg/dynamicrp/backend/controller/).
- Changing the manifest schema: update
  [pkg/cli/manifest](../../pkg/cli/manifest/) **and** the initializer's direct
  database writer in [pkg/ucp/initializer/service.go](../../pkg/ucp/initializer/service.go).
  Both paths must produce equivalent records.

## Related Docs

- [dynamic-rp.md](dynamic-rp.md) — the process that hosts the generic
  controllers described above.
- [ucp.md](ucp.md) — UCP request routing and the proxy controller.
- [deployment-engine.md](deployment-engine.md) — what the bicep driver hands
  templates to.
- [terraform-bicep-settings.md](terraform-bicep-settings.md) — environment-level
  recipe configuration (private registries, provider installation, env vars).
- [state-persistence.md](state-persistence.md) — where resource and recipe
  state lives.
