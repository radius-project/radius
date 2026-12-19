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
ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
readonly ROOT
readonly WORKFLOWS="${ROOT}/.github/workflows"
readonly CONTROLLER="${WORKFLOWS}/__release-controller.yaml"
readonly DISPATCHER="${WORKFLOWS}/__dispatch-release-controller.yaml"
readonly ENTRY="${WORKFLOWS}/release-controller.yaml"
readonly APPROVE="${WORKFLOWS}/approve-release.yaml"
readonly RESUME="${WORKFLOWS}/resume-release.yaml"

PASS=0
FAIL=0

fail_test() {
    echo "  ASSERT FAILED: $1"
    ((++FAIL))
}

assert_yq() {
    local file="$1"
    local expression="$2"
    local message="$3"

    if [[ "$(yq -r "${expression}" "${file}")" != "true" ]]; then
        fail_test "${message}"
        return
    fi
    ((++PASS))
}

assert_json() {
    local file="$1"
    local expression="$2"
    local expected="$3"
    local message="$4"
    local actual

    actual="$(yq -o=json -I=0 "${expression}" "${file}" | tr -d '\r\n')"
    if [[ "${actual}" != "${expected}" ]]; then
        fail_test "${message}: got ${actual}"
        return
    fi
    ((++PASS))
}

assert_contains() {
    local file="$1"
    local expected="$2"
    local message="$3"

    if ! grep -Fq -- "${expected}" "${file}"; then
        fail_test "${message}"
        return
    fi
    ((++PASS))
}

assert_not_contains() {
    local file="$1"
    local unexpected="$2"
    local message="$3"

    if grep -Fq -- "${unexpected}" "${file}"; then
        fail_test "${message}"
        return
    fi
    ((++PASS))
}

test_entry_triggers() {
    assert_json "${ENTRY}" '.on.pull_request_target.types' \
        '["closed"]' \
        "controller must start from merged pull requests"
    assert_json "${ENTRY}" '.on.pull_request_target.branches' \
        '["main","release/*"]' \
        "controller must observe release PR and metadata backport merges"
    assert_json "${ENTRY}" '.on.repository_dispatch.types' \
        '["release-controller.approve","release-controller.resume"]' \
        "controller must accept only approved default-branch dispatches"
    assert_yq "${APPROVE}" \
        '.on.workflow_dispatch.inputs.version.required == true and
        .on.workflow_dispatch.inputs."source-commit".required == true' \
        "Approve Release must require version and source"
    assert_yq "${RESUME}" \
        '.on.workflow_dispatch.inputs.version.required == true and
        .on.workflow_dispatch.inputs."source-commit".required == true' \
        "Resume Release must require version and source"
}

test_shared_controller_contract() {
    local workflow
    assert_yq "${ENTRY}" \
        '.jobs.reconcile.uses ==
        "./.github/workflows/__release-controller.yaml"' \
        "default-branch entry must call the shared controller"
    for workflow in "${ENTRY}" "${CONTROLLER}"; do
        assert_not_contains "${workflow}" "RADIUS_PUBLISHER_BOT_" \
            "current release controller must not pass or require publisher credentials"
    done
    # The controller verifies the Deployment Engine image published by its own
    # tag build; it never dispatches a second publisher or copies from ACR.
    local publisher
    for publisher in publish-deployment-engine.yml monitor-remote-workflow.mjs \
        radiusdeploymentengine.azurecr.io; do
        assert_not_contains "${CONTROLLER}" "${publisher}" \
            "release controller must not use the retired Deployment Engine publisher (${publisher})"
    done
    assert_yq "${APPROVE}" \
        '.jobs.dispatch.uses ==
        "./.github/workflows/__dispatch-release-controller.yaml"' \
        "Approve Release must call the secretless dispatcher"
    assert_yq "${RESUME}" \
        '.jobs.dispatch.uses ==
        "./.github/workflows/__dispatch-release-controller.yaml"' \
        "Resume Release must call the secretless dispatcher"
    assert_yq "${CONTROLLER}" \
        ".concurrency.queue == \"max\" and
        .concurrency.group ==
        \"release-\${{ inputs.version }}-\${{ inputs.source-pr-commit }}\"" \
        "controller concurrency must queue matching attempts"
    assert_json "${CONTROLLER}" '.permissions' '{}' \
        "controller must disable default GITHUB_TOKEN permissions"
    assert_json "${CONTROLLER}" '.jobs.validate.permissions' \
        '{"actions":"read","contents":"read","pull-requests":"read"}' \
        "controller validation must use a read-only GITHUB_TOKEN"
    assert_json "${ENTRY}" '.jobs.reconcile.permissions' \
        '{"actions":"write","contents":"read","pull-requests":"read"}' \
        "entry must grant only the scopes the controller uses"
}

test_approval_gate_and_bindings() {
    local gateway

    assert_yq "${CONTROLLER}" \
        '.jobs.approve.environment == "release" and
        ([.jobs.validate.steps[] |
        select((.with.script // "") |
            contains("verify-release-environment.mjs")) |
        .env.INPUT_ENVIRONMENT] | (length == 1 and .[0] == "release"))' \
        "validation must fail closed unless approval requires reviewers"
    assert_json "${CONTROLLER}" '.jobs.validate.outputs."de-source-commit"' \
        "\"\${{ steps.de-tag.outputs.commit }}\"" \
        "validation must record the Deployment Engine commit it showed"
    assert_json "${CONTROLLER}" \
        '.jobs."publish-deployment-engine".steps[] |
        select(.id == "de-tag") | .env.APPROVED_DE_COMMIT' \
        "\"\${{ needs.validate.outputs.de-source-commit }}\"" \
        "publication must reject a Deployment Engine tag moved after approval"
    assert_yq "${CONTROLLER}" \
        '.jobs."publish-deployment-engine".steps[] |
        select(.id == "staged") |
        ((has("continue-on-error") | not) and
        (.run | contains("--allow-absent")) and
        (.run | contains("--allow-stale") | not))' \
        "immutable image conflicts must fail rather than dispatch a replacement"
    assert_contains "${ENTRY}" \
        "if [[ \"\${RESOLVE_RESULT}\" == \"failure\" ]]" \
        "entry summary must suggest remediation only after a failure"
    for gateway in "${APPROVE}" "${RESUME}"; do
        assert_json "${gateway}" '.jobs.dispatch.if' \
            "\"github.repository == 'radius-project/radius'\"" \
            "$(basename "${gateway}") must not dispatch from forks"
    done
}

test_stage_order() {
    assert_json "${CONTROLLER}" \
        '.jobs."reconcile-source".needs' \
        '["validate","approve"]' \
        "source mutation must wait for validation and environment approval"
    assert_yq "${CONTROLLER}" \
        '.jobs."reconcile-source".if == null and
        .jobs."reconcile-source"."continue-on-error" == null' \
        "failed or rejected approval must never run source reconciliation"
    assert_json "${CONTROLLER}" \
        '.jobs."publish-deployment-engine".needs' \
        '["validate","reconcile-source"]' \
        "Deployment Engine must publish only after resolving the approved source"
    assert_json "${CONTROLLER}" '.jobs."reconcile-siblings".needs' \
        '["validate","reconcile-source","publish-deployment-engine"]' \
        "sibling reconciliation must follow Deployment Engine"
    assert_json "${CONTROLLER}" '.jobs."create-radius-tag".needs' \
        '["validate","reconcile-source","publish-deployment-engine","reconcile-siblings"]' \
        "Radius tag creation must be the last mutation stage"
    assert_yq "${WORKFLOWS}/prepare-release.yaml" \
        '([.jobs[].steps[] | select(.with.repositories == "bicep-types-aws")] | length == 0) and
        ([.jobs[].steps[] | select(.env.INPUT_MODE == "pin" or .env.INPUT_MODE == "lock")] | length == 0)' \
        "preparation must never request a sibling write token or reconcile an AWS pin"
    assert_yq "${CONTROLLER}" \
        '([.jobs.validate.steps[] | select(.env.INPUT_MODE == "inspect")] | length == 1) and
        ([.jobs.validate.steps[] | select(.env.INPUT_MODE == "pin" or .env.INPUT_MODE == "lock")] | length == 0)' \
        "approval must cover a read-only AWS tree inspection"
    if yq -o=json '.jobs."reconcile-siblings".steps' "${CONTROLLER}" |
        jq -e '[.[] | .id // .name] |
            [index("land-aws"), index("lock-aws"),
             index("Reconcile sibling release branches and tags")] |
            all(.[]; type == "number") and .[0] < .[1] and .[1] < .[2]' >/dev/null; then
        ((++PASS))
    else
        fail_test "the landed AWS pin must be recorded before its tag"
    fi
    assert_yq "${CONTROLLER}" \
        '.jobs."create-radius-tag"."timeout-minutes" == 12' \
        "Radius tag creation must allow five minutes for build discovery"
    assert_contains "${CONTROLLER}" \
        'verify-deployment-engine-tag.sh' \
        "controller must verify the Deployment Engine tag"
    assert_contains "${CONTROLLER}" \
        'verify-deployment-engine-image.sh' \
        "controller must verify the Deployment Engine destination"
    assert_contains "${CONTROLLER}" \
        'reconcile-release-controller-lock.mjs' \
        "controller must persist the Deployment Engine digest lock"
    assert_contains "${CONTROLLER}" \
        ".github/release-plans/\${VERSION}.yaml" \
        "controller must read the immutable committed plan"
    assert_contains "${CONTROLLER}" \
        'steps.plan.outputs.recipes-commit' \
        "controller must use the frozen recipes commit"
    assert_yq "${CONTROLLER}" \
        '.jobs.summary.if == "always()"' \
        "controller summary must run after failures"
    assert_contains "${CONTROLLER}" \
        'gh workflow run resume-release.yaml --ref main' \
        "controller summary must provide the exact resume workflow"
    assert_yq "${ENTRY}" \
        '.jobs.summary.if | contains("always()")' \
        "controller entry summary must run after resolution failures"
    assert_contains "${DISPATCHER}" 'if: always()' \
        "manual gateway summary must run after dispatch failures"
    assert_contains "${CONTROLLER}" \
        "radius \"\${VERSION}\" \"\${RELEASE_BRANCH}\" \"\${SOURCE_COMMIT}\"" \
        "Radius reconciliation must use the exact approved source"
}

test_identity_and_cleanup() {
    assert_json "${ENTRY}" '.jobs.resolve.steps[0].with.ref' \
        "\"\${{ github.workflow_sha }}\"" \
        "resolver code must be pinned to the executing workflow commit"
    assert_json "${CONTROLLER}" \
        '[.jobs.validate, .jobs."reconcile-source", .jobs."publish-deployment-engine",
          .jobs."reconcile-siblings", .jobs."create-radius-tag"] |
          map(.steps[0].with.ref) | unique' \
        "[\"\${{ github.workflow_sha }}\"]" \
        "controller jobs must execute the same trusted code revision"
    assert_not_contains "${CONTROLLER}" 'persist-credentials: true' \
        "controller must not persist checkout credentials"
    assert_contains "${CONTROLLER}" 'gh auth setup-git' \
        "controller must configure short-lived App git credentials"
    assert_not_contains "${APPROVE}" 'RADIUS_RELEASE_BOT' \
        "Approve Release must not receive release App credentials"
    assert_not_contains "${RESUME}" 'RADIUS_RELEASE_BOT' \
        "Resume Release must not receive release App credentials"
    assert_not_contains "${DISPATCHER}" 'RADIUS_RELEASE_BOT' \
        "manual dispatcher must not receive release App credentials"
    if [[ -e "${WORKFLOWS}/release.yaml" ]]; then
        fail_test "legacy versions.yaml release workflow still exists"
    else
        ((++PASS))
    fi
    assert_not_contains "${ROOT}/.github/ghalint.yaml" \
        '.github/workflows/release.yaml' \
        "deleted release workflow still has a lint exception"
    assert_not_contains "${WORKFLOWS}/__changes.yml" \
        '.github/workflows/release.yaml' \
        "deleted release workflow remains in change classification"
}

test_frozen_output_contract() {
    local job

    assert_json "${CONTROLLER}" '.jobs."reconcile-source".outputs."plan-artifact-id"' \
        "\"\${{ steps.upload-plan.outputs.artifact-id }}\"" \
        "source resolution must identify its immutable plan artifact"
    assert_yq "${CONTROLLER}" \
        '.jobs."reconcile-source".steps[] | select(.id == "upload-plan") |
        .with.path | contains("/release-controller/release-targets.json")' \
        "plan artifact must carry the approved output contract"
    assert_json "${CONTROLLER}" \
        '[.jobs."publish-deployment-engine", .jobs."create-radius-tag"] |
        [.[].steps[] | select(.run // "" |
        contains("verify-deployment-engine-image.sh")) |
        .env.GORELEASER_PARITY_TARGETS]' \
        "[\"\${{ runner.temp }}/release-controller/release-targets.json\",\"\${{ runner.temp }}/release-controller/release-targets.json\",\"\${{ runner.temp }}/release-controller/release-targets.json\"]" \
        "every image verification must use the approved output contract"
    for job in publish-deployment-engine create-radius-tag; do
        assert_json "${CONTROLLER}" \
            ".jobs.\"${job}\".steps[] |
            select(.name == \"Download approved release contract\") |
            [(.uses | test(\"^actions/download-artifact@[0-9a-fA-F]{40}\$\")),
            .with.artifact-ids, .with.path, .with.merge-multiple]" \
            "[true,\"\${{ needs.reconcile-source.outputs.plan-artifact-id }}\",\"\${{ runner.temp }}/release-controller\",true]" \
            "${job} must use SHA-pinned actions/download-artifact to download the exact validated artifact into the expected path"
    done
}

test_frozen_source_bindings() {
    local job

    assert_yq "${CONTROLLER}" \
        '.jobs."reconcile-source".steps[] | select(.id == "frozen") |
        (.env.INPUT_MODE == "create" and
        (.with.script | contains("reconcile-frozen-release-source.mjs")))' \
        "only the approved source job may create the App-signed overlay"
    assert_yq "${CONTROLLER}" \
        '.jobs.validate.steps[] |
        select(.name == "Verify existing frozen source signature") |
        .env.INPUT_MODE == "read"' \
        "validation must verify signatures without mutating a source"
    for job in publish-deployment-engine create-radius-tag; do
        assert_yq "${CONTROLLER}" \
            ".jobs.\"${job}\" | to_json |
            contains(\"inputs.source-commit\") | not" \
            "${job} must never use the main metadata SHA after source resolution"
    done
    assert_json "${CONTROLLER}" \
        '[.jobs."publish-deployment-engine".steps[] |
        select(.id == "de-lock" or .id == "lock-image") |
        .env.INPUT_RELEASE_SOURCE_SHA] | unique' \
        "[\"\${{ needs.reconcile-source.outputs.release-commit }}\"]" \
        "both DE lock reads and writes must bind the actual tagged commit"
    assert_yq "${CONTROLLER}" \
        '.jobs."reconcile-source".steps[] | select(.id == "upload-plan") |
        ((.with.name | contains("steps.plan.outputs.release-commit")) and
        (.with.name | contains("github.run_attempt")))' \
        "resolved artifacts must bind the exact release commit and attempt"
    assert_yq "${WORKFLOWS}/prepare-release.yaml" \
        '.on.workflow_dispatch.inputs."product-commit".required == false' \
        "preparation must expose the optional explicit first-RC cutoff"
    assert_yq "${WORKFLOWS}/prepare-release.yaml" \
        '.jobs.prepare.steps[] | select(.id == "prepare") |
        ((.run | contains("--existing-plan")) and
        (.run | contains("--product-commit")))' \
        "preparation must pass both frozen source inputs to trusted generation"
    assert_yq "${WORKFLOWS}/prepare-release.yaml" \
        '.jobs.prepare.steps[] |
        select(.name == "Capture sibling repository commits") |
        ((.run | contains("existing-release-plan.yaml")) and
        (.run | contains("REUSE_FROZEN_PLAN")))' \
        "reruns must reuse planned siblings instead of recapturing their tips"
    assert_yq "${WORKFLOWS}/prepare-release.yaml" \
        '.jobs.prepare.steps[] | select(.id == "update-pr") |
        ((.if | contains("reuse-frozen-plan")) and
        (.env.INPUT_HEAD_SHA | contains("preflight.outputs.existing-head")) and
        (.with.script | contains("updateFrozenPreparation")))' \
        "existing frozen preparation updates must CAS the exact PM notes snapshot"
    assert_yq "${WORKFLOWS}/prepare-release.yaml" \
        ".jobs.prepare.steps[] | select(.id == \"create-pr\") |
        .if | contains(\"reuse-frozen-plan != 'true'\")" \
        "branch-replacing PR creation must not update an existing frozen plan"
}

test_release_build_contract() {
    assert_json "${CONTROLLER}" \
        '[.jobs.validate.steps[] | select((.with.script // "") |
        contains("verifyReleaseBuildSource")) |
        [.if, .env.INPUT_SOURCE_SHA, .env.REQUIRE_BICEP_RECIPES]]' \
        "[[\"steps.plan.outputs.ready == 'true'\",\"\${{ steps.plan.outputs.source-resolved == 'false' && steps.plan.outputs.product-commit || steps.plan.outputs.release-commit }}\",\"\${{ steps.plan.outputs.recipe-source-commit != '' }}\"]]" \
        "validation must check the frozen or resolved source and require recipes only for pinned plans"
    # shellcheck disable=SC2016 # Assert the workflow's literal shell expression.
    assert_yq "${WORKFLOWS}/prepare-release.yaml" \
        '.jobs.prepare.steps[] | select(.id == "preflight") |
        ((.run | contains("args=(\"${product_commit}\" --require-sibling-releases")) and
          (.run | contains("--require-current-bicep --require-current-engine")) and
          (.run | contains("args+=(--require-unified-release)")) and
          (.run | contains("--require-current-coordination --expected-targets \"${targets}\")")))' \
        "Prepare Release must check sibling publication and intended targets at the authoritative product cutoff"
    assert_contains "${ROOT}/.github/scripts/resolve-release-controller.mjs" \
        '"--expected-targets"' \
        "controller must bind approved targets before mutation"
    assert_contains "${ROOT}/.github/scripts/resolve-release-controller.mjs" \
        'writeFile(targetsFile, JSON.stringify(plan.expectedOutputs))' \
        "controller targets must come from the approved plan"
}

publish_step_index() {
    NAME="$1" yq -r '.jobs."publish-deployment-engine".steps | to_entries |
        .[] | select(.value.name == strenv(NAME)) | .key' "${CONTROLLER}"
}

test_deployment_engine_tag_automation() {
    local create verify wait inspect workflow

    # yq binds "and" more loosely than "|", so each combined condition after a
    # pipe is parenthesized to evaluate against the selected step.
    export RECONCILE_IF="needs.validate.outputs.de-reconcile == 'true'"
    assert_json "${CONTROLLER}" '.jobs.validate.outputs."de-tag-state"' \
        "\"\${{ steps.de-tag.outputs.state }}\"" \
        "validation must expose whether the Deployment Engine tag exists"
    assert_json "${CONTROLLER}" '.jobs.validate.outputs."de-planned"' \
        "\"\${{ steps.plan.outputs.de-planned }}\"" \
        "validation must expose whether the plan freezes the Deployment Engine commit"
    assert_yq "${CONTROLLER}" \
        '.jobs.validate.outputs."de-reconcile" |
        (contains("steps.de-tag.outputs.state == '"'"'absent'"'"'") and
        contains("steps.plan.outputs.de-planned == '"'"'true'"'"'") and
        contains("steps.build-contract.outputs.published != '"'"'true'"'"'"))' \
        "an unpublished planned release must reconcile its Deployment Engine branch and tag"
    assert_yq "${CONTROLLER}" \
        ".jobs.validate.steps[] | select(.id == \"de-tag\") |
        ((.run | contains(\"args=(--allow-absent main \\\"\${VERSION}\\\")\")) and
        (.run | contains(\"--allow-absent \\\"\${RELEASE_CANDIDATE}\\\"\")) and
        (.run | contains(\"\${RC_DE_COMMIT:?\")) and
        .env.RELEASE_TYPE == \"\${{ steps.plan.outputs.release-type }}\" and
        .env.RELEASE_CANDIDATE ==
            \"\${{ steps.plan.outputs.previous-version }}\" and
        .env.RC_DE_COMMIT ==
            \"\${{ steps.rc-lock.outputs.de-source-commit }}\")" \
        "a legacy plan must plan an absent tag at main or the commit the last RC locked"
    assert_yq "${CONTROLLER}" \
        ".jobs.validate.steps[] | select(.id == \"de-tag\") |
        (.env.DE_PLANNED == \"\${{ steps.plan.outputs.de-planned }}\" and
        .env.PLAN_DE_COMMIT ==
            \"\${{ steps.plan.outputs.deployment-engine-commit }}\" and
        (.run | contains(\"--planned-commit \\\"\${PLAN_DE_COMMIT}\\\"\")) and
        (.run | contains(\"\\\"\${PLAN_DE_COMMIT}\\\" != \\\"\${RC_DE_COMMIT:?\")) and
        (.run | contains(\"A final releases the commit its last release candidate tested\")))" \
        "a planned final must release the Deployment Engine commit its last RC locked"
    # shellcheck disable=SC2016 # Literal workflow expressions under test.
    assert_yq "${CONTROLLER}" \
        '.jobs.validate.steps[] |
        select(.name == "Checkout planned Deployment Engine source") |
        (.if == "steps.plan.outputs.ready == '"'"'true'"'"' && steps.plan.outputs.de-planned == '"'"'true'"'"'" and
        .with.repository == "radius-project/deployment-engine" and
        .with.ref == "${{ steps.plan.outputs.deployment-engine-commit }}" and
        .with.token == "${{ steps.de-read-token.outputs.token }}" and
        .with."persist-credentials" == false)' \
        "validation must inspect the planned Deployment Engine commit with a read token"
    # shellcheck disable=SC2016 # Literal workflow expressions under test.
    assert_yq "${CONTROLLER}" \
        '.jobs.validate.steps[] |
        select(.name == "Preflight every release repository") |
        (.env.DE_PLANNED == "${{ steps.plan.outputs.de-planned }}" and
        .env.DE_COMMIT == "${{ steps.plan.outputs.deployment-engine-commit }}" and
        (.run | contains("controller-siblings/deployment-engine")))' \
        "validation must preflight the Deployment Engine branch and tag like every repository"
    for workflow in "${CONTROLLER}" "${WORKFLOWS}/prepare-release.yaml"; do
        assert_yq "${workflow}" \
            '[.jobs[].steps[] | select(.id == "rc-lock")] |
            ((length == 1) and (.[0].if | contains("final")) and
            .[0].env.INPUT_MODE == "release-candidate" and
            (.[0].with.script |
                contains("reconcile-release-controller-lock.mjs")))' \
            "$(basename "${workflow}") must bind a final to its RC's trusted lock"
        assert_yq "${workflow}" \
            '[.jobs[].steps[] | select(.with.repositories == "deployment-engine" and
                .with.owner != "radius-project")] | length == 0' \
            "$(basename "${workflow}") must not request the old installation"
    done
    local spec job id access
    for spec in 'prepare-release.yaml prepare de-token read' \
        'release-plan.yaml validate de-token read' \
        'release-plan.yaml validate-merge-group de-token read' \
        '__release-controller.yaml validate de-read-token read' \
        '__release-controller.yaml publish-deployment-engine de-read-token read' \
        '__release-controller.yaml publish-deployment-engine de-write-token write' \
        'build-release.yaml publish-sibling-releases engine-token write'; do
        read -r workflow job id access <<< "${spec}"
        assert_json "${WORKFLOWS}/${workflow}" \
            "[.jobs.\"${job}\".steps[] | select(.id == \"${id}\") |
              [.with.owner, .with.repositories, .with.\"client-id\", .with.\"private-key\", .with.\"permission-contents\"]]" \
            "[[\"radius-project\",\"deployment-engine\",\"\${{ secrets.RADIUS_RELEASE_BOT_CLIENT_ID }}\",\"\${{ secrets.RADIUS_RELEASE_BOT_PRIVATE_KEY }}\",\"${access}\"]]" \
            "${job}.${id} must request the scoped release App token"
    done
    assert_yq "${WORKFLOWS}/prepare-release.yaml" \
        ".jobs.prepare.steps[] |
        select(.name == \"Verify or plan Deployment Engine tag\") |
        ((.run | contains(\"args=(--allow-absent main \\\"\${VERSION}\\\")\")) and
        (.run | contains(\"--allow-absent \\\"\${RELEASE_CANDIDATE}\\\"\")) and
        (.run | contains(\"\${RC_DE_COMMIT:?\")) and
        .env.RC_DE_COMMIT ==
            \"\${{ steps.rc-lock.outputs.de-source-commit }}\")" \
        "Prepare Release must check the controller's tag plan before the pull request"
    assert_yq "${WORKFLOWS}/prepare-release.yaml" \
        ".jobs.prepare.steps[] |
        select(.name == \"Verify or plan Deployment Engine tag\") |
        .if == \"steps.preflight.outputs.contract != '2'\"" \
        "Prepare Release must apply the legacy tag plan only to a legacy plan"
    assert_yq "${WORKFLOWS}/prepare-release.yaml" \
        ".jobs.prepare.steps[] |
        select(.name == \"Capture sibling repository commits\") |
        (.env.DEPLOYMENT_ENGINE_READ_TOKEN == \"\${{ steps.de-token.outputs.token }}\" and
        .env.RC_DE_COMMIT == \"\${{ steps.rc-lock.outputs.de-source-commit }}\" and
        (.run | contains(\"--deployment-engine-commit\")) and
        (.run | contains(\"\${RC_DE_COMMIT:?\")))" \
        "a unified final plan must freeze the Deployment Engine commit its last RC locked"
    assert_yq "${WORKFLOWS}/prepare-release.yaml" \
        ".jobs.prepare.steps[] |
        select(.name == \"Verify planned Deployment Engine commit\") |
        (.if == \"steps.preflight.outputs.contract == '2'\" and
        (.run | contains(\"--require-publisher --planned-commit\")) and
        (.run | contains(\"\${RC_DE_COMMIT:?\")))" \
        "Prepare Release must verify the planned Deployment Engine commit before the pull request"
    # shellcheck disable=SC2016 # Literal workflow expressions under test.
    assert_yq "${WORKFLOWS}/release-plan.yaml" \
        '(.jobs.validate.steps[] | select(.id == "de-token") |
            ((.if | contains("contract == '"'"'2'"'"'")) and
            (.if | contains("head.repo.full_name == github.repository")))) and
        (.jobs.validate.steps[] | select(.name == "Validate release plan") |
            .env.DEPLOYMENT_ENGINE_READ_TOKEN == "${{ steps.de-token.outputs.token }}") and
        (.jobs."validate-merge-group".steps[] | select(.id == "de-token") |
            .if | contains("contract == '"'"'2'"'"'")) and
        (.jobs."validate-merge-group".steps[] |
            select(.name == "Revalidate queued release plan and live state") |
            .env.DEPLOYMENT_ENGINE_READ_TOKEN == "${{ steps.de-token.outputs.token }}")' \
        "only a unified plan from this repository may read the Deployment Engine commit it freezes"
    assert_yq "${CONTROLLER}" \
        '[.jobs[].steps[] | select(.with."permission-contents" == "write" and
            .with.repositories == "deployment-engine")] |
        ((length == 1) and .[0].if == strenv(RECONCILE_IF))' \
        "only an approved Deployment Engine reconciliation may mint a write token"
    assert_yq "${CONTROLLER}" \
        ".jobs.\"publish-deployment-engine\".steps[] |
        select(.name == \"Create approved Deployment Engine tag\") |
        (.if == strenv(RECONCILE_IF) and
        .env.DE_PLANNED == \"\${{ needs.validate.outputs.de-planned }}\" and
        .env.RELEASE_BRANCH == \"\${{ needs.validate.outputs.release-branch }}\" and
        .env.APPROVED_DE_COMMIT ==
            \"\${{ needs.validate.outputs.de-source-commit }}\" and
        .env.APP_SLUG == \"\${{ steps.de-write-token.outputs.app-slug }}\" and
        (.env | has(\"RELEASE_RECONCILE_TAG_ONLY\") | not) and
        (.run | contains(\"== \\\"radius-release\\\"\")) and
        (.run | contains(\"deployment-engine \\\"\${VERSION}\\\" \\\"\${RELEASE_BRANCH}\\\" \\\\\")) and
        (.run | contains(\"RELEASE_RECONCILE_TAG_ONLY=true\")) and
        (.run | contains(\"release-create-tag-and-branch.sh\")))" \
        "only the Radius Release App may create the approved Deployment Engine branch and tag"
    # shellcheck disable=SC2016 # Literal workflow expressions under test.
    assert_yq "${CONTROLLER}" \
        '.jobs."publish-deployment-engine".steps[] | select(.id == "de-tag") |
        ((.run | contains("--allow-absent") | not) and
        (.run | contains("--planned-commit")) and
        (.run | contains("state=absent")) and
        .env.DE_PLANNED == "${{ needs.validate.outputs.de-planned }}")' \
        "the tag must exist at the approved commit before publication"
    assert_yq "${CONTROLLER}" \
        ".jobs.\"publish-deployment-engine\".steps[] |
        select(.name == \"Wait for the Deployment Engine tag build\") |
        .if == \"steps.de-lock.outputs.exists != 'true'\"" \
        "every unlocked attempt, including a resume after tag creation, must wait for the tag build"
    assert_yq "${CONTROLLER}" \
        '.jobs."publish-deployment-engine"."timeout-minutes" == 40' \
        "publication must allow time for the Deployment Engine tag build"
    create="$(publish_step_index "Create approved Deployment Engine tag")"
    verify="$(publish_step_index "Reverify approved Deployment Engine tag")"
    wait="$(publish_step_index "Wait for the Deployment Engine tag build")"
    inspect="$(publish_step_index "Verify published Deployment Engine image")"
    if [[ -z "${create}" || -z "${verify}" || -z "${wait}" || -z "${inspect}" ]] ||
        ((create >= verify || verify >= wait || wait >= inspect)); then
        fail_test "tag creation, verification, and build wait must precede image inspection"
    else
        ((++PASS))
    fi
}

# A resumed attempt can find the tag that an interrupted attempt pushed while
# its build is still running. It must keep polling until the image is staged
# instead of dispatching a publisher that cannot find the source image yet.
test_resume_waits_for_running_tag_build() {
    if ! (
        root="$(mktemp -d "${TMPDIR:-/tmp}/de-wait-test-XXXXXX")"
        trap 'rm -rf "${root}"' EXIT
        mkdir -p "${root}/.github/scripts"
        cat >"${root}/.github/scripts/verify-deployment-engine-image.sh" <<'EOF'
#!/bin/bash
set -euo pipefail
checks=$(($(cat "${CHECKS}" 2>/dev/null || echo 0) + 1))
echo "${checks}" >"${CHECKS}"
while [[ "$1" != "--state-output" ]]; do shift; done
if ((checks < 3)); then echo absent; else echo complete; fi >"$2"
echo '{"digest":"sha256:test"}' >"${RUNNER_TEMP}/de-image-wait.json"
EOF
        script="$(yq -r '.jobs."publish-deployment-engine".steps[] |
            select(.name == "Wait for the Deployment Engine tag build") |
            .run' "${CONTROLLER}")"
        # shellcheck disable=SC2329 # Invoked by the exported step script.
        sleep() { :; }
        export -f sleep
        cd "${root}" || exit 1
        CHECKS="${root}/checks" RUNNER_TEMP="${root}" GITHUB_OUTPUT="${root}/outputs" \
            DE_IMAGE_TAG=0.62.0-rc.1 RELEASE_VERSION=v0.62.0-rc.1 \
            DE_SOURCE_COMMIT=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa \
            bash -euo pipefail -c "${script}" >/dev/null || exit 1
        [[ "$(<"${root}/checks")" == "3" && "$(<"${root}/outputs")" == "digest=sha256:test" ]]
    ); then
        fail_test "a resumed attempt must poll until the tag build stages the image"
        return
    fi
    ((++PASS))
}

# Runs the validate job's Radius pin step against a bicep-types-aws checkout
# whose radius gitlink is $1, or that has no radius path when $1 is empty.
run_radius_pin_step() {
    local pinned="$1"
    local product="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    local root checkout script status=0

    script="$(yq -r '.jobs.validate.steps[] |
        select(.run // "" | contains("verify-bicep-types-aws-radius-pin.sh")) |
        .run' "${CONTROLLER}")"
    [[ -n "${script}" ]] || {
        echo "the validate job has no Radius pin step"
        return 1
    }
    root="$(mktemp -d "${TMPDIR:-/tmp}/radius-pin-test-XXXXXX")"
    checkout="${root}/controller-siblings/bicep-types-aws"
    git init -q -b main "${checkout}"
    git -C "${checkout}" config user.name "Radius Test"
    git -C "${checkout}" config user.email "test@example.com"
    git -C "${checkout}" config commit.gpgsign false
    printf 'state\n' > "${checkout}/state.txt"
    git -C "${checkout}" add state.txt
    if [[ -n "${pinned}" ]]; then
        git -C "${checkout}" update-index --add \
            --cacheinfo "160000,${pinned},radius"
    fi
    git -C "${checkout}" commit -q -m "Planned state"
    printf 'source:\n  productCommit: %s\n' "${product}" \
        > "${root}/release-plan.yaml"
    (
        cd "${root}" &&
            GITHUB_WORKSPACE="${ROOT}" RUNNER_TEMP="${root}" \
                BICEP_TYPES_AWS_COMMIT="$(git -C "${checkout}" rev-parse HEAD)" \
                bash -euo pipefail -c "${script}" 2>&1
    ) || status=$?
    rm -rf "${root}"
    return "${status}"
}

validate_step_index() {
    yq -r ".jobs.validate.steps | to_entries | map(select($1)) |
        .[0].key // -1" "${CONTROLLER}"
}

# A failed release plan check alone can't block tagging, because merging the
# release PR doesn't require it. The controller checks the frozen commit again
# before approval, so every mutating job, which needs validate, never starts.
test_controller_checks_radius_pin() {
    local matching="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    local other="bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
    local output check checkout

    check="$(validate_step_index \
        '.value.run // "" | contains("verify-bicep-types-aws-radius-pin.sh")')"
    checkout="$(validate_step_index \
        '.value.name == "Checkout planned bicep-types-aws source"')"
    if ((check < 0 || check < checkout)); then
        fail_test "validation must check the frozen bicep-types-aws Radius pin after checking it out"
    else
        ((++PASS))
    fi
    assert_json "${CONTROLLER}" \
        ".jobs.validate.steps[${check}].if" \
        "\"steps.plan.outputs.ready == 'true'\"" \
        "the Radius pin check must run whenever the controller can mutate"
    if output="$(run_radius_pin_step "${other}")" ||
        [[ "${output}" != *"pins Radius ${other}, but this release ships Radius ${matching}"* ]]; then
        fail_test "a mismatched bicep-types-aws Radius pin must stop the controller before approval: ${output}"
    else
        ((++PASS))
    fi
    if ! output="$(run_radius_pin_step "${matching}")"; then
        fail_test "a matching bicep-types-aws Radius pin must pass: ${output}"
    else
        ((++PASS))
    fi
    if ! output="$(run_radius_pin_step "")" ||
        [[ "${output}" != *"::notice::"*"has no radius submodule"* ]]; then
        fail_test "bicep-types-aws without a radius submodule must pass with a notice: ${output}"
    else
        ((++PASS))
    fi
}

test_bicep_evidence_boundary() {
    assert_json "${CONTROLLER}" \
        '[.jobs."reconcile-siblings".steps[] |
        select(.env.INPUT_OPERATION != null or .name == "Read approved Bicep plan without executing its source") |
        (.env.INPUT_SOURCE_SHA // .env.SOURCE_SHA)] | unique' \
        "[\"\${{ needs.reconcile-source.outputs.release-commit }}\"]" \
        "the plan and every Bicep evidence stage must use the exact Radius commit that will be tagged"
    assert_json "${CONTROLLER}" \
        '.jobs."reconcile-siblings".steps |
        map(select(.env.INPUT_OPERATION == "read" or .env.INPUT_OPERATION == "select") |
            .env.INPUT_RELEASE_APP_SLUG)' \
        "[\"\${{ steps.release-token.outputs.app-slug }}\",\"\${{ steps.release-token.outputs.app-slug }}\"]" \
        "state readers must bind the configured release App identity"
    assert_json "${CONTROLLER}" \
        '.jobs."reconcile-siblings".steps[] |
        select(.env.INPUT_OPERATION == "persist") | .env.INPUT_RELEASE_APP_SLUG' \
        "\"\${{ steps.bicep-state-token.outputs.app-slug }}\"" \
        "state writer readback must bind its configured App identity"
    assert_json "${CONTROLLER}" \
        '.jobs."reconcile-siblings".steps[] |
        select(.id == "aws-read") |
        [.with.repositories, .with."permission-actions",
          .with."permission-contents", .with."permission-metadata"]' \
        '["bicep-types-aws","read","read","read"]' \
        "AWS evidence token must be a repository-scoped read token"
    assert_yq "${CONTROLLER}" \
        '.jobs."reconcile-siblings".steps |
        map(select(.env.INPUT_OPERATION != null or
          .id == "aws-read" or .id == "bicep-state-token")) |
        all_c(.if | contains("ghcr-bicep == '\''true'\''"))' \
        "legacy plans must not collect or persist new Bicep evidence"
    assert_json "${CONTROLLER}" \
        '.jobs."reconcile-siblings".steps[] |
        select(.id == "bicep-state-token") |
        [.with.repositories, .with."permission-contents"]' \
        '["radius","write"]' \
        "only an explicit Radius token may persist Bicep evidence"
    assert_contains "${ROOT}/.github/scripts/collect-release-bicep.mjs" \
        'automation/bicep-release-state-' \
        "Bicep evidence must use a separate state ref"
    assert_not_contains "${ROOT}/.github/scripts/collect-release-bicep.mjs" \
        'automation/release-state-' \
        "Bicep persistence must not alter Deployment Engine state"
    assert_json "${CONTROLLER}" \
        '.jobs."reconcile-siblings".steps[] |
        select(.id == "aws-publication") |
        [.with."github-token", .env.AWS_DISPATCH_TOKEN,
          .env.BICEP_STATE_TOKEN]' \
        "[\"\${{ steps.aws-read.outputs.token }}\",\"\${{ steps.release-token.outputs.token }}\",\"\${{ steps.bicep-state-token.outputs.token }}\"]" \
        "AWS reads, dispatch and Radius marker use separate scoped clients"
    assert_json "${CONTROLLER}" \
        '.jobs."reconcile-siblings".steps[] |
        select(.id == "release-token") |
        [.with.repositories | contains("bicep-types-aws")]' \
        '[true]' \
        "existing sibling token must include the AWS dispatch repository"
    assert_json "${CONTROLLER}" \
        '.jobs."reconcile-siblings".steps |
        map(select(.env.INPUT_OPERATION != null) |
          .env.INPUT_OPERATION)' \
        '["read","select","authenticate","snapshot","persist"]' \
        "raw source/controller binding must precede evidence persistence"
    assert_json "${CONTROLLER}" \
        '.jobs."reconcile-siblings".steps[] |
        select(.env.INPUT_OPERATION == "snapshot") |
        .with."github-token"' \
        "\"\${{ steps.aws-read.outputs.token }}\"" \
        "original generation validation must retain read-only AWS authority"
}

# The Deployment Engine is reconciled by its own earlier job, so the sibling
# job's token and checkouts cover the rest of the shared list. Actions can't
# loop over `uses:` steps, so this keeps the two from drifting.
test_sibling_list_matches_reconcile_job() {
    local expected
    expected="$(jq -c 'map(select(. != "deployment-engine"))' \
        "${SCRIPT_DIR}/release-siblings.json")"
    assert_json "${CONTROLLER}" \
        '[.jobs."reconcile-siblings".steps[] | select(.id == "release-token") |
        .with.repositories | split("\n") | .[] | select(. != "")]' \
        "${expected}" \
        "the sibling write token must cover exactly the shared sibling list"
    assert_json "${CONTROLLER}" \
        '[.jobs."reconcile-siblings".steps[] |
        select(((.uses // "") | contains("actions/checkout")) and
            ((.with.repository // "") != "")) | .with.path]' \
        "${expected}" \
        "the sibling checkouts must cover exactly the shared sibling list"
}

# Runs the sibling reconcile step with a stub branch-and-tag writer that
# records its arguments, one line per repository, in $1. The remaining
# arguments are NAME=value settings for the step.
run_sibling_reconcile_step() {
    local record="$1" root script status=0
    shift

    script="$(yq -r '.jobs."reconcile-siblings".steps[] |
        select(.name == "Reconcile sibling release branches and tags") |
        .run' "${CONTROLLER}")"
    root="$(mktemp -d "${TMPDIR:-/tmp}/sibling-reconcile-test-XXXXXX")"
    mkdir -p "${root}/.github/scripts"
    cp "${SCRIPT_DIR}/release-version.sh" "${SCRIPT_DIR}/release-siblings.json" \
        "${root}/.github/scripts/"
    if [[ -v inventory_override ]]; then
        printf '%s\n' "${inventory_override}" >"${root}/.github/scripts/release-siblings.json"
    fi
    cat >"${root}/.github/scripts/release-create-tag-and-branch.sh" <<'EOF'
#!/bin/bash
set -euo pipefail
printf '%s\n' "$*" >>"${RECORD}"
EOF
    chmod +x "${root}/.github/scripts/release-create-tag-and-branch.sh"
    (
        cd "${root}" &&
            env RECORD="${record}" VERSION=0.64.0 RELEASE_BRANCH=release/0.64 \
                CHANNEL=0.64 PUBLISHED=false RECIPES_COMMIT= DASHBOARD_COMMIT= \
                BICEP_TYPES_AWS_COMMIT= "$@" \
                bash -euo pipefail -c "${script}" >/dev/null 2>&1
    ) || status=$?
    rm -rf "${root}"
    return "${status}"
}

test_sibling_reconcile_loop() {
    local record="${TMPDIR:-/tmp}/sibling-record-$$" commits status=0 inventory_override
    commits=(RECIPES_COMMIT=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
        DASHBOARD_COMMIT=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
        BICEP_TYPES_AWS_COMMIT=cccccccccccccccccccccccccccccccccccccccc)
    local expected="recipes 0.64.0 release/0.64 aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
dashboard 0.64.0 release/0.64 bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
bicep-types-aws 0.64.0 release/0.64 cccccccccccccccccccccccccccccccccccccccc"

    # The Deployment Engine is reconciled by an earlier job, never here, and
    # each sibling is written at its own frozen or verified commit.
    for channel in 0.64 0.63; do
        rm -f "${record}"
        run_sibling_reconcile_step "${record}" "${commits[@]}" \
            "CHANNEL=${channel}" || status=$?
        if ((status != 0)) || [[ "$(<"${record}")" != "${expected}" ]]; then
            fail_test "channel ${channel} must write recipes, dashboard and bicep-types-aws, each at its own commit, and never the Deployment Engine"
        else
            ((++PASS))
        fi
    done

    rm -f "${record}"
    run_sibling_reconcile_step "${record}" "${commits[@]}" PUBLISHED=true || status=$?
    if ((status != 0)) || [[ "$(<"${record}")" != "$(head -n 2 <<<"${expected}")" ]]; then
        fail_test "a published release must not write the AWS repository again"
    else
        ((++PASS))
    fi

    status=0
    rm -f "${record}"
    run_sibling_reconcile_step "${record}" RECIPES_COMMIT=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa \
        DASHBOARD_COMMIT=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb || status=$?
    if ((status == 0)); then
        fail_test "a missing verified AWS commit must stop the reconciliation"
    else
        ((++PASS))
    fi
    rm -f "${record}"

    for inventory_override in '[]' '["recipes"] {' '["recipes", ""]'; do
        if run_sibling_reconcile_step "${record}" "${commits[@]}" || [[ -e "${record}" ]]; then
            fail_test "invalid sibling inventory must stop reconciliation before the first write: ${inventory_override}"
        else
            ((++PASS))
        fi
        rm -f "${record}"
    done
}

# Runs the validate job's Deployment Engine tag step with a stub verifier and
# NAME=value settings that override a unified final's defaults. Sets
# de_tag_args to the verifier's arguments (empty if it never ran) and
# de_tag_output to the step's output.
run_de_tag_step() {
    local root script status=0

    script="$(yq -r '.jobs.validate.steps[] | select(.id == "de-tag") | .run' \
        "${CONTROLLER}")"
    root="$(mktemp -d "${TMPDIR:-/tmp}/de-tag-test-XXXXXX")"
    mkdir -p "${root}/.github/scripts"
    cat >"${root}/.github/scripts/verify-deployment-engine-tag.sh" <<'EOF'
#!/bin/bash
set -euo pipefail
printf '%s\n' "$*" >"${ARGS_FILE}"
echo "state=${STUB_STATE:-present}" >>"${GITHUB_OUTPUT}"
EOF
    de_tag_output="$(
        cd "${root}" &&
            env GITHUB_OUTPUT="${root}/outputs" ARGS_FILE="${root}/args" \
                VERSION=v0.64.0 RELEASE_TYPE=final RELEASE_CANDIDATE=v0.64.0-rc.2 \
                DE_PLANNED=true PUBLISHED=false PLAN_DE_COMMIT= RC_DE_COMMIT= \
                PUBLISHED_DE_COMMIT= GH_TOKEN=unused "$@" \
                bash -euo pipefail -c "${script}" 2>&1
    )" || status=$?
    de_tag_args="$(cat "${root}/args" 2>/dev/null || true)"
    rm -rf "${root}"
    return "${status}"
}

# A final ships the Deployment Engine commit that its last RC locked, never a
# newer branch commit, for a unified plan and for a legacy one.
test_deployment_engine_final_lock() {
    local plan="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    local locked="bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
    local newer="cccccccccccccccccccccccccccccccccccccccc"
    local de_tag_args de_tag_output

    expect_de_tag() {
        local message="$1" want_status="$2" want_args="$3" want_output="$4"
        local status=0
        shift 4

        run_de_tag_step "$@" || status=$?
        if { [[ "${want_status}" == pass ]] && ((status != 0)); } ||
            { [[ "${want_status}" == fail ]] && ((status == 0)); } ||
            [[ "${de_tag_args}" != "${want_args}" ]] ||
            [[ "${de_tag_output}" != *"${want_output}"* ]]; then
            fail_test "${message} (status ${status}, verifier args '${de_tag_args}'): ${de_tag_output}"
            return
        fi
        ((++PASS))
    }

    expect_de_tag "a unified final that freezes its last RC's lock must verify exactly that commit" \
        pass "--require-publisher --planned-commit ${plan} v0.64.0" "" \
        "PLAN_DE_COMMIT=${plan}" "RC_DE_COMMIT=${plan}"
    expect_de_tag "a unified final must not follow a Deployment Engine commit newer than its last RC's lock" \
        fail "" "A final releases the commit its last release candidate tested" \
        "PLAN_DE_COMMIT=${newer}" "RC_DE_COMMIT=${locked}"
    expect_de_tag "a unified final without a readable RC lock must stop" \
        fail "" "the release candidate lock has no commit" \
        "PLAN_DE_COMMIT=${plan}"
    expect_de_tag "a unified RC has no earlier lock to follow" \
        pass "--require-publisher --planned-commit ${plan} v0.64.0-rc.1" "" \
        RELEASE_TYPE=rc VERSION=v0.64.0-rc.1 RELEASE_CANDIDATE= "PLAN_DE_COMMIT=${plan}"
    expect_de_tag "a unified plan must freeze a full Deployment Engine commit" \
        fail "" "The release plan has no Deployment Engine commit" \
        PLAN_DE_COMMIT=main "RC_DE_COMMIT=${locked}"
    expect_de_tag "a published unified final must match the commit it published" \
        pass "--planned-commit ${plan} v0.64.0" "" \
        PUBLISHED=true "PLAN_DE_COMMIT=${plan}" "RC_DE_COMMIT=${plan}" \
        "PUBLISHED_DE_COMMIT=${plan}"
    expect_de_tag "a published unified final must not accept a different commit" \
        fail "" "differs from the published" \
        PUBLISHED=true "PLAN_DE_COMMIT=${plan}" "RC_DE_COMMIT=${plan}" \
        "PUBLISHED_DE_COMMIT=${newer}"
    expect_de_tag "a published unified release must not be missing its Deployment Engine tag" \
        fail "--planned-commit ${plan} v0.64.0" "tag v0.64.0 is missing" \
        PUBLISHED=true "PLAN_DE_COMMIT=${plan}" "RC_DE_COMMIT=${plan}" \
        "PUBLISHED_DE_COMMIT=${plan}" STUB_STATE=absent
    expect_de_tag "a legacy final must keep verifying the commit its last RC locked" \
        pass "--require-publisher --allow-absent v0.63.0-rc.3 v0.63.0 ${locked}" "" \
        DE_PLANNED=false VERSION=v0.63.0 RELEASE_CANDIDATE=v0.63.0-rc.3 \
        "RC_DE_COMMIT=${locked}"
    expect_de_tag "a legacy final without a readable RC lock must stop" \
        fail "" "the release candidate lock has no commit" \
        DE_PLANNED=false VERSION=v0.63.0 RELEASE_CANDIDATE=v0.63.0-rc.3
    expect_de_tag "a legacy RC must keep planning its tag at main" \
        pass "--require-publisher --allow-absent main v0.63.0-rc.4" "" \
        DE_PLANNED=false RELEASE_TYPE=rc VERSION=v0.63.0-rc.4
}

main() {
    command -v yq >/dev/null || {
        echo "yq is required" >&2
        exit 1
    }
    test_entry_triggers
    test_shared_controller_contract
    test_approval_gate_and_bindings
    test_frozen_output_contract
    test_frozen_source_bindings
    test_stage_order
    test_controller_checks_radius_pin
    test_release_build_contract
    test_deployment_engine_tag_automation
    test_resume_waits_for_running_tag_build
    test_identity_and_cleanup
    test_bicep_evidence_boundary
    test_sibling_list_matches_reconcile_job
    test_sibling_reconcile_loop
    test_deployment_engine_final_lock

    if ((FAIL > 0)); then
        echo "Release controller tests failed: ${PASS} passed, ${FAIL} failed"
        exit 1
    fi
    echo "Release controller tests passed (${PASS} tests)"
}

main "$@"
