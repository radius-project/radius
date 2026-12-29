# Cloud definition demo

Adds GCP to Radius from the GCP cloud definition, with no GCP code in Radius, and uses it on a kind cluster. A fake
answers GCP's calls from the examples in the definition's `tests/`, so nothing calls GCP and nothing costs money.

## What it shows

1. `rad cloud init` reads Google's Discovery documents for Cloud Storage, Pub/Sub, Cloud Run, and Cloud SQL, and
   lists the types it found and the ones it left out, with the reason.
2. `rad cloud test` runs Radius's engine against the examples from Google's docs in the definition's `tests/`.
3. `rad cloud install` stores the tested types in Radius and writes the `gcp` Bicep extension. UCP serves them at
   once.
4. An environment with a GCP scope, `rad env create --cloud-scope gcp=projects/<project>/locations/<location>`, and
   a Recipe Pack with the GCP Pub/Sub Recipe for `Radius.Messaging/queues`, which reads `context.clouds.gcp`.
5. One deploy: a Cloud Storage bucket and a Cloud Run service declared in Bicep, a queue that the Recipe turns into a
   topic and a subscription, and a container that connects to all three.
6. The same deploy again, which only reads GCP.
7. A new definition without Cloud Run while a Cloud Run service exists, which Radius refuses.
8. The application graph, and delete.

## Run it

You need Docker, kind, kubectl, helm, jq, a checkout of
[radius-cloud-gcp](https://github.com/radius-project/radius-cloud-gcp) next to this repository, and a
resource-types-contrib checkout whose GCP Recipes read `context.clouds`. `DE_IMAGE` is a deployment engine image that
sends every `/planes/` scope to UCP.

```bash
hack/cloud-demo/kind-up.sh
CONTRIB_DIR=<resource-types-contrib checkout> hack/cloud-demo/demo.sh
```

`kind-up.sh` makes the `cloud-demo` cluster and a registry on port 5013, builds the Radius images and the fake, and
installs Radius with `ucp.cloudEndpoints.gcp` sent to the fake. Set `CLUSTER`, `REGISTRY_PORT`, and `GCP_DIR` to use
others, and `SKIP_RADIUS_IMAGES=1` to reuse images already built.

## The fake

`fake/` serves the definition's test files in the replay fake's serving mode: it answers a call by method and URL with
the next matching example, and a read gets what the create wrote, so a resource reads back as deployed. `rad cloud
test` uses the same examples with a stricter fake that checks every call and request body.
