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

RELEASE_TYPE=""
CHANNEL=""
BACKPORTS_FILE=""
SIBLING_REPOSITORIES_FILE=""
OUTPUT_DIR=""
VERSIONS_FILE="versions.yaml"
CHANGELOG_FILE="CHANGELOG.md"
RELEASE_NOTES_TEMPLATE="docs/release-notes/template.md"
PATCH_NOTES_TEMPLATE="docs/release-notes/template_patch.md"
TARGETS_FILE=".github/release-parity/targets.json"
CLIFF_CONFIG="cliff.toml"
GIT_CLIFF="${GIT_CLIFF:-git-cliff}"
CHANGELOG_RANGE_SCRIPT="${CHANGELOG_RANGE_SCRIPT:-}"
if [[ -z "${CHANGELOG_RANGE_SCRIPT}" ]]; then
    CHANGELOG_RANGE_SCRIPT="${SCRIPT_DIR}/changelog-range.sh"
fi
VERSION_ONLY=false
RELEASE_DATE="${RELEASE_DATE:-$(date -u +%F)}"
PRODUCT_COMMIT=""
EXISTING_PLAN=""
TEMP_DIR=""

cleanup() {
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
Usage: prepare-release.sh --release-type <rc|final|patch> --channel <X.Y> \
    --backports-file <path> --sibling-repositories-file <path> \
    --output-dir <path> [file options]

Final preparation requires RECIPE_SOURCE_COMMIT from contrib main, and
DOCS_SOURCE_COMMIT and SAMPLES_SOURCE_COMMIT validated by the last RC.

File options:
    --versions-file <path>
    --changelog-file <path>
    --release-notes-template <path>
    --patch-notes-template <path>
    --targets-file <path>
    --cliff-config <path>
    --release-date <YYYY-MM-DD>

First RC source options:
    --product-commit <full-sha>  Freeze a commit reachable from main.
    --existing-plan <path>      Retain its cutoff, siblings, and release date.
    Templates/config/targets must be tracked paths at the frozen commit.

Modes:
    --version-only  Calculate the policy version without changing files.
EOF
}

require_command() {
    command -v "$1" > /dev/null || fail "required command not found: $1"
}

channel_version() {
    yq -r ".supported[] | select(.channel == \"${CHANNEL}\") | .version" \
        "${VERSIONS_FILE}" | head -1
}

latest_supported_version() {
    yq -r '.supported[0].version // ""' "${VERSIONS_FILE}"
}

release_branch_ref() {
    local branch="release/${CHANNEL}"

    if git rev-parse --verify --quiet "refs/remotes/origin/${branch}^{commit}" \
        > /dev/null; then
        printf 'refs/remotes/origin/%s\n' "${branch}"
        return 0
    fi
    if git rev-parse --verify --quiet "refs/heads/${branch}^{commit}" \
        > /dev/null; then
        printf 'refs/heads/%s\n' "${branch}"
        return 0
    fi
    return 1
}

# Channel-scoped patterns are built from the shared policy constants so the
# RC and patch number rules stay defined in exactly one place.
channel_rc_pattern() {
    printf '^v%s\\.0-rc\\.?(%s)$' "${CHANNEL//./\\.}" "${RADIUS_RC_NUMBER}"
}

channel_patch_pattern() {
    printf '^v%s\\.%s$' "${CHANNEL//./\\.}" "${RADIUS_SEMVER_NUMBER}"
}

is_stable_release_tag() {
    local number="${1#v}"

    [[ "${number}" != *-* ]] && is_radius_release_version "${number}"
}

highest_rc_number() {
    local tag
    local highest=0
    local pattern

    pattern="$(channel_rc_pattern)"
    while IFS= read -r tag; do
        if [[ "${tag}" =~ ${pattern} ]]; then
            if ((10#${BASH_REMATCH[1]} > highest)); then
                highest=$((10#${BASH_REMATCH[1]}))
            fi
        fi
    done < <(git tag --list "v${CHANNEL}.0-rc*" --sort=version:refname)

    printf '%s\n' "${highest}"
}

# SemVer orders rc.N before rcN, so a dotted candidate never follows a
# historical one within the same version: neither the current RC nor the
# highest RC tag may use the historical form.
channel_uses_historical_rc() {
    local current="$1"
    local rc_number="$2"

    if is_legacy_rc_version "${current#v}"; then
        return 0
    fi
    git rev-parse --verify --quiet \
        "refs/tags/v${CHANNEL}.0-rc${rc_number}^{commit}" > /dev/null
}

newest_stable_tag() {
    local tag

    while IFS= read -r tag; do
        if is_stable_release_tag "${tag}"; then
            printf '%s\n' "${tag}"
            return 0
        fi
    done < <(git tag --list 'v*' --sort=-version:refname)
    return 1
}

next_channel() {
    local version="$1"
    local stable="${version#v}"
    local major minor

    stable="${stable%%-*}"
    IFS='.' read -r major minor _ <<< "${stable}"
    printf '%s.%s\n' "${major}" "$((10#${minor} + 1))"
}

calculate_version() {
    local current latest rc_number branch_ref current_rc_pattern

    current="$(channel_version)"
    latest="$(latest_supported_version)"
    branch_ref="$(release_branch_ref || true)"

    case "${RELEASE_TYPE}" in
        rc)
            rc_number="$(highest_rc_number)"
            if ((rc_number == 0)); then
                if [[ -n "${branch_ref}" ]]; then
                    fail "release/${CHANNEL} exists but has no RC tags"
                fi
                if ! is_stable_release_tag "${latest}"; then
                    fail "latest supported version must be stable"
                fi
                if [[ "${CHANNEL}" != "$(next_channel "${latest}")" ]]; then
                    fail "first RC channel must follow ${latest}"
                fi
                printf 'v%s.0-rc.1\n' "${CHANNEL}"
                return
            fi
            if [[ -z "${branch_ref}" ]]; then
                fail "release/${CHANNEL} is required for another RC"
            fi
            current_rc_pattern="$(channel_rc_pattern)"
            if [[ ! "${current}" =~ ${current_rc_pattern} ]]; then
                fail "versions.yaml has no current RC for ${CHANNEL}"
            fi
            if ((10#${BASH_REMATCH[1]} != rc_number)); then
                fail "versions.yaml RC does not match the highest tag"
            fi
            if channel_uses_historical_rc "${current}" "${rc_number}"; then
                fail "${current} uses the historical RC form; a dotted RC cannot follow it within one version, so cut the final release from the validated RC or start a new version"
            fi
            if ! git merge-base --is-ancestor "refs/tags/${current}" \
                "${branch_ref}"; then
                fail "${current} is not reachable from release/${CHANNEL}"
            fi
            printf 'v%s.0-rc.%s\n' "${CHANNEL}" "$((rc_number + 1))"
            ;;
        final)
            if [[ -z "${branch_ref}" ]]; then
                fail "release/${CHANNEL} is required for a final release"
            fi
            local rc_pattern rc_commit branch_commit
            rc_pattern="$(channel_rc_pattern)"
            if [[ ! "${current}" =~ ${rc_pattern} ]]; then
                fail "versions.yaml has no RC for ${CHANNEL}"
            fi
            if ! rc_commit="$(
                git rev-parse --verify "refs/tags/${current}^{commit}"
            )"; then
                fail "RC tag does not exist: ${current}"
            fi
            branch_commit="$(git rev-parse "${branch_ref}^{commit}")"
            if [[ "${branch_commit}" != "${rc_commit}" ]]; then
                fail "release/${CHANNEL} advanced; validate another RC"
            fi
            printf 'v%s.0\n' "${CHANNEL}"
            ;;
        patch)
            if [[ -z "${branch_ref}" ]]; then
                fail "release/${CHANNEL} is required for a patch"
            fi
            local patch_pattern
            patch_pattern="$(channel_patch_pattern)"
            if [[ ! "${current}" =~ ${patch_pattern} ]]; then
                fail "versions.yaml has no stable ${CHANNEL} release"
            fi
            if ! git rev-parse --verify --quiet \
                "refs/tags/${current}^{commit}" > /dev/null; then
                fail "stable tag does not exist: ${current}"
            fi
            if ! git merge-base --is-ancestor "refs/tags/${current}" \
                "${branch_ref}"; then
                fail "${current} is not reachable from release/${CHANNEL}"
            fi
            printf 'v%s.%s\n' "${CHANNEL}" \
                "$((10#${BASH_REMATCH[1]} + 1))"
            ;;
    esac
}

validate_completed_releases() {
    local supported_versions supported_version

    supported_versions="$(yq -r '.supported[].version' "${VERSIONS_FILE}")"
    while IFS= read -r supported_version; do
        if ! git rev-parse --verify --quiet \
            "refs/tags/${supported_version}^{commit}" > /dev/null; then
            fail "supported release ${supported_version} has no tag; complete that release before preparing another"
        fi
    done <<< "${supported_versions}"
}

validate_backports() {
    local branch_ref="$1"
    local missing

    if ! jq -e 'type == "array"' "${BACKPORTS_FILE}" > /dev/null; then
        fail "backports file must contain a JSON array"
    fi

    if [[ -z "${branch_ref}" ]]; then
        if [[ "$(jq 'length' "${BACKPORTS_FILE}")" != "0" ]]; then
            fail "a first RC already contains main; omit backports"
        fi
        return
    fi

    missing="$(jq -r \
        '.[] | select(.backport_merged != true) | "#\(.source_pr)"' \
        "${BACKPORTS_FILE}" | paste -sd, -)"
    if [[ -n "${missing}" ]]; then
        fail "backports missing from release/${CHANNEL}: ${missing}"
    fi
}

validate_sibling_repositories() {
    local contract expected_names

    contract="$(radius_release_plan_contract "${CHANNEL}")" ||
        fail "release channel must use X.Y format"
    expected_names='["recipes", "dashboard", "bicep-types-aws"]'
    if [[ "${contract}" == 2 ]]; then
        expected_names='["recipes", "dashboard", "bicep-types-aws", "deployment-engine"]'
    fi
    CHANNEL="${CHANNEL}" EXPECTED_NAMES="${expected_names}" jq -e '
        type == "array" and
        map(.name) == (env.EXPECTED_NAMES | fromjson) and
        all(.[].sourceCommit; test("^[0-9a-f]{40}$")) and
        all(.[].repository; test("^radius-project/[^/]+$")) and
        all(.[].sourceRef;
            . == "main" or . == ("release/" + env.CHANNEL)) and
        all(.[]; .repository == ("radius-project/" + .name))
    ' "${SIBLING_REPOSITORIES_FILE}" > /dev/null \
                                                || fail "sibling repository state is invalid"
}

select_frozen_source() {
    local version="$1"
    local branch_ref="$2"
    local planned_commit object_type

    if [[ -n "${branch_ref}" ]]; then
        [[ -z "${PRODUCT_COMMIT}" && -z "${EXISTING_PLAN}" ]] ||
            fail "frozen main source options are only valid for a first RC"
        return
    fi
    if [[ -n "${EXISTING_PLAN}" ]]; then
        [[ -f "${EXISTING_PLAN}" ]] || fail "existing plan file not found"
        VERSION="${version}" CHANNEL="${CHANNEL}" yq -e '
            .schemaVersion == 2 and .version == strenv(VERSION) and
            .channel == strenv(CHANNEL) and .releaseType == "rc" and
            ((.source.productRef == "refs/heads/main" and
                .changelogPolicy == "stable-only" and
                .source.releaseCommitResolution ==
                    "frozen product commit plus approved release metadata") or
             (.source.productRef == "HEAD" and
                (.changelogPolicy == "stable-only" or
                    (has("changelogPolicy") | not)) and
                .source.releaseCommitResolution ==
                    "release PR squash commit on main")) and
            .source.releaseCommit == null
        ' "${EXISTING_PLAN}" >/dev/null ||
            fail "existing plan is not an unresolved first RC for ${version}"
        planned_commit="$(yq -r '.source.productCommit' "${EXISTING_PLAN}")"
        [[ -z "${PRODUCT_COMMIT}" || "${PRODUCT_COMMIT}" == "${planned_commit}" ]] ||
            fail "cannot change an existing release cutoff; start a newly reviewed preparation"
        PRODUCT_COMMIT="${planned_commit}"
        RELEASE_DATE="$(yq -r '.releaseDate' "${EXISTING_PLAN}")"
        [[ "${RELEASE_DATE}" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]] ||
            fail "existing release date must use YYYY-MM-DD format"
    fi
    PRODUCT_COMMIT="${PRODUCT_COMMIT:-$(git rev-parse HEAD)}"
    [[ "${PRODUCT_COMMIT}" =~ ^[0-9a-f]{40}$ ]] ||
        fail "product commit must be a full commit SHA"
    object_type="$(git cat-file -t "${PRODUCT_COMMIT}")" ||
        fail "product commit is not available"
    [[ "${object_type}" == commit ]] ||
        fail "product SHA must identify a commit, not ${object_type}"
    git merge-base --is-ancestor "${PRODUCT_COMMIT}" HEAD ||
        fail "product commit is not reachable from the trusted main checkout"
    git diff --quiet "${PRODUCT_COMMIT}" HEAD -- \
        "${VERSIONS_FILE}" "${CHANGELOG_FILE}" ||
        fail "release metadata on main changed since the frozen product commit"
}

freeze_generation_inputs() {
    local variable path

    TEMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/prepare-release-XXXXXX")"
    for variable in RELEASE_NOTES_TEMPLATE PATCH_NOTES_TEMPLATE \
        TARGETS_FILE CLIFF_CONFIG; do
        path="${!variable}"
        git show "${PRODUCT_COMMIT}:${path}" \
            >"${TEMP_DIR}/${variable}-${path##*/}" ||
            fail "frozen product commit has no generation input ${path}"
        printf -v "${variable}" '%s' "${TEMP_DIR}/${variable}-${path##*/}"
    done
    if [[ -n "${EXISTING_PLAN}" ]]; then
        yq -o=json '.siblingRepositories' "${EXISTING_PLAN}" \
            >"${TEMP_DIR}/siblings.json"
        SIBLING_REPOSITORIES_FILE="${TEMP_DIR}/siblings.json"
    fi
}

replace_marker() {
    local document="$1"
    local marker="$2"
    local replacement="$3"
    local output="${document}.tmp"

    awk -v marker="${marker}" -v replacement="${replacement}" '
        $0 == marker {
            while ((getline line < replacement) > 0) {
                print line
            }
            close(replacement)
            next
        }
        { print }
    ' "${document}" > "${output}"
    mv "${output}" "${document}"
}

extract_section() {
    local document="$1"
    local heading="$2"
    local output="$3"

    awk -v heading="${heading}" '
        $0 == heading { active = 1; next }
        active && /^### / { exit }
        active { print }
    ' "${document}" > "${output}"

    if [[ ! -s "${output}" ]]; then
        printf 'None.\n' > "${output}"
    fi
}

render_changelog() {
    local version="$1"
    local ref="$2"
    local body_file="$3"
    local previous_version="$4"
    local range
    local -a remote_options=()

    if [[ "${RELEASE_TYPE}" == patch ||
        ("${RELEASE_TYPE}" == rc && "${previous_version}" == *-rc*) ]]; then
        range="$(git rev-parse "${previous_version}^{commit}")..${ref}"
    else
    range="$(bash "${CHANGELOG_RANGE_SCRIPT}" --ref "${ref}")"
    fi
    if [[ -z "${GITHUB_TOKEN:-}" ]]; then
        remote_options+=(--offline)
    fi

    "${GIT_CLIFF}" --config "${CLIFF_CONFIG}" --tag "${version}" \
        --ignore-tags '^v[0-9]+\.[0-9]+\.[0-9]+-rc' \
        --strip all --output "${body_file}" "${remote_options[@]}" \
        "${range}"
    [[ -s "${body_file}" ]] || fail "git-cliff rendered an empty changelog"

    awk -v heading="## [${version#v}] - ${RELEASE_DATE}" '
        NR == 1 && /^## \[/ { print heading; next }
        { print }
    ' "${body_file}" > "${body_file}.tmp"
    mv "${body_file}.tmp" "${body_file}"
}

# versions.yaml follows the recorded release history: a first RC joins the top
# of the supported list while the previous stable release stays supported, a
# final release supersedes every other supported entry, which moves to the
# top of the deprecated list, and later RCs and patches replace the channel's
# version in place. yq reads the values through strenv().
update_versions() {
    local version="$1"
    local current="$2"

    if [[ -z "${current}" ]]; then
        CHANNEL="${CHANNEL}" VERSION="${version}" yq -i '
            .supported = (
                [{"channel": strenv(CHANNEL), "version": strenv(VERSION)}] +
                .supported
            )
        ' "${VERSIONS_FILE}"
        return
    fi

    CHANNEL="${CHANNEL}" VERSION="${version}" yq -i '
        (.supported[] | select(.channel == strenv(CHANNEL)) | .version) =
            strenv(VERSION)
    ' "${VERSIONS_FILE}"
    if [[ "${RELEASE_TYPE}" == "final" ]]; then
        CHANNEL="${CHANNEL}" yq -i '
            .deprecated = (
                [.supported[] | select(.channel != strenv(CHANNEL))] +
                (.deprecated // [])
            ) |
            .supported = [.supported[] | select(.channel == strenv(CHANNEL))]
        ' "${VERSIONS_FILE}"
    fi
}

update_changelog() {
    local version="$1"
    local previous_version="$2"
    local body_file="$3"
    local display_version="${version#v}"
    local output="${CHANGELOG_FILE}.tmp"

    if ! grep -Fqx '## [Unreleased]' "${CHANGELOG_FILE}"; then
        fail "CHANGELOG.md has no Unreleased section"
    fi
    if grep -Fq "## [${display_version}] -" "${CHANGELOG_FILE}"; then
        fail "CHANGELOG.md already contains ${version}"
    fi

    awk -v body="${body_file}" '
        { print }
        $0 == "## [Unreleased]" {
            print ""
            while ((getline line < body) > 0) {
                print line
            }
            close(body)
        }
    ' "${CHANGELOG_FILE}" > "${output}"
    mv "${output}" "${CHANGELOG_FILE}"

    awk -v current="${display_version}" -v version="${version}" \
        -v previous="${previous_version}" \
        -v base="https://github.com/radius-project/radius/compare/" '
        /^\[Unreleased\]:/ {
            print "[Unreleased]: " base version "...HEAD"
            print "[" current "]: " base previous "..." version
            next
        }
        { print }
    ' "${CHANGELOG_FILE}" > "${output}"
    mv "${output}" "${CHANGELOG_FILE}"
}

generate_release_notes() {
    local version="$1"
    local previous_version="$2"
    local body_file="$3"
    local notes_file="$4"
    local template="${RELEASE_NOTES_TEMPLATE}"
    local generated="${OUTPUT_DIR}/notes-changelog.md"
    local breaking="${OUTPUT_DIR}/breaking-changes.md"
    local contributors="${OUTPUT_DIR}/new-contributors.md"
    local comparison="https://github.com/radius-project/radius/compare"
    comparison+="/${previous_version}...${version}"

    if [[ "${RELEASE_TYPE}" == "patch" ]]; then
        template="${PATCH_NOTES_TEMPLATE}"
    fi
    cp "${template}" "${notes_file}"
    sed -i "s/vX\.Y\.Z/${version}/g" "${notes_file}"
    sed -i '/REMINDER TO UPDATE THE VERSION ABOVE AND DELETE THIS COMMENT/d' \
        "${notes_file}"

    awk -v version="${version#v}" -v comparison="${comparison}" \
        -v previous="${previous_version}" \
        -v date="${RELEASE_DATE}" -v release_type="${RELEASE_TYPE}" '
        NR == 1 {
            print "[" version "](" comparison ") - " date
            print ""
            if (release_type == "rc" && previous ~ /-rc/) {
                print "Changes since [" previous "](https://github.com/radius-project/radius/releases/tag/" previous "). See that release for earlier changes."
                print ""
            }
            next
        }
        /^### / {
            skip = release_type != "patch" && $0 == "### New contributors"
        }
        skip { next }
        { lines[++count] = $0 }
        END {
            start = 1
            while (start <= count && lines[start] == "") { start++ }
            for (cursor = start; cursor <= count; cursor++) {
                print lines[cursor]
            }
        }
    ' "${body_file}" > "${generated}"
    replace_marker "${notes_file}" \
        '<!-- PASTE THE OUTPUT OF THE GENERATED CHANGELOG HERE -->' \
        "${generated}"

    if [[ "${RELEASE_TYPE}" != "patch" ]]; then
        extract_section "${body_file}" '### Breaking changes' "${breaking}"
        extract_section "${body_file}" '### New contributors' \
            "${contributors}"
        replace_marker "${notes_file}" \
            '<!-- ADD ANY BREAKING CHANGES HERE, IF ANY -->' "${breaking}"
        replace_marker "${notes_file}" \
            '<!-- PASTE THE OUTPUT OF THE GENERATED CONTRIBUTOR LIST HERE -->' \
            "${contributors}"
    fi
}

write_release_plan() {
    local siblings_file="${SIBLING_REPOSITORIES_FILE}"
    local version="$1"
    local previous_version="$2"
    local source_ref="$3"
    local source_commit="$4"
    local plan_file="${OUTPUT_DIR}/release-plan.yaml"
    local candidate_plan="${plan_file}.tmp"
    local tracked_plan_file=".github/release-plans/${version}.yaml"
    local body_file="${OUTPUT_DIR}/release-pr-body.md"
    local requires_backport="$5"
    local release_commit_resolution="frozen product commit plus approved release metadata"

    if [[ "${source_ref}" != "refs/heads/main" ]]; then
        release_commit_resolution="generated release backport commit"
        release_commit_resolution+=" on release/${CHANNEL}"
    fi

    # A frozen legacy plan keeps its already-reviewed AWS pin contract.
    if [[ "${PLAN_AWS_PIN:-false}" == true ]] && {
        [[ -z "${EXISTING_PLAN}" ]] ||
            jq -e 'any(.[]; has("radiusPin"))' "${siblings_file}" >/dev/null
    }; then
        siblings_file="${OUTPUT_DIR}/planned-siblings.json"
        cp "${SIBLING_REPOSITORIES_FILE}" "${siblings_file}"
        node "${SCRIPT_DIR}/aws-pin-plan.mjs" capture "${siblings_file}" \
            "${source_commit}" "${CHANNEL}"
        if jq -e 'any(.[]; has("radiusPin"))' "${siblings_file}" >/dev/null; then
            bash "${SCRIPT_DIR}/verify-aws-pin-readers.sh" "${source_commit}"
        fi
    fi

    VERSION="${version}" RELEASE_TYPE="${RELEASE_TYPE}" \
        CHANNEL="${CHANNEL}" RELEASE_DATE="${RELEASE_DATE}" \
        PREVIOUS_VERSION="${previous_version}" \
        SOURCE_REF="${source_ref}" SOURCE_COMMIT="${source_commit}" \
        RELEASE_COMMIT_RESOLUTION="${release_commit_resolution}" \
        TARGETS_FILE="${TARGETS_FILE}" BACKPORTS_FILE="${BACKPORTS_FILE}" \
        SIBLINGS_FILE="${siblings_file}" \
        TRACKED_PLAN_FILE="${tracked_plan_file}" \
        yq -n '
            {
            "schemaVersion": 2,
                "changelogPolicy": "stable-only",
                "version": strenv(VERSION),
                "releaseType": strenv(RELEASE_TYPE),
                "channel": strenv(CHANNEL),
                "releaseDate": strenv(RELEASE_DATE),
                "chartVersion": (strenv(VERSION) | sub("^v"; "")),
                "source": {
                    "productRef": strenv(SOURCE_REF),
                    "productCommit": strenv(SOURCE_COMMIT),
                    "releaseCommit": null,
                    "releaseCommitResolution":
                        strenv(RELEASE_COMMIT_RESOLUTION)
                },
                "releaseBranch": "release/" + strenv(CHANNEL),
                "releasePlanPath": strenv(TRACKED_PLAN_FILE),
                "previousVersion": strenv(PREVIOUS_VERSION),
                "siblingRepositories": load(strenv(SIBLINGS_FILE)),
                "expectedOutputs": load(strenv(TARGETS_FILE)),
                "includedBackports": load(strenv(BACKPORTS_FILE))
            } | ... style = ""
        ' > "${candidate_plan}"
    if [[ "$(radius_release_plan_contract "${CHANNEL}")" == 2 ]]; then
        yq -i '{"schemaVersion": .schemaVersion,
            "releaseContractVersion": 2} + . | ... style = ""' \
            "${candidate_plan}"
    fi

    if [[ -n "${EXISTING_PLAN}" ]]; then
        if ! diff -u \
            <(yq -o=json '.changelogPolicy = "stable-only" |
                .source.productRef = "refs/heads/main" |
                .source.releaseCommitResolution =
                    "frozen product commit plus approved release metadata"' \
                "${EXISTING_PLAN}" | jq -S .) \
            <(yq -o=json '.' "${candidate_plan}" | jq -S .); then
            fail "existing frozen plan differs from trusted preparation"
        fi
    fi
    mv "${candidate_plan}" "${plan_file}"

    if [[ "${RELEASE_TYPE}" == final ]]; then
        yq -i '.recipeSourceCommit = strenv(RECIPE_SOURCE_COMMIT) |
            .docsSourceCommit = strenv(DOCS_SOURCE_COMMIT) |
            .samplesSourceCommit = strenv(SAMPLES_SOURCE_COMMIT)' \
            "${plan_file}"
    fi
    mkdir -p "$(dirname "${tracked_plan_file}")"
    cp "${plan_file}" "${tracked_plan_file}"

    {
        echo "## Release plan"
        echo
        echo "This pull request was generated by the Prepare Release workflow."
        echo "The plan below is the reviewable release-controller input."
        if [[ "${source_ref}" == "refs/heads/main" ]]; then
            echo "Product cutoff: \`${source_commit}\` (retained on reruns)."
            echo "Only the three reviewed release metadata files are added"
            echo "to that cutoff after release-environment approval."
        fi
        echo
        echo '<!-- radius-release-plan:start -->'
        echo '```yaml'
        cat "${plan_file}"
        echo '```'
        echo '<!-- radius-release-plan:end -->'
        echo
        echo "## Maintainer review"
        echo
        echo "- [ ] Curate Highlights in the generated release notes."
        echo "- [ ] Review and update the Upgrading guidance."
        echo "- [ ] Verify the source commit and included backports."
        if [[ "${RELEASE_TYPE}" == final ]]; then
            echo "- [ ] Review the [Bicep recipe source](https://github.com/radius-project/resource-types-contrib/commit/${RECIPE_SOURCE_COMMIT}) and its signed recipe inventory."
            echo "- [ ] Review the [docs](https://github.com/radius-project/docs/commit/${DOCS_SOURCE_COMMIT}) and [samples](https://github.com/radius-project/samples/commit/${SAMPLES_SOURCE_COMMIT}) commits validated by the last RC; this final publishes exactly those."
        fi
        if [[ "${requires_backport}" == "true" ]]; then
            echo "- [ ] Rebase-merge this PR's generated backport after merge."
        fi
    } > "${body_file}"

    printf 'chore(release): prepare %s\n' "${version}" \
        > "${OUTPUT_DIR}/pr-title.txt"
    printf 'automation/prepare-release-%s\n' "${version#v}" \
        > "${OUTPUT_DIR}/pr-branch.txt"
    printf '%s\n' "${requires_backport}" \
        > "${OUTPUT_DIR}/requires-backport.txt"
}

main() {
    local version branch_ref source_commit

    while [[ $# -gt 0 ]]; do
        case "$1" in
            --release-type)
                RELEASE_TYPE="${2:-}"
                shift 2
                ;;
            --channel)
                CHANNEL="${2:-}"
                shift 2
                ;;
            --backports-file)
                BACKPORTS_FILE="${2:-}"
                shift 2
                ;;
            --sibling-repositories-file)
                SIBLING_REPOSITORIES_FILE="${2:-}"
                shift 2
                ;;
            --output-dir)
                OUTPUT_DIR="${2:-}"
                shift 2
                ;;
            --versions-file)
                VERSIONS_FILE="${2:-}"
                shift 2
                ;;
            --changelog-file)
                CHANGELOG_FILE="${2:-}"
                shift 2
                ;;
            --release-notes-template)
                RELEASE_NOTES_TEMPLATE="${2:-}"
                shift 2
                ;;
            --patch-notes-template)
                PATCH_NOTES_TEMPLATE="${2:-}"
                shift 2
                ;;
            --targets-file)
                TARGETS_FILE="${2:-}"
                shift 2
                ;;
            --cliff-config)
                CLIFF_CONFIG="${2:-}"
                shift 2
                ;;
            --release-date)
                RELEASE_DATE="${2:-}"
                shift 2
                ;;
            --product-commit)
                PRODUCT_COMMIT="${2:-}"
                [[ -n "${PRODUCT_COMMIT}" ]] ||
                    fail "--product-commit requires a full commit SHA"
                shift 2
                ;;
            --existing-plan)
                EXISTING_PLAN="${2:-}"
                [[ -n "${EXISTING_PLAN}" ]] ||
                    fail "--existing-plan requires a path"
                shift 2
                ;;
            --version-only)
                VERSION_ONLY=true
                shift
                ;;
            -h | --help)
                usage
                exit 0
                ;;
            *) fail "unknown option: $1" ;;
        esac
    done

    if [[ ! "${RELEASE_TYPE}" =~ ^(rc|final|patch)$ ]]; then
        fail "release type must be rc, final, or patch"
    fi
    if [[ ! "${CHANNEL}" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
        fail "channel must use X.Y format"
    fi
    if [[ ! "${RELEASE_DATE}" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]]; then
        fail "release date must use YYYY-MM-DD format"
    fi
    [[ -n "${OUTPUT_DIR}" ]] || fail "output directory is required"
    [[ -f "${VERSIONS_FILE}" ]] || fail "versions file not found"
    require_command git
    require_command yq

    branch_ref="$(release_branch_ref || true)"
    version="$(calculate_version)"
    validate_completed_releases
    select_frozen_source "${version}" "${branch_ref}"
    source_commit="${PRODUCT_COMMIT:-$(git rev-parse "${branch_ref}^{commit}")}"
    mkdir -p "${OUTPUT_DIR}"
    printf '%s\n' "${version}" > "${OUTPUT_DIR}/version.txt"
    printf '%s\n' "${source_commit}" > "${OUTPUT_DIR}/product-commit.txt"
    printf 'automation/prepare-release-%s\n' "${version#v}" \
        > "${OUTPUT_DIR}/pr-branch.txt"
    if [[ "${VERSION_ONLY}" == "true" ]]; then
        printf 'Selected %s (%s) for release/%s.\n' \
            "${version}" "${RELEASE_TYPE}" "${CHANNEL}"
        return
    fi

    if [[ -z "${branch_ref}" ]]; then
        freeze_generation_inputs
    fi
    [[ -f "${BACKPORTS_FILE}" ]] || fail "backports file not found"
    [[ -f "${SIBLING_REPOSITORIES_FILE}" ]] \
                                            || fail "sibling repositories file not found"
    [[ -f "${CHANGELOG_FILE}" ]] || fail "changelog file not found"
    if [[ ! -f "${RELEASE_NOTES_TEMPLATE}" ]]; then
        fail "release notes template not found"
    fi
    [[ -f "${PATCH_NOTES_TEMPLATE}" ]] \
                                       || fail "patch notes template not found"
    if [[ "${RELEASE_TYPE}" == final && ! "${RECIPE_SOURCE_COMMIT:-}" =~ ^[0-9a-f]{40}$ ]]; then
        fail "final preparation requires a full RECIPE_SOURCE_COMMIT"
    fi
    if [[ "${RELEASE_TYPE}" == final ]] &&
        [[ ! "${DOCS_SOURCE_COMMIT:-}" =~ ^[0-9a-f]{40}$ || ! "${SAMPLES_SOURCE_COMMIT:-}" =~ ^[0-9a-f]{40}$ ]]; then
        fail "final preparation requires full DOCS_SOURCE_COMMIT and SAMPLES_SOURCE_COMMIT values from the last RC"
    fi
    [[ -f "${TARGETS_FILE}" ]] || fail "release targets file not found"
    [[ -f "${CLIFF_CONFIG}" ]] || fail "git-cliff config not found"
    require_command jq
    require_command "${GIT_CLIFF}"
    validate_backports "${branch_ref}"
    validate_sibling_repositories

    local current previous_version source_ref requires_backport
    local changelog_base_version changelog_body notes_file
    current="$(channel_version)"
    previous_version="${current:-$(latest_supported_version)}"
    if [[ "${RELEASE_TYPE}" == patch ||
        ("${RELEASE_TYPE}" == rc && -n "${branch_ref}") ]]; then
        changelog_base_version="${current}"
    else
        if ! changelog_base_version="$(newest_stable_tag)"; then
            fail "no stable Radius release tag was found"
        fi
    fi
    source_ref="${branch_ref:-refs/heads/main}"
    requires_backport="false"
    [[ -z "${branch_ref}" ]] || requires_backport="true"
    changelog_body="${OUTPUT_DIR}/changelog-section.md"
    notes_file="docs/release-notes/${version}.md"

    render_changelog "${version}" "${source_commit}" "${changelog_body}" \
        "${changelog_base_version}"
    update_versions "${version}" "${current}"
    if [[ "${RELEASE_TYPE}" != rc ]]; then
        update_changelog "${version}" "${changelog_base_version}" \
            "${changelog_body}"
    fi
    generate_release_notes "${version}" "${changelog_base_version}" \
        "${changelog_body}" "${notes_file}"
    write_release_plan "${version}" "${previous_version}" "${source_ref}" \
        "${source_commit}" "${requires_backport}"
    printf 'Prepared %s (%s) for release/%s.\n' \
        "${version}" "${RELEASE_TYPE}" "${CHANNEL}"
}

main "$@"
