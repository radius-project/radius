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
# shellcheck source=.github/scripts/release-version.sh
source "${SCRIPT_DIR}/release-version.sh"
# shellcheck source=.github/scripts/sibling-repository.sh
source "${SCRIPT_DIR}/sibling-repository.sh"

CHANNEL=""
OUTPUT_FILE=""
ENTRIES_FILE=""
DEPLOYMENT_ENGINE_COMMIT=""
REPOSITORIES=()

cleanup() {
    if [[ -n "${ENTRIES_FILE}" ]]; then
        rm -f "${ENTRIES_FILE}"
    fi
}
trap cleanup EXIT

fail() {
    echo "Error: $*" >&2
    exit 1
}

usage() {
    cat <<'EOF'
Usage: capture-release-sibling-commits.sh --channel <X.Y> --output <path>
         [--deployment-engine-commit <sha>]

Captures the source ref and commit of every sibling repository. From the first
channel with release contract 2 (see release-version.sh), deployment-engine is
captured too. A final release passes the Deployment Engine commit locked by its
last release candidate so the final plan reuses it instead of whatever the
release branch has since gained. The private deployment-engine repository is
read with DEPLOYMENT_ENGINE_READ_TOKEN.
EOF
}

remote_ref_commit() {
    local name="$1"
    local repository="$2"
    local ref="$3"
    local output status

    set +e
    output="$(sibling_git "${name}" ls-remote --exit-code "${repository}" "${ref}")"
    status=$?
    set -e
    case "${status}" in
        0) cut -f1 <<<"${output}" ;;
        2) return 2 ;;
        *) fail "could not query ${repository} ${ref}" ;;
    esac
}

main() {
    local name repository source_ref source_commit release_ref lookup_status contract
    local siblings names

    while [[ $# -gt 0 ]]; do
        case "$1" in
            --channel)
                CHANNEL="${2:-}"
                shift 2
                ;;
            --output)
                OUTPUT_FILE="${2:-}"
                shift 2
                ;;
            --deployment-engine-commit)
                DEPLOYMENT_ENGINE_COMMIT="${2:-}"
                shift 2
                ;;
            -h | --help)
                usage
                exit 0
                ;;
            *) fail "unknown option: $1" ;;
        esac
    done

    if [[ ! "${CHANNEL}" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
        fail "channel must use X.Y format"
    fi
    [[ -n "${OUTPUT_FILE}" ]] || fail "output path is required"
    contract="$(radius_release_plan_contract "${CHANNEL}")"
    if [[ "${contract}" != 2 && -n "${DEPLOYMENT_ENGINE_COMMIT}" ]]; then
        fail "--deployment-engine-commit requires release channel 0.${RADIUS_UNIFIED_RELEASE_FIRST_MINOR} or later"
    fi
    command -v git >/dev/null || fail "required command not found: git"
    command -v jq >/dev/null || fail "required command not found: jq"
    siblings="$(radius_release_sibling_names "${CHANNEL}")"
    names="$(jq -er '.[]' <<<"${siblings}")"
    mapfile -t REPOSITORIES <<<"${names}"
    if [[ -n "${DEPLOYMENT_ENGINE_COMMIT}" &&
        ! "${DEPLOYMENT_ENGINE_COMMIT}" =~ ^[0-9a-f]{40}$ ]]; then
        fail "--deployment-engine-commit must be a full commit SHA"
    fi

    ENTRIES_FILE="$(mktemp "${TMPDIR:-/tmp}/release-siblings-XXXXXX")"
    : >"${ENTRIES_FILE}"
    release_ref="refs/heads/release/${CHANNEL}"
    for name in "${REPOSITORIES[@]}"; do
        repository="$(sibling_repository_url "${name}")"
        source_ref="release/${CHANNEL}"
        lookup_status=0
        source_commit="$(
            remote_ref_commit "${name}" "${repository}" "${release_ref}"
        )" || lookup_status=$?
        if ((lookup_status == 2)); then
            source_ref="main"
            source_commit="$(
                remote_ref_commit "${name}" "${repository}" refs/heads/main
            )" || fail "${repository} has no main branch"
        elif ((lookup_status != 0)); then
            fail "could not resolve ${repository} ${release_ref}"
        fi
        if [[ "${name}" == deployment-engine && -n "${DEPLOYMENT_ENGINE_COMMIT}" ]]; then
            source_commit="${DEPLOYMENT_ENGINE_COMMIT}"
        fi
        [[ "${source_commit}" =~ ^[0-9a-f]{40}$ ]] ||
            fail "${repository} returned an invalid commit"
        jq -n --arg name "${name}" \
            --arg repository "radius-project/${name}" \
            --arg sourceRef "${source_ref}" \
            --arg sourceCommit "${source_commit}" '{
                name: $name,
                repository: $repository,
                sourceRef: $sourceRef,
                sourceCommit: $sourceCommit
            }' >>"${ENTRIES_FILE}"
    done

    mkdir -p "$(dirname "${OUTPUT_FILE}")"
    jq -S -s '.' "${ENTRIES_FILE}" >"${OUTPUT_FILE}"
    echo "Captured sibling release commits in ${OUTPUT_FILE}."
}

main "$@"
