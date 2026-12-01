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

# Patches OS package and Go module CVEs in a published Radius release image
# with Copacetic (copa), without rebuilding Radius. The patched image is
# scanned on every platform before anything is pushed, so an image that still
# has fixable HIGH or CRITICAL findings is never published. The release tag is
# never touched; the result goes to <version>-patched in the same repository.
#
# Push is a separate mode so copa and trivy run before registry credentials
# exist on the runner.
#
# Usage:
#   patch-release-images.sh images --images <a,b> --targets <file>
#   patch-release-images.sh patch --version <x.y.z> --image <name>
#       --targets <file> --work-dir <dir> [--builder <name>]
#       [--go-patching true|false]
#   patch-release-images.sh push --version <x.y.z> --image <name>
#       --targets <file> --work-dir <dir> --subjects-output <file>
#
# Requires jq and oras; patch mode also requires trivy and copa. Go patching
# uses copa's experimental library patching.

set -euo pipefail

readonly TAG_SUFFIX="-patched"
readonly COPA_TIMEOUT="${COPA_TIMEOUT:-90m}"

MODE=""
IMAGES=""
VERSION=""
IMAGE=""
TARGETS_FILE=""
WORK_DIR=""
BUILDER=""
GO_PATCHING="false"
SUBJECTS_OUTPUT=""

fail() {
    echo "Error: $*" >&2
    exit 1
}

usage() {
    sed -n '/^# Usage:/,/^# Requires/p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//' >&2
}

parse_args() {
    MODE="${1:-}"
    if [[ $# -gt 0 ]]; then
        shift
    fi
    while [[ $# -gt 0 ]]; do
        case "$1" in
            --images | --version | --image | --targets | --work-dir | --builder | \
                --go-patching | --subjects-output)
                [[ $# -ge 2 ]] || fail "$1 requires a value"
                case "$1" in
                    --images) IMAGES="$2" ;;
                    --version) VERSION="$2" ;;
                    --image) IMAGE="$2" ;;
                    --targets) TARGETS_FILE="$2" ;;
                    --work-dir) WORK_DIR="$2" ;;
                    --builder) BUILDER="$2" ;;
                    --go-patching) GO_PATCHING="$2" ;;
                    --subjects-output) SUBJECTS_OUTPUT="$2" ;;
                esac
                shift 2
                ;;
            *)
                usage
                fail "unknown argument: $1"
                ;;
        esac
    done
    [[ -f "${TARGETS_FILE}" ]] || fail "targets file not found: ${TARGETS_FILE}"
}

# Prints the required platforms of a Radius-built image, one per line.
image_platforms() {
    local name="$1"

    jq -er --arg name "${name}" '
        [.images[] | select(.name == $name and .radiusBuild == true)]
        | if length == 1 then .[0].requiredPlatforms[] else empty end
    ' "${TARGETS_FILE}" 2> /dev/null ||
        fail "${name} is not a Radius-built image in ${TARGETS_FILE}"
}

# Prints the validated image list as a compact JSON array for a job matrix.
list_images() {
    local -a names=()
    local name

    IFS=',' read -r -a names <<< "${IMAGES//[[:space:]]/}"
    [[ ${#names[@]} -gt 0 ]] || fail "--images must name at least one image"
    for name in "${names[@]}"; do
        [[ -n "${name}" ]] || fail "--images has an empty entry"
        image_platforms "${name}" > /dev/null
    done
    printf '%s\n' "${names[@]}" | jq -Rsc 'split("\n") | map(select(length > 0)) | unique'
}

validate_image_args() {
    [[ "${VERSION}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
        fail "--version must be a published release version such as 0.62.0, got '${VERSION}'"
    [[ -n "${IMAGE}" ]] || fail "--image is required"
    [[ -n "${WORK_DIR}" ]] || fail "--work-dir is required"
    [[ "${GO_PATCHING}" == "true" || "${GO_PATCHING}" == "false" ]] ||
        fail "--go-patching must be true or false"
    image_platforms "${IMAGE}" > /dev/null
}

image_repository() {
    printf '%s/%s\n' "$(jq -er '.imageRegistry' "${TARGETS_FILE}")" "${IMAGE}"
}

# Prints the trivy report file name for a platform, e.g. linux-arm-v7.json.
platform_file() {
    printf '%s.json\n' "${1//\//-}"
}

# Writes an OCI layout that holds only one platform of the patched layout, so
# trivy scans that platform. trivy ignores --platform for a multi-platform
# layout and always picks one manifest.
single_platform_layout() {
    local source="$1"
    local platform="$2"
    local target="$3"

    mkdir -p "${target}"
    ln -s "$(cd "${source}" && pwd)/blobs" "${target}/blobs"
    cp "${source}/oci-layout" "${target}/oci-layout"
    jq -e --arg platform "${platform}" '
        .manifests |= map(select(
            ([.platform.os, .platform.architecture, .platform.variant]
                | map(select(. != null)) | join("/")) == $platform))
        | if (.manifests | length) == 1 then . else
            error("patched layout has no single manifest for \($platform)") end
    ' "${source}/index.json" > "${target}/index.json"
}

# Fails unless the patched layout lists exactly the required platforms.
check_layout_platforms() {
    local layout="$1"
    local expected="$2"
    local actual

    # Platforms copa leaves unchanged keep their buildx attestation manifest,
    # listed as unknown/unknown.
    actual="$(jq -r '.manifests[]
        | select(.annotations["vnd.docker.reference.type"] != "attestation-manifest")
        | .platform | [.os, .architecture, .variant] | map(select(. != null)) | join("/")' \
        "${layout}/index.json" | sort)"
    if [[ "${actual}" != "$(sort <<< "${expected}")" ]]; then
        fail "patched layout platforms do not match the release:
expected:
${expected}
got:
${actual}"
    fi
}

# Lists fixable HIGH or CRITICAL Go findings that an OS-only run leaves in
# place, in the log and the job summary, without failing the run.
report_unpatched_go() {
    local scan_dir="$1"
    local platform="$2"
    local findings

    findings="$(trivy image --quiet --input "${scan_dir}" --pkg-types library \
        --severity HIGH,CRITICAL --ignore-unfixed --exit-code 0 --format json |
        jq -r '[.Results[]?.Vulnerabilities[]?
            | "| \(.PkgName) | \(.InstalledVersion) | \(.FixedVersion) | \(.VulnerabilityID) | \(.Severity) |"]
            | unique | .[]')"
    [[ -n "${findings}" ]] || return 0
    echo "Not patched (Go patching is off) in ${IMAGE} ${platform}:"
    echo "${findings}"
    if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
        {
            echo "### ${IMAGE} ${platform}: Go findings not patched"
            echo
            echo "| Package | Installed | Fixed | ID | Severity |"
            echo "| ------- | --------- | ----- | -- | -------- |"
            echo "${findings}"
            echo
        } >> "${GITHUB_STEP_SUMMARY}"
    fi
}

# Fails on fixable HIGH or CRITICAL findings in the package types that were
# patched. Without Go patching, Go findings are listed but do not fail the run.
scan_platforms() {
    local layout="$1"
    local platforms="$2"
    local platform
    local scan_dir
    local gated_types="os"
    local -a failed=()

    if [[ "${GO_PATCHING}" == "true" ]]; then
        gated_types="os,library"
    fi
    while IFS= read -r platform; do
        scan_dir="${WORK_DIR}/scan/${platform//\//-}"
        single_platform_layout "${layout}" "${platform}" "${scan_dir}"
        echo "Scanning ${IMAGE} ${platform} (${gated_types}) for fixable HIGH and CRITICAL findings"
        if ! trivy image --quiet --input "${scan_dir}" --pkg-types "${gated_types}" \
            --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1 \
            --format table; then
            failed+=("${platform}")
        fi
        if [[ "${GO_PATCHING}" != "true" ]]; then
            report_unpatched_go "${scan_dir}" "${platform}"
        fi
    done <<< "${platforms}"
    if [[ ${#failed[@]} -gt 0 ]]; then
        fail "${IMAGE} still has fixable HIGH or CRITICAL findings on ${failed[*]}; nothing was pushed"
    fi
}

# copa writes the platform manifests straight into index.json, so store that
# index as a blob and tag it. The blob is what gets pushed and attested.
tag_layout_index() {
    local layout="$1"
    local tag="$2"
    local index_file="${WORK_DIR}/index-blob.json"
    local digest
    local size

    jq -c 'del(.annotations)' "${layout}/index.json" > "${index_file}"
    digest="sha256:$(sha256sum "${index_file}" | awk '{ print $1 }')"
    size="$(wc -c < "${index_file}" | tr -d '[:space:]')"
    cp "${index_file}" "${layout}/blobs/sha256/${digest#sha256:}"
    jq -n --arg digest "${digest}" --argjson size "${size}" --arg tag "${tag}" '{
        schemaVersion: 2,
        mediaType: "application/vnd.oci.image.index.v1+json",
        manifests: [{
            mediaType: "application/vnd.oci.image.index.v1+json",
            digest: $digest,
            size: $size,
            annotations: {"org.opencontainers.image.ref.name": $tag}
        }]
    }' > "${layout}/index.json"
    printf '%s\n' "${digest}"
}

patch_image() {
    local repository
    local source_ref
    local source_digest
    local media_type
    local patched_tag="${VERSION}${TAG_SUFFIX}"
    local platforms
    local platform
    local reports="${WORK_DIR}/reports"
    local layout="${WORK_DIR}/oci"
    local digest
    local -a copa_args

    platforms="$(image_platforms "${IMAGE}")"
    repository="$(image_repository)"
    rm -rf "${WORK_DIR}"
    mkdir -p "${reports}"

    source_digest="$(oras resolve "${repository}:${VERSION}")" ||
        fail "release image ${repository}:${VERSION} was not found"
    source_ref="${repository}:${VERSION}@${source_digest}"
    media_type="$(oras manifest fetch --descriptor "${source_ref}" | jq -r '.mediaType')"
    case "${media_type}" in
        application/vnd.oci.image.index.v1+json | \
            application/vnd.docker.distribution.manifest.list.v2+json) ;;
        *) fail "${source_ref} is not a multi-platform index (${media_type})" ;;
    esac
    echo "Patching ${source_ref}"

    # No severity filter: Go advisories often have UNKNOWN severity and copa
    # can only fix what the report lists.
    while IFS= read -r platform; do
        trivy image --quiet --image-src remote --platform "${platform}" \
            --format json --output "${reports}/$(platform_file "${platform}")" \
            "${source_ref}"
    done <<< "${platforms}"

    copa_args=(
        --image "${source_ref}"
        --report "${reports}"
        --tag "${patched_tag}"
        --oci-dir "${layout}"
        --timeout "${COPA_TIMEOUT}"
        --progress plain
    )
    if [[ -n "${BUILDER}" ]]; then
        copa_args+=(--addr "buildx://${BUILDER}")
    fi
    if [[ "${GO_PATCHING}" == "true" ]]; then
        # Minor module upgrades are needed because some Go fixes, such as
        # golang.org/x/net, ship only in a newer minor version. The toolchain
        # stays on the release's Go minor version for standard library fixes.
        copa_args+=(
            --pkg-types "os,library"
            --library-patch-level minor
            --toolchain-patch-level patch
            --go-vcs-url "https://github.com/radius-project/radius@v${VERSION}"
        )
        COPA_EXPERIMENTAL=1 copa patch "${copa_args[@]}"
    else
        copa patch "${copa_args[@]}"
    fi

    [[ -f "${layout}/index.json" ]] || fail "copa did not write an OCI layout"
    check_layout_platforms "${layout}" "${platforms}"
    scan_platforms "${layout}" "${platforms}"

    digest="$(tag_layout_index "${layout}" "${patched_tag}")"
    printf '%s\n' "${digest}" > "${WORK_DIR}/digest"
    echo "Patched ${IMAGE} index digest: ${digest}; layout is in ${layout}"
}

push_image() {
    local repository
    local patched_tag="${VERSION}${TAG_SUFFIX}"
    local layout="${WORK_DIR}/oci"
    local digest
    local pushed

    [[ -n "${SUBJECTS_OUTPUT}" ]] || fail "--subjects-output is required"
    [[ -f "${WORK_DIR}/digest" ]] || fail "no scanned patched image in ${WORK_DIR}; run patch first"
    repository="$(image_repository)"
    digest="$(cat "${WORK_DIR}/digest")"

    oras cp --from-oci-layout "${layout}:${patched_tag}" "${repository}:${patched_tag}"
    pushed="$(oras resolve "${repository}:${patched_tag}")"
    [[ "${pushed}" == "${digest}" ]] ||
        fail "pushed ${repository}:${patched_tag} resolves to ${pushed}, expected ${digest}"
    echo "Pushed ${repository}:${patched_tag}@${digest}"

    mkdir -p "$(dirname "${SUBJECTS_OUTPUT}")"
    printf '%s  %s\n' "${digest#sha256:}" "${repository}" >> "${SUBJECTS_OUTPUT}"
}

main() {
    parse_args "$@"
    command -v jq > /dev/null || fail "required command not found: jq"
    case "${MODE}" in
        images)
            list_images
            ;;
        patch)
            validate_image_args
            patch_image
            ;;
        push)
            validate_image_args
            push_image
            ;;
        *)
            usage
            fail "mode must be images, patch, or push"
            ;;
    esac
}

main "$@"
