#!/bin/bash

# Contract tests for how build/test.mk splits the Go unit tests between CI jobs: make test leaves out the packages
# that other jobs run (UNIT_TEST_EXCLUDE), the pkg/ucp job runs the rest, and the two pkg/cli/helm shards split that
# package by test name. A stub go and gotestsum stand in for the real tools, so no test is built or run.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly SCRIPT_DIR
TEST_MK="${SCRIPT_DIR}/../../build/test.mk"
readonly TEST_MK
WORK_DIR="$(mktemp -d)"
readonly WORK_DIR
trap 'rm -rf "${WORK_DIR}"' EXIT

fail() {
    echo "FAIL: $*" >&2
    exit 1
}

readonly MODULE=github.com/radius-project/radius
# The packages the stub go list knows, with neighbors and children whose names start like the excluded packages.
cat >"${WORK_DIR}/packages" <<EOF
${MODULE}/pkg/cli/helm
${MODULE}/pkg/cli/helm/child
${MODULE}/pkg/cli/helm-extra
${MODULE}/pkg/ucp
${MODULE}/pkg/ucp/frontend
${MODULE}/pkg/ucp/frontend/api
${MODULE}/pkg/ucp-extra
${MODULE}/pkg/to
${MODULE}/cmd/ucpd
EOF

mkdir -p "${WORK_DIR}/bin"
# go list resolves a pattern as Go does: ./x is that package only and ./x/... is x and every package below it.
# It fails when it is asked for the pattern in GO_LIST_FAIL. go tool gotestsum records the packages it was asked to test.
cat >"${WORK_DIR}/bin/go" <<'EOF'
#!/bin/bash
set -euo pipefail
# resolve prints the packages that each pattern or import path names.
resolve() {
    for pattern in "$@"; do
        path="${pattern#./}"
        [[ "${path}" == github.com/* ]] || path="github.com/radius-project/radius/${path}"
        if [[ "${path}" == */... ]]; then
            grep -E "^${path%/...}(/|$)" "${STUB_PACKAGES}" || true
        else
            grep -Fx "${path}" "${STUB_PACKAGES}" || true
        fi
    done
}
case "$1" in
list)
    shift
    for pattern in "$@"; do
        [[ "${pattern}" != "${GO_LIST_FAIL:-}" ]] || {
            echo "go: simulated go list failure for ${pattern}" >&2
            exit 1
        }
    done
    resolve "$@"
    ;;
tool)
    # go tool gotestsum [options] -- <packages> <go test flags>
    while [[ $# -gt 0 && "$1" != "--" ]]; do shift; done
    shift
    packages=()
    for arg in "$@"; do
        [[ "${arg}" != -* ]] || break
        packages+=("${arg}")
    done
    # Record the call even with no packages, when go test would test the current directory.
    : >"${GOTESTSUM_LOG}"
    ((${#packages[@]} == 0)) || resolve "${packages[@]}" >"${GOTESTSUM_LOG}"
    ;;
*)
    echo "unexpected go $*" >&2
    exit 1
    ;;
esac
EOF
chmod +x "${WORK_DIR}/bin/go"

# run_make runs a test.mk target with the stubs, skipping the targets that set up envtest and Helm.
run_make() {
    rm -f "${WORK_DIR}/gotestsum.log"
    PATH="${WORK_DIR}/bin:${PATH}" STUB_PACKAGES="${WORK_DIR}/packages" GOTESTSUM_LOG="${WORK_DIR}/gotestsum.log" \
        make --no-print-directory -s -f "${TEST_MK}" -o test-get-envtools -o test-helm "$@" ENV_SETUP=true
}

tested() {
    [[ -f "${WORK_DIR}/gotestsum.log" ]] || fail "make did not start gotestsum"
    sort "${WORK_DIR}/gotestsum.log"
}

# 1. A go list failure stops make test before gotestsum starts, whether it lists the packages or the exclusions.
for pattern in ./pkg/... ./pkg/cli/helm; do
    status=0
    GO_LIST_FAIL="${pattern}" run_make test UNIT_TEST_PACKAGES=./pkg/... UNIT_TEST_EXCLUDE=./pkg/cli/helm \
        >/dev/null 2>&1 || status=$?
    ((status != 0)) || fail "make test succeeded although go list failed for ${pattern}"
    [[ ! -f "${WORK_DIR}/gotestsum.log" ]] || fail "gotestsum started although go list failed for ${pattern}"
done

# 2. UNIT_TEST_EXCLUDE leaves out exactly the packages its patterns name.
run_make test UNIT_TEST_PACKAGES='./pkg/... ./cmd/ucpd/...' UNIT_TEST_EXCLUDE=./pkg/cli/helm
expected="$(grep -vFx "${MODULE}/pkg/cli/helm" "${WORK_DIR}/packages" | sort)"
[[ "$(tested)" == "${expected}" ]] || fail "./pkg/cli/helm must leave out only that package; tested:
$(tested)"

run_make test UNIT_TEST_PACKAGES='./pkg/... ./cmd/ucpd/...' UNIT_TEST_EXCLUDE='./pkg/cli/helm ./pkg/ucp/...'
expected="$(printf '%s\n' "${MODULE}/pkg/cli/helm/child" "${MODULE}/pkg/cli/helm-extra" "${MODULE}/pkg/ucp-extra" \
    "${MODULE}/pkg/to" "${MODULE}/cmd/ucpd" | sort)"
[[ "$(tested)" == "${expected}" ]] || fail "./pkg/ucp/... must leave out the pkg/ucp tree only; tested:
$(tested)"

# 3. The pkg/ucp job and make test with the CI exclusion together test every package once.
workflow_exclude="$(grep -E '^ +UNIT_TEST_EXCLUDE: ' "${SCRIPT_DIR}/../workflows/unit-tests.yaml" | sed -E 's/^ +UNIT_TEST_EXCLUDE: //')"
[[ -n "${workflow_exclude}" ]] || fail "unit-tests.yaml must set UNIT_TEST_EXCLUDE for make test"
run_make test UNIT_TEST_PACKAGES='./pkg/... ./cmd/ucpd/...' UNIT_TEST_EXCLUDE="${workflow_exclude}"
rest="$(tested)"
run_make test-unit-ucp
ucp="$(tested)"
helm="${MODULE}/pkg/cli/helm"
[[ -z "$(comm -12 <(echo "${rest}") <(echo "${ucp}"))" ]] || fail "a package runs in both make test and test-unit-ucp"
[[ "$(printf '%s\n%s\n%s\n' "${rest}" "${ucp}" "${helm}" | sort)" == "$(sort "${WORK_DIR}/packages")" ]] \
    || fail "make test, test-unit-ucp and the pkg/cli/helm job must together test every package"

# 4. The pkg/cli/helm shards use one anchored expression, with -run in shard 1 and -skip in shard 2.
shard_args() {
    make --no-print-directory -n -f "${TEST_MK}" -o test-get-envtools "$1" ENV_SETUP=true \
        | grep -oE -- "-(run|skip) '[^']*'"
}
shard_1="$(shard_args test-cli-helm-shard-1)"
shard_2="$(shard_args test-cli-helm-shard-2)"
[[ "${shard_1}" == "-run '"* ]] || fail "shard 1 must select its tests with -run: ${shard_1}"
[[ "${shard_2}" == "-skip '"* ]] || fail "shard 2 must leave out shard 1's tests with -skip: ${shard_2}"
[[ "${shard_1#-run }" == "${shard_2#-skip }" ]] || fail "the shards must use the same expression"
[[ "${shard_1#-run }" =~ ^\'\^\(.+\)\$\'$ ]] || fail "the shard expression must be anchored as '^(...)\$': ${shard_1}"

# 5. Each unit test job in unit-tests.yaml runs the make targets that the checks above rely on. A step in a parallel
# group counts too.
command -v yq >/dev/null 2>&1 || fail "yq is required to read unit-tests.yaml (make install-yq)"
job_commands() {
    yq -r ".jobs[\"$1\"].steps[] | (.run, .parallel[]?.run) | select(. != null)" "${SCRIPT_DIR}/../workflows/unit-tests.yaml"
}
require_command() {
    local job="$1" command="$2" commands
    commands="$(job_commands "${job}")"
    grep -Eq "^[[:space:]]*${command}[[:space:]]*$" <<<"${commands}" \
        || fail "the ${job} job in unit-tests.yaml must run '${command}'"
}
require_command unit-tests "make test"
require_command ucp-unit-tests "make test-unit-ucp"
require_command ucp-unit-tests "make test-authorization-full-size"
require_command cli-helm-unit-tests "make test-cli-helm-shard-1"
require_command cli-helm-unit-tests "make test-cli-helm-shard-2"

echo "unit test groups tests passed"
