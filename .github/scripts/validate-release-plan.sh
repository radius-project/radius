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
BODY_FILE=""
FILES_FILE=""
BASE_SHA=""
HEAD_DIR=""
REPOSITORY=""
BACKPORTS_FILE=""
TEMP_DIR=""
GENERATED_WORKTREE=""
PREPARE_RELEASE_SCRIPT="${PREPARE_RELEASE_SCRIPT:-}"
if [[ -z "${PREPARE_RELEASE_SCRIPT}" ]]; then
    PREPARE_RELEASE_SCRIPT="${SCRIPT_DIR}/prepare-release.sh"
fi

cleanup() {
    if [[ -n "${GENERATED_WORKTREE}" && -d "${GENERATED_WORKTREE}" ]]; then
        git worktree remove --force "${GENERATED_WORKTREE}" \
            > /dev/null 2>&1 || true
    fi
    if [[ -n "${TEMP_DIR}" && -d "${TEMP_DIR}" ]]; then
        rm -rf "${TEMP_DIR}"
    fi
}
trap cleanup EXIT

fail() {
    echo "Error: $*" >&2
    exit 1
}

usage() {
    cat << 'EOF'
Usage: validate-release-plan.sh --body-file <path> --files-file <path> \
    --base-sha <commit> --head-dir <path> --repository <owner/repo> \
    --backports-file <fresh shared-action collection>
EOF
}

plan_value() {
    yq -r "$1" "${TEMP_DIR}/release-plan.yaml"
}

extract_plan() {
    local start_count end_count

    start_count="$(
        grep -Fc '<!-- radius-release-plan:start -->' "${BODY_FILE}"
    )"
    end_count="$(grep -Fc '<!-- radius-release-plan:end -->' "${BODY_FILE}")"
    if [[ "${start_count}" != "1" || "${end_count}" != "1" ]]; then
        fail "pull request body must contain exactly one release plan"
    fi

    awk '
        /<!-- radius-release-plan:start -->/ { active = 1; next }
        /<!-- radius-release-plan:end -->/ { active = 0; exit }
        active && /^```(yaml)?$/ { next }
        active { print }
    ' "${BODY_FILE}" > "${TEMP_DIR}/release-plan.yaml"
    if ! yq -e '.' "${TEMP_DIR}/release-plan.yaml" > /dev/null; then
        fail "release plan is not valid YAML"
    fi
}

validate_files() {
    local version="$1"
    local plan_path="$2"
    local expected="${TEMP_DIR}/expected-files.txt"
    local actual="${TEMP_DIR}/actual-files.txt"

    {
        if [[ "$(plan_value '.releaseType')" != rc ]]; then
            echo 'CHANGELOG.md'
        fi
        echo "${plan_path}"
        echo "docs/release-notes/${version}.md"
        echo 'versions.yaml'
    } | sort > "${expected}"
    jq -e 'type == "array" and all(.[]; type == "string")' \
        "${FILES_FILE}" > /dev/null || fail "changed-files input is invalid"
    jq -r '.[]' "${FILES_FILE}" | tr -d '\r' | sort > "${actual}"
    if ! diff -u "${expected}" "${actual}"; then
        fail "release PR changes files outside the generated contract"
    fi
}

canonical_json() {
    local input="$1"
    local expression="$2"
    local output="$3"

    yq -o=json -I=0 "${expression}" "${input}" > "${output}.raw"
    tr -d '\r' < "${output}.raw" | jq -S -c . > "${output}"
    rm "${output}.raw"
}

normalize_text() {
    tr -d '\r' < "$1" > "$2"
}

normalize_release_notes() {
    local input="$1"
    local output="$2"

    tr -d '\r' < "${input}" | awk '
        /^## Highlights$/ || /^## Upgrading to Radius / {
            print
            print "<!-- curated by maintainer -->"
            curated = 1
            next
        }
        curated && /^## / { curated = 0 }
        curated { next }
        { print }
    ' > "${output}"
}

sibling_repository_names() {
    case "$(radius_release_plan_contract "$1")" in
        1) echo '["recipes", "dashboard", "bicep-types-aws"]' ;;
        2) echo '["recipes", "dashboard", "bicep-types-aws", "deployment-engine"]' ;;
        *) return 1 ;;
    esac
}

# The approved plan is authoritative for sibling commits. A sibling branch
# that advanced after preparation is not drift; each frozen commit must only
# still be reachable from the branch it was captured on, so the controller
# can create the sibling release branch and tag at exactly that commit.
verify_planned_siblings() {
    local channel="$1"
    local planned="$2"
    local scratch="${TEMP_DIR}/sibling-scratch"
    local name source_ref source_commit repository head names

    names="$(sibling_repository_names "${channel}")" ||
        fail "release channel must use X.Y format"
    CHANNEL="${channel}" NAMES="${names}" jq -e '
        type == "array" and
        map(.name) == (env.NAMES | fromjson) and
        all(.[].sourceCommit; test("^[0-9a-f]{40}$")) and
        all(.[].sourceRef; . == "main" or . == ("release/" + env.CHANNEL)) and
        all(.[]; .repository == ("radius-project/" + .name))
    ' "${planned}" > /dev/null || fail "sibling repository state is invalid"

    git init -q "${scratch}"
    # Each fetch adds a pack, and background maintenance repacks them. It can
    # still be writing here when the EXIT trap removes the directory, which
    # fails the removal and this script.
    git -C "${scratch}" config maintenance.auto false
    git -C "${scratch}" config gc.auto 0
    while IFS=$'\t' read -r name source_ref source_commit; do
        repository="$(sibling_repository_url "${name}")"
        sibling_git "${name}" -C "${scratch}" fetch -q --no-tags "${repository}" \
            "refs/heads/${source_ref}" \
                                       || fail "could not fetch ${source_ref} from ${repository}"
        head="$(git -C "${scratch}" rev-parse FETCH_HEAD)"
        git -C "${scratch}" merge-base --is-ancestor "${source_commit}" \
            "${head}" 2> /dev/null \
                                  || fail "planned ${name} commit ${source_commit} is not reachable from ${source_ref} at ${head}"
        if [[ "${name}" == "bicep-types-aws" ]]; then
            if jq -e 'any(.[]; has("radiusPin"))' "${planned}" >/dev/null; then
                node "${SCRIPT_DIR}/aws-pin-plan.mjs" verify "${scratch}" \
                    "$(plan_value '.source.productCommit')" \
                    "$(jq -ce '.[] | select(.name == "bicep-types-aws")' "${planned}")" \
                    < /dev/null
                bash "${SCRIPT_DIR}/verify-aws-pin-readers.sh" \
                    "$(plan_value '.source.productCommit')"
            else
                bash "${SCRIPT_DIR}/verify-bicep-types-aws-radius-pin.sh" \
                    "${scratch}" "${source_commit}" \
                    "$(plan_value '.source.productCommit')" < /dev/null
            fi
        fi
    done < <(jq -r '.[] | [.name, .sourceRef, .sourceCommit] | @tsv' \
        "${planned}")
}

regenerate_release() {
    local release_type="$1"
    local channel="$2"
    local release_date="$3"
    local backports_file="$4"
    local siblings_file="$5"
    local output_dir="${TEMP_DIR}/generated-output"
    local product_ref product_commit
    local -a source_options=()

    product_ref="$(plan_value '.source.productRef')"
    product_commit="$(plan_value '.source.productCommit')"
    if [[ "${product_ref}" == "refs/heads/main" ||
        "${product_ref}" == "HEAD" ]]; then
        source_options=(--product-commit "${product_commit}")
    fi

    GENERATED_WORKTREE="${TEMP_DIR}/generated-worktree"
    git worktree add --quiet --detach "${GENERATED_WORKTREE}" "${BASE_SHA}"
    pushd "${GENERATED_WORKTREE}" > /dev/null
    GITHUB_TOKEN="${GITHUB_TOKEN:-}" GITHUB_REPO="${REPOSITORY}" \
        bash "${PREPARE_RELEASE_SCRIPT}" \
        --release-type "${release_type}" --channel "${channel}" \
        --release-date "${release_date}" \
        --backports-file "${backports_file}" \
        --sibling-repositories-file "${siblings_file}" \
        "${source_options[@]}" \
        --output-dir "${output_dir}" > /dev/null
    popd > /dev/null

    # Legacy plans retain their exact-main contract until re-preparation.
    if [[ "${product_ref}" == "HEAD" ]]; then
        local plan_path
        plan_path="$(plan_value '.releasePlanPath')"
        local generated_plan
        for generated_plan in "${output_dir}/release-plan.yaml" \
            "${GENERATED_WORKTREE}/${plan_path}"; do
            yq -i '.source.productRef = "HEAD" |
                .source.releaseCommitResolution =
                    "release PR squash commit on main"' "${generated_plan}"
        done
    fi
}

validate_generated_contents() {
    local version="$1"
    local release_type="$2"
    local channel="$3"
    local release_date="$4"
    local plan_path="$5"
    local expected_backports planned_siblings expected_notes actual_notes
    local recipe_commit="" docs_commit="" samples_commit="" content_commits plan_format='.'

    expected_backports="${BACKPORTS_FILE}"
    canonical_json "${TEMP_DIR}/release-plan.yaml" '.includedBackports' \
        "${TEMP_DIR}/planned-backports.json"
    jq -S -c . "${expected_backports}" > "${TEMP_DIR}/live-backports.json"
    if ! diff -u "${TEMP_DIR}/live-backports.json" \
        "${TEMP_DIR}/planned-backports.json"; then
        fail "included backports no longer match repository state"
    fi

    planned_siblings="${TEMP_DIR}/planned-siblings.json"
    canonical_json "${TEMP_DIR}/release-plan.yaml" \
        '.siblingRepositories' "${planned_siblings}"
    verify_planned_siblings "${channel}" "${planned_siblings}"

    if [[ "${release_type}" == final ]]; then
        recipe_commit="$(bash "${SCRIPT_DIR}/resolve-recipe-source.sh" \
            "${TEMP_DIR}/release-plan.yaml")"
        # The build checks these pins against the last RC's receipts.
        content_commits="$(yq -o=json -I=0 'to_entries' "${TEMP_DIR}/release-plan.yaml" | jq -ers '
            select(length == 1) | .[0] | select(length == (unique_by(.key) | length)) |
            from_entries | [.docsSourceCommit, .samplesSourceCommit] |
            select(all(.[]; type == "string" and test("^[0-9a-f]{40}\\z"))) | join(" ")
        ')" || fail "a final plan must pin unambiguous docsSourceCommit and samplesSourceCommit values"
        read -r docs_commit samples_commit <<<"${content_commits}"
        # Keep duplicate top-level keys visible in the committed copy too.
        plan_format='to_entries | sort_by(.key)'
    fi
    RECIPE_SOURCE_COMMIT="${recipe_commit}" DOCS_SOURCE_COMMIT="${docs_commit}" \
        SAMPLES_SOURCE_COMMIT="${samples_commit}" regenerate_release \
        "${release_type}" "${channel}" "${release_date}" \
        "${expected_backports}" "${planned_siblings}"

    canonical_json "${TEMP_DIR}/release-plan.yaml" "${plan_format}" \
        "${TEMP_DIR}/actual-plan.json"
    canonical_json "${TEMP_DIR}/generated-output/release-plan.yaml" "${plan_format}" \
        "${TEMP_DIR}/expected-plan.json"
    if ! diff -u "${TEMP_DIR}/expected-plan.json" \
        "${TEMP_DIR}/actual-plan.json"; then
        fail "release plan differs from trusted regeneration"
    fi

    canonical_json "${HEAD_DIR}/${plan_path}" "${plan_format}" \
        "${TEMP_DIR}/committed-plan.json"
    if ! diff -u "${TEMP_DIR}/actual-plan.json" \
        "${TEMP_DIR}/committed-plan.json"; then
        fail "committed release plan differs from the pull request body"
    fi
    canonical_json "${GENERATED_WORKTREE}/${plan_path}" "${plan_format}" \
        "${TEMP_DIR}/generated-tracked-plan.json"
    if ! diff -u "${TEMP_DIR}/expected-plan.json" \
        "${TEMP_DIR}/generated-tracked-plan.json"; then
        fail "tracked release plan differs from trusted regeneration"
    fi

    canonical_json "${HEAD_DIR}/versions.yaml" '.' \
        "${TEMP_DIR}/actual-versions.json"
    canonical_json "${GENERATED_WORKTREE}/versions.yaml" '.' \
        "${TEMP_DIR}/expected-versions.json"
    if ! diff -u "${TEMP_DIR}/expected-versions.json" \
        "${TEMP_DIR}/actual-versions.json"; then
        fail "versions.yaml differs from trusted regeneration"
    fi

    normalize_text "${HEAD_DIR}/CHANGELOG.md" \
        "${TEMP_DIR}/actual-changelog.md"
    normalize_text "${GENERATED_WORKTREE}/CHANGELOG.md" \
        "${TEMP_DIR}/expected-changelog.md"
    if ! diff -u "${TEMP_DIR}/expected-changelog.md" \
        "${TEMP_DIR}/actual-changelog.md"; then
        fail "CHANGELOG.md differs from trusted regeneration"
    fi

    expected_notes="${GENERATED_WORKTREE}/docs/release-notes/${version}.md"
    actual_notes="${HEAD_DIR}/docs/release-notes/${version}.md"
    [[ -f "${actual_notes}" ]] || fail "generated release notes are missing"
    normalize_release_notes "${expected_notes}" \
        "${TEMP_DIR}/expected-notes.md"
    normalize_release_notes "${actual_notes}" "${TEMP_DIR}/actual-notes.md"
    if ! diff -u "${TEMP_DIR}/expected-notes.md" \
        "${TEMP_DIR}/actual-notes.md"; then
        fail "release notes differ outside Highlights or Upgrading"
    fi
}

validate_source() {
    local channel="$1"
    local product_ref product_commit release_commit expected_ref actual_commit

    product_ref="$(plan_value '.source.productRef')"
    product_commit="$(plan_value '.source.productCommit')"
    release_commit="$(plan_value '.source.releaseCommit')"
    if [[ "${release_commit}" != "null" ]]; then
        fail "releaseCommit must remain unresolved during preparation"
    fi
    if [[ "$(plan_value '.source.releaseCommitResolution')" == "null" ]]; then
        fail "releaseCommitResolution is required"
    fi
    [[ "${product_commit}" =~ ^[0-9a-f]{40}$ ]] ||
        fail "product commit must be a full commit SHA"

    if [[ "${product_ref}" == "refs/heads/main" ]]; then
        [[ "$(plan_value '.releaseType')" == "rc" &&
            "$(plan_value '.version')" == "v${channel}.0-rc.1" ]] ||
            fail "frozen main sources are only valid for a first RC"
        git merge-base --is-ancestor "${product_commit}" "${BASE_SHA}" ||
            fail "frozen product commit is not reachable from the trusted base"
        git diff --quiet "${product_commit}" "${BASE_SHA}" -- \
            versions.yaml CHANGELOG.md ||
            fail "release metadata on main changed since the frozen product commit"
        return
    fi

    if [[ "${product_ref}" == "HEAD" ]]; then
        if [[ "${product_commit}" != "${BASE_SHA}" ]]; then
            fail "main advanced; rerun release preparation"
        fi
        return
    fi

    expected_ref="refs/remotes/origin/release/${channel}"
    if [[ "${product_ref}" != "${expected_ref}" ]]; then
        fail "productRef must be refs/heads/main, HEAD, or ${expected_ref}"
    fi
    if ! actual_commit="$(git rev-parse "${expected_ref}^{commit}")"; then
        fail "release/${channel} is not available"
    fi
    if [[ "${actual_commit}" != "${product_commit}" ]]; then
        fail "release/${channel} advanced beyond the approved commit"
    fi
}

validate_policy() {
    local release_type="$1"
    local channel="$2"
    local version="$3"
    local policy_output="${TEMP_DIR}/policy"
    local expected_version

    bash "${SCRIPT_DIR}/prepare-release.sh" \
        --release-type "${release_type}" --channel "${channel}" \
        --output-dir "${policy_output}" --version-only > /dev/null
    expected_version="$(< "${policy_output}/version.txt")"
    if [[ "${version}" != "${expected_version}" ]]; then
        fail "planned version ${version} no longer matches ${expected_version}"
    fi
}

main() {
    local version release_type channel release_date chart_version release_branch
    local release_plan_path canonical_version_pattern expected_repository

    while [[ $# -gt 0 ]]; do
        case "$1" in
            --body-file)
                BODY_FILE="${2:-}"
                shift 2
                ;;
            --files-file)
                FILES_FILE="${2:-}"
                shift 2
                ;;
            --base-sha)
                BASE_SHA="${2:-}"
                shift 2
                ;;
            --head-dir)
                HEAD_DIR="${2:-}"
                shift 2
                ;;
            --repository)
                REPOSITORY="${2:-}"
                shift 2
                ;;
            --backports-file)
                BACKPORTS_FILE="${2:-}"
                shift 2
                ;;
            -h | --help)
                usage
                exit 0
                ;;
            *) fail "unknown option: $1" ;;
        esac
    done

    [[ -f "${BODY_FILE}" ]] || fail "pull request body file not found"
    [[ -f "${FILES_FILE}" ]] || fail "changed-files file not found"
    [[ -d "${HEAD_DIR}" ]] || fail "pull request head directory not found"
    if [[ ! "${REPOSITORY}" =~ ^[^/]+/[^/]+$ ]]; then
        fail "repository must use owner/name format"
    fi
    if ! git rev-parse --verify --quiet \
        "${BASE_SHA}^{commit}" > /dev/null; then
        fail "base SHA is not a commit"
    fi
    command -v jq > /dev/null || fail "required command not found: jq"
    command -v yq > /dev/null || fail "required command not found: yq"
    [[ -f "${BACKPORTS_FILE}" ]] \
        || fail "fresh backports file from the shared action is required"
    jq -e 'type == "array"' "${BACKPORTS_FILE}" > /dev/null \
        || fail "backports file must contain a JSON array"

    TEMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/release-plan-test-XXXXXX")"
    extract_plan

    if [[ "$(plan_value '.schemaVersion')" != "2" ]]; then
        fail "unsupported release plan schema"
    fi
    if [[ "$(plan_value '.changelogPolicy')" != stable-only ]]; then
        fail "release preparation must use the stable-only changelog policy; rerun Prepare Release"
    fi
    version="$(plan_value '.version')"
    release_type="$(plan_value '.releaseType')"
    channel="$(plan_value '.channel')"
    release_date="$(plan_value '.releaseDate')"
    chart_version="$(plan_value '.chartVersion')"
    release_branch="$(plan_value '.releaseBranch')"
    release_plan_path="$(plan_value '.releasePlanPath')"
    # Numeric identifiers reject leading zeros, matching the semver policy in
    # .github/scripts/release-version.sh.
    canonical_version_pattern='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)'
    canonical_version_pattern+='\.(0|[1-9][0-9]*)(-rc\.[1-9][0-9]*)?$'
    if [[ ! "${version}" =~ ${canonical_version_pattern} ]]; then
        fail "planned version is not canonical"
    fi
    if [[ ! "${release_type}" =~ ^(rc|final|patch)$ ]]; then
        fail "planned release type is invalid"
    fi
    if [[ ! "${channel}" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
        fail "planned channel is invalid"
    fi
    if [[ ! "${release_date}" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]]; then
        fail "planned release date is invalid"
    fi
    if [[ "${chart_version}" != "${version#v}" ]]; then
        fail "chart version does not match release version"
    fi
    if [[ "${release_branch}" != "release/${channel}" ]]; then
        fail "release branch does not match the channel"
    fi
    if [[ "${release_plan_path}" != ".github/release-plans/${version}.yaml" ]]; then
        fail "release plan path does not match the version"
    fi
    expected_repository="$(plan_value '.expectedOutputs.repository')"
    if [[ "${expected_repository}" != "radius-project/radius" ]]; then
        fail "expected output contract is invalid"
    fi
    if [[ "$(plan_value '.includedBackports | type')" != "!!seq" ]]; then
        fail "includedBackports must be an array"
    fi
    if [[ "$(
        plan_value '[.includedBackports[].backport_merged] | all'
    )" != "true" ]]; then
        fail "release plan contains an incomplete backport"
    fi

    validate_policy "${release_type}" "${channel}" "${version}"
    validate_source "${channel}"
    if [[ "$(plan_value '.siblingRepositories | type')" != "!!seq" ]]; then
        fail "siblingRepositories must be an array"
    fi
    validate_files "${version}" "${release_plan_path}"
    validate_generated_contents "${version}" "${release_type}" "${channel}" \
        "${release_date}" "${release_plan_path}"
    echo "Release plan ${version} is valid."
}

main "$@"
