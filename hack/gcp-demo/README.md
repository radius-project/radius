# GCP demo on kind

Runs Radius with UCP's GCP plane on a local kind cluster against the GCP fake (`cmd/gcp-fake`), so the whole flow
works without a GCP project or credits. Nothing calls Google.

## Prerequisites

- Docker, kind, kubectl, Helm, Go, and the `rad-bicep` binary in `~/.rad/bin` (any `rad` CLI downloads it).
- A Deployment Engine image with scope-based routing for the `gcp` extension. By default the scripts use
  `localhost/deployment-engine:gcp-dev` from local Docker. Set `DE_IMAGE` to use another one.

## Steps

```bash
hack/gcp-demo/kind-up.sh
hack/gcp-demo/demo.sh
```

`kind-up.sh` does the following. It is safe to run again: it reuses the registry and the cluster, and reinstalls
Radius.

1. Starts a local registry, `gcp-demo-registry` on `localhost:5011`, and a kind cluster, `gcp-demo`, that pulls from
   it. The chart pulls some images with `imagePullPolicy: Always`, so `kind load` alone isn't enough.
2. Builds `ucpd`, `applications-rp`, `dynamic-rp`, `controller`, `pre-upgrade`, and `bicep` from this checkout for the
   node's architecture, and pushes them with the tag `gcp-dev`. It also pushes the Deployment Engine image and the
   GCP fake.
3. Builds `rad` into `dist/gcp-demo/rad`.
4. Runs the GCP fake in `radius-system`, and installs Radius from `deploy/Chart` with
   `ucp.gcp.endpoint=http://gcp-fake.radius-system:8080` and `ucp.gcp.staticToken=fake-token`, which point the GCP
   plane at the fake. With a static token, UCP needs no GCP credential.

`demo.sh` uses its own rad config, `dist/gcp-demo/config.yaml`, so it doesn't change your workspaces. It packages the
`gcp` Bicep extension from `hack/bicep-types-gcp/generated/index.json` into `dist/gcp-demo/work/gcp.tgz`, and the
templates use `bicepconfig.json`, which maps `gcp` to it next to the `radius` and `aws` extensions. Then it runs these
steps and prints the calls the fake got after each one:

| Step | Command | What the fake shows |
|---|---|---|
| 1 | `rad env create --gcp-project --gcp-region`, `rad env update --gcp-project-number` | Nothing |
| 2 | No credential: UCP sends the static token | Nothing |
| 3 | `rad deploy app.bicep`: a bucket, a topic, and a subscription to the topic's `id` | `POST storage/v1/b`, `PUT` the topic and the subscription |
| 4 | The same deploy again | Only `GET`s |
| 5 | A new topic label and ack deadline | One `PATCH` each |
| 6 | A new bucket location | A 400 that names `location`, and only `GET`s |
| 7 | `existing.bicep`: reads the topic with `existing` and subscribes to it | A `PUT` of the new subscription with the topic's full name |
| Mixed | `mixed.bicep`: a topic and a Radius container that gets the topic's name in an environment variable | A `PUT` of the topic, and a Kubernetes deployment |
| 8 | `rad app delete`, then `rad resource delete GCP.<type> <alias>` | A `DELETE` of each resource, and empty lists |

To change what the fake does, such as Pub/Sub's eventual consistency, see `deploy/gcp-fake/README.md`.

## Clean up

```bash
kind delete cluster --name gcp-demo
docker rm -f gcp-demo-registry
```

## Known limits

- `rad resource delete` deletes a GCP resource by alias as the owner `rad deploy` used: the environment and, when you
  deployed with one, the application (`-a`). A different owner gets 409.
- An update UCP stopped in the middle is settled as possibly applied: the record keeps the union of the last deploy's
  top-level properties and the interrupted one's, so a later deploy that leaves one out clears it. AWS tracks the
  unresolved paths instead.
- A list of a GCP type returns UCP's records, not what GCP has.
- A create that UCP loses for a type whose name GCP assigns gets 409, because UCP can't search for it yet. The demo's
  types have names the template sets.
- The GCP plane's resource routes refuse requests when component authorization is enforced.
