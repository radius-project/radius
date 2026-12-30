# Plugins

A plugin adds a cloud to Radius, such as GCP. It is a repo that Radius runs in its own pod. The pod makes the cloud's API calls. Radius keeps track of what exists and who owns it, decides what changed, and signs in to the cloud. Adding a cloud or a type changes no Radius code.

```text
cloud.yaml   the cloud's name, scope, sign-in, Terraform provider, and types
spec/        the cloud's API specs: Google Discovery documents or OpenAPI 3
fixes/       rules the specs leave out, each with a link to the cloud's docs
tests/       requests and replies: recordings of the real cloud, or examples from its docs
code/        Go code for the few types files can't describe
```

These commands work on the repo:

- `rad cloud init <name> --spec <url>` downloads the specs, finds the types with their fields and calls, and writes `cloud.yaml`. It lists the types it leaves out, with the reason.
- `rad cloud test` runs the plugin and Radius's engine against a fake that replays `tests/`. A call the tests don't list fails.
- `rad cloud test --live --save` runs a test's steps against the real cloud, checks that an unchanged deploy changes nothing, deletes what it made, and saves the real replies as the test.
- `rad cloud publish <image>` builds the plugin's image, and `rad cloud install <image>` runs it and adds its types to Radius and Bicep.

## What the spec reader works out

Most types need no fix, because the reader finds these in the spec:

- The parents in a path, such as a table's dataset, are properties the template sets. A location defaults to the environment's.
- An update with a field mask sends the whole resource. Some of GCP's APIs drop the labels when the body leaves them out, whatever the mask says.
- A field that changes with a call of its own, such as `setLabels`, gets that call, and fingerprints are sent back.
- A field that holds a secret by its name, such as `password`, is write-only, though most specs don't say so. Radius keeps only a fingerprint of it.
- A name the docs don't require is optional, and the cloud picks one.
- A resource with a `deleteTime`, or a state of `DELETED`, is gone, though the API still returns it.
- A new resource may take a minute to show up in reads.

`fixes/` corrects the rest. `rest.API` lists every setting. A setting says where something is or what it is called. When a type needs conditions, or calls in an order, it gets Go code in `code/` instead.

## Go code

A type's Go code registers a handler that wraps the REST one, and usually replaces only `Update`:

```go
func init() {
	server.Register("GCP.Compute/Instance", func(schema *rest.Schema, client *rest.Client) cloudresource.Handler {
		return &instance{Handler: rest.NewHandler(schema, client)}
	})
}
```

`rest.Changes` returns what changed, and `Handler.Send` sends calls in order. Radius saves each call before it is sent, so a plugin or a UCP that restarts between two calls goes on from the last one. GCP's VM stops, resizes, and starts this way.

## Packages

| Package      | What it does                                                                                    |
|--------------|-------------------------------------------------------------------------------------------------|
| `spec`       | Reads Discovery and OpenAPI specs into types: schema, calls, and how operations report progress |
| `folder`     | Reads the repo, builds its types, and applies the fixes                                         |
| `rest`       | The handler that serves types from their `api` block, and what Go code uses                     |
| `server`     | The plugin's side of the protocol, which serves the types                                       |
| `client`     | UCP's side of the protocol                                                                      |
| `protocol`   | The protocol between them, in gRPC                                                              |
| `auth`       | Turns a registered credential into a token                                                      |
| `build`      | Builds the plugin's binary, with its Go code                                                    |
| `image`      | Builds and reads plugin images                                                                  |
| `bicep`      | Writes the Bicep extension types                                                                |
| `replay`     | The fake that answers calls from `tests/`                                                       |
| `plugintest` | Runs a repo's tests, against the fake or the real cloud                                         |

UCP stores the installed types and serves their planes in `pkg/ucp/frontend/cloudplane`, and `pkg/ucp/cloudresource` is the engine every cloud shares. `hack/cloud-demo` runs a plugin on a kind cluster.
