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
readonly SCRIPT="${SCRIPT_DIR}/verify-deployment-engine-tag.sh"
readonly COMMIT_A="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
readonly COMMIT_B="bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
readonly ANNOTATED_REF='{"object":{"type":"tag","sha":"tag-object"}}'
readonly LIGHTWEIGHT_REF="{\"object\":{\"type\":\"commit\",\"sha\":\"${COMMIT_A}\"}}"

TEST_ROOT=""
PASS=0
FAIL=0
OUTPUT=""
STATUS=0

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

# Each test describes the repository through FAKE_* variables: the tag ref
# (empty when absent), the error GitHub returns for a tag it cannot read, the
# tag object, how a commit compares with main and whether GitHub verified it,
# and the commit an absent tag's base ref resolves to.
write_fake_gh() {
    cat >"${TEST_ROOT}/gh" <<'EOF'
#!/bin/bash
set -euo pipefail
case "$*" in
    *"/git/trees/"*)
        github_tree="cccccccccccccccccccccccccccccccccccccccc"
        scripts_tree="dddddddddddddddddddddddddddddddddddddddd"
        truncated=false
        path=".github/scripts/parse-version.sh"
        case "${2##*/}" in
            "${FAKE_BASE_COMMIT:?}?recursive=1")
                [[ "${FAKE_TREE:-}" != omitted ]] || { echo '{"truncated":true,"tree":[]}'; exit; }
                [[ "${FAKE_TREE:-}" != listed ]] || truncated=true
                ;;
            "${FAKE_BASE_COMMIT}")
                [[ "${FAKE_TREE:-}" == omitted ]] || exit 1
                printf '{"tree":[{"path":".github","type":"tree","sha":"%s"}]}\n' "${github_tree}"
                exit ;;
            "${github_tree}")
                printf '{"tree":[{"path":"scripts","type":"tree","sha":"%s"}]}\n' "${scripts_tree}"
                exit ;;
            "${scripts_tree}") path="parse-version.sh" ;;
            *) exit 1 ;;
        esac
        if [[ "${FAKE_PARSER_MODE:-}" == missing ]]; then
            echo '{"truncated":false,"tree":[]}'
        else
            printf '{"truncated":%s,"tree":[{"path":"%s","mode":"%s","type":"blob"}]}\n' \
                "${truncated}" "${path}" "${FAKE_PARSER_MODE:-100755}"
        fi
        ;;
    *"/contents/.github/scripts/require-unused-tag.sh?ref="*)
        [[ "$2" == *"ref=${FAKE_BASE_COMMIT:?}" ]] || exit 1
        if [[ -n "${FAKE_HELPER_ERROR:-}" ]]; then
            echo "gh: ${FAKE_HELPER_ERROR}" >&2
            exit 1
        fi
        printf '%s\n' '{"type":"file","size":1165}'
        ;;
    *"/contents/.github/workflows/build-and-push.yaml?ref="*)
        [[ "$2" == *"ref=${FAKE_BASE_COMMIT:?}" ]] || exit 1
        if [[ -n "${FAKE_WORKFLOW_ERROR:-}" ]]; then
            echo "gh: ${FAKE_WORKFLOW_ERROR}" >&2
            exit 1
        fi
        printf '%s\n' "${FAKE_PUBLISHER:-null}"
        ;;
    *"/git/ref/tags/"*)
        if [[ -z "${FAKE_REF:-}" ]]; then
            printf 'gh: %s\n' "${FAKE_REF_ERROR:-Not Found (HTTP 404)}" >&2
            exit 1
        fi
        printf '%s\n' "${FAKE_REF}"
        ;;
    *"/git/tags/"*) printf '%s\n' "${FAKE_TAG_OBJECT}" ;;
    *"/compare/"*)
        printf '%s\n' "$2" >>"${FAKE_COMPARISONS}"
        status="${FAKE_COMPARE:-ahead}"
        verified="${FAKE_VERIFIED:-true}"
        if [[ "$2" == *"...release/"* ]]; then
            # Rebase-merged backports carry no GitHub-verified signature.
            verified="${FAKE_RELEASE_VERIFIED:-false}"
            status="${FAKE_RELEASE_COMPARE:-missing}"
            if [[ "${status}" == missing ]]; then
                echo "gh: Not Found (HTTP 404)" >&2
                exit 1
            fi
        fi
        printf '{"status":"%s","base_commit":{"commit":{"verification":{"verified":%s}}}}\n' \
            "${status}" "${verified}"
        ;;
    *"/commits/"*)
        if [[ -z "${FAKE_BASE_COMMIT:-}" ]]; then
            echo "gh: Not Found (HTTP 404)" >&2
            exit 1
        fi
        printf '{"sha":"%s"}\n' "${FAKE_BASE_COMMIT}"
        ;;
    *) printf '%s\n' 'radius-project/deployment-engine' ;;
esac
EOF
    chmod +x "${TEST_ROOT}/gh"
}

write_unreadable_fake_gh() {
    cat > "${TEST_ROOT}/gh" << 'EOF'
#!/bin/bash
echo "gh: Not Found (HTTP 404)" >&2
exit 1
EOF
    chmod +x "${TEST_ROOT}/gh"
}

tag_object() {
    local verified="$1"
    local reason="$2"
    local name="${3:-v0.61.0-rc.1}"
    local target_type="${4:-commit}"

    printf '{"tag":"%s","verification":{"verified":%s,"reason":"%s"},"object":{"type":"%s","sha":"%s"}}' \
        "${name}" "${verified}" "${reason}" "${target_type}" "${COMMIT_A}"
}

repository() {
    write_fake_gh
    export FAKE_REF="$1"
    export FAKE_TAG_OBJECT="${2:-}"
    export FAKE_COMPARE="${3:-ahead}"
    export FAKE_BASE_COMMIT="${4:-}"
    export FAKE_COMPARISONS="${TEST_ROOT}/comparisons"
    unset FAKE_REF_ERROR FAKE_VERIFIED FAKE_RELEASE_COMPARE FAKE_RELEASE_VERIFIED
    : >"${FAKE_COMPARISONS}"
    : >"${TEST_ROOT}/outputs"
}

run_script() {
    : >"${TEST_ROOT}/outputs"
    set +e
    OUTPUT="$(GITHUB_OUTPUT="${TEST_ROOT}/outputs" GH="${TEST_ROOT}/gh" \
        bash "${SCRIPT}" "$@" 2>&1)"
    STATUS=$?
    set -e
}

expect_outputs() {
    local commit="$1"
    local state="$2"
    local message="$3"

    if ((STATUS != 0)); then
        fail_test "${message}: ${OUTPUT}"
        return 1
    fi
    if [[ "$(<"${TEST_ROOT}/outputs")" != "commit=${commit}"$'\n'"state=${state}" ]]; then
        fail_test "${message}: unexpected outputs $(<"${TEST_ROOT}/outputs")"
        return 1
    fi
}

expect_failure() {
    local expected="$1"
    local message="$2"

    if ((STATUS == 0)); then
        fail_test "${message}"
        return 1
    fi
    if [[ "${OUTPUT}" != *"${expected}"* ]]; then
        fail_test "${message}: ${OUTPUT}"
        return 1
    fi
}

test_accepts_verified_annotated_tag() {
    repository "${ANNOTATED_REF}" "$(tag_object true valid)"
    run_script v0.61.0-rc.1
    expect_outputs "${COMMIT_A}" signed "verified annotated tag" || return
    ((++PASS))
}

test_signed_tag_may_name_a_commit_off_main() {
    repository "${ANNOTATED_REF}" "$(tag_object true valid)" diverged
    run_script v0.61.0-rc.1
    expect_outputs "${COMMIT_A}" signed \
        "a maintainer-signed hotfix tag must not require main" || return
    if [[ -s "${TEST_ROOT}/comparisons" ]]; then
        fail_test "a signed tag must not be compared with main"
        return
    fi
    ((++PASS))
}

test_accepts_unsigned_annotated_tag_on_main() {
    local status

    for status in ahead identical; do
        repository "${ANNOTATED_REF}" "$(tag_object false unsigned)" "${status}"
        run_script v0.61.0-rc.1
        expect_outputs "${COMMIT_A}" unsigned \
            "unsigned annotated tag on main (${status})" || return
    done
    ((++PASS))
}

test_accepts_lightweight_tag_on_main() {
    repository "${LIGHTWEIGHT_REF}"
    run_script v0.61.0-rc.1
    expect_outputs "${COMMIT_A}" unsigned \
        "controller-created lightweight tag on main" || return
    if [[ "$(<"${TEST_ROOT}/comparisons")" != *"/compare/${COMMIT_A}...main"* ]]; then
        fail_test "unsigned tag commit was not compared with main"
        return
    fi
    ((++PASS))
}

test_rejects_unsigned_tag_off_main() {
    local ref status

    for ref in "${ANNOTATED_REF}" "${LIGHTWEIGHT_REF}"; do
        for status in behind diverged; do
            repository "${ref}" "$(tag_object false unsigned)" "${status}"
            run_script v0.61.0-rc.1
            expect_failure "is not on main" \
                "unsigned tag off main (${status}) must fail" || return
        done
    done
    ((++PASS))
}

test_rejects_unverified_signature() {
    repository "${ANNOTATED_REF}" "$(tag_object false unknown_key)"
    run_script v0.61.0-rc.1
    expect_failure "unverified signature (unknown_key)" \
        "a signature GitHub cannot verify must fail" || return
    ((++PASS))
}

test_rejects_non_commit_tag_target() {
    repository "${ANNOTATED_REF}" "$(tag_object true valid v0.61.0 tree)"
    run_script v0.61.0
    expect_failure "does not target a commit" \
        "a non-commit tag target must fail" || return
    ((++PASS))
}

test_rejects_mismatched_signed_tag_name() {
    repository "${ANNOTATED_REF}" "$(tag_object true valid v0.60.0)"
    run_script v0.61.0-rc.1
    expect_failure "names v0.60.0" \
        "a mismatched tag object name must fail" || return
    ((++PASS))
}

test_accepts_tag_at_approved_commit() {
    repository "${LIGHTWEIGHT_REF}"
    run_script v0.61.0-rc.1 "${COMMIT_A}"
    expect_outputs "${COMMIT_A}" unsigned \
        "a tag at the approved commit" || return
    ((++PASS))
}

test_new_tag_requires_active_tag_publisher() {
    repository "" "" ahead "${COMMIT_B}"
    run_script --require-publisher --allow-absent main v0.61.0
    expect_failure "lacks the active direct GHCR tag publisher" \
        "an unmigrated Deployment Engine commit must not be tagged" || return
    local workflow mutation
    workflow="$(cat <<'YAML'
on: {push: {tags: ['v*']}}
env: {REGISTRY: ghcr.io/radius-project}
jobs:
  build:
    runs-on: ubuntu-24.04
    permissions: {contents: read}
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1
      - run: make test
    if: github.repository == 'radius-project/deployment-engine' && !github.event.deleted
  container:
    runs-on: ubuntu-24.04
    needs: build
    if: github.repository == 'radius-project/deployment-engine' && (github.ref == 'refs/heads/main' || startsWith(github.ref, 'refs/tags/v'))
    permissions: {packages: write, contents: read}
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1
      - id: version
        run: .github/scripts/parse-version.sh --ref "$GITHUB_REF" --sha "$GITHUB_SHA" --out "$GITHUB_OUTPUT"
      - uses: docker/login-action@8aa5831fb8d48d8f76594c7ddde61ae58019f550
        with:
          registry: ghcr.io
          username: ${{ github.actor }}
          password: ${{ github.token }}
      - name: Publish image
        env:
          TAG: ${{ steps.version.outputs.ghcr-tag }}
        run: |
          if [[ "$GITHUB_REF" == refs/tags/* ]]; then
            bash .github/scripts/require-unused-tag.sh "$TAG"
          fi
          export BUILDX_METADATA_FILE="$RUNNER_TEMP/build-metadata.json"
          make docker-push REPO="$GITHUB_SERVER_URL/$GITHUB_REPOSITORY" COMMIT_SHA="$GITHUB_SHA" COMMIT_REF="$GITHUB_REF"
YAML
)"
    if [[ -n "${DE_PUBLISHER_FIXTURE:-}" ]]; then
        workflow="$(<"${DE_PUBLISHER_FIXTURE}")"
    fi
    export FAKE_PUBLISHER
    FAKE_PUBLISHER="${workflow}"
    local listing mode
    for listing in complete listed omitted; do
        FAKE_TREE="${listing}" \
            run_script --require-publisher --allow-absent main v0.61.0
        expect_outputs "${COMMIT_B}" absent "executable parser: ${listing}" || return
        for mode in missing 100644; do
            [[ "${listing}:${mode}" != listed:missing ]] || continue
            FAKE_TREE="${listing}" FAKE_PARSER_MODE="${mode}" \
                run_script --require-publisher --allow-absent main v0.61.0
            expect_failure "parse-version.sh is missing or not executable at ${COMMIT_B}" "parser: ${listing}/${mode}" || return
            [[ ! -s "${TEST_ROOT}/outputs" ]] || { fail_test "invalid parser emitted tag state"; return; }
        done
    done
    local error expected
    for error in 'Not Found (HTTP 404)' 'Service Unavailable (HTTP 503)'; do
        export FAKE_HELPER_ERROR="${error}"
        run_script --require-publisher --allow-absent main v0.61.0
        unset FAKE_HELPER_ERROR
        expected="require-unused-tag.sh is missing at ${COMMIT_B}"
        if [[ "${error}" == *503* ]]; then
            expected="retry the same commit"
        fi
        expect_failure "${expected}" "helper lookup: ${error}" || return
        if [[ "${OUTPUT}" != *"${error}"* || -s "${TEST_ROOT}/outputs" ]]; then
            fail_test "helper lookup lost its error or emitted tag outputs"
            return
        fi
    done
    local build_checkout container_checkout login
    build_checkout='(.jobs.build.steps[] | select(.uses // "" | test("^actions/checkout@")))'
    container_checkout='(.jobs.container.steps[] | select(.uses // "" | test("^actions/checkout@")))'
    login='(.jobs.container.steps[] | select(.uses // "" | test("^docker/login-action@")))'
    local token
    for token in github.token secrets.GITHUB_TOKEN; do
        FAKE_PUBLISHER="$(yq "${login}.with.password = \"\${{ ${token} }}\"" <<< "${workflow}")"
        run_script --require-publisher --allow-absent main v0.61.0
        expect_outputs "${COMMIT_B}" absent "GHCR login with ${token}" || return
    done
    FAKE_PUBLISHER="$(yq "${build_checkout}.with.ref = \"\${{ github.sha }}\" | ${container_checkout}.with.ref = \"\${{ github.sha }}\"" <<< "${workflow}")"
    run_script --require-publisher --allow-absent main v0.61.0
    expect_outputs "${COMMIT_B}" absent "both jobs check out the push SHA" || return
    FAKE_PUBLISHER="$(yq '.permissions = {"contents":"read","packages":"write"} | del(.jobs.container.permissions)' <<< "${workflow}")"
    run_script --require-publisher --allow-absent main v0.61.0
    expect_outputs "${COMMIT_B}" absent "container inherits workflow Packages write" || return
    FAKE_PUBLISHER="$(yq '(.jobs.container.steps[] | select(.id == "version")).run |= (. + "\n" | ... style="literal")' <<< "${workflow}")"
    run_script --require-publisher --allow-absent main v0.61.0
    expect_outputs "${COMMIT_B}" absent "literal-block version command" || return
    FAKE_PUBLISHER="$(yq '.permissions.contents = "read" | del(.jobs.build.permissions)' <<< "${workflow}")"
    run_script --require-publisher --allow-absent main v0.61.0
    expect_outputs "${COMMIT_B}" absent "build inherits workflow Contents read" || return
    # Shell variables in the mutated publish command belong to the producer.
    # shellcheck disable=SC2016
    for mutation in \
        "del(${build_checkout})" \
        "del(${container_checkout})" \
        "del(${login})" \
        "${login}.with.password = \"\${{ secrets.OTHER_TOKEN }}\"" \
        "${login}.with.registry = \"example.com\"" \
        '.jobs.build.permissions = {} | .permissions.contents = "read"' \
        'del(.jobs.container.permissions.contents) | .permissions.contents = "read"' \
        'del(.jobs.container.permissions.packages) | .permissions.packages = "write"' \
        "${build_checkout}.with.ref = \"\${{ github.ref }}\"" \
        "${container_checkout}.with.ref = \"\${{ github.ref }}\"" \
        "${build_checkout}.with.ref = \"main\"" \
        "${container_checkout}.with.repository = \"radius-project/radius\"" \
        '.jobs.container.steps = ([{"run":"make test"}] + .jobs.container.steps)' \
        '.jobs.build.steps = ([{"uses":"./local-action"}] + .jobs.build.steps)' \
        ".jobs.container.if = \"github.ref == 'refs/heads/main'\"" \
        '.jobs.build.if = "false"' \
        '.jobs.container.steps = []' \
        '(.jobs.container.steps[] | select(.name == "Publish image")).if = "false"' \
        '(.jobs.container.steps[] | select(.name == "Publish image")).env.TAG = "latest"' \
        '(.jobs.container.steps[] | select(.name == "Publish image")).run = "make docker-build"' \
        '(.jobs.container.steps[] | select(.name == "Publish image")).run |= ("if ! docker manifest inspect \"$REGISTRY/deployment-engine:$TAG\"; then exit 0; fi\n" + .)' \
        '(.jobs.container.steps[] | select(.id == "version")).run = "echo skipped"'; do
        FAKE_PUBLISHER="$(yq "${mutation}" <<< "${workflow}")"
        run_script --require-publisher --allow-absent main v0.61.0
        expect_failure "lacks the active direct GHCR tag publisher" "${mutation}" || return
        [[ ! -s "${TEST_ROOT}/outputs" ]] || { fail_test "rejected publisher emitted tag state"; return; }
    done
    unset FAKE_PUBLISHER
    ((++PASS))
}

test_workflow_lookup_error() {
    repository "" "" ahead "${COMMIT_B}"
    local error expected
    for error in 'Service Unavailable (HTTP 503)' 'Forbidden (HTTP 403)' 'Not Found (HTTP 404)'; do
        export FAKE_WORKFLOW_ERROR="${error}"
        run_script --require-publisher --allow-absent v0.61.0-rc.1 v0.61.0 "${COMMIT_B}"
        unset FAKE_WORKFLOW_ERROR
        expected="retry the same commit"
        if [[ "${error}" == *404* ]]; then
            expected="is missing at ${COMMIT_B}"
        elif [[ "${OUTPUT}" == *"select a reviewed release source"* ]]; then
            fail_test "API failure advised changing the release source"
            return
        fi
        expect_failure "${expected}" "workflow lookup: ${error}" || return
        if [[ "${OUTPUT}" != *"${error}"* || -s "${TEST_ROOT}/outputs" ]]; then
            fail_test "workflow lookup lost its error or emitted tag outputs"
            return
        fi
    done
    ((++PASS))
}

test_missing_pinned_tag_stops_recovery() {
    repository ""
    run_script v0.61.0-rc.1 "${COMMIT_A}"
    expect_failure "refs/tags/v0.61.0-rc.1; expected commit ${COMMIT_A}" \
        "missing pinned tag must identify the approved ref and commit" || return
    if [[ -s "${TEST_ROOT}/outputs" || "${OUTPUT}" =~ (git\ push|git\ tag|creat) ]]; then
        fail_test "pinned recovery planned or suggested creating a missing tag"
        return
    fi
    ((++PASS))
}

test_rejects_tag_moved_after_approval() {
    repository "${ANNOTATED_REF}" "$(tag_object true valid)"
    run_script v0.61.0-rc.1 "${COMMIT_B}"
    expect_failure "is at ${COMMIT_A}, not the expected ${COMMIT_B}" \
        "a tag that moved after approval must fail" || return
    ((++PASS))
}

test_rejects_malformed_approved_commit() {
    repository "${ANNOTATED_REF}" "$(tag_object true valid)"
    run_script v0.61.0-rc.1 aaaa
    expect_failure "full commit SHA" \
        "a malformed approved commit must fail" || return
    ((++PASS))
}

test_missing_tag_without_plan_prints_recovery_command() {
    repository ""
    run_script v0.61.0-rc.1
    expect_failure "git tag -s v0.61.0-rc.1" \
        "a missing tag without a plan must fail with the signing command" ||
        return
    if [[ "${OUTPUT}" != *"git push origin v0.61.0-rc.1"* ||
        "${OUTPUT}" != *"release controller creates it after approval"* ]]; then
        fail_test "missing-tag error did not explain both recovery paths"
        return
    fi
    ((++PASS))
}

test_absent_tag_plans_base_commit() {
    local base

    for base in main v0.61.0-rc.2 v0.60.0-rc1; do
        repository "" "" ahead "${COMMIT_B}"
        run_script --allow-absent "${base}" v0.61.0
        expect_outputs "${COMMIT_B}" absent \
            "absent tag must plan the ${base} commit" || return
        if [[ "${OUTPUT}" != *"will create it at ${COMMIT_B} (${base})"* ]]; then
            fail_test "absent plan did not name ${base}: ${OUTPUT}"
            return
        fi
    done
    ((++PASS))
}

test_absent_plan_must_be_on_main() {
    repository "" "" diverged "${COMMIT_B}"
    run_script --allow-absent v0.61.0-rc.2 v0.61.0
    expect_failure "is not on main" \
        "an absent tag must not be planned off main" || return
    ((++PASS))
}

test_absent_plan_requires_resolvable_base() {
    repository ""
    run_script --allow-absent v0.61.0-rc.2 v0.61.0
    expect_failure "could not resolve Deployment Engine v0.61.0-rc.2" \
        "an unresolvable base ref must fail" || return
    ((++PASS))
}

test_only_a_confirmed_missing_tag_is_planned() {
    local error

    for error in "Forbidden (HTTP 403)" "API rate limit exceeded (HTTP 429)" \
        "Service Unavailable (HTTP 503)" "connection reset by peer"; do
        repository "" "" ahead "${COMMIT_B}"
        export FAKE_REF_ERROR="${error}"
        run_script --allow-absent main v0.61.0-rc.1
        expect_failure "could not look up Deployment Engine tag v0.61.0-rc.1" \
            "a failed tag lookup (${error}) must not plan the tag" || return
        if [[ -s "${TEST_ROOT}/outputs" || "${OUTPUT}" == *"will create it"* ]]; then
            fail_test "a failed tag lookup (${error}) planned the tag"
            return
        fi
    done
    ((++PASS))
}

test_unsigned_or_planned_tag_requires_verified_commit() {
    repository "${LIGHTWEIGHT_REF}"
    export FAKE_VERIFIED=false
    run_script v0.61.0-rc.1
    expect_failure "does not have a GitHub-verified signature" \
        "an unsigned tag must name a GitHub-verified commit" || return

    repository "" "" ahead "${COMMIT_B}"
    export FAKE_VERIFIED=false
    run_script --allow-absent main v0.61.0-rc.1
    expect_failure "does not have a GitHub-verified signature" \
        "an absent tag must not be planned at an unverified commit" || return
    if [[ -s "${TEST_ROOT}/outputs" ]]; then
        fail_test "an unverified commit was planned"
        return
    fi
    ((++PASS))
}

test_final_plan_uses_release_candidate_lock() {
    repository "" "" ahead "${COMMIT_A}"
    run_script --allow-absent v0.61.0-rc.2 v0.61.0 "${COMMIT_A}"
    expect_outputs "${COMMIT_A}" absent \
        "a final must plan the commit its release candidate locked" || return
    ((++PASS))
}

test_final_plan_rejects_moved_release_candidate_tag() {
    repository "" "" ahead "${COMMIT_B}"
    run_script --allow-absent v0.61.0-rc.2 v0.61.0 "${COMMIT_A}"
    expect_failure \
        "v0.61.0-rc.2 resolves to ${COMMIT_B}, not the expected ${COMMIT_A}" \
        "a release candidate tag moved after its lock must fail" || return
    if [[ -s "${TEST_ROOT}/outputs" ]]; then
        fail_test "a moved release candidate tag was planned"
        return
    fi
    ((++PASS))
}

test_rejects_invalid_base_ref() {
    local base

    for base in release/0.61 HEAD "${COMMIT_B}" v0.61; do
        repository "" "" ahead "${COMMIT_B}"
        run_script --allow-absent "${base}" v0.61.0
        expect_failure "base ref must be main or a release tag" \
            "base ref ${base} must be rejected" || return
    done
    ((++PASS))
}

test_existing_tag_is_verified_even_when_absence_is_allowed() {
    repository "${ANNOTATED_REF}" "$(tag_object false unsigned)" diverged \
        "${COMMIT_B}"
    run_script --allow-absent main v0.61.0-rc.1
    expect_failure "is not on main" \
        "an existing tag must be verified instead of replaced by the plan" ||
        return
    ((++PASS))
}

test_unreadable_repository_is_not_reported_as_missing_tag() {
    write_unreadable_fake_gh
    run_script --allow-absent main v0.61.0-rc.1
    expect_failure "cannot read radius-project/deployment-engine" \
        "an unreadable repository must fail as an access problem" || return
    if [[ "${OUTPUT}" == *"git tag -s"* || "${OUTPUT}" == *"is absent"* ]]; then
        fail_test "unreadable repository was reported as a missing tag"
        return
    fi
    ((++PASS))
}

test_planned_commit_may_be_on_main() {
    repository "" "" ahead "${COMMIT_B}"
    run_script --planned-commit "${COMMIT_B}" v0.64.0-rc.1
    expect_outputs "${COMMIT_B}" absent \
        "a missing tag must plan the frozen commit on main" || return
    if [[ "${OUTPUT}" != *"will create it at the planned commit ${COMMIT_B}"* ]]; then
        fail_test "planned absent tag did not name the commit: ${OUTPUT}"
        return
    fi
    ((++PASS))
}

test_planned_main_commit_requires_verified_signature() {
    repository "" "" ahead "${COMMIT_B}"
    export FAKE_VERIFIED=false
    run_script --planned-commit "${COMMIT_B}" v0.64.0-rc.1
    expect_failure "is on main without a GitHub-verified signature" \
        "a planned commit on main must keep the signature check" || return
    [[ ! -s "${TEST_ROOT}/outputs" ]] || { fail_test "an unverified main commit was planned"; return; }

    repository "${LIGHTWEIGHT_REF}" "" ahead "${COMMIT_A}"
    export FAKE_VERIFIED=false
    run_script --planned-commit "${COMMIT_A}" v0.64.0-rc.1
    expect_failure "is on main without a GitHub-verified signature" \
        "an existing unsigned tag on an unverified main commit must fail" || return

    # A release branch that contains the commit does not waive main's check.
    repository "" "" ahead "${COMMIT_B}"
    export FAKE_VERIFIED=false FAKE_RELEASE_COMPARE=ahead
    run_script --planned-commit "${COMMIT_B}" v0.64.0
    expect_failure "is on main without a GitHub-verified signature" \
        "an unverified main commit must not pass through the release branch" || return
    ((++PASS))
}

test_planned_commit_may_be_on_release_branch() {
    repository "" "" diverged "${COMMIT_B}"
    export FAKE_RELEASE_COMPARE=ahead FAKE_RELEASE_VERIFIED=false
    run_script --planned-commit "${COMMIT_B}" v0.64.0
    expect_outputs "${COMMIT_B}" absent \
        "a missing tag must plan an unsigned backport on release/0.64" || return
    if [[ "$(<"${FAKE_COMPARISONS}")" != *"${COMMIT_B}...release/0.64"* ]]; then
        fail_test "the release/0.64 branch was not consulted"
        return
    fi
    ((++PASS))
}

test_planned_commit_must_be_on_main_or_release_branch() {
    repository "" "" diverged "${COMMIT_B}"
    export FAKE_RELEASE_COMPARE=diverged
    run_script --planned-commit "${COMMIT_B}" v0.64.0
    expect_failure "is on neither main nor release/0.64" \
        "a planned commit off both branches must fail" || return
    [[ ! -s "${TEST_ROOT}/outputs" ]] || { fail_test "an unreachable commit was planned"; return; }

    repository "" "" diverged "${COMMIT_B}"
    run_script --planned-commit "${COMMIT_B}" v0.64.0
    expect_failure "is on neither main nor release/0.64" \
        "a missing release branch must not make a commit trusted" || return
    ((++PASS))
}

test_planned_commit_does_not_follow_the_branch() {
    # The commit the fake resolves for branches is irrelevant: the plan, not a
    # moving ref, selects the commit.
    repository "" "" ahead "${COMMIT_A}"
    run_script --planned-commit "${COMMIT_B}" v0.64.0
    expect_outputs "${COMMIT_B}" absent \
        "the planned commit must not be replaced by a branch tip" || return
    ((++PASS))
}

test_planned_commit_pins_an_existing_tag() {
    repository "${LIGHTWEIGHT_REF}" "" diverged "${COMMIT_A}"
    export FAKE_RELEASE_COMPARE=ahead
    run_script --planned-commit "${COMMIT_A}" v0.64.0-rc.1
    expect_outputs "${COMMIT_A}" unsigned \
        "an existing tag at the planned commit" || return

    run_script --planned-commit "${COMMIT_B}" v0.64.0-rc.1
    expect_failure "is at ${COMMIT_A}, not the expected ${COMMIT_B}" \
        "an existing tag must not move to a different planned commit" || return
    ((++PASS))
}

test_planned_commit_rejects_conflicting_options() {
    repository "" "" ahead "${COMMIT_B}"
    run_script --allow-absent main --planned-commit "${COMMIT_B}" v0.64.0
    expect_failure "cannot be combined with --allow-absent" \
        "--planned-commit and --allow-absent are exclusive" || return
    run_script --planned-commit "${COMMIT_B}" v0.64.0 "${COMMIT_A}"
    expect_failure "is not the planned commit ${COMMIT_B}" \
        "an expected commit must equal the planned commit" || return
    run_script --planned-commit abc v0.64.0
    expect_failure "--planned-commit requires a full commit SHA" \
        "a malformed planned commit must fail" || return
    ((++PASS))
}

test_planned_commit_requires_active_tag_publisher() {
    repository "" "" ahead "${COMMIT_B}"
    run_script --require-publisher --planned-commit "${COMMIT_B}" v0.64.0
    expect_failure "lacks the active direct GHCR tag publisher" \
        "a planned commit without the tag publisher must not be tagged" || return
    [[ ! -s "${TEST_ROOT}/outputs" ]] || { fail_test "a planned commit without a publisher emitted outputs"; return; }
    ((++PASS))
}

main() {
    TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/de-tag-test-XXXXXX")"

    test_accepts_verified_annotated_tag
    test_signed_tag_may_name_a_commit_off_main
    test_accepts_unsigned_annotated_tag_on_main
    test_accepts_lightweight_tag_on_main
    test_rejects_unsigned_tag_off_main
    test_rejects_unverified_signature
    test_rejects_non_commit_tag_target
    test_rejects_mismatched_signed_tag_name
    test_accepts_tag_at_approved_commit
    test_new_tag_requires_active_tag_publisher
    test_workflow_lookup_error
    test_rejects_tag_moved_after_approval
    test_rejects_malformed_approved_commit
    test_missing_tag_without_plan_prints_recovery_command
    test_missing_pinned_tag_stops_recovery
    test_absent_tag_plans_base_commit
    test_absent_plan_must_be_on_main
    test_absent_plan_requires_resolvable_base
    test_only_a_confirmed_missing_tag_is_planned
    test_unsigned_or_planned_tag_requires_verified_commit
    test_final_plan_uses_release_candidate_lock
    test_final_plan_rejects_moved_release_candidate_tag
    test_rejects_invalid_base_ref
    test_existing_tag_is_verified_even_when_absence_is_allowed
    test_unreadable_repository_is_not_reported_as_missing_tag
    test_planned_commit_may_be_on_main
    test_planned_main_commit_requires_verified_signature
    test_planned_commit_may_be_on_release_branch
    test_planned_commit_must_be_on_main_or_release_branch
    test_planned_commit_does_not_follow_the_branch
    test_planned_commit_pins_an_existing_tag
    test_planned_commit_rejects_conflicting_options
    test_planned_commit_requires_active_tag_publisher

    if ((FAIL > 0)); then
        echo "Deployment Engine tag tests failed: ${PASS} passed, ${FAIL} failed"
        exit 1
    fi

    echo "Deployment Engine tag tests passed (${PASS} tests)"
}

main "$@"