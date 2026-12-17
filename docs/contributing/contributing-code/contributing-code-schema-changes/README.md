# Contributing schema changes

## Purpose

This guide explains how to make a change to the Radius REST API — for example adding a property to an existing resource or adding a new resource type. The Radius application model and API are defined in [TypeSpec](https://typespec.io/) under [`typespec/`](../../../../typespec/); the build pipeline compiles that TypeSpec into OpenAPI (Swagger) specs under [`swagger/`](../../../../swagger/) and into Go API client code under `pkg/`. This is the **TypeSpec → Swagger → Go** pipeline. Follow it whenever you touch the API surface so the spec, the generated clients, and the Bicep types stay in sync. It is for contributors changing the API; it does not cover resource-provider business logic beyond the generated types.

## Prerequisites

- The standard build prerequisites from [contributing-code-prerequisites](../contributing-code-prerequisites/README.md): Go, Node.js, and `pnpm` (enabled through `corepack`). The TypeSpec compiler (`tsp`) and emitters are installed into [`typespec/`](../../../../typespec/) on first use by the `make generate` targets, so no global install is needed.
- A working clone of the repo where you can run `make` targets. `make generate` runs the `tsp` toolchain and `go generate` (mocks), so a working Go and Node toolchain is required.
- Familiarity with the namespace you are changing. Each API namespace has its own folder under [`typespec/`](../../../../typespec/) (for example `typespec/Applications.Core`, `typespec/Radius.Core`, `typespec/UCP`).

## Steps

### 1. Update the TypeSpec definitions

1. Create or update the applicable `.tsp` files (named after the resource type) inside the namespace folder under [`typespec/`](../../../../typespec/), for example `typespec/Applications.Core`.
2. Check the formatting of your TypeSpec:

   ```bash
   make tsp-format-check
   ```

   This runs `pnpm -C typespec exec tsp format --check "**/*.tsp"`. To apply the formatter instead of just checking, run `pnpm -C typespec exec tsp format "**/*.tsp"` from the repo root.

### 2. Generate the OpenAPI specs and Go clients

Run the umbrella target from the repo root:

```bash
make generate
```

`make generate` runs the full pipeline: it deletes stale generated code, compiles the resource-provider namespaces' TypeSpec to OpenAPI specs (`make generate-openapi-spec` — `UCP`, `Applications.Core`, `Applications.Dapr`, `Applications.Messaging`, `Applications.Datastores`, and `Radius.Core`), runs the TypeSpec Go emitter to produce each namespace's Go client, runs `go generate ./...` (mockgen), generates the Bicep extensibility types and CRDs, and generates the user-facing RBAC permission catalog. (Not every TypeSpec project emits OpenAPI — for example `typespec/GenericResource` produces only the generic CLI Go client via `make generate-genericcliclient`.) The two halves of the API pipeline are:

- **TypeSpec → Swagger.** The [`@azure-tools/typespec-autorest`](https://github.com/Azure/typespec-azure) emitter writes each API namespace's OpenAPI document to `swagger/specification/<service>/resource-manager/<service-name>/<status>/<version>/openapi.json`. The output directory is set per namespace by the `emitter-output-dir` option in that namespace's `tspconfig.yaml` (for example `typespec/Applications.Core/tspconfig.yaml` emits to `swagger/specification/applications`).
- **TypeSpec → Go.** The per-namespace `make generate-rad-<namespace>-client` targets create a fresh directory under `${TMPDIR:-/tmp}` for each [`@azure-tools/typespec-go`](https://github.com/Azure/typespec-azure) invocation. Generating outside the repository prevents the emitter from replacing the module configured in the namespace's `tspconfig.yaml` with the repository's root Go module. Each target copies the generated client into the matching `pkg/<namespace>/api/<version>/` directory, runs `go fmt`, and removes the temporary directory. Generated files are prefixed `zz_generated_`.

#### Alternative: generate a single namespace manually

You normally only need `make generate`. To regenerate one namespace by hand, run these from the repo root. Generation depends on the `tsp` toolchain being installed; running `make generate` once (or `make generate-tsp-installed`) installs it.

1. Compile the OpenAPI spec for one namespace:

   ```bash
   cd typespec/Applications.Core && pnpm exec tsp compile .
   ```

2. Generate and copy the Go client for that namespace with its Make target:

   ```bash
   make generate-rad-corerp-client
   ```

   The emitter configuration lives in each namespace's `tspconfig.yaml` under the `@azure-tools/typespec-go` options block. Use the Make target instead of invoking the Go emitter directly because the target creates an external temporary output directory, copies the generated files into the configured package, formats them, and cleans up the temporary directory.

#### UCP-served Radius authorization contracts

The `Radius.Core` authorization contracts have a separate entry point at [`typespec/Radius.Core/authorization/`](../../../../typespec/Radius.Core/authorization/). Do not import `authorization.tsp` into `typespec/Radius.Core/main.tsp`: that entry point belongs to Applications RP. Generate the authorization Swagger and SDK with `make generate-rad-authorization-client`; their output belongs under `swagger/specification/authorization/` and `pkg/ucp/api/authorization/v20250801preview/`, not `pkg/corerp/`. The contracts alone do not register routes, implement authorization, or enable enforcement. UCP management handlers and their authorization checks must ship together in a later implementation layer.

Bicep generation uses `typespec/Radius.Core/bicep/main.tsp`, which combines both sets of `Radius.Core` contracts in one compilation so they cannot overwrite each other's namespace output. Run `make generate-bicep-types-core` and `make rebuild-bicep-types-index` after changing these contracts. Role definitions and assignments use the same Bicep scope flags as other Radius resources and compile at resource-group scope without a `scope:` property. Installation-only APIs such as authorization settings and read-only APIs such as access history are not emitted as deployable resources; they remain available through Swagger and the SDK. Single-resource assignment IDs are represented in Swagger and the SDK; Bicep authoring with `scope:` on a Radius resource still requires separate Bicep extension and deployment-engine support.

Run `make test-authorization-contracts` after generation to check the examples, route separation, scope syntax, generated Swagger, and Bicep types. Scoped SDK methods take a URI prefix without leading or trailing slashes, such as `planes/radius/local/resourceGroups/team-a`; resource IDs and body scope fields retain their leading slash. The JSON examples under `typespec/Radius.Core/authorization/examples/2025-08-01-preview/` show a custom role, a group assignment, and a single-environment extension assignment; they are artifact-review inputs, not working endpoint demonstrations.

With the pinned Bicep CLI on `PATH` (or selected by `BICEP_PATH`), run `make test-authorization-bicep` to package the generated types locally and compile a resource-group custom role and group assignment against that package. The Validate Bicep Code workflow runs this regression; no remote registry publication is needed for it.

#### Permission catalog and pure evaluator

Run `make generate-rbac-catalog` after API or built-in resource-manifest changes. It first compiles Swagger, then generates [`pkg/ucp/authorization/catalog_generated.json`](../../../../pkg/ucp/authorization/catalog_generated.json). The artifact contains API-derived permissions/actions, the explicit UCP-owned permissions, built-in registered resource types, and eight explicit release role lists. `radius-administrator` is the ninth role and always includes the current catalog. The release-reviewed lists in `pkg/ucp/authorization/internal/cataloggen/roles.go` do not discover new types or actions automatically. Review changes to these lists as policy changes, not just generated diffs. Cloud types are intentionally absent: direct cloud operations, including reads, require the cloud plane's credential-use permission.

Inspect and compare the application and environment roles:

```bash
jq '.roles["application-developer"], .roles["environment-deployer"]' pkg/ucp/authorization/catalog_generated.json
go test -v ./pkg/ucp/authorization -run 'TestRoleBoundaries|TestApplicationResourceOptIn|TestReferenceBoundaryDecisions|TestCustomRoleAtInstallation|ExampleEvaluator'
go test ./pkg/ucp/authorization/... ./pkg/ucp/frontend/{api,aws,azure,radius}
```

The example in `pkg/ucp/authorization/example_test.go` must allow writing Team A's app while denying environment use, cloud credential use, and Team B's app. `environment-deployer` grants environment read/use only; application access never follows an environment or application reference. Runtime registered types must explicitly opt into `applicationResources` to gain application-developer CRUD/connect, never arbitrary actions. Changing that opt-in also requires `System.Resources/resourceProviders/resourceTypes/joinPermissionSet/action`. Custom-role permissions remain explicit catalog entries without wildcards; registering an action never widens them. Custom roles can be assigned at installation scope when their `assignableScopes` allow it (an explicit user-directed clarification); the built-in application-developer and environment-deployer roles cannot.

The evaluator consumes a validated policy snapshot and already verified principal/group identities; it does not authenticate, load policy, or enforce requests. `MapRequest` returns explicit kinds for lists (parent read or item filtering), mixed-type resource lists (always check each item's actual type), operation status (resolve the original resource or initiating principal), discovery, and self-access inspection. UCP-owned authorization resources on Azure and AWS planes require their `Radius.Core` permissions, not cloud credential-use permission. Generic resource-list read cannot grant role or credential contents. These are instructions for later integration, not automatic authorization grants. Live-router tests walk all four UCP router trees; new unmapped routes and unapproved catch-all dispatchers fail the tests. Swagger operations that are intentionally not live routes can still appear in the catalog.

`ReferenceChecks` checks every present standard environment/application reference on built-in and runtime registered resources on PUT/PATCH, not only changed references. These checks apply to custom namespaces regardless of `applicationResources` membership or schema reference descriptors: environment references require `use/action` and application references require `write`. Built-in connection sources that are Radius resource IDs require `connect/action`; URL sources are skipped, and Azure or AWS resource IDs require the cloud plane's credential-use permission. Applications.Core container `env.*.valueFrom.secretRef.source` values that are resource IDs (starting with `/`) must be `Applications.Core/secretStores` resources and require `connect/action`; other values are Kubernetes secret names and are not checked. Persistent container volume `source` values must be `Applications.Core/volumes` resources and require `connect/action`. Custom-schema connections use resolved reference descriptors. Radius.Core environment `terraformSettings` and `bicepSettings` references require `use/action` on the referenced settings resource, and Applications.Core environment `recipeConfig` secret-store references require `Applications.Core/secretStores/use/action`; only platform-administrator grants these. For PATCH, the caller must supply the complete effective resource after applying the patch, so omitting an unchanged reference from the patch cannot bypass its check. Environment provider references require caller-resolved cloud-plane IDs; unresolved planes fail rather than defaulting to a credential. Schema-marked references use typed internal `ReferenceDescriptor` inputs for properties, arrays and dictionaries, with explicit required-reference errors. Public `x-radius-reference` syntax and its registration-schema adapter are deferred; this layer does not establish a wire format. Schema adapters must resolve conditional branches and references before supplying descriptors. No endpoint, middleware, deployment engine, policy storage, or enforcement mode is enabled by these checks, so verification is limited to artifact and test-output review, not an endpoint demo.

#### Relationship-based delegation contracts

Resource schemas identify typed relationships with `x-radius-resource-reference: <namespace>/<resourceType>` on string leaves. [`pkg/schema/references.go`](../../../../pkg/schema/references.go) discovers those references through objects, arrays, and maps, validates Radius IDs against the declared type, and excludes read-only computed properties and unannotated strings. Recipe registration uses a flat `delegatesTo` resource type and target consent through `acceptsDelegationFrom`; it does not carry property paths. A delegated registration has no source, parameters, transport settings, or output mappings.

A normal recipe can instead specify one condition, for example `delegateWhen: { property: 'kind', equals: 'TCP', delegatesTo: 'Radius.Compute/containers' }`. The property must be a writable, non-sensitive top-level string. Radius compares it to the literal after applying schema defaults and before counting destinations. A missing value without a default or a nonmatch uses the ordinary recipe. A match uses only the typed destination and the accepting recipe in the same pack. A caller cannot override registered parameters for either participant.

Each conditional delegate selects one named target in the same module. Several delegates can share that target. The CLI submits the original template. UCP uses [deployment engine preflight](../../../../pkg/ucp/internal/execution/delegation.go), the effective pack and the registered resource schemas to [group the evaluated writes](../../../../pkg/ucp/internal/delegation/plan.go). It rejects unresolved or sensitive selectors, conflicting owners and copied or cross-module conditional groups. UCP groups a self-contained module when the engine submits its own deployment, not again in the parent. The internal grouping and publication fields are not application inputs.

On the experimental unbound path, UCP submits each named group as one owner PUT followed by a revision-bound publication PUT per delegate. Publication returns the completed logical resource without running another recipe. Downstream expressions and UCP tracking can still address each member. A deployment referencing an existing owner uses Dynamic RP's individual update path, which checks the saved binding and reconciles the owner. A deployment omitting a member does not delete it.

The owner receives `context.resource.incomingReferences`, including `[]` when there are no members. Return one `result.delegatedOutputs` entry per original resource ID and revision. Reject unsupported rules rather than ignoring them. Dynamic RP keeps protected inputs separate from computed values, binds the group to the application, environment and owner instances, and retains native inventory only on the owner. A route update or removal reconciles the owner with the remaining inputs. The CLI drains selected delegates before parallel owner deletion. A missing result or an unconfirmed submission is not permission to replay a native write.

Use `rad app graph <application>` to see provisioning relationships between visible resources in the same application and environment. A member points to the resource that provisions it. The graph can report the owner's recipe reference, the current listener on a successful resource and a stable failure reason on a failed resource. It does not copy the status bag, credential-bearing recipe URLs or provider error text. Requests rejected before admission do not create graph entries.

This is an experimental contract. Use matching CLI, Core, Dynamic RP, UCP and Bicep extension builds with newly created scopes. Protected preflight checks write access to the owner and each logical member, including an existing owner when only a member changes. A denial stops the deployment. Even if those checks pass, a record-bound operation cannot yet authorize the multi-resource storage and worker lifecycle. UCP returns `AuthorizationUnavailable` rather than issuing a single-resource lease. The unbound path also refuses grouped work when user policy is configured. Do not disable enforcement or publish delegation-enabled packs as supported until multi-resource authorization and live lifecycle validation are complete.

### 3. Wire up and test the change

1. Add any changes to the Radius resource provider needed to support the new or updated types.
2. Add or update tests as needed.
3. Open a pull request in the Radius repo. (See the local-testing and merge-order steps below before you expect all checks to pass.)

### 4. (Optional) Test the schema change locally with Bicep

To confirm your schema compiles in a Bicep template, publish the generated Bicep types to a local target and point `bicepconfig.json` at them.

1. Install the [Bicep CLI](https://learn.microsoft.com/en-us/azure/azure-resource-manager/bicep/install). If you already have the Radius CLI installed, you can use the Bicep binary it downloads to `~/.rad/bin/bicep` instead.
2. Generate the Bicep types (already done if you ran `make generate`):

   ```bash
   make generate-bicep-types
   ```

   This writes the type files under `hack/bicep-types-radius/generated/` and rebuilds the unified index at `hack/bicep-types-radius/generated/index.json`. It also writes one reference doc per resource type to `<namespace>/<apiVersion>/docs/`, for both the TypeSpec-generated and the manifest-generated (contrib) namespaces. Those docs are build artifacts, not checked in. The `publish-docs` workflow synchronizes an edge docs PR only from `main`; release branches and pull requests retain generated previews without writing to the docs repository.
3. Publish the unified `radius` extension to a target of your choice (a local file path or an OCI registry):

   ```bash
   make publish-bicep-extension BICEP_PUBLISH_TARGET=<target>
   ```

   `<target>` is either a local path (for example `./bin/radius-types.tgz`) or an OCI reference in a registry you can publish to. Production Radius types use `br:ghcr.io/radius-project/bicep-types-radius:edge`; use your own namespace for development. The target requires the `bicep` CLI on your `PATH`.
4. Update the root `bicepconfig.json` to reference your published extension:

   ```json
   {
       "experimentalFeaturesEnabled": {
           "ociEnabled": true
       },
       "extensions": {
           "radius": "<target>",
           "aws": "br:ghcr.io/radius-project/bicep-types-aws:edge"
       }
   }
   ```

   Once Bicep restores the new extension, your schema changes are available in Bicep templates.

   Generated CLI and general Bicep image configs use these public GHCR packages with OCI enabled. Development builds use `edge`; release channels and full version/RC tags keep their existing meaning. Tagged image builds follow their approved release plan instead: `ghcr-v1` selects GHCR full versions with OCI enabled, while legacy plans retain ACR full versions. Existing user configs are not overwritten by `rad init`; when migrating one manually, retain other settings and preserve any version or digest pin (verify the same digest is available in GHCR). The ACR compatibility mirror remains for released clients and historical release verification.

   With OCI enabled, Bicep's native publisher uses HTTP for loopback registry names. The secure local CI registry already provides the `radius-registry` TLS name and certificate; use `br:radius-registry:5000/...` for Bicep extension and recipe targets, not `br:localhost:5000/...`. Docker and ORAS capture can keep their existing `localhost` address.

### 5. Update docs and samples, then merge in order

1. Open PRs in the [docs](https://github.com/radius-project/docs/) and [samples](https://github.com/radius-project/samples/) repositories with the corresponding resource changes. Some checks fail until the PRs below start merging.
2. Merge in this order once all three PRs (radius, docs, samples) are ready and approved:
   1. **Samples** — because of a cyclic dependency between samples and radius (the "Test Quickstarts" task in the samples pipeline runs against the `main` branch of radius, which does not yet contain your changes), a repo admin must force-merge the samples PR.
   2. **Radius** — after the samples PR merges, re-run the radius PR checks and merge.
   3. **Docs** — re-run any failed checks and merge the docs PR with the updated Bicep files.

## Verification

- `make tsp-format-check` reports `OK` with no formatting diffs.
- After `make generate`, the regenerated OpenAPI spec for your namespace under `swagger/specification/.../openapi.json` reflects your change.
- The regenerated `zz_generated_*.go` files under `pkg/<namespace>/api/<version>/` reflect your change.
- The repo still builds and tests pass:

  ```bash
  make build
  make test
  ```

- `git status` shows the generated spec, client, and Bicep type files changed alongside your `.tsp` edits — generated output must be committed, not left out of the PR.

## Troubleshooting

- **`tsp` or `pnpm` not found.** `make generate` installs the TypeSpec toolchain into `typespec/` via `corepack`. Ensure Node.js is installed and on your `PATH`, then re-run `make generate` (or `make generate-tsp-installed`). See [contributing-code-prerequisites](../contributing-code-prerequisites/README.md).
- **`make tsp-format-check` fails.** Run `pnpm -C typespec exec tsp format "**/*.tsp"` to apply the formatter, then re-run the check.
- **Generated files keep reappearing as changes.** Generated `zz_generated_*.go` and `openapi.json` files are committed artifacts. Run `make generate`, then commit the regenerated output so it matches your TypeSpec.
- **`make publish-bicep-extension` errors that the index does not exist.** Run `make generate-bicep-types` first; the target publishes `hack/bicep-types-radius/generated/index.json`, which that command creates.
- **`make publish-bicep-extension` cannot find `bicep`.** Install the [Bicep CLI](https://learn.microsoft.com/en-us/azure/azure-resource-manager/bicep/install) and ensure it is on your `PATH`, or use the binary at `~/.rad/bin/bicep` from a Radius CLI install.
- **`Reference-doc generator not found`.** The contrib namespaces render their reference docs with the compiled TypeSpec emitter. Run `make generate-bicep-types-emitter` to build it, then re-run `make generate-bicep-types-contrib`.
