# Cloud provider plugin demo on kind

Proves the `rad cloud init stackit` experience: a cloud added to Radius by a plugin, with no change to Radius. UCP
serves STACKIT and GCP through the same generic cloud plane, and each cloud's plugin only translates calls to its API.
Both run against fakes, so nothing calls a cloud and nothing costs money.

## Prerequisites

- Docker, kind, kubectl, Helm, Go, and jq.
- The provider repositories, [radius-cloud-stackit](https://github.com/radius-project/radius-cloud-stackit) and
  [radius-cloud-gcp](https://github.com/radius-project/radius-cloud-gcp) (private), each with a
  `go.mod` that replaces `github.com/radius-project/radius` with this checkout (`../radius`, or a `go.work`).
- A Deployment Engine image with scope-based routing, `localhost/deployment-engine:gcp-dev` by default (`DE_IMAGE`).
  It routes any extension whose config scope is under `/planes/` to UCP, so STACKIT needs nothing from it.

## Steps

```bash
export STACKIT_DIR=<radius-cloud-stackit> GCP_DIR=<radius-cloud-gcp>
hack/cloud-plugin-demo/kind-up.sh
hack/cloud-plugin-demo/demo.sh
```

`kind-up.sh` creates the `cloud-plugin` cluster with a registry on `localhost:5012`, builds Radius from this checkout,
and installs it with no cloud provider. Then, for each provider, it builds the provider's image, runs its fake in
`radius-system`, and runs `rad cloud install`, which deploys the provider, adds it to the `ucp-cloud-providers`
ConfigMap, restarts UCP, and packages the provider's Bicep extension. `IMAGES` limits which Radius images it rebuilds,
and `SKIP_RADIUS_IMAGES=1` rebuilds none.

`demo.sh` runs these steps and prints the calls each fake got:

| Step | What happens |
| --- | --- |
| 1 | `GET /planes/stackit/stackit` and `/planes/gcp/gcp` show what each plugin described: scope, credential kinds, Terraform mapping |
| 2 | `rad env update --cloud-scope stackit=... --cloud-scope gcp=...` sets the environment's `providers.clouds` |
| 3 | `rad cloud credential register stackit` stores the fake's service account key; the plugin signs a JWT with it and the fake's token endpoint checks it |
| 4 | `rad deploy app.bicep`: a STACKIT bucket, a GCP bucket, and a Radius container that connects to both |
| 5 | The same deploy again: one `GET` per bucket |
| 6 | `rad app graph` shows both buckets connected to the container |
| 7 | `rad app delete`, then `rad resource delete` of each bucket by alias |

## How it fits together

```mermaid
flowchart LR
  rad[rad deploy] --> DE[Deployment Engine]
  DE -->|"/planes/stackit/..."| UCP
  DE -->|"/planes/gcp/..."| UCP
  subgraph UCP[UCP: generic cloud plane]
    engine[cloudresource engine, worker, records] --> adapter[protocol adapter]
  end
  adapter -->|"Cloud Provider Protocol v1 (gRPC)"| sp[stackit-provider]
  adapter -->|"Cloud Provider Protocol v1 (gRPC)"| gp[gcp-provider]
  sp --> sf[stackit-fake]
  gp --> gf[gcp-fake]
```

## Clean up

```bash
kind delete cluster --name cloud-plugin
docker rm -f cloud-plugin-registry
```
