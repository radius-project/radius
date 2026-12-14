#!/usr/bin/env bash

# Tests use-docker-hub-mirror.sh with fake sudo, systemctl, docker and sleep,
# so it needs no root, daemon or network. Requires jq.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly SCRIPT_DIR
readonly ROOT="${SCRIPT_DIR}/../../.."
TEST_DIR="$(mktemp -d)"
export TEST_DIR
trap 'rm -rf "${TEST_DIR}"' EXIT

export DOCKER_DAEMON_CONFIG="${TEST_DIR}/etc/docker/daemon.json"
export CALL_LOG="${TEST_DIR}/calls"
export ACTIVE="${TEST_DIR}/active"
export INFO_CALLS="${TEST_DIR}/info-calls"
export RELOAD_STATUS=0
export APPLY_AFTER=0

# Fake dockerd state: ACTIVE holds the mirrors `docker info` reports. A reload
# applies the config's mirrors only after APPLY_AFTER more `docker info` calls.
sudo() {
    echo "sudo $1" >> "${CALL_LOG}"
    "$@"
}

systemctl() {
    echo "systemctl $*" >> "${CALL_LOG}"
    [[ "$*" == "reload docker" ]] || return 99
    [[ "${RELOAD_STATUS}" -eq 0 ]] || return "${RELOAD_STATUS}"
    echo 0 > "${INFO_CALLS}"
    cp "${DOCKER_DAEMON_CONFIG}" "${TEST_DIR}/pending"
}

docker() {
    [[ "$*" == "info --format {{json .RegistryConfig.Mirrors}}" ]] || return 99
    local calls
    calls="$(cat "${INFO_CALLS}")"
    echo "$((calls + 1))" > "${INFO_CALLS}"
    if [[ -f "${TEST_DIR}/pending" && "${calls}" -ge "${APPLY_AFTER}" ]]; then
        jq -c '."registry-mirrors" | map(rtrimstr("/") + "/")' \
            "${TEST_DIR}/pending" > "${ACTIVE}"
        rm "${TEST_DIR}/pending"
    fi
    cat "${ACTIVE}"
}

sleep() {
    echo "sleep $1" >> "${CALL_LOG}"
}

export -f sudo systemctl docker sleep

fail() {
    echo "FAIL: $*" >&2
    cat "${TEST_DIR}/output" >&2
    exit 1
}

# Usage: run_case <description> [initial config]
run_case() {
    CASE="$1"
    rm -rf "${TEST_DIR:?}/etc" "${TEST_DIR}/pending"
    : > "${CALL_LOG}"
    echo 0 > "${INFO_CALLS}"
    if [[ $# -gt 1 ]]; then
        mkdir -p "$(dirname "${DOCKER_DAEMON_CONFIG}")"
        printf '%s\n' "$2" > "${DOCKER_DAEMON_CONFIG}"
    fi
    bash "${SCRIPT_DIR}/use-docker-hub-mirror.sh" > "${TEST_DIR}/output" 2>&1 ||
        fail "${CASE}: exit $?"
}

assert_output() {
    grep -qF -- "$1" "${TEST_DIR}/output" || fail "${CASE}: missing '$1'"
}

assert_config() {
    local actual
    actual="$(jq -cS . "${DOCKER_DAEMON_CONFIG}")"
    [[ "${actual}" == "$1" ]] ||
        fail "${CASE}: config is ${actual}, want $1"
}

reloads() {
    grep -c '^systemctl reload docker$' "${CALL_LOG}" || true
}

echo null > "${ACTIVE}"
run_case "missing config"
assert_config '{"registry-mirrors":["https://mirror.gcr.io"]}'
assert_output "Docker Hub pulls now try https://mirror.gcr.io first"
[[ "$(reloads)" -eq 1 ]] || fail "${CASE}: expected one reload"

echo null > "${ACTIVE}"
run_case "whitespace-only config" ' '
assert_config '{"registry-mirrors":["https://mirror.gcr.io"]}'
assert_output "now try"

echo null > "${ACTIVE}"
run_case "existing settings and mirrors kept" \
    '{"exec-opts":["native.cgroupdriver=cgroupfs"],"cgroup-parent":"/actions_job","registry-mirrors":["https://other.example","https://mirror.gcr.io"]}'
assert_config '{"cgroup-parent":"/actions_job","exec-opts":["native.cgroupdriver=cgroupfs"],"registry-mirrors":["https://mirror.gcr.io","https://other.example"]}'
assert_output "now try"

echo '["https://other.example/"]' > "${ACTIVE}"
APPLY_AFTER=3
run_case "dockerd applies the reload late" '{}'
assert_output "now try"
[[ "$(grep -c '^sleep 1$' "${CALL_LOG}")" -eq 3 ]] ||
    fail "${CASE}: expected three waits"
APPLY_AFTER=0

echo '["https://mirror.gcr.io/"]' > "${ACTIVE}"
run_case "mirror already active"
assert_output "Docker Hub pulls already use https://mirror.gcr.io"
[[ ! -e "${DOCKER_DAEMON_CONFIG}" ]] || fail "${CASE}: wrote config"
[[ ! -s "${CALL_LOG}" ]] || fail "${CASE}: ran $(cat "${CALL_LOG}")"

echo '["https://other.example/","https://mirror.gcr.io/"]' > "${ACTIVE}"
run_case "active mirror isn't first" \
    '{"registry-mirrors":["https://other.example","https://mirror.gcr.io"]}'
assert_config '{"registry-mirrors":["https://mirror.gcr.io","https://other.example"]}'
assert_output "now try"
[[ "$(reloads)" -eq 1 ]] || fail "${CASE}: expected one reload"

for config in '{"debug":' '{"registry-mirrors":"https://other.example"}' '[]'; do
    echo null > "${ACTIVE}"
    run_case "config ${config} can't be updated" "${config}"
    assert_output "::warning::Docker Hub pulls won't use https://mirror.gcr.io: can't update"
    [[ "$(cat "${DOCKER_DAEMON_CONFIG}")" == "${config}" ]] ||
        fail "${CASE}: changed config"
    [[ "$(reloads)" -eq 0 ]] || fail "${CASE}: reloaded"
done

echo null > "${ACTIVE}"
RELOAD_STATUS=1
run_case "reload fails"
assert_output "::warning::Docker Hub pulls won't use https://mirror.gcr.io: reloading dockerd failed"
RELOAD_STATUS=0

echo null > "${ACTIVE}"
APPLY_AFTER=99
run_case "dockerd never applies the mirror"
assert_output "::warning::Docker Hub pulls won't use https://mirror.gcr.io: dockerd didn't load it after a reload"
[[ "$(grep -c '^sleep 1$' "${CALL_LOG}")" -eq 10 ]] ||
    fail "${CASE}: expected ten waits"
APPLY_AFTER=0

# The mirror must be set before anything pulls from Docker Hub.
CASE="wiring"
: > "${TEST_DIR}/output"
action="${SCRIPT_DIR}/action.yaml"
mirror_line="$(grep -n 'name: Use mirror.gcr.io for Docker Hub pulls' "${action}" | cut -d: -f1)"
pull_line="$(grep -n 'name: Pull registry image' "${action}" | cut -d: -f1)"
[[ -n "${mirror_line}" && "${mirror_line}" -lt "${pull_line}" ]] ||
    fail "${CASE}: action must use the mirror before pulling"
# shellcheck disable=SC2016 # The workflow expression is literal text.
grep -qF 'MIRROR_SCRIPT: ${{ github.action_path }}/use-docker-hub-mirror.sh' \
    "${action}" || fail "${CASE}: action runs the wrong mirror script"

workflow="${ROOT}/.github/workflows/unit-tests.yaml"
mirror_line="$(grep -n 'run: bash .github/actions/create-local-registry/use-docker-hub-mirror.sh' "${workflow}" | cut -d: -f1)"
[[ -n "${mirror_line}" ]] || fail "${CASE}: Script Tests doesn't use the mirror"
for target in test-cloud-test-helpers-native test-init-external-db; do
    line="$(grep -n "run: make ${target}$" "${workflow}" | cut -d: -f1)"
    [[ -n "${line}" && "${mirror_line}" -lt "${line}" ]] ||
        fail "${CASE}: Script Tests must use the mirror before ${target}"
done

echo "Docker Hub mirror tests passed"
