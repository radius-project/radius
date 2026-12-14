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

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly SCRIPT_DIR
readonly SCRIPT="${SCRIPT_DIR}/release-oci-artifacts.sh"
TEST_ROOT=""
PASS=0
FAIL=0
readonly SOURCE_SHA="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

cleanup() {
    if [[ -n "${TEST_ROOT}" && -d "${TEST_ROOT}" ]]; then
        rm -rf "${TEST_ROOT}"
    fi
}
trap cleanup EXIT

fail_test() {
    echo "  ASSERT FAILED: $1"
    ((++FAIL))
}

setup_fixture() {
    if [[ -n "${TEST_ROOT}" && -d "${TEST_ROOT}" ]]; then
        rm -rf "${TEST_ROOT}"
    fi
    TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/release-oci-test-XXXXXX")"
    mkdir -p "${TEST_ROOT}/bin" "${TEST_ROOT}/dist/linux" \
        "${TEST_ROOT}/dist/windows"
    printf 'linux binary\n' > "${TEST_ROOT}/dist/linux/rad"
    printf 'windows binary\n' > "${TEST_ROOT}/dist/windows/rad.exe"
    cat > "${TEST_ROOT}/targets.json" << 'EOF'
{
  "cliAssets": [
    {"name":"rad_linux_amd64","os":"linux","arch":"amd64"},
    {"name":"rad_windows_amd64.exe","os":"windows","arch":"amd64"}
  ],
  "images": [
    {"name":"applications-rp","category":"production","radiusBuild":true},
    {"name":"ucpd","category":"production","radiusBuild":true}
  ]
}
EOF
    cat > "${TEST_ROOT}/artifacts.json" << EOF
[
  {
    "name":"rad_linux_amd64",
    "type":"Binary",
    "path":"${TEST_ROOT}/dist/linux/rad",
    "extra":{"ID":"rad"}
  },
  {
    "name":"rad_windows_amd64.exe",
    "type":"Binary",
    "path":"${TEST_ROOT}/dist/windows/rad.exe",
    "extra":{"ID":"rad"}
  }
]
EOF
    : > "${TEST_ROOT}/registry-state"
    : > "${TEST_ROOT}/calls"
    write_fake_oras
    write_fake_docker
}

digest_for() {
    printf '%s' "$1" | sha256sum | cut -d ' ' -f 1
}

write_fake_oras() {
    cat > "${TEST_ROOT}/bin/oras" << 'EOF'
#!/bin/bash
set -euo pipefail

state="${FAKE_REGISTRY_STATE}"
calls="${FAKE_REGISTRY_CALLS}"
command="$1"
shift
echo "oras ${command} $*" >>"${calls}"

case "${command}" in
    push)
        reference="$1"
        if [[ "${FAKE_FAIL_PUSH_ONCE:-}" == "true" &&
            ! -e "${state}.push-failed" ]]; then
            touch "${state}.push-failed"
            echo "503 Service Unavailable" >&2
            exit 1
        fi
        digest="sha256:$(printf '%s' "${reference}" | sha256sum | cut -d ' ' -f 1)"
        mkdir -p "${state}.blobs"
        blob="${state}.blobs/${digest#sha256:}"
        cp "$2" "${blob}"
        printf '%s\t%s\t%s\t%s\n' \
            "${reference}" "${digest}" "${blob}" "$(basename "$2")" \
            >>"${state}"
        ;;
    resolve)
        reference="$1"
        digest="$(awk -F '\t' -v ref="${reference}" '$1 == ref { value=$2 } END { print value }' "${state}")"
        if [[ "${FAKE_CORRUPT_ALIAS:-}" != "" && "${reference}" == *":${FAKE_CORRUPT_ALIAS}" ]]; then
            digest="sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
        fi
        if [[ "${reference}" == "${FAKE_CORRUPT_REFERENCE:-}" ]]; then
            digest="sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
        fi
        if [[ -z "${digest}" ]]; then
            echo "manifest not found" >&2
            exit 1
        fi
        printf '%s\n' "${digest}"
        ;;
    pull)
        reference="$1"
        shift
        if [[ "${FAKE_FAIL_PULL_ONCE:-}" == "true" &&
            ! -e "${state}.pull-failed" ]]; then
            touch "${state}.pull-failed"
            echo "503 Service Unavailable" >&2
            exit 1
        fi
        output_dir=""
        while [[ $# -gt 0 ]]; do
            if [[ "$1" == "--output" ]]; then
                output_dir="$2"
                break
            fi
            shift
        done
        record="$(awk -F '\t' -v ref="${reference}" '$1 == ref { value=$0 } END { print value }' "${state}")"
        if [[ -z "${record}" ]]; then
            echo "manifest not found" >&2
            exit 1
        fi
        blob="$(cut -f 3 <<<"${record}")"
        name="$(cut -f 4 <<<"${record}")"
        mkdir -p "${output_dir}"
        cp "${blob}" "${output_dir}/${name}"
        ;;
    tag)
        source="$1"
        shift
        if [[ "${FAKE_FAIL_TAG_ONCE:-}" == "true" &&
            ! -e "${state}.tag-failed" ]]; then
            touch "${state}.tag-failed"
            echo "429 Too Many Requests" >&2
            exit 1
        fi
        repository="${source%@*}"
        digest="${source##*@}"
        record="$(awk -F '\t' -v digest="${digest}" '$2 == digest && $3 != "" { value=$0 } END { print value }' "${state}")"
        blob="$(cut -f 3 <<<"${record}")"
        name="$(cut -f 4 <<<"${record}")"
        for alias in "$@"; do
            printf '%s\t%s\t%s\t%s\n' \
                "${repository}:${alias}" "${digest}" "${blob}" "${name}" \
                >>"${state}"
        done
        ;;
    *) exit 2 ;;
esac
EOF
    chmod +x "${TEST_ROOT}/bin/oras"
}

write_fake_docker() {
    cat > "${TEST_ROOT}/bin/docker" << 'EOF'
#!/bin/bash
set -euo pipefail

state="${FAKE_REGISTRY_STATE}"
calls="${FAKE_REGISTRY_CALLS}"
echo "docker $*" >>"${calls}"

if [[ "$1 $2 $3" == "buildx imagetools create" ]]; then
    shift 3
    if [[ "${FAKE_FAIL_IMAGE_ALIAS_ONCE:-}" == "true" &&
        ! -e "${state}.image-alias-failed" ]]; then
        touch "${state}.image-alias-failed"
        echo "503 Service Unavailable" >&2
        exit 1
    fi
    tags=()
    while [[ "$1" == "--tag" ]]; do
        tags+=("$2")
        shift 2
    done
    source="$1"
    digest="${source##*@}"
    for tag in "${tags[@]}"; do
        printf '%s\t%s\n' "${tag}" "${digest}" >>"${state}"
    done
    exit 0
fi

if [[ "$1 $2 $3" == "buildx imagetools inspect" ]]; then
    reference="${@: -1}"
    if [[ "${FAKE_IMAGE_LOOKUP_ERROR:-}" == "silent" ]]; then
        exit 1
    fi
    if [[ "${FAKE_IMAGE_LOOKUP_ERROR:-}" == "credentials" ]]; then
        echo "error getting credentials" >&2
        exit 1
    fi
    if [[ "${reference}" == *@sha256:* ]]; then
        digest="${reference##*@}"
        grep -Fq "${digest}" "${state}" || digest=""
    else
        digest="$(awk -F '\t' -v ref="${reference}" \
            '$1 == ref { value=$2 } END { print value }' "${state}")"
    fi
    if [[ "${reference}" == "${FAKE_CORRUPT_REFERENCE:-}" ]]; then
        digest="sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
    fi
    if [[ -z "${digest}" ]]; then
        echo "manifest not found" >&2
        exit 1
    fi
    if [[ "$*" == *"{{json .SBOM}}"* ]]; then
        if [[ "${FAKE_SBOM_MODE:-}" == "absent" ]]; then
            printf 'null\n'
            exit 0
        fi
        packages='[{"SPDXID":"SPDXRef-Package-radius","name":"radius",'
        packages+='"downloadLocation":"NOASSERTION"}]'
        if [[ "${FAKE_SBOM_MODE:-}" == "malformed" ]]; then
            packages='[]'
        fi
        platforms=(linux/amd64 linux/arm64 linux/arm/v7)
        if [[ "${FAKE_SBOM_MODE:-}" == "partial" ]]; then
            platforms=(linux/amd64 linux/arm64)
        fi
        {
            printf '{'
            for index in "${!platforms[@]}"; do
                [[ "${index}" -eq 0 ]] || printf ','
                cat <<JSON
"${platforms[${index}]}": {
    "SPDX": {
        "spdxVersion": "SPDX-2.3",
        "SPDXID": "SPDXRef-DOCUMENT",
        "dataLicense": "CC0-1.0",
        "name": "radius",
        "documentNamespace": "https://anchore.com/syft/image/radius",
        "creationInfo": {
            "created": "2026-08-28T00:00:00Z",
            "creators": ["Tool: syft-1.51.0"]
        },
        "packages": ${packages},
        "relationships": []
    }
}
JSON
            done
            printf '}\n'
        } | jq "${FAKE_SBOM_FILTER:-.}"
        exit 0
    fi
    if [[ -n "${FAKE_IMAGE_INSPECTION_STALE:-}" ]] &&
        (( $(grep -c -F -- "inspect --format {{json .}} ${reference}" "${calls}") <=
            ${FAKE_IMAGE_INSPECTION_STALE_CALLS:-0} )); then
        jq --arg digest "${digest}" '.manifest.digest = $digest' "${FAKE_IMAGE_INSPECTION_STALE}"
        exit 0
    fi
    if [[ -n "${FAKE_IMAGE_INSPECTION:-}" ]]; then
        jq --arg digest "${digest}" '.manifest.digest = $digest' "${FAKE_IMAGE_INSPECTION}"
    else
        printf '{"manifest":{"digest":"%s"}}\n' "${digest}"
    fi
    exit 0
fi

exit 2
EOF
    chmod +x "${TEST_ROOT}/bin/docker"
}

run_script() {
    PATH="${TEST_ROOT}/bin:${PATH}" \
        FAKE_REGISTRY_STATE="${TEST_ROOT}/registry-state" \
        FAKE_REGISTRY_CALLS="${TEST_ROOT}/calls" \
        RELEASE_RETRY_NO_SLEEP=true \
        RELEASE_EXTERNAL_IMAGE_WAIT_SECONDS="${RELEASE_EXTERNAL_IMAGE_WAIT_SECONDS:-0}" \
        RELEASE_SOURCE_SHA="${SOURCE_SHA}" \
        GORELEASER_PARITY_TARGETS="${TEST_ROOT}/targets.json" \
        bash "${SCRIPT}" "$@"
}

stage_cli() {
    run_script stage-cli \
        --registry example.test/radius \
        --version 0.61.0 \
        --artifacts "${TEST_ROOT}/artifacts.json" \
        --output "${TEST_ROOT}/cli-lock.json"
}

write_image_lock() {
    local app_digest
    local ucpd_digest

    app_digest="sha256:$(digest_for applications-rp)"
    ucpd_digest="sha256:$(digest_for ucpd)"
    cat > "${TEST_ROOT}/image-lock.json" << EOF
[
  {
    "name":"applications-rp",
    "reference":"example.test/radius/applications-rp:0.61.0",
    "digest":"${app_digest}",
    "sourceSha":"${SOURCE_SHA}",
    "immutableReference":"example.test/radius/applications-rp@${app_digest}",
    "platforms":["linux/amd64","linux/arm64","linux/arm/v7"]
  },
  {
    "name":"ucpd",
    "reference":"example.test/radius/ucpd:0.61.0",
    "digest":"${ucpd_digest}",
    "sourceSha":"${SOURCE_SHA}",
    "immutableReference":"example.test/radius/ucpd@${ucpd_digest}",
    "platforms":["linux/amd64","linux/arm64","linux/arm/v7"]
  }
]
EOF
    printf '%s\t%s\n' \
        "example.test/radius/applications-rp:0.61.0" "${app_digest}" \
        >> "${TEST_ROOT}/registry-state"
    printf '%s\t%s\n' \
        "example.test/radius/ucpd:0.61.0" "${ucpd_digest}" \
        >> "${TEST_ROOT}/registry-state"
}

test_stages_cli_artifacts() {
    setup_fixture
    stage_cli

    if [[ "$(jq -r '.version' "${TEST_ROOT}/cli-lock.json")" != "0.61.0" ]]; then
        fail_test "CLI lock did not record the release version"
        return
    fi
    if [[ "$(jq '.artifacts | length' "${TEST_ROOT}/cli-lock.json")" != "2" ]]; then
        fail_test "CLI lock did not contain every expected artifact"
        return
    fi
    if [[ "$(grep -c '^oras push ' "${TEST_ROOT}/calls")" != "2" ]]; then
        fail_test "stage did not push every CLI artifact"
        return
    fi
    if grep -Eq "oras push .* ${TEST_ROOT}/" "${TEST_ROOT}/calls" ||
        ! grep -Fq ' ./rad ' "${TEST_ROOT}/calls" ||
        ! grep -Fq ' ./rad.exe ' "${TEST_ROOT}/calls"; then
        fail_test "CLI artifacts were not pushed from basename-relative paths"
        return
    fi
    ((++PASS))
}

test_real_oras_preserves_basename() {
    local real_oras
    local layout
    local pull_dir
    local release_dir
    local digest

    setup_fixture
    layout="${TEST_ROOT}/layout"
    pull_dir="${TEST_ROOT}/pulled"
    release_dir="${TEST_ROOT}/release-cli"
    mkdir -p "${release_dir}"
    cp "${TEST_ROOT}/dist/linux/rad" \
        "${release_dir}/rad_linux_amd64"
    cp "${TEST_ROOT}/dist/windows/rad.exe" \
        "${release_dir}/rad_windows_amd64.exe"
    real_oras="$(command -v oras)"
    mv "${TEST_ROOT}/bin/oras" "${TEST_ROOT}/bin/oras.fake"
    cat > "${TEST_ROOT}/bin/oras" << 'EOF'
#!/bin/bash
set -euo pipefail
command="$1"
shift
exec "${REAL_ORAS}" "${command}" --oci-layout "$@"
EOF
    chmod +x "${TEST_ROOT}/bin/oras"

    PATH="${TEST_ROOT}/bin:${PATH}" \
        REAL_ORAS="${real_oras}" \
        GORELEASER_PARITY_TARGETS="${TEST_ROOT}/targets.json" \
        bash "${SCRIPT}" stage-cli \
        --registry "${layout}" \
        --version 0.61.0 \
        --artifacts-dir "${release_dir}" \
        --output "${TEST_ROOT}/layout-lock.json" > /dev/null
    "${real_oras}" pull --oci-layout \
        "${layout}/rad/linux-amd64:0.61.0" \
        --output "${pull_dir}" > /dev/null
    if [[ ! -f "${pull_dir}/rad" ]] ||
        find "${pull_dir}" -mindepth 2 -type f | grep . > /dev/null; then
        fail_test "real ORAS push did not preserve the CLI basename"
        return
    fi
    digest="$("${real_oras}" resolve --oci-layout "${layout}/rad/linux-amd64:0.61.0")"
    "${real_oras}" tag --oci-layout "${layout}/rad/linux-amd64@${digest}" 0.61.1 > /dev/null
    [[ "$("${real_oras}" resolve --oci-layout "${layout}/rad/linux-amd64:0.61.1")" == "${digest}" ]] || {
        fail_test "native ORAS tagging changed the content digest"
        return
    }
    [[ "$("${real_oras}" resolve --oci-layout "${layout}/rad/linux-amd64:0.61.0")" == "${digest}" ]] || {
        fail_test "native ORAS tagging changed the source reference"
        return
    }
    ((++PASS))
}

test_stages_downloaded_release_binaries() {
    local release_dir

    setup_fixture
    release_dir="${TEST_ROOT}/release-cli"
    mkdir -p "${release_dir}"
    cp "${TEST_ROOT}/dist/linux/rad" \
        "${release_dir}/rad_linux_amd64"
    cp "${TEST_ROOT}/dist/windows/rad.exe" \
        "${release_dir}/rad_windows_amd64.exe"
    run_script stage-cli \
        --registry example.test/radius \
        --version 0.61.0 \
        --artifacts-dir "${release_dir}" \
        --output "${TEST_ROOT}/cli-lock.json"
    if [[ "$(jq '.artifacts | length' "${TEST_ROOT}/cli-lock.json")" != "2" ]]; then
        fail_test "downloaded release binaries were not staged"
        return
    fi
    ((++PASS))
}

test_promotes_stable_aliases() {
    setup_fixture
    stage_cli
    write_image_lock
    run_script promote \
        --version 0.61.0 \
        --channel 0.61 \
        --image-lock "${TEST_ROOT}/image-lock.json" \
        --cli-lock "${TEST_ROOT}/cli-lock.json"

    if [[ "$(grep -c '^docker buildx imagetools create ' \
        "${TEST_ROOT}/calls")" != "2" ]]; then
        fail_test "promotion did not alias every production image"
        return
    fi
    if [[ "$(grep -c '^oras tag ' "${TEST_ROOT}/calls")" != "2" ]]; then
        fail_test "promotion did not alias every CLI artifact"
        return
    fi
    if ! grep -Fq ' 0.61 latest' "${TEST_ROOT}/calls"; then
        fail_test "promotion did not create channel and latest aliases"
        return
    fi
    ((++PASS))
}

test_rejects_prerelease_promotion() {
    setup_fixture
    stage_cli
    write_image_lock
    if run_script promote \
        --version 0.61.0-rc.1 \
        --channel 0.61 \
        --image-lock "${TEST_ROOT}/image-lock.json" \
        --cli-lock "${TEST_ROOT}/cli-lock.json" > /dev/null 2>&1; then
        fail_test "prerelease promotion should fail closed"
        return
    fi
    ((++PASS))
}

test_older_channel_preserves_latest() {
    local repository
    local latest_digest="sha256:$(digest_for newer-release)"

    setup_fixture
    stage_cli
    write_image_lock
    for repository in applications-rp ucpd rad/linux-amd64 rad/windows-amd64; do
        printf 'example.test/radius/%s:latest\t%s\n' \
            "${repository}" "${latest_digest}" >> "${TEST_ROOT}/registry-state"
    done
    RELEASE_PROMOTE_LATEST=false run_script promote \
        --version 0.61.0 \
        --channel 0.61 \
        --image-lock "${TEST_ROOT}/image-lock.json" \
        --cli-lock "${TEST_ROOT}/cli-lock.json"
    if grep -q latest "${TEST_ROOT}/calls"; then
        fail_test "older channel publication accessed latest aliases"
        return
    fi
    if [[ "$(grep -c ':latest' "${TEST_ROOT}/registry-state")" != "4" ]]; then
        fail_test "older channel publication overwrote latest"
        return
    fi
    if [[ "$(grep -c '^oras tag ' "${TEST_ROOT}/calls")" != "2" ]] ||
        [[ "$(grep -c '^docker buildx imagetools create ' "${TEST_ROOT}/calls")" != "2" ]]; then
        fail_test "older channel publication did not promote its channel"
        return
    fi
    ((++PASS))
}

test_detects_alias_divergence() {
    setup_fixture
    stage_cli
    write_image_lock
    if PATH="${TEST_ROOT}/bin:${PATH}" \
        FAKE_REGISTRY_STATE="${TEST_ROOT}/registry-state" \
        FAKE_REGISTRY_CALLS="${TEST_ROOT}/calls" \
        FAKE_CORRUPT_ALIAS=latest \
        GORELEASER_PARITY_TARGETS="${TEST_ROOT}/targets.json" \
        bash "${SCRIPT}" promote \
        --version 0.61.0 \
        --channel 0.61 \
        --image-lock "${TEST_ROOT}/image-lock.json" \
        --cli-lock "${TEST_ROOT}/cli-lock.json" > /dev/null 2>&1; then
        fail_test "promotion should reject a divergent alias"
        return
    fi
    ((++PASS))
}

test_detects_version_tag_divergence() {
    setup_fixture
    stage_cli
    write_image_lock
    if PATH="${TEST_ROOT}/bin:${PATH}" \
        FAKE_REGISTRY_STATE="${TEST_ROOT}/registry-state" \
        FAKE_REGISTRY_CALLS="${TEST_ROOT}/calls" \
        FAKE_CORRUPT_REFERENCE=example.test/radius/ucpd:0.61.0 \
        GORELEASER_PARITY_TARGETS="${TEST_ROOT}/targets.json" \
        bash "${SCRIPT}" promote \
        --version 0.61.0 \
        --channel 0.61 \
        --image-lock "${TEST_ROOT}/image-lock.json" \
        --cli-lock "${TEST_ROOT}/cli-lock.json" > /dev/null 2>&1; then
        fail_test "promotion should reject a divergent full-version tag"
        return
    fi
    if grep -Eq '^(oras tag|docker buildx imagetools create)' \
        "${TEST_ROOT}/calls"; then
        fail_test "promotion mutated aliases before verifying every version tag"
        return
    fi
    ((++PASS))
}

test_rejects_lock_from_another_source() {
    setup_fixture
    stage_cli
    write_image_lock
    jq '.sourceSha = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"' \
        "${TEST_ROOT}/cli-lock.json" > "${TEST_ROOT}/wrong-cli-lock.json"
    if run_script verify \
        --version 0.61.0 \
        --image-lock "${TEST_ROOT}/image-lock.json" \
        --cli-lock "${TEST_ROOT}/wrong-cli-lock.json" > /dev/null 2>&1; then
        fail_test "lock from another source commit should be rejected"
        return
    fi
    ((++PASS))
}

test_verifies_image_sboms() {
    local location
    local filter='.["linux/arm64"].SPDX.packages[0].downloadLocation'

    setup_fixture
    write_image_lock
    for location in NOASSERTION NONE https://example.test/radius; do
        FAKE_SBOM_FILTER="${filter} = \"${location}\"" \
            run_script verify \
            --version 0.61.0 \
            --image-lock "${TEST_ROOT}/image-lock.json" \
            --sboms
    done
    ((++PASS))
}

test_rejects_invalid_spdx_fields() {
    local filter
    local -a invalid_documents=(
        'del(.name)'
        '.name = 42'
        '.packages = [{}]'
        '.packages = [null]'
        '.packages = ["radius"]'
        '.packages = [[]]'
        '.packages += [{}]'
        'del(.packages[0].SPDXID)'
        '.packages[0].SPDXID = 42'
        'del(.packages[0].name)'
        '.packages[0].name = 42'
        'del(.packages[0].downloadLocation)'
        '.packages[0].downloadLocation = 42'
    )

    setup_fixture
    write_image_lock
    for filter in "${invalid_documents[@]}"; do
        if FAKE_SBOM_FILTER=".[\"linux/arm64\"].SPDX |= (${filter})" \
            run_script verify \
            --version 0.61.0 \
            --image-lock "${TEST_ROOT}/image-lock.json" \
            --sboms > "${TEST_ROOT}/error" 2>&1; then
            fail_test "invalid SPDX fields were accepted: ${filter}"
            return
        fi
        if ! grep -Fq 'missing or invalid SPDX SBOMs' "${TEST_ROOT}/error"; then
            fail_test "unexpected SPDX validation error: ${filter}"
            return
        fi
    done
    ((++PASS))
}

test_rejects_missing_or_malformed_image_sboms() {
    local mode

    for mode in absent partial malformed; do
        setup_fixture
        write_image_lock
        if PATH="${TEST_ROOT}/bin:${PATH}" \
            FAKE_REGISTRY_STATE="${TEST_ROOT}/registry-state" \
            FAKE_REGISTRY_CALLS="${TEST_ROOT}/calls" \
            FAKE_SBOM_MODE="${mode}" \
            RELEASE_SOURCE_SHA="${SOURCE_SHA}" \
            GORELEASER_PARITY_TARGETS="${TEST_ROOT}/targets.json" \
            bash "${SCRIPT}" verify \
            --version 0.61.0 \
            --image-lock "${TEST_ROOT}/image-lock.json" \
            --sboms > /dev/null 2>&1; then
            fail_test "${mode} image SBOM should fail verification"
            return
        fi
    done
    ((++PASS))
}

test_retries_transient_registry_failures() {
    setup_fixture
    PATH="${TEST_ROOT}/bin:${PATH}" \
        FAKE_REGISTRY_STATE="${TEST_ROOT}/registry-state" \
        FAKE_REGISTRY_CALLS="${TEST_ROOT}/calls" \
        FAKE_FAIL_PUSH_ONCE=true \
        FAKE_FAIL_PULL_ONCE=true \
        RELEASE_RETRY_NO_SLEEP=true \
        GORELEASER_PARITY_TARGETS="${TEST_ROOT}/targets.json" \
        bash "${SCRIPT}" stage-cli \
        --registry example.test/radius \
        --version 0.61.0 \
        --artifacts "${TEST_ROOT}/artifacts.json" \
        --output "${TEST_ROOT}/cli-lock.json" > /dev/null
    write_image_lock
    PATH="${TEST_ROOT}/bin:${PATH}" \
        FAKE_REGISTRY_STATE="${TEST_ROOT}/registry-state" \
        FAKE_REGISTRY_CALLS="${TEST_ROOT}/calls" \
        FAKE_FAIL_TAG_ONCE=true \
        FAKE_FAIL_IMAGE_ALIAS_ONCE=true \
        RELEASE_RETRY_NO_SLEEP=true \
        GORELEASER_PARITY_TARGETS="${TEST_ROOT}/targets.json" \
        bash "${SCRIPT}" promote \
        --version 0.61.0 \
        --channel 0.61 \
        --image-lock "${TEST_ROOT}/image-lock.json" \
        --cli-lock "${TEST_ROOT}/cli-lock.json" > /dev/null

    if [[ "$(grep -c '^oras push ' "${TEST_ROOT}/calls")" != "3" ]]; then
        fail_test "CLI publication did not retry one transient failure"
        return
    fi
    if [[ "$(grep -c '^oras tag ' "${TEST_ROOT}/calls")" != "3" ]]; then
        fail_test "CLI alias promotion did not retry one transient failure"
        return
    fi
    if [[ "$(grep -c '^docker buildx imagetools create ' \
        "${TEST_ROOT}/calls")" != "3" ]]; then
        fail_test "image alias promotion did not retry one transient failure"
        return
    fi
    ((++PASS))
}

test_rejects_stale_cli_tag_without_overwriting() {
    local stale
    local digest
    local blob

    setup_fixture
    stale="${TEST_ROOT}/stale-rad"
    printf 'stale binary\n' > "${stale}"
    digest="sha256:$(digest_for stale)"
    mkdir -p "${TEST_ROOT}/registry-state.blobs"
    blob="${TEST_ROOT}/registry-state.blobs/${digest#sha256:}"
    cp "${stale}" "${blob}"
    printf '%s\t%s\t%s\t%s\n' \
        example.test/radius/rad/linux-amd64:0.61.0 \
        "${digest}" "${blob}" rad >> "${TEST_ROOT}/registry-state"

    if run_script stage-cli \
        --registry example.test/radius \
        --version 0.61.0 \
        --artifacts "${TEST_ROOT}/artifacts.json" \
        --output "${TEST_ROOT}/cli-lock.json" > /dev/null 2>&1; then
        fail_test "stale immutable CLI tag should be rejected"
        return
    fi
    if grep -Fq \
        'oras push example.test/radius/rad/linux-amd64:0.61.0' \
        "${TEST_ROOT}/calls"; then
        fail_test "stale immutable CLI tag was overwritten"
        return
    fi
    ((++PASS))
}

test_requires_image_lock_before_reusing_version_tag() {
    setup_fixture
    run_script assert-images-absent \
        --registry example.test/radius \
        --version 0.61.0 \
        --categories production
    write_image_lock
    if run_script assert-images-absent \
        --registry example.test/radius \
        --version 0.61.0 \
        --categories production > /dev/null 2>&1; then
        fail_test "unlocked immutable image tag should block publication"
        return
    fi
    ((++PASS))
}

test_image_preflight_fails_closed_on_lookup_errors() {
    local error

    for error in silent credentials; do
        setup_fixture
        if PATH="${TEST_ROOT}/bin:${PATH}" \
            FAKE_REGISTRY_STATE="${TEST_ROOT}/registry-state" \
            FAKE_REGISTRY_CALLS="${TEST_ROOT}/calls" \
            FAKE_IMAGE_LOOKUP_ERROR="${error}" \
            RELEASE_RETRY_NO_SLEEP=true \
            GORELEASER_PARITY_TARGETS="${TEST_ROOT}/targets.json" \
            bash "${SCRIPT}" assert-images-absent \
            --registry example.test/radius \
            --version 0.61.0 \
            --categories production > /dev/null 2>&1; then
            fail_test "image preflight accepted ${error} lookup failure"
            return
        fi
    done
    ((++PASS))
}

test_pins_external_images_without_rebuilding_or_moving_aliases() {
    local digest source_reference target_reference
    setup_fixture
    digest="sha256:$(digest_for dashboard)"
    source_reference=example.test/radius/dashboard:0.61
    target_reference=example.test/radius/dashboard:0.61.2
    jq '.images += [{name:"dashboard",radiusBuild:false,category:"downstream",
        requiredPlatforms:["linux/amd64"]}]' "${TEST_ROOT}/targets.json" \
        > "${TEST_ROOT}/external-targets.json"
    mv "${TEST_ROOT}/external-targets.json" "${TEST_ROOT}/targets.json"
    jq -n --arg source "${SOURCE_SHA}" '{manifest:{digest:""},image:{
        os:"linux",architecture:"amd64",config:{Labels:{
        "org.opencontainers.image.revision":$source}}}}' \
        > "${TEST_ROOT}/inspection.json"
    printf '%s\t%s\n' "${source_reference}" "${digest}" >> "${TEST_ROOT}/registry-state"
    FAKE_IMAGE_INSPECTION="${TEST_ROOT}/inspection.json" FAKE_FAIL_TAG_ONCE=true \
        run_script pin-image --registry example.test/radius --names dashboard \
        --version 0.61.2 --channel 0.61 --expected-digest "${digest}"
    [[ "$(awk -F '\t' -v ref="${target_reference}" '$1 == ref {print $2}' \
        "${TEST_ROOT}/registry-state")" == "${digest}" ]] || {
        fail_test "external version tag does not preserve the manifest digest"
        return
    }
    : > "${TEST_ROOT}/calls"
    FAKE_IMAGE_INSPECTION="${TEST_ROOT}/inspection.json" \
        run_script pin-image --registry example.test/radius --names dashboard \
        --version 0.61.2 --channel 0.61 --expected-digest "${digest}"
    if grep -Eq '^oras tag|imagetools create|docker build ' "${TEST_ROOT}/calls"; then
        fail_test "retry rebuilt or retagged an existing immutable image"
        return
    fi
    if FAKE_IMAGE_INSPECTION="${TEST_ROOT}/inspection.json" \
        run_script pin-image --registry example.test/radius --names dashboard \
        --version 0.61.2 --channel 0.61 --expected-digest "sha256:$(digest_for conflict)" \
        > /dev/null 2>&1; then
        fail_test "pinning accepted a conflicting locked digest"
        return
    fi
    if FAKE_IMAGE_INSPECTION="${TEST_ROOT}/inspection.json" \
        run_script pin-image --registry example.test/radius --names dashboard \
        --version 0.61.3 --channel 0.61 --source-sha bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb \
        > /dev/null 2>&1; then
        fail_test "pinning accepted a source mismatch"
        return
    fi
    if FAKE_IMAGE_LOOKUP_ERROR=credentials \
        run_script pin-image --registry example.test/radius --names dashboard \
        --version 0.61.3 --channel 0.61 > /dev/null 2>&1; then
        fail_test "pinning accepted a registry lookup failure"
        return
    fi
    jq 'del(.image.config.Labels)' "${TEST_ROOT}/inspection.json" \
        > "${TEST_ROOT}/unlabeled.json"
    if FAKE_IMAGE_INSPECTION="${TEST_ROOT}/unlabeled.json" \
        run_script pin-image --registry example.test/radius --names dashboard \
        --version 0.61.3 --channel 0.61 > /dev/null 2>&1; then
        fail_test "pinning accepted an external image without source evidence"
        return
    fi
    jq '{manifest:{manifests:[{platform:{os:"linux",architecture:"amd64"}}]},
        image:{"linux/amd64":.image}}' "${TEST_ROOT}/inspection.json" \
        > "${TEST_ROOT}/index.json"
    FAKE_IMAGE_INSPECTION="${TEST_ROOT}/index.json" \
        run_script pin-image --registry example.test/radius --names dashboard \
        --version 0.61.3 --channel 0.61 --expected-digest "${digest}"
    jq '.manifest.manifests[0].platform.architecture = "arm64"' \
        "${TEST_ROOT}/index.json" > "${TEST_ROOT}/wrong-platform.json"
    if FAKE_IMAGE_INSPECTION="${TEST_ROOT}/wrong-platform.json" \
        run_script pin-image --registry example.test/radius --names dashboard \
        --version 0.61.4 --channel 0.61 > /dev/null 2> "${TEST_ROOT}/platform.log"; then
        fail_test "pinning accepted an unexpected platform set"
        return
    fi
    if ! grep -Fq "has {\"platforms\":[\"linux/arm64\"],\"revisions\":[\"${SOURCE_SHA}\"]}, the plan expects {\"platforms\":[\"linux/amd64\"],\"revisions\":[\"${SOURCE_SHA}\"]}" \
        "${TEST_ROOT}/platform.log"; then
        fail_test "a platform mismatch did not report the observed and planned sets"
        return
    fi
    [[ "$(awk -F '\t' -v ref="${source_reference}" '$1 == ref {print $2}' \
        "${TEST_ROOT}/registry-state")" == "${digest}" ]] || {
        fail_test "pinning modified the original channel alias"
        return
    }
    ((++PASS))
}

test_waits_for_external_image_publisher() {
    local digest
    setup_fixture
    digest="sha256:$(digest_for dashboard)"
    jq '.images += [{name:"dashboard",radiusBuild:false,category:"downstream",
        requiredPlatforms:["linux/amd64"]}]' "${TEST_ROOT}/targets.json" \
        > "${TEST_ROOT}/external-targets.json"
    mv "${TEST_ROOT}/external-targets.json" "${TEST_ROOT}/targets.json"
    jq -n --arg source "${SOURCE_SHA}" '{manifest:{digest:""},image:{
        os:"linux",architecture:"amd64",config:{Labels:{
        "org.opencontainers.image.revision":$source}}}}' \
        > "${TEST_ROOT}/inspection.json"
    jq '.image.config.Labels."org.opencontainers.image.revision" =
        "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"' \
        "${TEST_ROOT}/inspection.json" > "${TEST_ROOT}/stale.json"
    printf '%s\t%s\n' example.test/radius/dashboard:0.61 "${digest}" \
        >> "${TEST_ROOT}/registry-state"
    # The channel reference still serves the previous build for the first
    # inspections; the publisher finishes while the pin waits.
    if ! FAKE_IMAGE_INSPECTION="${TEST_ROOT}/inspection.json" \
        FAKE_IMAGE_INSPECTION_STALE="${TEST_ROOT}/stale.json" \
        FAKE_IMAGE_INSPECTION_STALE_CALLS=4 \
        RELEASE_EXTERNAL_IMAGE_WAIT_SECONDS=60 \
        run_script pin-image --registry example.test/radius --names dashboard \
        --version 0.61.2 --channel 0.61 2> "${TEST_ROOT}/wait.log"; then
        fail_test "pinning did not wait for the external publisher"
        return
    fi
    if ! grep -q 'Waiting for example.test/radius/dashboard:0.61 ' \
        "${TEST_ROOT}/wait.log"; then
        fail_test "the wait for the external publisher was not reported"
        return
    fi
    [[ "$(awk -F '\t' -v ref=example.test/radius/dashboard:0.61.2 \
        '$1 == ref {print $2}' "${TEST_ROOT}/registry-state")" == "${digest}" ]] || {
        fail_test "the awaited image was not pinned to its digest"
        return
    }
    # An existing full-version tag that differs is a conflict, never awaited.
    : > "${TEST_ROOT}/calls"
    if FAKE_IMAGE_INSPECTION="${TEST_ROOT}/inspection.json" \
        FAKE_IMAGE_INSPECTION_STALE="${TEST_ROOT}/stale.json" \
        FAKE_IMAGE_INSPECTION_STALE_CALLS=99 \
        RELEASE_EXTERNAL_IMAGE_WAIT_SECONDS=60 \
        run_script pin-image --registry example.test/radius --names dashboard \
        --version 0.61.2 --channel 0.61 > /dev/null 2>&1; then
        fail_test "an existing version tag with another source was accepted"
        return
    fi
    if (($(grep -c 'imagetools inspect' "${TEST_ROOT}/calls") > 3)); then
        fail_test "an immutable version tag was awaited instead of rejected"
        return
    fi
    ((++PASS))
}

test_promotes_external_images_from_their_own_source_locks() {
    local digest latest_digest external_source observed
    setup_fixture
    stage_cli
    write_image_lock
    digest="sha256:$(digest_for dashboard)"
    latest_digest="sha256:$(digest_for dashboard-newer-release)"
    external_source=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
    jq '.images += [{name:"dashboard",radiusBuild:false,category:"downstream",
        requiredPlatforms:["linux/amd64"]}]' "${TEST_ROOT}/targets.json" \
        >"${TEST_ROOT}/targets.tmp"
    mv "${TEST_ROOT}/targets.tmp" "${TEST_ROOT}/targets.json"
    jq --arg digest "${digest}" --arg source "${external_source}" '
        . + [{
            name:"dashboard",reference:"example.test/radius/dashboard:0.61.0",
            digest:$digest,sourceSha:$source,
            immutableReference:("example.test/radius/dashboard@" + $digest),
            platforms:["linux/amd64"]
        }]
    ' "${TEST_ROOT}/image-lock.json" >"${TEST_ROOT}/lock.tmp"
    mv "${TEST_ROOT}/lock.tmp" "${TEST_ROOT}/image-lock.json"
    jq -n --arg source "${external_source}" '{manifest:{digest:""},image:{
        os:"linux",architecture:"amd64",config:{Labels:{
        "org.opencontainers.image.revision":$source}}}}' \
        >"${TEST_ROOT}/inspection.json"
    printf '%s\t%s\n' example.test/radius/dashboard:0.61.0 "${digest}" \
        example.test/radius/dashboard:latest "${latest_digest}" \
        >>"${TEST_ROOT}/registry-state"

    # An older stable channel keeps the newer release's external latest.
    FAKE_IMAGE_INSPECTION="${TEST_ROOT}/inspection.json" \
        RELEASE_PROMOTE_LATEST=false run_script promote --version 0.61.0 \
        --channel 0.61 --image-lock "${TEST_ROOT}/image-lock.json" \
        --cli-lock "${TEST_ROOT}/cli-lock.json"
    if ! grep -Fxq "oras tag example.test/radius/dashboard@${digest} 0.61" \
        "${TEST_ROOT}/calls"; then
        fail_test "external promotion did not move its stable channel"
        return
    fi
    observed="$(awk -F '\t' '$1 == "example.test/radius/dashboard:latest" {
        value=$2 } END { print value }' "${TEST_ROOT}/registry-state")"
    if [[ "${observed}" != "${latest_digest}" ]]; then
        fail_test "an older stable channel moved external latest"
        return
    fi

    # The newest stable release moves external latest with its channel.
    : > "${TEST_ROOT}/calls"
    FAKE_IMAGE_INSPECTION="${TEST_ROOT}/inspection.json" \
        run_script promote --version 0.61.0 --channel 0.61 \
        --image-lock "${TEST_ROOT}/image-lock.json" \
        --cli-lock "${TEST_ROOT}/cli-lock.json"
    if ! grep -Fxq \
        "oras tag example.test/radius/dashboard@${digest} 0.61 latest" \
        "${TEST_ROOT}/calls" \
        || grep -E 'imagetools create .*dashboard' "${TEST_ROOT}/calls"; then
        fail_test "external promotion rebuilt the index or skipped latest"
        return
    fi
    observed="$(awk -F '\t' '$1 == "example.test/radius/dashboard:latest" {
        value=$2 } END { print value }' "${TEST_ROOT}/registry-state")"
    if [[ "${observed}" != "${digest}" ]]; then
        fail_test "external latest does not name the newest stable release"
        return
    fi

    : >"${TEST_ROOT}/calls"
    jq '.image.config.Labels."org.opencontainers.image.revision" =
        "cccccccccccccccccccccccccccccccccccccccc"' \
        "${TEST_ROOT}/inspection.json" >"${TEST_ROOT}/wrong-source.json"
    if FAKE_IMAGE_INSPECTION="${TEST_ROOT}/wrong-source.json" \
        run_script promote --version 0.61.0 --channel 0.61 \
        --image-lock "${TEST_ROOT}/image-lock.json" \
        --cli-lock "${TEST_ROOT}/cli-lock.json" > /dev/null 2>&1; then
        fail_test "external promotion accepted a different source"
        return
    fi
    if grep -Eq 'imagetools create|^oras tag ' "${TEST_ROOT}/calls"; then
        fail_test "an alias moved before external source verification"
        return
    fi
    ((++PASS))
}

main() {
    export RELEASE_SOURCE_SHA="${SOURCE_SHA}"
    test_stages_cli_artifacts
    test_real_oras_preserves_basename
    test_stages_downloaded_release_binaries
    test_promotes_stable_aliases
    test_rejects_prerelease_promotion
    test_older_channel_preserves_latest
    test_detects_alias_divergence
    test_detects_version_tag_divergence
    test_rejects_lock_from_another_source
    test_verifies_image_sboms
    test_rejects_invalid_spdx_fields
    test_rejects_missing_or_malformed_image_sboms
    test_retries_transient_registry_failures
    test_rejects_stale_cli_tag_without_overwriting
    test_requires_image_lock_before_reusing_version_tag
    test_image_preflight_fails_closed_on_lookup_errors
    test_pins_external_images_without_rebuilding_or_moving_aliases
    test_waits_for_external_image_publisher
    test_promotes_external_images_from_their_own_source_locks

    if ((FAIL > 0)); then
        echo "release OCI artifact tests failed: ${PASS} passed, ${FAIL} failed"
        exit 1
    fi
    echo "release OCI artifact tests passed (${PASS} tests)"
}

main "$@"
