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
readonly SCRIPT="${SCRIPT_DIR}/prepare-release.sh"
readonly PRESERVE_SCRIPT="${SCRIPT_DIR}/preserve-release-note-sections.sh"

TEST_ROOT=""
REPO=""
PASS=0
FAIL=0
LAST_OUTPUT=""
LAST_STATUS=0
PREPARATION_OPTIONS=()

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

commit() {
    git -C "${REPO}" commit -q -a --allow-empty -m "$1"
}

setup_repo() {
    local version="$1"
    local previous_changelog_version="0.60.0"
    PREPARATION_OPTIONS=()

    if [[ "${version}" == *-rc* ]]; then
        previous_changelog_version="0.59.0"
    fi

    REPO="${TEST_ROOT}/repo"
    rm -rf "${REPO}"
    mkdir -p "${REPO}/out" "${REPO}/docs/release-notes" \
        "${REPO}/.github/release-parity"
    git -C "${REPO}" init -q -b main
    git -C "${REPO}" config user.name "Radius Test"
    git -C "${REPO}" config user.email "test@example.com"
    git -C "${REPO}" config commit.gpgsign false
    git -C "${REPO}" config tag.gpgsign false
    printf "supported:\n  - channel: '0.60'\n    version: '%s'\n" \
        "${version}" > "${REPO}/versions.yaml"
    printf 'deprecated:\n  - channel: '\''0.59'\''\n    version: '\''v0.59.0'\''\n' \
        >> "${REPO}/versions.yaml"
    printf '[]\n' > "${REPO}/backports.json"
    cat > "${REPO}/siblings.json" << 'EOF'
[
    {
        "name": "recipes",
        "repository": "radius-project/recipes",
        "sourceRef": "main",
        "sourceCommit": "1111111111111111111111111111111111111111"
    },
    {
        "name": "dashboard",
        "repository": "radius-project/dashboard",
        "sourceRef": "main",
        "sourceCommit": "2222222222222222222222222222222222222222"
    },
    {
        "name": "bicep-types-aws",
        "repository": "radius-project/bicep-types-aws",
        "sourceRef": "main",
        "sourceCommit": "3333333333333333333333333333333333333333"
    }
]
EOF
    cat > "${REPO}/CHANGELOG.md" << EOF
# Changelog

## [Unreleased]

## [${previous_changelog_version}] - 2026-08-19

Previous release.

[Unreleased]: https://example.test/compare/v${previous_changelog_version}...HEAD
[${previous_changelog_version}]: https://example.test/releases/v${previous_changelog_version}
EOF
    cat > "${REPO}/docs/release-notes/template.md" << 'EOF'
## Announcing Radius vX.Y.Z
<!-- REMINDER TO UPDATE THE VERSION ABOVE AND DELETE THIS COMMENT -->

## Highlights

<!-- CURATE HIGHLIGHTS -->

## Breaking changes

<!-- ADD ANY BREAKING CHANGES HERE, IF ANY -->

## New contributors

<!-- PASTE THE OUTPUT OF THE GENERATED CONTRIBUTOR LIST HERE -->

## Upgrading to Radius vX.Y.Z

<!-- CURATE UPGRADING -->

## Full changelog

<!-- PASTE THE OUTPUT OF THE GENERATED CHANGELOG HERE -->
EOF
    cat > "${REPO}/docs/release-notes/template_patch.md" << 'EOF'
## Radius vX.Y.Z

## Changelog

<!-- PASTE THE OUTPUT OF THE GENERATED CHANGELOG HERE -->
EOF
    printf '{"cliAssets":[{"name":"rad_linux_amd64"}]}\n' \
        > "${REPO}/.github/release-parity/targets.json"
    printf '[changelog]\n' > "${REPO}/cliff.toml"
    cat > "${REPO}/fake-git-cliff" << 'EOF'
#!/bin/bash
set -euo pipefail
printf '%s\n' "$@" > out/git-cliff-args.txt
output=""
tag=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        --output) output="$2"; shift 2 ;;
        --tag) tag="$2"; shift 2 ;;
        *) shift ;;
    esac
done
cat >"${output}" <<BODY
## [${tag#v}] - 2026-08-24

### Breaking changes

- Replace a legacy contract

### Fixed

- Fix release preparation

### New contributors

- @first made their first contribution

### Contributors

[@first](https://github.com/first), [@dependabot[bot]](https://github.com/apps/dependabot)
BODY
EOF
    chmod +x "${REPO}/fake-git-cliff"
    cat > "${REPO}/fake-range.sh" << 'EOF'
#!/bin/bash
printf '%s\n' 'HEAD~1..HEAD'
EOF
    chmod +x "${REPO}/fake-range.sh"
    git -C "${REPO}" add .
    commit "initial"
    git -C "${REPO}" tag v0.59.0
    commit "fix: release preparation"
}

run_prepare() {
    local release_type="$1"
    local channel="$2"
    local renderer="${3:-${REPO}/fake-git-cliff}"
    local range_script="${4:-${REPO}/fake-range.sh}"

    set +e
    LAST_OUTPUT="$(
        cd "${REPO}" \
                     && GIT_CLIFF="${renderer}" \
                RECIPE_SOURCE_COMMIT="${RECIPE_SOURCE_COMMIT-eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee}" \
                DOCS_SOURCE_COMMIT="${DOCS_SOURCE_COMMIT-dddddddddddddddddddddddddddddddddddddddd}" \
                SAMPLES_SOURCE_COMMIT="${SAMPLES_SOURCE_COMMIT-5555555555555555555555555555555555555555}" \
                CHANGELOG_RANGE_SCRIPT="${range_script}" \
                bash "${SCRIPT}" \
                --release-type "${release_type}" \
                --channel "${channel}" \
                --backports-file backports.json \
                --sibling-repositories-file siblings.json \
                --output-dir out \
                --release-date 2026-08-24 \
                "${PREPARATION_OPTIONS[@]}" 2>&1
    )"
    LAST_STATUS=$?
    set -e
}

assert_version() {
    local expected="$1"
    local actual

    if ((LAST_STATUS != 0)); then
        fail_test "expected success, got: ${LAST_OUTPUT}"
        return 1
    fi
    actual="$(cat "${REPO}/out/version.txt")"
    if [[ "${actual}" != "${expected}" ]]; then
        fail_test "got version ${actual}; expected ${expected}"
        return 1
    fi
    return 0
}

assert_file_contains() {
    local file="$1"
    local expected="$2"

    if ! grep -Fq "${expected}" "${file}"; then
        fail_test "${file} does not contain: ${expected}"
        return 1
    fi
    return 0
}

test_first_rc_reviews_pin_without_writing_aws() {
    local aws="${TEST_ROOT}/aws-pin-source" root="${SCRIPT_DIR}/../.."
    local existing_plan="${TEST_ROOT}/existing-pin-plan.yaml"
    local legacy_plan="${TEST_ROOT}/legacy-pin-plan.yaml"
    local base product tree before
    setup_repo v0.60.0
    git init -q -b main "${aws}"
    cat >"${aws}/.gitmodules" <<'EOF'
[submodule "radius"]
    path = radius
    url = https://github.com/radius-project/radius.git
EOF
    git -C "${aws}" add .gitmodules
    git -C "${aws}" update-index --add --cacheinfo \
        "160000,6816fbfe9e9aeb84f7aba1046967061ce90f76c0,radius"
    git -C "${aws}" -c user.name=Fixture -c user.email=fixture@example.invalid \
        -c commit.gpgsign=false commit -qm "Frozen AWS source"
    base="$(git -C "${aws}" rev-parse HEAD)"
    before="$(git -C "${aws}" show-ref)"
    jq --arg base "${base}" '.[2].sourceCommit = $base' "${REPO}/siblings.json" \
        > "${REPO}/out/base.json"
    cp "${REPO}/out/base.json" "${REPO}/siblings.json"
    mkdir -p "${REPO}/.github/scripts" "${REPO}/.github/workflows"
    cp "${SCRIPT_DIR}/aws-pin-receipt.mjs" \
        "${SCRIPT_DIR}/stage-release-bicep.mjs" \
        "${SCRIPT_DIR}/verify-release-manifest.mjs" \
        "${SCRIPT_DIR}/verify-release-publication.sh" "${REPO}/.github/scripts/"
    cp "${root}/.github/workflows/build-release.yaml" \
        "${REPO}/.github/workflows/"
    git -C "${REPO}" add .github siblings.json
    git -C "${REPO}" commit -qm "Install receipt readers"
    git -C "${REPO}" tag v0.60.0
    product="$(git -C "${REPO}" rev-parse HEAD)"
    git -C "${aws}" read-tree "${base}"
    git -C "${aws}" update-index --cacheinfo \
        "160000,${product},radius"
    tree="$(git -C "${aws}" write-tree)"
    PLAN_AWS_PIN=true GIT_CONFIG_COUNT=1 \
        GIT_CONFIG_KEY_0="url.file://${aws}.insteadOf" \
        GIT_CONFIG_VALUE_0=https://github.com/radius-project/bicep-types-aws.git \
        run_prepare rc 0.61
    assert_version v0.61.0-rc.1 || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.siblingRepositories[2].sourceCommit' "${base}" || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.siblingRepositories[2].radiusPin.productCommit' "${product}" || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.siblingRepositories[2].radiusPin.expectedTree' "${tree}" || return
    if [[ "$(git -C "${aws}" show-ref)" != "${before}" ]]; then
        fail_test "plan generation changed an AWS ref before approval"
        return
    fi
    ((++PASS))

    cp "${REPO}/out/release-plan.yaml" "${existing_plan}"
    git -C "${REPO}" checkout -- versions.yaml CHANGELOG.md
    git -C "${REPO}" commit -q --allow-empty -m "fix: later Radius change"
    git -C "${aws}" read-tree "${base}"
    git -C "${aws}" -c user.name=Fixture -c user.email=fixture@example.invalid \
        -c commit.gpgsign=false commit -q --allow-empty -m "Later AWS commit"
    before="$(git -C "${aws}" show-ref)"
    PREPARATION_OPTIONS=(--existing-plan "${existing_plan}")
    PLAN_AWS_PIN=true GIT_CONFIG_COUNT=1 \
        GIT_CONFIG_KEY_0="url.file://${aws}.insteadOf" \
        GIT_CONFIG_VALUE_0=https://github.com/radius-project/bicep-types-aws.git \
        run_prepare rc 0.61
    assert_version v0.61.0-rc.1 || return
    if ! cmp -s "${existing_plan}" "${REPO}/out/release-plan.yaml" ||
        [[ "$(git -C "${aws}" show-ref)" != "${before}" ]]; then
        fail_test "frozen rerun changed the approved pin plan or AWS refs"
        return
    fi
    ((++PASS))

    # Older plans already selected an AWS commit pinned to their product.
    git -C "${aws}" update-index --cacheinfo "160000,${product},radius"
    git -C "${aws}" -c user.name=Fixture -c user.email=fixture@example.invalid \
        -c commit.gpgsign=false commit -qm "Previously reviewed Radius pin"
    AWS_COMMIT="$(git -C "${aws}" rev-parse HEAD)" yq '
        del(.siblingRepositories[2].radiusPin) |
        .siblingRepositories[2].sourceCommit = strenv(AWS_COMMIT) |
        .source.productRef = "HEAD" |
        .source.releaseCommitResolution = "release PR squash commit on main"
    ' "${existing_plan}" > "${legacy_plan}"
    git -C "${REPO}" checkout -- versions.yaml CHANGELOG.md
    before="$(git -C "${aws}" show-ref)"
    PREPARATION_OPTIONS=(--existing-plan "${legacy_plan}")
    PLAN_AWS_PIN=true GIT_CONFIG_COUNT=1 \
        GIT_CONFIG_KEY_0="url.file://${aws}.insteadOf" \
        GIT_CONFIG_VALUE_0=https://github.com/radius-project/bicep-types-aws.git \
        run_prepare rc 0.61
    assert_version v0.61.0-rc.1 || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.source.productCommit' "${product}" || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.source.productRef' 'refs/heads/main' || return
    if ! diff -u <(yq -o=json '.siblingRepositories' "${legacy_plan}") \
        <(yq -o=json '.siblingRepositories' "${REPO}/out/release-plan.yaml") ||
        [[ "$(git -C "${aws}" show-ref)" != "${before}" ]]; then
        fail_test "legacy migration changed the reviewed AWS contract or refs"
        return
    fi
    ((++PASS))
}

assert_changelog_entry() {
    local file="$1"
    local heading="$2"
    local entry="$3"
    local entries

    entries="$(awk -v heading="### ${heading}" '
        /^### / { active = ($0 == heading); next }
        /^## / { active = 0 }
        active { print }
    ' "${file}")"
    if [[ "${entries}" != *"- ${entry}"* ]] \
        || [[ "$(grep -Fc -- "- ${entry}" "${file}")" != 1 ]]; then
        fail_test "${file} must list '${entry}' once under ${heading}"
        return 1
    fi
    return 0
}

assert_note_format() {
    local file="$1"
    local version="$2"
    local previous="$3"
    local release_type="$4"
    local footer

    if [[ "$(grep -Ec '^#{2,3} New contributors$' "${file}")" != 1 ]]; then
        fail_test "release notes must contain exactly one New contributors section"
        return 1
    fi
    if [[ "${release_type}" != patch ]] \
                                        && grep -Fqx '### New contributors' "${file}"; then
        fail_test "full notes must not repeat New contributors in the changelog"
        return 1
    fi
    assert_file_contains "${file}" \
        "[${version#v}](https://github.com/radius-project/radius/compare/${previous}...${version}) - 2026-08-24" \
                                                                                                                 || return 1
    if [[ "$(grep -Fc 'https://keepachangelog.com/en/1.1.0/' "${file}")" != 1 ]]; then
        fail_test "release notes must contain exactly one format attribution"
        return 1
    fi
    footer="$(awk 'NF { last = $0 } END { print last }' "${file}")"
    if [[ "${footer}" != *'https://keepachangelog.com/en/1.1.0/'* ||
        "${footer}" != *'Radius-specific change groups and contributor sections'* ||
        "${footer}" != *'https://semver.org/spec/v2.0.0.html'* ]]; then
        fail_test "the final paragraph must explain the changelog conventions"
        return 1
    fi
}

assert_yq_value() {
    local file="$1"
    local expression="$2"
    local expected="$3"
    local actual

    actual="$(yq -r "${expression}" "${file}")"
    if [[ "${actual}" != "${expected}" ]]; then
        fail_test "${file} query ${expression} returned ${actual}; expected ${expected}"
        return 1
    fi
    return 0
}

make_release_branch() {
    git -C "${REPO}" branch "release/$1"
}

test_first_rc() {
    setup_repo "v0.60.0"
    cp "${SCRIPT_DIR}/../../docs/release-notes/template.md" \
        "${REPO}/docs/release-notes/template.md"
    commit "docs: update release template"
    git -C "${REPO}" tag v0.60.0
    run_prepare rc 0.61
    assert_version "v0.61.0-rc.1" || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        'has("recipeSourceCommit")' false || return
    assert_yq_value "${REPO}/versions.yaml" '.supported[0].version' \
        'v0.61.0-rc.1' || return
    if ! git -C "${REPO}" diff --quiet -- CHANGELOG.md; then
        fail_test "first RC must leave the root changelog unchanged"
        return
    fi
    assert_file_contains \
        "${REPO}/docs/release-notes/v0.61.0-rc.1.md" \
        '@first made their first contribution' || return
    assert_file_contains "${REPO}/out/release-plan.yaml" \
        'version: v0.61.0-rc.1' || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.schemaVersion' '2' || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        'has("releaseContractVersion")' false || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.changelogPolicy' 'stable-only' || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.siblingRepositories[1].sourceCommit' \
        '2222222222222222222222222222222222222222' || return
    if ! cmp -s "${REPO}/out/release-plan.yaml" \
        "${REPO}/.github/release-plans/v0.61.0-rc.1.yaml"; then
        fail_test "tracked release plan differs from generated output"
        return
    fi
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.expectedOutputs.cliAssets[0].name' 'rad_linux_amd64' || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.source.releaseCommit' 'null' || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.source.releaseCommitResolution' \
        'frozen product commit plus approved release metadata' || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.source.productRef' 'refs/heads/main' || return
    assert_note_format "${REPO}/docs/release-notes/v0.61.0-rc.1.md" \
        v0.61.0-rc.1 v0.60.0 rc || return
    assert_file_contains "${REPO}/docs/release-notes/v0.61.0-rc.1.md" \
        '[@first](https://github.com/first), [@dependabot[bot]](https://github.com/apps/dependabot)' \
                                                                                                     || return
    ((++PASS))
}

test_first_rc_keeps_previous_stable_supported() {
    setup_repo "v0.60.0"
    yq -i '.supported += [{"channel": "0.59", "version": "v0.59.1"}]' \
        "${REPO}/versions.yaml"
    git -C "${REPO}" tag v0.60.0
    git -C "${REPO}" tag v0.59.1
    run_prepare rc 0.61
    assert_version "v0.61.0-rc.1" || return
    assert_yq_value "${REPO}/versions.yaml" '.supported | length' '3' || return
    assert_yq_value "${REPO}/versions.yaml" '.supported[1].version' \
        'v0.60.0' || return
    assert_yq_value "${REPO}/versions.yaml" '.supported[2].version' \
        'v0.59.1' || return
    assert_yq_value "${REPO}/versions.yaml" '.deprecated | length' '1' || return
    ((++PASS))
}

test_first_rc_requires_latest_stable() {
    setup_repo "v0.60.0-rc.3"
    run_prepare rc 0.61
    if ((LAST_STATUS == 0)); then
        fail_test "expected a new channel to reject an unfinished current channel"
        return
    fi
    if [[ "${LAST_OUTPUT}" != *"must be stable"* ]]; then
        fail_test "new-channel failure did not explain stable requirement"
        return
    fi
    ((++PASS))
}

test_pending_supported_release_blocks_preparation() {
    local pending_version="$1"
    local before output status=0

    setup_repo "v0.60.0"
    if [[ "${pending_version}" != v0.60.0 ]]; then
        git -C "${REPO}" tag v0.60.0
        yq -i '.supported += [{"channel": "0.59", "version": "v0.59.1"}]' \
            "${REPO}/versions.yaml"
    fi
    before="$(git -C "${REPO}" hash-object versions.yaml CHANGELOG.md)"
    run_prepare rc 0.61
    if [[ "${LAST_STATUS}" == 0 || "${LAST_OUTPUT}" != *"supported release ${pending_version} has no tag"* ]]; then
        fail_test "pending supported release must block preparation: ${LAST_OUTPUT}"
        return
    fi
    output="$(
        cd "${REPO}" && bash "${SCRIPT}" --release-type rc \
            --channel 0.61 --output-dir out --version-only 2>&1
    )" || status=$?
    if [[ "${status}" == 0 || "${output}" != *"supported release ${pending_version} has no tag"* ]]; then
        fail_test "version-only policy must reject pending releases: ${output}"
        return
    fi
    if [[ -e "${REPO}/out/version.txt" || "$(git -C "${REPO}" hash-object versions.yaml CHANGELOG.md)" != "${before}" ]]; then
        fail_test "pending-release rejection must not emit a version or modify release files"
        return
    fi

    git -C "${REPO}" tag "${pending_version}"
    run_prepare rc 0.61
    assert_version "v0.61.0-rc.1" || return
    ((++PASS))
}

test_subsequent_rc() {
    setup_repo "v0.60.0-rc.2"
    make_release_branch 0.60
    git -C "${REPO}" tag v0.60.0-rc.1
    git -C "${REPO}" tag v0.60.0-rc.2
    run_prepare rc 0.60
    assert_version "v0.60.0-rc.3" || return
    ((++PASS))
}

test_changelog_pins_product_commit() {
    local release_type="$1"
    local channel="$2"
    local current_version="$3"
    local expected_version="$4"
    local source_ref="$5"
    local product_commit range

    setup_repo "${current_version}"
    git -C "${REPO}" tag "${current_version}"
    if [[ "${release_type}" != final ]]; then
        commit "fix: selected source change"
    fi
    if [[ "${source_ref}" != refs/heads/main ]]; then
        git -C "${REPO}" update-ref "${source_ref}" HEAD
        commit "feat: main-only change"
    fi
    product_commit="$(git -C "${REPO}" rev-parse "${source_ref}^{commit}")"

    GITHUB_TOKEN="fixture-token" run_prepare "${release_type}" "${channel}" \
        "${REPO}/fake-git-cliff" "${SCRIPT_DIR}/changelog-range.sh"
    assert_version "${expected_version}" || return
    assert_yq_value "${REPO}/out/release-plan.yaml" '.source.productRef' \
        "${source_ref}" || return
    assert_yq_value "${REPO}/out/release-plan.yaml" '.source.productCommit' \
        "${product_commit}" || return
    if grep -Fxq -- '--offline' "${REPO}/out/git-cliff-args.txt"; then
        fail_test "changelog rendering must keep GitHub metadata enabled"
        return
    fi
    range="$(tail -n 1 "${REPO}/out/git-cliff-args.txt")"
    if [[ "${range##*..}" != "${product_commit}" ]]; then
        fail_test "${release_type} changelog has an unpinned source: ${range}"
        return
    fi
    ((++PASS))
}

test_subsequent_rc_has_only_new_changes() {
    local renderer section notes message

    renderer="$(command -v "${GIT_CLIFF:-git-cliff}")" || {
        fail_test "real git-cliff is required for the incremental changelog regression"
        return
    }
    setup_repo "v0.60.0-rc.2"
    cp "${SCRIPT_DIR}/../../cliff.toml" "${REPO}/cliff.toml"
    commit "feat: first candidate feature"
    git -C "${REPO}" tag v0.60.0-rc.1
    commit "fix: second candidate fix"
    commit "docs: second candidate guide"
    git -C "${REPO}" tag v0.60.0-rc.2
    commit "fix: third candidate fix"
    commit "docs(release): add a concise release runbook (#13390)"
    make_release_branch 0.60
    commit "feat: unrelated main change"
    cat >> "${REPO}/CHANGELOG.md" << 'EOF'

## [0.60.0-rc.2] - 2026-08-23

Previous second candidate.

## [0.60.0-rc.1] - 2026-08-22

Previous first candidate.
EOF
    cp "${REPO}/CHANGELOG.md" "${TEST_ROOT}/before-rc-changelog.md"

    GITHUB_TOKEN="" run_prepare rc 0.60 "${renderer}" \
        "${SCRIPT_DIR}/changelog-range.sh"
    assert_version "v0.60.0-rc.3" || return
    section="${REPO}/out/changelog-section.md"
    notes="${REPO}/docs/release-notes/v0.60.0-rc.3.md"
    if [[ "$(grep -c '^## \[' "${section}")" != 1 ]]; then
        fail_test "incremental notes must contain only the new release heading"
        return
    fi
    assert_file_contains "${section}" '## [0.60.0-rc.3] - 2026-08-24' || return
    assert_file_contains "${notes}" \
        '[0.60.0-rc.3](https://github.com/radius-project/radius/compare/v0.60.0-rc.2...v0.60.0-rc.3) - 2026-08-24' \
                                                                                                                   || return
    assert_file_contains "${notes}" 'Third candidate fix' || return
    for message in "${section}" "${notes}"; do
        assert_changelog_entry "${message}" Others \
            'Add a concise release runbook (#13390)' || return
    done
    assert_file_contains "${notes}" 'releases/tag/v0.60.0-rc.2' || return
    for message in 'First candidate feature' 'Second candidate fix' \
        'Second candidate guide' 'Unrelated main change'; do
        if grep -Fq "${message}" "${section}" "${notes}"; then
            fail_test "later RC notes contain a previous or unapplied change: ${message}"
            return
        fi
    done
    if ! cmp -s "${REPO}/CHANGELOG.md" "${TEST_ROOT}/before-rc-changelog.md"; then
        fail_test "later RC must leave the root changelog unchanged"
        return
    fi
    if grep -Eq '^## \[0\.60\.0-rc\.[12]\]' "${notes}"; then
        fail_test "new release notes must not contain historical RC headings"
        return
    fi
    ((++PASS))
}

test_stable_note_boundaries() {
    local release_type="$1"
    local version previous notes renderer file

    renderer="$(command -v "${GIT_CLIFF:-git-cliff}")"
    if [[ "${release_type}" == final ]]; then
        setup_repo v0.60.0-rc.2
        version=v0.60.0
        previous=v0.60.0-rc.2
    else
        setup_repo v0.60.1
        version=v0.60.2
        previous=v0.60.1
    fi
    cp "${SCRIPT_DIR}/../../cliff.toml" "${REPO}/cliff.toml"
    commit "feat: earlier version feature"
    commit "docs: earlier version guide"
    if [[ "${release_type}" == patch ]]; then
        git -C "${REPO}" tag "${previous}"
    else
        git -C "${REPO}" tag v0.60.0-rc.1
    fi
    commit "fix: selected backport"
    commit "docs(release): selected release guide"
    commit "chore: selected maintenance"
    if [[ "${release_type}" == final ]]; then
        git -C "${REPO}" tag "${previous}"
    fi
    make_release_branch 0.60
    commit "feat: unrelated main feature"
    GITHUB_TOKEN="" run_prepare "${release_type}" 0.60 "${renderer}" \
        "${SCRIPT_DIR}/changelog-range.sh"
    assert_version "${version}" || return
    notes="${REPO}/docs/release-notes/${version}.md"
    assert_file_contains "${notes}" "Selected backport" || return
    assert_file_contains "${REPO}/CHANGELOG.md" "Selected backport" || return
    for file in "${notes}" "${REPO}/CHANGELOG.md"; do
        assert_changelog_entry "${file}" Others \
            'Selected release guide' || return
        assert_changelog_entry "${file}" Others \
            'Selected maintenance' || return
    done
    if grep -Fq "Unrelated main feature" "${notes}"; then
        fail_test "${release_type} notes contain an unapplied main change"
        return
    fi
    if [[ "${release_type}" == final ]]; then
        assert_file_contains "${notes}" "Earlier version feature" || return
        assert_changelog_entry "${notes}" Others \
            'Earlier version guide' || return
    elif grep -Eq 'Earlier version (feature|guide)' "${notes}"; then
        fail_test "patch notes repeat changes from the previous stable release"
        return
    fi
    ((++PASS))
}

test_subsequent_rc_rejects_stale_metadata() {
    setup_repo "v0.60.0-rc.1"
    make_release_branch 0.60
    git -C "${REPO}" tag v0.60.0-rc.1
    git -C "${REPO}" tag v0.60.0-rc.2
    run_prepare rc 0.60
    if ((LAST_STATUS == 0)); then
        fail_test "expected stale RC metadata to fail"
        return
    fi
    if [[ "${LAST_OUTPUT}" != *"does not match the highest tag"* ]]; then
        fail_test "stale metadata failure was unclear: ${LAST_OUTPUT}"
        return
    fi
    ((++PASS))
}

test_subsequent_rc_rejects_divergent_branch() {
    setup_repo "v0.60.0-rc.1"
    git -C "${REPO}" branch release/0.60 v0.59.0
    git -C "${REPO}" tag v0.60.0-rc.1
    run_prepare rc 0.60
    if ((LAST_STATUS == 0)); then
        fail_test "expected a branch missing the current RC to fail"
        return
    fi
    if [[ "${LAST_OUTPUT}" != *"not reachable"* ]]; then
        fail_test "divergent branch failure was unclear: ${LAST_OUTPUT}"
        return
    fi
    ((++PASS))
}

test_subsequent_rc_rejects_historical_form() {
    setup_repo "v0.60.0-rc2"
    make_release_branch 0.60
    git -C "${REPO}" tag v0.60.0-rc1
    git -C "${REPO}" tag v0.60.0-rc2
    run_prepare rc 0.60
    if ((LAST_STATUS == 0)); then
        fail_test "expected a historical RC series to reject a dotted successor"
        return
    fi
    if [[ "${LAST_OUTPUT}" != *"historical RC form"* ]]; then
        fail_test "historical RC failure was unclear: ${LAST_OUTPUT}"
        return
    fi
    ((++PASS))
}

test_final() {
    setup_repo "v0.60.0-rc.3"
    cp "${SCRIPT_DIR}/../../docs/release-notes/template.md" \
        "${REPO}/docs/release-notes/template.md"
    make_release_branch 0.60
    git -C "${REPO}" tag v0.60.0-rc.3
    RECIPE_SOURCE_COMMIT="" run_prepare final 0.60
    if [[ "${LAST_STATUS}" == 0 || "${LAST_OUTPUT}" != *RECIPE_SOURCE_COMMIT* ]]; then
        fail_test "final preparation must not guess a missing recipe source"
        return
    fi
    for snapshot in DOCS_SOURCE_COMMIT SAMPLES_SOURCE_COMMIT; do
        if [[ "${snapshot}" == DOCS_SOURCE_COMMIT ]]; then
            DOCS_SOURCE_COMMIT=main run_prepare final 0.60
        else
            SAMPLES_SOURCE_COMMIT="" run_prepare final 0.60
        fi
        if [[ "${LAST_STATUS}" == 0 || "${LAST_OUTPUT}" != *"${snapshot}"* ]]; then
            fail_test "final preparation must require the RC-validated ${snapshot}"
            return
        fi
    done
    run_prepare final 0.60
    assert_version "v0.60.0" || return
    assert_file_contains "${REPO}/out/release-plan.yaml" \
        'releaseType: final' || return
    assert_yq_value "${REPO}/.github/release-plans/v0.60.0.yaml" \
        '.recipeSourceCommit' 'eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee' || return
    assert_yq_value "${REPO}/.github/release-plans/v0.60.0.yaml" \
        '.docsSourceCommit' 'dddddddddddddddddddddddddddddddddddddddd' || return
    assert_yq_value "${REPO}/.github/release-plans/v0.60.0.yaml" \
        '.samplesSourceCommit' '5555555555555555555555555555555555555555' || return
    assert_file_contains "${REPO}/out/release-pr-body.md" \
        'recipeSourceCommit: eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee' || return
    assert_file_contains "${REPO}/out/release-pr-body.md" \
        'docs/commit/dddddddddddddddddddddddddddddddddddddddd' || return
    assert_file_contains "${REPO}/out/requires-backport.txt" 'true' || return
    assert_file_contains "${REPO}/docs/release-notes/v0.60.0.md" \
        '## Upgrading to Radius v0.60.0' || return
    assert_file_contains "${REPO}/docs/release-notes/v0.60.0.md" \
        'Restarting pods no longer picks up later patches implicitly' || return
    assert_note_format "${REPO}/docs/release-notes/v0.60.0.md" \
        v0.60.0 v0.59.0 final || return
    ((++PASS))
}

test_final_deprecates_previous_supported() {
    setup_repo "v0.60.0-rc.3"
    yq -i '.supported += [{"channel": "0.59", "version": "v0.59.1"}]' \
        "${REPO}/versions.yaml"
    make_release_branch 0.60
    git -C "${REPO}" tag v0.60.0-rc.3
    git -C "${REPO}" tag v0.59.1
    run_prepare final 0.60
    assert_version "v0.60.0" || return
    assert_yq_value "${REPO}/versions.yaml" '.supported | length' '1' || return
    assert_yq_value "${REPO}/versions.yaml" '.supported[0].version' \
        'v0.60.0' || return
    assert_yq_value "${REPO}/versions.yaml" '.deprecated[0].version' \
        'v0.59.1' || return
    assert_yq_value "${REPO}/versions.yaml" '.deprecated[1].version' \
        'v0.59.0' || return
    ((++PASS))
}

test_final_rejects_unvalidated_branch_tip() {
    setup_repo "v0.60.0-rc.3"
    make_release_branch 0.60
    git -C "${REPO}" tag v0.60.0-rc.3
    git -C "${REPO}" checkout -q release/0.60
    commit "fix: unvalidated release branch change"
    git -C "${REPO}" checkout -q main
    run_prepare final 0.60
    if ((LAST_STATUS == 0)); then
        fail_test "expected final preparation to reject an advanced branch"
        return
    fi
    if [[ "${LAST_OUTPUT}" != *"validate another RC"* ]]; then
        fail_test "final failure did not require another RC: ${LAST_OUTPUT}"
        return
    fi
    ((++PASS))
}

test_final_rejects_out_of_policy_rc_number() {
    setup_repo "v0.60.0-rc.0"
    make_release_branch 0.60
    git -C "${REPO}" tag v0.60.0-rc.0
    run_prepare final 0.60
    if ((LAST_STATUS == 0)); then
        fail_test "expected rc.0 to be rejected as a final release base"
        return
    fi
    if [[ "${LAST_OUTPUT}" != *"has no RC"* ]]; then
        fail_test "out-of-policy RC failure was unclear: ${LAST_OUTPUT}"
        return
    fi
    ((++PASS))
}

test_version_only_does_not_mutate_files() {
    local before
    local output_dir="${TEST_ROOT}/version-only-output"

    setup_repo "v0.60.0"
    git -C "${REPO}" tag v0.60.0
    before="$(git -C "${REPO}" status --porcelain)"
    set +e
    LAST_OUTPUT="$(
        cd "${REPO}" && bash "${SCRIPT}" --release-type rc \
            --channel 0.61 --output-dir "${output_dir}" --version-only \
            --release-date 2026-08-24 2>&1
    )"
    LAST_STATUS=$?
    set -e
    if ((LAST_STATUS != 0)); then
        fail_test "expected version-only success, got: ${LAST_OUTPUT}"
        return
    fi
    if [[ "$(< "${output_dir}/version.txt")" != "v0.61.0-rc.1" ]]; then
        fail_test "version-only mode selected the wrong version"
        return
    fi
    if [[ "$(git -C "${REPO}" status --porcelain)" != "${before}" ]]; then
        fail_test "version-only mode changed repository files"
        return
    fi
    ((++PASS))
}

test_patch() {
    setup_repo "v0.60.2"
    cp "${SCRIPT_DIR}/../../docs/release-notes/template_patch.md" \
        "${REPO}/docs/release-notes/template_patch.md"
    make_release_branch 0.60
    git -C "${REPO}" tag v0.60.2
    git -C "${REPO}" tag v0.61.0
    run_prepare patch 0.60
    assert_version "v0.60.3" || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        'has("recipeSourceCommit")' false || return
    assert_file_contains "${REPO}/docs/release-notes/v0.60.3.md" \
        'Restarting pods no longer picks up later patches implicitly' || return
    assert_file_contains "${REPO}/CHANGELOG.md" \
        'compare/v0.60.2...v0.60.3' || return
    assert_note_format "${REPO}/docs/release-notes/v0.60.3.md" \
        v0.60.3 v0.60.2 patch || return
    ((++PASS))
}

test_legacy_history() {
    local history="$1"
    local renderer notes other file
    local snapshot="${TEST_ROOT}/snapshot-${history}"

    renderer="$(command -v "${GIT_CLIFF:-git-cliff}")" || {
        fail_test "real git-cliff is required for legacy history regressions"
        return
    }
    setup_repo "v0.60.0"
    cp "${SCRIPT_DIR}/../../cliff.toml" "${REPO}/cliff.toml"
    cp "${SCRIPT_DIR}/../../docs/release-notes/template.md" \
        "${REPO}/docs/release-notes/template.md"
    git -C "${REPO}" tag v0.60.0
    commit "Restore legacy client behavior (#201)"
    commit "docs(legacy):"
    if [[ "${history}" == mixed ]]; then
        commit "feat: add release integration (#202)"
        commit "docs: update release guidance (#203)"
    fi

    GITHUB_TOKEN="" run_prepare rc 0.61 "${renderer}" \
        "${SCRIPT_DIR}/changelog-range.sh"
    assert_version "v0.61.0-rc.1" || return
    notes="${REPO}/docs/release-notes/v0.61.0-rc.1.md"
    assert_note_format "${notes}" v0.61.0-rc.1 v0.60.0 rc || return
    for file in "${notes}" "${REPO}/out/changelog-section.md"; do
        other="$(awk '
            /^### / { active = ($0 == "### Others"); next }
            /^## / { active = 0 }
            active { print }
        ' "${file}")"
        if [[ "${other}" != *'Restore legacy client behavior (#201)'* ||
            "${other}" != *'Docs(legacy):'* ]]; then
            fail_test "${history} history lost a nonconventional commit"
            return
        fi
        if [[ "${history}" == mixed ]]; then
            assert_changelog_entry "${file}" Others \
                'Update release guidance (#203)' || return
        fi
    done
    if [[ "${history}" == mixed ]]; then
        assert_file_contains "${notes}" \
            'Add release integration (#202)' || return
    fi
    assert_file_contains "${REPO}/out/new-contributors.md" 'None.' || return
    mkdir -p "${snapshot}"
    cp "${notes}" "${snapshot}/notes.md"
    cp "${REPO}/CHANGELOG.md" "${snapshot}/CHANGELOG.md"
    cp "${REPO}/out/release-plan.yaml" "${snapshot}/release-plan.yaml"
    git -C "${REPO}" show HEAD:versions.yaml > "${REPO}/versions.yaml"
    git -C "${REPO}" show HEAD:CHANGELOG.md > "${REPO}/CHANGELOG.md"
    GITHUB_TOKEN="" run_prepare rc 0.61 "${renderer}" \
        "${SCRIPT_DIR}/changelog-range.sh"
    assert_version "v0.61.0-rc.1" || return
    if ! cmp -s "${notes}" "${snapshot}/notes.md" \
                                                  || ! cmp -s "${REPO}/CHANGELOG.md" "${snapshot}/CHANGELOG.md" \
                                                                   || ! cmp -s "${REPO}/out/release-plan.yaml" "${snapshot}/release-plan.yaml"; then
        fail_test "repeated preparation must produce identical notes, changelog, and plan"
        return
    fi
    ((++PASS))
}

test_unmerged_backport_fails() {
    setup_repo "v0.60.0-rc.1"
    make_release_branch 0.60
    git -C "${REPO}" tag v0.60.0-rc.1
    cat > "${REPO}/backports.json" << 'EOF'
[{"source_pr":123,"backport_merged":false}]
EOF
    run_prepare rc 0.60
    if ((LAST_STATUS == 0)); then
        fail_test "expected an unmerged selected backport to fail"
        return
    fi
    if [[ "${LAST_OUTPUT}" != *"#123"* ]]; then
        fail_test "failure did not identify the missing backport: ${LAST_OUTPUT}"
        return
    fi
    ((++PASS))
}

test_publisher_uses_prepared_notes_for_every_release() {
    local makefile="${SCRIPT_DIR}/../../build/artifacts.mk"

    if grep -Fq -- '--generate-notes' "${makefile}"; then
        fail_test "release publisher still bypasses canonical prepared notes"
        return
    fi
    # shellcheck disable=SC2016 # Literal Make expression under test.
    if ! grep -Fq -- \
        '--release-notes "$(GORELEASER_RELEASE_NOTES)"' "${makefile}"; then
        fail_test "GoReleaser does not use canonical prepared notes"
        return
    fi
    ((++PASS))
}

test_first_rc_rerun_preserves_curated_sections() {
    local existing="${TEST_ROOT}/existing-notes.md"
    local existing_plan="${TEST_ROOT}/existing-plan.yaml"
    local notes="${REPO}/docs/release-notes/v0.61.0-rc.1.md"
    local first_commit second_commit

    setup_repo "v0.60.0"
    git -C "${REPO}" tag v0.60.0
    run_prepare rc 0.61
    [[ "${LAST_STATUS}" == "0" ]] || {
        fail_test "first preparation failed: ${LAST_OUTPUT}"
        return
    }
    sed -i 's/<!-- CURATE HIGHLIGHTS -->/Curated highlight./' "${notes}"
    sed -i 's/<!-- CURATE UPGRADING -->/Curated upgrade guidance./' "${notes}"
    cp "${notes}" "${existing}"
    cp "${REPO}/out/release-plan.yaml" "${existing_plan}"
    first_commit="$(yq -r '.source.productCommit' "${REPO}/out/release-plan.yaml")"

    git -C "${REPO}" checkout -- versions.yaml CHANGELOG.md
    rm -rf "${REPO}/out" "${notes}"
    git -C "${REPO}" commit -q --allow-empty -m "fix: advance main"
    jq '.[2].sourceCommit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"' \
        "${REPO}/siblings.json" >"${REPO}/siblings-new.json"
    mv "${REPO}/siblings-new.json" "${REPO}/siblings.json"
    PREPARATION_OPTIONS=(--existing-plan "${existing_plan}"
        --release-date 2026-08-25)
    run_prepare rc 0.61
    [[ "${LAST_STATUS}" == "0" ]] || {
        fail_test "second preparation failed: ${LAST_OUTPUT}"
        return
    }
    bash "${PRESERVE_SCRIPT}" "${notes}" "${existing}"
    second_commit="$(yq -r '.source.productCommit' "${REPO}/out/release-plan.yaml")"
    if [[ "${first_commit}" != "${second_commit}" ]] ||
        ! cmp -s "${existing_plan}" "${REPO}/out/release-plan.yaml"; then
        fail_test "rerun changed the frozen product, siblings, date, or plan"
        return
    fi
    assert_file_contains "${notes}" 'Curated highlight.' || return
    assert_file_contains "${notes}" 'Curated upgrade guidance.' || return
    assert_file_contains "${notes}" 'Fix release preparation' || return
    ((++PASS))
}

test_first_rc_explicit_cutoff() {
    local cutoff

    setup_repo "v0.60.0"
    git -C "${REPO}" tag v0.60.0
    cutoff="$(git -C "${REPO}" rev-parse HEAD)"
    printf 'new configuration\n' >"${REPO}/cliff.toml"
    commit "fix: later product and tooling change"
    PREPARATION_OPTIONS=(--product-commit "${cutoff}")
    run_prepare rc 0.61
    assert_version v0.61.0-rc.1 || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.source.productCommit' "${cutoff}" || return
    ((++PASS))
}

test_first_rc_rejects_invalid_cutoff() {
    local variant="$1"
    local cutoff expected old

    setup_repo "v0.60.0"
    git -C "${REPO}" tag v0.60.0
    old="$(git -C "${REPO}" rev-parse HEAD)"
    case "${variant}" in
        short) cutoff="${old:0:7}"; expected="full commit SHA" ;;
        ref) cutoff="main"; expected="full commit SHA" ;;
        missing) cutoff="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
            expected="not available" ;;
        tree)
            cutoff="$(git -C "${REPO}" rev-parse 'HEAD^{tree}')"
            expected="must identify a commit"
            ;;
        tag)
            git -C "${REPO}" tag -a cutoff-tag -m "Annotated cutoff"
            cutoff="$(git -C "${REPO}" rev-parse refs/tags/cutoff-tag)"
            expected="must identify a commit"
            ;;
        unreachable)
            cutoff="$(git -C "${REPO}" commit-tree 'HEAD^{tree}' \
                -m 'unrelated root')"
            expected="not reachable"
            ;;
        metadata)
            printf '\nNew release metadata\n' >>"${REPO}/CHANGELOG.md"
            commit "chore(release): change release state"
            cutoff="${old}"; expected="release metadata on main changed"
            ;;
    esac
    PREPARATION_OPTIONS=(--product-commit "${cutoff}")
    run_prepare rc 0.61
    if [[ "${LAST_STATUS}" == 0 || "${LAST_OUTPUT}" != *"${expected}"* ]]; then
        fail_test "${variant} cutoff must fail: ${LAST_OUTPUT}"
        return
    fi
    ((++PASS))
}

test_first_rc_legacy_adoption() {
    local existing_plan="${TEST_ROOT}/legacy-plan.yaml"
    local policy="${1:-stable-only}"
    local cutoff

    setup_repo "v0.60.0"
    git -C "${REPO}" tag v0.60.0
    cutoff="$(git -C "${REPO}" rev-parse HEAD)"
    run_prepare rc 0.61
    assert_version v0.61.0-rc.1 || return
    yq '.source.productRef = "HEAD" | .source.releaseCommitResolution =
        "release PR squash commit on main"' \
        "${REPO}/out/release-plan.yaml" >"${existing_plan}"
    if [[ "${policy}" == legacy ]]; then
        yq -i 'del(.changelogPolicy)' "${existing_plan}"
    fi
    git -C "${REPO}" checkout -- versions.yaml CHANGELOG.md
    commit "fix: advance main after legacy preparation"
    PREPARATION_OPTIONS=(--existing-plan "${existing_plan}")
    run_prepare rc 0.61
    assert_version v0.61.0-rc.1 || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.source.productCommit' "${cutoff}" || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.changelogPolicy' 'stable-only' || return
    git -C "${REPO}" checkout -- versions.yaml CHANGELOG.md
    PREPARATION_OPTIONS+=(--product-commit "$(git -C "${REPO}" rev-parse HEAD)")
    run_prepare rc 0.61
    if [[ "${LAST_STATUS}" == 0 ||
        "${LAST_OUTPUT}" != *"cannot change an existing release cutoff"* ]]; then
        fail_test "adoption must not silently replace the original cutoff"
        return
    fi
    ((++PASS))
}

test_existing_channel_rejects_main_cutoff() {
    local release_type="$1"
    local current="v0.60.0-rc.1"

    [[ "${release_type}" != patch ]] || current="v0.60.0"
    setup_repo "${current}"
    make_release_branch 0.60
    git -C "${REPO}" tag "${current}"
    PREPARATION_OPTIONS=(--product-commit "$(git -C "${REPO}" rev-parse HEAD)")
    run_prepare "${release_type}" 0.60
    if [[ "${LAST_STATUS}" == 0 ||
        "${LAST_OUTPUT}" != *"only valid for a first RC"* ]]; then
        fail_test "${release_type} must retain its release-branch source: ${LAST_OUTPUT}"
        return
    fi
    ((++PASS))
}

test_rerun_rejects_tampered_aliased_plan() {
    setup_repo "v0.60.0"
    git -C "${REPO}" tag v0.60.0
    run_prepare rc 0.61
    assert_version v0.61.0-rc.1 || return
    git -C "${REPO}" checkout -- versions.yaml CHANGELOG.md
    yq -i '.expectedOutputs.cliAssets[0].name = "unapproved-output"' \
        "${REPO}/out/release-plan.yaml"
    PREPARATION_OPTIONS=(--existing-plan out/release-plan.yaml)
    run_prepare rc 0.61
    if [[ "${LAST_STATUS}" == 0 ||
        "${LAST_OUTPUT}" != *"existing frozen plan differs"* ]]; then
        fail_test "an input/output path alias must not bypass plan tamper checks"
        return
    fi
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.expectedOutputs.cliAssets[0].name' 'unapproved-output' || return
    ((++PASS))
}

test_patch_rerun_needs_no_curated_sections() {
    local notes="${REPO}/docs/release-notes/v0.60.3.md"

    setup_repo "v0.60.2"
    make_release_branch 0.60
    git -C "${REPO}" tag v0.60.2
    run_prepare patch 0.60
    [[ "${LAST_STATUS}" == "0" ]] || {
        fail_test "first patch preparation failed: ${LAST_OUTPUT}"
        return
    }
    git -C "${REPO}" checkout -- versions.yaml CHANGELOG.md
    rm -rf "${REPO}/out" "${notes}"
    run_prepare patch 0.60
    [[ "${LAST_STATUS}" == "0" ]] || {
        fail_test "patch regeneration failed: ${LAST_OUTPUT}"
        return
    }
    if grep -Eq '^## (Highlights|Upgrading to Radius )' "${notes}"; then
        fail_test "patch notes unexpectedly require curated sections"
        return
    fi
    assert_file_contains "${notes}" 'Fix release preparation' || return
    ((++PASS))
}

test_bicep_contract_is_frozen_in_plan() {
    local cutoff

    setup_repo "v0.60.0"
    git -C "${REPO}" tag v0.60.0
    node --input-type=module - "${SCRIPT_DIR}" "${REPO}" <<'JS'
import { readFile, writeFile } from "node:fs/promises";
const [scripts, repo] = process.argv.slice(2);
const { bicepExtensionTargets } = await import(`${scripts}/release-bicep-extensions.mjs`);
const file = `${repo}/.github/release-parity/targets.json`;
const outputs = JSON.parse(await readFile(file));
outputs.bicepExtensionsContract = "ghcr-v1";
outputs.ociArtifacts = bicepExtensionTargets;
await writeFile(file, JSON.stringify(outputs));
JS
    commit "feat: enable the GHCR Bicep contract"
    cutoff="$(git -C "${REPO}" rev-parse HEAD)"
    git -C "${REPO}" show v0.60.0:.github/release-parity/targets.json \
        > "${REPO}/.github/release-parity/targets.json"
    commit "test: change the Bicep targets after the cutoff"
    PREPARATION_OPTIONS=(--product-commit "${cutoff}")
    run_prepare rc 0.61
    assert_version "v0.61.0-rc.1" || return
    assert_yq_value "${REPO}/.github/release-plans/v0.61.0-rc.1.yaml" \
        '.expectedOutputs.bicepExtensionsContract' 'ghcr-v1' || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.expectedOutputs.ociArtifacts[0].repository' \
        'ghcr.io/radius-project/bicep-types-aws' || return
    ((++PASS))
}

add_deployment_engine_sibling() {
    jq '. + [{"name": "deployment-engine",
        "repository": "radius-project/deployment-engine",
        "sourceRef": "main",
        "sourceCommit": "4444444444444444444444444444444444444444"}]' \
        "${REPO}/siblings.json" >"${REPO}/siblings-four.json"
    mv "${REPO}/siblings-four.json" "${REPO}/siblings.json"
}

test_legacy_channel_rejects_deployment_engine_sibling() {
    setup_repo "v0.60.0"
    git -C "${REPO}" tag v0.60.0
    add_deployment_engine_sibling
    run_prepare rc 0.61
    if ((LAST_STATUS == 0)) ||
        [[ "${LAST_OUTPUT}" != *"sibling repository state is invalid"* ]]; then
        fail_test "legacy channel must reject a Deployment Engine entry: ${LAST_OUTPUT}"
        return
    fi
    ((++PASS))
}

test_contract_two_plan_covers_deployment_engine() {
    local existing_plan="${TEST_ROOT}/existing-contract-two-plan.yaml"
    local de_commit="4444444444444444444444444444444444444444"

    setup_repo "v0.60.0"
    yq -i '.supported[0] = {"channel": "0.63", "version": "v0.63.0"}' \
        "${REPO}/versions.yaml"
    commit "chore: ship v0.63.0"
    git -C "${REPO}" tag v0.63.0

    run_prepare rc 0.64
    if ((LAST_STATUS == 0)) ||
        [[ "${LAST_OUTPUT}" != *"sibling repository state is invalid"* ]]; then
        fail_test "unified channel must require a Deployment Engine entry: ${LAST_OUTPUT}"
        return
    fi

    add_deployment_engine_sibling
    run_prepare rc 0.64
    assert_version "v0.64.0-rc.1" || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.releaseContractVersion' '2' || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.schemaVersion' '2' || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '[.siblingRepositories[].name] | join(",")' \
        'recipes,dashboard,bicep-types-aws,deployment-engine' || return
    assert_yq_value "${REPO}/out/release-plan.yaml" \
        '.siblingRepositories[3].sourceCommit' "${de_commit}" || return
    if ! cmp -s "${REPO}/out/release-plan.yaml" \
        "${REPO}/.github/release-plans/v0.64.0-rc.1.yaml"; then
        fail_test "tracked unified release plan differs from generated output"
        return
    fi

    cp "${REPO}/out/release-plan.yaml" "${existing_plan}"
    git -C "${REPO}" checkout -- versions.yaml CHANGELOG.md
    rm -rf "${REPO}/out" "${REPO}/docs/release-notes/v0.64.0-rc.1.md"
    PREPARATION_OPTIONS=(--existing-plan "${existing_plan}")
    run_prepare rc 0.64
    if ((LAST_STATUS != 0)) ||
        ! cmp -s "${existing_plan}" "${REPO}/out/release-plan.yaml"; then
        fail_test "unified frozen plan must be reproduced exactly: ${LAST_OUTPUT}"
        return
    fi

    sed -i '/^releaseContractVersion: 2$/d' "${existing_plan}"
    git -C "${REPO}" checkout -- versions.yaml CHANGELOG.md
    run_prepare rc 0.64
    if ((LAST_STATUS == 0)) ||
        [[ "${LAST_OUTPUT}" != *"existing frozen plan differs"* ]]; then
        fail_test "dropping the contract marker must be rejected: ${LAST_OUTPUT}"
        return
    fi
    ((++PASS))
}

main() {
    local variant
    TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/prepare-release-test-XXXXXX")"

    test_first_rc
    test_contract_two_plan_covers_deployment_engine
    test_legacy_channel_rejects_deployment_engine_sibling
    test_first_rc_reviews_pin_without_writing_aws
    test_bicep_contract_is_frozen_in_plan
    test_first_rc_keeps_previous_stable_supported
    test_first_rc_requires_latest_stable
    test_pending_supported_release_blocks_preparation v0.60.0
    test_pending_supported_release_blocks_preparation v0.59.1
    test_subsequent_rc
    test_changelog_pins_product_commit rc 0.61 v0.60.0 v0.61.0-rc.1 refs/heads/main
    test_changelog_pins_product_commit rc 0.60 v0.60.0-rc.1 \
        v0.60.0-rc.2 refs/remotes/origin/release/0.60
    test_changelog_pins_product_commit final 0.60 v0.60.0-rc.1 \
        v0.60.0 refs/remotes/origin/release/0.60
    test_changelog_pins_product_commit patch 0.60 v0.60.1 \
        v0.60.2 refs/remotes/origin/release/0.60
    test_subsequent_rc_has_only_new_changes
    test_stable_note_boundaries final
    test_stable_note_boundaries patch
    test_subsequent_rc_rejects_stale_metadata
    test_subsequent_rc_rejects_divergent_branch
    test_subsequent_rc_rejects_historical_form
    test_final
    test_final_deprecates_previous_supported
    test_final_rejects_unvalidated_branch_tip
    test_final_rejects_out_of_policy_rc_number
    test_version_only_does_not_mutate_files
    test_patch
    test_legacy_history legacy
    test_legacy_history mixed
    test_unmerged_backport_fails
    test_publisher_uses_prepared_notes_for_every_release
    test_first_rc_rerun_preserves_curated_sections
    test_first_rc_explicit_cutoff
    for variant in short ref missing tree tag unreachable metadata; do
        test_first_rc_rejects_invalid_cutoff "${variant}"
    done
    test_first_rc_legacy_adoption
    test_first_rc_legacy_adoption legacy
    test_rerun_rejects_tampered_aliased_plan
    for variant in rc final patch; do
        test_existing_channel_rejects_main_cutoff "${variant}"
    done
    test_patch_rerun_needs_no_curated_sections

    if ((FAIL > 0)); then
        echo "prepare release tests failed: ${PASS} passed, ${FAIL} failed"
        exit 1
    fi

    echo "prepare release tests passed (${PASS} tests)"
}

main "$@"
