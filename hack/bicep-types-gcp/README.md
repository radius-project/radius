# GCP types

This directory holds the inputs and outputs of the GCP type generator, `bicep-tools/cmd/gcp-types`. From the [Magic Modules](https://github.com/GoogleCloudPlatform/magic-modules) definitions of a curated list of GCP resources, it generates:

- `generated/schemas/`: one Radius resource schema per type, in the format UCP loads (`cloudresource.Schema`), such as `gcp-storage-bucket.json`.
- `generated/bicep/`: the `types.json` and `index.json` of the `gcp` Bicep extension.

Bicep templates use the types through the extension, as `GCP.<Service>/<Kind>@v1`:

```bicep
extension gcp with {
  project: 'my-project'
}

resource bucket 'GCP.Storage/Bucket@v1' = {
  name: 'my-bucket'
  properties: {
    location: 'US'
  }
}
```

Each resource has its GCP name as its identifying `name`, and every other GCP property under `properties`. The project and location come from the extension configuration. Both are optional, so a template that leaves them out uses the scope of the Radius environment.

## Layout

| Path                              | Contents                                                                                                 |
| --------------------------------- | -------------------------------------------------------------------------------------------------------- |
| `resources.yaml`                  | The types to generate, the pinned Magic Modules commit, and the API version.                             |
| `_vendor/mmv1/products/`          | Magic Modules definitions vendored from the pinned commit, with the same paths as upstream.              |
| `overrides/<product>/<Kind>.yaml` | Corrections for definitions that leave REST behavior to handwritten code, such as `storage/Bucket.yaml`. |
| `generated/`                      | Generated output. Don't edit it by hand.                                                                 |

## Regenerate

```bash
make generate-gcp-types
```

A test in `bicep-tools/pkg/gcp` fails when the files under `generated/` are out of date.

## Add a type

1. Add the type's path under `mmv1/products` in Magic Modules to `resources` in `resources.yaml`, such as `- run/Service`.
2. Download the definition and generate: `make generate-gcp-types FETCH=true`.
3. If the generator reports that the definition uses something the schema format can't express, such as a PUT update or an extra query parameter, add an override.

To move to a newer Magic Modules commit, change `magicModulesCommit` and run `make generate-gcp-types FETCH=true`.

The definitions are vendored rather than downloaded on every run so that generating works offline and a commit bump shows up as a reviewable diff.

## Use the extension locally

Package the extension, then point `bicepconfig.json` at the package:

```bash
make package-gcp-types   # writes ./dist/gcp.tgz; set GCP_TYPES_PACKAGE to change it
```

```json
{
  "extensions": {
    "gcp": "./dist/gcp.tgz"
  }
}
```

`bicep build` then compiles templates that use `extension gcp` without a registry.
