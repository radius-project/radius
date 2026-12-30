# The plugin base image. rad cloud publish adds a plugin's files under /plugin/files, and for a plugin with Go code
# its own build of /plugin/plugin.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

ARG TARGETARCH

COPY --chmod=0555 ./linux_${TARGETARCH:-amd64}/release/plugin /plugin/plugin

ENV RADIUS_PLUGIN_DIR=/plugin/files

USER 65532:65532

ENTRYPOINT ["/plugin/plugin"]
