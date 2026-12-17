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
readonly SOURCE_COMMIT="cccccccccccccccccccccccccccccccccccccccc"

TEST_ROOT=""

cleanup() {
    if [[ -n "${TEST_ROOT}" && -d "${TEST_ROOT}" ]]; then
        rm -rf "${TEST_ROOT}"
    fi
}
trap cleanup EXIT

# Same selection as the script: macOS before 15 has no sha256sum.
sha256_file() {
    if command -v sha256sum > /dev/null 2>&1; then
        sha256sum "$1" | cut -d ' ' -f 1
    elif command -v shasum > /dev/null 2>&1; then
        shasum -a 256 "$1" | cut -d ' ' -f 1
    else
        openssl dgst -sha256 "$1" | awk '{ print $NF }'
    fi
}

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
    # What subjects mode writes for the job summary after signing succeeds.
    export PUBLISHED_SUMMARY="${TEST_ROOT}/published.md"
    export REGISTRY_DIR="${TEST_ROOT}/registry"
    mkdir -p "${REGISTRY_DIR}"
    # The release's image locks, as the release workflow publishes them.
    export RELEASE_ASSETS="${TEST_ROOT}/assets"
    mkdir -p "${RELEASE_ASSETS}"
    write_lock production-image-digests.json dynamic-rp pre-upgrade ucpd
    write_lock bicep-image-digests.json bicep
    write_lock argocd-plugin-image-digests.json argocd-plugin
    : > "${CALLS}"
    unset TRIVY_FAIL_PLATFORM ORAS_WRONG_DIGEST COPA_PLATFORMS GH_RELEASE COPA_BREAK_BLOBS COPA_ANNOTATED_ARCH TEST_VERSION \
        TRIVY_FINDINGS TRIVY_ERROR_PLATFORM \
        TRIVY_SOURCE_FINDINGS ORAS_TAGS ORAS_TAGS_ERROR TRIVY_BAD_REPORT SIGNED_REFS TRIVY_NO_RESULTS GH_VERIFY_ERROR GH_JOBS_LAGGING GH_JOBS_ERROR \
        RELEASE_TARGETS RELEASE_TARGETS_STATE || true
    export TEST_ROOT
    export RUN_ID=4242
    export LAYOUT_RETRY_SECONDS=0
    export VERIFY_RETRY_SECONDS=0
    cat > "${TEST_ROOT}/targets.json" << 'EOF'
{
  "repository": "radius-project/radius",
  "helm": {"ociReference": "oci://ghcr.io/radius-project/helm-chart/radius"},
  "imageRegistry": "ghcr.io/radius-project",
  "images": [
    {"name": "bicep", "radiusBuild": true, "category": "non-go",
     "requiredPlatforms": ["linux/amd64"]},
    {"name": "pre-upgrade", "radiusBuild": true, "category": "production",
     "requiredPlatforms": ["linux/amd64"]},
    {"name": "ucpd", "radiusBuild": true, "category": "production",
     "requiredPlatforms": ["linux/amd64"]},
    {"name": "dynamic-rp", "radiusBuild": true, "category": "production",
     "requiredPlatforms": ["linux/amd64", "linux/arm/v7", "linux/arm64"]},
    {"name": "argocd-plugin", "radiusBuild": true, "category": "non-go",
     "requiredPlatforms": ["linux/amd64"]},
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
# Records the package types in every report copa receives.
report_dir="$(sed -n 's/.*--report \([^ ]*\).*/\1/p' <<< "$*")"
jq -r '.Results[]? | "\(.Class):\(.Type)"' "${report_dir}"/*.json | sort -u > "${CALLS}.copa-types"
dir=""
while [[ $# -gt 0 ]]; do
  if [[ "$1" == "--oci-dir" ]]; then dir="$2"; fi
  shift
done
mkdir -p "${dir}/blobs/sha256"
if [[ -n "${COPA_BREAK_BLOBS:-}" ]]; then
  # A file where the blob directory should be makes storing the index fail.
  rm -rf "${dir}/blobs/sha256"
  touch "${dir}/blobs/sha256"
fi
echo '{"imageLayoutVersion":"1.0.0"}' > "${dir}/oci-layout"
platforms="${COPA_PLATFORMS:-linux/amd64 linux/arm64 linux/arm/v7}"
# Platforms copa leaves unchanged keep their buildx attestation manifest.
jq -n --arg p "${platforms}" --arg annotated "${COPA_ANNOTATED_ARCH:-}" '{schemaVersion: 2,
  mediaType: "application/vnd.oci.image.index.v1+json",
  manifests: ([$p | split(" ")[] | split("/") as $s | {
    mediaType: "application/vnd.oci.image.manifest.v1+json",
    digest: "sha256:bbbb", size: 1,
    platform: ({os: $s[0], architecture: $s[1]}
      + (if $s[2] then {variant: $s[2]} else {} end))}]
    + [{mediaType: "application/vnd.oci.image.manifest.v1+json",
      digest: "sha256:dddd", size: 1,
      annotations: {"vnd.docker.reference.type": "attestation-manifest"},
      platform: {os: "unknown", architecture: "unknown"}}]
    + (if $annotated == "" then [] else [{mediaType: "application/vnd.oci.image.manifest.v1+json",
      digest: "sha256:eeee", size: 1,
      annotations: {"vnd.docker.reference.type": "attestation-manifest"},
      platform: {os: "linux", architecture: $annotated}}] end))}' > "${dir}/index.json"
EOF

    # Source scans (--image-src remote) write an empty report. Gate scans
    # (--input) write a JSON result whose findings come from TRIVY_FINDINGS
    # (os, go, other, secret), plus an OS finding on TRIVY_FAIL_PLATFORM. Source
# scans use TRIVY_SOURCE_FINDINGS; os-low adds only a LOW and an unfixed OS
# finding.
    # TRIVY_ERROR_PLATFORM makes the scan of that platform fail.
    cat > "${TEST_ROOT}/bin/trivy" << 'EOF'
#!/bin/bash
set -euo pipefail
echo "trivy $*" >> "${CALLS}"
input=""
output=""
platform=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --input) input="$2"; shift ;;
    --output) output="$2"; shift ;;
    --platform) platform="$2"; shift ;;
  esac
  shift
done
phase=gate
[[ -n "${input}" ]] || phase=source
if [[ -z "${input}" ]]; then
  kinds=" ${TRIVY_SOURCE_FINDINGS-os go other secret} "
else
  [[ "$(jq '.manifests | length' "${input}/index.json")" == "1" ]] || exit 3
  platform="$(jq -r '.manifests[0].platform
    | [.os, .architecture, .variant] | map(select(. != null)) | join("/")' "${input}/index.json")"
  [[ "${platform}" != "${TRIVY_ERROR_PLATFORM:-}" ]] || { echo "FATAL db download failed" >&2; exit 1; }
  kinds=" ${TRIVY_FINDINGS-go other secret} "
  [[ "${platform}" != "${TRIVY_FAIL_PLATFORM:-}" ]] || kinds+=" os "
fi
# TRIVY_NO_RESULTS=<platform> writes a source report without Results, as
# Trivy does when it has nothing to report.
if [[ -z "${input}" && "${platform}" == "${TRIVY_NO_RESULTS:-}" ]]; then
  jq -n '{SchemaVersion: 2, ArtifactName: "remote"}' > "${output}"
  exit 0
fi
# TRIVY_BAD_REPORT=<source|gate>:<platform>:<empty|braces> exits 0 without a
# usable report for that scan.
case "${TRIVY_BAD_REPORT:-}" in
  "${phase}:${platform}:empty") : > "${output}"; exit 0 ;;
  "${phase}:${platform}:braces") echo '{}' > "${output}"; exit 0 ;;
esac
jq -n --arg kinds "${kinds}" --arg name "${input:-remote}" '
  def vuln($name; $id): {PkgName: $name, InstalledVersion: "1.0.0", FixedVersion: "1.0.1",
    VulnerabilityID: $id, Severity: "HIGH"};
  ($kinds | split(" ")) as $k
  | {SchemaVersion: 2, ArtifactName: $name, Results: ([]
    + (if $k | index("os") then [{Class: "os-pkgs", Type: "alpine",
        Vulnerabilities: [vuln("zlib"; "CVE-0000-0010")]}] else [] end)
    + (if $k | index("os-low") then [{Class: "os-pkgs", Type: "alpine",
        Vulnerabilities: [vuln("musl"; "CVE-0000-0011") + {Severity: "LOW"},
          vuln("expat"; "CVE-0000-0012") + {FixedVersion: ""}]}] else [] end)
    + (if $k | index("go") then [{Class: "lang-pkgs", Type: "gobinary",
        Vulnerabilities: [vuln("golang.org/x/net"; "CVE-0000-0001")]}] else [] end)
    + (if $k | index("other") then [{Class: "lang-pkgs", Type: "dotnet-core",
        Vulnerabilities: [vuln("System.Text.Json"; "CVE-0000-0020")]}] else [] end)
    + (if $k | index("languages") then [
        {Class: "lang-pkgs", Type: "python-pkg", Vulnerabilities: [vuln("urllib3"; "CVE-0000-0030")]},
        {Class: "lang-pkgs", Type: "node-pkg", Vulnerabilities: [vuln("lodash"; "CVE-0000-0031")]},
        {Class: "lang-pkgs", Type: "gomod", Vulnerabilities: [vuln("golang.org/x/crypto"; "CVE-0000-0032")]}]
      else [] end)
    + (if $k | index("secret") then [{Class: "secret",
        Secrets: [{RuleID: "aws-access-key-id", Severity: "CRITICAL"}]}] else [] end))}' > "${output}"
EOF

    cat > "${TEST_ROOT}/bin/oras" << EOF
#!/bin/bash
set -euo pipefail
echo "oras \$*" >> "\${CALLS}"
case "\$1" in
  resolve)
    stored="\${REGISTRY_DIR}/\${2//\//_}"
    version="\${TEST_VERSION:-0.62.0}"
    if [[ "\$2" == *:\${version}-patched.* && -n "\${ORAS_WRONG_DIGEST:-}" ]]; then
      echo "sha256:cccc"
    elif [[ -f "\${stored}" ]]; then
      cat "\${stored}"
    elif [[ "\$2" == *:\${version} ]]; then
      echo "${SOURCE_DIGEST}"
    else
      echo "not found" >&2; exit 1
    fi
    ;;
  manifest) echo '{"mediaType":"application/vnd.oci.image.index.v1+json"}' ;;
  repo)
    [[ -z "\${ORAS_TAGS_ERROR:-}" ]] || { echo "unauthorized" >&2; exit 1; }
    # The release tag, ORAS_TAGS, and every tag pushed to the fake registry.
    repository="\${3//\//_}"
    {
      echo "\${TEST_VERSION:-0.62.0}"
      [[ -z "\${ORAS_TAGS:-}" ]] || printf '%b\\n' "\${ORAS_TAGS}"
      find "\${REGISTRY_DIR}" -name "\${repository}:*" -exec basename {} \\; | sed 's/^.*://'
    } | sort -u
    ;;
  cp)
    layout="\${3%%:*}"
    jq -r '.manifests[0].digest' "\${layout}/index.json" > "\${PUSHED_DIGEST_FILE}"
    digest="\$(cat "\${PUSHED_DIGEST_FILE}")"
    [[ -f "\${layout}/blobs/sha256/\${digest#sha256:}" ]] || exit 4
    echo "\${digest}" > "\${REGISTRY_DIR}/\${4//\//_}"
    ;;
esac
EOF
    # docker buildx imagetools inspect <ref> --format ... prints the descriptor.
    cat > "${TEST_ROOT}/bin/docker" << 'EOF'
#!/bin/bash
set -euo pipefail
echo "docker $*" >> "${CALLS}"
ref="$4"
digest="$(cat "${REGISTRY_DIR}/${ref//\//_}" 2> /dev/null)" || { echo "not found" >&2; exit 1; }
printf '{"digest":"%s"}\n' "${digest}"
EOF
    # gh api repos/<repo>/releases/tags/<tag>; GH_RELEASE picks the response.
    cat > "${TEST_ROOT}/bin/gh" << 'EOF'
#!/bin/bash
set -euo pipefail
echo "gh $*" >> "${CALLS}"
# gh release download <tag> --repo <repo> --pattern <asset> --output <file>
# serves the release's image locks from RELEASE_ASSETS.
if [[ "$1 $2" == "release download" ]]; then
  [[ -f "${RELEASE_ASSETS}/$7" ]] || { echo "no assets match the file pattern" >&2; exit 1; }
  cp "${RELEASE_ASSETS}/$7" "$9"
  exit 0
fi
# gh api --paginate repos/radius-project/radius/actions/runs/<id>/{jobs,artifacts}
# serves jobs.json and artifacts.json, one object per line. The first
# GH_JOBS_LAGGING reads of the jobs show the upload step not started yet, as
# the jobs API can right after a job ends.
if [[ "$1 $2" == "api --paginate" && "$3" =~ ^repos/radius-project/radius/actions/runs/([0-9]+)/(jobs|artifacts)\? ]]; then
  [[ "${BASH_REMATCH[1]}" == "${RUN_ID:-}" ]] || { echo "HTTP 404: Not Found" >&2; exit 1; }
  if [[ "${BASH_REMATCH[2]}" == artifacts ]]; then
    [[ "$3" == *"/artifacts?per_page=100" && "$*" == *"--jq .artifacts[]" ]] || exit 2
    cat "${TEST_ROOT}/artifacts.json"
    exit 0
  fi
  [[ "$3" == *"/jobs?filter=latest&per_page=100" && "$*" == *"--jq .jobs[]" ]] || exit 2
  [[ -z "${GH_JOBS_ERROR:-}" ]] || { echo "HTTP 502: Bad Gateway" >&2; exit 1; }
  echo x >> "${CALLS}.jobs-reads"
  if [[ "$(wc -l < "${CALLS}.jobs-reads")" -le "${GH_JOBS_LAGGING:-0}" ]]; then
    jq -c '.steps |= map(if .name == "Upload patched layout"
      then .status = "pending" | .started_at = null | .completed_at = null | .conclusion = null else . end)' \
      "${TEST_ROOT}/jobs.json"
  else
    cat "${TEST_ROOT}/jobs.json"
  fi
  exit 0
fi
# gh attestation verify oci://<ref> ... succeeds only for refs in SIGNED_REFS.
# GH_VERIFY_ERROR="<ref>|<times>|<message>" fails that ref with the message
# the first <times> calls, or every call with "always".
if [[ "$1 $2" == "attestation verify" ]]; then
  ref="${3#oci://}"
  if [[ -n "${GH_VERIFY_ERROR:-}" && "${GH_VERIFY_ERROR%%|*}" == "${ref}" ]]; then
    times="${GH_VERIFY_ERROR#*|}"
    times="${times%%|*}"
    echo x >> "${CALLS}.verify-errors"
    if [[ "${times}" == always || "$(wc -l < "${CALLS}.verify-errors")" -le "${times}" ]]; then
      echo "${GH_VERIFY_ERROR##*|}" >&2
      exit 1
    fi
  fi
  [[ " ${SIGNED_REFS:-} " == *" ${ref} "* ]] || { echo "HTTP 404: Not Found" >&2; exit 1; }
  [[ "$*" == *"--signer-workflow radius-project/radius/.github/workflows/patch-release-images.yaml --source-ref refs/heads/main"* ]] || exit 2
  exit 0
fi
# gh api -H <accept> repos/<repo>/contents/.github/release-parity/targets.json?ref=<tag>
# serves the release's own targets: RELEASE_TARGETS, or the current targets.
# RELEASE_TARGETS_STATE=absent|error fails the lookup.
if [[ "$1 $2" == "api -H" && "$4" =~ ^repos/radius-project/radius/contents/\.github/release-parity/targets\.json\?ref=v ]]; then
  case "${RELEASE_TARGETS_STATE:-present}" in
    absent) echo 'gh: Not Found (HTTP 404)' >&2; exit 1 ;;
    error) echo 'gh: Server Error (HTTP 502)' >&2; exit 1 ;;
  esac
  cat "${RELEASE_TARGETS:-${TEST_ROOT}/targets.json}"
  exit 0
fi
case "${GH_RELEASE:-published}" in
  published) echo '{"tag_name":"v0.62.0","draft":false,"prerelease":false}' ;;
  prerelease) echo '{"tag_name":"v0.62.0","draft":false,"prerelease":true}' ;;
  draft) echo '{"tag_name":"v0.62.0","draft":true,"prerelease":false}' ;;
  absent) echo 'gh: Not Found (HTTP 404)' >&2; exit 1 ;;
  error) echo 'gh: Server Error (HTTP 502)' >&2; exit 1 ;;
esac
EOF
    chmod +x "${TEST_ROOT}/bin/"*
    export PATH="${TEST_ROOT}/bin:${PATH}"
}

# Writes a release image lock asset that records SOURCE_DIGEST for each image.
write_lock() {
    local asset="$1"
    shift
    printf '%s\n' "$@" | jq -R --arg digest "${SOURCE_DIGEST}" --arg commit "${SOURCE_COMMIT}" '{
        name: ., digest: $digest, sourceSha: $commit,
        immutableReference: ("ghcr.io/radius-project/" + . + "@" + $digest)}' |
        jq -s . > "${RELEASE_ASSETS}/${asset}"
}

# Applies a jq edit to the production image lock.
edit_lock() {
    local lock="${RELEASE_ASSETS}/production-image-digests.json"
    jq "$1" "${lock}" > "${lock}.new"
    mv "${lock}.new" "${lock}"
}

run_patch() {
    bash "${SCRIPT}" patch --version "${TEST_VERSION:-0.62.0}" --image dynamic-rp \
        --targets "${TEST_ROOT}/targets.json" --work-dir "${TEST_ROOT}/work" \
        --source-digest "${SOURCE_DIGEST}" --source-commit "${SOURCE_COMMIT}" \
        --builder radius-builder "$@"
}

run_push() {
    bash "${SCRIPT}" push --version "${TEST_VERSION:-0.62.0}" --image dynamic-rp \
        --targets "${TEST_ROOT}/targets.json" --layout "${TEST_ROOT}/work/oci" \
        --subjects-output "${TEST_ROOT}/subjects.txt"
}

run_subjects() {
    bash "${SCRIPT}" subjects --version "${TEST_VERSION:-0.62.0}" --images "${1:-bicep,dynamic-rp}" \
        --targets "${TEST_ROOT}/targets.json" --subjects-dir "${TEST_ROOT}/in" \
        --output "${TEST_ROOT}/subjects.txt" --summary-output "${PUBLISHED_SUMMARY}"
}

# Records what <image>:<tag> resolves to in the fake registry.
set_tag() {
    printf '%s\n' "$2" > "${REGISTRY_DIR}/ghcr.io_radius-project_$1:${3:-${TEST_VERSION:-0.62.0}-patched.1}"
}

# Writes a subject file as the publish job would.
write_subject() {
    mkdir -p "${TEST_ROOT}/in"
    printf '%s\n' "$2" > "${TEST_ROOT}/in/$1.txt"
}

# Stores new index content as a blob and points the layout's tag at it.
retag_layout_index() {
    local layout="${TEST_ROOT}/work/oci"
    local digest

    printf '%s' "$1" > "${TEST_ROOT}/index"
    digest="$(sha256_file "${TEST_ROOT}/index")"
    cp "${TEST_ROOT}/index" "${layout}/blobs/sha256/${digest}"
    jq --arg d "sha256:${digest}" '.manifests[0].digest = $d' \
        "${layout}/index.json" > "${TEST_ROOT}/tagged"
    mv "${TEST_ROOT}/tagged" "${layout}/index.json"
}

test_images_validates_radius_built_images() {
    setup
    local output
    output="$(bash "${SCRIPT}" images --version 0.62.0 --images " dynamic-rp , dynamic-rp" \
        --targets "${TEST_ROOT}/targets.json")" || fail_test "a valid image list must be accepted"
    [[ "${output}" == '["dynamic-rp"]' ]] || fail_test "unexpected matrix: ${output}"

    if bash "${SCRIPT}" images --version 0.62.0 --images dashboard \
        --targets "${TEST_ROOT}/targets.json" 2> /dev/null; then
        fail_test "downstream images must be rejected"
    fi
    local images
    for images in "dynamic-rp," "dynamic-rp , " ",dynamic-rp" "dynamic-rp,,bicep" "dynamic-rp,," ","; do
        if output="$(bash "${SCRIPT}" images --version 0.62.0 --images "${images}" \
            --targets "${TEST_ROOT}/targets.json" 2>&1)"; then
            fail_test "empty entries must be rejected: '${images}'"
        fi
        grep -q "has an empty entry" <<< "${output}" || fail_test "unexpected error for '${images}': ${output}"
    done
}

test_images_reads_the_digests_the_release_recorded() {
    setup
    local output
    output="$(bash "${SCRIPT}" images --version 0.62.0 --images bicep,dynamic-rp,ucpd \
        --targets "${TEST_ROOT}/targets.json" --digests-output "${TEST_ROOT}/digests.json")" ||
        fail_test "recorded digests must be read"
    [[ "${output}" == '["bicep","dynamic-rp","ucpd"]' ]] || fail_test "unexpected images: ${output}"
    local entry="{\"digest\":\"${SOURCE_DIGEST}\",\"commit\":\"${SOURCE_COMMIT}\"}"
    [[ "$(jq -c . "${TEST_ROOT}/digests.json")" == "{\"bicep\":${entry},\"dynamic-rp\":${entry},\"ucpd\":${entry}}" ]] ||
        fail_test "unexpected digests: $(cat "${TEST_ROOT}/digests.json")"
    [[ "$(grep -c "gh release download v0.62.0 --repo radius-project/radius --pattern production-image-digests.json" "${CALLS}")" == "1" ]] ||
        fail_test "each lock asset must be downloaded once"

    # Each change is expanded after its own setup, so it edits that test root.
    # shellcheck disable=SC2016
    local -a cases=(
        'missing|bicep|rm "${RELEASE_ASSETS}/bicep-image-digests.json"'
        'no entry|dynamic-rp|write_lock production-image-digests.json ucpd'
        'two entries|dynamic-rp|write_lock production-image-digests.json dynamic-rp dynamic-rp'
        'bad digest|dynamic-rp|edit_lock '"'"'.[0].digest = "sha256:abc" | .[0].immutableReference = "ghcr.io/radius-project/dynamic-rp@sha256:abc"'"'"
        'other repository|dynamic-rp|edit_lock '"'"'.[0].immutableReference |= sub("radius-project"; "evil")'"'"
    )
    local entry name image change
    for entry in "${cases[@]}"; do
        IFS='|' read -r name image change <<< "${entry}"
        setup
        eval "${change}"
        if bash "${SCRIPT}" images --version 0.62.0 --images "${image}" \
            --targets "${TEST_ROOT}/targets.json" > /dev/null 2>&1; then
            fail_test "a lock with ${name} must fail selection"
        fi
    done
}

test_patch_requires_the_recorded_source_digest() {
    setup
    local output
    if output="$(bash "${SCRIPT}" patch --version 0.62.0 --image dynamic-rp \
        --targets "${TEST_ROOT}/targets.json" --work-dir "${TEST_ROOT}/work" \
        --source-digest "sha256:$(printf 'b%.0s' {1..64})" 2>&1)"; then
        fail_test "a retagged release image must fail the run"
    fi
    grep -q "may have been retagged" <<< "${output}" || fail_test "a retag must be named: ${output}"
    if grep -q "^trivy\|^copa" "${CALLS}"; then
        fail_test "no scan or patch may run on a retagged image"
    fi

    # After the tag check, every read uses the lock's immutableReference and
    # never the tag, so a tag moved after validation is never read.
    setup
    run_patch > /dev/null || fail_test "patching the recorded digest must succeed"
    local reference="ghcr.io/radius-project/dynamic-rp@${SOURCE_DIGEST}"
    if [[ "$(grep -c "ghcr.io/radius-project/dynamic-rp:0.62.0" "${CALLS}")" != "1" ]] ||
        ! grep -qx "oras resolve ghcr.io/radius-project/dynamic-rp:0.62.0" "${CALLS}"; then
        fail_test "only the tag check may read the release tag: $(cat "${CALLS}")"
    fi
    grep -qx "oras manifest fetch --descriptor ${reference}" "${CALLS}" ||
        fail_test "the index must be read by digest"
    [[ "$(grep -c "^trivy image .*--image-src remote .* ${reference}$" "${CALLS}")" == "3" ]] ||
        fail_test "every source scan must read the digest"
    grep -q "^copa .*patch --image ${reference} " "${CALLS}" || fail_test "copa must read the digest"

    setup
    if output="$(bash "${SCRIPT}" patch --version 0.62.0 --image dynamic-rp \
        --targets "${TEST_ROOT}/targets.json" --work-dir "${TEST_ROOT}/work" 2>&1)"; then
        fail_test "patch mode must require the recorded source digest"
    fi
    grep -q -- "--source-digest must be" <<< "${output}" ||
        fail_test "a missing source digest must be named: ${output}"
    if grep -q "^oras" "${CALLS}"; then
        fail_test "no registry call may run without a source digest"
    fi
}

# Writes the latest attempt of one job: its name, conclusion, the minute (as
# HH:MM) its upload step started, and the minute the job ended. With "late"
# as the fifth argument the upload step still reads in progress, as the jobs
# API can report right after the job ends.
write_job() {
    jq -nc --arg name "$1" --arg conclusion "$2" --arg start "$3" --arg end "$4" --arg late "${5:-}" '{
        id: 1, name: $name, run_attempt: 2,
        status: (if $conclusion == "running" then "in_progress" else "completed" end),
        conclusion: (if $conclusion == "running" then null else $conclusion end),
        completed_at: (if $conclusion == "running" then null else "2026-12-02T\($end):59Z" end),
        steps: [{name: "Upload patched layout",
            status: (if $late == "late" then "in_progress" else "completed" end),
            conclusion: (if $late == "late" then null else "success" end),
            started_at: "2026-12-02T\($start):00Z",
            completed_at: (if $late == "late" then null else "2026-12-02T\($end):30Z" end)}]}' \
        >> "${TEST_ROOT}/jobs.json"
}

# Writes an artifact of the run created at HH:MM.
write_artifact() {
    jq -nc --argjson id "$1" --arg name "$2" --arg at "$3" --argjson expired "${4:-false}" \
        '{id: $id, name: $name, created_at: "2026-12-02T\($at):30Z", expired: $expired}' \
        >> "${TEST_ROOT}/artifacts.json"
}

run_layout_artifact() {
    rm -f "${CALLS}.jobs-reads"
    bash "${SCRIPT}" layout-artifact --image dynamic-rp --targets "${TEST_ROOT}/targets.json" \
        --run-id "${RUN_ID}"
}

# Seeds attempt 1 and attempt 2 layouts of dynamic-rp, a bicep layout in the
# same window, and a latest patch job whose upload step ran at 10:05.
seed_layouts() {
    : > "${TEST_ROOT}/jobs.json"
    : > "${TEST_ROOT}/artifacts.json"
    write_artifact 11 patched-image-layout-dynamic-rp-1 10:01
    write_artifact 12 patched-image-layout-dynamic-rp-2 10:05
    write_artifact 13 patched-image-layout-bicep-2 10:05
    write_job "Patch bicep" success 10:05 10:05
}

test_publish_uses_only_the_latest_patch_upload() {
    setup
    local output
    seed_layouts
    write_job "Patch dynamic-rp" success 10:05 10:05
    output="$(run_layout_artifact)" || fail_test "the latest successful upload must be found"
    [[ "${output}" == "12" ]] || fail_test "unexpected layout: ${output}"

    # The jobs API can report the job finished before its upload step.
    seed_layouts
    write_job "Patch dynamic-rp" success 10:05 10:05 late
    output="$(run_layout_artifact)" || fail_test "an upload step that reads late must still publish"
    [[ "${output}" == "12" ]] || fail_test "unexpected layout for a late step: ${output}"

    # A partial rerun copies a job it didn't redo with its original step times.
    seed_layouts
    write_job "Patch dynamic-rp" success 10:01 10:01
    output="$(run_layout_artifact)" || fail_test "a copied patch job must still publish its upload"
    [[ "${output}" == "11" ]] || fail_test "a copied job must use its own upload: ${output}"

    local -a failing=(
        "failure 10:05 10:05|a failed rescan after an earlier upload"
        "cancelled 10:05 10:05|a cancelled rerun"
        "running 10:05 10:05|a rerun still in progress"
        "success 10:03 10:03|an upload step with no layout in its window"
        "success 10:00 10:06|an upload step whose window holds two layouts"
    )
    local entry spec reason conclusion start end
    for entry in "${failing[@]}"; do
        IFS='|' read -r spec reason <<< "${entry}"
        read -r conclusion start end <<< "${spec}"
        seed_layouts
        write_job "Patch dynamic-rp" "${conclusion}" "${start}" "${end}"
        if run_layout_artifact > /dev/null 2>&1; then
            fail_test "publish must refuse ${reason}"
        fi
    done

    seed_layouts
    if run_layout_artifact > /dev/null 2>&1; then
        fail_test "publish must refuse a run with no patch job for the image"
    fi
    seed_layouts
    write_job "Patch dynamic-rp" success 10:05 10:05
    write_job "Patch dynamic-rp" success 10:05 10:05
    if run_layout_artifact > /dev/null 2>&1; then
        fail_test "publish must refuse two latest patch jobs for the image"
    fi
    seed_layouts
    : > "${TEST_ROOT}/artifacts.json"
    write_artifact 12 patched-image-layout-dynamic-rp-2 10:05 true
    write_job "Patch dynamic-rp" success 10:05 10:05
    if run_layout_artifact > /dev/null 2>&1; then
        fail_test "publish must refuse an expired layout"
    fi
}

# Right after a patch job ends, the jobs API can report it successful while its
# upload step has no start time yet, as in a real run where publish read the
# jobs 12 seconds after the slowest patch job ended. Publish reads the API
# again instead of failing at once.
test_publish_waits_for_the_upload_step_start_time() {
    setup
    local output
    seed_layouts
    write_job "Patch dynamic-rp" success 10:05 10:05
    output="$(GH_JOBS_LAGGING=2 run_layout_artifact 2> "${TEST_ROOT}/err")" ||
        fail_test "an upload step that gets its start time on a later read must publish: $(cat "${TEST_ROOT}/err")"
    [[ "${output}" == "12" ]] || fail_test "unexpected layout after waiting: ${output}"
    [[ "$(wc -l < "${CALLS}.jobs-reads" | tr -d ' ')" == "3" ]] || fail_test "the jobs must be read until the step has a start time"
    [[ "$(grep -c "checking again in 0s" "${TEST_ROOT}/err")" == "2" ]] || fail_test "each wait must be logged: $(cat "${TEST_ROOT}/err")"

    # Every try still lagging fails with a message that says what to do.
    if output="$(GH_JOBS_LAGGING=99 LAYOUT_TRIES=4 run_layout_artifact 2>&1)"; then
        fail_test "publish must fail when the step never gets a start time"
    fi
    [[ "$(wc -l < "${CALLS}.jobs-reads" | tr -d ' ')" == "4" ]] || fail_test "publish must read the jobs LAYOUT_TRIES times"
    grep -q "after 4 tries, the jobs API still doesn't show when the upload step of Patch dynamic-rp started; rerun this failed job" <<< "${output}" ||
        fail_test "the lasting lag must be explained: ${output}"
    [[ "$(grep -c "checking again" <<< "${output}")" == "3" ]] || fail_test "there is no wait after the last try: ${output}"

    # A failed patch job is final; publish doesn't wait for it.
    seed_layouts
    write_job "Patch dynamic-rp" failure 10:05 10:05
    if output="$(GH_JOBS_LAGGING=99 run_layout_artifact 2>&1)"; then
        fail_test "publish must refuse a failed patch job"
    fi
    [[ "$(wc -l < "${CALLS}.jobs-reads" | tr -d ' ')" == "1" ]] || fail_test "a failed patch job must not be waited for"
    grep -q "did not succeed (failure)" <<< "${output}" || fail_test "unexpected error: ${output}"

    # A jobs API error fails at once rather than being read as a lag.
    seed_layouts
    write_job "Patch dynamic-rp" success 10:05 10:05
    if output="$(GH_JOBS_ERROR=true run_layout_artifact 2>&1)"; then
        fail_test "a jobs API error must fail publish"
    fi
    grep -q "could not list the jobs of run 4242" <<< "${output}" || fail_test "unexpected error: ${output}"
    if bash "${SCRIPT}" layout-artifact --image dynamic-rp --targets "${TEST_ROOT}/targets.json" \
        --run-id "1;x" > /dev/null 2>&1; then
        fail_test "an invalid run ID must be rejected"
    fi
    if LAYOUT_TRIES=0 run_layout_artifact > /dev/null 2>&1; then
        fail_test "zero tries must be rejected"
    fi
}

# The publish job must download the artifact the patch job of the attempt it
# found uploaded.
test_workflow_layout_artifact_names_match() {
    local workflow
    local upload
    local download
    workflow="$(cd "${SCRIPT_DIR}/../workflows" && pwd)/patch-release-images.yaml"
    upload="$(yq '.jobs."patch-image".steps[] | select(.name == "Upload patched layout") | .with.name' "${workflow}")"
    download="$(yq '.jobs."publish-image".steps[] | select(.name == "Download patched layout") | .with."artifact-ids"' "${workflow}")"
    # shellcheck disable=SC2016
    [[ "${upload}" == 'patched-image-layout-${{ matrix.image }}-${{ github.run_attempt }}' ]] ||
        fail_test "unexpected upload name: ${upload}"
    # shellcheck disable=SC2016
    [[ "${download}" == '${{ steps.layout.outputs.artifact-id }}' ]] ||
        fail_test "unexpected download IDs: ${download}"
    [[ "$(yq '.jobs."patch-image".steps[] | select(.name == "Upload patched layout") | has("name")' "${workflow}")" == "true" ]] ||
        fail_test "the upload step must keep the name layout-artifact looks for"
    # shellcheck disable=SC2016
    yq '.jobs."publish-image".steps[] | select(.name == "Find the patched layout") | .run' "${workflow}" |
        grep -F -- '--run-id "${RUN_ID}"' > /dev/null || fail_test "the publish job must pass its run ID"
    # shellcheck disable=SC2016
    [[ "$(yq '.jobs."publish-image".steps[] | select(.name == "Find the patched layout") | .env.RUN_ID' "${workflow}")" == '${{ github.run_id }}' ]] ||
        fail_test "the run ID must be this run's"
    [[ "$(yq '.jobs."publish-image".permissions.actions' "${workflow}")" == "read" ]] ||
        fail_test "the publish job must be able to list this run's jobs"
}

# Only a dispatch from main may push or sign, since the documented
# verification pins refs/heads/main. Patch and scan run from any ref.
test_workflow_publishes_only_from_main() {
    local workflow
    local job
    local condition
    workflow="$(cd "${SCRIPT_DIR}/../workflows" && pwd)/patch-release-images.yaml"
    for job in publish-image attest-patched-images; do
        condition="$(yq ".jobs.\"${job}\".if" "${workflow}")"
        grep -qF "github.ref == 'refs/heads/main'" <<< "${condition}" ||
            fail_test "${job} must run only for dispatches from main: ${condition}"
    done
    condition="$(yq '.jobs."patch-image".steps[] | select(.name == "Upload patched layout") | .if' "${workflow}")"
    grep -qF "github.ref == 'refs/heads/main'" <<< "${condition}" ||
        fail_test "the layout must be uploaded only for dispatches from main: ${condition}"
    for job in select-images patch-image; do
        [[ "$(yq ".jobs.\"${job}\".if // \"\"" "${workflow}")" != *"github.ref"* ]] ||
            fail_test "${job} must still run from any ref"
    done
    [[ "$(yq '[.jobs[] | select(.permissions.packages == "write" or .permissions."id-token" == "write")] | length' "${workflow}")" == "2" ]] ||
        fail_test "only the publish and attest jobs may push or sign"
}

# A cancelled run must not start or continue a push or a signing. GitHub
# keeps running a job whose condition is always() after a cancel, while
# !cancelled() is false then and still true when a sibling scan failed.
test_workflow_stops_publishing_on_cancel() {
    local workflow
    local job
    local condition
    workflow="$(cd "${SCRIPT_DIR}/../workflows" && pwd)/patch-release-images.yaml"
    for job in publish-image attest-patched-images; do
        condition="$(yq ".jobs.\"${job}\".if" "${workflow}")"
        [[ "${condition}" == '!cancelled() &&'* ]] ||
            fail_test "${job} must start with !cancelled(): ${condition}"
    done
    ! grep -q 'always()' <(yq '.. | select(tag == "!!str")' "${workflow}") ||
        fail_test "no job or step may use always()"
}

# The install instructions reach the job summary only in a step after
# actions/attest, which runs only if signing succeeded.
test_workflow_shows_install_commands_only_after_signing() {
    local workflow
    local steps
    local condition
    workflow="$(cd "${SCRIPT_DIR}/../workflows" && pwd)/patch-release-images.yaml"
    steps="$(yq '.jobs."attest-patched-images".steps[].name' "${workflow}")"
    [[ "$(tail -2 <<< "${steps}")" == "Attest patched image provenance
Write install instructions" ]] || fail_test "install instructions must come right after signing: ${steps}"
    condition="$(yq '.jobs."attest-patched-images".steps[] | select(.name == "Write install instructions") | .if' "${workflow}")"
    [[ "${condition}" == "steps.subjects.outputs.found == 'true'" ]] ||
        fail_test "install instructions must run only when signing ran and succeeded: ${condition}"
    # shellcheck disable=SC2016
    [[ "$(yq '.jobs."attest-patched-images".steps[] | select(.name == "Write install instructions") | .run' "${workflow}")" == 'cat "${RUNNER_TEMP}/published.md" >> "${GITHUB_STEP_SUMMARY}"' ]] ||
        fail_test "the install instructions step must append the summary file"
    # shellcheck disable=SC2016
    yq '.jobs."attest-patched-images".steps[] | select(.name == "Prepare attestation subjects") | .run' "${workflow}" |
        grep -F -- '--summary-output "${RUNNER_TEMP}/published.md"' > /dev/null ||
        fail_test "subjects mode must write the summary file the later step reads"
    # shellcheck disable=SC2016
    if [[ "$(yq '.jobs."attest-patched-images".steps[] | select(.name == "Prepare attestation subjects") | .env.GO_PATCHING' "${workflow}")" != '${{ inputs.go-patching }}' ]] ||
        ! yq '.jobs."attest-patched-images".steps[] | select(.name == "Prepare attestation subjects") | .run' "${workflow}" |
        grep -F -- '--go-patching "${GO_PATCHING}"' > /dev/null; then
        fail_test "the summary must know whether this run patched Go"
    fi
}

# Runs for one version are serialized, so two dispatches can't both pick the
# same free round and push over each other. A queued run waits for the
# running one instead of cancelling it.
test_workflow_serializes_runs_per_version() {
    local workflow
    workflow="$(cd "${SCRIPT_DIR}/../workflows" && pwd)/patch-release-images.yaml"
    # shellcheck disable=SC2016
    [[ "$(yq '.concurrency.group' "${workflow}")" == 'patch-release-images-${{ inputs.version }}' ]] ||
        fail_test "runs must be grouped by version: $(yq '.concurrency' "${workflow}")"
    [[ "$(yq '.concurrency."cancel-in-progress"' "${workflow}")" == "false" ]] ||
        fail_test "a new run must not cancel one that is publishing"
    [[ "$(yq '[.jobs[] | select(has("concurrency"))] | length' "${workflow}")" == "0" ]] ||
        fail_test "a job-level concurrency group would replace the per-version one"
}

# Go mode rebuilds from the commit the release recorded, never from the tag,
# which a writer can move while the image digest stays the same.
test_go_patching_requires_the_recorded_commit() {
    setup
    local commit
    local output
    for commit in "" "v0.62.0" "${SOURCE_COMMIT:0:12}" "${SOURCE_COMMIT}0" "CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC"; do
        rm -rf "${TEST_ROOT}/work"
        if output="$(bash "${SCRIPT}" patch --version 0.62.0 --image dynamic-rp \
            --targets "${TEST_ROOT}/targets.json" --source-digest "${SOURCE_DIGEST}" \
            --source-commit "${commit}" --work-dir "${TEST_ROOT}/work" --go-patching true 2>&1)"; then
            fail_test "Go patching must refuse source commit '${commit}'"
        fi
        grep -q "Go patching needs --source-commit" <<< "${output}" ||
            fail_test "a bad source commit must be named: ${output}"
    done
    [[ ! -s "${CALLS}" ]] || fail_test "no tool may run without a source commit"

    # OS-only patching needs no commit, whether the flag is omitted or empty.
    local -a commit_args
    for commit in omitted ""; do
        commit_args=(--source-commit "${commit}")
        [[ "${commit}" != omitted ]] || commit_args=()
        rm -rf "${TEST_ROOT}/work"
        bash "${SCRIPT}" patch --version 0.62.0 --image dynamic-rp \
            --targets "${TEST_ROOT}/targets.json" --source-digest "${SOURCE_DIGEST}" \
            --work-dir "${TEST_ROOT}/work" ${commit_args[@]+"${commit_args[@]}"} > /dev/null ||
            fail_test "OS-only patching must not need a source commit (${commit:-empty})"
        [[ -f "${TEST_ROOT}/work/oci/index.json" ]] || fail_test "OS-only patching must write a layout"
        if output="$(bash "${SCRIPT}" patch --version 0.62.0 --image dynamic-rp \
            --targets "${TEST_ROOT}/targets.json" --source-digest "${SOURCE_DIGEST}" \
            --work-dir "${TEST_ROOT}/go-work" --go-patching true ${commit_args[@]+"${commit_args[@]}"} 2>&1)"; then
            fail_test "Go patching must refuse a missing commit (${commit:-empty})"
        fi
        grep -q "Go patching needs --source-commit" <<< "${output}" ||
            fail_test "a missing commit must be named: ${output}"
    done

    # A lock without a usable commit records an empty one.
    setup
    jq '.[0].sourceSha = "v0.62.0"' "${RELEASE_ASSETS}/production-image-digests.json" > "${TEST_ROOT}/l"
    mv "${TEST_ROOT}/l" "${RELEASE_ASSETS}/production-image-digests.json"
    bash "${SCRIPT}" images --version 0.62.0 --images dynamic-rp --targets "${TEST_ROOT}/targets.json" \
        --digests-output "${TEST_ROOT}/digests.json" > /dev/null || fail_test "selection must not need a commit"
    [[ "$(jq -r '."dynamic-rp".commit' "${TEST_ROOT}/digests.json")" == "" ]] ||
        fail_test "a tag in sourceSha must not be used as a commit"
}

# The documented clear command must be exactly what the run summary prints.
test_docs_commands_match_summary() {
    local docs
    local printed
    docs="$(cd "${SCRIPT_DIR}/../.." && pwd)/docs/contributing/contributing-releases/README.md"
    printed="$(bash -c "source <(sed -n '/^readonly CLEAR_FILTER=/p;/^clear_tags_command() {/,/^}/p' '${SCRIPT}'); clear_tags_command")"
    [[ "$(grep -A2 '^target=X\.Y\.Z$' "${docs}")" == "${printed}" ]] ||
        fail_test "the documented clear command differs from the run summary"
    printed="$(bash -c "source <(sed -n '/^check_images_command() {/,/^}/p' '${SCRIPT}'); check_images_command")"
    [[ "$(grep -A1 '^kubectl get pods -n radius-system' "${docs}")" == "${printed}" ]] ||
        fail_test "the documented image check differs from the run summary"
}

test_images_requires_a_published_release() {
    setup
    local state
    for state in published prerelease; do
        GH_RELEASE="${state}" bash "${SCRIPT}" images --version 0.62.0 --images dynamic-rp \
            --targets "${TEST_ROOT}/targets.json" > /dev/null ||
            fail_test "a ${state} release must be accepted"
    done
    grep -q "gh api repos/radius-project/radius/releases/tags/v0.62.0" "${CALLS}" ||
        fail_test "the release must be looked up by its tag"
    for state in draft absent error; do
        if GH_RELEASE="${state}" bash "${SCRIPT}" images --version 0.62.0 --images dynamic-rp \
            --targets "${TEST_ROOT}/targets.json" > /dev/null 2>&1; then
            fail_test "a ${state} release lookup must fail"
        fi
    done
    if bash "${SCRIPT}" images --images dynamic-rp \
        --targets "${TEST_ROOT}/targets.json" > /dev/null 2>&1; then
        fail_test "images mode must require a version"
    fi
}

test_patch_never_deletes_an_existing_work_dir() {
    setup
    mkdir -p "${TEST_ROOT}/work"
    echo keep > "${TEST_ROOT}/work/sentinel"
    if run_patch > /dev/null 2>&1; then
        fail_test "a nonempty work dir must be refused"
    fi
    [[ "$(cat "${TEST_ROOT}/work/sentinel")" == "keep" ]] || fail_test "the sentinel file must survive"
    [[ ! -s "${CALLS}" ]] || fail_test "no tool may run for a refused work dir"

    rm "${TEST_ROOT}/work/sentinel"
    run_patch > /dev/null || fail_test "an empty work dir must be accepted"
}

test_patch_fails_when_storing_the_index_fails() {
    setup
    export COPA_BREAK_BLOBS=true
    local output
    if output="$(run_patch 2>&1)"; then
        fail_test "a failed index copy must fail patch mode"
    fi
    if grep -q "index digest" <<< "${output}"; then
        fail_test "a failed index copy must not report a digest"
    fi
}

test_push_fails_without_an_image_registry() {
    setup
    run_patch > /dev/null
    jq 'del(.imageRegistry)' "${TEST_ROOT}/targets.json" > "${TEST_ROOT}/t" && mv "${TEST_ROOT}/t" "${TEST_ROOT}/targets.json"
    if run_push > /dev/null 2>&1; then
        fail_test "push must fail when the targets file has no imageRegistry"
    fi
    if grep -q "oras cp" "${CALLS}"; then
        fail_test "nothing may be pushed without a registry"
    fi
}

test_release_candidates_are_patched_end_to_end() {
    setup
    export TEST_VERSION="0.62.0-rc.1"
    local output
    output="$(GH_RELEASE=prerelease bash "${SCRIPT}" images --version 0.62.0-rc.1 --images dynamic-rp \
        --targets "${TEST_ROOT}/targets.json")" || fail_test "a published RC must pass selection"
    [[ "${output}" == '["dynamic-rp"]' ]] || fail_test "unexpected RC selection: ${output}"
    grep -q "gh api repos/radius-project/radius/releases/tags/v0.62.0-rc.1$" "${CALLS}" ||
        fail_test "the RC release must be looked up by its tag"
    if GH_RELEASE=draft bash "${SCRIPT}" images --version 0.62.0-rc.1 --images dynamic-rp \
        --targets "${TEST_ROOT}/targets.json" > /dev/null 2>&1; then
        fail_test "a draft RC must be rejected"
    fi

    export ORAS_TAGS='0.62.0-rc.1-patched.1\n0.62.0-rc.10-patched.5\n0.62.0-patched.9'
    set_tag dynamic-rp "sha256:$(printf '1%.0s' {1..64})" 0.62.0-rc.1-patched.1
    run_patch > /dev/null
    run_push > /dev/null
    grep -q "oras cp .* ghcr.io/radius-project/dynamic-rp:0.62.0-rc.1-patched.2$" "${CALLS}" ||
        fail_test "an RC round must follow only that RC's rounds"

    local digest
    digest="$(cat "${REGISTRY_DIR}/ghcr.io_radius-project_dynamic-rp:0.62.0-rc.1-patched.2")"
    mkdir -p "${TEST_ROOT}/in"
    cp "${TEST_ROOT}/subjects.txt" "${TEST_ROOT}/in/dynamic-rp.txt"
    : > "${PUBLISHED_SUMMARY}"
    run_subjects dynamic-rp > /dev/null || fail_test "subjects must accept an RC round tag"
    grep -qxF "helm pull oci://ghcr.io/radius-project/helm-chart/radius --version 0.62.0-rc.1" "${PUBLISHED_SUMMARY}" ||
        fail_test "an RC install must pull the RC's exact chart"
    grep -qxF "rad install kubernetes --reinstall --chart radius-0.62.0-rc.1.tgz --set dynamicrp.tag=0.62.0-rc.1-patched.2" \
        "${PUBLISHED_SUMMARY}" || fail_test "an RC install must use the RC's chart file"
    [[ "$(cat "${TEST_ROOT}/subjects.txt")" == "${digest#sha256:}  ghcr.io/radius-project/dynamic-rp" ]] ||
        fail_test "unexpected RC subjects: $(cat "${TEST_ROOT}/subjects.txt")"

    write_subject dynamic-rp "${digest#sha256:}  ghcr.io/radius-project/dynamic-rp:0.62.0-rc.10-patched.5"
    set_tag dynamic-rp "${digest}" 0.62.0-rc.10-patched.5
    if run_subjects dynamic-rp > /dev/null 2>&1; then
        fail_test "subjects must reject a round of another RC"
    fi
}

test_patch_rejects_invalid_versions() {
    setup
    local version
    local work
    local output
    local n=0
    for version in v0.62.0 0.62 0.62.0-rc.0 0.62.0-rc.01 0.62.0-beta.1 0.62.0-rc.1-rc.2 "0.62.0;x" latest; do
        # Every other input is valid, so only the version can fail the call.
        n=$((n + 1))
        work="${TEST_ROOT}/work-${n}"
        if output="$(bash "${SCRIPT}" patch --version "${version}" --image dynamic-rp \
            --targets "${TEST_ROOT}/targets.json" --source-digest "${SOURCE_DIGEST}" \
            --work-dir "${work}" 2>&1)"; then
            fail_test "version ${version} must be rejected"
        fi
        grep -qF -- "--version must be a published release version" <<< "${output}" ||
            fail_test "version ${version} must fail the version check: ${output}"
        [[ ! -e "${work}" ]] || fail_test "nothing may be written for version ${version}"
    done
    [[ ! -s "${CALLS}" ]] || fail_test "no tool may run for an invalid version"
}

test_patch_pushes_scanned_image_and_records_subject() {
    setup
    TRIVY_FINDINGS="other secret" run_patch --go-patching true > /dev/null
    if grep -q "oras cp" "${CALLS}"; then
        fail_test "patch mode must not push"
    fi
    run_push > /dev/null

    grep -q "copa COPA_EXPERIMENTAL=1 patch --image ghcr.io/radius-project/dynamic-rp@${SOURCE_DIGEST}" "${CALLS}" ||
        fail_test "copa must patch the release index by digest"
    grep -q -- "--pkg-types os,library --library-patch-level minor --toolchain-patch-level patch --go-vcs-url https://github.com/radius-project/radius@${SOURCE_COMMIT}$" "${CALLS}" ||
        fail_test "Go patching flags missing"
    grep -q -- "--addr buildx://radius-builder" "${CALLS}" || fail_test "builder not passed"
    [[ "$(grep -c -- "--image-src remote --platform .* --scanners vuln" "${CALLS}")" == "3" ]] ||
        fail_test "expected one vulnerability-only source report per platform"
    [[ "$(grep -c -- "--input .* --scanners vuln --severity HIGH,CRITICAL --ignore-unfixed --exit-code 0 --format json" "${CALLS}")" == "3" ]] ||
        fail_test "expected one vulnerability-only gate scan per platform"
    grep -q "oras cp --from-oci-layout ${TEST_ROOT}/work/oci:0.62.0-patched ghcr.io/radius-project/dynamic-rp:0.62.0-patched.1$" "${CALLS}" ||
        fail_test "the first round must be pushed to 0.62.0-patched.1"
    if grep -q "oras cp .*dynamic-rp:0.62.0$" "${CALLS}"; then
        fail_test "the release tag must never be written"
    fi

    local digest
    digest="$(cat "${PUSHED_DIGEST_FILE}")"
    [[ "$(cat "${TEST_ROOT}/subjects.txt")" == "${digest#sha256:}  ghcr.io/radius-project/dynamic-rp:0.62.0-patched.1" ]] ||
        fail_test "unexpected subject: $(cat "${TEST_ROOT}/subjects.txt")"
}

test_patch_defaults_to_os_only() {
    setup
    run_patch > /dev/null
    grep -q "copa COPA_EXPERIMENTAL= patch" "${CALLS}" || fail_test "copa must run without experimental mode"
    if grep "^copa" "${CALLS}" | grep -- "--pkg-types" > /dev/null; then
        fail_test "Go patching flags must be omitted by default"
    fi
    [[ "$(grep -c "Go findings not patched (Go patching is off)" "${GITHUB_STEP_SUMMARY}")" == "3" ]] ||
        fail_test "expected unpatched Go findings in the job summary"
    [[ "$(grep -c "golang.org/x/net | 1.0.0 | 1.0.1 | CVE-0000-0001" "${GITHUB_STEP_SUMMARY}")" == "3" ]] ||
        fail_test "expected the Go finding rows in the job summary"
    [[ "$(grep -c "System.Text.Json | 1.0.0 | 1.0.1 | CVE-0000-0020" "${GITHUB_STEP_SUMMARY}")" == "3" ]] ||
        fail_test "expected non-Go library findings listed in the job summary"
}

test_gate_blocks_go_only_with_go_patching() {
    setup
    TRIVY_FINDINGS="go" run_patch > /dev/null || fail_test "OS-only mode must not block on Go findings"

    setup
    if TRIVY_FINDINGS="go" run_patch --go-patching true > /dev/null 2>&1; then
        fail_test "Go mode must block on Go findings"
    fi

    setup
    TRIVY_FINDINGS="other" run_patch --go-patching true > /dev/null ||
        fail_test "Go mode must not block on non-Go library findings"
    grep -q "other library findings not patched" "${GITHUB_STEP_SUMMARY}" ||
        fail_test "non-Go library findings must be listed in Go mode"
    if grep -q "Go findings not patched" "${GITHUB_STEP_SUMMARY}"; then
        fail_test "non-Go findings must not be reported as Go findings"
    fi
}

test_gate_ignores_secrets() {
    setup
    TRIVY_FINDINGS="secret" run_patch > /dev/null || fail_test "a secret-only result must pass OS-only mode"
    setup
    TRIVY_FINDINGS="secret" run_patch --go-patching true > /dev/null ||
        fail_test "a secret-only result must pass Go mode"
}

test_unusable_reports_fail_the_run() {
    local bad
    for bad in source:linux/arm64:empty source:linux/arm64:braces \
        gate:linux/arm64:empty gate:linux/arm64:braces; do
        setup
        export TRIVY_BAD_REPORT="${bad}"
        local output
        if output="$(run_patch 2>&1)"; then
            fail_test "an unusable report must fail the run (${bad})"
        fi
        grep -q "did not produce a usable Trivy report" <<< "${output}" ||
            fail_test "an unusable report must be named as such (${bad})"
        if [[ "${bad}" == source:* ]] && grep -q "^copa" "${CALLS}"; then
            fail_test "copa must not run on an unusable source report (${bad})"
        fi
        if grep -q "index digest" <<< "${output}"; then
            fail_test "an unusable report must not produce a patched image (${bad})"
        fi
    done
}

# copa starts a manager for every language in its report, so it must only see
# OS results, plus Go results in Go mode, while the summary still lists the rest.
test_copa_receives_only_patched_languages() {
    setup
    export TRIVY_SOURCE_FINDINGS="os go other languages secret"
    run_patch > /dev/null
    [[ "$(cat "${CALLS}.copa-types")" == "os-pkgs:alpine" ]] ||
        fail_test "OS-only copa must see only OS results: $(cat "${CALLS}.copa-types")"
    [[ "$(jq -r '.Results[] | select(.Class != "secret") | .Type' "${TEST_ROOT}/work/reports/linux-amd64.json" |
        sort | tr '\n' ' ')" == \
        "alpine dotnet-core gobinary gomod node-pkg python-pkg " ]] ||
        fail_test "the full source report must keep every language"

    setup
    export TRIVY_SOURCE_FINDINGS="os go other languages secret"
    TRIVY_FINDINGS="other" run_patch --go-patching true > /dev/null
    [[ "$(cat "${CALLS}.copa-types" | tr '\n' ' ')" == "lang-pkgs:gobinary lang-pkgs:gomod os-pkgs:alpine " ]] ||
        fail_test "Go-mode copa must see only OS and Go results: $(cat "${CALLS}.copa-types")"
    grep -q "System.Text.Json | 1.0.0 | 1.0.1 | CVE-0000-0020" "${GITHUB_STEP_SUMMARY}" ||
        fail_test "the .NET finding must still be listed as not patched"

    # A platform whose source report has no Results still reaches copa.
    setup
    export TRIVY_NO_RESULTS="linux/arm64"
    TRIVY_FINDINGS="" run_patch --go-patching true > /dev/null || fail_test "a report without Results must not fail the run"
    [[ "$(jq -c '.Results' "${TEST_ROOT}/work/copa-reports/linux-arm64.json")" == "[]" ]] ||
        fail_test "a report without Results must reach copa with no results"
}

test_scan_error_is_not_reported_as_a_finding() {
    setup
    export TRIVY_FINDINGS=""
    export TRIVY_ERROR_PLATFORM="linux/arm64"
    local output
    if output="$(run_patch 2>&1)"; then
        fail_test "a trivy error must block the image"
    fi
    grep -q "trivy could not scan dynamic-rp on linux/arm64" <<< "${output}" ||
        fail_test "a trivy error must be reported as a scan error"
    if grep -q "still has fixable" <<< "${output}"; then
        fail_test "a trivy error must not be reported as a finding"
    fi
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

test_patch_fails_on_an_attestation_descriptor_with_a_runnable_platform() {
    setup
    export COPA_ANNOTATED_ARCH="s390x"
    if run_patch > /dev/null 2>&1; then
        fail_test "an annotated linux/s390x descriptor must fail the run"
    fi
    if grep -q -- "--input" "${CALLS}"; then
        fail_test "no platform may be scanned before the platform check passes"
    fi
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

test_push_rejects_tampered_layouts() {
    setup
    run_patch > /dev/null
    local layout="${TEST_ROOT}/work/oci"
    local original
    local digest
    local platforms='[{"platform":{"os":"linux","architecture":"amd64"}},
        {"platform":{"os":"linux","architecture":"arm64"}},
        {"platform":{"os":"linux","architecture":"arm","variant":"v7"}}]'
    original="$(cat "${layout}/index.json")"
    digest="$(jq -r '.manifests[0].digest' <<< "${original}")"

    cp "${layout}/blobs/sha256/${digest#sha256:}" "${TEST_ROOT}/good-index"
    jq '.annotations = {"changed": "true"}' "${TEST_ROOT}/good-index" > "${layout}/blobs/sha256/${digest#sha256:}"
    if run_push > /dev/null 2>&1; then
        fail_test "push must reject an index blob that does not match its digest"
    fi
    cp "${TEST_ROOT}/good-index" "${layout}/blobs/sha256/${digest#sha256:}"

    retag_layout_index "$(jq -c '{manifests: .[:2]}' <<< "${platforms}")"
    if run_push > /dev/null 2>&1; then
        fail_test "push must reject an index with a missing platform"
    fi

    retag_layout_index "$(jq -c '{manifests: (. + [{"platform":{"os":"linux","architecture":"s390x"}}])}' \
        <<< "${platforms}")"
    if run_push > /dev/null 2>&1; then
        fail_test "push must reject an index with an extra platform"
    fi

    retag_layout_index "$(jq -c '{manifests: (. + [{"platform":{"os":"linux","architecture":"s390x"},
        "annotations":{"vnd.docker.reference.type":"attestation-manifest"}}])}' <<< "${platforms}")"
    if run_push > /dev/null 2>&1; then
        fail_test "push must reject an attestation descriptor with a runnable platform"
    fi

    jq '.manifests[0].annotations["org.opencontainers.image.ref.name"] = "0.62.0"' \
        <<< "${original}" > "${layout}/index.json"
    if run_push > /dev/null 2>&1; then
        fail_test "push must reject a layout tagged for the release tag"
    fi

    jq '.manifests += .manifests' <<< "${original}" > "${layout}/index.json"
    if run_push > /dev/null 2>&1; then
        fail_test "push must reject a layout with more than one index"
    fi
    if grep -q "oras cp" "${CALLS}"; then
        fail_test "a tampered layout must not be pushed"
    fi

    printf '%s\n' "${original}" > "${layout}/index.json"
    run_push > /dev/null || fail_test "the untouched layout must still push"
}

test_subjects_summary_explains_the_argocd_plugin_rollout() {
    setup
    local digest
    local image
    digest="sha256:$(printf 'b%.0s' {1..64})"
    image="ghcr.io/radius-project/argocd-plugin:0.62.0-patched.1@${digest}"
    set_tag argocd-plugin "${digest}"
    set_tag bicep "${digest}"
    write_subject argocd-plugin "${digest#sha256:}  ghcr.io/radius-project/argocd-plugin:0.62.0-patched.1"
    write_subject bicep "${digest#sha256:}  ghcr.io/radius-project/bicep:0.62.0-patched.1"
    run_subjects argocd-plugin,bicep > /dev/null
    grep -qxF "${image}" "${PUBLISHED_SUMMARY}" ||
        fail_test "the summary must give the patched plugin image by tag and digest"
    grep -qF "Don't use --set repoServer.extraContainers[0].image=..." "${PUBLISHED_SUMMARY}" ||
        fail_test "the summary must warn that --set replaces the sidecar list item"
    grep -qF "kubectl -n argocd set image deployment/argocd-repo-server radius-bicep=${image}" "${PUBLISHED_SUMMARY}" ||
        fail_test "the summary must give the manifest install command"
    grep -qF "stay pinned to the original release image" "${PUBLISHED_SUMMARY}" ||
        fail_test "the summary must say the release install files stay pinned"
    grep -qxF "rad install kubernetes --reinstall --chart radius-0.62.0.tgz --set bicep.tag=0.62.0-patched.1" "${PUBLISHED_SUMMARY}" ||
        fail_test "the plugin must not get a chart --set"
    if grep -q "No chart key is known" "${PUBLISHED_SUMMARY}"; then
        fail_test "the plugin must not fall back to the generic unmapped message"
    fi
}

test_push_replaces_a_prefilled_subject_file() {
    setup
    run_patch > /dev/null
    printf '%s  ghcr.io/evil/image\n' "$(printf 'e%.0s' {1..64})" > "${TEST_ROOT}/subjects.txt"
    run_push > /dev/null
    [[ "$(wc -l < "${TEST_ROOT}/subjects.txt" | tr -d ' ')" == "1" ]] ||
        fail_test "push must replace, not append to, the subject file"
    if grep -q evil "${TEST_ROOT}/subjects.txt"; then
        fail_test "a prefilled subject must not survive"
    fi
}

test_subjects_keeps_only_verified_pushed_images() {
    setup
    local digest
    digest="$(printf 'a%.0s' {1..64})"
    set_tag dynamic-rp "sha256:${digest}" 0.62.0-patched.2
    set_tag bicep "sha256:${digest}"
    write_subject dynamic-rp "${digest}  ghcr.io/radius-project/dynamic-rp:0.62.0-patched.2"
    write_subject bicep "${digest}  ghcr.io/radius-project/bicep:0.62.0-patched.1"
    run_subjects > /dev/null
    [[ "$(cat "${TEST_ROOT}/subjects.txt")" == "${digest}  ghcr.io/radius-project/bicep
${digest}  ghcr.io/radius-project/dynamic-rp" ]] ||
        fail_test "unexpected subjects: $(cat "${TEST_ROOT}/subjects.txt")"
    grep -qxF "rad install kubernetes --reinstall --chart radius-0.62.0.tgz --set bicep.tag=0.62.0-patched.1 --set dynamicrp.tag=0.62.0-patched.2" \
        "${PUBLISHED_SUMMARY}" || fail_test "the summary must give the install command for the published images"
    grep -qxF "helm pull oci://ghcr.io/radius-project/helm-chart/radius --version 0.62.0" "${PUBLISHED_SUMMARY}" ||
        fail_test "the summary must pull this release's exact chart"
    grep -q "If you mirror Radius images, copy these tags into your registry first. Set each <key>.image to the mirror repository without a tag" \
        "${PUBLISHED_SUMMARY}" || fail_test "the summary must say to use a tagless mirror image"
    grep -q "If the cluster has preupgrade.enabled=true, add --set preupgrade.checks.version=false to the install command." \
        "${PUBLISHED_SUMMARY}" || fail_test "the summary must explain the pre-upgrade version check"
    grep -qxF "helm get hooks radius -n radius-system | grep 'image:'" "${PUBLISHED_SUMMARY}" ||
        fail_test "the summary must show how to check the hook images"
    check_clear_command
    grep -qxF "| dynamic-rp | 0.62.0-patched.2 | sha256:${digest} |" "${PUBLISHED_SUMMARY}" ||
        fail_test "the summary must list each published image, tag and digest"
    [[ ! -s "${GITHUB_STEP_SUMMARY}" ]] ||
        fail_test "subjects mode must not write the job summary before signing: $(cat "${GITHUB_STEP_SUMMARY}")"
    # Each round starts from the release, so the summary records its scope.
    grep -q "^Patched package types: OS packages. Each run patches the release image, not an earlier round" "${PUBLISHED_SUMMARY}" ||
        fail_test "an OS-only round must say it has no Go fixes from earlier rounds"
    bash "${SCRIPT}" subjects --version 0.62.0 --images bicep,dynamic-rp --targets "${TEST_ROOT}/targets.json" \
        --subjects-dir "${TEST_ROOT}/in" --output "${TEST_ROOT}/go-subjects.txt" \
        --summary-output "${TEST_ROOT}/go-published.md" --go-patching true > /dev/null
    grep -qxF "Patched package types: OS packages and Go modules (experimental Go patching)." "${TEST_ROOT}/go-published.md" ||
        fail_test "a Go round must say it patched Go modules"
    if bash "${SCRIPT}" subjects --version 0.62.0 --images bicep --targets "${TEST_ROOT}/targets.json" \
        --subjects-dir "${TEST_ROOT}/in" --output "${TEST_ROOT}/x.txt" \
        --summary-output "${TEST_ROOT}/x.md" --go-patching yes > /dev/null 2>&1; then
        fail_test "subjects must reject an invalid --go-patching"
    fi
    if grep -q "controlPlaneReadiness.image" "${PUBLISHED_SUMMARY}"; then
        fail_test "without a readiness override, the summary must not mention dropping it"
    fi
    run_subjects > /dev/null
    [[ "$(grep -c "^rad install kubernetes" "${PUBLISHED_SUMMARY}")" == "1" ]] ||
        fail_test "a rerun must replace the summary file, not append to it"

    : > "${PUBLISHED_SUMMARY}"

    rm -rf "${TEST_ROOT}/in"
    mkdir -p "${TEST_ROOT}/in"
    run_subjects > /dev/null
    [[ ! -s "${TEST_ROOT}/subjects.txt" ]] || fail_test "no pushed image must mean no subjects"
    if grep -q "rad install" "${PUBLISHED_SUMMARY}"; then
        fail_test "no pushed image must mean no install command"
    fi
}

# Each case is "<file name>" then the file content, then why it is rejected.
# Runs the summary's printed clear commands in the operator's shell, with helm
# stubbed to print stored values and rad stubbed to print its arguments, and
# prints what rad received, or "not run".
run_clear_command() {
    local shell="$1"
    local values="$2"
    local target="${3:-0.62.1}"
    local commands
    # shellcheck disable=SC2016
    commands="$(sed -n '/^target=X\.Y\.Z$/,/rad upgrade kubernetes --version "${target}"; fi$/p' "${PUBLISHED_SUMMARY}")"
    [[ "$(head -1 <<< "${commands}")" == "target=X.Y.Z" ]] || fail_test "the clear command must start with target=X.Y.Z"
    if [[ "${target}" != "unedited" ]]; then
        commands="target=${target}${commands#target=X.Y.Z}"
    fi
    mkdir -p "${TEST_ROOT}/operator"
    printf '%s' "${values}" > "${TEST_ROOT}/operator/values.json"
    # HELM_FAILS makes helm print the stored values and then fail.
    cat > "${TEST_ROOT}/operator/helm" << 'EOF'
#!/bin/bash
[[ "$*" == "get values radius -n radius-system -o json" ]] || exit 9
cat "$(dirname "$0")/values.json"
[[ -z "${HELM_FAILS:-}" ]] || exit 1
EOF
    cat > "${TEST_ROOT}/operator/rad" << 'EOF'
#!/bin/bash
printf '[%s]' "$@"
EOF
    chmod +x "${TEST_ROOT}/operator/helm" "${TEST_ROOT}/operator/rad"
    PATH="${TEST_ROOT}/operator:${PATH}" "${shell}" -c "${commands}" || echo "not run"
}

# Checks the printed clear commands in bash and in zsh, which doesn't split an
# unquoted variable into words.
check_clear_command() {
    local shell
    local output
    local -a shells=(bash)
    if command -v zsh > /dev/null; then
        shells+=(zsh)
    fi
    local up="[upgrade][kubernetes][--version][0.62.1]"
    for shell in "${shells[@]}"; do
        output="$(run_clear_command "${shell}" '{"bicep":{"tag":"0.61.0"},"controlPlaneReadiness":{"tag":"0.62.0-patched.2","timeoutSeconds":301},
"dynamicrp":{"tag":"0.62.0-patched.1"},"rp":{"image":"mirror.example.com/radius/applications-rp","tag":"0.63.0-rc.1-patched.12"},
"ucp":{"tag":"0.62.0-rc.5"},"controller":{"image":"mirror.example.com/radius/controller:0.62.0-patched.3","tag":"0.62.0-patched"},
"preupgrade":{"tag":"0.62.0-patched.01"},"database":{"tag":"16-alpine-patched.1"},"dashboard":{"tag":"0.62.0-patched.1"}}')"
        [[ "${output}" == "${up}[--set][rp.tag=,dynamicrp.tag=,controlPlaneReadiness.tag=]" ]] ||
            fail_test "${shell}: the clear command must clear only Radius -patched.<N> tags: ${output}"

        # A tagless mirror image with a patched tag is cleared like any other.
        output="$(run_clear_command "${shell}" '{"controller":{"image":"myregistry.example.com/radius/controller","tag":"0.62.0-patched.3"},"global":{"imageTag":"0.62.0"}}')"
        [[ "${output}" == "${up}[--set][controller.tag=]" ]] ||
            fail_test "${shell}: a mirror's patched tag must be cleared: ${output}"

        # Another chart's patched tag, such as PostgreSQL's, stays.
        output="$(run_clear_command "${shell}" '{"dynamicrp":{"tag":"0.62.0-patched.1"},"database":{"tag":"16-alpine-patched.1"}}')"
        [[ "${output}" == "${up}[--set][dynamicrp.tag=]" ]] ||
            fail_test "${shell}: database.tag must not be cleared: ${output}"

        # A ucpd-only install pins the readiness tag to the release tag.
        output="$(run_clear_command "${shell}" '{"controlPlaneReadiness":{"tag":"0.62.0"},"ucp":{"tag":"0.62.0-patched.2"},"bicep":{"tag":"0.61.0"}}')"
        [[ "${output}" == "${up}[--set][ucp.tag=,controlPlaneReadiness.tag=]" ]] ||
            fail_test "${shell}: the readiness tag set with a patched ucpd must be cleared: ${output}"

        # A readiness tag the install command didn't set stays.
        output="$(run_clear_command "${shell}" '{"controlPlaneReadiness":{"tag":"mine"},"ucp":{"tag":"0.62.0-patched.2"}}')"
        [[ "${output}" == "${up}[--set][ucp.tag=]" ]] ||
            fail_test "${shell}: a custom readiness tag must stay: ${output}"
        output="$(run_clear_command "${shell}" '{"controlPlaneReadiness":{"tag":"0.62.0"},"ucp":{"tag":"0.61.0"}}')"
        [[ "${output}" == "${up}" ]] ||
            fail_test "${shell}: a readiness tag without a patched ucp must stay: ${output}"

        output="$(run_clear_command "${shell}" '{"controlPlaneReadiness":{"tag":"mine"},"bicep":{"tag":"0.61.0"},"rp":"odd","dynamicrp":{"tag":5}}')"
        [[ "${output}" == "${up}" ]] ||
            fail_test "${shell}: with no patch pins, nothing may be cleared: ${output}"

        output="$(run_clear_command "${shell}" 'null')"
        [[ "${output}" == "${up}" ]] ||
            fail_test "${shell}: a release without stored values must still upgrade: ${output}"

        output="$(run_clear_command "${shell}" '')"
        [[ "${output}" == "not run" ]] ||
            fail_test "${shell}: a failed read of the stored values must stop the upgrade: ${output}"

        output="$(HELM_FAILS=true run_clear_command "${shell}" '{"rp":{"tag":"0.62.0-patched.1"}}')"
        [[ "${output}" == "not run" ]] ||
            fail_test "${shell}: a failed helm must stop the upgrade even after output: ${output}"
        output="$(HELM_FAILS=true run_clear_command "${shell}" '{}')"
        [[ "${output}" == "not run" ]] ||
            fail_test "${shell}: a failed helm with nothing to clear must stop the upgrade: ${output}"

        # The target goes to rad in both branches; an unedited one is passed
        # as is, and rad rejects it as an invalid version before upgrading.
        output="$(run_clear_command "${shell}" '{"rp":{"tag":"0.62.0-patched.1"}}' unedited)"
        [[ "${output}" == "[upgrade][kubernetes][--version][X.Y.Z][--set][rp.tag=]" ]] ||
            fail_test "${shell}: an unedited target must reach rad as is: ${output}"
        output="$(run_clear_command "${shell}" '{}' 0.63.0)"
        [[ "${output}" == "[upgrade][kubernetes][--version][0.63.0]" ]] ||
            fail_test "${shell}: the target must reach rad without --set: ${output}"
    done
}

test_install_command_sets_the_readiness_hook_tag() {
    setup
    local digest
    digest="$(printf 'a%.0s' {1..64})"
    set_tag ucpd "sha256:${digest}" 0.62.0-patched.2
    write_subject ucpd "${digest}  ghcr.io/radius-project/ucpd:0.62.0-patched.2"
    run_subjects "ucpd,pre-upgrade" > /dev/null
    grep -qxF "rad install kubernetes --reinstall --chart radius-0.62.0.tgz --set ucp.tag=0.62.0-patched.2 --set controlPlaneReadiness.tag=0.62.0" \
        "${PUBLISHED_SUMMARY}" || fail_test "without a patched pre-upgrade, the hook must use the release tag"
    # The command can't see a custom readiness or pre-upgrade image, so the
    # summary says when to drop the readiness override.
    local custom_note="If you set controlPlaneReadiness.image or a custom preupgrade.image, remove that --set, so the hook keeps its own tag."
    [[ "$(grep -cF "${custom_note}" "${PUBLISHED_SUMMARY}")" == "1" ]] ||
        fail_test "a readiness override must say when to drop it"

    : > "${PUBLISHED_SUMMARY}"
    set_tag pre-upgrade "sha256:${digest}" 0.62.0-patched.1
    write_subject pre-upgrade "${digest}  ghcr.io/radius-project/pre-upgrade:0.62.0-patched.1"
    run_subjects "ucpd,pre-upgrade" > /dev/null
    grep -qxF "rad install kubernetes --reinstall --chart radius-0.62.0.tgz --set preupgrade.tag=0.62.0-patched.1 --set ucp.tag=0.62.0-patched.2 --set controlPlaneReadiness.tag=0.62.0-patched.1" \
        "${PUBLISHED_SUMMARY}" || fail_test "the hook must use the patched pre-upgrade tag"

    : > "${PUBLISHED_SUMMARY}"
    rm "${TEST_ROOT}/in/ucpd.txt"
    run_subjects "ucpd,pre-upgrade" > /dev/null
    grep -qxF "rad install kubernetes --reinstall --chart radius-0.62.0.tgz --set preupgrade.tag=0.62.0-patched.1 --set controlPlaneReadiness.tag=0.62.0-patched.1" \
        "${PUBLISHED_SUMMARY}" || fail_test "a patched pre-upgrade alone must set the hook tag"

    # A later run that publishes only ucpd keeps the newest signed patched
    # pre-upgrade, skipping a newer round that was pushed but never signed.
    setup
    set_tag pre-upgrade "sha256:${digest}" 0.62.0-patched.1
    set_tag pre-upgrade "sha256:${digest}" 0.62.0-patched.3
    set_tag pre-upgrade "sha256:${digest}" 0.62.0-patched.4
    set_tag pre-upgrade "sha256:${digest}" 0.63.0-patched.9
    set_tag ucpd "sha256:${digest}" 0.62.0-patched.2
    write_subject ucpd "${digest}  ghcr.io/radius-project/ucpd:0.62.0-patched.2"
    export SIGNED_REFS="ghcr.io/radius-project/pre-upgrade:0.62.0-patched.1 ghcr.io/radius-project/pre-upgrade:0.62.0-patched.3 ghcr.io/radius-project/pre-upgrade:0.63.0-patched.9"
    run_subjects "ucpd,pre-upgrade" > /dev/null
    grep -qxF "rad install kubernetes --reinstall --chart radius-0.62.0.tgz --set ucp.tag=0.62.0-patched.2 --set controlPlaneReadiness.tag=0.62.0-patched.3" \
        "${PUBLISHED_SUMMARY}" || fail_test "a ucpd-only run must keep the newest signed patched pre-upgrade"
    grep -qF "Skipped pre-upgrade tags without this workflow's signature: 0.62.0-patched.4." "${PUBLISHED_SUMMARY}" ||
        fail_test "an unsigned newer round must be named in the summary"
    if grep -q "attestation verify oci://ghcr.io/radius-project/pre-upgrade:0.62.0-patched.1 " "${CALLS}"; then
        fail_test "rounds older than the newest signed one need no check"
    fi

    : > "${PUBLISHED_SUMMARY}"
    export SIGNED_REFS=""
    run_subjects "ucpd,pre-upgrade" > /dev/null
    grep -qxF "rad install kubernetes --reinstall --chart radius-0.62.0.tgz --set ucp.tag=0.62.0-patched.2 --set controlPlaneReadiness.tag=0.62.0" \
        "${PUBLISHED_SUMMARY}" || fail_test "with no signed round, the hook must use the release tag"
    export SIGNED_REFS="ghcr.io/radius-project/pre-upgrade:0.62.0-patched.3"

    : > "${PUBLISHED_SUMMARY}"
    ORAS_TAGS_ERROR=true run_subjects "ucpd,pre-upgrade" > /dev/null ||
        fail_test "a tag listing error must not block signing"
    grep -qxF "rad install kubernetes --reinstall --chart radius-0.62.0.tgz --set ucp.tag=0.62.0-patched.2 --set controlPlaneReadiness.tag=0.62.0" \
        "${PUBLISHED_SUMMARY}" || fail_test "a tag listing error must fall back to the release tag"
    grep -q "Could not list the pre-upgrade tags" "${PUBLISHED_SUMMARY}" ||
        fail_test "a tag listing error must be explained in the summary"

    # A signed round whose check fails with a transient error is retried, and
    # a lasting error stops the search instead of picking an older round.
    local signed_ref="ghcr.io/radius-project/pre-upgrade:0.62.0-patched.3"
    : > "${PUBLISHED_SUMMARY}"
    : > "${CALLS}"
    GH_VERIFY_ERROR="${signed_ref}|2|HTTP 503: Service Unavailable" run_subjects "ucpd,pre-upgrade" > /dev/null 2>&1 ||
        fail_test "a transient verify error must not block signing"
    grep -qxF "rad install kubernetes --reinstall --chart radius-0.62.0.tgz --set ucp.tag=0.62.0-patched.2 --set controlPlaneReadiness.tag=0.62.0-patched.3" \
        "${PUBLISHED_SUMMARY}" || fail_test "a signed round must be found after a transient error"
    [[ "$(grep -c "attestation verify oci://${signed_ref} " "${CALLS}")" == "3" ]] ||
        fail_test "a transient verify error must be retried"
    grep -qxF "Skipped pre-upgrade tags without this workflow's signature: 0.62.0-patched.4." "${PUBLISHED_SUMMARY}" ||
        fail_test "a round that couldn't be checked must not be called unsigned"

    local error
    for error in "HTTP 503: Service Unavailable" "HTTP 429: Too Many Requests" "context deadline exceeded"; do
        : > "${PUBLISHED_SUMMARY}"
        : > "${CALLS}"
        export SIGNED_REFS="ghcr.io/radius-project/pre-upgrade:0.62.0-patched.1 ${signed_ref}"
        GH_VERIFY_ERROR="${signed_ref}|always|${error}" run_subjects "ucpd,pre-upgrade" > /dev/null 2>&1 ||
            fail_test "a lasting verify error must not block signing"
        grep -qxF "rad install kubernetes --reinstall --chart radius-0.62.0.tgz --set ucp.tag=0.62.0-patched.2 --set controlPlaneReadiness.tag=0.62.0" \
            "${PUBLISHED_SUMMARY}" || fail_test "a lasting '${error}' must not pick an older round"
        grep -q "Could not list the pre-upgrade tags or check their signatures" "${PUBLISHED_SUMMARY}" ||
            fail_test "a lasting '${error}' must be explained in the summary"
        if grep -q "attestation verify oci://ghcr.io/radius-project/pre-upgrade:0.62.0-patched.1 " "${CALLS}"; then
            fail_test "after a lasting '${error}', older rounds must not be checked"
        fi
        rm -f "${CALLS}.verify-errors"
    done

    # A policy failure means the round isn't this workflow's from main.
    : > "${PUBLISHED_SUMMARY}"
    GH_VERIFY_ERROR="${signed_ref}|always|Error: verifying with issuer \"sigstore.dev\"" run_subjects "ucpd,pre-upgrade" > /dev/null 2>&1
    grep -qxF "rad install kubernetes --reinstall --chart radius-0.62.0.tgz --set ucp.tag=0.62.0-patched.2 --set controlPlaneReadiness.tag=0.62.0-patched.1" \
        "${PUBLISHED_SUMMARY}" || fail_test "a round that fails the policy must be skipped"
    grep -qF "0.62.0-patched.3" <<< "$(grep "Skipped pre-upgrade tags" "${PUBLISHED_SUMMARY}")" ||
        fail_test "a round that fails the policy must be named as unsigned"
}

test_subjects_rejects_untrusted_entries() {
    setup
    local digest
    local other
    digest="$(printf 'a%.0s' {1..64})"
    other="$(printf 'b%.0s' {1..64})"
    set_tag dynamic-rp "sha256:${digest}"
    set_tag bicep "sha256:${digest}"

    reject_subject() {
        rm -rf "${TEST_ROOT}/in"
        write_subject "$1" "$2"
        if run_subjects > /dev/null 2>&1; then
            fail_test "subjects must reject $3"
        fi
    }
    reject_subject dynamic-rp "${other}  ghcr.io/radius-project/dynamic-rp:0.62.0-patched.1" "a digest that is not the current tag"
    reject_subject dynamic-rp "${digest}  ghcr.io/radius-project/bicep:0.62.0-patched.1" "a subject for another repository"
    reject_subject dynamic-rp "${digest}  ghcr.io/evil/dynamic-rp:0.62.0-patched.1" "a subject outside the registry"
    reject_subject dynamic-rp "${digest:0:63}  ghcr.io/radius-project/dynamic-rp:0.62.0-patched.1" "a short digest"
    reject_subject dynamic-rp "${digest}  ghcr.io/radius-project/dynamic-rp:0.62.0-patched.1
${digest}  ghcr.io/radius-project/bicep:0.62.0-patched.1" "extra lines"
    reject_subject dashboard "${digest}  ghcr.io/radius-project/dashboard:0.62.0-patched.1" "an image not selected"
    set_tag dynamic-rp "sha256:${digest}" 0.62.0
    set_tag dynamic-rp "sha256:${digest}" 0.62.0-patched
    set_tag dynamic-rp "sha256:${digest}" 0.63.0-patched.1
    reject_subject dynamic-rp "${digest}  ghcr.io/radius-project/dynamic-rp:0.62.0" "the release tag"
    reject_subject dynamic-rp "${digest}  ghcr.io/radius-project/dynamic-rp:0.62.0-patched" "a tag without a round"
    reject_subject dynamic-rp "${digest}  ghcr.io/radius-project/dynamic-rp:0.63.0-patched.1" "a round of another version"
    reject_subject dynamic-rp "${digest}  ghcr.io/radius-project/dynamic-rp" "a subject without a tag"
    reject_subject controller "${digest}  ghcr.io/radius-project/controller:0.62.0-patched.1" "an image not in the targets"

    rm -rf "${TEST_ROOT}/in"
    write_subject bicep "${digest}  ghcr.io/radius-project/bicep:0.62.0-patched.1"
    touch "${TEST_ROOT}/in/notes"
    if run_subjects > /dev/null 2>&1; then
        fail_test "subjects must reject a file that is not a subject"
    fi

    rm -rf "${TEST_ROOT}/in"
    write_subject bicep "${digest}  ghcr.io/radius-project/bicep:0.62.0-patched.1"
    if run_subjects dynamic-rp > /dev/null 2>&1; then
        fail_test "subjects must reject an image not selected for this run"
    fi
}

test_push_uses_the_next_free_round() {
    setup
    run_patch > /dev/null
    export ORAS_TAGS='0.62.0-patched\n0.62.0-patched.10x\n0.62.1-patched.7\nedge'
    set_tag dynamic-rp "sha256:$(printf '1%.0s' {1..64})" 0.62.0-patched.1
    set_tag dynamic-rp "sha256:$(printf '3%.0s' {1..64})" 0.62.0-patched.3
    run_push > /dev/null
    grep -q "oras cp .* ghcr.io/radius-project/dynamic-rp:0.62.0-patched.4$" "${CALLS}" ||
        fail_test "push must use the round after the highest existing one"
    grep -q "oras repo tags ghcr.io/radius-project/dynamic-rp$" "${CALLS}" ||
        fail_test "push must list the repository's tags"
}

test_push_reuses_a_round_that_holds_the_same_digest() {
    setup
    run_patch > /dev/null
    run_push > /dev/null
    local output
    output="$(run_push)" || fail_test "a rerun of push must succeed"
    [[ "$(grep -c "oras cp" "${CALLS}")" == "1" ]] || fail_test "a rerun must not push the image again"
    grep -q "already holds" <<< "${output}" || fail_test "a rerun must say the round already holds the image"
    local digest
    digest="$(cat "${PUSHED_DIGEST_FILE}")"
    [[ "$(cat "${TEST_ROOT}/subjects.txt")" == "${digest#sha256:}  ghcr.io/radius-project/dynamic-rp:0.62.0-patched.1" ]] ||
        fail_test "a rerun must record the existing round: $(cat "${TEST_ROOT}/subjects.txt")"
}

test_push_fails_when_a_round_cannot_be_resolved() {
    setup
    run_patch > /dev/null
    export ORAS_TAGS='0.62.0-patched.1'
    if run_push > /dev/null 2>&1; then
        fail_test "a round that cannot be resolved must fail the push"
    fi
    if grep -q "oras cp" "${CALLS}"; then
        fail_test "nothing may be pushed when a round cannot be resolved"
    fi
}

test_push_fails_when_tags_cannot_be_listed() {
    setup
    run_patch > /dev/null
    export ORAS_TAGS_ERROR=true
    if run_push > /dev/null 2>&1; then
        fail_test "a tag listing error must fail the push"
    fi
    if grep -q "oras cp" "${CALLS}"; then
        fail_test "nothing may be pushed when tags cannot be listed"
    fi
}

test_images_defaults_to_every_radius_built_image() {
    setup
    local output
    output="$(bash "${SCRIPT}" images --version 0.62.0 --targets "${TEST_ROOT}/targets.json")" ||
        fail_test "no image list must mean every Radius-built image"
    [[ "${output}" == '["argocd-plugin","bicep","dynamic-rp","pre-upgrade","ucpd"]' ]] || fail_test "unexpected default images: ${output}"
    output="$(bash "${SCRIPT}" images --version 0.62.0 --images " " --targets "${TEST_ROOT}/targets.json")" ||
        fail_test "a blank image list must mean every Radius-built image"
    [[ "${output}" == '["argocd-plugin","bicep","dynamic-rp","pre-upgrade","ucpd"]' ]] || fail_test "a blank list must mean every image: ${output}"
    grep -q "gh api -H Accept: application/vnd.github.raw+json repos/radius-project/radius/contents/.github/release-parity/targets.json?ref=v0.62.0" "${CALLS}" ||
        fail_test "the default list must come from the release's own targets"
}

test_images_defaults_skip_images_the_release_did_not_declare() {
    setup
    local output
    jq 'del(.images[] | select(.name == "argocd-plugin"))' "${TEST_ROOT}/targets.json" > "${TEST_ROOT}/release-targets.json"
    rm "${RELEASE_ASSETS}/argocd-plugin-image-digests.json"
    output="$(RELEASE_TARGETS="${TEST_ROOT}/release-targets.json" bash "${SCRIPT}" images --version 0.62.0 \
        --targets "${TEST_ROOT}/targets.json")" ||
        fail_test "an image added after the release must not be patched by default"
    [[ "${output}" == '["bicep","dynamic-rp","pre-upgrade","ucpd"]' ]] || fail_test "unexpected default images: ${output}"

    # A release that predates its targets file uses the legacy inventory, which has no Argo CD plugin.
    output="$(RELEASE_TARGETS_STATE=absent bash "${SCRIPT}" images --version 0.62.0 \
        --targets "${TEST_ROOT}/targets.json")" ||
        fail_test "a release without targets must use the legacy inventory"
    [[ "${output}" == '["bicep","dynamic-rp","pre-upgrade","ucpd"]' ]] || fail_test "unexpected legacy default images: ${output}"

    if RELEASE_TARGETS_STATE=error bash "${SCRIPT}" images --version 0.62.0 \
        --targets "${TEST_ROOT}/targets.json" > /dev/null 2>&1; then
        fail_test "a failed targets lookup must not fall back to the legacy inventory"
    fi
    # The release declared the plugin, so its missing lock still fails the run.
    if bash "${SCRIPT}" images --version 0.62.0 --targets "${TEST_ROOT}/targets.json" > /dev/null 2>&1; then
        fail_test "a declared image without a lock must fail"
    fi
}

test_patch_skips_an_image_with_nothing_to_fix() {
    local findings
    for findings in "go other secret" "os-low"; do
        setup
        export TRIVY_SOURCE_FINDINGS="${findings}"
        run_patch > /dev/null || fail_test "nothing to fix must not fail the run (${findings})"
        if grep -q "^copa" "${CALLS}"; then
            fail_test "an image with nothing to fix must not be patched (${findings})"
        fi
        grep -qxF "### dynamic-rp: skipped, nothing to fix" "${GITHUB_STEP_SUMMARY}" ||
            fail_test "a skipped image must be listed in the summary (${findings})"
        if [[ "${findings}" == "go other secret" ]]; then
            [[ "$(grep -c "golang.org/x/net | 1.0.0 | 1.0.1 | CVE-0000-0001" "${GITHUB_STEP_SUMMARY}")" == "3" ]] ||
                fail_test "a skipped image must list its Go findings per platform"
            [[ "$(grep -c "System.Text.Json | 1.0.0 | 1.0.1 | CVE-0000-0020" "${GITHUB_STEP_SUMMARY}")" == "3" ]] ||
                fail_test "a skipped image must list its other library findings per platform"
        fi
        run_push > /dev/null || fail_test "push must accept a skipped image"
        if grep -q "oras cp" "${CALLS}"; then
            fail_test "a skipped image must not be pushed"
        fi
        [[ ! -e "${TEST_ROOT}/subjects.txt" ]] || fail_test "a skipped image must not record a subject"
    done

    setup
    export TRIVY_SOURCE_FINDINGS="go"
    TRIVY_FINDINGS="" run_patch --go-patching true > /dev/null
    grep -q "^copa" "${CALLS}" || fail_test "Go findings must be in scope with Go patching"

    setup
    export TRIVY_SOURCE_FINDINGS="other"
    run_patch --go-patching true > /dev/null
    grep -q "other library findings not patched" "${GITHUB_STEP_SUMMARY}" ||
        fail_test "a skipped Go-mode image must list its other library findings"
    if grep -q "Go findings not patched" "${GITHUB_STEP_SUMMARY}"; then
        fail_test "Go mode must not list Go findings as not patched"
    fi
}

# chart_key must cover every Radius-built image the chart deploys in the real
# targets file, with a key the chart's values define.
test_every_radius_built_image_has_a_chart_key() {
    local root
    local name
    local key
    local cleared
    local -a keys=()
    root="$(cd "${SCRIPT_DIR}/../.." && pwd)"
    while IFS= read -r name; do
        key="$(sed -n "s/^ *${name}) echo \\([a-z]*\\) ;;$/\\1/p" "${SCRIPT}")"
        [[ -n "${key}" ]] || fail_test "no chart key for ${name}"
        keys+=("\"${key}\"")
        grep -q "^${key}:" "${root}/deploy/Chart/values.yaml" ||
            fail_test "chart key ${key} for ${name} is not in deploy/Chart/values.yaml"
        [[ "$(sed -n "/^${key}:/,/^[a-z]/p" "${root}/deploy/Chart/values.yaml" |
            grep -c "^  image: ${name}$")" == "1" ]] ||
            fail_test "chart key ${key} does not deploy ${name}"
    done < <(jq -r '.helm.expectedImages as $chart | .images[]
        | select(.radiusBuild == true and (.name | IN($chart[]))) | .name' \
        "${root}/.github/release-parity/targets.json")
    # The clear command must clear exactly the keys the install command sets.
    # shellcheck disable=SC2016
    cleared="$(sed -n 's/^readonly CLEAR_FILTER=.*\[(\([^)]*\)) as \$k.*/\1/p' "${SCRIPT}" | tr -d ' ' | tr ',' '\n' | sort)"
    [[ "${cleared}" == "$(printf '%s\n' "${keys[@]}" | sort)" ]] ||
        fail_test "the clear command's keys differ from the chart keys: ${cleared}"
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

# Runs one test in a child shell with errexit on. The caller turns errexit off
# around this call instead of calling it from a condition (such as `if !` or
# `||`): Bash ignores set -e for the whole call in that case, so a failing
# step would not stop the test.
run_test() {
    (
        set -e
        trap cleanup EXIT
        "$1"
    )
}

# A failing step followed by a passing assertion must fail the test.
self_test_errexit() {
    false
    true
}

main() {
    # ONLY=<test name> runs a single test.
    if [[ -n "${ONLY:-}" ]]; then
        run_test "${ONLY}"
        return
    fi
    local test_name
    local status

    set +e
    run_test self_test_errexit 2> /dev/null
    status=$?
    set -e
    if [[ ${status} -eq 0 ]]; then
        echo "FAIL: the test runner does not stop a test at a failing step" >&2
        exit 1
    fi
    for test_name in $(declare -F | awk '{ print $3 }' | grep '^test_'); do
        set +e
        run_test "${test_name}"
        status=$?
        set -e
        if [[ ${status} -ne 0 ]]; then
            echo "FAIL: ${test_name}" >&2
            exit 1
        fi
        echo "PASS: ${test_name}"
    done
}

main "$@"
