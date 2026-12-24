# GCP schema and Bicep types generator

This directory generates two things from one run, for the GCP resource types listed in [catalog.yaml](catalog.yaml):

- The Radius schemas the GCP cloud provider serves, written to [generated/schemas](generated/schemas), one `gcp-<service>-<kind>.json` file per type.
- The Bicep types of the `gcp` extension, written to [generated](generated): `index.json`, a `types.json` per service, and the extension's configuration type.

It is a prototype that lives in Radius for now. It doesn't import Radius code (a test checks this), so it can move to its own repository later.

## Layout

| Path | What it is |
| --- | --- |
| `catalog.yaml` | The types to generate, the extension's name and version, and the pinned input commits. |
| `inputs/` | Copies of the pinned protos and Discovery documents, and `lock.yaml` with each file's source URL and hash. Don't edit them. |
| `overrides/` | One hand-reviewed file per type, for what the sources don't say. Each entry cites its source. |
| `schema/` | The Go model of the Radius schema. It mirrors the shape the provider SDK loads (`pkg/cloudprovider/sdk/rest.Schema`). |
| `generator/` | Reads the inputs, builds the schemas, and converts them to Bicep types with bicep-types-go. |
| `cmd/gcp-types/` | The command the make targets run. |
| `generated/` | The generated Bicep types. Don't edit them. |

## How a schema is built

Each type merges three sources:

1. **Discovery document** (REST JSON shape): property names, types, formats, enums and descriptions. For an API without a usable proto, such as the Cloud Storage JSON API, Discovery also gives the REST calls.
2. **googleapis proto**, when the catalog entry has one: `google.api.field_behavior` (`OUTPUT_ONLY` makes a property read-only, `IMMUTABLE` create-only, `INPUT_ONLY` write-only, `REQUIRED` required), `google.api.resource` (whether the API's `name` holds the full resource path), and `google.api.http` (the REST calls). Behaviors on nested messages reach their nested paths.
3. **Override**, for what neither says. For example, the Storage JSON API marks no field read-only, so the bucket's read-only and create-only fields come from its override, citing the API reference.

`properties.name` is always the short name the template sets, such as `jobs`. When the API's `name` holds the full path, as Pub/Sub's does, the schema sets `api.fullName` and adds a read-only `id` with the full path, which another resource can reference, such as a subscription's `topic`.

The generator fails when an API call doesn't fit the schema's `api` block, when an override names a property that doesn't exist or repeats what the sources already say, or when the proto annotates a field that the Discovery document doesn't have.

## Add a type

1. Add a line to `types` in `catalog.yaml`, such as `- { type: GCP.ArtifactRegistry/Repository, discovery: artifactregistry/v1, proto: google/devtools/artifactregistry/v1/repository.proto }`. Leave out `proto` for an API whose proto has no field behaviors.
2. If the type needs inputs that `inputs/` doesn't have, run `make update-gcp-types-inputs`.
3. Add `overrides/<service>-<kind>.yaml` only if the sources miss something, such as `metadata.identityScope`, a wait after create, or create-only fields the proto doesn't mark. Cite a source for each entry.
4. Run `make generate-gcp-types` and commit the inputs, override and generated files.

## Regenerate

```bash
make generate-gcp-types
```

This reads only the vendored inputs, so it needs no network. `TestGeneratedUpToDate` fails when the committed output is stale.

To move the pins, change `googleapis` or `discovery` in `catalog.yaml`, then run:

```bash
make update-gcp-types-inputs
make generate-gcp-types
```

### Why the inputs are vendored

The inputs are copied into `inputs/` instead of fetched at generate time:

- Generating and the stale-output test work offline and in CI with no network calls or rate limits.
- A pin bump shows up as a reviewable diff of the protos and Discovery documents, next to the change it makes to the schemas.
- Discovery serves only the latest revision of each document, so a copy is the only way to keep one. The copies come from `googleapis/google-api-go-client` at a pinned commit.

The cost is about 700 KB of copied files, and a bump is a two-step command. `lock.yaml` records each file's hash, so an edited input fails generation.

## Use the extension locally

```bash
bicep publish-extension hack/bicep-types-gcp/generated/index.json --target ./gcp.tgz
echo '{"extensions": {"gcp": "./gcp.tgz"}}' > bicepconfig.json
bicep build app.bicep
```

`publish-extension` is still experimental in Bicep and prints a warning. Use the Bicep version Radius pins in `pkg/cli/bicep/tools/download_tools.go`.

A template:

```bicep
extension gcp with {
  scope: '/planes/gcp/gcp/projects/contoso-dev/locations/us-central1'
}

resource uploads 'GCP.Storage/Bucket@v1' = {
  alias: 'uploads'
  properties: {
    name: 'contoso-uploads-7f3a'
    location: 'US-CENTRAL1'
  }
}
```

The `with` block is optional, because `rad deploy` sets the scope from the environment. `TestExtensionCompiles` packages the extension and compiles a template like this one. It runs the Bicep CLI from `BICEP_PATH`, or `bicep` on `PATH`, and is skipped when neither exists.

## Tests

```bash
go test ./hack/bicep-types-gcp/...
```
