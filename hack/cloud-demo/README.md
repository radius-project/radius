# Plugin demo

Adds GCP to Radius with the GCP plugin, with no GCP code in Radius, and uses it on a kind cluster. A fake answers GCP's calls from the examples in the plugin's `tests/`, so nothing calls GCP and nothing costs money.

## What it shows

1. `rad cloud init` reads Google's Discovery documents for Cloud Storage, Pub/Sub, Cloud Run, and Cloud SQL, and lists the types it found and the ones it left out, with the reason.
2. `rad cloud test` runs the plugin and Radius's engine against the examples from Google's docs in the plugin's `tests/`.
3. `rad cloud publish` builds the plugin's image, with no Dockerfile, and pushes it to the local registry.
4. `rad cloud install` runs the plugin in its own pod, stores its tested types in Radius, and writes the `gcp` Bicep extension. UCP serves them at once.
5. An environment with a GCP scope, `rad env create --cloud-scope gcp=projects/<project>/locations/<location>`, and a Recipe Pack with the GCP Pub/Sub Recipe for `Radius.Messaging/queues`, which reads `context.clouds.gcp`.
6. One deploy: a Cloud Storage bucket and a Cloud Run service declared in Bicep, a queue that the Recipe turns into a topic and a subscription, and a container that connects to all three.
7. The same deploy again, which only reads GCP, and again after the plugin's pod restarts.
8. A plugin image without Cloud Run while a Cloud Run service exists, which Radius refuses.
9. The application graph, and delete.

## Run it

You need Docker, kind, kubectl, helm, jq, Go, a checkout of [plugin-gcp](https://github.com/radius-project/plugin-gcp) next to this repository, and a resource-types-contrib checkout whose GCP Recipes read `context.clouds`. `DE_IMAGE` is a deployment engine image that sends every `/planes/` scope to UCP.

```bash
hack/cloud-demo/kind-up.sh
CONTRIB_DIR=<resource-types-contrib checkout> hack/cloud-demo/demo.sh
```

`kind-up.sh` makes the `cloud-demo` cluster and a registry on port 5013, builds the Radius images and the fake, and installs Radius with a static token for the GCP plugin. Set `CLUSTER`, `REGISTRY_PORT`, and `GCP_DIR` to use others, and `SKIP_RADIUS_IMAGES=1` to reuse images already built. Set `EXTRA_PLUGINS` to more plugins' repos, separated by spaces, to have the fake serve their tests too and give each plugin a static token.

## The fake

`fake/` serves the plugin's test files in the replay fake's serving mode: it answers a call by method and URL with the next matching example, and a read gets what the create wrote, so a resource reads back as deployed. `rad cloud test` uses the same examples with a stricter fake that checks every call and request body. `rad cloud install --env RADIUS_PLUGIN_CLOUD_ENDPOINT=http://cloud-fake.radius-system:8080` sends the plugin's calls to it.
