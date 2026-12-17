#!/usr/bin/env bash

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
GENERATE_SCRIPT="${SCRIPT_DIR}/radius-generate.sh"
PLUGIN_YAML="${SCRIPT_DIR}/plugin.yaml"
DOCKERFILE="${SCRIPT_DIR}/Dockerfile"

TEST_ROOT="$(mktemp -d)"
trap 'chmod -R u+w "${TEST_ROOT}"; rm -rf "${TEST_ROOT}"' EXIT

PASS_COUNT=0

pass() {
    PASS_COUNT=$((PASS_COUNT + 1))
    echo "PASS: $1"
}

fail() {
    echo "FAIL: $*" >&2
    exit 1
}

assert_eq() {
    local expected="$1"
    local actual="$2"
    local msg="$3"
    if [[ "${expected}" != "${actual}" ]]; then
        echo "Assertion failed: ${msg}" >&2
        echo "--- Expected ---" >&2
        printf '%s\n' "${expected}" >&2
        echo "--- Actual ---" >&2
        printf '%s\n' "${actual}" >&2
        exit 1
    fi
}

assert_contains() {
    local haystack="$1"
    local needle="$2"
    local msg="$3"
    if [[ "${haystack}" != *"${needle}"* ]]; then
        echo "Assertion failed: ${msg}" >&2
        echo "Expected output to contain: ${needle}" >&2
        echo "Actual output: ${haystack}" >&2
        exit 1
    fi
}

# Create a deterministic fake 'rad' CLI that validates 'bicep generate-kubernetes-manifest'
# arguments and outputs a DeploymentTemplate manifest matching real 'rad' output.
MOCK_BIN_DIR="${TEST_ROOT}/bin"
mkdir -p "${MOCK_BIN_DIR}"
MOCK_RAD="${MOCK_BIN_DIR}/rad"

cat >"${MOCK_RAD}" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail

if [[ "${1:-}" != "bicep" || "${2:-}" != "generate-kubernetes-manifest" ]]; then
    echo "unexpected command: $*" >&2
    exit 1
fi
shift 2

if [[ "${VERIFY_CACHE:-}" == "true" ]]; then
    [[ -f "${HOME}/.bicep/ready" && -f "${HOME}/.rad/ready" ]] || {
        echo "compiler reached an incomplete cache" >&2
        exit 1
    }
    printf '%s\n' "${HOME}" >"${CACHE_HOME_LOG}"
fi

bicep_file="${1:-}"
if [[ -z "${bicep_file}" || ! -f "${bicep_file}" ]]; then
    echo "bicep file missing: ${bicep_file}" >&2
    exit 1
fi
shift

# Verify bicepconfig.json is discoverable in the template directory or an ancestor.
check_dir="$(cd "$(dirname "${bicep_file}")" && pwd)"
found_config="false"
while true; do
    if [[ -f "${check_dir}/bicepconfig.json" ]]; then
        found_config="true"
        break
    fi
    if [[ "${check_dir}" == "/" ]]; then
        break
    fi
    check_dir="$(dirname "${check_dir}")"
done
if [[ "${found_config}" != "true" ]]; then
    echo "bicepconfig.json not found in ancestors of ${bicep_file}" >&2
    exit 1
fi

dest=""
resource_group=""
name=""
source_revision=""
param_arg=""

while [[ "$#" -gt 0 ]]; do
    case "$1" in
    -d | --destination-file)
        dest="$2"
        shift 2
        ;;
    -g | --group)
        resource_group="$2"
        shift 2
        ;;
    --name)
        name="$2"
        shift 2
        ;;
    --source-revision)
        source_revision="$2"
        shift 2
        ;;
    -p | --parameters)
        param_arg="$2"
        shift 2
        ;;
    *)
        echo "unknown flag: $1" >&2
        exit 1
        ;;
    esac
done

if [[ "${dest}" != "-" ]]; then
    echo "expected --destination-file -, got '${dest}'" >&2
    exit 1
fi

if [[ -z "${name}" ]]; then
    name="$(basename "${bicep_file}")"
fi

param_file=""
if [[ -n "${param_arg}" ]]; then
    param_file="${param_arg#@}"
    if [[ ! -f "${param_file}" ]]; then
        echo "parameter file does not exist: ${param_file}" >&2
        exit 1
    fi
fi

if [[ -f "${bicep_file}" ]] && grep -q "FAIL_COMPILATION" "${bicep_file}"; then
    echo "simulated bicep compilation failure for ${bicep_file}" >&2
    exit 1
fi

printf 'apiVersion: radapp.io/v1alpha3\n'
printf 'kind: DeploymentTemplate\n'
printf 'metadata:\n'
if [[ -n "${source_revision}" ]]; then
    printf '  annotations:\n'
    printf '    radapp.io/source-revision: %s\n' "${source_revision}"
fi
printf '  name: %s\n' "${name}"
printf 'spec:\n'
if [[ -n "${param_file}" ]]; then
    printf '  parameters:\n'
    printf '    fromFile: %s\n' "${param_file}"
fi
printf '  providerConfig:\n'
printf '    deployments:\n'
printf '      type: Radius.Resources\n'
printf '      value:\n'
printf '        scope: /planes/radius/local/resourceGroups/%s\n' "${resource_group}"
printf '    radius:\n'
printf '      type: Radius\n'
printf '      value:\n'
printf '        scope: /planes/radius/local/resourceGroups/%s\n' "${resource_group}"
printf '  template: |-\n'
printf '    {\n'
printf '      "source": "%s"\n' "${bicep_file}"
printf '    }\n'
EOF
chmod +x "${MOCK_RAD}"

# ---------------------------------------------------------------------------
# Test 1: Validate plugin.yaml and Dockerfile contracts
# ---------------------------------------------------------------------------
test_static_manifests() {
    grep -Fq 'apiVersion: argoproj.io/v1alpha1' "${PLUGIN_YAML}" || fail "plugin.yaml missing apiVersion"
    grep -Fq 'kind: ConfigManagementPlugin' "${PLUGIN_YAML}" || fail "plugin.yaml missing kind"
    grep -Fq 'name: radius-bicep' "${PLUGIN_YAML}" || fail "plugin.yaml missing radius-bicep name"
    [[ "$(yq '.spec.discover' "${PLUGIN_YAML}")" == "null" ]] || fail "plugin.yaml must not define discover; a named plugin must still run after the last .bicep file is removed"
    grep -Fq -- '- radius-generate.sh' "${PLUGIN_YAML}" || fail "plugin.yaml missing radius-generate.sh command"
    for param in resourceGroup bicepFiles; do
        grep -Fq "name: ${param}" "${PLUGIN_YAML}" || fail "plugin.yaml missing parameter ${param}"
    done
    if grep -Eq 'name: (parametersFile|azureScope|awsScope)' "${PLUGIN_YAML}"; then
        fail "plugin.yaml must only expose resourceGroup and bicepFiles"
    fi

    grep -Fq 'USER 999' "${DOCKERFILE}" || fail "Dockerfile must run as non-root uid 999"
    grep -Fq '/home/argocd/cmp-server/config/plugin.yaml' "${DOCKERFILE}" || fail "Dockerfile must install plugin.yaml"
    grep -Fq '/usr/local/bin/radius-generate.sh' "${DOCKERFILE}" || fail "Dockerfile must install radius-generate.sh"
    grep -Fq 'ENTRYPOINT ["/var/run/argocd/argocd-cmp-server"]' "${DOCKERFILE}" || fail "Dockerfile must set ENTRYPOINT to /var/run/argocd/argocd-cmp-server"
    grep -Fq 'rad bicep generate-kubernetes-manifest /tmp/prefetch/main.bicep' "${DOCKERFILE}" || fail "Dockerfile must pre-fetch Bicep extensions"
    grep -Fq 'rm -rf /tmp/prefetch' "${DOCKERFILE}" || fail "Dockerfile must clean up /tmp/prefetch for read-only rootfs"
    pass "plugin.yaml and Dockerfile contracts"
}

# ---------------------------------------------------------------------------
# Test 2: Single-file golden DeploymentTemplate output
# ---------------------------------------------------------------------------
test_single_file_golden() {
    local workdir="${TEST_ROOT}/single-golden"
    mkdir -p "${workdir}"
    printf 'extension radius\n' >"${workdir}/app.bicep"

    local actual
    actual="$(
        cd "${workdir}" &&
            env -i PATH="${PATH}" \
                RAD_BIN="${MOCK_RAD}" \
                ARGOCD_APP_NAME="argocd_payments-app" \
                ARGOCD_APP_NAMESPACE="argocd" \
                ARGOCD_APP_REVISION="9f8e7d6c5b4a" \
                "${GENERATE_SCRIPT}"
    )"

    local expected
    expected="$(cat <<'EXPECTED'
apiVersion: radapp.io/v1alpha3
kind: DeploymentTemplate
metadata:
  annotations:
    radapp.io/source-revision: 9f8e7d6c5b4a
  name: argocd-payments-app
spec:
  providerConfig:
    deployments:
      type: Radius.Resources
      value:
        scope: /planes/radius/local/resourceGroups/default
    radius:
      type: Radius
      value:
        scope: /planes/radius/local/resourceGroups/default
  template: |-
    {
      "source": "app.bicep"
    }
EXPECTED
)"
    assert_eq "${expected}" "${actual}" "single-file golden DeploymentTemplate YAML"
    [[ ! -f "${workdir}/bicepconfig.json" ]] || fail "temporary fallback bicepconfig.json was not cleaned up"

    local actual_explicit_single
    actual_explicit_single="$(
        cd "${workdir}" &&
            env -i PATH="${PATH}" \
                RAD_BIN="${MOCK_RAD}" \
                ARGOCD_APP_NAME="argocd_payments-app" \
                ARGOCD_APP_NAMESPACE="argocd" \
                ARGOCD_APP_REVISION="9f8e7d6c5b4a" \
                PARAM_BICEPFILES="app.bicep" \
                "${GENERATE_SCRIPT}"
    )"
    assert_eq "${expected}" "${actual_explicit_single}" "single-file PARAM_BICEPFILES uses ARGOCD_APP_NAME and omits sync-wave"
    pass "single-file golden DeploymentTemplate output"
}

test_application_identity() {
    local workdir="${TEST_ROOT}/app-identity"
    mkdir -p "${workdir}"
    printf 'extension radius\n' >"${workdir}/app.bicep"

    local identity out
    for identity in payments:payments team-a_payments:team-a-payments; do
        out="$(
            cd "${workdir}" &&
                env -i PATH="${PATH}" RAD_BIN="${MOCK_RAD}" \
                    ARGOCD_APP_NAME="${identity%%:*}" \
                    ARGOCD_APP_NAMESPACE="workloads" \
                    "${GENERATE_SCRIPT}"
        )"
        assert_eq "${identity#*:}" "$(printf '%s\n' "${out}" |
            yq -r '.metadata.name')" \
            "Application identity must not depend on destination namespace"
    done
    pass "Application and destination namespaces may differ"
}

test_nested_inputs() {
    local workdir="${TEST_ROOT}/nested"
    mkdir -p "${workdir}/infra" "${workdir}/app"
    printf 'extension radius\n' >"${workdir}/infra/env.bicep"
    printf 'extension radius\n' >"${workdir}/app/main.bicep"

    local out
    out="$(
        cd "${workdir}" &&
            env -i PATH="${PATH}" RAD_BIN="${MOCK_RAD}" \
                PARAM_BICEPFILES="infra/env.bicep,app/main.bicep" \
                "${GENERATE_SCRIPT}"
    )"
    assert_contains "${out}" "  name: env.bicep" "nested environment input"
    assert_contains "${out}" "  name: main.bicep" "nested application input"
    pass "rendering with only nested Bicep inputs"
}

wait_for_file() {
    local i
    for ((i = 0; i < 100; i++)); do
        if [[ -f "$1" ]]; then
            return
        fi
        sleep 0.05
    done
    fail "timed out waiting for $1"
}

test_cache_initialization() {
    local workdir="${TEST_ROOT}/cache"
    mkdir -p "${workdir}/home/.bicep" "${workdir}/home/.rad" \
        "${workdir}/tmp" "${workdir}/bin"
    touch "${workdir}/home/.bicep/ready" "${workdir}/home/.rad/ready"
    printf 'extension radius\n' >"${workdir}/app.bicep"
    cp "${SCRIPT_DIR}/prefetch/bicepconfig.json" \
        "${workdir}/bicepconfig.json"
    chmod a-w "${workdir}/home/.bicep"
    [[ ! -w "${workdir}/home/.bicep" ]] ||
        fail "read-only cache tests must run as an unprivileged user"

    cat >"${workdir}/bin/cp" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$2" == "${HOME}/.bicep" ]]; then
    mkdir -p "$3"
    printf '%s\n' "$3" >"${CACHE_COPY_LOG}"
    case "${CACHE_COPY_MODE:-}" in
    block)
        touch "${CACHE_CONTROL}/started"
        for ((i = 0; i < 100; i++)); do
            [[ ! -f "${CACHE_CONTROL}/release" ]] || break
            sleep 0.05
        done
        [[ -f "${CACHE_CONTROL}/release" ]] || exit 1
        ;;
    interrupt)
        kill -TERM "$$"
        ;;
    esac
    # Copy contents after creating the destination, like a partially completed cp.
    /bin/cp -R "$2/." "$3"
else
    /bin/cp "$@"
fi
EOF
    chmod +x "${workdir}/bin/cp"

    (
        cd "${workdir}"
        env -i PATH="${workdir}/bin:${PATH}" RAD_BIN="${MOCK_RAD}" \
            HOME="${workdir}/home" TMPDIR="${workdir}/tmp" \
            VERIFY_CACHE=true CACHE_HOME_LOG="${workdir}/first-home" \
            CACHE_COPY_LOG="${workdir}/first-copy" \
            CACHE_COPY_MODE=block CACHE_CONTROL="${workdir}" \
            "${GENERATE_SCRIPT}" >"${workdir}/first.yaml"
    ) &
    local first_pid=$!
    wait_for_file "${workdir}/started"

    (
        cd "${workdir}"
        env -i PATH="${workdir}/bin:${PATH}" RAD_BIN="${MOCK_RAD}" \
            HOME="${workdir}/home" TMPDIR="${workdir}/tmp" \
            VERIFY_CACHE=true CACHE_HOME_LOG="${workdir}/second-home" \
            CACHE_COPY_LOG="${workdir}/second-copy" \
            "${GENERATE_SCRIPT}" >"${workdir}/second.yaml"
    )
    [[ ! -f "${workdir}/first-home" ]] ||
        fail "first compiler ran before cache initialization completed"
    touch "${workdir}/release"
    wait "${first_pid}"
    [[ "$(cat "${workdir}/first-home")" != "$(cat "${workdir}/second-home")" ]] ||
        fail "concurrent renders shared a writable home"
    [[ ! -d "$(cat "${workdir}/first-home")" &&
        ! -d "$(cat "${workdir}/second-home")" ]] ||
        fail "per-render caches were not cleaned up"
    assert_eq "$(cat "${workdir}/first.yaml")" \
        "$(cat "${workdir}/second.yaml")" "concurrent render output"

    if (
        cd "${workdir}"
        env -i PATH="${workdir}/bin:${PATH}" RAD_BIN="${MOCK_RAD}" \
            HOME="${workdir}/home" TMPDIR="${workdir}/tmp" \
            VERIFY_CACHE=true CACHE_HOME_LOG="${workdir}/interrupted-home" \
            CACHE_COPY_LOG="${workdir}/interrupted-copy" \
            CACHE_COPY_MODE=interrupt \
            "${GENERATE_SCRIPT}" >"${workdir}/interrupted.yaml" \
            2>"${workdir}/interrupted.stderr"
    ); then
        fail "interrupted copy unexpectedly succeeded"
    fi
    [[ ! -s "${workdir}/interrupted.yaml" &&
        ! -f "${workdir}/interrupted-home" ]] ||
        fail "interrupted initialization reached the compiler"
    [[ ! -d "$(dirname "$(cat "${workdir}/interrupted-copy")")" ]] ||
        fail "interrupted initialization left a partial cache"
    (
        cd "${workdir}"
        env -i PATH="${workdir}/bin:${PATH}" RAD_BIN="${MOCK_RAD}" \
            HOME="${workdir}/home" TMPDIR="${workdir}/tmp" \
            VERIFY_CACHE=true CACHE_HOME_LOG="${workdir}/retry-home" \
            CACHE_COPY_LOG="${workdir}/retry-copy" \
            "${GENERATE_SCRIPT}" >"${workdir}/retry.yaml"
    )
    assert_eq "$(cat "${workdir}/first.yaml")" \
        "$(cat "${workdir}/retry.yaml")" "render after interrupted initialization"
    pass "concurrent and interrupted cache initialization"
}

# ---------------------------------------------------------------------------
# Test 3: Parameter file auto-detection (.parameters.json and .bicepparam)
# ---------------------------------------------------------------------------
test_parameter_matching() {
    local workdir="${TEST_ROOT}/params"
    mkdir -p "${workdir}"
    printf 'extension radius\n' >"${workdir}/service.bicep"
    printf 'using '\''service.bicep'\''\n' >"${workdir}/service.bicepparam"

    local out_bicepparam
    out_bicepparam="$(
        cd "${workdir}" &&
            env -i PATH="${PATH}" \
                RAD_BIN="${MOCK_RAD}" \
                PARAM_RESOURCEGROUP="prod-rg" \
                "${GENERATE_SCRIPT}"
    )"
    assert_contains "${out_bicepparam}" "fromFile: service.bicepparam" "auto-detected .bicepparam"
    assert_contains "${out_bicepparam}" "scope: /planes/radius/local/resourceGroups/prod-rg" "custom resourceGroup"

    # When <stem>.parameters.json is also present, it takes precedence over <stem>.bicepparam.
    printf '{}\n' >"${workdir}/service.parameters.json"
    local out_json
    out_json="$(
        cd "${workdir}" &&
            env -i PATH="${PATH}" \
                RAD_BIN="${MOCK_RAD}" \
                "${GENERATE_SCRIPT}"
    )"
    assert_contains "${out_json}" "fromFile: service.parameters.json" "auto-detected .parameters.json precedence"
    pass "parameter file auto-detection (.bicepparam and .parameters.json)"
}

# ---------------------------------------------------------------------------
# Test 4: Ordered multi-file bicepFiles with sync-wave annotations
# ---------------------------------------------------------------------------
test_multi_file_sync_waves() {
    local workdir="${TEST_ROOT}/multi"
    mkdir -p "${workdir}/infra"
    printf 'extension radius\n' >"${workdir}/infra/env.bicep"
    printf 'extension radius\n' >"${workdir}/database.bicep"
    printf 'extension radius\n' >"${workdir}/frontend.bicep"
    printf 'using '\''frontend.bicep'\''\n' >"${workdir}/frontend.bicepparam"

    # Test with source-revision set (metadata.annotations already exists).
    local out_with_rev
    out_with_rev="$(
        cd "${workdir}" &&
            env -i PATH="${PATH}" \
                RAD_BIN="${MOCK_RAD}" \
                ARGOCD_APP_NAME="multi-app" \
                ARGOCD_APP_REVISION="rev-42" \
                PARAM_BICEPFILES="infra/env.bicep, database.bicep, frontend.bicep" \
                "${GENERATE_SCRIPT}"
    )"

    local expected_with_rev
    expected_with_rev="$(cat <<'EXPECTED'
apiVersion: radapp.io/v1alpha3
kind: DeploymentTemplate
metadata:
  annotations:
    argocd.argoproj.io/sync-wave: "0"
    radapp.io/source-revision: rev-42
  name: env.bicep
spec:
  providerConfig:
    deployments:
      type: Radius.Resources
      value:
        scope: /planes/radius/local/resourceGroups/default
    radius:
      type: Radius
      value:
        scope: /planes/radius/local/resourceGroups/default
  template: |-
    {
      "source": "infra/env.bicep"
    }
---
apiVersion: radapp.io/v1alpha3
kind: DeploymentTemplate
metadata:
  annotations:
    argocd.argoproj.io/sync-wave: "1"
    radapp.io/source-revision: rev-42
  name: database.bicep
spec:
  providerConfig:
    deployments:
      type: Radius.Resources
      value:
        scope: /planes/radius/local/resourceGroups/default
    radius:
      type: Radius
      value:
        scope: /planes/radius/local/resourceGroups/default
  template: |-
    {
      "source": "database.bicep"
    }
---
apiVersion: radapp.io/v1alpha3
kind: DeploymentTemplate
metadata:
  annotations:
    argocd.argoproj.io/sync-wave: "2"
    radapp.io/source-revision: rev-42
  name: frontend.bicep
spec:
  parameters:
    fromFile: frontend.bicepparam
  providerConfig:
    deployments:
      type: Radius.Resources
      value:
        scope: /planes/radius/local/resourceGroups/default
    radius:
      type: Radius
      value:
        scope: /planes/radius/local/resourceGroups/default
  template: |-
    {
      "source": "frontend.bicep"
    }
EXPECTED
)"
    assert_eq "${expected_with_rev}" "${out_with_rev}" "multi-file sync waves with source-revision"

    # Test without source-revision (metadata.annotations created by inject_sync_wave).
    local out_without_rev
    out_without_rev="$(
        cd "${workdir}" &&
            env -i PATH="${PATH}" \
                RAD_BIN="${MOCK_RAD}" \
                ARGOCD_ENV_PARAM_BICEPFILES=$'infra/env.bicep\ndatabase.bicep' \
                "${GENERATE_SCRIPT}"
    )"
    assert_contains "${out_without_rev}" $'metadata:\n  annotations:\n    argocd.argoproj.io/sync-wave: "0"\n  name: env.bicep' "sync-wave 0 without source-revision"
    assert_contains "${out_without_rev}" $'metadata:\n  annotations:\n    argocd.argoproj.io/sync-wave: "1"\n  name: database.bicep' "sync-wave 1 without source-revision"
    pass "multi-file bicepFiles ordering and sync-wave annotations"
}

# ---------------------------------------------------------------------------
# Removing the last .bicep file renders nothing so Argo CD prunes the application
# ---------------------------------------------------------------------------
test_empty_render() {
    local workdir="${TEST_ROOT}/removed"
    local stdout_file="${TEST_ROOT}/removed.stdout"
    local stderr_file="${TEST_ROOT}/removed.stderr"
    mkdir -p "${workdir}/docs"
    printf '{}\n' >"${workdir}/bicepconfig.json"
    printf '{}\n' >"${workdir}/app.parameters.json"
    printf 'readme\n' >"${workdir}/docs/README.md"
    (cd "${workdir}" && env -i PATH="${PATH}" RAD_BIN="${MOCK_RAD}" ARGOCD_APP_NAME="argocd_example" PARAM_RESOURCEGROUP="prod-rg" "${GENERATE_SCRIPT}" >"${stdout_file}" 2>"${stderr_file}") ||
        fail "expected success when no .bicep files remain"
    [[ ! -s "${stdout_file}" ]] || fail "stdout must be empty when no .bicep files remain"
    assert_contains "$(cat "${stderr_file}")" "rendering no manifests" "notice when no .bicep files remain"
    pass "empty render when no .bicep files remain"
}

# ---------------------------------------------------------------------------
# Test 5: Error handling (clear stderr messages, non-zero exit, empty stdout)
# ---------------------------------------------------------------------------
test_error_handling() {
    local stdout_file="${TEST_ROOT}/stdout"
    local stderr_file="${TEST_ROOT}/stderr"

    # 5a. Multiple .bicep files without bicepFiles parameter
    local multi_err_dir="${TEST_ROOT}/multi-err"
    mkdir -p "${multi_err_dir}"
    printf 'extension radius\n' >"${multi_err_dir}/a.bicep"
    printf 'extension radius\n' >"${multi_err_dir}/b.bicep"
    if (cd "${multi_err_dir}" && env -i PATH="${PATH}" RAD_BIN="${MOCK_RAD}" "${GENERATE_SCRIPT}" >"${stdout_file}" 2>"${stderr_file}"); then
        fail "expected failure when multiple .bicep files exist without bicepFiles"
    fi
    [[ ! -s "${stdout_file}" ]] || fail "stdout must be empty on error (5a)"
    assert_contains "$(cat "${stderr_file}")" "specify the 'bicepFiles' plugin parameter" "error message for multiple files without bicepFiles"

    # 5b. Non-existent file in bicepFiles
    if (cd "${multi_err_dir}" && env -i PATH="${PATH}" RAD_BIN="${MOCK_RAD}" PARAM_BICEPFILES="a.bicep,missing.bicep" "${GENERATE_SCRIPT}" >"${stdout_file}" 2>"${stderr_file}"); then
        fail "expected failure when bicepFiles references a missing file"
    fi
    [[ ! -s "${stdout_file}" ]] || fail "stdout must be empty on error (5b)"
    assert_contains "$(cat "${stderr_file}")" "bicep file 'missing.bicep' listed in bicepFiles does not exist" "error message for missing bicepFiles entry"

    # 5c. Missing rad binary
    if (cd "${multi_err_dir}" && env -i PATH="${PATH}" RAD_BIN="/nonexistent/rad" PARAM_BICEPFILES="a.bicep" "${GENERATE_SCRIPT}" >"${stdout_file}" 2>"${stderr_file}"); then
        fail "expected failure when rad binary is missing"
    fi
    [[ ! -s "${stdout_file}" ]] || fail "stdout must be empty on error (5c)"
    assert_contains "$(cat "${stderr_file}")" "binary not found in PATH" "error message for missing rad binary"

    # 5d. Duplicate basenames in bicepFiles (e.g. infra/main.bicep and app/main.bicep)
    mkdir -p "${multi_err_dir}/infra" "${multi_err_dir}/app"
    printf 'extension radius\n' >"${multi_err_dir}/infra/main.bicep"
    printf 'extension radius\n' >"${multi_err_dir}/app/main.bicep"
    if (cd "${multi_err_dir}" && env -i PATH="${PATH}" RAD_BIN="${MOCK_RAD}" PARAM_BICEPFILES="infra/main.bicep,app/main.bicep" "${GENERATE_SCRIPT}" >"${stdout_file}" 2>"${stderr_file}"); then
        fail "expected failure when bicepFiles has duplicate basenames"
    fi
    [[ ! -s "${stdout_file}" ]] || fail "stdout must be empty on error (5d)"
    assert_contains "$(cat "${stderr_file}")" "produce duplicate DeploymentTemplate name 'main.bicep'" "error message for duplicate basenames in bicepFiles"

    # 5e. Failure on a later file in multi-file compilation must leave stdout completely empty
    printf 'extension radius\n// FAIL_COMPILATION\n' >"${multi_err_dir}/broken.bicep"
    if (cd "${multi_err_dir}" && env -i PATH="${PATH}" RAD_BIN="${MOCK_RAD}" PARAM_BICEPFILES="a.bicep,broken.bicep" "${GENERATE_SCRIPT}" >"${stdout_file}" 2>"${stderr_file}"); then
        fail "expected failure when second file in bicepFiles fails compilation"
    fi
    [[ ! -s "${stdout_file}" ]] || fail "stdout must be empty when later file fails compilation (5e)"
    assert_contains "$(cat "${stderr_file}")" "simulated bicep compilation failure for broken.bicep" "error message for failed second file"

    # 5f. .bicep files only in subfolders without bicepFiles must not render empty and prune the app
    local nested_only_dir="${TEST_ROOT}/nested-only"
    mkdir -p "${nested_only_dir}/app"
    printf 'extension radius\n' >"${nested_only_dir}/app/app.bicep"
    if (cd "${nested_only_dir}" && env -i PATH="${PATH}" RAD_BIN="${MOCK_RAD}" "${GENERATE_SCRIPT}" >"${stdout_file}" 2>"${stderr_file}"); then
        fail "expected failure when .bicep files exist only in subfolders without bicepFiles"
    fi
    [[ ! -s "${stdout_file}" ]] || fail "stdout must be empty on error (5f)"
    assert_contains "$(cat "${stderr_file}")" "subfolders contain .bicep files" "error message for nested-only .bicep files"

    # 5g. A failed .bicep search must not render empty and prune the app
    local find_fail_dir="${TEST_ROOT}/find-fail"
    local real_find
    real_find="$(command -v find)"
    mkdir -p "${find_fail_dir}/bin"
    cat >"${find_fail_dir}/bin/find" <<EOF
#!/usr/bin/env bash
if [[ "\${FAIL_FIND}" == "all" || ( "\${FAIL_FIND}" == "recursive" && "\$*" != *-maxdepth* ) ]]; then
    echo "find: simulated permission denied" >&2
    exit 1
fi
exec "${real_find}" "\$@"
EOF
    chmod +x "${find_fail_dir}/bin/find"
    local mode
    for mode in all recursive; do
        if (cd "${find_fail_dir}" && env -i PATH="${find_fail_dir}/bin:${PATH}" RAD_BIN="${MOCK_RAD}" FAIL_FIND="${mode}" "${GENERATE_SCRIPT}" >"${stdout_file}" 2>"${stderr_file}"); then
            fail "expected failure when the ${mode} .bicep search fails"
        fi
        [[ ! -s "${stdout_file}" ]] || fail "stdout must be empty on error (5g, ${mode})"
        assert_contains "$(cat "${stderr_file}")" "for .bicep files" "error message when the ${mode} .bicep search fails"
    done

    pass "error handling and clean stdout on failure"
}

# resolve_real_tools sets REAL_RAD and REAL_BICEP to runnable binaries, or fails.
REAL_RAD=""
REAL_BICEP=""
resolve_real_tools() {
    local repo_root
    repo_root="$(cd "${SCRIPT_DIR}/../.." && pwd)"
    local host_os="" host_arch=""
    if command -v go >/dev/null 2>&1; then
        host_os="$(go env GOOS)"
        host_arch="$(go env GOARCH)"
    fi

    local candidate
    for candidate in \
        "${REAL_RAD_BIN:-}" \
        "${repo_root}/dist/${host_os}_${host_arch}/release/rad" \
        "$(command -v rad 2>/dev/null || true)"; do
        if [[ -n "${candidate}" && -x "${candidate}" ]]; then
            REAL_RAD="${candidate}"
            break
        fi
    done

    for candidate in \
        "${BICEP:-}" \
        "${repo_root}/dist/${host_os}_${host_arch}/release/bicep/bicep" \
        "${HOME}/.rad/bin/bicep" \
        "${HOME}/.local/bin/bicep" \
        "$(command -v bicep 2>/dev/null || true)"; do
        if [[ -n "${candidate}" && -x "${candidate}" ]] && "${candidate}" --version >/dev/null 2>&1; then
            REAL_BICEP="${candidate}"
            break
        fi
    done

    if [[ -z "${REAL_RAD}" ]]; then
        fail "real rad integration test requires a runnable 'rad' binary (run 'make build-rad' or set REAL_RAD_BIN)"
    fi
    if [[ -z "${REAL_BICEP}" ]]; then
        fail "real rad integration test requires a host-compatible 'bicep' binary (run 'make install-bicep' or set BICEP)"
    fi
}

# ---------------------------------------------------------------------------
# Test 6: End-to-end compilation with real 'rad' + 'bicep'
# ---------------------------------------------------------------------------
test_real_rad_integration() {
    resolve_real_tools
    local real_rad="${REAL_RAD}" real_bicep="${REAL_BICEP}"

    local workdir="${TEST_ROOT}/real-e2e"
    mkdir -p "${workdir}"
    cp "${SCRIPT_DIR}/prefetch/bicepconfig.json" "${workdir}/bicepconfig.json"
    cp "${SCRIPT_DIR}/prefetch/main.bicep" "${workdir}/env.bicep"
    cat >"${workdir}/app.bicep" <<'BICEP'
extension radius

param appName string = 'demo-app'

resource app 'Applications.Core/applications@2023-10-01-preview' = {
  name: appName
  properties: {}
}
BICEP
    cat >"${workdir}/app.bicepparam" <<'BICEPPARAM'
using 'app.bicep'

param appName = 'configured-from-bicepparam'
BICEPPARAM

    local real_out
    real_out="$(
        cd "${workdir}" &&
            env -i PATH="${PATH}" \
                HOME="${HOME}" \
                RAD_BIN="${real_rad}" \
                BICEP="${real_bicep}" \
                ARGOCD_APP_REVISION="1a2b3c4d" \
                PARAM_BICEPFILES="env.bicep,app.bicep" \
                "${GENERATE_SCRIPT}" 2>/dev/null
    )"

    local first_line
    first_line="$(printf '%s\n' "${real_out}" | head -n 1)"
    assert_eq "apiVersion: radapp.io/v1alpha3" "${first_line}" "real rad stdout starts with apiVersion"
    assert_contains "${real_out}" 'argocd.argoproj.io/sync-wave: "0"' "real rad wave 0"
    assert_contains "${real_out}" 'argocd.argoproj.io/sync-wave: "1"' "real rad wave 1"
    assert_contains "${real_out}" 'radapp.io/source-revision: 1a2b3c4d' "real rad source-revision"
    assert_contains "${real_out}" 'configured-from-bicepparam' "real rad .bicepparam parameter value"

    cp "${workdir}/env.bicep" "${workdir}/app.part.bicep"
    cp "${workdir}/env.bicep" "${workdir}/app-part.bicep"
    real_out="$(
        cd "${workdir}" &&
            env -i PATH="${PATH}" HOME="${HOME}" \
                RAD_BIN="${real_rad}" BICEP="${real_bicep}" \
                PARAM_BICEPFILES="app.part.bicep,app-part.bicep" \
                "${GENERATE_SCRIPT}"
    )"
    assert_eq $'app.part.bicep\napp-part.bicep' \
        "$(printf '%s\n' "${real_out}" | yq -N -r '.metadata.name')" \
        "real rad emits distinct names with dots, hyphens and the .bicep suffix"
    pass "real rad + bicep end-to-end compilation"
}

# ---------------------------------------------------------------------------
# Test 7: Plugin parameter sources, precedence and list separators
# ---------------------------------------------------------------------------
test_parameter_sources() {
    local workdir="${TEST_ROOT}/param-sources"
    mkdir -p "${workdir}"
    printf 'extension radius\n' >"${workdir}/a.bicep"
    printf 'extension radius\n' >"${workdir}/b.bicep"

    # Each resourceGroup source wins over every source after it, and an empty value falls through.
    local -a rg_vars=(PARAM_RESOURCEGROUP ARGOCD_ENV_PARAM_RESOURCEGROUP ARGOCD_ENV_RESOURCE_GROUP ARGOCD_ENV_RESOURCEGROUP)
    local i j out
    local -a env_args
    for ((i = 0; i < ${#rg_vars[@]}; i++)); do
        env_args=()
        for ((j = 0; j < i; j++)); do
            env_args+=("${rg_vars[$j]}=")
        done
        for ((j = i; j < ${#rg_vars[@]}; j++)); do
            env_args+=("${rg_vars[$j]}=rg-${j}")
        done
        out="$(
            cd "${workdir}" &&
                env -i PATH="${PATH}" RAD_BIN="${MOCK_RAD}" PARAM_BICEPFILES="a.bicep" \
                    "${env_args[@]}" "${GENERATE_SCRIPT}"
        )"
        assert_contains "${out}" "scope: /planes/radius/local/resourceGroups/rg-${i}" \
            "resourceGroup read from ${rg_vars[$i]}"
    done

    # Each bicepFiles source wins over every source after it. The winning list is space-separated.
    local -a files_vars=(PARAM_BICEPFILES ARGOCD_ENV_PARAM_BICEPFILES ARGOCD_ENV_BICEP_FILES ARGOCD_ENV_BICEPFILES)
    for ((i = 0; i < ${#files_vars[@]}; i++)); do
        env_args=("${files_vars[$i]}=b.bicep a.bicep")
        for ((j = i + 1; j < ${#files_vars[@]}; j++)); do
            env_args+=("${files_vars[$j]}=a.bicep")
        done
        out="$(
            cd "${workdir}" &&
                env -i PATH="${PATH}" RAD_BIN="${MOCK_RAD}" "${env_args[@]}" "${GENERATE_SCRIPT}"
        )"
        assert_eq $'b.bicep\na.bicep' "$(printf '%s\n' "${out}" | yq -N -r '.metadata.name')" \
            "bicepFiles read from ${files_vars[$i]}"
    done

    local stdout_file="${TEST_ROOT}/param-sources.stdout"
    local stderr_file="${TEST_ROOT}/param-sources.stderr"
    if (cd "${workdir}" && env -i PATH="${PATH}" RAD_BIN="${MOCK_RAD}" PARAM_BICEPFILES=$' , \n ,' "${GENERATE_SCRIPT}" >"${stdout_file}" 2>"${stderr_file}"); then
        fail "expected failure when bicepFiles contains only separators"
    fi
    [[ ! -s "${stdout_file}" ]] || fail "stdout must be empty when bicepFiles contains only separators"
    assert_contains "$(cat "${stderr_file}")" "bicepFiles parameter was set but contained no file names" \
        "error message for blank bicepFiles"

    pass "plugin parameter sources, precedence and separators"
}

# snapshot_tree prints a checksum of every file under a directory so a render can be
# checked for side effects on the source checkout.
snapshot_tree() {
    (
        cd "$1" &&
            find . -type f | LC_ALL=C sort | while IFS= read -r f; do cksum "${f}"; done
    )
}

# ---------------------------------------------------------------------------
# Test 8: A render leaves the source checkout and its bicepconfig.json untouched
# ---------------------------------------------------------------------------
test_source_tree_untouched() {
    local workdir="${TEST_ROOT}/untouched"
    mkdir -p "${workdir}/app"
    printf '{"analyzers":{"core":{"enabled":false}}}\n' >"${workdir}/bicepconfig.json"
    printf 'extension radius\n' >"${workdir}/app/main.bicep"
    printf 'using '\''main.bicep'\''\n' >"${workdir}/app/main.bicepparam"
    printf 'extension radius\n' >"${workdir}/env.bicep"

    local before after
    before="$(snapshot_tree "${workdir}")"
    (
        cd "${workdir}" &&
            env -i PATH="${PATH}" RAD_BIN="${MOCK_RAD}" PARAM_BICEPFILES="env.bicep,app/main.bicep" \
                "${GENERATE_SCRIPT}" >/dev/null
    )
    after="$(snapshot_tree "${workdir}")"
    assert_eq "${before}" "${after}" "render must not add, change or remove files in the source tree"
    [[ ! -e "${workdir}/app/bicepconfig.json" ]] ||
        fail "a fallback bicepconfig.json must not be added below a user's own bicepconfig.json"
    pass "source tree and user bicepconfig.json left untouched"
}

# real_render runs the plugin in a directory with real 'rad' and 'bicep'. Extra arguments are
# environment assignments. Output goes to <dir>/../<name>.stdout and .stderr.
real_render() {
    local dir="$1" name="$2"
    shift 2
    (
        cd "${dir}" &&
            env -i PATH="${PATH}" HOME="${HOME}" RAD_BIN="${REAL_RAD}" BICEP="${REAL_BICEP}" \
                "$@" "${GENERATE_SCRIPT}" >"${dir}/../${name}.stdout" 2>"${dir}/../${name}.stderr"
    )
}

# ---------------------------------------------------------------------------
# Test 9: DeploymentTemplate contents rendered with real 'rad' + 'bicep'
# ---------------------------------------------------------------------------
test_real_rad_manifest_contents() {
    resolve_real_tools
    local root="${TEST_ROOT}/real-contents"
    mkdir -p "${root}/app" "${root}/secret" "${root}/typed" "${root}/broken"

    # A. Scope, pretty-printed template, no empty parameters, deterministic, no side effects.
    # No bicepconfig.json is present, so the plugin's fallback config is used and removed.
    cat >"${root}/app/app.bicep" <<'BICEP'
extension radius

param appName string = 'demo-app'

resource app 'Applications.Core/applications@2023-10-01-preview' = {
  name: appName
  properties: {}
}
BICEP
    local before
    before="$(snapshot_tree "${root}/app")"
    real_render "${root}/app" first ARGOCD_APP_NAME="orders" PARAM_RESOURCEGROUP="prod-rg" ||
        fail "real rad render failed: $(cat "${root}/first.stderr")"
    real_render "${root}/app" second ARGOCD_APP_NAME="orders" PARAM_RESOURCEGROUP="prod-rg" ||
        fail "real rad re-render failed: $(cat "${root}/second.stderr")"
    local manifest="${root}/first.stdout"

    assert_eq "/planes/radius/local/resourceGroups/prod-rg" \
        "$(yq -r '.spec.providerConfig | from_yaml | .radius.value.scope' "${manifest}")" \
        "providerConfig radius scope uses resourceGroup"
    assert_eq "/planes/radius/local/resourceGroups/prod-rg" \
        "$(yq -r '.spec.providerConfig | from_yaml | .deployments.value.scope' "${manifest}")" \
        "providerConfig deployments scope uses resourceGroup"
    assert_eq "demo-app" \
        "$(yq -r '.spec.template | from_yaml | .parameters.appName.defaultValue' "${manifest}")" \
        "spec.template holds the compiled ARM JSON"
    local template_line
    template_line="$(yq -r '.spec.template' "${manifest}" | sed -n 2p)"
    [[ "${template_line}" == '  "'* ]] ||
        fail "spec.template must be pretty-printed JSON with one field per line, got line 2: ${template_line}"
    assert_eq "false" "$(yq -r '.spec | has("parameters")' "${manifest}")" \
        "spec.parameters omitted when there are no parameters (#13436)"
    cmp -s "${manifest}" "${root}/second.stdout" ||
        fail "two renders of the same input must be byte-identical"
    assert_eq "${before}" "$(snapshot_tree "${root}/app")" "real rad render must leave the source tree unchanged"

    # B. <stem>.parameters.json values reach spec.parameters.
    printf '{"parameters":{"appName":{"value":"from-parameters-json"}}}\n' >"${root}/app/app.parameters.json"
    real_render "${root}/app" json ||
        fail "real rad render with .parameters.json failed: $(cat "${root}/json.stderr")"
    assert_eq "from-parameters-json" "$(yq -r '.spec.parameters.appName' "${root}/json.stdout")" \
        ".parameters.json value in spec.parameters"

    # C. A Secret reference becomes spec.parameterReferences and no value is written (#13716).
    cat >"${root}/secret/app.bicep" <<'BICEP'
extension radius

@secure()
param password string
param appName string

resource app 'Applications.Core/applications@2023-10-01-preview' = {
  name: appName
  properties: {}
}
BICEP
    cat >"${root}/secret/app.bicepparam" <<'BICEPPARAM'
using 'app.bicep'

param appName = 'orders'
param password = externalInput('radius.secretKeyRef', {name: 'db-credentials', key: 'password'})
BICEPPARAM
    real_render "${root}/secret" secret ||
        fail "real rad render with a Secret reference failed: $(cat "${root}/secret.stderr")"
    manifest="${root}/secret.stdout"
    assert_eq '{"password":{"secretKeyRef":{"key":"password","name":"db-credentials"}}}' \
        "$(yq -o=json -I=0 '.spec.parameterReferences' "${manifest}")" \
        "Secret reference in spec.parameterReferences"
    assert_eq '{"appName":"orders"}' "$(yq -o=json -I=0 '.spec.parameters' "${manifest}")" \
        "only literal values in spec.parameters"
    if grep -q 'externalInput' "${manifest}"; then
        fail "rendered manifest must not contain unresolved externalInput expressions"
    fi

    # D. Non-string parameters fail the render in Phase 1 instead of being dropped (D6).
    cat >"${root}/typed/app.bicep" <<'BICEP'
extension radius

param replicas int

output replicas int = replicas
BICEP
    printf 'using '\''app.bicep'\''\n\nparam replicas = 3\n' >"${root}/typed/app.bicepparam"
    if real_render "${root}/typed" typed; then
        fail "expected failure for a non-string parameter value"
    fi
    [[ ! -s "${root}/typed.stdout" ]] || fail "stdout must be empty when a parameter is not a string"
    assert_contains "$(cat "${root}/typed.stderr")" 'parameter "replicas" must be a string' \
        "error message for a non-string parameter"

    # E. A Bicep compile error fails the render with empty stdout.
    printf 'extension radius\n\nresource broken = {\n' >"${root}/broken/app.bicep"
    if real_render "${root}/broken" broken; then
        fail "expected failure for a Bicep syntax error"
    fi
    [[ ! -s "${root}/broken.stdout" ]] || fail "stdout must be empty when Bicep compilation fails"
    assert_contains "$(cat "${root}/broken.stderr")" "failed to build template" \
        "error message for a Bicep syntax error"

    pass "real rad DeploymentTemplate contents"
}

test_static_manifests
test_single_file_golden
test_application_identity
test_nested_inputs
test_empty_render
test_cache_initialization
test_parameter_matching
test_multi_file_sync_waves
test_error_handling
test_real_rad_integration
test_parameter_sources
test_source_tree_untouched
test_real_rad_manifest_contents

echo "All ${PASS_COUNT} Argo CD CMP plugin test groups passed."
