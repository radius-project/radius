# GCP fake

An in-memory fake of the Google APIs UCP's GCP plane calls: Cloud Storage buckets, Pub/Sub topics and
subscriptions, and an Artifact Registry-style API with long-running operations. It enforces each API's request shape,
so UCP can be tested end to end without a GCP project or credits. The code is in `pkg/ucp/gcp/gcpfake`.

## Run it locally

```bash
go run ./cmd/gcp-fake --addr :8080
```

Then point a local UCP at it in its config file:

```yaml
gcp:
  endpoint: "http://localhost:8080"
  staticToken: "fake-token"
```

## Run it on kind

```bash
GOOS=linux GOARCH=$(go env GOARCH) CGO_ENABLED=0 go build -o deploy/gcp-fake/gcp-fake ./cmd/gcp-fake
docker build -t gcp-fake:dev deploy/gcp-fake
kind load docker-image gcp-fake:dev
kubectl apply -f deploy/gcp-fake/gcp-fake.yaml
rad install kubernetes --set ucp.gcp.endpoint=http://gcp-fake.radius-system:8080,ucp.gcp.staticToken=fake-token
```

With `staticToken` set, UCP sends that token instead of one from a registered GCP credential, so no
`rad credential register gcp` is needed. Never set it when UCP calls Google.

## Flags

- `--consistency-delay` (default `2s`): how long after a create a Pub/Sub read answers 404, as the real API may.
- `--operation-polls` (default `2`): how many reads of a long-running operation answer `done: false`.
