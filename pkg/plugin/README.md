# Plugins

A plugin adds a cloud, such as GCP or AWS, to Radius. It runs in its own pod and makes the cloud's API calls for Radius. Radius keeps each resource's state, signs in, and calls the plugin over a gRPC protocol, one step at a time. Adding a cloud or a type changes no Radius code.

A plugin's repo:

```text
cloud.yaml   name, namespace, scope, sign-in, Terraform provider, and the types to serve
spec/        the cloud's API specs: Google Discovery documents or OpenAPI 3
fixes/       field rules the specs leave out, each with a link to the cloud's documentation
tests/       example requests and replies, copied from the cloud's documentation or recorded from the cloud
code/        optional Go code, only for types that files can't describe
```

Four commands work on the repo:

- `rad cloud init <name> --spec <url>` downloads the specs, finds the resource types with their fields and API calls, writes `cloud.yaml`, and lists the types it leaves out with the reason. A `--spec` can also be a page that lists a cloud's APIs, or Google's API directory: init reads the specs it links to, on the same site and under the same path, and names any it can't read without stopping. The scope is the first path segment most specs share, then each next one at least half of them use; a segment a spec creates resources in, such as `secrets`, is never scope. Without `--spec` it sets up the folder only. A new folder outside any git repo becomes a repo; with `--org <org>` init also creates the private repo `<org>/plugin-<name>` on GitHub with the person's `gh` sign-in, commits, and pushes, after checking that it can and that the repo doesn't exist. It also writes a skill for AI agents, `.agents/skills/finish-plugin`, with `AGENTS.md` and `CLAUDE.md` pointing to it, which a person can use to have their own AI agent find specs and fill in `fixes/` and `tests/` from the docs. rad makes no AI calls.
- `rad cloud test` runs the plugin and UCP's engine, in process, against a fake that replays `tests/`. A call the tests don't list fails, and so does a value the template dropped that the cloud still has, unless the step lists it in `keeps`. A test with `fakeOnly` and a reason never runs live, such as for a resource the cloud sends emails about. With `--live`, it runs against the real cloud, and with `--save` records the replies as tests. The proxy keeps each call's own headers, so a request that Go code signed reaches the cloud as signed; `--credential-kind` and `--credential-file` register a real credential so that code has real keys. A live run refuses a type that can't be undone, unless the person passes `--allow-permanent`: one whose fix says why in `permanent`, or one that Radius can't delete because the API has no delete.
- `rad cloud publish <image>` tests the repo, builds the plugin's binary with the Go toolchain, and pushes an image with the repo's files. No Dockerfile is needed. It also pushes the Bicep extension of the tested types next to the image with the same tag, such as `ghcr.io/contoso/plugin-gcp/bicep:0.1.0`, which apps name in `bicepconfig.json` without installing the plugin. `--label` adds image labels, such as `org.opencontainers.image.source`.
- `rad cloud install <image>` runs the plugin in its own pod, stores its tested types in Radius, and prints the Bicep extension's address from the image's `io.radapp.plugin.bicep` label.
- `rad cloud publish <image> --canvas-file <file>` also writes the cloud's description for the Radius Canvas: cloud.yaml's settings, the image by digest, the tested types, the Bicep extension, each credential kind's field labels and secret fields (never a credential's values), and the recipe pack from `--recipe-pack <repository>//<path>@<commit>`. It goes to the Canvas's repo in a pull request.

## What the spec reader works out

Most types need no fix, because the reader finds these in the spec:

- The parents in a path, such as a table's dataset, are properties the template sets. A location defaults to the environment's.
- An update with a field mask sends the whole resource. Some of GCP's APIs drop the labels when the body leaves them out, whatever the mask says.
- Without a field mask, an update is a PUT when the API has one. Compute Engine's PATCH says it follows JSON merge patch, but ignores a `null` for many fields, so a value the template drops would stay.
- A read asks for every field when the docs say it shows only some.
- A field that changes with a call of its own, such as `setLabels`, gets that call, and fingerprints are sent back.
- A field that holds a secret by its name, such as `password`, is write-only, though most specs don't say so. Radius keeps only a fingerprint of it.
- A name the docs don't require is optional, and the cloud picks one.
- A resource with a `deleteTime`, or a state of `DELETED`, is gone, though the API still returns it.
- A new resource may take a minute to show up in reads.

`fixes/` corrects the rest, such as `api.update.dropped`, the value to send for a field the template drops when the API ignores a `null`. `rest.API` lists every setting. A setting says where something is or what it is called. When a type needs conditions, or calls in an order, it gets Go code in `code/` instead.

## Asking for something risky

A plugin never skips one of the cloud's safety checks on its own. The template asks for it with a property that only Radius reads, which the fix adds and lists in `radiusOnlyProperties`:

```yaml
properties:
  ignoreWarnings: {type: boolean, description: "Change or delete the app profile even when GCP warns that apps may break. Default false."}
radiusOnlyProperties: [/properties/ignoreWarnings]
api:
  delete: {query: {ignoreWarnings: "{ignoreWarnings}"}}
```

Radius keeps the property on the resource's record and never sends it to the cloud as a property. Setting or dropping it changes nothing in the cloud. A query parameter that holds one is left out when the template doesn't set it, and Go code reads it with `cloudresource.RadiusOnly`. A delete uses the value of the last deploy.

## Go code

A type's Go code registers a handler that wraps the REST one, and usually replaces only `Update`:

```go
func init() {
	server.Register("GCP.Compute/Instance", func(schema *rest.Schema, client *rest.Client) cloudresource.Handler {
		return &instance{Handler: rest.NewHandler(schema, client)}
	})
}
```

`rest.Changes` returns what changed, and `Handler.Send` sends calls in order. Radius saves each call before it is sent, so a plugin or a UCP that restarts between two calls goes on from the last one. GCP's VM stops, resizes, and starts this way, when its template sets `allowStoppingForUpdate`.

## Packages

| Package      | What it does                                                                                      |
|--------------|---------------------------------------------------------------------------------------------------|
| `spec`       | Reads Discovery and OpenAPI specs into types: schema, calls, and how operations report progress   |
| `folder`     | The `cloud.yaml` model, building types from the repo, fixes, and what Radius refuses to serve     |
| `rest`       | The one `cloudresource.Handler` for every type, driven by the type's `api` block                  |
| `auth`       | Turns a registered credential into the header a call sends: a JWT bearer grant, a token, or a key |
| `bicep`      | Writes a plugin's Bicep extension types                                                           |
| `protocol`   | The gRPC protocol between UCP and a plugin, defined in `plugin.proto`                             |
| `server`     | A plugin's side of the protocol; `cmd/plugin` runs it, and Go code registers handlers with it     |
| `client`     | UCP's side of the protocol: a `cloudresource.Handler` that calls the plugin                       |
| `build`      | Builds a plugin's binary against the Radius version of `rad`                                      |
| `image`      | Builds, pushes, and reads plugin images                                                           |
| `replay`     | The fake that answers calls from `tests/`, strictly for `rad cloud test` or loosely for demos     |
| `plugintest` | Runs a repo's tests against an in-process UCP, and live tests against the cloud                   |

UCP's side is `pkg/ucp/frontend/cloudplane`, which installs plugins, stores their types, and serves their planes, and `pkg/ucp/cloudresource`, the engine every cloud shares. `hack/cloud-demo` adds GCP on a kind cluster.
