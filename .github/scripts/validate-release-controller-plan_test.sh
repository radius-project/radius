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
readonly SCRIPT="${SCRIPT_DIR}/validate-release-controller-plan.sh"

TEST_ROOT=""
REPO=""
ORIGIN=""
PASS=0
FAIL=0
LAST_OUTPUT=""
LAST_STATUS=0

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

pass_test() {
    ((++PASS))
}

init_fixture() {
    TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/controller-plan-test-XXXXXX")"
    ORIGIN="${TEST_ROOT}/origin.git"
    REPO="${TEST_ROOT}/repo"
    git init --quiet --bare "${ORIGIN}"
    git clone --quiet "${ORIGIN}" "${REPO}"
    git -C "${REPO}" config user.name "Release Test"
    git -C "${REPO}" config user.email "release-test@example.com"
    git -C "${REPO}" config commit.gpgsign false
}

write_initial_files() {
    mkdir -p "${REPO}/docs/release-notes" \
        "${REPO}/.github/release-plans"
    cat > "${REPO}/versions.yaml" << 'EOF'
supported:
  - channel: '0.60'
    version: 'v0.60.0'
deprecated: []
EOF
    printf '# Changelog\n' > "${REPO}/CHANGELOG.md"
    git -C "${REPO}" add .
    git -C "${REPO}" commit --quiet -m "Initial release state"
    git -C "${REPO}" branch -M main
    git -C "${REPO}" push --quiet -u origin main
}

write_release_files() {
    local version="$1"
    local channel="$2"

    cat > "${REPO}/versions.yaml" << EOF
supported:
  - channel: '${channel}'
    version: '${version}'
deprecated: []
EOF
    printf '# Changelog\n\n## [%s]\n' "${version#v}" \
        > "${REPO}/CHANGELOG.md"
    printf '# Radius %s\n' "${version}" \
        > "${REPO}/docs/release-notes/${version}.md"
}

write_plan() {
    local plan_file="$1"
    local version="$2"
    local release_type="$3"
    local channel="$4"
    local product_ref="$5"
    local product_commit="$6"
    local resolution="$7"
    local sibling_ref="${8:-main}"

    cat > "${plan_file}" << EOF
schemaVersion: 2
version: ${version}
releaseType: ${release_type}
channel: "${channel}"
releaseDate: "2026-08-28"
chartVersion: ${version#v}
source:
  productRef: ${product_ref}
  productCommit: ${product_commit}
  releaseCommit: null
  releaseCommitResolution: ${resolution}
releaseBranch: release/${channel}
releasePlanPath: .github/release-plans/${version}.yaml
previousVersion: v0.60.0
siblingRepositories: [{name: recipes, repository: radius-project/recipes,
        sourceRef: ${sibling_ref}, sourceCommit: "1111111111111111111111111111111111111111"},
    {name: dashboard, repository: radius-project/dashboard,
        sourceRef: ${sibling_ref}, sourceCommit: "2222222222222222222222222222222222222222"},
    {name: bicep-types-aws, repository: radius-project/bicep-types-aws,
        sourceRef: ${sibling_ref}, sourceCommit: "3333333333333333333333333333333333333333"}]
expectedOutputs:
  repository: radius-project/radius
  images:
    - name: deployment-engine
      requiredPlatforms: [linux/amd64, linux/arm/v7, linux/arm64]
includedBackports: []
EOF
}

run_validator() {
    local plan_file="$1"
    local version="$2"
    local source_pr_commit="$3"
    local release_commit="$4"
    local trigger="$5"
    local output_dir="$6"

    set +e
    LAST_OUTPUT="$({
        cd "${REPO}"
        env -u CHANNEL bash "${SCRIPT}" --plan-file "${plan_file}" \
            --version "${version}" \
            --source-pr-commit "${source_pr_commit}" \
            --release-commit "${release_commit}" \
            --trigger "${trigger}" --output-dir "${output_dir}"
    } 2>&1)"
    LAST_STATUS=$?
    set -e
}

assert_success() {
    if ((LAST_STATUS != 0)); then
        fail_test "expected success: ${LAST_OUTPUT}"
        return 1
    fi
}

assert_failure_contains() {
    local expected="$1"

    if ((LAST_STATUS == 0)); then
        fail_test "expected failure containing: ${expected}"
        return 1
    fi
    if [[ "${LAST_OUTPUT}" != *"${expected}"* ]]; then
        fail_test "missing '${expected}' in: ${LAST_OUTPUT}"
        return 1
    fi
}

assert_frozen_outputs() {
    local plan="$1"
    local output="$2"

    if ! diff -u \
        <(yq -o=json '.expectedOutputs' "${plan}" | jq -S .) \
        <(jq -S . "${output}/release-targets.json"); then
        fail_test "verification targets differ from the approved output contract"
        return 1
    fi
}

test_first_rc_resolves_squash_commit() {
    local base source plan output

    base="$(git -C "${REPO}" rev-parse HEAD)"
    write_release_files v0.61.0-rc.1 0.61
    plan="${REPO}/.github/release-plans/v0.61.0-rc.1.yaml"
    write_plan "${plan}" v0.61.0-rc.1 rc 0.61 HEAD "${base}" \
        "release PR squash commit on main"
    git -C "${REPO}" add .
    git -C "${REPO}" commit --quiet \
        -m "chore(release): prepare v0.61.0-rc.1"
    source="$(git -C "${REPO}" rev-parse HEAD)"
    git -C "${REPO}" push --quiet origin main
    output="${TEST_ROOT}/first-rc-output"

    run_validator "${plan}" v0.61.0-rc.1 "${source}" "${source}" \
        release-pr "${output}"
    assert_success || return
    assert_frozen_outputs "${plan}" "${output}" || return
    [[ "$(< "${output}/ready.txt")" == "true" ]] || {
        fail_test "first RC was not ready"
        return
    }
    [[ "$(yq -r '.source.releaseCommit' \
        "${output}/release-plan.yaml")" == "${source}" ]] || {
        fail_test "resolved plan did not record the release commit"
        return
    }
    [[ "$(< "${output}/de-image-tag.txt")" == "0.61.0-rc.1" ]] || {
        fail_test "first RC selected the wrong Deployment Engine tag"
        return
    }
    [[ "$(< "${output}/recipes-commit.txt")" == "1111111111111111111111111111111111111111" ]] || {
        fail_test "controller did not emit the frozen recipes commit"
        return
    }
    [[ "$(< "${output}/de-planned.txt")" == "false" &&
        -z "$(< "${output}/deployment-engine-commit.txt")" ]] || {
        fail_test "a legacy plan must not plan the Deployment Engine"
        return
    }
    pass_test
}

test_rejects_requested_version_mismatch() {
    local plan source

    plan="${REPO}/.github/release-plans/v0.61.0-rc.1.yaml"
    source="$(git -C "${REPO}" rev-parse main)"
    run_validator "${plan}" v0.61.0-rc.2 "${source}" "${source}" \
        dispatch "${TEST_ROOT}/mismatch-output"
    assert_failure_contains "does not match plan" || return
    pass_test
}

test_rejects_conflicting_radius_tag() {
    local plan source base

    plan="${REPO}/.github/release-plans/v0.61.0-rc.1.yaml"
    source="$(git -C "${REPO}" rev-parse main)"
    base="$(git -C "${REPO}" rev-parse "${source}^")"
    git -C "${REPO}" push --quiet origin \
        "${base}:refs/tags/v0.61.0-rc.1"
    run_validator "${plan}" v0.61.0-rc.1 "${source}" "${source}" \
        dispatch "${TEST_ROOT}/tag-conflict-output"
    git -C "${REPO}" push --quiet origin :refs/tags/v0.61.0-rc.1
    assert_failure_contains "points at" || return
    pass_test
}

test_rejects_backport_trigger_for_new_channel() {
    local plan source

    plan="${REPO}/.github/release-plans/v0.61.0-rc.1.yaml"
    source="$(git -C "${REPO}" rev-parse main)"
    run_validator "${plan}" v0.61.0-rc.1 "${source}" "${source}" \
        release-backport "${TEST_ROOT}/new-channel-backport-output"
    assert_failure_contains "do not use a release backport" || return
    pass_test
}

create_existing_channel_release() {
    local version="${1:-v0.61.0}"
    local release_type="${2:-final}"
    # Defect injected into the generated metadata backport, if any.
    local variant="${3:-valid}"
    local product_commit source_commit backport_commit plan trailer

    git -C "${REPO}" checkout --quiet -b release/0.61 main
    mkdir -p "${REPO}/.github/workflows"
    printf 'product fix\n' > "${REPO}/product.txt"
    printf 'name: legacy-release\n' \
        > "${REPO}/.github/workflows/release.yaml"
    git -C "${REPO}" add product.txt .github/workflows/release.yaml
    git -C "${REPO}" commit --quiet -m "fix: stabilize release"
    product_commit="$(git -C "${REPO}" rev-parse HEAD)"
    git -C "${REPO}" push --quiet -u origin release/0.61

    git -C "${REPO}" checkout --quiet main
    write_release_files "${version}" 0.61
    plan="${REPO}/.github/release-plans/${version}.yaml"
    write_plan "${plan}" "${version}" "${release_type}" 0.61 \
        refs/remotes/origin/release/0.61 "${product_commit}" \
        "generated release backport commit on release/0.61" release/0.61
    yq -i '.changelogPolicy = "stable-only"' "${plan}"
    if [[ "${release_type}" == rc ]]; then
        git -C "${REPO}" show HEAD:CHANGELOG.md > "${REPO}/CHANGELOG.md"
    fi
    git -C "${REPO}" add .
    if [[ "${variant}" == reformatted-pin-plan ]]; then
        PRODUCT="${product_commit}" yq -i '.siblingRepositories[2].radiusPin = {
            "productCommit": strenv(PRODUCT),
            "expectedTree": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
        }' "${plan}"
        git -C "${REPO}" add "${plan}"
    fi
    git -C "${REPO}" commit --quiet \
        -m "chore(release): prepare ${version}"
    source_commit="$(git -C "${REPO}" rev-parse HEAD)"
    git -C "${REPO}" push --quiet origin main

    git -C "${REPO}" checkout --quiet release/0.61
    git -C "${REPO}" cherry-pick --quiet --no-commit "${source_commit}"
    if [[ "${variant}" != "kept-legacy" ]]; then
        git -C "${REPO}" rm --quiet .github/workflows/release.yaml
    fi
    case "${variant}" in
        reformatted-pin-plan)
            printf '\n# Same YAML, different Git blob.\n' >> "${plan}"
            git -C "${REPO}" add "${plan}"
            ;;
        extra-file)
            printf 'unreviewed change\n' > "${REPO}/product.txt"
            git -C "${REPO}" add product.txt
            ;;
        changed-plan)
            yq -i '.siblingRepositories[0].sourceCommit =
                "4444444444444444444444444444444444444444"' "${plan}"
            git -C "${REPO}" add "${plan}"
            ;;
    esac
    trailer="(cherry picked from commit ${source_commit})"
    if [[ "${variant}" == "no-trailer" ]]; then
        trailer="Backport the release metadata."
    fi
    git -C "${REPO}" commit --quiet \
        -m "chore(release): prepare ${version}" -m "${trailer}"
    if [[ "${variant}" == "merge" ]]; then
        backport_commit="$(
            git -C "${REPO}" commit-tree 'HEAD^{tree}' \
                -p "${product_commit}" -p "${source_commit}" \
                -m "chore(release): prepare ${version}" -m "${trailer}"
        )"
        git -C "${REPO}" reset --quiet --hard "${backport_commit}"
    fi
    backport_commit="$(git -C "${REPO}" rev-parse HEAD)"
    git -C "${REPO}" push --quiet origin release/0.61
    git -C "${REPO}" fetch --quiet origin \
        '+refs/heads/release/0.61:refs/remotes/origin/release/0.61'
    printf '%s\n%s\n' "${source_commit}" "${backport_commit}" \
        > "${TEST_ROOT}/existing-commits.txt"
}

test_release_pr_waits_for_backport() {
    local source backport output

    read -r source < "${TEST_ROOT}/existing-commits.txt"
    backport="$(sed -n '2p' "${TEST_ROOT}/existing-commits.txt")"
    output="${TEST_ROOT}/waiting-output"
    run_validator "${REPO}/.github/release-plans/v0.61.0.yaml" v0.61.0 \
        "${source}" "${source}" release-pr "${output}"
    assert_success || return
    [[ "$(< "${output}/ready.txt")" == "false" ]] || {
        fail_test "existing-channel release PR did not wait for backport"
        return
    }
    [[ "$(yq -r '.source.releaseCommit' \
        "${output}/release-plan.yaml")" == "null" ]] || {
        fail_test "waiting plan resolved its release commit too early"
        return
    }
    [[ -n "${backport}" ]] || {
        fail_test "backport fixture was not created"
        return
    }
    pass_test
}

test_backport_resolves_release_commit() {
    local source backport output

    read -r source < "${TEST_ROOT}/existing-commits.txt"
    backport="$(sed -n '2p' "${TEST_ROOT}/existing-commits.txt")"
    output="${TEST_ROOT}/backport-output"
    run_validator "${REPO}/.github/release-plans/v0.61.0.yaml" v0.61.0 \
        "${source}" "${backport}" release-backport "${output}"
    assert_success || return
    [[ "$(< "${output}/ready.txt")" == "true" ]] || {
        fail_test "release backport was not ready"
        return
    }
    [[ "$(< "${output}/de-image-tag.txt")" == "0.61.0" ]] || {
        fail_test "stable release selected the wrong Deployment Engine tag"
        return
    }
    [[ "$(< "${output}/previous-version.txt")" == "v0.60.0" ]] || {
        fail_test "validation did not expose the planned previous version"
        return
    }
    pass_test
}

test_rejects_sibling_from_another_channel() {
    local source backport plan

    read -r source < "${TEST_ROOT}/existing-commits.txt"
    backport="$(sed -n '2p' "${TEST_ROOT}/existing-commits.txt")"
    plan="${TEST_ROOT}/wrong-sibling-channel.yaml"
    yq '.siblingRepositories[0].sourceRef = "release/0.62"' \
        "${REPO}/.github/release-plans/v0.61.0.yaml" > "${plan}"
    run_validator "${plan}" v0.61.0 "${source}" "${backport}" dispatch \
        "${TEST_ROOT}/wrong-sibling-channel-output"
    assert_failure_contains "sibling repository state is invalid" || return
    pass_test
}

test_resume_keeps_approved_commit_after_branch_advance() {
    local source backport

    read -r source < "${TEST_ROOT}/existing-commits.txt"
    backport="$(sed -n '2p' "${TEST_ROOT}/existing-commits.txt")"
    printf 'later change\n' > "${REPO}/later.txt"
    git -C "${REPO}" add later.txt
    git -C "${REPO}" commit --quiet -m "fix: advance release branch"
    git -C "${REPO}" push --quiet origin release/0.61
    git -C "${REPO}" fetch --quiet origin \
        '+refs/heads/release/0.61:refs/remotes/origin/release/0.61'
    run_validator "${REPO}/.github/release-plans/v0.61.0.yaml" v0.61.0 \
        "${source}" "${backport}" dispatch \
        "${TEST_ROOT}/advanced-output"
    assert_success || return
    assert_frozen_outputs "${REPO}/.github/release-plans/v0.61.0.yaml" \
        "${TEST_ROOT}/advanced-output" || return
    [[ "$(yq -r '.source.releaseCommit' \
        "${TEST_ROOT}/advanced-output/release-plan.yaml")" == "${backport}" ]] || {
        fail_test "resume changed the approved source to the newer branch tip"
        return
    }
    pass_test
}

test_rejects_backport_from_unapproved_base() {
    local source unapproved

    read -r source < "${TEST_ROOT}/existing-commits.txt"
    git -C "${REPO}" commit --quiet --allow-empty \
        -m "chore(release): recreate release metadata" \
        -m "(cherry picked from commit ${source})"
    unapproved="$(git -C "${REPO}" rev-parse HEAD)"
    git -C "${REPO}" push --quiet origin release/0.61
    git -C "${REPO}" fetch --quiet origin \
        '+refs/heads/release/0.61:refs/remotes/origin/release/0.61'
    run_validator "${REPO}/.github/release-plans/v0.61.0.yaml" v0.61.0 \
        "${source}" "${unapproved}" dispatch \
        "${TEST_ROOT}/unapproved-base-output"
    assert_failure_contains "advanced beyond approved commit" || return
    pass_test
}

test_rejects_divergent_release_branch() {
    local source backport

    read -r source < "${TEST_ROOT}/existing-commits.txt"
    backport="$(sed -n '2p' "${TEST_ROOT}/existing-commits.txt")"
    git -C "${REPO}" update-ref refs/remotes/origin/release/0.61 "${source}"
    run_validator "${REPO}/.github/release-plans/v0.61.0.yaml" v0.61.0 \
        "${source}" "${backport}" dispatch \
        "${TEST_ROOT}/divergent-output"
    assert_failure_contains "not reachable" || return
    pass_test
}

test_existing_channel_release_type() {
    local version="$1"
    local release_type="$2"
    local source backport plan output product advanced wrong_parent

    cleanup
    init_fixture
    write_initial_files
    create_existing_channel_release "${version}" "${release_type}"
    read -r source < "${TEST_ROOT}/existing-commits.txt"
    backport="$(sed -n '2p' "${TEST_ROOT}/existing-commits.txt")"
    plan="${REPO}/.github/release-plans/${version}.yaml"
    output="${TEST_ROOT}/existing-channel-output"
    run_validator "${plan}" "${version}" "${source}" "${backport}" \
        release-backport "${output}"
    assert_success || return
    assert_frozen_outputs "${plan}" "${output}" || return
    if [[ "$(< "${output}/ready.txt")" != "true" ||
    "$(< "${output}/de-image-tag.txt")" != "${version#v}" ]]; then
        fail_test "${release_type} did not resolve its existing-channel plan"
        return
    fi
    pass_test

    product="$(git -C "${REPO}" rev-parse "${backport}^")"
    advanced="$(git -C "${REPO}" commit-tree "${product}^{tree}" \
        -p "${product}" -m "fix: advance before metadata backport")"
    wrong_parent="$(git -C "${REPO}" commit-tree "${backport}^{tree}" \
        -p "${advanced}" -m "chore(release): prepare ${version}" \
        -m "(cherry picked from commit ${source})")"
    git -C "${REPO}" push --quiet --force origin \
        "${wrong_parent}:refs/heads/release/0.61"
    git -C "${REPO}" fetch --quiet origin \
        '+refs/heads/release/0.61:refs/remotes/origin/release/0.61'
    run_validator "${plan}" "${version}" "${source}" "${wrong_parent}" \
        release-backport "${TEST_ROOT}/advanced-base-output"
    assert_failure_contains "advanced beyond approved commit" || return
    pass_test
}

# The backport commit is what the Radius tag will reference, so every way it
# can differ from the approved release PR must stop the controller.
test_rejects_invalid_backport() {
    local variant="$1"
    local expected="$2"
    local source backport plan

    cleanup
    init_fixture
    write_initial_files
    create_existing_channel_release v0.61.0 final "${variant}"
    read -r source < "${TEST_ROOT}/existing-commits.txt"
    backport="$(sed -n '2p' "${TEST_ROOT}/existing-commits.txt")"
    plan="${TEST_ROOT}/approved-plan.yaml"
    git -C "${REPO}" show \
        "${source}:.github/release-plans/v0.61.0.yaml" > "${plan}"
    run_validator "${plan}" v0.61.0 "${source}" "${backport}" \
        release-backport "${TEST_ROOT}/${variant}-output"
    assert_failure_contains "${expected}" || return
    pass_test
}

test_stable_only_rc_contract() {
    local variant="$1"
    local base source plan

    cleanup
    init_fixture
    write_initial_files
    base="$(git -C "${REPO}" rev-parse HEAD)"
    write_release_files v0.61.0-rc.1 0.61
    if [[ "${variant}" != *changed-changelog ]]; then
        git -C "${REPO}" show HEAD:CHANGELOG.md > "${REPO}/CHANGELOG.md"
    fi
    plan="${REPO}/.github/release-plans/v0.61.0-rc.1.yaml"
    write_plan "${plan}" v0.61.0-rc.1 rc 0.61 HEAD "${base}" \
        "release PR squash commit on main"
    if [[ "${variant}" != *legacy ]]; then
        yq -i '.changelogPolicy = "stable-only"' "${plan}"
    fi
    if [[ "${variant}" == frozen-* ]]; then
        yq -i '.source.productRef = "refs/heads/main" |
            .source.releaseCommitResolution =
                "frozen product commit plus approved release metadata"' "${plan}"
    fi
    if [[ "${variant}" == unknown ]]; then
        yq -i '.changelogPolicy = "unknown"' "${plan}"
    fi
    git -C "${REPO}" add .
    git -C "${REPO}" commit --quiet -m "chore(release): prepare RC"
    source="$(git -C "${REPO}" rev-parse HEAD)"
    run_validator "${plan}" v0.61.0-rc.1 "${source}" "${source}" \
        dispatch "${TEST_ROOT}/stable-only-output"
    case "${variant}" in
        valid) assert_success || return ;;
        unknown) assert_failure_contains "unsupported changelog policy" || return ;;
        frozen-legacy) assert_failure_contains "require the stable-only changelog policy" || return ;;
        *) assert_failure_contains "changes files outside the plan contract" || return ;;
    esac
    pass_test
}

test_release_contract() {
    local variant="$1"
    local channel=0.64 version=v0.64.0-rc.1
    local base source plan output

    cleanup
    init_fixture
    write_initial_files
    base="$(git -C "${REPO}" rev-parse HEAD)"
    if [[ "${variant}" == legacy-marker || "${variant}" == legacy-null ]]; then
        channel=0.61
        version=v0.61.0-rc.1
    fi
    write_release_files "${version}" "${channel}"
    git -C "${REPO}" show HEAD:CHANGELOG.md > "${REPO}/CHANGELOG.md"
    plan="${REPO}/.github/release-plans/${version}.yaml"
    write_plan "${plan}" "${version}" rc "${channel}" HEAD "${base}" \
        "release PR squash commit on main"
    yq -i '.changelogPolicy = "stable-only"' "${plan}"
    case "${variant}" in
        unified | legacy-marker | missing-de)
            yq -i '.releaseContractVersion = 2' "${plan}"
            ;;
        quoted-marker) yq -i '.releaseContractVersion = "2"' "${plan}" ;;
        legacy-null) yq -i '.releaseContractVersion = null' "${plan}" ;;
    esac
    case "${variant}" in
        unified | missing-marker | quoted-marker)
            yq -i '.siblingRepositories += [{"name": "deployment-engine",
                "repository": "radius-project/deployment-engine",
                "sourceRef": "main",
                "sourceCommit": "4444444444444444444444444444444444444444"}]' \
                "${plan}"
            ;;
    esac
    git -C "${REPO}" add .
    git -C "${REPO}" commit --quiet -m "chore(release): prepare ${version}"
    source="$(git -C "${REPO}" rev-parse HEAD)"
    output="${TEST_ROOT}/contract-output"
    run_validator "${plan}" "${version}" "${source}" "${source}" \
        dispatch "${output}"
    case "${variant}" in
        unified)
            assert_success || return
            [[ "$(< "${output}/de-planned.txt")" == "true" &&
                "$(< "${output}/deployment-engine-commit.txt")" == "4444444444444444444444444444444444444444" ]] || {
                fail_test "controller did not emit the planned Deployment Engine commit"
                return
            }
            ;;
        missing-marker | quoted-marker) assert_failure_contains "must declare releaseContractVersion 2" || return ;;
        missing-de) assert_failure_contains "sibling repository state is invalid" || return ;;
        legacy-marker | legacy-null) assert_failure_contains "marker is not valid before the unified contract" || return ;;
    esac
    pass_test
}

main() {
    command -v yq > /dev/null || {
        echo "yq is required" >&2
        exit 1
    }
    init_fixture
    write_initial_files
    test_first_rc_resolves_squash_commit
    test_rejects_requested_version_mismatch
    test_rejects_conflicting_radius_tag
    test_rejects_backport_trigger_for_new_channel
    create_existing_channel_release
    test_release_pr_waits_for_backport
    test_backport_resolves_release_commit
    test_rejects_sibling_from_another_channel
    test_resume_keeps_approved_commit_after_branch_advance
    test_rejects_backport_from_unapproved_base
    test_rejects_divergent_release_branch
    test_existing_channel_release_type v0.61.0-rc.2 rc
    test_existing_channel_release_type v0.61.1 patch
    test_rejects_invalid_backport no-trailer \
        "is not the approved release PR backport"
    test_rejects_invalid_backport extra-file \
        "changes files outside the plan contract"
    test_rejects_invalid_backport kept-legacy \
        "kept the legacy release workflow"
    test_rejects_invalid_backport changed-plan \
        "committed release plan differs from approved plan"
    test_rejects_invalid_backport reformatted-pin-plan \
        "AWS pin receipt requires the approved plan blob"
    test_rejects_invalid_backport merge "must have one parent"
    test_stable_only_rc_contract valid
    test_stable_only_rc_contract changed-changelog
    test_stable_only_rc_contract legacy
    test_stable_only_rc_contract unknown
    test_stable_only_rc_contract frozen-legacy
    test_stable_only_rc_contract frozen-changed-changelog
    test_release_contract unified
    test_release_contract missing-marker
    test_release_contract quoted-marker
    test_release_contract missing-de
    test_release_contract legacy-marker
    test_release_contract legacy-null

    if ((FAIL > 0)); then
        echo "Controller plan tests failed: ${PASS} passed, ${FAIL} failed"
        exit 1
    fi
    echo "Controller plan tests passed (${PASS} tests)"
}

main "$@"
