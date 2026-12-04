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
readonly SCRIPT="${SCRIPT_DIR}/validate-release-plan.sh"

TEST_ROOT=""
REPO=""
BASE_SHA=""
HEAD_DIR=""
EXPECTED_DIR=""
EXPECTED_PLAN=""
EXPECTED_BACKPORTS=""
SIBLING_ROOT=""
RECIPES_COMMIT=""
DASHBOARD_COMMIT=""
AWS_COMMIT=""
DE_COMMIT=""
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

write_plan() {
    local product_commit="$1"

    cat > "${EXPECTED_PLAN}" << EOF
schemaVersion: 2
changelogPolicy: stable-only
version: v0.61.0-rc.1
releaseType: rc
channel: "0.61"
releaseDate: 2026-08-24
chartVersion: 0.61.0-rc.1
source:
  productRef: HEAD
  productCommit: ${product_commit}
  releaseCommit: null
  releaseCommitResolution: release PR squash commit on main
releaseBranch: release/0.61
releasePlanPath: .github/release-plans/v0.61.0-rc.1.yaml
previousVersion: v0.60.0
siblingRepositories: [{name: recipes, repository: radius-project/recipes,
        sourceRef: main, sourceCommit: "${RECIPES_COMMIT}"},
    {name: dashboard, repository: radius-project/dashboard,
        sourceRef: main, sourceCommit: "${DASHBOARD_COMMIT}"},
    {name: bicep-types-aws, repository: radius-project/bicep-types-aws,
        sourceRef: main, sourceCommit: "${AWS_COMMIT}"}]
expectedOutputs:
  repository: radius-project/radius
includedBackports: []
EOF
}

create_sibling_repository() {
    local name="$1"
    local origin="${SIBLING_ROOT}/${name}.git"
    local seed="${SIBLING_ROOT}/${name}-seed"

    git init -q --bare "${origin}"
    git init -q -b main "${seed}"
    git -C "${seed}" config user.name "Radius Test"
    git -C "${seed}" config user.email "test@example.com"
    git -C "${seed}" config commit.gpgsign false
    printf '%s main\n' "${name}" > "${seed}/state.txt"
    git -C "${seed}" add state.txt
    git -C "${seed}" commit -q -m "Initial ${name} state"
    git -C "${seed}" remote add origin "${origin}"
    git -C "${seed}" push -q origin main
}

advance_sibling_main() {
    local name="$1"
    local seed="${SIBLING_ROOT}/${name}-seed"

    printf '%s later\n' "${name}" >> "${seed}/state.txt"
    git -C "${seed}" commit -q -am "Later ${name} change"
    git -C "${seed}" push -q origin main
}

sibling_main_commit() {
    git --git-dir="${SIBLING_ROOT}/$1.git" rev-parse main
}

# Commits the staged bicep-types-aws change and plans that commit.
plan_aws_change() {
    local seed="${SIBLING_ROOT}/bicep-types-aws-seed"

    git -C "${seed}" commit -q -m "Change radius path"
    git -C "${seed}" push -q origin main
    AWS_COMMIT="$(sibling_main_commit bicep-types-aws)"
    write_plan "${BASE_SHA}"
    wrap_body
    cp "${EXPECTED_PLAN}" \
        "${HEAD_DIR}/.github/release-plans/v0.61.0-rc.1.yaml"
}

pin_aws_radius() {
    git -C "${SIBLING_ROOT}/bicep-types-aws-seed" update-index --add \
        --cacheinfo "160000,$1,radius"
    local seed="${SIBLING_ROOT}/bicep-types-aws-seed"

    if [[ ! -f "${seed}/.gitmodules" ]]; then
        cat > "${seed}/.gitmodules" <<'EOF'
[submodule "radius"]
    path = radius
    url = https://github.com/radius-project/radius.git
EOF
        git -C "${seed}" add .gitmodules
    fi
    plan_aws_change
}

wrap_body() {
    {
        echo '## Release plan'
        echo
        echo '<!-- radius-release-plan:start -->'
        echo '```yaml'
        cat "${EXPECTED_PLAN}"
        echo '```'
        echo '<!-- radius-release-plan:end -->'
    } > "${REPO}/body.md"
}

setup_repo() {
    REPO="${TEST_ROOT}/repo"
    HEAD_DIR="${TEST_ROOT}/head"
    EXPECTED_DIR="${TEST_ROOT}/expected"
    EXPECTED_PLAN="${TEST_ROOT}/expected-plan.yaml"
    EXPECTED_BACKPORTS="${TEST_ROOT}/expected-backports.json"
    SIBLING_ROOT="${TEST_ROOT}/siblings"
    FAKE_PREPARE="${TEST_ROOT}/fake-prepare.sh"
    rm -rf "${REPO}" "${HEAD_DIR}" "${EXPECTED_DIR}" "${SIBLING_ROOT}"
    mkdir -p "${REPO}" "${SIBLING_ROOT}"
    create_sibling_repository recipes
    create_sibling_repository dashboard
    create_sibling_repository bicep-types-aws
    RECIPES_COMMIT="$(sibling_main_commit recipes)"
    DASHBOARD_COMMIT="$(sibling_main_commit dashboard)"
    AWS_COMMIT="$(sibling_main_commit bicep-types-aws)"
    git -C "${REPO}" init -q -b main
    git -C "${REPO}" config user.name "Radius Test"
    git -C "${REPO}" config user.email "test@example.com"
    git -C "${REPO}" config commit.gpgsign false
    git -C "${REPO}" config tag.gpgsign false
    cat > "${REPO}/versions.yaml" << 'EOF'
supported:
  - channel: '0.60'
    version: 'v0.60.0'
deprecated: []
EOF
    printf '# Changelog\n\n## [Unreleased]\n' > "${REPO}/CHANGELOG.md"
    git -C "${REPO}" add versions.yaml CHANGELOG.md
    git -C "${REPO}" commit -q -m "chore: initial"
    git -C "${REPO}" tag v0.60.0
    BASE_SHA="$(git -C "${REPO}" rev-parse HEAD)"
    write_plan "${BASE_SHA}"
    wrap_body
    printf '%s\n' \
        '[".github/release-plans/v0.61.0-rc.1.yaml","docs/release-notes/v0.61.0-rc.1.md","versions.yaml"]' \
        > "${REPO}/files.json"

    mkdir -p "${EXPECTED_DIR}/docs/release-notes" \
        "${HEAD_DIR}/.github/release-plans"
    cat > "${EXPECTED_DIR}/versions.yaml" << 'EOF'
supported:
  - channel: "0.61"
    version: v0.61.0-rc.1
deprecated:
  - channel: '0.60'
    version: 'v0.60.0'
EOF
    cp "${REPO}/CHANGELOG.md" "${EXPECTED_DIR}/CHANGELOG.md"
    cat > "${EXPECTED_DIR}/docs/release-notes/v0.61.0-rc.1.md" << 'EOF'
## Announcing Radius v0.61.0-rc.1

## Highlights

<!-- CURATE HIGHLIGHTS -->

## Upgrading to Radius v0.61.0-rc.1

<!-- CURATE UPGRADING -->

## Full changelog

### Fixed

- Fix release preparation
EOF
    cp -R "${EXPECTED_DIR}/." "${HEAD_DIR}/"
    cp "${EXPECTED_PLAN}" \
        "${HEAD_DIR}/.github/release-plans/v0.61.0-rc.1.yaml"
    printf '[]\n' > "${EXPECTED_BACKPORTS}"
    cat > "${FAKE_PREPARE}" << 'EOF'
#!/bin/bash
set -euo pipefail
output_dir=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        --output-dir) output_dir="$2"; shift 2 ;;
        *) shift ;;
    esac
done
mkdir -p "${output_dir}" docs/release-notes
mkdir -p .github/release-plans
cp "${EXPECTED_RELEASE_DIR}/versions.yaml" versions.yaml
cp "${EXPECTED_RELEASE_DIR}/CHANGELOG.md" CHANGELOG.md
cp "${EXPECTED_RELEASE_DIR}/docs/release-notes/v0.61.0-rc.1.md" \
    docs/release-notes/v0.61.0-rc.1.md
cp "${EXPECTED_PLAN_FILE}" "${output_dir}/release-plan.yaml"
cp "${EXPECTED_PLAN_FILE}" \
    .github/release-plans/v0.61.0-rc.1.yaml
EOF
    chmod +x "${FAKE_PREPARE}"
}

run_with_fixture() {
    local status

    pushd "${REPO}" > /dev/null
    set +e
    PREPARE_RELEASE_SCRIPT="${FAKE_PREPARE}" \
        EXPECTED_BACKPORTS_FILE="${EXPECTED_BACKPORTS}" \
        SIBLING_REPOSITORY_ROOT="${SIBLING_ROOT}" \
        EXPECTED_RELEASE_DIR="${EXPECTED_DIR}" \
        EXPECTED_PLAN_FILE="${EXPECTED_PLAN}" \
        "$@"
    status=$?
    set -e
    popd > /dev/null
    return "${status}"
}

run_validator() {
    run_with_fixture bash "${SCRIPT}" \
        --body-file body.md --files-file files.json \
        --base-sha "${BASE_SHA}" --head-dir "${HEAD_DIR}" \
        --repository radius-project/radius \
        --backports-file "${EXPECTED_BACKPORTS}"
}

run_snapshot_tests() {
    SNAPSHOT_SOURCE_DIR="${HEAD_DIR}" SNAPSHOT_BASE_SHA="${BASE_SHA}" \
        run_with_fixture node --test "$@" \
        "${SCRIPT_DIR}/release-plan-snapshot_test.mjs"
}

test_workflow_snapshots() {
    if ! run_snapshot_tests; then
        fail_test "workflow snapshots must satisfy the validator input contract"
        return
    fi
    ((++PASS))
}

test_accepts_generated_plan() {
    if ! run_validator > /dev/null; then
        fail_test "expected the generated plan to pass"
        return
    fi
    ((++PASS))
}

test_rejects_pending_supported_release() {
    local output status=0

    git -C "${REPO}" tag -d v0.60.0 > /dev/null
    output="$(run_validator 2>&1)" || status=$?
    if [[ "${status}" == 0 || "${output}" != *"supported release v0.60.0 has no tag"* ]]; then
        fail_test "an open plan must not bypass the pending-release prerequisite: ${output}"
        return
    fi
    git -C "${REPO}" tag v0.60.0
    if ! run_validator > /dev/null; then
        fail_test "the plan should become valid after the previous release is tagged"
        return
    fi
    ((++PASS))
}

test_accepts_curated_note_sections() {
    sed -i 's/<!-- CURATE HIGHLIGHTS -->/A curated highlight./' \
        "${HEAD_DIR}/docs/release-notes/v0.61.0-rc.1.md"
    sed -i 's/<!-- CURATE UPGRADING -->/Run the documented upgrade command./' \
        "${HEAD_DIR}/docs/release-notes/v0.61.0-rc.1.md"
    if ! run_validator > /dev/null; then
        fail_test "expected curated note sections to pass"
        return
    fi
    ((++PASS))
}

# Execute the preparation step with a local contrib main and a fixed PR head.
final_recipe_step() (
    cd "${SCRIPT_DIR}/../.."
    export EXISTING="$1" EXISTING_HEAD="${BASE_SHA}" VERSION=v0.61.0
    export GITHUB_REPOSITORY=radius-project/radius RUNNER_TEMP="${TEST_ROOT}"
    export GITHUB_OUTPUT="${TEST_ROOT}/recipe-output" PLAN_FROM_API="${2:-}"
    export SIBLING_REPOSITORY_ROOT="${SIBLING_ROOT}"
    # shellcheck disable=SC2329 # Invoked by the workflow step in a child shell.
    gh() {
        if [[ "$*" == 'api repos/radius-project/resource-types-contrib/git/ref/heads/main --jq .object.sha' ]]; then
            git --git-dir="${SIBLING_REPOSITORY_ROOT}/resource-types-contrib.git" rev-parse main
            return
        fi
        [[ "${!#}" == "repos/${GITHUB_REPOSITORY}/contents/.github/release-plans/${VERSION}.yaml?ref=${EXISTING_HEAD}" ]] || return 1
        cat "${PLAN_FROM_API}"
    }
    export -f gh
    : > "${GITHUB_OUTPUT}"
    bash -euo pipefail -c "$(yq -r '.jobs.prepare.steps[] |
        select(.id == "recipe-source") | .run' .github/workflows/prepare-release.yaml)" || exit 1
    sed -n 's/^commit=//p' "${GITHUB_OUTPUT}"
)

test_real_preparation_contract() {
    local release_type="${1:-rc}" version="v0.61.0-rc.1" recipe_commit="" mutation
    local output="${TEST_ROOT}/prepared"
    local siblings="${TEST_ROOT}/planned-siblings.json"
    local log="${TEST_ROOT}/validation.log"

    if [[ "${release_type}" == final ]]; then
        version="v0.61.0"
        yq -i '.supported[0] = {"channel":"0.61","version":"v0.61.0-rc.1"}' \
            "${REPO}/versions.yaml"
        printf '["CHANGELOG.md",".github/release-plans/%s.yaml","docs/release-notes/%s.md","versions.yaml"]\n' \
            "${version}" "${version}" > "${REPO}/files.json"
        create_sibling_repository resource-types-contrib
        recipe_commit="$(final_recipe_step false)"
        advance_sibling_main resource-types-contrib
    fi
    local notes="docs/release-notes/${version}.md"
    local plan=".github/release-plans/${version}.yaml"
    mkdir -p "${REPO}/docs/release-notes" "${REPO}/.github/release-parity"
    cp "${SCRIPT_DIR}/../../cliff.toml" "${REPO}/cliff.toml"
    cp "${SCRIPT_DIR}/../../docs/release-notes/"template*.md \
        "${REPO}/docs/release-notes/"
    printf '{"repository":"radius-project/radius"}\n' \
        > "${REPO}/.github/release-parity/targets.json"
    cat > "${REPO}/CHANGELOG.md" << 'EOF'
# Changelog

## [Unreleased]

[Unreleased]: https://github.com/radius-project/radius/compare/v0.60.0...HEAD
EOF
    git -C "${REPO}" add CHANGELOG.md cliff.toml docs .github versions.yaml
    git -C "${REPO}" commit -q -m "Legacy release change (#201)"
    BASE_SHA="$(git -C "${REPO}" rev-parse HEAD)"
    if [[ "${release_type}" == final ]]; then
        git -C "${REPO}" tag v0.61.0-rc.1
        git -C "${REPO}" update-ref refs/remotes/origin/release/0.61 HEAD
    fi
    yq -o=json '.siblingRepositories' "${EXPECTED_PLAN}" > "${siblings}"
    FAKE_PREPARE="${SCRIPT_DIR}/prepare-release.sh"
    if ! GITHUB_TOKEN="" RECIPE_SOURCE_COMMIT="${recipe_commit}" \
        DOCS_SOURCE_COMMIT=dddddddddddddddddddddddddddddddddddddddd \
        SAMPLES_SOURCE_COMMIT=5555555555555555555555555555555555555555 \
        run_with_fixture bash "${FAKE_PREPARE}" \
            --release-type "${release_type}" --channel 0.61 \
            --release-date 2026-08-24 \
            --backports-file "${EXPECTED_BACKPORTS}" \
            --sibling-repositories-file "${siblings}" \
            --output-dir "${output}" > "${log}" 2>&1; then
        cat "${log}"
        fail_test "real release preparation failed"
        return
    fi
    cp "${output}/release-plan.yaml" "${EXPECTED_PLAN}"
    wrap_body
    cp "${REPO}/versions.yaml" "${REPO}/CHANGELOG.md" "${HEAD_DIR}/"
    cp "${REPO}/${notes}" "${HEAD_DIR}/${notes}"
    cp "${REPO}/${plan}" "${HEAD_DIR}/${plan}"
    git -C "${REPO}" show HEAD:versions.yaml > "${REPO}/versions.yaml"
    git -C "${REPO}" show HEAD:CHANGELOG.md > "${REPO}/CHANGELOG.md"
    if ! GITHUB_TOKEN="" run_validator > "${log}" 2>&1; then
        cat "${log}"
        fail_test "real prepared output must pass trusted regeneration"
        return
    fi
    if [[ "${release_type}" == final ]]; then
        if [[ "$(final_recipe_step true "${EXPECTED_PLAN}")" != "${recipe_commit}" ]]; then
            fail_test "an open final must reuse its recipe source after contrib main advances"
            return
        fi
        # A conflicting first value is lost if the committed YAML is parsed as a JSON object.
        sed -i '1i recipeSourceCommit: main' "${HEAD_DIR}/${plan}"
        if GITHUB_TOKEN="" run_validator > "${log}" 2>&1; then
            fail_test "an ambiguous committed recipe pin passed validation"
            return
        fi
        cp "${HEAD_DIR}/${plan}" "${EXPECTED_PLAN}"
        wrap_body
        if GITHUB_TOKEN="" run_validator > "${log}" 2>&1; then
            fail_test "matching duplicate recipe pins in the body and file passed validation"
            return
        fi
        for mutation in 'del(.recipeSourceCommit)' \
            '.recipeSourceCommit = "main"' \
            '.recipeSourceCommit = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"' \
            'del(.docsSourceCommit)' \
            '.samplesSourceCommit = "edge"'; do
            yq "${mutation}" "${output}/release-plan.yaml" > "${EXPECTED_PLAN}"
            wrap_body
            cp "${EXPECTED_PLAN}" "${HEAD_DIR}/${plan}"
            if GITHUB_TOKEN="" run_validator > "${log}" 2>&1; then
                fail_test "final regeneration accepted ${mutation}"
                return
            fi
            if ! grep -Eq 'recipeSourceCommit|not reachable from resource-types-contrib|docsSourceCommit and samplesSourceCommit' "${log}"; then
                cat "${log}"
                fail_test "final regeneration must reject ${mutation}"
                return
            fi
        done
        ((++PASS))
        return
    fi
    if ! GITHUB_TOKEN="" run_snapshot_tests \
        --test-name-pattern='materializes stable-only RC'; then
        fail_test "real prepared output must pass through both workflow snapshots"
        return
    fi
    sed -i \
        -e 's/^## Highlights$/&\n\nA curated highlight./' \
        -e 's/^## Upgrading to Radius .*$/&\n\nCurated upgrade guidance./' \
        "${HEAD_DIR}/${notes}"
    if ! GITHUB_TOKEN="" run_validator > "${log}" 2>&1; then
        cat "${log}"
        fail_test "real output must still allow Highlights and Upgrading curation"
        return
    fi
    printf 'later product change\n' >"${REPO}/product.txt"
    git -C "${REPO}" add product.txt
    git -C "${REPO}" commit -q -m "feat: after the release cutoff"
    BASE_SHA="$(git -C "${REPO}" rev-parse HEAD)"
    if ! GITHUB_TOKEN="" run_validator >"${log}" 2>&1; then
        cat "${log}"
        fail_test "main advancement must not invalidate a frozen first RC"
        return
    fi
    sed -i 's/Keep a Changelog 1.1.0/Unsupported convention/' \
        "${HEAD_DIR}/${notes}"
    if GITHUB_TOKEN="" run_validator > "${log}" 2>&1 \
                                                    || ! grep -Fq 'release notes differ outside Highlights or Upgrading' "${log}"; then
        cat "${log}"
        fail_test "the generated attribution must not be a curated section"
        return
    fi
    ((++PASS))
}

test_rejects_product_commit_drift() {
    sed -i "s/${BASE_SHA}/$(printf 'f%.0s' {1..40})/" "${REPO}/body.md"
    if run_validator > /dev/null 2>&1; then
        fail_test "expected product commit drift to fail"
        return
    fi
    ((++PASS))
}

test_rejects_unexpected_file() {
    jq '. + ["unrelated.txt"]' "${REPO}/files.json" \
        > "${REPO}/files.json.tmp"
    mv "${REPO}/files.json.tmp" "${REPO}/files.json"
    if run_validator > /dev/null 2>&1; then
        fail_test "expected an unrelated changed file to fail"
        return
    fi
    ((++PASS))
}

test_rejects_rc_changelog_file() {
    jq '. + ["CHANGELOG.md"]' "${REPO}/files.json" \
        > "${REPO}/files.json.tmp"
    mv "${REPO}/files.json.tmp" "${REPO}/files.json"
    if run_validator > /dev/null 2>&1; then
        fail_test "a new RC plan must not change the root changelog"
        return
    fi
    ((++PASS))
}

test_requires_new_preparation_policy() {
    sed -i '/changelogPolicy:/d' "${REPO}/body.md"
    if run_validator > /dev/null 2>&1; then
        fail_test "an open legacy preparation must be regenerated"
        return
    fi
    ((++PASS))
}

test_rejects_tampered_versions() {
    yq -i '.supported[0].version = "v9.9.9"' "${HEAD_DIR}/versions.yaml"
    if run_validator > /dev/null 2>&1; then
        fail_test "expected tampered versions.yaml to fail"
        return
    fi
    ((++PASS))
}

test_rejects_tampered_changelog() {
    printf '\n- Unplanned entry\n' >> "${HEAD_DIR}/CHANGELOG.md"
    if run_validator > /dev/null 2>&1; then
        fail_test "expected a tampered changelog to fail"
        return
    fi
    ((++PASS))
}

test_rejects_tampered_generated_notes() {
    sed -i 's/Fix release preparation/Replace generated content/' \
        "${HEAD_DIR}/docs/release-notes/v0.61.0-rc.1.md"
    if run_validator > /dev/null 2>&1; then
        fail_test "expected generated note changes to fail"
        return
    fi
    ((++PASS))
}

test_rejects_tampered_output_contract() {
    sed -i 's|radius-project/radius|other/repository|' "${REPO}/body.md"
    if run_validator > /dev/null 2>&1; then
        fail_test "expected a tampered output contract to fail"
        return
    fi
    ((++PASS))
}

test_rejects_tampered_committed_plan() {
    yq -i '.previousVersion = "v9.9.9"' \
        "${HEAD_DIR}/.github/release-plans/v0.61.0-rc.1.yaml"
    if run_validator > /dev/null 2>&1; then
        fail_test "expected a tampered committed plan to fail"
        return
    fi
    ((++PASS))
}

test_rejects_tampered_backports() {
    sed -i 's/includedBackports: \[\]/includedBackports: [{source_pr: 1, backport_merged: true}]/' \
        "${REPO}/body.md"
    if run_validator > /dev/null 2>&1; then
        fail_test "expected a tampered backport list to fail"
        return
    fi
    ((++PASS))
}

test_rejects_live_backport_state_drift() {
    cat > "${EXPECTED_BACKPORTS}" << 'EOF'
[{"source_pr":123,"backport_merged":true}]
EOF
    if run_validator > /dev/null 2>&1; then
        fail_test "expected live backport state drift to fail"
        return
    fi
    ((++PASS))
}

test_requires_fresh_backport_input() {
    local output status data

    for data in missing invalid object; do
        case "${data}" in
            missing) rm "${EXPECTED_BACKPORTS}" ;;
            invalid) printf 'not JSON\n' > "${EXPECTED_BACKPORTS}" ;;
            object) printf '{}\n' > "${EXPECTED_BACKPORTS}" ;;
        esac
        status=0
        output="$(run_validator 2>&1)" || status=$?
        if [[ "${status}" == 0 || "${output}" != *"backports file"* ]]; then
            fail_test "${data} backport input must fail explicitly: ${output}"
            return
        fi
    done
    ((++PASS))
}

test_accepts_sibling_branch_advance() {
    advance_sibling_main recipes
    if ! run_validator > /dev/null; then
        fail_test "expected a sibling branch that advanced after planning to pass"
        return
    fi
    ((++PASS))
}

test_rejects_unreachable_planned_sibling_commit() {
    local unreachable="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

    sed -i "s/${RECIPES_COMMIT}/${unreachable}/" "${REPO}/body.md" \
        "${EXPECTED_PLAN}" "${HEAD_DIR}/.github/release-plans/v0.61.0-rc.1.yaml"
    if run_validator > /dev/null 2>&1; then
        fail_test "expected an unreachable planned sibling commit to fail"
        return
    fi
    ((++PASS))
}

# Moves the fixture to the first channel with release contract 2 and plans the
# Deployment Engine alongside the other siblings.
retarget_to_unified_channel() {
    local file old_base

    create_sibling_repository deployment-engine
    DE_COMMIT="$(sibling_main_commit deployment-engine)"
    mv "${HEAD_DIR}/.github/release-plans/v0.61.0-rc.1.yaml" \
        "${HEAD_DIR}/.github/release-plans/v0.64.0-rc.1.yaml"
    mv "${HEAD_DIR}/docs/release-notes/v0.61.0-rc.1.md" \
        "${HEAD_DIR}/docs/release-notes/v0.64.0-rc.1.md"
    mv "${EXPECTED_DIR}/docs/release-notes/v0.61.0-rc.1.md" \
        "${EXPECTED_DIR}/docs/release-notes/v0.64.0-rc.1.md"
    for file in "${EXPECTED_PLAN}" "${EXPECTED_DIR}/versions.yaml" \
        "${HEAD_DIR}/versions.yaml" "${FAKE_PREPARE}" \
        "${EXPECTED_DIR}/docs/release-notes/v0.64.0-rc.1.md" \
        "${HEAD_DIR}/docs/release-notes/v0.64.0-rc.1.md" \
        "${HEAD_DIR}/.github/release-plans/v0.64.0-rc.1.yaml" \
        "${REPO}/files.json" "${REPO}/versions.yaml"; do
        sed -i -e 's/0\.60/0.63/g' -e 's/0\.61/0.64/g' "${file}"
    done
    # The first RC of a channel must follow the latest stable release.
    old_base="${BASE_SHA}"
    git -C "${REPO}" commit -q --amend --no-edit -a
    git -C "${REPO}" tag -d v0.60.0 > /dev/null
    git -C "${REPO}" tag v0.63.0
    BASE_SHA="$(git -C "${REPO}" rev-parse HEAD)"
    for file in "${EXPECTED_PLAN}" "${REPO}/body.md" \
        "${HEAD_DIR}/.github/release-plans/v0.64.0-rc.1.yaml"; do
        sed -i "s/${old_base}/${BASE_SHA}/g" "${file}"
    done
    DE_COMMIT="${DE_COMMIT}" yq -i '
        .releaseContractVersion = 2 |
        .siblingRepositories += [{"name": "deployment-engine",
            "repository": "radius-project/deployment-engine",
            "sourceRef": "main", "sourceCommit": strenv(DE_COMMIT)}]' \
        "${EXPECTED_PLAN}"
    wrap_body
    cp "${EXPECTED_PLAN}" \
        "${HEAD_DIR}/.github/release-plans/v0.64.0-rc.1.yaml"
}

test_accepts_contract_two_plan() {
    local output

    retarget_to_unified_channel
    if ! output="$(run_validator 2>&1)"; then
        fail_test "expected a unified-contract plan to pass: ${output}"
        return
    fi
    advance_sibling_main deployment-engine
    if ! output="$(run_validator 2>&1)"; then
        fail_test "a Deployment Engine branch that advanced after planning must pass: ${output}"
        return
    fi
    ((++PASS))
}

test_rejects_unreachable_deployment_engine_commit() {
    local output status=0

    retarget_to_unified_channel
    sed -i "s/${DE_COMMIT}/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/" \
        "${REPO}/body.md" "${EXPECTED_PLAN}" \
        "${HEAD_DIR}/.github/release-plans/v0.64.0-rc.1.yaml"
    output="$(run_validator 2>&1)" || status=$?
    if [[ "${status}" == 0 || "${output}" != *"planned deployment-engine commit"* ]]; then
        fail_test "an unreachable Deployment Engine commit must fail: ${output}"
        return
    fi
    ((++PASS))
}

test_rejects_contract_two_plan_without_deployment_engine() {
    local output status=0

    retarget_to_unified_channel
    yq -i 'del(.siblingRepositories[3])' "${EXPECTED_PLAN}"
    wrap_body
    cp "${EXPECTED_PLAN}" \
        "${HEAD_DIR}/.github/release-plans/v0.64.0-rc.1.yaml"
    output="$(run_validator 2>&1)" || status=$?
    if [[ "${status}" == 0 || "${output}" != *"sibling repository state is invalid"* ]]; then
        fail_test "a unified-contract plan must cover the Deployment Engine: ${output}"
        return
    fi
    ((++PASS))
}

test_rejects_legacy_plan_with_deployment_engine() {
    local output status=0

    create_sibling_repository deployment-engine
    DE_COMMIT="$(sibling_main_commit deployment-engine)" yq -i '
        .siblingRepositories += [{"name": "deployment-engine",
            "repository": "radius-project/deployment-engine",
            "sourceRef": "main", "sourceCommit": strenv(DE_COMMIT)}]' \
        "${EXPECTED_PLAN}"
    wrap_body
    cp "${EXPECTED_PLAN}" \
        "${HEAD_DIR}/.github/release-plans/v0.61.0-rc.1.yaml"
    output="$(run_validator 2>&1)" || status=$?
    if [[ "${status}" == 0 || "${output}" != *"sibling repository state is invalid"* ]]; then
        fail_test "a legacy-contract plan must not add the Deployment Engine: ${output}"
        return
    fi
    ((++PASS))
}

test_accepts_matching_radius_pin() {
    pin_aws_radius "${BASE_SHA}"
    if ! run_validator > /dev/null; then
        fail_test "expected a bicep-types-aws pin that matches the product commit to pass"
        return
    fi
    ((++PASS))
}

test_notes_missing_radius_pin() {
    local output

    if ! output="$(run_validator 2>&1)"; then
        fail_test "expected bicep-types-aws without a radius submodule to pass: ${output}"
        return
    fi
    if [[ "${output}" != *"::notice::bicep-types-aws commit ${AWS_COMMIT} has no radius submodule"* ]]; then
        fail_test "expected a notice for the missing radius submodule: ${output}"
        return
    fi
    ((++PASS))
}

expect_radius_pin_failure() {
    local expected="$1"
    local output status=0

    output="$(run_validator 2>&1)" || status=$?
    if [[ "${status}" == 0 || "${output}" != *"${expected}"* ||
        "${output}" != *"#verify-the-approved-aws-source"* ]]; then
        fail_test "expected failure containing '${expected}': ${output}"
        return
    fi
    ((++PASS))
}

test_rejects_mismatched_radius_pin() {
    local pinned="bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

    pin_aws_radius "${pinned}"
    expect_radius_pin_failure "pins Radius ${pinned}, but this release ships Radius ${BASE_SHA}"
}

test_verifies_proposed_radius_pin() {
    local seed="${SIBLING_ROOT}/bicep-types-aws-seed" tree before output
    mkdir -p "${REPO}/.github/scripts" "${REPO}/.github/workflows"
    cp "${SCRIPT_DIR}/aws-pin-receipt.mjs" "${REPO}/.github/scripts/"
    cp "${SCRIPT_DIR}/stage-release-bicep.mjs" "${REPO}/.github/scripts/"
    cp "${SCRIPT_DIR}/verify-release-manifest.mjs" "${REPO}/.github/scripts/"
    cp "${SCRIPT_DIR}/verify-release-publication.sh" "${REPO}/.github/scripts/"
    cp "${SCRIPT_DIR}/../workflows/build-release.yaml" \
        "${REPO}/.github/workflows/"
    git -C "${REPO}" add .github
    git -C "${REPO}" commit -qm "Install tag-owned AWS receipt readers"
    BASE_SHA="$(git -C "${REPO}" rev-parse HEAD)"
    pin_aws_radius bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
    before="$(git --git-dir="${SIBLING_ROOT}/bicep-types-aws.git" show-ref)"
    tree="$(GIT_INDEX_FILE="${TEST_ROOT}/expected-pin-index" git -C "${seed}" \
        read-tree HEAD && GIT_INDEX_FILE="${TEST_ROOT}/expected-pin-index" \
        git -C "${seed}" update-index --cacheinfo "160000,${BASE_SHA},radius" &&
        GIT_INDEX_FILE="${TEST_ROOT}/expected-pin-index" git -C "${seed}" write-tree)"
    PRODUCT="${BASE_SHA}" TREE="${tree}" yq -i \
        '.siblingRepositories[2].radiusPin = {"productCommit":strenv(PRODUCT),"expectedTree":strenv(TREE)}' \
        "${EXPECTED_PLAN}"
    wrap_body
    cp "${EXPECTED_PLAN}" "${HEAD_DIR}/.github/release-plans/v0.61.0-rc.1.yaml"
    if ! output="$(run_validator 2>&1)"; then
        fail_test "valid pre-approval AWS intent failed: ${output}"
        return
    fi
    if [[ "$(git --git-dir="${SIBLING_ROOT}/bicep-types-aws.git" show-ref)" != "${before}" ]]; then
        fail_test "validating the intent changed an AWS ref"
        return
    fi
    yq -i '.siblingRepositories[2].radiusPin.expectedTree = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"' "${EXPECTED_PLAN}"
    wrap_body
    cp "${EXPECTED_PLAN}" "${HEAD_DIR}/.github/release-plans/v0.61.0-rc.1.yaml"
    if output="$(run_validator 2>&1)" || [[ "${output}" != *"approved AWS pin intent"* ]]; then
        fail_test "validator accepted a tampered AWS tree: ${output}"
        return
    fi
    ((++PASS))
}

test_rejects_radius_path_without_submodule() {
    local seed="${SIBLING_ROOT}/bicep-types-aws-seed"

    printf 'not a submodule\n' > "${seed}/radius"
    git -C "${seed}" add radius
    plan_aws_change
    expect_radius_pin_failure "has a radius path that is not a submodule"
}

test_rejects_removed_radius_pin() {
    pin_aws_radius "${BASE_SHA}"
    git -C "${SIBLING_ROOT}/bicep-types-aws-seed" rm -q --cached radius
    plan_aws_change
    expect_radius_pin_failure "${AWS_COMMIT} removed its radius submodule"
}

main() {
    TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/release-plan-fixture-XXXXXX")"

    setup_repo
    if [[ "${1:-}" == "--snapshots-only" ]]; then
        run_snapshot_tests
        return
    fi
    test_workflow_snapshots
    setup_repo
    test_accepts_generated_plan
    setup_repo
    test_rejects_pending_supported_release
    setup_repo
    test_accepts_curated_note_sections
    setup_repo
    test_real_preparation_contract
    setup_repo
    test_real_preparation_contract final
    setup_repo
    test_rejects_product_commit_drift
    setup_repo
    test_rejects_unexpected_file
    setup_repo
    test_rejects_rc_changelog_file
    setup_repo
    test_requires_new_preparation_policy
    setup_repo
    test_rejects_tampered_versions
    setup_repo
    test_rejects_tampered_changelog
    setup_repo
    test_rejects_tampered_generated_notes
    setup_repo
    test_rejects_tampered_output_contract
    setup_repo
    test_rejects_tampered_committed_plan
    setup_repo
    test_rejects_tampered_backports
    setup_repo
    test_rejects_live_backport_state_drift
    setup_repo
    test_requires_fresh_backport_input
    setup_repo
    test_accepts_sibling_branch_advance
    setup_repo
    test_rejects_unreachable_planned_sibling_commit
    setup_repo
    test_accepts_contract_two_plan
    setup_repo
    test_rejects_unreachable_deployment_engine_commit
    setup_repo
    test_rejects_contract_two_plan_without_deployment_engine
    setup_repo
    test_rejects_legacy_plan_with_deployment_engine
    setup_repo
    test_accepts_matching_radius_pin
    setup_repo
    test_notes_missing_radius_pin
    setup_repo
    test_rejects_mismatched_radius_pin
    setup_repo
    test_verifies_proposed_radius_pin
    setup_repo
    test_rejects_radius_path_without_submodule
    setup_repo
    test_rejects_removed_radius_pin

    if ((FAIL > 0)); then
        echo "release plan tests failed: ${PASS} passed, ${FAIL} failed"
        exit 1
    fi

    echo "release plan tests passed (${PASS} tests)"
}

main "$@"
