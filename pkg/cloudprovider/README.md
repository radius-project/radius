# Cloud providers

A cloud provider adds a cloud to Radius without changing Radius. Radius core keeps the state and safety rules:
records, ownership, the async worker, recovery, comparison, schema validation, and credential storage
(`pkg/ucp/cloudresource`). A provider is a separate process that only translates calls to its cloud's API.

| Package | What it is |
| --- | --- |
| `protocol` | The Cloud Provider Protocol v1: `cloudresource.Handler` over gRPC, with a JSON codec |
| `adapter` | UCP's side: a `cloudresource.Handler` for each type a provider serves, which calls the provider |
| `manifest` | `cloud.yaml`: plane, scope, credential kinds and auth blocks, generator inputs, Terraform mapping |
| `sdk` | What a provider's `main` calls: serves the protocol from the manifest and type schemas |
| `sdk/rest` | The generic REST handler, driven by each type schema's `api` block |
| `sdk/auth` | Auth blocks: `jwtBearer` (service account key to token) and `staticToken` |
| `generate` | `rad cloud generate`: type schemas and Bicep types from OpenAPI documents and overrides |
| `conformance` | `rad cloud test`: the checks every type passes against a fake |

UCP serves every provider through one module, `pkg/ucp/frontend/cloudplane`, which also stores the plane's
credential. An environment's `providers.clouds` map gives each cloud's scope, which `rad deploy` and the Bicep
Recipe driver send as the cloud's provider config, and the Terraform Recipe engine maps to the cloud's Terraform
provider with the manifest's `terraform` block.

## Add a cloud

```bash
rad cloud init stackit --scope projects,regions      # scaffold a provider repository
# add OpenAPI documents to spec/ and types to cloud.yaml
rad cloud generate                                   # types/ and bicep/
# write the fake in cmd/fake and the cases in conformance/
rad cloud test                                       # conformance against the fake
rad cloud install . --image <image>                  # run it in Radius
rad cloud credential register stackit --kind serviceAccountKey --file key=sa.json
rad env update <env> --cloud-scope stackit=projects/<project>/regions/eu01
```

See `hack/cloud-plugin-demo` for STACKIT and GCP on kind, against fakes.
