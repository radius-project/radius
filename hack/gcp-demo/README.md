# GCP demo on kind

> UCP now serves GCP through the GCP cloud provider plugin, so this demo's `ucp.gcp.*` chart values are gone. Use
> [the cloud provider plugin demo](../cloud-plugin-demo/README.md), which runs GCP the same way against the GCP fake.

Runs Radius with UCP's GCP plane on a local kind cluster. By default it runs against the GCP fake (`cmd/gcp-fake`),
so the whole flow works without a GCP project or credits, and nothing calls Google. [Real GCP](#real-gcp) runs the
same steps against a project.

## Prerequisites

- Docker, kind, kubectl, Helm, and Go. `demo.sh` uses the Bicep CLI that `rad` uses, `$BICEP` or `~/.rad/bin/bicep`,
  and downloads it with `rad bicep download` when it's missing.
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
| --- | --- | --- |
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

## Recipe Pack (optional)

`PACK=1 CONTRIB_DIR=<checkout> hack/gcp-demo/demo.sh` adds step 9, which uses the gcp-kubernetes Recipe Pack from a
[resource-types-contrib](https://github.com/radius-project/resource-types-contrib) checkout of the branch that has
`recipe-packs/gcp-kubernetes`. It follows the pack's README:

1. Adds the `gcp` extension to the checkout's `bicepconfig.json` with `.github/scripts/update-bicepconfig.sh`. This
   changes the checkout.
2. Publishes every Recipe the pack uses to the local registry, and writes `gcp-kubernetes.local.bicep`, a copy of the
   pack that points at them, with `.github/scripts/prepare-local-recipe-pack.sh`.
3. Registers the `Radius.Storage/objectStorage` type that allows `gcs`, deploys the pack, and deletes the copy.
4. Associates the pack with the environment with `rad env update --recipe-packs gcp-kubernetes`, which replaces the
   default pack.

Then a `Radius.Storage/objectStorage` creates a Cloud Storage bucket named `<BUCKET_PREFIX>-<hash>`, and `rad app
delete` deletes it.

## Real GCP

Real GCP uses the same scripts. UCP gets Google credentials through workload identity federation: the chart's
`global.gcp.workloadIdentity` gives UCP's pod a projected service account token with the pool provider's audience,
`https://iam.googleapis.com/projects/<number>/locations/global/workloadIdentityPools/radius/providers/kubernetes`,
and an `external_account` credential config that reads it, so there's no key and no `rad credential register gcp`.
The one-time Google Cloud setup is the gcp-kubernetes Recipe Pack's
`recipe-packs/gcp-kubernetes/setup/gcp-setup.sh` in resource-types-contrib, which `kind-up.sh` runs from
`CONTRIB_DIR`. It creates the pool `radius` and the provider `kubernetes` with the
cluster's signing keys, grants the pods in the environment's namespace access to buckets under the prefix and to
Pub/Sub, and grants UCP's service account, `system:serviceaccount:radius-system:ucp`, `roles/storage.admin` and
`roles/pubsub.editor`. It needs `gcloud` signed in as a project owner.

```bash
export GCP_MODE=real GCP_PROJECT=<project-id> GCP_PROJECT_NUMBER=<project-number> BUCKET_PREFIX=<prefix>
export CONTRIB_DIR=<resource-types-contrib checkout>
GCP_SETUP_DRY_RUN=1 hack/gcp-demo/kind-up.sh   # prints the gcloud commands instead of running them
hack/gcp-demo/kind-up.sh
hack/gcp-demo/demo.sh                          # PACK=1 for the Recipe Pack
```

- kind makes new signing keys each time it creates a cluster, so run `kind-up.sh` again, which runs the setup again,
  after you recreate the cluster.
- `GCP_NAMESPACES` lists the environment namespaces the setup grants, separated by spaces. The default is `gcp-demo`.
- The demo's bucket is `<BUCKET_PREFIX>-uploads`, because bucket names are global. Set `BUCKET` to change it.
- `demo.sh` doesn't print GCP calls with real GCP. Use the Cloud console or `gcloud` to see the resources.
- Cloud Storage's always free tier covers regional buckets only in `us-central1`, `us-east1`, and `us-west1`.

## Clean up

```bash
kind delete cluster --name gcp-demo
docker rm -f gcp-demo-registry
```

With real GCP, delete the resources first with step 8 of `demo.sh`. The pool and its grants stay in the project.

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
