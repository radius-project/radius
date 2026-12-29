# Cloud definitions

A cloud definition is a folder of files that tells Radius how to manage a cloud's resources, such as GCP's or AWS's. UCP reads an installed definition and serves its types in process. Adding a cloud or a type changes no Radius code.

```text
cloud.yaml   name, namespace, scope, sign-in, Terraform provider, and the types to serve
spec/        the cloud's API specs: Google Discovery documents or OpenAPI 3
fixes/       field rules the specs leave out, each with a link to the cloud's documentation
tests/       example requests and replies, copied from the cloud's documentation
```

Three commands work on the folder:

- `rad cloud init <name> --spec <url>` downloads the specs, finds the resource types with their fields and API calls, writes `cloud.yaml`, and lists the types it leaves out with the reason. It also writes a Copilot skill, `.github/skills/finish-cloud-definition`, that can fill in `fixes/` and `tests/` from the docs for a person to review.
- `rad cloud test` builds the types and runs UCP's engine, in process, against a fake that replays `tests/`. A call the tests don't list fails.
- `rad cloud install <dir>` tests the folder, stores the types that pass in Radius, and writes the Bicep extension.

## Packages

| Package      | What it does                                                                                    |
|--------------|-------------------------------------------------------------------------------------------------|
| `spec`       | Reads Discovery and OpenAPI specs into types: schema, calls, and how operations report progress |
| `definition` | The `cloud.yaml` model, building types from the folder, fixes, and what Radius refuses to serve |
| `rest`       | The one `cloudresource.Handler` for every type, driven by the type's `api` block                |
| `auth`       | Turns a registered credential into a bearer token: a JWT bearer grant or a static token         |
| `bicep`      | Writes a definition's Bicep extension types                                                     |
| `replay`     | The fake that answers calls from `tests/`, strictly for `rad cloud test` or loosely for demos   |
| `cloudtest`  | Runs a folder's tests against an in-process UCP                                                 |

UCP's side is `pkg/ucp/frontend/cloudplane`, which stores installed definitions and serves their planes, and `pkg/ucp/cloudresource`, the engine every cloud shares. `hack/cloud-demo` adds GCP on a kind cluster.
