# The GCP fake (cmd/gcp-fake) for kind and other test clusters. Build the binary first, then the image:
#   GOOS=linux GOARCH=$(go env GOARCH) CGO_ENABLED=0 go build -o deploy/gcp-fake/gcp-fake ./cmd/gcp-fake
#   docker build -t gcp-fake:dev deploy/gcp-fake
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

WORKDIR /
COPY gcp-fake /gcp-fake

USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/gcp-fake"]
