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
readonly SCRIPT="${SCRIPT_DIR}/render-argocd-install-files.sh"
readonly SOURCE_DIR="${SCRIPT_DIR}/../../deploy/argocd-plugin"
readonly VERSION="0.63.0"
readonly DIGEST="sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
readonly PINNED="ghcr.io/radius-project/argocd-plugin:${VERSION}@${DIGEST}"

TEST_ROOT=""
PASS=0
FAIL=0

cleanup() {
    if [[ -n "${TEST_ROOT}" && -d "${TEST_ROOT}" ]]; then
        rm -rf "${TEST_ROOT}"
    fi
}
trap cleanup EXIT

write_lock() {
    local reference="$1"
    local digest="$2"
    jq -n --arg reference "${reference}" --arg digest "${digest}" '[{
        name: "argocd-plugin", reference: $reference, digest: $digest,
        immutableReference: ("ghcr.io/radius-project/argocd-plugin@" + $digest)
    }]' > "${TEST_ROOT}/lock.json"
}

render() {
    local source_dir="${1:-${SOURCE_DIR}}"
    rm -rf "${TEST_ROOT}/out"
    bash "${SCRIPT}" --image-lock "${TEST_ROOT}/lock.json" --version "${VERSION}" \
        --source-dir "${source_dir}" --output-dir "${TEST_ROOT}/out" > /dev/null 2>&1
}

check() {
    local description="$1"
    shift
    if "$@"; then
        ((++PASS))
    else
        echo "  ASSERT FAILED: ${description}"
        ((++FAIL))
    fi
}

renders_pinned_files() {
    write_lock "ghcr.io/radius-project/argocd-plugin:${VERSION}" "${DIGEST}"
    render || return 1
    [[ "$(yq '.repoServer.extraContainers[0].image' "${TEST_ROOT}/out/argocd-values.yaml")" == "${PINNED}" ]] &&
        [[ "$(yq '.spec.template.spec.containers[0].image' "${TEST_ROOT}/out/argocd-repo-server-patch.yaml")" == "${PINNED}" ]] &&
        cmp -s "${SOURCE_DIR}/argocd-cm-patch.yaml" "${TEST_ROOT}/out/argocd-cm-patch.yaml" &&
        ! grep -q 'argocd-plugin:edge' "${TEST_ROOT}/out/argocd-values.yaml" "${TEST_ROOT}/out/argocd-repo-server-patch.yaml" &&
        diff <(grep -v 'argocd-plugin:' "${SOURCE_DIR}/argocd-values.yaml") \
            <(grep -v 'argocd-plugin:' "${TEST_ROOT}/out/argocd-values.yaml") > /dev/null
}

rejects_other_version() {
    write_lock "ghcr.io/radius-project/argocd-plugin:0.62.0" "${DIGEST}"
    ! render
}

rejects_invalid_digest() {
    write_lock "ghcr.io/radius-project/argocd-plugin:${VERSION}" "sha256:abc"
    ! render
}

rejects_template_without_edge_image() {
    local templates="${TEST_ROOT}/templates"
    rm -rf "${templates}"
    cp -R "${SOURCE_DIR}" "${templates}"
    sed -i.bak 's#argocd-plugin:edge#argocd-plugin:latest#' "${templates}/argocd-repo-server-patch.yaml"
    write_lock "ghcr.io/radius-project/argocd-plugin:${VERSION}" "${DIGEST}"
    ! render "${templates}"
}

main() {
    command -v jq > /dev/null
    command -v yq > /dev/null
    TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/render-argocd-install-files-test-XXXXXX")"

    check "renders install files pinned to the locked image" renders_pinned_files
    check "rejects a lock for another version" rejects_other_version
    check "rejects an invalid digest" rejects_invalid_digest
    check "rejects a template that does not track the edge image" rejects_template_without_edge_image

    if ((FAIL > 0)); then
        echo "render-argocd-install-files tests failed: ${PASS} passed, ${FAIL} failed"
        exit 1
    fi
    echo "render-argocd-install-files tests passed (${PASS} tests)"
}

main "$@"
