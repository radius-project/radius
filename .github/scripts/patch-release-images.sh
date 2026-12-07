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
# with Copacetic (copa), without rebuilding Radius. An image with nothing to
# fix in this run's scope is skipped. The patched image is scanned on every
# platform before anything is pushed, so an image that still has fixable HIGH
# or CRITICAL findings is never published. No existing tag is touched: each
# run pushes <version>-patched.<N>, with the next free N for that image.
#
# Each mode runs in its own workflow job. Only push holds registry
# credentials and only subjects feeds the signing job, and neither runs copa
# or trivy, so those tools never get a token that could write another tag or
# package or sign an arbitrary digest. The patched content itself still comes
# from copa, as any build output comes from its build tools.
#
# Usage:
#   patch-release-images.sh images --version <x.y.z> [--images <a,b>]
#       --targets <file> [--digests-output <file>]
#   patch-release-images.sh patch --version <x.y.z> --image <name>
#       --targets <file> --source-digest <sha256:...> --work-dir <dir>
#       [--builder <name>] [--go-patching true --source-commit <sha>]
#   patch-release-images.sh layout-artifact --image <name> --targets <file>
#       --run-id <id>
#   patch-release-images.sh push --version <x.y.z> --image <name>
#       --targets <file> --layout <dir> --subjects-output <file>
#   patch-release-images.sh subjects --version <x.y.z> --images <a,b>
#       --targets <file> --subjects-dir <dir> --output <file>
#       --summary-output <file> [--go-patching true]
#
# Requires jq. images and layout-artifact also require gh; patch requires
# oras, trivy and copa; push requires oras; subjects requires docker buildx, oras, and gh. Go
# patching uses copa's experimental library patching.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly SCRIPT_DIR
# shellcheck source=.github/scripts/release-version.sh
source "${SCRIPT_DIR}/release-version.sh"

readonly TAG_SUFFIX="-patched"
readonly SIGNER_WORKFLOW_PATH=".github/workflows/patch-release-images.yaml"
readonly COPA_TIMEOUT="${COPA_TIMEOUT:-90m}"
readonly VERIFY_RETRY_SECONDS="${VERIFY_RETRY_SECONDS:-5}"
readonly LAYOUT_TRIES="${LAYOUT_TRIES:-6}"
readonly LAYOUT_RETRY_SECONDS="${LAYOUT_RETRY_SECONDS:-20}"

MODE=""
IMAGES=""
VERSION=""
IMAGE=""
TARGETS_FILE=""
WORK_DIR=""
BUILDER=""
GO_PATCHING="false"
SUBJECTS_OUTPUT=""
LAYOUT=""
SUBJECTS_DIR=""
SUMMARY_OUTPUT=""
OUTPUT=""
DIGESTS_OUTPUT=""
SOURCE_DIGEST=""
SOURCE_COMMIT=""
RUN_ID=""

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
                --go-patching | --subjects-output | --layout | --subjects-dir | --output | \
                --digests-output | --source-digest | --source-commit | --run-id | \
                --summary-output)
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
                    --layout) LAYOUT="$2" ;;
                    --subjects-dir) SUBJECTS_DIR="$2" ;;
                    --output) OUTPUT="$2" ;;
                    --digests-output) DIGESTS_OUTPUT="$2" ;;
                    --source-digest) SOURCE_DIGEST="$2" ;;
                    --source-commit) SOURCE_COMMIT="$2" ;;
                    --run-id) RUN_ID="$2" ;;
                    --summary-output) SUMMARY_OUTPUT="$2" ;;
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

# Prints the Radius-built images release v<version> declared, as a JSON array,
# from the targets file committed at its tag. A release that predates that file
# uses the frozen legacy inventory, as release parity does. Only a confirmed
# HTTP 404 takes that fallback; any other lookup error fails the run.
release_images() {
    local repository
    local targets
    local error_file
    local error

    repository="$(jq -er '.repository' "${TARGETS_FILE}")" ||
        fail "targets file has no repository"
    error_file="$(mktemp)"
    if targets="$(gh api -H 'Accept: application/vnd.github.raw+json' \
        "repos/${repository}/contents/.github/release-parity/targets.json?ref=v${VERSION}" \
        2> "${error_file}")"; then
        rm -f "${error_file}"
    else
        error="$(cat "${error_file}")"
        rm -f "${error_file}"
        grep -Eq '^gh: .* \(HTTP 404\)$' <<< "${error}" ||
            fail "could not read the targets of release v${VERSION}: ${error}"
        targets="$(cat "${SCRIPT_DIR}/../release-parity/legacy-targets.json")" ||
            fail "could not read the legacy release targets"
    fi
    jq -ec '[.images[] | select(.radiusBuild == true) | .name] | unique' <<< "${targets}" ||
        fail "could not read the Radius-built images of release v${VERSION}"
}

# Prints the validated image list as a compact JSON array for a job matrix.
# With no list, that is every Radius-built image the requested release also
# declared, so an image added after that release isn't expected to have a lock.
list_images() {
    local -a names=()
    local name
    local declared

    if [[ -z "${IMAGES//[[:space:]]/}" ]]; then
        declared="$(release_images)"
        jq -c --argjson declared "${declared}" \
            '[.images[] | select(.radiusBuild == true) | .name | select(IN($declared[]))] | unique' \
            "${TARGETS_FILE}" ||
            fail "could not read the Radius-built images from ${TARGETS_FILE}"
        return
    fi
    # read -a drops a trailing empty field, so check the whole list first.
    [[ "${IMAGES//[[:space:]]/}" =~ ^[^,]+(,[^,]+)*$ ]] || fail "--images has an empty entry"
    IFS=',' read -r -a names <<< "${IMAGES//[[:space:]]/}"
    for name in "${names[@]}"; do
        image_platforms "${name}" > /dev/null
    done
    printf '%s\n' "${names[@]}" | jq -Rsc 'split("\n") | map(select(length > 0)) | unique'
}

validate_version() {
    is_radius_release_version "${VERSION}" ||
        fail "--version must be a published release version such as 0.62.0 or 0.62.0-rc.1, got '${VERSION}'"
}

# Fails unless v<version> is a published GitHub Release. Release images are
# pushed while the release is still a draft, so an image tag alone does not
# prove the release was approved. Published prereleases are allowed.
check_published_release() {
    local repository
    local tag="v${VERSION}"
    local release

    repository="$(jq -er '.repository' "${TARGETS_FILE}")" ||
        fail "targets file has no repository"
    release="$(gh api "repos/${repository}/releases/tags/${tag}")" ||
        fail "${tag} is not a published GitHub Release of ${repository}, or the lookup failed"
    jq -e '.draft == false' <<< "${release}" > /dev/null ||
        fail "${tag} is still a draft release; only published releases can be patched"
}

# Prints a JSON object mapping each selected image to the digest and source
# commit the release recorded for it, as {"digest": ..., "commit": ...}, read
# from the same image locks the release workflow attests:
# production-image-digests.json, or <image>-image-digests.json for other
# Radius-built images. A missing asset or entry fails the run, so an image is
# only patched from bytes the release itself published. The commit is empty
# if the lock has no full commit SHA; Go patching then refuses to run.
recorded_digests() {
    local selected="$1"
    local repository
    local registry
    local name
    local asset
    local lock
    local digest
    local digests='{}'
    local locks_dir

    repository="$(jq -er '.repository' "${TARGETS_FILE}")" ||
        fail "targets file has no repository"
    registry="$(jq -er '.imageRegistry' "${TARGETS_FILE}")" ||
        fail "targets file has no imageRegistry"
    locks_dir="$(mktemp -d)"
    for name in $(jq -r '.[]' <<< "${selected}"); do
        asset="$(jq -er --arg name "${name}" '.images[] | select(.name == $name)
            | if .category == "production" then "production" else .name end' \
            "${TARGETS_FILE}")-image-digests.json" ||
            fail "could not find the image lock for ${name}"
        lock="${locks_dir}/${asset}"
        if [[ ! -f "${lock}" ]]; then
            gh release download "v${VERSION}" --repo "${repository}" \
                --pattern "${asset}" --output "${lock}" > /dev/null ||
                fail "release v${VERSION} has no ${asset}, so its image digests can't be checked"
        fi
        digest="$(jq -ec --arg name "${name}" --arg repository "${registry}/${name}" '
            [.[] | select(.name == $name)]
            | if length == 1 and (.[0].digest | test("^sha256:[0-9a-f]{64}$"))
                and .[0].immutableReference == ($repository + "@" + .[0].digest)
              then {digest: .[0].digest,
                commit: (.[0].sourceSha // "" | if test("^[0-9a-f]{40}$") then . else "" end)}
              else error("bad entry") end' "${lock}")" ||
            fail "${asset} of v${VERSION} has no valid digest for ${name}"
        digests="$(jq -c --arg name "${name}" --argjson entry "${digest}" '. + {($name): $entry}' \
            <<< "${digests}")"
    done
    rm -rf "${locks_dir}"
    printf '%s\n' "${digests}"
}

validate_image_args() {
    validate_version
    [[ -n "${IMAGE}" ]] || fail "--image is required"
    [[ "${GO_PATCHING}" == "true" || "${GO_PATCHING}" == "false" ]] ||
        fail "--go-patching must be true or false"
    if [[ "${GO_PATCHING}" == "true" && ! "${SOURCE_COMMIT}" =~ ^[0-9a-f]{40}$ ]]; then
        fail "Go patching needs --source-commit, the full commit the release recorded for ${IMAGE}; its image lock has none"
    fi
    image_platforms "${IMAGE}" > /dev/null
}

image_repository() {
    local registry

    registry="$(jq -er '.imageRegistry' "${TARGETS_FILE}")" ||
        fail "targets file has no imageRegistry"
    printf '%s/%s\n' "${registry}" "${1:-${IMAGE}}"
}

# macOS before 15 ships shasum and openssl rather than GNU sha256sum.
sha256_file() {
    if command -v sha256sum > /dev/null 2>&1; then
        sha256sum "$1" | cut -d ' ' -f 1
    elif command -v shasum > /dev/null 2>&1; then
        shasum -a 256 "$1" | cut -d ' ' -f 1
    else
        openssl dgst -sha256 "$1" | awk '{ print $NF }'
    fi
}

# Creates the work directory, or accepts an existing empty one. It never
# deletes anything, so a mistyped path can't remove a user's files.
prepare_work_dir() {
    [[ -n "${WORK_DIR}" ]] || fail "--work-dir is required"
    if [[ -e "${WORK_DIR}" || -L "${WORK_DIR}" ]]; then
        [[ -d "${WORK_DIR}" && ! -L "${WORK_DIR}" ]] ||
            fail "--work-dir ${WORK_DIR} is not a directory"
        [[ -z "$(ls -A "${WORK_DIR}")" ]] ||
            fail "--work-dir ${WORK_DIR} is not empty; pass a new or empty directory"
    fi
    mkdir -p "${WORK_DIR}"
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

# Fails unless an image index lists exactly the required platforms.
check_index_platforms() {
    local index="$1"
    local expected="$2"
    local actual

    # Platforms copa leaves unchanged keep their buildx attestation manifest,
    # listed as unknown/unknown. Only that exact form is skipped: an annotated
    # descriptor with a runnable platform would be pushed without a scan.
    actual="$(jq -r '.manifests[]
        | if .annotations["vnd.docker.reference.type"] == "attestation-manifest" then
            if .platform.os == "unknown" and .platform.architecture == "unknown" then empty
            else error("attestation descriptor with a runnable platform") end
          else .platform | [.os, .architecture, .variant] | map(select(. != null)) | join("/") end' \
        "${index}" | sort)" ||
        fail "image index has an attestation descriptor with a runnable platform"
    if [[ "${actual}" != "$(sort <<< "${expected}")" ]]; then
        fail "patched layout platforms do not match the release:
expected:
${expected}
got:
${actual}"
    fi
}

# Fails unless a file is a Trivy JSON report. jq reads an empty file or {} as
# a report without findings, so a scan that left no usable report would
# otherwise look clean.
check_report() {
    jq -en 'input | .SchemaVersion == 2 and (.ArtifactName | type == "string")' "$1" \
        > /dev/null 2>&1 || fail "$2 did not produce a usable Trivy report"
}

# Prints the unique fixable HIGH or CRITICAL findings of one group from a
# trivy JSON result as Markdown table rows. Groups: os (OS packages), go (Go
# binaries and modules), and other (every other language).
finding_rows() {
    jq -r --arg group "$2" '[.Results[]? | . as $result | .Vulnerabilities[]?
        | select((.FixedVersion // "") != "" and (.Severity == "HIGH" or .Severity == "CRITICAL"))
        | select((if $result.Class == "os-pkgs" then "os"
            elif ($result.Type == "gobinary" or $result.Type == "gomod") then "go"
            else "other" end) == $group)
        | "| \(.PkgName) | \(.InstalledVersion) | \(.FixedVersion) | \(.VulnerabilityID) | \(.Severity) |"]
        | unique | .[]' "$1"
}

# Prints findings to the log and, for listed ones, to the job summary.
print_findings() {
    local title="$1"
    local rows="$2"
    local summary="$3"

    [[ -n "${rows}" ]] || return 0
    echo "${title}:"
    echo "${rows}"
    if [[ "${summary}" == "true" && -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
        {
            echo "### ${title}"
            echo
            echo "| Package | Installed | Fixed | ID | Severity |"
            echo "| ------- | --------- | ----- | -- | -------- |"
            echo "${rows}"
            echo
        } >> "${GITHUB_STEP_SUMMARY}"
    fi
}

# Scans every platform for fixable HIGH or CRITICAL vulnerabilities. OS
# findings always block the image, and Go findings block it when Go patching
# is on. Go findings without Go patching, and findings in other languages,
# which copa does not patch here, are listed without blocking. Secrets are not
# scanned. A trivy error blocks the image and is reported as a scan error, not
# as a finding.
scan_platforms() {
    local layout="$1"
    local platforms="$2"
    local platform
    local scan_dir
    local result
    local rows
    local os_rows
    local go_rows
    local other_rows
    local blocks="OS packages"
    local -a blocked=()
    local -a errored=()

    if [[ "${GO_PATCHING}" == "true" ]]; then
        blocks="OS packages and Go"
    fi
    while IFS= read -r platform; do
        scan_dir="${WORK_DIR}/scan/${platform//\//-}"
        result="${scan_dir}.json"
        single_platform_layout "${layout}" "${platform}" "${scan_dir}"
        echo "Scanning ${IMAGE} ${platform}; fixable HIGH or CRITICAL findings in ${blocks} block the image"
        if ! trivy image --quiet --input "${scan_dir}" --scanners vuln \
            --severity HIGH,CRITICAL --ignore-unfixed --exit-code 0 \
            --format json --output "${result}"; then
            echo "Error: trivy could not scan ${IMAGE} ${platform}" >&2
            errored+=("${platform}")
            continue
        fi
        check_report "${result}" "the scan of patched ${IMAGE} ${platform}"

        os_rows="$(finding_rows "${result}" os)" ||
            fail "could not read the trivy result for ${IMAGE} ${platform}"
        go_rows="$(finding_rows "${result}" go)" ||
            fail "could not read the trivy result for ${IMAGE} ${platform}"
        other_rows="$(finding_rows "${result}" other)" ||
            fail "could not read the trivy result for ${IMAGE} ${platform}"
        rows="${os_rows}"
        if [[ "${GO_PATCHING}" == "true" ]]; then
            rows+="${rows:+${go_rows:+$'\n'}}${go_rows}"
        else
            print_findings "${IMAGE} ${platform}: Go findings not patched (Go patching is off)" \
                "${go_rows}" true
        fi
        print_findings "${IMAGE} ${platform}: other library findings not patched (copa does not patch them here)" \
            "${other_rows}" true
        if [[ -n "${rows}" ]]; then
            print_findings "${IMAGE} ${platform}: fixable findings that block the image" "${rows}" false
            blocked+=("${platform}")
        fi
    done <<< "${platforms}"
    if [[ ${#errored[@]} -gt 0 || ${#blocked[@]} -gt 0 ]]; then
        [[ ${#errored[@]} -eq 0 ]] ||
            echo "Error: trivy could not scan ${IMAGE} on ${errored[*]}" >&2
        [[ ${#blocked[@]} -eq 0 ]] ||
            echo "Error: ${IMAGE} still has fixable HIGH or CRITICAL findings on ${blocked[*]}" >&2
        fail "${IMAGE} did not pass the scan; nothing was pushed"
    fi
}

# Lists the fixable findings this run does not patch, from the source reports
# of a skipped image, so the operator can see whether a rerun with Go
# patching would help.
report_out_of_scope() {
    local reports="$1"
    local platforms="$2"
    local platform
    local report
    local rows

    while IFS= read -r platform; do
        report="${reports}/$(platform_file "${platform}")"
        if [[ "${GO_PATCHING}" != "true" ]]; then
            rows="$(finding_rows "${report}" go)" ||
                fail "could not read the trivy report for ${IMAGE} ${platform}"
            print_findings "${IMAGE} ${platform}: Go findings not patched (Go patching is off)" "${rows}" true
        fi
        rows="$(finding_rows "${report}" other)" ||
            fail "could not read the trivy report for ${IMAGE} ${platform}"
        print_findings "${IMAGE} ${platform}: other library findings not patched (copa does not patch them here)" \
            "${rows}" true
    done <<< "${platforms}"
}

# Succeeds if any platform's source report has a fixable HIGH or CRITICAL
# finding that this run patches: OS packages, plus Go with Go patching.
has_findings_in_scope() {
    local reports="$1"
    local platforms="$2"
    local platform
    local report
    local rows
    local -a groups=(os)

    if [[ "${GO_PATCHING}" == "true" ]]; then
        groups+=(go)
    fi
    while IFS= read -r platform; do
        report="${reports}/$(platform_file "${platform}")"
        for group in "${groups[@]}"; do
            rows="$(finding_rows "${report}" "${group}")" ||
                fail "could not read the trivy report for ${IMAGE} ${platform}"
            [[ -z "${rows}" ]] || return 0
        done
    done <<< "${platforms}"
    return 1
}

# Writes the reports copa patches from: only OS results, plus Go results when
# Go patching is on. copa starts a language manager for every package type in
# a report (Python, Node.js, Go, .NET), and --pkg-types can't narrow library
# patching to Go, so other languages must never reach it. The full reports
# stay for the skip decision and the summary.
write_copa_reports() {
    local reports="$1"
    local copa_reports="$2"
    local platforms="$3"
    local platform
    local file

    mkdir -p "${copa_reports}"
    while IFS= read -r platform; do
        file="$(platform_file "${platform}")"
        # Trivy leaves Results out when it has nothing to report.
        jq --arg go "${GO_PATCHING}" '.Results = [.Results[]? | select(.Class == "os-pkgs"
            or ($go == "true" and .Class == "lang-pkgs"
                and (.Type == "gobinary" or .Type == "gomod")))]' \
            "${reports}/${file}" > "${copa_reports}/${file}" ||
            fail "could not prepare the copa report for ${IMAGE} ${platform}"
    done <<< "${platforms}"
}

# copa writes the platform manifests straight into index.json, so store that
# index as a blob and tag it. The blob is what gets pushed and attested. The
# digest goes to a file, not stdout, so the caller doesn't run this in a
# command substitution, where set -e would not stop on a failed step.
tag_layout_index() {
    local layout="$1"
    local tag="$2"
    local digest_file="$3"
    local index_file="${WORK_DIR}/index-blob.json"
    local digest
    local size

    jq -c 'del(.annotations)' "${layout}/index.json" > "${index_file}"
    digest="sha256:$(sha256_file "${index_file}")"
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
    printf '%s\n' "${digest}" > "${digest_file}"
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

    prepare_work_dir
    platforms="$(image_platforms "${IMAGE}")"
    repository="$(image_repository)"
    mkdir -p "${reports}"

    [[ "${SOURCE_DIGEST}" =~ ^sha256:[0-9a-f]{64}$ ]] ||
        fail "--source-digest must be the digest the release recorded for ${IMAGE}"
    source_digest="$(oras resolve "${repository}:${VERSION}")" ||
        fail "release image ${repository}:${VERSION} was not found"
    [[ "${source_digest}" == "${SOURCE_DIGEST}" ]] ||
        fail "${repository}:${VERSION} now resolves to ${source_digest}, but release v${VERSION} recorded ${SOURCE_DIGEST}; it may have been retagged"
    # Every later read uses the lock's immutableReference, so moving the tag
    # after this check can't change what is scanned or patched.
    source_ref="${repository}@${SOURCE_DIGEST}"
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
            --scanners vuln --format json --output "${reports}/$(platform_file "${platform}")" \
            "${source_ref}"
        check_report "${reports}/$(platform_file "${platform}")" "the scan of ${IMAGE} ${platform}"
    done <<< "${platforms}"

    if ! has_findings_in_scope "${reports}" "${platforms}"; then
        mkdir -p "${layout}"
        echo "nothing to fix" > "${layout}/skipped"
        echo "${IMAGE} has no fixable HIGH or CRITICAL findings in this run's scope; skipped."
        if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
            echo "### ${IMAGE}: skipped, nothing to fix" >> "${GITHUB_STEP_SUMMARY}"
        fi
        report_out_of_scope "${reports}" "${platforms}"
        return
    fi

    write_copa_reports "${reports}" "${WORK_DIR}/copa-reports" "${platforms}"
    copa_args=(
        --image "${source_ref}"
        --report "${WORK_DIR}/copa-reports"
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
        # The source is the commit the release recorded, not the movable tag.
        copa_args+=(
            --pkg-types "os,library"
            --library-patch-level minor
            --toolchain-patch-level patch
            --go-vcs-url "https://github.com/$(jq -er '.repository' "${TARGETS_FILE}")@${SOURCE_COMMIT}"
        )
        COPA_EXPERIMENTAL=1 copa patch "${copa_args[@]}"
    else
        copa patch "${copa_args[@]}"
    fi

    [[ -f "${layout}/index.json" ]] || fail "copa did not write an OCI layout"
    check_index_platforms "${layout}/index.json" "${platforms}"
    scan_platforms "${layout}" "${platforms}"

    tag_layout_index "${layout}" "${patched_tag}" "${WORK_DIR}/digest"
    digest="$(cat "${WORK_DIR}/digest")"
    echo "Patched ${IMAGE} index digest: ${digest}; layout is in ${layout}"
}

# Prints the digest of the layout's tagged index after checking the layout
# holds exactly one index, tagged for this version, whose blob matches its
# digest and lists exactly the required platforms.
verify_layout() {
    local patched_tag="$1"
    local platforms="$2"
    local digest
    local blob

    [[ -f "${LAYOUT}/index.json" ]] || fail "no OCI layout in ${LAYOUT}"
    digest="$(jq -er --arg tag "${patched_tag}" '
        .manifests
        | if length == 1 and .[0].mediaType == "application/vnd.oci.image.index.v1+json"
            and .[0].annotations["org.opencontainers.image.ref.name"] == $tag
          then .[0].digest else error("layout must hold one index tagged \($tag)") end
    ' "${LAYOUT}/index.json")" || fail "unexpected OCI layout index in ${LAYOUT}"
    [[ "${digest}" =~ ^sha256:[0-9a-f]{64}$ ]] || fail "invalid index digest: ${digest}"
    blob="${LAYOUT}/blobs/sha256/${digest#sha256:}"
    [[ -f "${blob}" && ! -L "${blob}" ]] || fail "index blob ${digest} is missing"
    [[ "sha256:$(sha256_file "${blob}")" == "${digest}" ]] ||
        fail "index blob does not match its digest ${digest}"
    check_index_platforms "${blob}" "${platforms}"
    printf '%s\n' "${digest}"
}

# Prints the ID of the layout artifact to publish, from the latest attempt of
# every job in this run and every artifact of the run, read from the GitHub
# API. The image's patch job must have succeeded in its latest attempt, and
# exactly one layout artifact must have been created between the start of that
# job's upload step and the end of the job. The jobs API can report a finished
# job before its last steps, so the step's own end time and status aren't
# used; a successful job means every step succeeded, and only post steps,
# which upload nothing, follow the upload. So a layout from an earlier attempt
# is never published after a later attempt failed its scan. A job a partial
# rerun didn't redo is copied into the new attempt with its original step
# times, so its own upload still matches.
#
# Right after the patch job ends, the API can report it as successful while
# its upload step has no start time yet, so the lists are read again a few
# times before giving up.
layout_artifact() {
    local repository
    local jobs
    local artifacts
    local job
    local started
    local artifact
    local try

    [[ "${RUN_ID}" =~ ^[1-9][0-9]*$ ]] || fail "--run-id must be this run's ID"
    [[ "${LAYOUT_TRIES}" =~ ^[1-9][0-9]*$ && "${LAYOUT_RETRY_SECONDS}" =~ ^[0-9]+$ ]] ||
        fail "LAYOUT_TRIES must be a positive number and LAYOUT_RETRY_SECONDS a number"
    repository="$(jq -er '.repository' "${TARGETS_FILE}")" ||
        fail "targets file has no repository"
    jobs="$(mktemp)"
    artifacts="$(mktemp)"
    for ((try = 1; try <= LAYOUT_TRIES; try++)); do
        gh api --paginate "repos/${repository}/actions/runs/${RUN_ID}/jobs?filter=latest&per_page=100" \
            --jq '.jobs[]' > "${jobs}" || fail "could not list the jobs of run ${RUN_ID}"
        gh api --paginate "repos/${repository}/actions/runs/${RUN_ID}/artifacts?per_page=100" \
            --jq '.artifacts[]' > "${artifacts}" || fail "could not list the artifacts of run ${RUN_ID}"
        job="$(jq -sc --arg name "Patch ${IMAGE}" '[.[] | select(.name == $name)]
            | if length == 1 then .[0] else error("expected one job, found \(length)") end' \
            "${jobs}")" || fail "this run has no single latest patch job for ${IMAGE}"
        jq -e '.status == "completed" and .conclusion == "success"' <<< "${job}" > /dev/null ||
            fail "the latest patch job for ${IMAGE} did not succeed ($(jq -r '.conclusion // .status' <<< "${job}")); nothing to publish"
        started="$(jq '[.steps[]? | select(.name == "Upload patched layout" and .started_at != null)] | length' \
            <<< "${job}")"
        [[ "${started}" == "0" ]] || break
        if [[ "${try}" -lt "${LAYOUT_TRIES}" ]]; then
            echo "The jobs API doesn't show when the upload step of Patch ${IMAGE} started yet; checking again in ${LAYOUT_RETRY_SECONDS}s (try ${try} of ${LAYOUT_TRIES})." >&2
            sleep "${LAYOUT_RETRY_SECONDS}"
        fi
    done
    [[ "${started}" != "0" ]] ||
        fail "after ${LAYOUT_TRIES} tries, the jobs API still doesn't show when the upload step of Patch ${IMAGE} started; rerun this failed job"
    artifact="$(jq -sr --argjson job "${job}" --arg prefix "patched-image-layout-${IMAGE}-" '
        ([$job.steps[]? | select(.name == "Upload patched layout" and .started_at != null)]
            | if length == 1 then .[0] else error("expected one started upload step") end) as $step
        | ($job.completed_at // error("the job has no end time")) as $end
        | [.[] | select((.name | startswith($prefix))
            and ((.name | ltrimstr($prefix)) | test("^[1-9][0-9]*$"))
            and (.expired | not)
            and (.created_at | fromdateiso8601) >= ($step.started_at | fromdateiso8601)
            and (.created_at | fromdateiso8601) <= ($end | fromdateiso8601))]
        | if length == 1 then .[0].id else error("expected one layout, found \(length)") end' \
        "${artifacts}")" ||
        fail "could not find the one layout the latest patch job for ${IMAGE} uploaded"
    rm -f "${jobs}" "${artifacts}"
    [[ "${artifact}" =~ ^[1-9][0-9]*$ ]] || fail "invalid layout artifact ID: ${artifact}"
    printf '%s\n' "${artifact}"
}

# Prints the Helm chart values key that sets an image's tag, or nothing for an
# image the chart does not deploy under a known key.
chart_key() {
    case "$1" in
        applications-rp) echo rp ;;
        dynamic-rp) echo dynamicrp ;;
        bicep) echo bicep ;;
        controller) echo controller ;;
        ucpd) echo ucp ;;
        pre-upgrade) echo preupgrade ;;
    esac
}

# Prints how to roll a patched Argo CD plugin image into Argo CD, which the
# Radius chart doesn't install.
argocd_summary() {
    local image="$1"

    echo
    echo "#### Argo CD plugin"
    echo
    echo "The Radius chart doesn't install the Argo CD plugin sidecar. Update the radius-bicep container in Argo CD's repo server to the patched image:"
    echo
    echo '```text'
    echo "${image}"
    echo '```'
    echo
    echo "- Helm installs: set the radius-bicep entry's image under repoServer.extraContainers in your own Argo CD values file, then run helm upgrade with that file. Don't use --set repoServer.extraContainers[0].image=..., because Helm replaces the whole list item and drops the rest of the sidecar's settings."
    echo "- Manifest or Kustomize installs: run kubectl -n argocd set image deployment/argocd-repo-server radius-bicep=${image}, or set the image in your Kustomize patch."
    echo
    echo "The Argo CD install files attached to the release stay pinned to the original release image."
}

# Prints the round tag to publish a digest under, followed by "existing" or
# "new". A round of this version that already holds the digest is reused, so
# rerunning a publish job after a partial failure doesn't add another round.
# Otherwise it is the next free <version>-patched.<N>. Listing and resolving
# errors fail the run, so an unreadable registry can't lead to reusing a tag.
# Prints this version's round numbers in a repository, one per line in
# ascending order. Fails if the tags can't be listed.
round_numbers() {
    local repository="$1"
    local pattern="^${VERSION//./\\.}${TAG_SUFFIX}\\.([1-9][0-9]*)$"
    local tags
    local tag

    tags="$(oras repo tags "${repository}")" || return 1
    while IFS= read -r tag; do
        if [[ "${tag}" =~ ${pattern} ]]; then
            echo "${BASH_REMATCH[1]}"
        fi
    done <<< "${tags}" | sort -n
}

# Prints signed, unsigned, or unknown for one tag: whether it carries this
# workflow's build provenance from main. gh reports a missing attestation as
# HTTP 404 and one that fails the policy as "verifying with issuer". Any
# other error, such as HTTP 429 or 503 or a timeout, is retried and then
# reported as unknown, so an outage never makes a signed round look unsigned.
round_signature() {
    local reference="$1"
    local github_repository="$2"
    local attempt
    local output

    for attempt in 1 2 3; do
        if output="$(gh attestation verify "oci://${reference}" --repo "${github_repository}" \
            --signer-workflow "${github_repository}/${SIGNER_WORKFLOW_PATH}" \
            --source-ref refs/heads/main 2>&1)"; then
            echo signed
            return
        fi
        if grep -qE 'HTTP 404|verifying with issuer' <<< "${output}"; then
            echo unsigned
            return
        fi
        echo "Checking the signature of ${reference} failed (attempt ${attempt} of 3): ${output}" >&2
        if [[ ${attempt} -lt 3 ]]; then
            sleep "$((attempt * VERIFY_RETRY_SECONDS))"
        fi
    done
    echo unknown
}

# Prints the newest round tag of an image that carries this workflow's build
# provenance from main, or nothing if no round does. A round that was pushed
# but never signed, for example because the attest job failed, is skipped and
# its tag is added to the file named by the second argument. Fails if the
# tags can't be listed or a round's signature can't be checked, rather than
# fall back to an older round.
newest_signed_round() {
    local name="$1"
    local unsigned_file="$2"
    local repository
    local github_repository
    local rounds
    local round
    local tag

    repository="$(image_repository "${name}")"
    github_repository="$(jq -er '.repository' "${TARGETS_FILE}")" ||
        fail "targets file has no repository"
    rounds="$(round_numbers "${repository}")" || return 1
    while IFS= read -r round; do
        [[ -n "${round}" ]] || continue
        tag="${VERSION}${TAG_SUFFIX}.${round}"
        case "$(round_signature "${repository}:${tag}" "${github_repository}")" in
            signed)
                printf '%s\n' "${tag}"
                return 0
                ;;
            unsigned) echo "${tag}" >> "${unsigned_file}" ;;
            *) return 1 ;;
        esac
    done < <(sort -rn <<< "${rounds}")
}

choose_round_tag() {
    local repository="$1"
    local digest="$2"
    local rounds
    local round=0
    local tag
    local current

    rounds="$(round_numbers "${repository}")" || fail "could not list the tags of ${repository}"
    for round in ${rounds}; do
        tag="${VERSION}${TAG_SUFFIX}.${round}"
        current="$(oras resolve "${repository}:${tag}")" ||
            fail "could not resolve ${repository}:${tag}"
        if [[ "${current}" == "${digest}" ]]; then
            printf '%s existing\n' "${tag}"
            return
        fi
    done
    printf '%s%s.%d new\n' "${VERSION}" "${TAG_SUFFIX}" "$((round + 1))"
}

push_image() {
    local repository
    local layout_tag="${VERSION}${TAG_SUFFIX}"
    local platforms
    local round
    local round_tag
    local digest
    local pushed

    [[ -n "${LAYOUT}" ]] || fail "--layout is required"
    [[ -n "${SUBJECTS_OUTPUT}" ]] || fail "--subjects-output is required"
    if [[ -f "${LAYOUT}/skipped" ]]; then
        echo "${IMAGE} had nothing to fix in this run; nothing to publish."
        return
    fi
    repository="$(image_repository)"
    platforms="$(image_platforms "${IMAGE}")"
    digest="$(verify_layout "${layout_tag}" "${platforms}")"
    round="$(choose_round_tag "${repository}" "${digest}")"
    round_tag="${round% *}"

    if [[ "${round##* }" == "existing" ]]; then
        echo "${repository}:${round_tag} already holds ${digest}; not pushing it again"
    else
        oras cp --from-oci-layout "${LAYOUT}:${layout_tag}" "${repository}:${round_tag}"
        pushed="$(oras resolve "${repository}:${round_tag}")"
        [[ "${pushed}" == "${digest}" ]] ||
            fail "pushed ${repository}:${round_tag} resolves to ${pushed}, expected ${digest}"
        echo "Pushed ${repository}:${round_tag}@${digest}"
    fi

    mkdir -p "$(dirname "${SUBJECTS_OUTPUT}")"
    printf '%s  %s:%s\n' "${digest#sha256:}" "${repository}" "${round_tag}" > "${SUBJECTS_OUTPUT}"
}

resolve_digest() {
    docker buildx imagetools inspect "$1" --format '{{json .Manifest}}' |
        jq -er '.digest'
}

# A jq filter over the Radius Helm release's stored values that prints the
# patch pins to clear as one --set value, "key1=,key2=". A key set empty falls
# back to the new chart's default, so this keeps every other stored value,
# including deliberate tag pins. It covers only the keys the install command
# sets: the <key>.tag of each chart_key when it ends in -patched.<N>, and
# controlPlaneReadiness.tag when it ends in -patched.<N> or holds the release
# a patched ucp.tag came from, as the install command sets it. Other charts'
# tags, such as database.tag, and a custom readiness tag stay. With nothing to
# clear it prints an empty line, and the command upgrades without --set,
# since rad's preflight warns about an empty --set value. With no stored
# values it prints nothing and fails (jq -e), so the upgrade doesn't run.
# shellcheck disable=SC2016 # jq variables, not shell ones.
readonly CLEAR_FILTER='"-patched\\.[1-9][0-9]*$" as $p | . as $v | ($v.ucp.tag? // "" | if type == "string" and test($p) then sub($p; "") else null end) as $ucp | [("rp", "dynamicrp", "bicep", "controller", "ucp", "preupgrade") as $k | $v[$k].tag? | select(type == "string" and test($p)) | $k] + [$v.controlPlaneReadiness.tag? | select(type == "string" and (test($p) or . == $ucp)) | "controlPlaneReadiness"] | map(. + ".tag=") | join(",")'

# Prints the commands that clear patch pins when upgrading to a later
# release. They run in the operator's shell, bash or zsh, so nothing in them
# expands here, and the flags are one quoted argument that doesn't rely on
# word splitting. The operator sets target to the release to upgrade to: a
# stable rad otherwise targets its own version, which is the patched release.
# pipefail stops the upgrade if helm fails, even after partial output.
# shellcheck disable=SC2016
clear_tags_command() {
    printf '%s\n' \
        'target=X.Y.Z' \
        "flags=\"\$(set -o pipefail; helm get values radius -n radius-system -o json | jq -er '${CLEAR_FILTER}')\" &&" \
        '  if [ -n "${flags}" ]; then rad upgrade kubernetes --version "${target}" --set "${flags}"; else rad upgrade kubernetes --version "${target}"; fi'
}

# Prints the commands that show the image digest of every container, init
# containers included, and the images of the chart's hook Jobs, which are
# deleted after they succeed.
check_images_command() {
    printf '%s\n' \
        "kubectl get pods -n radius-system -o jsonpath='{range .items[*]}{.metadata.name}{range .status.initContainerStatuses[*]}{\" \"}{.imageID}{end}{range .status.containerStatuses[*]}{\" \"}{.imageID}{end}{\"\\n\"}{end}'" \
        "helm get hooks radius -n radius-system | grep 'image:'"
}

# Writes the published images, their tags, and the commands that install them
# and later clear them to the summary file. The workflow adds that file to the
# job summary only after signing succeeds, so a failed signing never shows an
# install command for tags that may be unsigned. rad install picks a chart from the
# CLI's channel, which can be a later patch release, so the install command
# uses this release's exact chart, which --chart only takes as a local file.
summarize_published() {
    local -a published=("$@")
    local entry
    local name
    local tag
    local digest
    local key
    local chart
    local command="rad install kubernetes --reinstall"
    local readiness_tag=""
    local ucpd_published=false
    local rounds
    local readiness_note=""
    local unsigned_file
    local argocd_image=""
    local -a unmapped=()

    : > "${SUMMARY_OUTPUT}"
    [[ ${#published[@]} -gt 0 ]] || return 0
    chart="$(jq -er '.helm.ociReference' "${TARGETS_FILE}")" ||
        fail "targets file has no helm.ociReference"
    command+=" --chart radius-${VERSION}.tgz"
    unsigned_file="$(mktemp)"
    {
        echo "### Published patched images"
        echo
        if [[ "${GO_PATCHING}" == "true" ]]; then
            echo "Patched package types: OS packages and Go modules (experimental Go patching)."
        else
            echo "Patched package types: OS packages. Each run patches the release image, not an earlier round, so if an earlier round of an image used Go patching, keep go-patching on, or this round's tag won't have those Go fixes."
        fi
        echo
        echo "| Image | Tag | Digest |"
        echo "| ----- | --- | ------ |"
        for entry in "${published[@]}"; do
            read -r name tag digest <<< "${entry}"
            echo "| ${name} | ${tag} | ${digest} |"
            case "${name}" in
                pre-upgrade) readiness_tag="${tag}" ;;
                ucpd) ucpd_published=true ;;
            esac
            key="$(chart_key "${name}")"
            if [[ "${name}" == "argocd-plugin" ]]; then
                argocd_image="$(jq -er '.imageRegistry' "${TARGETS_FILE}")/${name}:${tag}@${digest}" ||
                    fail "targets file has no imageRegistry"
            elif [[ -n "${key}" ]]; then
                command+=" --set ${key}.tag=${tag}"
            else
                unmapped+=("${name}")
            fi
        done
        # The chart's readiness hook runs the pre-upgrade image with
        # controlPlaneReadiness.tag, or with ucp.tag when that is unset. When
        # only ucpd is published, keep the newest signed patched pre-upgrade
        # so an earlier patch isn't undone, and fall back to the release tag.
        if [[ -z "${readiness_tag}" && "${ucpd_published}" == "true" ]]; then
            if rounds="$(newest_signed_round pre-upgrade "${unsigned_file}")"; then
                readiness_tag="${rounds:-${VERSION}}"
                if [[ -s "${unsigned_file}" ]]; then
                    readiness_note="Skipped pre-upgrade tags without this workflow's signature: $(paste -sd ' ' "${unsigned_file}")."
                fi
            else
                readiness_tag="${VERSION}"
                readiness_note="Could not list the pre-upgrade tags or check their signatures, so the readiness hook uses ${VERSION}. If a patched pre-upgrade is installed, set controlPlaneReadiness.tag to its tag instead."
            fi
        fi
        if [[ -n "${readiness_tag}" ]]; then
            command+=" --set controlPlaneReadiness.tag=${readiness_tag}"
        fi
        echo
        echo "Install them with this release's exact chart:"
        echo
        echo '```bash'
        echo "helm pull ${chart} --version ${VERSION}"
        echo "${command}"
        echo '```'
        echo
        if [[ -n "${readiness_tag}" ]]; then
            echo "The command sets controlPlaneReadiness.tag because the chart's readiness hook otherwise runs the pre-upgrade image with the ucp tag. If you set controlPlaneReadiness.image or a custom preupgrade.image, remove that --set, so the hook keeps its own tag."
            echo
        fi
        echo "If the cluster has preupgrade.enabled=true, add --set preupgrade.checks.version=false to the install command. The pre-upgrade hook otherwise rejects reinstalling the same version, and the patched images never roll out. When you later clear the patch pins, add --set preupgrade.checks.version=true to the rad upgrade command to turn the check back on."
        echo
        echo "If you mirror Radius images, copy these tags into your registry first. Set each <key>.image to the mirror repository without a tag, for example controller.image=myregistry.example.com/radius/controller, so the <key>.tag the command sets picks the patched image. A tag inside <key>.image overrides <key>.tag, isn't cleared on a later upgrade, and with global.appendRootCA.cert gives the applications-rp init containers an invalid image, so if a stored <key>.image includes a tag, replace it with the tagless repository. If you pin global.imageTag, set it to the new release when you upgrade later."
        echo
        echo "Check that the pods run the digests in the table above, and which images the chart's hooks use:"
        echo
        echo '```bash'
        check_images_command
        echo '```'
        echo
        echo "Compare digests, not tag names: when two tags share a digest, the container runtime can report either name."
        echo
        echo "When you upgrade to a later release, set target to that release and run these commands to clear the patch pins, so those images return to the new chart's defaults. They clear only the Radius image tags that end in -patched.<N> and the readiness tag the install command set; other stored settings, including other tag pins, stay:"
        echo
        echo '```bash'
        clear_tags_command
        echo '```'
        if [[ -n "${readiness_note}" ]]; then
            echo
            echo "${readiness_note}"
        fi
        if [[ -n "${argocd_image}" ]]; then
            argocd_summary "${argocd_image}"
        fi
        if [[ ${#unmapped[@]} -gt 0 ]]; then
            echo
            echo "No chart key is known for ${unmapped[*]}; set its tag by hand."
        fi
    } > "${SUMMARY_OUTPUT}"
    rm -f "${unsigned_file}"
}

# Writes the attestation subjects for this run. Each subject file must be
# <image>.txt for an image selected in this run and hold exactly one line,
# "<digest>  <repository>:<version>-patched.<N>", for that image's
# repository, whose digest is what that tag resolves to now. Selected images
# without a subject file were not pushed and are skipped.
write_subjects() {
    local round_pattern="^${VERSION//./\\.}${TAG_SUFFIX}\\.[1-9][0-9]*$"
    local selected
    local file
    local name
    local repository
    local line
    local digest
    local tag
    local current
    local -a lines=()
    local -a published=()

    [[ -d "${SUBJECTS_DIR}" ]] || fail "--subjects-dir is required"
    [[ -n "${OUTPUT}" ]] || fail "--output is required"
    [[ -n "${SUMMARY_OUTPUT}" ]] || fail "--summary-output is required"
    selected="$(list_images | jq -r '.[]')"
    shopt -s nullglob dotglob
    for file in "${SUBJECTS_DIR}"/*; do
        name="$(basename "${file}")"
        [[ -f "${file}" && ! -L "${file}" && "${name}" == *.txt ]] ||
            fail "unexpected subject file: ${name}"
        name="${name%.txt}"
        grep -qxF -- "${name}" <<< "${selected}" ||
            fail "subject ${name} is not an image selected for this run"
        repository="$(image_repository "${name}")"
        [[ "$(wc -l < "${file}" | tr -d '[:space:]')" == "1" ]] ||
            fail "subject file for ${name} must hold exactly one line"
        line="$(cat "${file}")"
        [[ "${line}" =~ ^([0-9a-f]{64})\ \ (.+):([^:/]+)$ && "${BASH_REMATCH[2]}" == "${repository}" ]] ||
            fail "invalid subject for ${name}: ${line}"
        digest="sha256:${BASH_REMATCH[1]}"
        tag="${BASH_REMATCH[3]}"
        [[ "${tag}" =~ ${round_pattern} ]] ||
            fail "subject tag for ${name} is not a ${VERSION}${TAG_SUFFIX}.<N> tag: ${tag}"
        current="$(resolve_digest "${repository}:${tag}")" ||
            fail "could not resolve ${repository}:${tag}"
        [[ "${current}" == "${digest}" ]] ||
            fail "${repository}:${tag} resolves to ${current}, not the pushed ${digest}"
        lines+=("${digest#sha256:}  ${repository}")
        published+=("${name} ${tag} ${digest}")
    done
    : > "${OUTPUT}"
    if [[ ${#lines[@]} -gt 0 ]]; then
        printf '%s\n' "${lines[@]}" > "${OUTPUT}"
    fi
    echo "Prepared ${#lines[@]} attestation subjects"
    # bash 3.2 treats an empty array as unset under set -u.
    summarize_published ${published[@]+"${published[@]}"}
}

main() {
    local selected
    local digests

    parse_args "$@"
    command -v jq > /dev/null || fail "required command not found: jq"
    case "${MODE}" in
        images)
            validate_version
            check_published_release
            selected="$(list_images)"
            digests="$(recorded_digests "${selected}")"
            if [[ -n "${DIGESTS_OUTPUT}" ]]; then
                printf '%s\n' "${digests}" > "${DIGESTS_OUTPUT}"
            fi
            printf '%s\n' "${selected}"
            ;;
        patch)
            validate_image_args
            patch_image
            ;;
        layout-artifact)
            [[ -n "${IMAGE}" ]] || fail "--image is required"
            image_platforms "${IMAGE}" > /dev/null
            layout_artifact
            ;;
        push)
            validate_image_args
            push_image
            ;;
        subjects)
            validate_version
            [[ "${GO_PATCHING}" == "true" || "${GO_PATCHING}" == "false" ]] ||
                fail "--go-patching must be true or false"
            write_subjects
            ;;
        *)
            usage
            fail "mode must be images, patch, layout-artifact, push, or subjects"
            ;;
    esac
}

main "$@"
