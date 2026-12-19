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
readonly SCRIPT="${SCRIPT_DIR}/capture-release-sibling-commits.sh"

TEST_ROOT=""
PASS=0
FAIL=0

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

create_repository() {
    local name="$1"
    local release_channels="$2"
    local seed="${TEST_ROOT}/${name}-seed"
    local origin="${TEST_ROOT}/${name}.git"
    local channel

    git init --quiet --bare "${origin}"
    git init --quiet -b main "${seed}"
    git -C "${seed}" config user.name "Release Test"
    git -C "${seed}" config user.email "release-test@example.com"
    git -C "${seed}" config commit.gpgsign false
    printf '%s main\n' "${name}" >"${seed}/state.txt"
    git -C "${seed}" add state.txt
    git -C "${seed}" commit --quiet -m "Initial ${name} state"
    git -C "${seed}" remote add origin "${origin}"
    git -C "${seed}" push --quiet origin main
    for channel in ${release_channels}; do
        git -C "${seed}" checkout --quiet -b "release/${channel}" main
        printf '%s release\n' "${name}" >"${seed}/state.txt"
        git -C "${seed}" commit --quiet -am "Release ${name} state"
        printf '%s release backport\n' "${name}" >"${seed}/state.txt"
        git -C "${seed}" commit --quiet -am "Backport ${name} state"
        git -C "${seed}" push --quiet origin "release/${channel}"
    done
}

test_invalid_sibling_inventory() {
    local inventory="${TEST_ROOT}/release-siblings.json"
    local output variant
    cp "${SCRIPT}" "${SCRIPT_DIR}/release-version.sh" \
        "${SCRIPT_DIR}/sibling-repository.sh" "${TEST_ROOT}/"
    for variant in missing empty malformed invalid-name; do
        output="${TEST_ROOT}/${variant}.json"
        case "${variant}" in
            missing) rm -f "${inventory}" ;;
            empty) echo '[]' >"${inventory}" ;;
            malformed) echo '["recipes"] {' >"${inventory}" ;;
            invalid-name) echo '["recipes", ""]' >"${inventory}" ;;
        esac
        if SIBLING_REPOSITORY_ROOT="${TEST_ROOT}" bash "${TEST_ROOT}/${SCRIPT##*/}" \
            --channel 0.64 --output "${output}" >"${TEST_ROOT}/inventory.log" 2>&1 ||
            [[ -e "${output}" ]]; then
            fail_test "${variant} sibling inventory must stop capture without writing a plan"
        else
            ((++PASS))
        fi
    done
}

test_failed_release_lookup_does_not_fall_back() {
    local fake_bin="${TEST_ROOT}/bin"
    local real_git
    local output="${TEST_ROOT}/failed-lookup.json"

    real_git="$(command -v git)"
    mkdir -p "${fake_bin}"
    cat >"${fake_bin}/git" <<'EOF'
#!/bin/bash
if [[ "$1" == "ls-remote" && "${*: -1}" == refs/heads/release/0.61 ]]; then
    echo 'fatal: unable to access remote repository' >&2
    exit 128
fi
exec "${SIBLING_REAL_GIT}" "$@"
EOF
    chmod +x "${fake_bin}/git"
    if PATH="${fake_bin}:${PATH}" SIBLING_REAL_GIT="${real_git}" \
        SIBLING_REPOSITORY_ROOT="${TEST_ROOT}" bash "${SCRIPT}" \
        --channel 0.61 --output "${output}" >"${TEST_ROOT}/lookup.log" 2>&1; then
        fail_test "failed release lookup silently selected main"
    elif [[ -e "${output}" ]]; then
        fail_test "failed release lookup wrote a source plan"
    else
        ((++PASS))
    fi
}

main() {
    local output recipes_main dashboard_release aws_main de_release de_locked de_main

    command -v jq >/dev/null || exit 1
    TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/release-siblings-test-XXXXXX")"
    create_repository recipes ""
    create_repository dashboard "0.61"
    create_repository bicep-types-aws ""
    create_repository deployment-engine "0.61 0.64"
    output="${TEST_ROOT}/siblings.json"
    SIBLING_REPOSITORY_ROOT="${TEST_ROOT}" bash "${SCRIPT}" \
        --channel 0.61 --output "${output}" >/dev/null

    recipes_main="$(git --git-dir="${TEST_ROOT}/recipes.git" rev-parse main)"
    dashboard_release="$(
        git --git-dir="${TEST_ROOT}/dashboard.git" \
            rev-parse release/0.61
    )"
    aws_main="$(
        git --git-dir="${TEST_ROOT}/bicep-types-aws.git" rev-parse main
    )"
    # Contract 1 (before channel 0.64) keeps Deployment Engine out of the plan.
    if ! jq -e --arg recipes "${recipes_main}" \
        --arg dashboard "${dashboard_release}" --arg aws "${aws_main}" '
        map(.name) == ["recipes", "dashboard", "bicep-types-aws"] and
        (.[] | select(.name == "recipes") |
            .sourceRef == "main" and .sourceCommit == $recipes) and
        (.[] | select(.name == "dashboard") |
            .sourceRef == "release/0.61" and
            .sourceCommit == $dashboard) and
        (.[] | select(.name == "bicep-types-aws") |
            .sourceRef == "main" and .sourceCommit == $aws)
    ' "${output}" >/dev/null; then
        fail_test "captured sibling commits do not match remote branches"
    else
        ((++PASS))
    fi

    if SIBLING_REPOSITORY_ROOT="${TEST_ROOT}" bash "${SCRIPT}" \
        --channel 0.61 \
        --deployment-engine-commit "$(git --git-dir="${TEST_ROOT}/deployment-engine.git" rev-parse main)" \
        --output "${TEST_ROOT}/legacy-de.json" >/dev/null 2>&1; then
        fail_test "legacy channel accepted a Deployment Engine commit"
    else
        ((++PASS))
    fi

    # Contract 2 pins Deployment Engine to its release branch head.
    output="${TEST_ROOT}/siblings-unified.json"
    SIBLING_REPOSITORY_ROOT="${TEST_ROOT}" bash "${SCRIPT}" \
        --channel 0.64 --output "${output}" >/dev/null
    de_release="$(
        git --git-dir="${TEST_ROOT}/deployment-engine.git" \
            rev-parse release/0.64
    )"
    if ! jq -e --arg de "${de_release}" '
        map(.name) == ["recipes", "dashboard", "bicep-types-aws", "deployment-engine"] and
        (.[] | select(.name == "deployment-engine") |
            .repository == "radius-project/deployment-engine" and
            .sourceRef == "release/0.64" and .sourceCommit == $de) and
        (.[] | select(.name == "recipes") | .sourceRef == "main")
    ' "${output}" >/dev/null; then
        fail_test "unified capture did not pin the Deployment Engine branch"
    else
        ((++PASS))
    fi

    # The first RC has no Deployment Engine branch yet, so main is frozen.
    SIBLING_REPOSITORY_ROOT="${TEST_ROOT}" bash "${SCRIPT}" \
        --channel 0.65 --output "${output}" >/dev/null
    de_main="$(git --git-dir="${TEST_ROOT}/deployment-engine.git" rev-parse main)"
    if ! jq -e --arg de "${de_main}" '
        (.[] | select(.name == "deployment-engine") |
            .sourceRef == "main" and .sourceCommit == $de)
    ' "${output}" >/dev/null; then
        fail_test "absent Deployment Engine release branch did not fall back to main"
    else
        ((++PASS))
    fi

    # A final release reuses the Deployment Engine commit locked by its last
    # release candidate even after the release branch has moved on.
    de_locked="$(
        git --git-dir="${TEST_ROOT}/deployment-engine.git" rev-parse "${de_release}~1"
    )"
    output="${TEST_ROOT}/siblings-locked.json"
    SIBLING_REPOSITORY_ROOT="${TEST_ROOT}" bash "${SCRIPT}" \
        --channel 0.64 --deployment-engine-commit "${de_locked}" \
        --output "${output}" >/dev/null
    if ! jq -e --arg locked "${de_locked}" --arg branch "${de_release}" '
        (.[] | select(.name == "deployment-engine") |
            .sourceRef == "release/0.64" and
            .sourceCommit == $locked and .sourceCommit != $branch) and
        (.[] | select(.name == "recipes") | .sourceRef == "main")
    ' "${output}" >/dev/null; then
        fail_test "locked Deployment Engine commit was not preserved"
    else
        ((++PASS))
    fi

    if SIBLING_REPOSITORY_ROOT="${TEST_ROOT}" bash "${SCRIPT}" \
        --channel 0.64 --deployment-engine-commit main \
        --output "${TEST_ROOT}/invalid-de.json" >/dev/null 2>&1; then
        fail_test "non-SHA Deployment Engine commit unexpectedly passed"
    else
        ((++PASS))
    fi

    if SIBLING_REPOSITORY_ROOT="${TEST_ROOT}" bash "${SCRIPT}" \
        --channel invalid --output "${output}" >/dev/null 2>&1; then
        fail_test "invalid channel unexpectedly passed"
    else
        ((++PASS))
    fi

    test_invalid_sibling_inventory
    test_failed_release_lookup_does_not_fall_back

    if ((FAIL > 0)); then
        echo "Sibling commit tests failed: ${PASS} passed, ${FAIL} failed"
        exit 1
    fi
    echo "Sibling commit tests passed (${PASS} tests)"
}

main "$@"
