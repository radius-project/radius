#!/usr/bin/env bash

# Makes dockerd pull Docker Hub images through mirror.gcr.io first. Dockerd
# falls back to Docker Hub when the mirror fails, and image names and digests
# don't change. registry-mirrors is reloaded on SIGHUP, so running containers
# keep running. Best effort: on any problem this prints a warning and pulls go
# straight to Docker Hub as before. Requires jq, sudo and systemd.

set -euo pipefail

readonly MIRROR="${DOCKER_HUB_MIRROR:-https://mirror.gcr.io}"
readonly CONFIG="${DOCKER_DAEMON_CONFIG:-/etc/docker/daemon.json}"

skip() {
    echo "::warning::Docker Hub pulls won't use ${MIRROR}: $*"
    exit 0
}

mirror_active() {
    local mirrors
    mirrors="$(docker info --format '{{json .RegistryConfig.Mirrors}}')" ||
        return 1
    # Dockerd tries mirrors in order, so this one must come first.
    jq -e --arg mirror "${MIRROR%/}" \
        '(.[0]? // "" | rtrimstr("/")) == $mirror' <<< "${mirrors}" > /dev/null
}

if mirror_active; then
    echo "Docker Hub pulls already use ${MIRROR}"
    exit 0
fi

current='{}'
if sudo test -s "${CONFIG}"; then
    current="$(sudo cat "${CONFIG}")" || skip "can't read ${CONFIG}"
fi
if [[ -z "${current//[[:space:]]/}" ]]; then
    current='{}'
fi
updated="$(jq -e --arg mirror "${MIRROR}" \
    '."registry-mirrors" = [$mirror] + ((."registry-mirrors" // []) - [$mirror])' \
    <<< "${current}")" || skip "can't update ${CONFIG}"

sudo mkdir -p "$(dirname "${CONFIG}")" || skip "can't create ${CONFIG}"
printf '%s\n' "${updated}" | sudo tee "${CONFIG}" > /dev/null ||
    skip "can't write ${CONFIG}"
sudo systemctl reload docker || skip "reloading dockerd failed"

for _ in {1..10}; do
    if mirror_active; then
        echo "Docker Hub pulls now try ${MIRROR} first"
        exit 0
    fi
    sleep 1
done
skip "dockerd didn't load it after a reload"
