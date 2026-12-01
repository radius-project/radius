# Use Debian slim image to support the .NET-based Bicep CLI runtime.
FROM debian:13.7-slim@sha256:a72b4433de1cf7d6bae0c4cee74d0547f58601a643b3375f070c51600d63b6b2

ARG TARGETARCH
ARG PREFETCH_EXTENSIONS=true

ENV DOTNET_SYSTEM_GLOBALIZATION_INVARIANT=1 \
    HOME=/home/argocd \
    BICEP=/usr/local/bin/bicep

# Install ca-certificates and openssl (required by the Bicep/.NET runtime) and
# create the non-root argocd user (uid 999) expected by Argo CD CMP sidecars.
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates openssl && \
    rm -rf /var/lib/apt/lists/* && \
    groupadd -g 999 argocd && \
    useradd -u 999 -g 999 -d /home/argocd -m -s /sbin/nologin argocd && \
    mkdir -p /home/argocd/.rad/bin /home/argocd/.bicep /home/argocd/cmp-server/config /etc/radius && \
    chown -R 999:999 /home/argocd

# Copy the Radius CLI and pinned Bicep CLI binaries for the target architecture.
COPY --chmod=0755 ./linux_${TARGETARCH:-amd64}/release/rad /usr/local/bin/rad
COPY --chmod=0755 ./linux_${TARGETARCH:-amd64}/release/bicep/bicep /usr/local/bin/bicep

# Copy CMP plugin configuration, generation entrypoint, and fallback Bicep config.
COPY --chown=999:999 ./linux_${TARGETARCH:-amd64}/release/argocd-plugin/README.md /home/argocd/cmp-server/README.md
COPY --chown=999:999 ./linux_${TARGETARCH:-amd64}/release/argocd-plugin/plugin.yaml /home/argocd/cmp-server/config/plugin.yaml
COPY --chmod=0755 ./linux_${TARGETARCH:-amd64}/release/argocd-plugin/radius-generate.sh /usr/local/bin/radius-generate.sh
COPY --chown=999:999 ./linux_${TARGETARCH:-amd64}/release/argocd-plugin/prefetch/bicepconfig.json /bicepconfig.json
COPY --chown=999:999 ./linux_${TARGETARCH:-amd64}/release/argocd-plugin/prefetch/bicepconfig.json /etc/radius/bicepconfig.json
COPY --chown=999:999 ./linux_${TARGETARCH:-amd64}/release/argocd-plugin/prefetch/ /tmp/prefetch/

# Run as non-root user (uid 999) so pre-fetched Bicep extensions under
# /home/argocd/.bicep are owned by the runtime user.
USER 999

# Link bicep into /home/argocd/.rad/bin/bicep and pre-fetch the Radius Bicep
# extension into /home/argocd/.bicep so standard syncs need no network egress.
RUN ln -s /usr/local/bin/bicep /home/argocd/.rad/bin/bicep && \
    if [ "${PREFETCH_EXTENSIONS}" = "true" ]; then \
        rad bicep generate-kubernetes-manifest /tmp/prefetch/main.bicep --group default --destination-file - > /dev/null; \
    fi && \
    rm -rf /tmp/prefetch

WORKDIR /home/argocd

ENTRYPOINT ["/var/run/argocd/argocd-cmp-server"]
