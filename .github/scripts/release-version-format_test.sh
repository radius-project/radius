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
readonly TAG_PARSER="${SCRIPT_DIR}/release-version.sh"
readonly RUNBOOK="${SCRIPT_DIR}/../../docs/contributing/contributing-releases/README.md"
readonly VERSION_MAKEFILE="${SCRIPT_DIR}/../../build/version.mk"
# shellcheck source=.github/scripts/release-version.sh
source "${SCRIPT_DIR}/release-version.sh"

TEMP_DIR=""

cleanup() {
    if [[ -n "${TEMP_DIR}" && -d "${TEMP_DIR}" ]]; then
        rm -rf "${TEMP_DIR}"
    fi
}
trap cleanup EXIT

fail_test() {
    echo "FAIL: $*" >&2
    exit 1
}

assert_tag_parser() {
    local version="$1"
    local environment_file="${TEMP_DIR}/github-env"

    : > "${environment_file}"
    GITHUB_REF="refs/tags/v${version}" \
        bash "${TAG_PARSER}" > "${environment_file}"

    if ! grep -Fxq "REL_VERSION=${version}" "${environment_file}"; then
        fail_test "tag parser did not preserve release version ${version}"
    fi
    if ! grep -Fxq "REL_CHANNEL=${version}" "${environment_file}"; then
        fail_test "tag parser did not preserve release channel ${version}"
    fi
    if ! grep -Fxq "CHART_VERSION=${version}" "${environment_file}"; then
        fail_test "tag parser did not preserve chart version ${version}"
    fi
}

assert_radius_valid() {
    local version="$1"

    if ! is_radius_release_version "${version}"; then
        fail_test "expected valid Radius release version: ${version}"
    fi
}

assert_radius_invalid() {
    local version="$1"

    if is_radius_release_version "${version}"; then
        fail_test "expected invalid Radius release version: ${version}"
    fi
}

assert_policy_callers() {
    local script

    for script in \
        release-verification.sh \
        checkout-release-codebase.sh; do
        if ! grep -Fq "source \"\${SCRIPT_DIR}/release-version.sh\"" \
            "${SCRIPT_DIR}/${script}"; then
            fail_test "${script} does not use the shared release-version policy"
        fi
    done
}

assert_workflow_environment() {
    local reference expected_version expected_channel expected_chart expected_update
    local environment_file="${TEMP_DIR}/workflow-env"
    while IFS='|' read -r reference expected_version expected_channel expected_chart expected_update; do
        GITHUB_REF="${reference}" bash "${TAG_PARSER}" > "${environment_file}"
        grep -Fxq "REL_VERSION=${expected_version}" "${environment_file}"
        grep -Fxq "REL_CHANNEL=${expected_channel}" "${environment_file}"
        grep -Fxq "CHART_VERSION=${expected_chart}" "${environment_file}"
        grep -Fxq "UPDATE_RELEASE=${expected_update}" "${environment_file}"
    done <<'EOF'
refs/tags/v0.61.2|0.61.2|0.61|0.61.2|true
refs/tags/v0.61.0-rc.2|0.61.0-rc.2|0.61.0-rc.2|0.61.0-rc.2|false
refs/pull/123/merge|pr-123|edge|0.42.42-pr-123|false
refs/heads/main|edge|edge|0.42.42-dev|false
refs/heads/gh-readonly-queue/main/pr-123|edge|edge|0.42.42-dev|false
|edge|edge|0.42.42-dev|false
EOF
    if GITHUB_REF=refs/tags/not-a-release bash "${TAG_PARSER}" >/dev/null 2>&1; then
        fail_test "workflow metadata accepted an invalid tag"
    fi
}

# Newer RCs are tagged on release branches, so main can still reach an older
# RC tag. Builds without a release tag must report their commit instead.
assert_build_version() {
    local repository="${TEMP_DIR}/repository"
    local environment_file="${TEMP_DIR}/build-env"
    local makefile="${TEMP_DIR}/print-version.mk"
    local commit reference expected actual

    git init --quiet --initial-branch=main "${repository}"
    git -C "${repository}" config user.name "Radius Test"
    git -C "${repository}" config user.email "test@example.com"
    git -C "${repository}" config commit.gpgsign false
    git -C "${repository}" config tag.gpgsign false
    printf 'rc\n' > "${repository}/version.txt"
    git -C "${repository}" add version.txt
    git -C "${repository}" commit --quiet --message "prepare rc"
    git -C "${repository}" tag v0.62.0-rc.1
    printf 'main\n' > "${repository}/version.txt"
    git -C "${repository}" commit --quiet --all --message "advance main"
    commit="$(git -C "${repository}" rev-parse --short=7 HEAD)"

    while IFS='|' read -r reference expected; do
        (cd "${repository}" && GITHUB_REF="${reference}" bash "${TAG_PARSER}") \
            > "${environment_file}"
        if ! grep -Fxq "GIT_VERSION=${expected}" "${environment_file}"; then
            fail_test "build for '${reference}' does not report ${expected}"
        fi
    done <<EOF
refs/heads/main|edge-${commit}
refs/pull/123/merge|pr-123-${commit}
refs/tags/v0.62.0-rc.5|v0.62.0-rc.5
|edge-${commit}
EOF

    printf 'local\n' > "${repository}/version.txt"
    (cd "${repository}" && GITHUB_REF="" bash "${TAG_PARSER}") \
        > "${environment_file}"
    if ! grep -Fxq "GIT_VERSION=edge-${commit}-dirty" "${environment_file}"; then
        fail_test "build with local changes does not report them"
    fi

    cat > "${makefile}" <<EOF
include ${VERSION_MAKEFILE}
print-git-version: ; @echo \$(GIT_VERSION)
EOF
    actual="$(
        unset GIT_VERSION MAKEFLAGS REL_VERSION
        make --no-print-directory -s -C "${repository}" -f "${makefile}" \
            print-git-version
    )"
    if [[ "${actual}" != "edge-${commit}-dirty" ]]; then
        fail_test "build/version.mk reports ${actual}, not edge-${commit}-dirty"
    fi
}

assert_runbook_uses_dotted_rc() {
    local legacy_lines
    local version

    legacy_lines="$(grep -nE 'rc[0-9]' "${RUNBOOK}" || true)"
    if [[ -n "${legacy_lines}" ]]; then
        fail_test "release runbook shows legacy RC identifiers:"$'\n'"${legacy_lines}"
    fi

    while read -r version; do
        assert_radius_valid "${version#v}"
        if is_legacy_rc_version "${version#v}"; then
            fail_test "release runbook example uses a legacy RC version: ${version}"
        fi
    done < <(grep -oE "version: 'v[0-9][^']*'" "${RUNBOOK}" | grep -oE "v[0-9][^']*")
}

assert_plan_contract() {
    local channel expected actual

    while IFS='|' read -r channel expected; do
        actual="$(radius_release_plan_contract "${channel}")"
        if [[ "${actual}" != "${expected}" ]]; then
            fail_test "channel ${channel} uses plan contract ${actual}, not ${expected}"
        fi
    done <<'EOF'
0.60|1
0.63|1
0.64|2
0.100|2
1.0|2
EOF
    for channel in 0.64.0 v0.64 0. 064 abc; do
        if radius_release_plan_contract "${channel}" >/dev/null 2>&1; then
            fail_test "plan contract accepted invalid channel ${channel}"
        fi
    done
}

assert_sibling_names() {
    local channel expected actual

    while IFS='|' read -r channel expected; do
        actual="$(radius_release_sibling_names "${channel}")"
        if [[ "${actual}" != "${expected}" ]]; then
            fail_test "channel ${channel} lists siblings ${actual}, not ${expected}"
        fi
    done <<'EOF'
0.63|["recipes","dashboard","bicep-types-aws"]
0.64|["recipes","dashboard","bicep-types-aws","deployment-engine"]
1.0|["recipes","dashboard","bicep-types-aws","deployment-engine"]
EOF
    if radius_release_sibling_names 0.64.0 >/dev/null 2>&1; then
        fail_test "sibling list accepted an invalid channel"
    fi
}

main() {
    TEMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/release-version-format-test-XXXXXX")"

    assert_plan_contract
    assert_sibling_names
    assert_tag_parser "0.61.0-rc.1"
    assert_tag_parser "0.60.0-rc3"
    assert_workflow_environment
    assert_build_version

    assert_radius_valid "0.61.0"
    assert_radius_valid "0.61.0-rc.1"
    assert_radius_valid "0.60.0-rc3"
    assert_radius_invalid "v0.61.0-rc.1"
    assert_radius_invalid "0.61.0-beta.1"
    assert_radius_invalid "0.61.0-rc.0"
    assert_radius_invalid "0.61.0-rc0"
    assert_radius_invalid "0.61.0-rc.01"
    assert_radius_invalid "0.61.0-rc..1"
    assert_radius_invalid "0.61.0-rc_1"
    assert_radius_invalid "0.61.0-rc.2+build.7"
    if [[ "$(canonical_radius_rc_version "0.60.0-rc3")" != "0.60.0-rc.3" ]]; then
        fail_test "legacy RC canonicalization failed"
    fi
    assert_policy_callers
    assert_runbook_uses_dotted_rc

    echo "release version format and workflow metadata tests passed"
}

main "$@"
