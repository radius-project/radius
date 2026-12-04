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
readonly SCRIPT="${SCRIPT_DIR}/verify-deployment-engine-image.sh"
readonly DIGEST="sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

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

write_fake_docker() {
    mkdir -p "${TEST_ROOT}/bin"
    cat >"${TEST_ROOT}/bin/docker" <<EOF
#!/bin/bash
set -euo pipefail
mode="\${DE_IMAGE_MODE:-complete}"
case "\${mode}" in
    missing)
        echo "manifest unknown" >&2
        exit 1
        ;;
    registry-error)
        echo "unauthorized: authentication required" >&2
        exit 1
        ;;
esac
variant='{"os":"linux","architecture":"arm","variant":"v7"}'
ref="refs/tags/v0.61.0-rc.1"
revision="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
case "\${mode}" in
    bad-platforms) variant='{"os":"linux","architecture":"arm64"}' ;;
    wrong-ref) ref="refs/tags/v0.60.0" ;;
    wrong-revision) revision="bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" ;;
esac
source="https://github.com/radius-project/deployment-engine"
[[ "\${mode}" != "legacy-source" ]] || source="https://github.com/azure-octo/deployment-engine"
[[ "\${mode}" != "malformed-source" ]] || source="https://github.com//"
labels="{\"org.opencontainers.image.source\":\"\${source}\",\"org.opencontainers.image.ref\":\"\${ref}\",\"org.opencontainers.image.revision\":\"\${revision}\"}"
# Published Deployment Engine indexes carry BuildKit attestation manifests.
if [[ "\${mode}" == "missing-config" ]]; then
    filter='del(.image["linux/arm/v7"])'
else
    filter='.'
fi
jq "\${filter}" <<JSON
{"manifest":{"digest":"${DIGEST}","manifests":[
  {"platform":{"os":"linux","architecture":"amd64"}},
  {"platform":{"os":"linux","architecture":"arm64"}},
  {"platform":\${variant}},
  {"platform":{"os":"unknown","architecture":"unknown"}},
  {"platform":{"os":"unknown","architecture":"unknown"}}
]},"image":{
  "linux/amd64":{"config":{"Labels":\${labels}}},
  "linux/arm64":{"config":{"Labels":\${labels}}},
  "linux/arm/v7":{"config":{"Labels":\${labels}}},
  "unknown/unknown":{"config":{}}}}
JSON
EOF
    chmod +x "${TEST_ROOT}/bin/docker"
}

run_verifier() {
    local mode="$1"
    shift

    DE_IMAGE_MODE="${mode}" RELEASE_RETRY_ATTEMPTS=1 \
        RELEASE_RETRY_NO_SLEEP=true PATH="${TEST_ROOT}/bin:${PATH}" \
        bash "${VERIFIER_SCRIPT:-${SCRIPT}}" --tag 0.61.0-rc.1 \
        --signed-tag v0.61.0-rc.1 \
        --source-commit aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa \
        --output "${TEST_ROOT}/image.json" "$@"
}

test_frozen_output_contract() {
    local controller="${TEST_ROOT}/controller"
    local frozen_targets="${TEST_ROOT}/approved-targets.json"
    local current_targets="${controller}/.github/release-parity/targets.json"
    local verifier="${controller}/.github/scripts/verify-deployment-engine-image.sh"

    mkdir -p "$(dirname "${current_targets}")" "$(dirname "${verifier}")"
    cp "${SCRIPT}" "${verifier}"
    cp "${SCRIPT_DIR}/../release-parity/targets.json" "${frozen_targets}"
    cp "${frozen_targets}" "${current_targets}"
    if ! VERIFIER_SCRIPT="${verifier}" \
        GORELEASER_PARITY_TARGETS="${frozen_targets}" \
        run_verifier complete --expected-digest "${DIGEST}" >/dev/null; then
        fail_test "approved output contract was rejected before resume"
        return
    fi
    jq '(.images[] | select(.name == "deployment-engine")).requiredPlatforms =
        ["linux/amd64", "linux/arm64"]' \
        "${frozen_targets}" >"${current_targets}"
    if ! VERIFIER_SCRIPT="${verifier}" \
        GORELEASER_PARITY_TARGETS="${frozen_targets}" \
        run_verifier complete --expected-digest "${DIGEST}" >/dev/null; then
        fail_test "new controller defaults changed the approved output contract"
        return
    fi
    if VERIFIER_SCRIPT="${verifier}" \
        GORELEASER_PARITY_TARGETS="${current_targets}" \
        run_verifier complete >/dev/null 2>&1; then
        fail_test "fixture did not distinguish current and approved targets"
        return
    fi
    ((++PASS))
}

test_invalid_output_contract() {
    local targets="${TEST_ROOT}/invalid-targets.json"
    local contract

    for contract in \
        '{"images":[]}' \
        '{"images":[{"name":"deployment-engine","requiredPlatforms":[]}]}' \
        '{"images":[{"name":"deployment-engine","requiredPlatforms":["linux/amd64","linux/amd64"]}]}'; do
        printf '%s\n' "${contract}" >"${targets}"
        if GORELEASER_PARITY_TARGETS="${targets}" \
            run_verifier missing --allow-absent \
            --state-output "${TEST_ROOT}/invalid-state.txt" >/dev/null 2>&1; then
            fail_test "invalid output contract was treated as an absent image"
            return
        fi
    done
    ((++PASS))
}

test_rejects_label_mismatches() {
    local mode

    for mode in wrong-ref wrong-revision legacy-source malformed-source; do
        if run_verifier "${mode}" >/dev/null 2>&1; then
            fail_test "${mode} Deployment Engine image was accepted"
            return
        fi
    done
    ((++PASS))
}

test_reports_stale_image() {
    local mode state outputs

    for mode in wrong-ref wrong-revision bad-platforms missing-config; do
        state="${TEST_ROOT}/${mode}-state.txt"
        outputs="${TEST_ROOT}/${mode}-outputs.txt"
        : >"${outputs}"
        if ! GITHUB_OUTPUT="${outputs}" run_verifier "${mode}" \
            --allow-absent --allow-stale --state-output "${state}" \
            >/dev/null; then
            fail_test "${mode} Deployment Engine image was not reported as stale"
            return
        fi
        if [[ "$(<"${state}")" != "stale" ||
        "$(<"${outputs}")" != "state=stale" ]]; then
            fail_test "${mode} image recorded more than the stale state"
            return
        fi
    done
    ((++PASS))
}

test_registry_error_is_not_stale() {
    if run_verifier registry-error --allow-absent --allow-stale \
        --state-output "${TEST_ROOT}/registry-error-state.txt" \
        >/dev/null 2>&1; then
        fail_test "registry error was treated as an absent or stale image"
        return
    fi
    ((++PASS))
}

test_stale_mode_requires_safe_options() {
    if run_verifier wrong-ref --allow-stale >/dev/null 2>&1; then
        fail_test "--allow-stale ran without a state output"
        return
    fi
    if run_verifier wrong-ref --allow-stale \
        --state-output "${TEST_ROOT}/digest-state.txt" \
        --expected-digest "${DIGEST}" >/dev/null 2>&1; then
        fail_test "--allow-stale accepted a locked digest"
        return
    fi
    ((++PASS))
}

main() {
    local state

    TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/de-image-test-XXXXXX")"
    state="${TEST_ROOT}/state.txt"
    write_fake_docker
    if ! run_verifier complete --expected-digest "${DIGEST}" >/dev/null; then
        fail_test "valid Deployment Engine image was rejected"
    elif [[ "$(jq -r .digest "${TEST_ROOT}/image.json")" != "${DIGEST}" ]]; then
        fail_test "verified image digest was not recorded"
    else
        ((++PASS))
    fi

    test_frozen_output_contract
    test_invalid_output_contract

    if ! run_verifier missing --allow-absent --state-output "${state}" \
        >/dev/null; then
        fail_test "confirmed missing image was not accepted in preflight"
    elif [[ "$(<"${state}")" != "absent" ]]; then
        fail_test "missing image state was not recorded"
    else
        ((++PASS))
    fi

    if run_verifier complete --expected-digest \
        "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" \
        >/dev/null 2>&1; then
        fail_test "moved Deployment Engine image was accepted"
    else
        ((++PASS))
    fi

    if run_verifier bad-platforms >/dev/null 2>&1; then
        fail_test "wrong Deployment Engine platform set was accepted"
    else
        ((++PASS))
    fi

    test_rejects_label_mismatches
    if run_verifier missing-config >"${TEST_ROOT}/missing-config.log" 2>&1 ||
        ! grep -Fq 'missing or unexpected platform configs' "${TEST_ROOT}/missing-config.log"; then
        fail_test "missing platform configuration was not rejected by the config check"
    else
        ((++PASS))
    fi
    PUBLISHED_DE_DIGEST="${DIGEST}" run_verifier legacy-source \
        --expected-digest "${DIGEST}" >/dev/null ||
        fail_test "rejected the authenticated historical digest"
    PUBLISHED_DE_DIGEST="${DIGEST}" run_verifier malformed-source \
        --expected-digest "${DIGEST}" >/dev/null ||
        fail_test "rejected the authenticated historical malformed source"
    test_reports_stale_image
    test_registry_error_is_not_stale
    test_stale_mode_requires_safe_options

    if ((FAIL > 0)); then
        echo "Deployment Engine image tests failed: ${PASS} passed, ${FAIL} failed"
        exit 1
    fi
    echo "Deployment Engine image tests passed (${PASS} tests)"
}

main "$@"
