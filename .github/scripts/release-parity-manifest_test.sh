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
TEST_ROOT="$(mktemp -d)"
readonly TEST_ROOT
trap 'rm -rf "${TEST_ROOT}"' EXIT

fail() {
    echo "FAIL: $*" >&2
    exit 1
}

readonly FAKE_BIN="${TEST_ROOT}/bin"
readonly FIXTURES="${TEST_ROOT}/fixtures"
readonly ASSETS="${FIXTURES}/assets"
readonly OUTPUT="${TEST_ROOT}/manifest.json"
readonly FIRST_OUTPUT="${TEST_ROOT}/manifest-first.json"
readonly TARGETS="${FIXTURES}/targets.json"
readonly SOURCE_COMMIT="0123456789abcdef0123456789abcdef01234567"
export FIXTURES SOURCE_COMMIT
OMIT_ARM="false"
MISSING_DOWNSTREAM="false"
export OMIT_ARM MISSING_DOWNSTREAM

mkdir -p "${FAKE_BIN}" "${ASSETS}"

cat >"${TARGETS}" <<'EOF'
{
  "repository": "radius-project/radius",
  "cliAssets": [
    {"name": "rad_linux_amd64", "os": "linux", "arch": "amd64"}
  ],
  "images": [
    {
      "category": "production",
      "name": "ucpd",
      "radiusBuild": true,
      "requiredPlatforms": [
        "linux/amd64",
        "linux/arm/v7",
        "linux/arm64"
      ]
    }
  ],
  "imageRegistry": "ghcr.io/radius-project",
  "helm": {
    "expectedImages": ["ucpd"],
    "ociReference": "oci://ghcr.io/radius-project/helm-chart/radius",
    "orasReference": "ghcr.io/radius-project/helm-chart/radius"
  },
  "siblingRepositories": ["radius-project/recipes"],
  "ociArtifacts": [
    {
      "artifactType": "application/vnd.ms.bicep.provider.artifact",
      "name": "radius-bicep-types",
      "repository": "biceptypes.azurecr.io/radius"
    }
  ]
}
EOF

cat >"${ASSETS}/rad_linux_amd64" <<EOF
#!/bin/bash
printf '%s\n' '{"release":"0.60.0","version":"v0.60.0","bicep":"0.42.1","commit":"${SOURCE_COMMIT}"}'
EOF
chmod +x "${ASSETS}/rad_linux_amd64"
binary_sha="$(sha256sum "${ASSETS}/rad_linux_amd64" | cut -d ' ' -f 1)"
printf '%s *%s\n' "${binary_sha}" "rad_linux_amd64" \
    >"${ASSETS}/rad_linux_amd64.sha256"

cat >"${FIXTURES}/release-note.md" <<'EOF'
# Radius v0.60.0
EOF

cat >"${FIXTURES}/image.json" <<EOF
{
  "name": "ghcr.io/radius-project/ucpd:0.60",
  "manifest": {
    "mediaType": "application/vnd.oci.image.index.v1+json",
    "digest": "sha256:index",
    "size": 100,
    "manifests": [
      {
        "mediaType": "application/vnd.oci.image.manifest.v1+json",
        "digest": "sha256:amd64",
        "size": 10,
        "platform": {"architecture": "amd64", "os": "linux"}
      },
      {
        "mediaType": "application/vnd.oci.image.manifest.v1+json",
        "digest": "sha256:armv7",
        "size": 10,
        "platform": {
          "architecture": "arm",
          "os": "linux",
          "variant": "v7"
        }
      },
      {
        "mediaType": "application/vnd.oci.image.manifest.v1+json",
        "digest": "sha256:arm64",
        "size": 10,
        "platform": {"architecture": "arm64", "os": "linux"}
      }
    ]
  },
  "image": {
    "linux/amd64": {
      "architecture": "amd64",
      "os": "linux",
      "config": {
        "User": "65532:65532",
        "Entrypoint": ["/ucpd"],
        "WorkingDir": "/",
        "Labels": {
          "org.opencontainers.image.description": "ucpd",
          "org.opencontainers.image.revision": "${SOURCE_COMMIT}",
          "org.opencontainers.image.source": "https://github.com/radius-project/radius",
          "org.opencontainers.image.version": "0.60.0"
        }
      }
    },
    "linux/arm/v7": {
      "architecture": "arm",
      "os": "linux",
      "variant": "v7",
      "config": {
        "User": "65532:65532",
        "Entrypoint": ["/ucpd"],
        "WorkingDir": "/",
        "Labels": {
          "org.opencontainers.image.description": "ucpd",
          "org.opencontainers.image.revision": "${SOURCE_COMMIT}",
          "org.opencontainers.image.source": "https://github.com/radius-project/radius",
          "org.opencontainers.image.version": "0.60.0"
        }
      }
    },
    "linux/arm64": {
      "architecture": "arm64",
      "os": "linux",
      "config": {
        "User": "65532:65532",
        "Entrypoint": ["/ucpd"],
        "WorkingDir": "/",
        "Labels": {
          "org.opencontainers.image.description": "ucpd",
          "org.opencontainers.image.revision": "${SOURCE_COMMIT}",
          "org.opencontainers.image.source": "https://github.com/radius-project/radius",
          "org.opencontainers.image.version": "0.60.0"
        }
      }
    }
  }
}
EOF

cat >"${FIXTURES}/release.json" <<EOF
{
  "name": "Radius v0.60.0",
  "body": "# Radius v0.60.0\n",
  "draft": false,
  "prerelease": false,
  "published_at": "2026-08-19T00:47:21Z",
  "html_url": "https://github.com/radius-project/radius/releases/tag/v0.60.0",
  "assets": [
    {
      "name": "rad_linux_amd64",
      "digest": "sha256:${binary_sha}"
    },
    {
      "name": "rad_linux_amd64.sha256",
      "digest": "sha256:$(sha256sum "${ASSETS}/rad_linux_amd64.sha256" | cut -d ' ' -f 1)"
    }
  ]
}
EOF

cat >"${FAKE_BIN}/gh" <<'EOF'
#!/bin/bash
set -euo pipefail

if [[ "$1" == "api" ]]; then
    endpoint="${*: -1}"
    case "${endpoint}" in
        */releases/tags/v0.60.0 | */releases/42)
            cat "${FIXTURES}/release.json"
            ;;
        */git/ref/tags/v0.60.0)
            printf '{"object":{"type":"commit","sha":"%s"}}\n' \
                "${SOURCE_COMMIT}"
            ;;
        */contents/docs/release-notes/v0.60.0.md*)
            cat "${FIXTURES}/release-note.md"
            ;;
        */contents/.github/release-parity/targets.json*)
            if [[ -n "${SOURCE_TARGETS_ERROR:-}" ]]; then
                echo "${SOURCE_TARGETS_ERROR}" >&2
                exit 1
            fi
            cat "${FIXTURES}/targets.json"
            ;;
        */contents/.github/release-plans/v0.60.*yaml*)
            if [[ -n "${SOURCE_PLAN_ERROR:-}" ]]; then
                echo "${SOURCE_PLAN_ERROR}" >&2
                exit 1
            fi
            cat "${FIXTURES}/plan.json"
            ;;
        *)
            echo "unexpected gh api endpoint: ${endpoint}" >&2
            exit 1
            ;;
    esac
elif [[ "$1 $2" == "release view" ]]; then
  echo 42
elif [[ "$1 $2" == "release download" ]]; then
    output_dir=""
    while [[ $# -gt 0 ]]; do
        if [[ "$1" == "--dir" ]]; then
            output_dir="$2"
            break
        fi
        shift
    done
    cp "${FIXTURES}/assets/"* "${output_dir}/"
else
    echo "unexpected gh invocation: $*" >&2
    exit 1
fi
EOF
chmod +x "${FAKE_BIN}/gh"

cat >"${FAKE_BIN}/go" <<EOF
#!/bin/bash
set -euo pipefail
if [[ "\$1" == "env" ]]; then
    exec "$(command -v go)" "\$@"
fi
cat <<'JSON'
{
  "GoVersion": "go1.26.5",
  "Path": "github.com/radius-project/radius/cmd/rad",
  "Main": {
    "Path": "github.com/radius-project/radius",
    "Version": "v0.60.0",
    "Sum": ""
  },
  "Settings": [
    {"Key":"GOOS","Value":"linux"},
    {"Key":"GOARCH","Value":"amd64"},
    {"Key":"CGO_ENABLED","Value":"0"},
    {"Key":"vcs.revision","Value":"${SOURCE_COMMIT}"},
    {"Key":"-ldflags","Value":"-s -w -X github.com/radius-project/radius/pkg/version.channel=0.60 -X github.com/radius-project/radius/pkg/version.release=0.60.0 -X github.com/radius-project/radius/pkg/version.commit=${SOURCE_COMMIT} -X github.com/radius-project/radius/pkg/version.version=v0.60.0 -X github.com/radius-project/radius/pkg/version.chartVersion=0.60.0 -X github.com/radius-project/radius/pkg/recipes/terraform.terraformVersion=1.15.8"}
  ]
}
JSON
EOF
chmod +x "${FAKE_BIN}/go"

cat >"${FAKE_BIN}/docker" <<'EOF'
#!/bin/bash
set -euo pipefail

if [[ "$*" != "buildx imagetools inspect --format {{json .}} "* ]]; then
    echo "unexpected docker invocation: $*" >&2
    exit 1
fi

if [[ "${OMIT_ARM}" == "true" ]]; then
    jq '
        .manifest.manifests |= map(
            select(.platform.architecture != "arm")
        )
        | del(.image["linux/arm/v7"])
    ' "${FIXTURES}/image.json"
else
    cat "${FIXTURES}/image.json"
fi
EOF
chmod +x "${FAKE_BIN}/docker"

cat >"${FAKE_BIN}/helm" <<'EOF'
#!/bin/bash
set -euo pipefail

if [[ "$1 $2" == "show chart" ]]; then
    cat <<'YAML'
apiVersion: v2
name: radius
version: 0.60.0
appVersion: 0.60.0
description: Radius test chart
YAML
elif [[ "$1" == "template" ]]; then
    cat <<'YAML'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: ucpd
spec:
  template:
    spec:
      containers:
        - name: ucpd
          image: ghcr.io/radius-project/ucpd:0.60
YAML
else
    echo "unexpected helm invocation: $*" >&2
    exit 1
fi
EOF
chmod +x "${FAKE_BIN}/helm"

cat >"${FAKE_BIN}/oras" <<'EOF'
#!/bin/bash
set -euo pipefail

reference="${*: -1}"
if [[ "${reference}" == biceptypes.azurecr.io/* &&
    -f "${FIXTURES}/plan.json" ]]; then
    echo "GHCR-only verification must not request ACR: ${reference}" >&2
    exit 1
fi
if [[ "${reference}" == ghcr.io/radius-project/bicep-types-* ]]; then
    if [[ "${MISSING_DOWNSTREAM}" == "true" ]]; then
        echo "GHCR artifact unavailable" >&2
        exit 1
    fi
    name="${reference##*/}"
    name="${name%%[:@]*}"
    manifest="${FIXTURES}/${name}.json"
    if [[ "$*" == *"--descriptor"* ]]; then
        jq -n --arg digest "sha256:$(sha256sum "${manifest}" | cut -d ' ' -f 1)" \
            '{digest:$digest}'
    else
        cat "${manifest}"
        [[ "${WRONG_GHCR:-false}" != "true" ]] || printf ' '
    fi
    exit 0
fi
if [[ "${MISSING_DOWNSTREAM}" == "true" && \
    "${reference}" == biceptypes.azurecr.io/* ]]; then
    echo "artifact not found: ${reference}" >&2
    exit 1
fi

if [[ "$*" == *"--descriptor"* ]]; then
    printf '%s\n' '{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:descriptor","size":100}'
elif [[ "${reference}" == ghcr.io/radius-project/helm-chart/radius:* ]]; then
    printf '%s\n' '{"schemaVersion":2,"config":{"mediaType":"application/vnd.cncf.helm.config.v1+json","digest":"sha256:config","size":10},"layers":[{"mediaType":"application/vnd.cncf.helm.chart.content.v1.tar+gzip","digest":"sha256:chart","size":20}]}'
elif [[ "${reference}" == biceptypes.azurecr.io/radius:* ]]; then
    printf '%s\n' '{"schemaVersion":2,"artifactType":"application/vnd.ms.bicep.provider.artifact","config":{"mediaType":"application/vnd.ms.bicep.provider.config.v1+json","digest":"sha256:config","size":2},"layers":[{"mediaType":"application/vnd.ms.bicep.provider.layer.v1.tar+gzip","digest":"sha256:types","size":20}]}'
else
    echo "unexpected oras reference: ${reference}" >&2
    exit 1
fi
EOF
chmod +x "${FAKE_BIN}/oras"

cat >"${FAKE_BIN}/yq" <<'EOF'
#!/bin/bash
set -euo pipefail

if [[ "$1" == "-o=json" || "$1" == "-p=yaml" ]]; then
    cat
elif [[ "$1" == "eval" ]]; then
    cat <<'JSON'
{
  "apiVersion": "v2",
  "name": "radius",
  "version": "0.60.0",
  "appVersion": "0.60.0",
  "description": "Radius test chart"
}
JSON
elif [[ "$1" == "eval-all" ]]; then
    cat <<'JSON'
[
  {
    "apiVersion": "apps/v1",
    "kind": "Deployment",
    "metadata": {"name": "ucpd"},
    "spec": {
      "template": {
        "spec": {
          "containers": [
            {
              "name": "ucpd",
              "image": "ghcr.io/radius-project/ucpd:0.60"
            }
          ]
        }
      }
    }
  }
]
JSON
else
    echo "unexpected yq invocation: $*" >&2
    exit 1
fi
EOF
chmod +x "${FAKE_BIN}/yq"

run_collector() {
    PATH="${FAKE_BIN}:${PATH}" \
        RELEASE_PARITY_TARGETS="${TARGET_OVERRIDE-${TARGETS}}" \
        RELEASE_PARITY_OBSERVED_AT="2026-08-19T01:00:00Z" \
        RELEASE_PARITY_RUNTIME_ASSET="rad_linux_amd64" \
        bash "${SCRIPT_DIR}/release-parity-manifest.sh" \
        --version 0.60.0 \
        --output "${OUTPUT}" "$@" >/dev/null
}

check_source_targets() {
    PATH="${FAKE_BIN}:${PATH}" bash -eu -c '
        source "$1"
        TEMP_DIR="$(mktemp -d)"
        resolve_source_targets radius-project/radius "${SOURCE_COMMIT}" "$2"
        cmp "${TARGETS_FILE}" "$3"
    ' bash "${SCRIPT_DIR}/release-parity-manifest.sh" "$@"
}

for historical_tag in v0.60.0 v0.60.1; do
    SOURCE_TARGETS_ERROR='gh: Not Found (HTTP 404)' \
        SOURCE_PLAN_ERROR='gh: Not Found (HTTP 404)' \
        check_source_targets "${historical_tag}" \
        "${SCRIPT_DIR}/../release-parity/legacy-targets.json" ||
        fail "missing historical targets did not select frozen legacy inventory"
done
for error in 'gh: Unauthorized (HTTP 401)' 'gh: Forbidden (HTTP 403)' \
    'gh: Service Unavailable (HTTP 503)' 'network timeout' 'connection failed near /404'; do
    if SOURCE_TARGETS_ERROR="${error}" SOURCE_PLAN_ERROR='gh: Not Found (HTTP 404)' \
        check_source_targets v0.60.0 "${SCRIPT_DIR}/../release-parity/legacy-targets.json"; then
        fail "non-404 source lookup failure selected legacy inventory"
    fi
    if SOURCE_TARGETS_ERROR='gh: Not Found (HTTP 404)' SOURCE_PLAN_ERROR="${error}" \
        check_source_targets v0.60.0 "${SCRIPT_DIR}/../release-parity/legacy-targets.json"; then
        fail "failed plan lookup selected legacy inventory"
    fi
done
if RELEASE_PARITY_STAGED=true SOURCE_TARGETS_ERROR='gh: Not Found (HTTP 404)' \
    SOURCE_PLAN_ERROR='gh: Not Found (HTTP 404)' \
    check_source_targets v0.60.0 "${SCRIPT_DIR}/../release-parity/legacy-targets.json"; then
    fail "staged release selected historical fallback"
fi
printf 'schemaVersion: 2\n' >"${FIXTURES}/plan.json"
if SOURCE_TARGETS_ERROR='gh: Not Found (HTTP 404)' \
    check_source_targets v0.60.0 "${SCRIPT_DIR}/../release-parity/legacy-targets.json"; then
    fail "approved plan with missing targets selected historical fallback"
fi
rm "${FIXTURES}/plan.json"

check_cli_assets() {
    PATH="${FAKE_BIN}:${PATH}" bash -eu -c '
        source "$1"
        TEMP_DIR="$(mktemp -d)"
        VERSION=0.60.0
        TARGETS_FILE="$2"
        collect_cli_assets "$3" "${SOURCE_COMMIT}" "${TEMP_DIR}/cli.json"
    ' bash "${SCRIPT_DIR}/release-parity-manifest.sh" "$@"
}

readonly ARGOCD_ASSETS=(argocd-cm-patch.yaml argocd-repo-server-patch.yaml argocd-values.yaml)
jq '.images += [{"category":"production","name":"argocd-plugin","radiusBuild":true,
    "requiredPlatforms":["linux/amd64","linux/arm64"]}]' \
    "${TARGETS}" >"${FIXTURES}/argocd-targets.json"
jq --arg names "${ARGOCD_ASSETS[*]}" '.assets += [$names | splits(" ") | {name: .}]' \
    "${FIXTURES}/release.json" >"${FIXTURES}/argocd-release.json"
check_cli_assets "${FIXTURES}/argocd-targets.json" "${FIXTURES}/argocd-release.json" ||
    fail "release with the Argo CD plugin and all install files was rejected"
for missing in "${ARGOCD_ASSETS[@]}"; do
    jq --arg name "${missing}" '.assets |= map(select(.name != $name))' \
        "${FIXTURES}/argocd-release.json" >"${FIXTURES}/argocd-partial.json"
    if check_cli_assets "${FIXTURES}/argocd-targets.json" \
        "${FIXTURES}/argocd-partial.json" 2>"${TEST_ROOT}/argocd.err"; then
        fail "release with the Argo CD plugin accepted a missing ${missing}"
    fi
    grep -q "GitHub release assets do not match the expected set" "${TEST_ROOT}/argocd.err" ||
        fail "missing ${missing} failed for the wrong reason: $(cat "${TEST_ROOT}/argocd.err")"
done
check_cli_assets "${TARGETS}" "${FIXTURES}/release.json" ||
    fail "legacy release without the Argo CD plugin required its install files"

run_collector
cp "${OUTPUT}" "${FIRST_OUTPUT}"
printf '{"schemaVersion":2,"version":"v0.60.0","expectedOutputs":%s}\n' \
    "$(cat "${TARGETS}")" >"${FIXTURES}/legacy-plan.json"
TARGET_OVERRIDE="" run_collector --plan-file "${FIXTURES}/legacy-plan.json"
cmp -s "${FIRST_OUTPUT}" "${OUTPUT}" ||
    fail "explicit legacy plan did not resolve its source targets"
TARGET_OVERRIDE="" run_collector
cmp -s "${FIRST_OUTPUT}" "${OUTPUT}" ||
    fail "historical source contract was replaced by current main targets"
run_collector
cmp -s "${FIRST_OUTPUT}" "${OUTPUT}" ||
    fail "collector output was not deterministic"
jq -n --slurpfile targets "${TARGETS}" '{expectedOutputs: $targets[0]}' \
    >"${FIXTURES}/legacy-plan.json"
run_collector --plan-file "${FIXTURES}/legacy-plan.json"
cmp -s "${FIRST_OUTPUT}" "${OUTPUT}" ||
    fail "legacy plan changed collector output"

jq -e '
    .schemaVersion == 1
    and .release.sourceCommit == $commit
    and .release.notes.source.type == "repository-file"
    and .release.notes.matchesSource == true
    and (.cli.assets | length) == 1
    and .cli.assets[0].checksum.valid == true
    and .cli.assets[0].build.goVersion == "go1.26.5"
    and .cli.assets[0].build.linkerMetadata.channel == "0.60"
    and .cli.runtimeVersion.release == "0.60.0"
    and (.images | length) == 1
    and (.images[0].platforms | length) == 3
    and .images[0].platforms[2].platform == "linux/arm64"
    and .helm.metadata.version == "0.60.0"
    and .helm.renderedImages == ["ghcr.io/radius-project/ucpd:0.60"]
    and .downstream.repositories[0].repository == "radius-project/recipes"
    and .downstream.ociArtifacts[0].name == "radius-bicep-types"
' --arg commit "${SOURCE_COMMIT}" "${OUTPUT}" >/dev/null ||
    fail "generated manifest did not match the expected contract"

printf '{}\n' >"${ASSETS}/core-release-lock.json"
jq '.assets += [{"name":"core-release-lock.json"}]' \
  "${FIXTURES}/release.json" >"${FIXTURES}/release-lock.json"
mv "${FIXTURES}/release-lock.json" "${FIXTURES}/release.json"
run_collector

printf '{}\n' >"${ASSETS}/rad_linux_amd64.sbom.json"
jq '.assets += [{"name":"rad_linux_amd64.sbom.json"}]' \
  "${FIXTURES}/release.json" >"${FIXTURES}/release-sbom.json"
mv "${FIXTURES}/release-sbom.json" "${FIXTURES}/release.json"
run_collector

printf 'unexpected\n' >"${ASSETS}/unexpected.txt"
jq '.assets += [{"name":"unexpected.txt"}]' \
  "${FIXTURES}/release.json" >"${FIXTURES}/release-extra.json"
mv "${FIXTURES}/release-extra.json" "${FIXTURES}/release.json"
if run_collector 2>/dev/null; then
  fail "collector accepted an unknown GitHub Release asset"
fi
jq '.assets |= map(select(.name != "unexpected.txt"))' \
  "${FIXTURES}/release.json" >"${FIXTURES}/release-clean.json"
mv "${FIXTURES}/release-clean.json" "${FIXTURES}/release.json"
rm "${ASSETS}/unexpected.txt"

jq '.prerelease = true | .body = "<!-- Release notes generated using configuration -->\n"' \
    "${FIXTURES}/release.json" >"${FIXTURES}/release-rc.json"
mv "${FIXTURES}/release-rc.json" "${FIXTURES}/release.json"
run_collector
jq -e '
    .release.prerelease == true
    and .release.notes.source.type == "github-generated"
    and .release.notes.matchesSource == false
' "${OUTPUT}" >/dev/null || fail "collector did not identify generated RC notes"
jq '.prerelease = false | .body = "# Radius v0.60.0\n"' \
    "${FIXTURES}/release.json" >"${FIXTURES}/release-final.json"
mv "${FIXTURES}/release-final.json" "${FIXTURES}/release.json"

jq '.draft = true' "${FIXTURES}/release.json" >"${FIXTURES}/draft.json"
mv "${FIXTURES}/draft.json" "${FIXTURES}/release.json"
if run_collector 2>/dev/null; then
  fail "default collection accepted a draft"
fi
RELEASE_PARITY_STAGED=true \
  RELEASE_PARITY_ASSETS_DIR="${TEST_ROOT}/staged-assets" run_collector
jq -e '
  .release.draft == true
  and .release.notes.matchesSource == true
  and .images[0].reference == "ghcr.io/radius-project/ucpd:0.60.0"
  and .downstream.ociArtifacts[0].reference == "biceptypes.azurecr.io/radius:0.60.0"
' "${OUTPUT}" >/dev/null || fail "staged collection used mutable Radius images"
[[ -f "${TEST_ROOT}/staged-assets/rad_linux_amd64" ]] ||
  fail "staged collector did not retain the installation binary"
jq '.images[0].radiusBuild = false' "${TARGETS}" >"${FIXTURES}/external-targets.json"
mv "${FIXTURES}/external-targets.json" "${TARGETS}"
RELEASE_PARITY_STAGED=true \
  RELEASE_PARITY_ASSETS_DIR="${TEST_ROOT}/external-assets" run_collector
jq -e '.images[0].reference == "ghcr.io/radius-project/ucpd:0.60.0"' \
  "${OUTPUT}" >/dev/null || fail "staged external inspection used a channel tag"
jq '.images[0].radiusBuild = true' "${TARGETS}" >"${FIXTURES}/radius-targets.json"
mv "${FIXTURES}/radius-targets.json" "${TARGETS}"
jq '.draft = false' "${FIXTURES}/release.json" >"${FIXTURES}/final.json"
mv "${FIXTURES}/final.json" "${FIXTURES}/release.json"

printf '%064d *rad_linux_amd64\n' 0 \
    >"${ASSETS}/rad_linux_amd64.sha256"
if run_collector 2>/dev/null; then
    fail "collector accepted an invalid checksum"
fi

printf '%s *%s\n' "${binary_sha}" "rad_linux_amd64" \
    >"${ASSETS}/rad_linux_amd64.sha256"
OMIT_ARM="true"
if run_collector 2>/dev/null; then
    fail "collector accepted a missing runtime platform"
fi
OMIT_ARM="false"

MISSING_DOWNSTREAM="true"
if run_collector 2>/dev/null; then
    fail "collector accepted a missing downstream artifact"
fi
MISSING_DOWNSTREAM="false"

node --input-type=module - "${SCRIPT_DIR}" "${FIXTURES}" "${SOURCE_COMMIT}" <<'JS'
import { readFile, writeFile } from "node:fs/promises";
import { createHash } from "node:crypto";
const [scripts, fixtures, source] = process.argv.slice(2);
const { bicepExtensionTargets, plannedBicepExtensions } =
  await import(`${scripts}/release-bicep-extensions.mjs`);
const save = (name, value) => writeFile(`${fixtures}/${name}`, JSON.stringify(value));
const targets = JSON.parse(await readFile(`${fixtures}/targets.json`));
targets.bicepExtensionsContract = "ghcr-v1";
targets.ociArtifacts = bicepExtensionTargets;
await save("targets.json", targets);
const plan = {
  schemaVersion: 2, version: "v0.60.0", releaseType: "final",
  expectedOutputs: targets,
  siblingRepositories: [{
    name: "bicep-types-aws", repository: "radius-project/bicep-types-aws",
    sourceCommit: "b".repeat(40)
  }]
};
await save("plan.json", plan);
const artifacts = [];
for (const entry of plannedBicepExtensions(plan, source)) {
  const digest = `sha256:${"c".repeat(64)}`;
  const manifest = {
    schemaVersion: 2, mediaType: "application/vnd.oci.image.manifest.v1+json",
    artifactType: "application/vnd.ms.bicep.provider.artifact",
    config: { mediaType: "application/vnd.ms.bicep.provider.config.v1+json", digest, size: 2 },
    layers: [{ mediaType: "application/vnd.ms.bicep.provider.layer.v1.tar+gzip", digest, size: 20 }],
    annotations: {
      "bicep.serialization.format": "v1",
      "org.opencontainers.image.source": `https://github.com/${entry.source.repository}`,
      "org.opencontainers.image.revision": entry.source.commit,
      "org.opencontainers.image.version": entry.version
    }
  };
  const raw = JSON.stringify(manifest);
  const name = entry.name === "aws-bicep-types" ? "aws" : "radius";
  await writeFile(`${fixtures}/bicep-types-${name}.json`, raw);
  artifacts.push({
    ...entry, digest: `sha256:${createHash("sha256").update(raw).digest("hex")}`,
    generation: {
      workflow: ".github/workflows/build-release.yaml", runId: 1, runAttempt: 1,
      artifactId: 2, artifactDigest: digest
    }
  });
}
await save("assets/bicep-extension-lock.json", {
  schemaVersion: 1, version: plan.version, releaseSourceCommit: source, artifacts
});
const release = JSON.parse(await readFile(`${fixtures}/release.json`));
release.assets.push({ name: "bicep-extension-lock.json" });
await save("release.json", release);
JS

if run_collector 2>/dev/null; then
    fail "GHCR collection accepted no approved plan"
fi
cp "${TARGETS}" "${FIXTURES}/approved-targets.json"
for repository in ghcr.io/radius-project/bicep-types-aws \
    biceptypes.azurecr.io/aws; do
    jq --arg repository "${repository}" \
        'del(.bicepExtensionsContract) | .ociArtifacts[0].repository = $repository' \
        "${FIXTURES}/approved-targets.json" >"${TARGETS}"
    jq --slurpfile targets "${TARGETS}" '.expectedOutputs = $targets[0]' \
        "${FIXTURES}/plan.json" >"${FIXTURES}/selector-free-plan.json"
    for plan in "" "${FIXTURES}/selector-free-plan.json"; do
        args=()
        [[ -z "${plan}" ]] || args=(--plan-file "${plan}")
        if run_collector "${args[@]}" 2>"${FIXTURES}/selector-error.log"; then
            fail "collector accepted selector-free non-ACR targets"
        fi
        grep -q 'non-ACR Bicep targets require an approved contract selector' \
            "${FIXTURES}/selector-error.log" ||
            fail "collector did not reject the selector-free target contract"
    done
done
mv "${FIXTURES}/approved-targets.json" "${TARGETS}"
run_collector --plan-file "${FIXTURES}/plan.json"
cp "${OUTPUT}" "${FIRST_OUTPUT}"
TARGET_OVERRIDE="" run_collector
cmp -s "${FIRST_OUTPUT}" "${OUTPUT}" ||
    fail "standalone GHCR inspection did not load the committed source plan"
cp "${FIXTURES}/plan.json" "${FIXTURES}/unpinned-plan.json"
jq '.siblingRepositories[0].radiusPin = {}' "${FIXTURES}/unpinned-plan.json" \
    >"${FIXTURES}/plan.json"
if TARGET_OVERRIDE="" run_collector 2>"${FIXTURES}/pinned-error.log" ||
    ! grep -q 'requires the receipt-resolved --plan-file' "${FIXTURES}/pinned-error.log"; then
    fail "standalone inspection used a pinned plan's unreleased AWS base"
fi
mv "${FIXTURES}/unpinned-plan.json" "${FIXTURES}/plan.json"

yq -o=json '.' "${SCRIPT_DIR}/../workflows/release-parity-manifest.yaml" \
    >"${FIXTURES}/parity-workflow.json"
PATH="${FAKE_BIN}:${PATH}" RUNNER_TEMP="${TEST_ROOT}" \
    RELEASE_PARITY_OUTPUT="${OUTPUT}" RELEASE_PARITY_RUNTIME_ASSET="rad_linux_amd64" \
    node --input-type=module - "${SCRIPT_DIR}" "${FIXTURES}" "${SOURCE_COMMIT}" <<'JS'
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { readFile, writeFile } from "node:fs/promises";
import { resolve } from "node:path";
const [scripts, fixtures, source] = process.argv.slice(2);
const root = resolve(scripts, "../..");
const workflow = JSON.parse(await readFile(`${fixtures}/parity-workflow.json`));
const steps = workflow.jobs.collect.steps;
const resolver = steps.find(step => step.id === "aws-pin");
assert.ok(resolver, "parity workflow must resolve the approved AWS pin");
const collector = steps.find(step => step.name === "Collect manifest");
assert.ok(steps.indexOf(resolver) < steps.indexOf(collector));
assert.equal(collector.env.RELEASE_PARITY_PLAN_FILE, "${{ steps.aws-pin.outputs.plan-file }}");
const original = await readFile(`${fixtures}/plan.json`, "utf8");
const plan = JSON.parse(original);
const landed = plan.siblingRepositories[0].sourceCommit;
const base = "c".repeat(40), product = "a".repeat(40), tree = "d".repeat(40);
const receiptSha = "e".repeat(40), annotation = "f".repeat(40);
Object.assign(plan, { channel: "0.60", source: { productCommit: product } });
Object.assign(plan.siblingRepositories[0], {
  sourceCommit: base, sourceRef: "main",
  radiusPin: { productCommit: product, expectedTree: tree }
});
const file = (path, raw) => ({
  type: "file", path, encoding: "base64",
  content: Buffer.from(raw).toString("base64"),
  sha: createHash("sha1").update(`blob ${Buffer.byteLength(raw)}\0`).update(raw).digest("hex")
});
const planPath = `.github/release-plans/${plan.version}.yaml`;
const receiptPath = ".github/release-state/aws-pin.json";
const raw = JSON.stringify(plan);
const receipt = file(receiptPath, JSON.stringify({
  schemaVersion: 1, version: plan.version, planBlob: file(planPath, raw).sha,
  baseCommit: base, productCommit: product, expectedTree: tree, landedCommit: landed
}));
let planText = raw, planError = 0, missingReceipt = false, verified = true, receiptReads = 0;
const error = status => Object.assign(new Error(`HTTP ${status}`), { status });
const github = { rest: {
  git: {
    getRef: async ({ ref }) => {
      if (ref === `tags/${plan.version}`)
        return { data: { object: { type: "tag", sha: annotation } } };
      assert.equal(ref, "heads/automation/release-state-aws-0.60.0");
      receiptReads++;
      if (missingReceipt) throw error(404);
      return { data: { ref: `refs/${ref}`, object: { type: "commit", sha: receiptSha } } };
    },
    getTag: async ({ tag_sha }) => {
      assert.equal(tag_sha, annotation);
      return { data: { object: { type: "commit", sha: source } } };
    },
    getTree: async ({ repo, tree_sha }) => {
      assert.equal(repo, "bicep-types-aws");
      assert.equal(tree_sha, tree);
      return { data: { sha: tree, truncated: false,
        tree: [{ path: "radius", mode: "160000", type: "commit", sha: product }] } };
    }
  },
  repos: {
    getContent: async ({ repo, ref, path }) => {
      assert.equal(repo, "radius");
      if (ref === source && path === planPath) {
        if (planError) throw error(planError);
        return { data: file(path, planText) };
      }
      assert.equal(ref, receiptSha);
      assert.equal(path, receiptPath);
      return { data: receipt };
    },
    getCommit: async ({ repo, ref }) => {
      if (repo === "bicep-types-aws") {
        assert.equal(ref, landed);
        return { data: { sha: landed, commit: { tree: { sha: tree } } } };
      }
      assert.equal(repo, "radius");
      assert.ok([source, receiptSha].includes(ref));
      return { data: {
        sha: ref, commit: { tree: { sha: tree }, verification: { verified } },
        parents: [{ sha: product }],
        author: { login: "radius-release[bot]", type: "Bot" },
        committer: { login: "web-flow" },
        files: [{ filename: receiptPath, status: "added", sha: receipt.sha }]
      } };
    },
    compareCommitsWithBasehead: async ({ repo, basehead }) => {
      assert.equal(repo, "bicep-types-aws");
      assert.equal(basehead, `${base}...${landed}`);
      return { data: { status: "ahead" } };
    }
  }
} };
process.env.GITHUB_WORKSPACE = root;
process.env.RELEASE_PARITY_VERSION = "0.60.0";
const context = Object.assign(Object.create({
  get repo() { return { owner: "radius-project", repo: "radius" }; }
}), { ref: "refs/heads/main", sha: "0".repeat(40) });
const run = async () => {
  const outputs = {};
  const core = { setOutput: (name, value) => { outputs[name] = value; }, info: () => {} };
  const AsyncFunction = Object.getPrototypeOf(async function () {}).constructor;
  await new AsyncFunction("github", "context", "core", resolver.with.script)(github, context, core);
  return outputs;
};
for (planText of [original, '{"schemaVersion":1}']) assert.deepEqual(await run(), {});
planError = 404;
assert.deepEqual(await run(), {});
planError = 403;
await assert.rejects(run, /HTTP 403/);
planError = 0;
assert.equal(receiptReads, 0);
planText = raw;
missingReceipt = true;
await assert.rejects(run, /Missing AWS pin receipt/);
missingReceipt = false;
verified = false;
await assert.rejects(run, /not a GitHub-verified release App commit/);
verified = true;
const outputs = await run();
assert.equal(outputs.sha, landed);
await writeFile(`${fixtures}/plan.json`, raw);
execFileSync("bash", ["-eu", "-c", collector.run], {
  cwd: root, stdio: "pipe",
  env: { ...process.env, RELEASE_PARITY_TARGETS: "", RELEASE_PARITY_PLAN_FILE: outputs["plan-file"] }
});
const manifest = JSON.parse(await readFile(process.env.RELEASE_PARITY_OUTPUT));
const aws = manifest.downstream.bicepExtensionLock.artifacts.find(a => a.name === "aws-bicep-types");
assert.equal(aws.source.commit, landed);
assert.notEqual(aws.source.commit, base);
assert.equal(manifest.release.sourceCommit, source);
assert.equal(context.ref, "refs/heads/main");
await writeFile(`${fixtures}/plan.json`, original);
console.log("parity workflow: pinned release uses the receipt-locked AWS source; legacy and fail-closed cases passed");
JS

jq -e '
    (.downstream.ociArtifacts | length) == 2
    and all(.downstream.ociArtifacts[]; .reference | endswith(":0.60.0"))
    and .downstream.bicepExtensionLock.version == "v0.60.0"
' "${OUTPUT}" >/dev/null || fail "GHCR collection did not preserve the locked pair"
if MISSING_DOWNSTREAM=true run_collector --plan-file "${FIXTURES}/plan.json" 2>/dev/null; then
    fail "GHCR collection accepted a missing full-version GHCR artifact"
fi
if WRONG_GHCR=true run_collector --plan-file "${FIXTURES}/plan.json" 2>/dev/null; then
    fail "GHCR collection accepted substituted GHCR bytes"
fi
mv "${ASSETS}/bicep-extension-lock.json" "${FIXTURES}/saved-lock.json"
if run_collector --plan-file "${FIXTURES}/plan.json" 2>/dev/null; then
    fail "GHCR collection accepted missing evidence"
fi
mv "${FIXTURES}/saved-lock.json" "${ASSETS}/bicep-extension-lock.json"
jq '.artifacts[0].source.commit = .releaseSourceCommit' \
    "${ASSETS}/bicep-extension-lock.json" >"${FIXTURES}/wrong-lock.json"
mv "${FIXTURES}/wrong-lock.json" "${ASSETS}/bicep-extension-lock.json"
if run_collector --plan-file "${FIXTURES}/plan.json" 2>/dev/null; then
    fail "GHCR collection accepted the Radius source for AWS"
fi

for baseline in "${SCRIPT_DIR}/../release-parity/baselines/"*.json; do
    jq -e --slurpfile targets "${SCRIPT_DIR}/../release-parity/legacy-targets.json" '
        . as $manifest
        | ($targets[0].images
            | map({key: .name, value: (.requiredPlatforms | sort)})
            | from_entries) as $expected_platforms
        | .schemaVersion == 1
        and .release.tag == ("v" + .release.version)
        and .release.draft == false
        and ([.cli.assets[].name] | sort)
            == ([$targets[0].cliAssets[].name] | sort)
        and all(.cli.assets[];
            .checksum.valid == true
            and .build.linkerMetadata.release == $manifest.release.version
            and .build.linkerMetadata.commit
                == $manifest.release.sourceCommit
        )
        and ([.images[].name] | sort)
            == ([$targets[0].images[].name] | sort)
        and all(.images[];
            ([.platforms[].platform] | sort)
                == $expected_platforms[.name]
        )
        and .helm.metadata.name == "radius"
        and .helm.metadata.version == .release.version
        and .helm.metadata.appVersion == .release.version
        and ([.downstream.repositories[].repository] | sort)
            == ($targets[0].siblingRepositories | sort)
        and ([.downstream.ociArtifacts[].name] | sort)
            == ([$targets[0].ociArtifacts[].name] | sort)
    ' "${baseline}" >/dev/null ||
        fail "committed baseline failed validation: ${baseline}"
done

echo "release parity manifest tests passed"
