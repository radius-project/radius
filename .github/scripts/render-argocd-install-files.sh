#!/bin/bash

# ------------------------------------------------------------
# Copyright 2026 The Radius Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
# ------------------------------------------------------------

# Renders the Argo CD install files attached to a Radius release, with the
# plugin sidecar pinned to the release's locked image (tag plus digest).
set -euo pipefail

readonly TEMPLATE_IMAGE="ghcr.io/radius-project/argocd-plugin:edge"
readonly -a INSTALL_FILES=(argocd-values.yaml argocd-repo-server-patch.yaml argocd-cm-patch.yaml)

IMAGE_LOCK=""
VERSION=""
SOURCE_DIR=""
OUTPUT_DIR=""

fail() {
    echo "Error: $*" >&2
    exit 1
}

usage() {
    fail "usage: render-argocd-install-files.sh --image-lock <file> --version <version> --source-dir <dir> --output-dir <dir>"
}

parse_args() {
    while [[ $# -gt 0 ]]; do
        [[ $# -ge 2 ]] || usage
        case "$1" in
            --image-lock) IMAGE_LOCK="$2" ;;
            --version) VERSION="$2" ;;
            --source-dir) SOURCE_DIR="$2" ;;
            --output-dir) OUTPUT_DIR="$2" ;;
            *) usage ;;
        esac
        shift 2
    done
    [[ -n "${IMAGE_LOCK}" && -n "${VERSION}" && -n "${SOURCE_DIR}" && -n "${OUTPUT_DIR}" ]] || usage
    [[ -f "${IMAGE_LOCK}" ]] || fail "image lock not found: ${IMAGE_LOCK}"
}

# Prints "<reference>@<digest>" for the locked plugin image of this version.
locked_image() {
    jq -er --arg version "${VERSION}" '
        [.[] | select(.name == "argocd-plugin")]
        | if length != 1 then error("expected one argocd-plugin entry") else .[0] end
        | select((.reference | endswith("/argocd-plugin:" + $version))
            and (.digest | test("^sha256:[0-9a-f]{64}$")))
        | .reference + "@" + .digest
    ' "${IMAGE_LOCK}" || fail "image lock has no valid argocd-plugin ${VERSION} entry: ${IMAGE_LOCK}"
}

# Replaces the single template image line so comments and block scalars stay intact.
pin_image() {
    local source="$1"
    local output="$2"
    local image="$3"
    local count

    count="$(grep -Ec "^[[:space:]]*image: ${TEMPLATE_IMAGE}$" "${source}" || true)"
    [[ "${count}" == "1" ]] || fail "expected one ${TEMPLATE_IMAGE} image in ${source}, found ${count}"
    awk -v template="image: ${TEMPLATE_IMAGE}" -v pinned="image: ${image}" '
        { line = $0; sub(/^[[:space:]]*/, "", line) }
        line == template { sub(/image: .*/, pinned) }
        { print }
    ' "${source}" > "${output}"
}

main() {
    local image
    local file

    parse_args "$@"
    command -v jq > /dev/null || fail "required command not found: jq"
    command -v yq > /dev/null || fail "required command not found: yq"
    for file in "${INSTALL_FILES[@]}"; do
        [[ -f "${SOURCE_DIR}/${file}" ]] || fail "install file template not found: ${SOURCE_DIR}/${file}"
    done
    image="$(locked_image)"
    mkdir -p "${OUTPUT_DIR}"

    pin_image "${SOURCE_DIR}/argocd-values.yaml" "${OUTPUT_DIR}/argocd-values.yaml" "${image}"
    pin_image "${SOURCE_DIR}/argocd-repo-server-patch.yaml" "${OUTPUT_DIR}/argocd-repo-server-patch.yaml" "${image}"
    cp "${SOURCE_DIR}/argocd-cm-patch.yaml" "${OUTPUT_DIR}/argocd-cm-patch.yaml"

    [[ "$(yq '.repoServer.extraContainers[0].image' "${OUTPUT_DIR}/argocd-values.yaml")" == "${image}" ]] ||
        fail "rendered argocd-values.yaml does not pin ${image}"
    [[ "$(yq '.spec.template.spec.containers[0].image' "${OUTPUT_DIR}/argocd-repo-server-patch.yaml")" == "${image}" ]] ||
        fail "rendered argocd-repo-server-patch.yaml does not pin ${image}"
    echo "Rendered Argo CD install files for ${image}"
}

main "$@"
