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
readonly SCRIPT="${SCRIPT_DIR}/patch-release-images.sh"
readonly SOURCE_DIGEST="sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

TEST_ROOT=""

cleanup() {
    if [[ -n "${TEST_ROOT}" && -d "${TEST_ROOT}" ]]; then
        rm -rf "${TEST_ROOT}"
    fi
}
trap cleanup EXIT

fail_test() {
    echo "FAIL: $*" >&2
    exit 1
}

setup() {
    cleanup
    TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/patch-release-images-test-XXXXXX")"
    mkdir -p "${TEST_ROOT}/bin"
    export CALLS="${TEST_ROOT}/calls.log"
    export PUSHED_DIGEST_FILE="${TEST_ROOT}/pushed-digest"
    export GITHUB_STEP_SUMMARY="${TEST_ROOT}/summary.md"
    : > "${CALLS}"
    unset TRIVY_FAIL_PLATFORM ORAS_WRONG_DIGEST COPA_PLATFORMS || true
    cat > "${TEST_ROOT}/targets.json" << 'EOF'
{
  "imageRegistry": "ghcr.io/radius-project",
  "images": [
    {"name": "dynamic-rp", "radiusBuild": true,
     "requiredPlatforms": ["linux/amd64", "linux/arm/v7", "linux/arm64"]},
    {"name": "dashboard", "radiusBuild": false,
     "requiredPlatforms": ["linux/amd64"]}
  ]
}
EOF

    # copa writes an OCI layout whose index.json lists the platform manifests.
    cat > "${TEST_ROOT}/bin/copa" << 'EOF'
#!/bin/bash
set -euo pipefail
echo "copa COPA_EXPERIMENTAL=${COPA_EXPERIMENTAL:-} $*" >> "${CALLS}"
dir=""
while [[ $# -gt 0 ]]; do
  if [[ "$1" == "--oci-dir" ]]; then dir="$2"; fi
  shift
done
mkdir -p "${dir}/blobs/sha256"
echo '{"imageLayoutVersion":"1.0.0"}' > "${dir}/oci-layout"
platforms="${COPA_PLATFORMS:-linux/amd64 linux/arm64 linux/arm/v7}"
# Platforms copa leaves unchanged keep their buildx attestation manifest.
jq -n --arg p "${platforms}" '{schemaVersion: 2,
  mediaType: "application/vnd.oci.image.index.v1+json",
  manifests: ([$p | split(" ")[] | split("/") as $s | {
    mediaType: "application/vnd.oci.image.manifest.v1+json",
    digest: "sha256:bbbb", size: 1,
    platform: ({os: $s[0], architecture: $s[1]}
      + (if $s[2] then {variant: $s[2]} else {} end))}]
    + [{mediaType: "application/vnd.oci.image.manifest.v1+json",
      digest: "sha256:dddd", size: 1,
      annotations: {"vnd.docker.reference.type": "attestation-manifest"},
      platform: {os: "unknown", architecture: "unknown"}}])}' > "${dir}/index.json"
EOF

    cat > "${TEST_ROOT}/bin/trivy" << 'EOF'
#!/bin/bash
set -euo pipefail
echo "trivy $*" >> "${CALLS}"
args=" $* "
input=""
output=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --input) input="$2"; shift ;;
    --output) output="$2"; shift ;;
  esac
  shift
done
if [[ -n "${output}" ]]; then echo '{}' > "${output}"; exit 0; fi
if [[ "${args}" == *" library "* ]]; then
  echo '{"Results":[{"Vulnerabilities":[{"PkgName":"golang.org/x/net","InstalledVersion":"v0.61.0","FixedVersion":"0.62.0","VulnerabilityID":"CVE-0000-0001","Severity":"HIGH"}]}]}'
  exit 0
fi
platform="$(jq -r '.manifests[0].platform
  | [.os, .architecture, .variant] | map(select(. != null)) | join("/")' "${input}/index.json")"
[[ "$(jq '.manifests | length' "${input}/index.json")" == "1" ]] || exit 3
[[ "${platform}" != "${TRIVY_FAIL_PLATFORM:-}" ]] || exit 1
EOF

    cat > "${TEST_ROOT}/bin/oras" << EOF
#!/bin/bash
set -euo pipefail
echo "oras \$*" >> "\${CALLS}"
case "\$1" in
  resolve)
    if [[ "\$2" == *:0.62.0-patched ]]; then
      if [[ -n "\${ORAS_WRONG_DIGEST:-}" ]]; then echo "sha256:cccc"; else cat "\${PUSHED_DIGEST_FILE}"; fi
    elif [[ "\$2" == *:0.62.0 ]]; then
      echo "${SOURCE_DIGEST}"
    else
      echo "not found" >&2; exit 1
    fi
    ;;
  manifest) echo '{"mediaType":"application/vnd.oci.image.index.v1+json"}' ;;
  cp)
    layout="\${3%%:*}"
    jq -r '.manifests[0].digest' "\${layout}/index.json" > "\${PUSHED_DIGEST_FILE}"
    digest="\$(cat "\${PUSHED_DIGEST_FILE}")"
    [[ -f "\${layout}/blobs/sha256/\${digest#sha256:}" ]] || exit 4
    ;;
esac
EOF
    chmod +x "${TEST_ROOT}/bin/"*
    export PATH="${TEST_ROOT}/bin:${PATH}"
}

run_patch() {
    bash "${SCRIPT}" patch --version 0.62.0 --image dynamic-rp \
        --targets "${TEST_ROOT}/targets.json" --work-dir "${TEST_ROOT}/work" \
        --builder radius-builder "$@"
}

run_push() {
    bash "${SCRIPT}" push --version 0.62.0 --image dynamic-rp \
        --targets "${TEST_ROOT}/targets.json" --work-dir "${TEST_ROOT}/work" \
        --subjects-output "${TEST_ROOT}/subjects.txt"
}

test_images_validates_radius_built_images() {
    setup
    local output
    output="$(bash "${SCRIPT}" images --images " dynamic-rp , dynamic-rp" \
        --targets "${TEST_ROOT}/targets.json")"
    [[ "${output}" == '["dynamic-rp"]' ]] || fail_test "unexpected matrix: ${output}"

    if bash "${SCRIPT}" images --images dashboard \
        --targets "${TEST_ROOT}/targets.json" 2> /dev/null; then
        fail_test "downstream images must be rejected"
    fi
    if bash "${SCRIPT}" images --images "dynamic-rp,," \
        --targets "${TEST_ROOT}/targets.json" 2> /dev/null; then
        fail_test "empty entries must be rejected"
    fi
}

test_patch_rejects_invalid_versions() {
    setup
    local version
    for version in v0.62.0 0.62 0.62.0-rc1 "0.62.0;x" latest; do
        if bash "${SCRIPT}" patch --version "${version}" --image dynamic-rp \
            --targets "${TEST_ROOT}/targets.json" --work-dir "${TEST_ROOT}/work" \
            2> /dev/null; then
            fail_test "version ${version} must be rejected"
        fi
    done
    [[ ! -s "${CALLS}" ]] || fail_test "no tool may run for an invalid version"
}

test_patch_pushes_scanned_image_and_records_subject() {
    setup
    run_patch --go-patching true > /dev/null
    if grep -q "oras cp" "${CALLS}"; then
        fail_test "patch mode must not push"
    fi
    run_push > /dev/null

    grep -q "copa COPA_EXPERIMENTAL=1 patch --image ghcr.io/radius-project/dynamic-rp:0.62.0@${SOURCE_DIGEST}" "${CALLS}" ||
        fail_test "copa must patch the release index by digest"
    grep -q -- "--pkg-types os,library --library-patch-level minor --toolchain-patch-level patch --go-vcs-url https://github.com/radius-project/radius@v0.62.0" "${CALLS}" ||
        fail_test "Go patching flags missing"
    grep -q -- "--addr buildx://radius-builder" "${CALLS}" || fail_test "builder not passed"
    [[ "$(grep -c -- "--image-src remote --platform" "${CALLS}")" == "3" ]] ||
        fail_test "expected one source report per platform"
    [[ "$(grep -c -- "--pkg-types os,library --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1" "${CALLS}")" == "3" ]] ||
        fail_test "expected one OS and Go gate scan per platform"
    grep -q "oras cp --from-oci-layout ${TEST_ROOT}/work/oci:0.62.0-patched ghcr.io/radius-project/dynamic-rp:0.62.0-patched" "${CALLS}" ||
        fail_test "patched image must be pushed to the -patched tag"
    if grep -q "oras cp .*dynamic-rp:0.62.0$" "${CALLS}"; then
        fail_test "the release tag must never be written"
    fi

    local digest
    digest="$(cat "${PUSHED_DIGEST_FILE}")"
    [[ "$(cat "${TEST_ROOT}/subjects.txt")" == "${digest#sha256:}  ghcr.io/radius-project/dynamic-rp" ]] ||
        fail_test "unexpected subject: $(cat "${TEST_ROOT}/subjects.txt")"
}

test_patch_defaults_to_os_only() {
    setup
    run_patch > /dev/null
    grep -q "copa COPA_EXPERIMENTAL= patch" "${CALLS}" || fail_test "copa must run without experimental mode"
    if grep "^copa" "${CALLS}" | grep -q -- "--pkg-types"; then
        fail_test "Go patching flags must be omitted by default"
    fi
    [[ "$(grep -c -- "--pkg-types os --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1" "${CALLS}")" == "3" ]] ||
        fail_test "expected one OS-only gate scan per platform"
    [[ "$(grep -c -- "--pkg-types library --severity HIGH,CRITICAL --ignore-unfixed --exit-code 0" "${CALLS}")" == "3" ]] ||
        fail_test "expected Go findings to be listed without failing"
    [[ "$(grep -c "golang.org/x/net | v0.61.0 | 0.62.0 | CVE-0000-0001" "${GITHUB_STEP_SUMMARY}")" == "3" ]] ||
        fail_test "expected unpatched Go findings in the job summary"
}

test_patch_does_not_push_when_scan_fails() {
    setup
    export TRIVY_FAIL_PLATFORM="linux/arm/v7"
    if run_patch > /dev/null 2>&1; then
        fail_test "a failed scan must fail the run"
    fi
    if run_push > /dev/null 2>&1; then
        fail_test "push must refuse an image that did not pass the scan"
    fi
    if grep -q "oras cp" "${CALLS}"; then
        fail_test "a failed scan must not push"
    fi
    [[ ! -e "${TEST_ROOT}/subjects.txt" ]] || fail_test "a failed scan must not record a subject"
}

test_patch_fails_when_platforms_are_missing() {
    setup
    export COPA_PLATFORMS="linux/amd64 linux/arm64"
    if run_patch > /dev/null 2>&1; then
        fail_test "a missing platform must fail the run"
    fi
    if run_push > /dev/null 2>&1; then
        fail_test "push must refuse an image with missing platforms"
    fi
    if grep -q "oras cp" "${CALLS}"; then
        fail_test "a missing platform must not push"
    fi
}

test_patch_fails_when_pushed_digest_differs() {
    setup
    export ORAS_WRONG_DIGEST=true
    run_patch > /dev/null
    if run_push > /dev/null 2>&1; then
        fail_test "a digest mismatch must fail the run"
    fi
    [[ ! -e "${TEST_ROOT}/subjects.txt" ]] || fail_test "a digest mismatch must not record a subject"
}

main() {
    local test_name
    for test_name in $(declare -F | awk '{ print $3 }' | grep '^test_'); do
        "${test_name}"
        echo "PASS: ${test_name}"
    done
}

main "$@"
