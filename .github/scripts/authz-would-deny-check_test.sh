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

# ============================================================================
# Tests for .github/scripts/authz-would-deny-check.sh
# ============================================================================

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly SCRIPT_DIR
readonly SCRIPT="${SCRIPT_DIR}/authz-would-deny-check.sh"
readonly FIXTURES="${SCRIPT_DIR}/testdata/authz-would-deny"

TEST_ROOT="$(mktemp -d)"
readonly TEST_ROOT
PASS=0
FAIL=0

cleanup() {
    rm -rf "${TEST_ROOT}"
}
trap cleanup EXIT

fail_test() {
    echo "  ASSERT FAILED: $1"
    ((++FAIL))
}

pass_test() {
    ((++PASS))
}

# Runs the script and sets STATUS and OUTPUT for the caller to assert on.
# An empty allowlist is used unless the caller passes --allowlist.
run_check() {
    STATUS=0
    OUTPUT="$(AUTHZ_WOULD_DENY_ALLOWLIST="${TEST_ROOT}/no-allowlist.txt" \
        PATH="${TEST_ROOT}/bin:${PATH}" bash "${SCRIPT}" "$@" 2>&1)" || STATUS=$?
}

assert_status() {
    if [[ "${STATUS}" -eq "$1" ]]; then
        pass_test
    else
        fail_test "expected exit status $1, got ${STATUS}. Output:"$'\n'"${OUTPUT}"
    fi
}

assert_output_contains() {
    if grep -Fq -- "$1" <<<"${OUTPUT}"; then
        pass_test
    else
        fail_test "expected output to contain '$1'. Output:"$'\n'"${OUTPUT}"
    fi
}

assert_output_not_contains() {
    if grep -Fq -- "$1" <<<"${OUTPUT}"; then
        fail_test "expected output not to contain '$1'. Output:"$'\n'"${OUTPUT}"
    else
        pass_test
    fi
}

# A kubectl stub that serves pod inventory and logs from fixture directories.
#   MOCK_PODS       "<pod>\t<uid>\tpart-of=<label>\tspec=<container> ...\t<container>=<restarts> ...", one pod per line.
#   MOCK_LOGS       directory with <pod>.log (current) and <pod>.<container>.previous.log files.
#   MOCK_CALLS      file that records every invocation.
mkdir -p "${TEST_ROOT}/bin"
cat >"${TEST_ROOT}/bin/kubectl" <<'MOCK'
#!/bin/bash
set -euo pipefail
echo "$*" >>"${MOCK_CALLS}"
case "$1" in
    get)
        if [[ "${MOCK_INVENTORY_FAILURE:-false}" == true ]]; then
            echo "mock: pod inventory unavailable" >&2
            exit 1
        fi
        printf '%b' "${MOCK_PODS}"
        ;;
    logs)
        pod="$2"
        container=""
        previous=false
        shift 2
        while [[ $# -gt 0 ]]; do
            case "$1" in
                --container) container="$2"; shift 2 ;;
                --previous) previous=true; shift ;;
                *) shift ;;
            esac
        done
        if [[ "${previous}" == true ]]; then
            file="${MOCK_LOGS}/${pod}.${container}.previous.log"
        elif [[ -n "${container}" ]]; then
            file="${MOCK_LOGS}/${pod}.${container}.log"
        else
            file="${MOCK_LOGS}/${pod}.log"
        fi
        if [[ ! -f "${file}" ]]; then
            echo "Error from server (BadRequest): no logs for ${pod}" >&2
            exit 1
        fi
        cat "${file}"
        ;;
    *)
        echo "unexpected kubectl call: $*" >&2
        exit 1
        ;;
esac
MOCK
chmod +x "${TEST_ROOT}/bin/kubectl"
export MOCK_CALLS="${TEST_ROOT}/kubectl-calls.txt"

echo "Test: logs without would-deny lines pass"
run_check --logs-dir "${FIXTURES}/clean"
assert_status 0
assert_output_contains "No authorization would-deny log lines found"

echo "Test: authzWouldDeny=false is not reported"
assert_output_not_contains "would-deny: "

echo "Test: would-deny lines fail and name the pod"
run_check --logs-dir "${FIXTURES}/would-deny"
assert_status 1
assert_output_contains 'would-deny: applications-rp-5c6d7e8f9-fghij: {"severity":"info"'
assert_output_contains '"authzCode":"AuthorizationFailed"'
assert_output_contains '"authzAction":"Applications.Core/containers/write"'
assert_output_contains '"authzTarget":"/planes/radius/local/resourceGroups/test"'
assert_output_contains "would-deny: dynamic-rp-6f7a8b9c0-klmno (previous): "
assert_output_contains '"authzCode": "InvalidClientIdentity"'
assert_output_contains '"authzAction": "Applications.Test/widgets/write"'
assert_output_contains '"authzTarget": "/planes/radius/local/resourceGroups/test"'
assert_output_not_contains 'authzReason'
assert_output_contains "Found 2 authorization would-deny log line(s)"
assert_output_not_contains "ucp-7d9f8b6c4-abcde:"

echo "Test: allowlisted would-deny lines pass and cite the issue"
run_check --logs-dir "${FIXTURES}/would-deny" --allowlist "${FIXTURES}/allowlist-all.txt"
assert_status 0
assert_output_contains "allowed (https://github.com/radius-project/radius/issues/99901): applications-rp-5c6d7e8f9-fghij:"
assert_output_contains "allowed (radius-project/radius#99902): dynamic-rp-6f7a8b9c0-klmno (previous):"
assert_output_contains "No authorization would-deny log lines found (2 allowlisted)"

echo "Test: allowlist exceptions require the exact code, action, and target"
mkdir -p "${TEST_ROOT}/scoped-exception"
for field in code action target; do
    code=AuthorizationFailed
    action=Applications.Core/containers/write
    target=/planes/radius/local/resourceGroups/test
    case "${field}" in
        code) code=InvalidClientIdentity ;;
        action) action=Applications.Core/containers/read ;;
        target) target=/planes/radius/local/resourceGroups/other ;;
    esac
    printf '{"authzWouldDeny":true,"authzCode":"%s","authzAction":"%s","authzTarget":"%s"}\n' \
        "${code}" "${action}" "${target}" >"${TEST_ROOT}/scoped-exception/pod.log"
    run_check --logs-dir "${TEST_ROOT}/scoped-exception" \
        --allowlist "${FIXTURES}/allowlist-all.txt"
    assert_status 1
    assert_output_contains "Found 1 authorization would-deny"
done

echo "Test: lines not covered by the allowlist still fail"
run_check --logs-dir "${FIXTURES}/would-deny" --allowlist "${FIXTURES}/allowlist-partial.txt"
assert_status 1
assert_output_contains "allowed (radius-project/radius#99902): dynamic-rp-6f7a8b9c0-klmno (previous):"
assert_output_contains "would-deny: applications-rp-5c6d7e8f9-fghij:"
assert_output_contains "Found 1 authorization would-deny log line(s)"

echo "Test: AUTHZ_WOULD_DENY_ALLOWLIST selects the allowlist"
STATUS=0
OUTPUT="$(AUTHZ_WOULD_DENY_ALLOWLIST="${FIXTURES}/allowlist-all.txt" \
    bash "${SCRIPT}" --logs-dir "${FIXTURES}/would-deny" 2>&1)" || STATUS=$?
assert_status 0

echo "Test: the default allowlist does not admit unrelated denials"
STATUS=0
OUTPUT="$(env -u AUTHZ_WOULD_DENY_ALLOWLIST bash "${SCRIPT}" --logs-dir "${FIXTURES}/would-deny" 2>&1)" || STATUS=$?
assert_status 1
assert_output_contains "Found 2 authorization would-deny log line(s)"

echo "Test: mapped fixture namespace and source denials are not allowlisted"
mkdir -p "${TEST_ROOT}/controller-rollout"
for pair in \
    'controller/reconcile|dt-env-ns/dt-env' \
    'controller/reconcile|dt-module-ns/dt-module' \
    'controller/reconcile|dt-recipe-ns/dt-recipe' \
    'controller/reconcile|dt-pack-ns/dt-pack' \
    'controller/reconcile|flux-basic/flux-basic.bicep' \
    'controller/reconcile|flux-complex/flux-complex.bicep' \
    'controller/gitops|flux-system/flux-basic-repo' \
    'controller/gitops|flux-system/flux-complex-repo'; do
    IFS='|' read -r action target <<<"${pair}"
    for code in AuthorizationFailed AuthorizationUnavailable; do
        printf '[pod/controller] {"serviceName": "controller", "authzWouldDeny": true, "authzCode": "%s", "authzAction": "%s", "authzTarget": "%s"}\n' \
            "${code}" "${action}" "${target}" \
            >"${TEST_ROOT}/controller-rollout/pod.log"
        run_check --logs-dir "${TEST_ROOT}/controller-rollout" \
            --allowlist "${SCRIPT_DIR}/authz-would-deny-allowlist.txt"
        assert_status 1
        assert_output_contains "Found 1 authorization would-deny log line(s)"
    done
done

echo "Test: tracker deletion exceptions admit only AuthorizationUnavailable"
readonly TRACKER_HASH=0123456789abcdef0123456789abcdef0123456789abcdef01234567
for pair in \
    'AuthorizationUnavailable|dt-env-ns' \
    'AuthorizationUnavailable|dt-module-ns' \
    'AuthorizationUnavailable|dt-recipe-ns' \
    'AuthorizationUnavailable|dt-pack-ns' \
    'AuthorizationUnavailable|flux-basic' \
    'AuthorizationUnavailable|flux-complex'; do
    IFS='|' read -r code namespace <<<"${pair}"
    for spacing in '' ' '; do
        printf '[pod/controller] {"serviceName":%s"controller","controllerKind":%s"DeploymentResource","authzWouldDeny":true,"authzCode":%s"%s","authzAction":%s"controller/reconcile","authzTarget":%s"%s/output-%s"}\n' \
            "${spacing}" "${spacing}" "${spacing}" "${code}" \
            "${spacing}" "${spacing}" "${namespace}" "${TRACKER_HASH}" \
            >"${TEST_ROOT}/controller-rollout/pod.log"
        run_check --logs-dir "${TEST_ROOT}/controller-rollout" \
            --allowlist "${SCRIPT_DIR}/authz-would-deny-allowlist.txt"
        assert_status 0
        assert_output_contains "allowed (radius-project/radius#14047)"
    done
done

echo "Test: tracker deletion exceptions reject nearby regressions"
for change in namespace nonhex uppercase short long suffix kind missing-kind action code service \
    failed-dt-env-ns failed-dt-module-ns failed-dt-recipe-ns failed-dt-pack-ns failed-flux-basic failed-flux-complex; do
    component=controller
    kind='"controllerKind":"DeploymentResource",'
    code=AuthorizationUnavailable
    action=controller/reconcile
    namespace=flux-complex
    hash="${TRACKER_HASH}"
    case "${change}" in
        namespace) namespace=other ;;
        nonhex) hash="g${hash:1}" ;;
        uppercase) hash="A${hash:1}" ;;
        short) hash="${hash:1}" ;;
        long) hash="${hash}0" ;;
        suffix) hash="${hash}-extra" ;;
        kind) kind='"controllerKind":"DeploymentTemplate",' ;;
        missing-kind) kind='' ;;
        action) action=controller/gitops ;;
        code) code=ExecutionRecordNotActive ;;
        service) component=ucp ;;
        failed-*) code=AuthorizationFailed; namespace="${change#failed-}" ;;
    esac
    printf '{"serviceName":"%s",%s"authzWouldDeny":true,"authzCode":"%s","authzAction":"%s","authzTarget":"%s/output-%s"}\n' \
        "${component}" "${kind}" "${code}" "${action}" "${namespace}" "${hash}" \
        >"${TEST_ROOT}/controller-rollout/pod.log"
    run_check --logs-dir "${TEST_ROOT}/controller-rollout" \
        --allowlist "${SCRIPT_DIR}/authz-would-deny-allowlist.txt"
    assert_status 1
    assert_output_contains "Found 1 authorization would-deny log line(s)"
done

echo "Test: C9 source exceptions admit only the exact fixture source denials"
for repo in flux-basic-repo flux-complex-repo; do
    for change in none untrusted service code action target rule; do
        service=controller
        code=ExecutionRecordNotActive
        action=controller/gitops
        target="flux-system/${repo}"
        rule=
        want=1
        case "${change}" in
            none) want=0 ;;
            untrusted) code=AuthorizationFailed rule=gitops-source ;;
            service) service=ucplogger ;;
            code) code=AdmissionPolicyDenied ;;
            action) action=controller/reconcile ;;
            target) target="flux-system/${repo}-extra" ;;
            rule) rule=gitops-source ;;
        esac
        printf '{"serviceName":"%s","authzWouldDeny":true,"authzCode":"%s","authzAction":"%s","authzTarget":"%s","authzRule":"%s"}\n' \
            "${service}" "${code}" "${action}" "${target}" "${rule}" >"${TEST_ROOT}/controller-rollout/pod.log"
        run_check --logs-dir "${TEST_ROOT}/controller-rollout" \
            --allowlist "${SCRIPT_DIR}/authz-would-deny-allowlist.txt"
        assert_status "${want}"
    done
done

echo "Test: template source-change exceptions admit only the fixture templates"
for template in dt-env-ns/dt-env dt-module-ns/dt-module dt-recipe-ns/dt-recipe dt-pack-ns/dt-pack \
    flux-basic/flux-basic.bicep flux-complex/flux-complex.bicep; do
    for change in none kind service code action target rule; do
        service=controller
        kind=DeploymentTemplate
        code=ExecutionRecordNotActive
        action=controller/reconcile
        target="${template}"
        rule=
        want=1
        case "${change}" in
            none) want=0 ;;
            kind) kind=DeploymentResource ;;
            service) service=ucplogger ;;
            code) code=AuthorizationFailed ;;
            action) action=controller/gitops ;;
            target) target="${template}-extra" ;;
            rule) rule=controllerSourceRecord ;;
        esac
        printf '{"serviceName":"%s","controllerKind":"%s","authzWouldDeny":true,"authzCode":"%s","authzAction":"%s","authzTarget":"%s","authzRule":"%s"}\n' \
            "${service}" "${kind}" "${code}" "${action}" "${target}" "${rule}" >"${TEST_ROOT}/controller-rollout/pod.log"
        run_check --logs-dir "${TEST_ROOT}/controller-rollout" \
            --allowlist "${SCRIPT_DIR}/authz-would-deny-allowlist.txt"
        assert_status "${want}"
    done
done

echo "Test: controller fixture mutations are not exempt from the dry-run check"
# Successful dry-run previews cover these mutations, so they are no longer
# allowlisted and a would-deny for any of them is a regression.
G=/planes/radius/local/resourcegroups
D=providers/Microsoft.Resources/deployments/deploymenttemplate-55abf84bee2f4d53a874d3e34a7bd1b0-252492cf
for case in \
    "PUT|${G}/dt-recipe/${D}|controllerSourceRecord" \
    "PUT|${G}/flux-complex/${D}|componentStandingPermission/controller" \
    "PUT|${G}/dt-env|componentStandingPermission/controller" \
    "DELETE|${G}/dt-recipe/providers/Applications.Datastores/redisCaches/dt-recipe-recipe|controllerSourceRecord" \
    "DELETE|${G}/dt-pack/providers/Radius.Compute/containers/dt-pack-ctnr|controllerSourceRecord" \
    "DELETE|${G}/flux-complex/providers/Applications.Core/containers/flux-complex-container-2|componentStandingPermission/controller"; do
    IFS='|' read -r action target rule <<<"${case}"
    printf '[pod/ucp] {"serviceName":"ucplogger","authzWouldDeny":true,"authzCode":"AuthorizationFailed","authzAction":"%s","authzTarget":"%s","authzRule":"%s"}\n' \
        "${action}" "${target}" "${rule}" >"${TEST_ROOT}/controller-rollout/pod.log"
    run_check --logs-dir "${TEST_ROOT}/controller-rollout" \
        --allowlist "${SCRIPT_DIR}/authz-would-deny-allowlist.txt"
    assert_status 1
    assert_output_contains "Found 1 authorization would-deny log line(s)"
done

echo "Test: only the Flux fixture's dropped output may be pruned from a live template in dry-run"
printf '[pod/ucp] {"serviceName":"ucplogger","authzWouldDeny":true,"authzCode":"AuthorizationFailed","authzAction":"DELETE","authzTarget":"%s","authzRule":"controllerSourceRecord"}\n' \
    "${G}/flux-complex/providers/Applications.Core/containers/flux-complex-container" >"${TEST_ROOT}/controller-rollout/pod.log"
run_check --logs-dir "${TEST_ROOT}/controller-rollout" --allowlist "${SCRIPT_DIR}/authz-would-deny-allowlist.txt"
assert_status 0
assert_output_contains "allowed (radius-project/radius#14047)"

echo "Test: allowlist entries must reference an issue"
run_check --logs-dir "${FIXTURES}/clean" --allowlist "${FIXTURES}/allowlist-missing-issue.txt"
assert_status 2
assert_output_contains "allowlist-missing-issue.txt:1: entry must start with an issue reference"

echo "Test: allowlist entries must have a pattern"
run_check --logs-dir "${FIXTURES}/clean" --allowlist "${FIXTURES}/allowlist-missing-pattern.txt"
assert_status 2
assert_output_contains "allowlist-missing-pattern.txt:1: entry is missing a pattern"

echo "Test: allowlist patterns must be valid regular expressions"
run_check --logs-dir "${FIXTURES}/clean" --allowlist "${FIXTURES}/allowlist-invalid-regex.txt"
assert_status 2
assert_output_contains "allowlist-invalid-regex.txt:1: invalid pattern"

echo "Test: an explicit allowlist that does not exist is an error"
run_check --logs-dir "${FIXTURES}/clean" --allowlist "${TEST_ROOT}/missing.txt"
assert_status 2
assert_output_contains "allowlist not found"

echo "Test: a missing logs directory is an error"
run_check --logs-dir "${TEST_ROOT}/missing-dir"
assert_status 2
assert_output_contains "logs directory not found"

echo "Test: unknown arguments are rejected"
run_check --bogus
assert_status 2
assert_output_contains "unknown argument: --bogus"

echo "Test: cluster mode reads current and previous container logs"
MOCK_DIR="${TEST_ROOT}/cluster-logs"
mkdir -p "${MOCK_DIR}"
cp "${FIXTURES}/clean/ucp-7d9f8b6c4-abcde.log" "${MOCK_DIR}/ucp-7d9f8b6c4-abcde.log"
cp "${FIXTURES}/would-deny/applications-rp-5c6d7e8f9-fghij.log" "${MOCK_DIR}/applications-rp-5c6d7e8f9-fghij.log"
cp "${FIXTURES}/clean/ucp-7d9f8b6c4-abcde.log" "${MOCK_DIR}/dynamic-rp-6f7a8b9c0-klmno.log"
cp "${FIXTURES}/would-deny/dynamic-rp-6f7a8b9c0-klmno.previous.log" \
    "${MOCK_DIR}/dynamic-rp-6f7a8b9c0-klmno.dynamic-rp.previous.log"
: >"${MOCK_CALLS}"
export MOCK_LOGS="${MOCK_DIR}"
export MOCK_PODS='ucp-7d9f8b6c4-abcde\tucp-uid\tpart-of=radius\tspec=ucp \tucp=0 \napplications-rp-5c6d7e8f9-fghij\tapp-uid\tpart-of=radius\tspec=applications-rp \tapplications-rp=0 \ndynamic-rp-6f7a8b9c0-klmno\tdynamic-uid\tpart-of=radius\tspec=dynamic-rp sidecar \tdynamic-rp=2 sidecar=0 \n'
run_check --namespace custom-ns
assert_status 1
assert_output_contains "would-deny: applications-rp-5c6d7e8f9-fghij: "
assert_output_contains "would-deny: dynamic-rp-6f7a8b9c0-klmno (previous): "
assert_output_contains "Found 2 authorization would-deny log line(s)"
if grep -Fxq "logs dynamic-rp-6f7a8b9c0-klmno --namespace custom-ns --container dynamic-rp --previous" "${MOCK_CALLS}"; then
    pass_test
else
    fail_test "expected previous logs to be read for the restarted container. Calls:"$'\n'"$(cat "${MOCK_CALLS}")"
fi
if grep -Fq -- "--container sidecar --previous" "${MOCK_CALLS}"; then
    fail_test "previous logs must only be read for restarted containers"
else
    pass_test
fi

echo "Test: cluster mode passes when no pod logged a would-deny line"
rm "${MOCK_DIR}/applications-rp-5c6d7e8f9-fghij.log" "${MOCK_DIR}/dynamic-rp-6f7a8b9c0-klmno.dynamic-rp.previous.log"
cp "${FIXTURES}/clean/applications-rp-5c6d7e8f9-fghij.log" "${MOCK_DIR}/applications-rp-5c6d7e8f9-fghij.log"
export MOCK_PODS='ucp-7d9f8b6c4-abcde\tucp-uid\tpart-of=radius\tspec=ucp \tucp=0 \napplications-rp-5c6d7e8f9-fghij\tapp-uid\tpart-of=radius\tspec=applications-rp \tapplications-rp=0 \n'
run_check
assert_status 0
assert_output_contains "No authorization would-deny log lines found"
if grep -Fq "get pods --namespace radius-system" "${MOCK_CALLS}"; then
    pass_test
else
    fail_test "expected radius-system to be the default namespace"
fi

echo "Test: one readable pod cannot hide another pod's log failure"
export MOCK_PODS='ucp-7d9f8b6c4-abcde\tucp-uid\tpart-of=radius\tspec=ucp \tucp=0 \npending-pod\tpending-uid\tpart-of=radius\tspec=pending \tpending=0 \n'
run_check
assert_status 2
assert_output_contains "could not read logs for pod pending-pod"
assert_output_not_contains "No authorization would-deny"

echo "Test: cluster mode fails when no pod logs can be read"
export MOCK_PODS='pending-pod\tpending-uid\tpart-of=radius\tspec=pending \tpending=0 \n'
run_check
assert_status 2
assert_output_contains "could not read logs for pod pending-pod"

echo "Test: missing previous logs fail even when current logs are readable"
export MOCK_PODS='ucp-7d9f8b6c4-abcde\tucp-uid\tpart-of=radius\tspec=ucp \tucp=1 \n'
run_check
assert_status 2
assert_output_contains "could not read previous logs for container ucp"

echo "Test: pods outside Radius are skipped, even with missing previous logs"
export MOCK_PODS='ucp-7d9f8b6c4-abcde\tucp-uid\tpart-of=radius\tspec=ucp \tucp=0 \ncontour-1\tcontour-uid\tpart-of=\tspec=contour \tcontour=1 \n'
: >"${MOCK_CALLS}"
run_check
assert_status 0
assert_output_contains "Read logs from 1 pod(s)"
if grep -Fq "logs contour-1" "${MOCK_CALLS}"; then
    fail_test "logs must not be read from pods outside Radius"
else
    pass_test
fi

echo "Test: a Radius component without the Radius label fails"
export MOCK_PODS='ucp-7d9f8b6c4-abcde\tucp-uid\tpart-of=\tspec=ucp \tucp=0 \n'
run_check
assert_status 2
assert_output_contains "runs Radius component ucp without the app.kubernetes.io/part-of=radius label"

echo "Test: an unlabeled Radius component without container statuses fails"
export MOCK_PODS='ucp-7d9f8b6c4-abcde\tucp-uid\tpart-of=radius\tspec=ucp \tucp=0 \nucp-starting\tstarting-uid\tpart-of=\tspec=ucp \t\n'
run_check
assert_status 2
assert_output_contains "pod ucp-starting runs Radius component ucp without the app.kubernetes.io/part-of=radius label"

echo "Test: cluster mode fails when the namespace has no Radius pods"
export MOCK_PODS='contour-1\tcontour-uid\tpart-of=contour\tspec=contour \tcontour=0 \n'
run_check
assert_status 2
assert_output_contains "no Radius pods found in namespace radius-system"

echo "Test: failure to list pods cannot pass"
export MOCK_INVENTORY_FAILURE=true
run_check
assert_status 2
assert_output_contains "could not list pods"
unset MOCK_INVENTORY_FAILURE

echo "Test: cluster mode fails when the namespace has no pods"
export MOCK_PODS=''
run_check
assert_status 2
assert_output_contains "no pods found in namespace radius-system"

echo "Test: --cluster combines cluster logs with --logs-dir"
export MOCK_PODS='ucp-7d9f8b6c4-abcde\tucp-uid\tpart-of=radius\tspec=ucp \tucp=0 \n'
: >"${MOCK_CALLS}"
run_check --cluster --logs-dir "${FIXTURES}/would-deny"
assert_status 1
assert_output_contains "Found 2 authorization would-deny log line(s)"
if grep -Fq "get pods" "${MOCK_CALLS}"; then
    pass_test
else
    fail_test "expected --cluster to read pod logs"
fi

echo "Test: empty directories cannot pass as scanned evidence"
mkdir -p "${TEST_ROOT}/empty"
run_check --logs-dir "${TEST_ROOT}/empty"
assert_status 2
assert_output_contains "no log files found"

# Inject I/O failures rather than relying on chmod (which root can bypass).
export REAL_FIND
REAL_FIND="$(command -v find)"
export REAL_GREP
REAL_GREP="$(command -v grep)"
cat >"${TEST_ROOT}/bin/find" <<'MOCK'
#!/bin/bash
set -euo pipefail
"${REAL_FIND}" "$@"
echo "mock: directory traversal failed" >&2
exit 1
MOCK
chmod +x "${TEST_ROOT}/bin/find"
echo "Test: partial find output cannot hide a traversal failure"
run_check --logs-dir "${FIXTURES}/clean"
assert_status 2
assert_output_contains "could not enumerate logs"
assert_output_not_contains "No authorization would-deny"
rm "${TEST_ROOT}/bin/find"

cat >"${TEST_ROOT}/bin/sort" <<'MOCK'
#!/bin/bash
echo "sort must not be used to scan logs" >&2
exit 2
MOCK
chmod +x "${TEST_ROOT}/bin/sort"
echo "Test: scans preserve NUL-delimited paths without GNU sort"
mkdir -p "${TEST_ROOT}/logs with spaces"
cp "${FIXTURES}/would-deny/applications-rp-5c6d7e8f9-fghij.log" \
    "${TEST_ROOT}/logs with spaces/"$'pod\nname.log'
run_check --logs-dir "${TEST_ROOT}/logs with spaces"
assert_status 1
assert_output_contains "Found 1 authorization would-deny"
rm "${TEST_ROOT}/bin/sort"

cat >"${TEST_ROOT}/bin/grep" <<'MOCK'
#!/bin/bash
set -euo pipefail
if [[ "$*" == *authzWouldDeny* ]]; then
    echo "mock: log read failed" >&2
    exit 2
fi
exec "${REAL_GREP}" "$@"
MOCK
chmod +x "${TEST_ROOT}/bin/grep"
echo "Test: grep errors are not treated as no matches"
run_check --logs-dir "${FIXTURES}/clean"
assert_status 2
assert_output_contains "could not scan log file"
assert_output_not_contains "No authorization would-deny"
rm "${TEST_ROOT}/bin/grep"

echo "Test: all four live components must report dryRun"
export MOCK_PODS=''
for component in ucp applications-rp dynamic-rp controller; do
    MOCK_PODS+="${component}-pod"$'\t'"${component}-uid"$'\tpart-of=radius\tspec='"${component} "$'\t'"${component}=0 "$'\n'
    printf '{"message":"authz mode=dryRun","authzMode":"dryRun"}\n' \
        >"${MOCK_DIR}/${component}-pod.${component}.log"
    cp "${MOCK_DIR}/${component}-pod.${component}.log" \
        "${MOCK_DIR}/${component}-pod.log"
done
run_check --require-dry-run
assert_status 0
assert_output_contains "Verified dryRun startup for all four Radius components"

echo "Test: startup verification does not bypass would-deny detection"
run_check --require-dry-run --logs-dir "${FIXTURES}/would-deny"
assert_status 1
assert_output_contains "Found 2 authorization would-deny"

echo "Test: unreadable component startup logs fail"
mv "${MOCK_DIR}/controller-pod.controller.log" "${MOCK_DIR}/controller-startup"
run_check --require-dry-run
assert_status 2
assert_output_contains "could not read current logs for controller-pod/controller"
mv "${MOCK_DIR}/controller-startup" "${MOCK_DIR}/controller-pod.controller.log"

echo "Test: the Make target requires live dryRun evidence"
STATUS=0
OUTPUT="$(PATH="${TEST_ROOT}/bin:${PATH}" \
    make --no-print-directory -C "${SCRIPT_DIR}/../.." \
    authz-would-deny-check 2>&1)" || STATUS=$?
assert_status 0
assert_output_contains "Verified dryRun startup for all four Radius components"

for mode in off enforce dryRunUnexpected; do
    echo "Test: controller startup mode ${mode} fails"
    printf '{"message":"authz mode=%s","authzMode":"%s"}\n' \
        "${mode}" "${mode}" >"${MOCK_DIR}/controller-pod.controller.log"
    run_check --require-dry-run --logs-dir "${FIXTURES}/clean" \
        --allowlist "${FIXTURES}/allowlist-all.txt"
    assert_status 2
    assert_output_contains "controller-pod/controller did not start in dryRun"
done

echo "Test: previous and saved dryRun logs cannot replace current evidence"
cp "${MOCK_DIR}/controller-pod.log" \
    "${MOCK_DIR}/controller-pod.controller.previous.log"
MOCK_PODS="${MOCK_PODS/controller=0/controller=1}"
printf 'No startup message\n' >"${MOCK_DIR}/controller-pod.controller.log"
run_check --require-dry-run --logs-dir "${MOCK_DIR}"
assert_status 2
assert_output_contains "missing authz startup log for controller-pod/controller"

echo "Test: completed collector startup survives current log rotation"
COLLECTOR_DIR="${TEST_ROOT}/collector"
mkdir -p "${COLLECTOR_DIR}"
for component in ucp applications-rp dynamic-rp controller; do
    restart=0
    [[ "${component}" != controller ]] || restart=1
    cp "${MOCK_DIR}/${component}-pod.log" \
        "${COLLECTOR_DIR}/${component}-pod.${component}-uid.${component}.${restart}.log"
done
touch "${COLLECTOR_DIR}/complete"
run_check --require-dry-run --collector-dir "${COLLECTOR_DIR}"
assert_status 0
assert_output_contains "Verified dryRun startup for all four Radius components"

echo "Test: arbitrary saved logs cannot substitute for collector evidence"
run_check --require-dry-run --logs-dir "${COLLECTOR_DIR}"
assert_status 2
assert_output_contains "missing authz startup log for controller-pod/controller"

echo "Test: collector mode also scans retained would-deny lines"
cp "${FIXTURES}/would-deny/applications-rp-5c6d7e8f9-fghij.log" \
    "${COLLECTOR_DIR}/deleted-pod.old-uid.applications-rp.0.log"
run_check --require-dry-run --collector-dir "${COLLECTOR_DIR}"
assert_status 1
assert_output_contains "Found 1 authorization would-deny"
rm "${COLLECTOR_DIR}/deleted-pod.old-uid.applications-rp.0.log"

echo "Test: incomplete collector cannot provide startup evidence"
rm "${COLLECTOR_DIR}/complete"
run_check --require-dry-run --collector-dir "${COLLECTOR_DIR}"
assert_status 2
assert_output_contains "collector completion marker not found"
touch "${COLLECTOR_DIR}/complete"

for mismatch in old-uid old-restart wrong-container; do
    echo "Test: ${mismatch} collector file cannot verify the current container"
    current="${COLLECTOR_DIR}/controller-pod.controller-uid.controller.1.log"
    case "${mismatch}" in
        old-uid) stale="${COLLECTOR_DIR}/controller-pod.previous-uid.controller.1.log" ;;
        old-restart) stale="${COLLECTOR_DIR}/controller-pod.controller-uid.controller.0.log" ;;
        wrong-container) stale="${COLLECTOR_DIR}/controller-pod.controller-uid.sidecar.1.log" ;;
    esac
    mv "${current}" "${stale}"
    run_check --require-dry-run --collector-dir "${COLLECTOR_DIR}"
    assert_status 2
    assert_output_contains "collector log not found for controller-pod/controller"
    mv "${stale}" "${current}"
done

echo "Test: matching collector file must contain startup evidence"
current="${COLLECTOR_DIR}/controller-pod.controller-uid.controller.1.log"
cp "${current}" "${TEST_ROOT}/collector-startup"
printf 'No startup message\n' >"${current}"
run_check --require-dry-run --collector-dir "${COLLECTOR_DIR}"
assert_status 2
assert_output_contains "missing authz startup log for controller-pod/controller"

echo "Test: collector evidence with mixed modes fails even if dryRun is present"
cat "${TEST_ROOT}/collector-startup" >"${current}"
printf 'INFO controller authz mode=enforce\n' >>"${current}"
run_check --require-dry-run --collector-dir "${COLLECTOR_DIR}" \
    --allowlist "${FIXTURES}/allowlist-all.txt"
assert_status 2
assert_output_contains "controller-pod/controller did not start in dryRun"
mv "${TEST_ROOT}/collector-startup" "${current}"

echo "Test: console startup format is accepted"
printf 'INFO controller authz mode=dryRun {"authzMode": "dryRun"}\n' \
    >"${MOCK_DIR}/controller-pod.controller.log"
run_check --require-dry-run
assert_status 0

echo "Test: a healthy replica cannot hide another replica in off mode"
MOCK_PODS+='controller-other'$'\tother-uid\tpart-of=radius\tspec=controller \tcontroller=0 \n'
cp "${MOCK_DIR}/controller-pod.log" "${MOCK_DIR}/controller-other.log"
printf 'INFO controller authz mode=off {"authzMode": "off"}\n' \
    >"${MOCK_DIR}/controller-other.controller.log"
run_check --require-dry-run
assert_status 2
assert_output_contains "controller-other/controller did not start in dryRun"

echo "Test: repeated ucp replicas cannot count as four different components"
MOCK_PODS=''
for replica in 1 2 3 4; do
    MOCK_PODS+="ucp-${replica}"$'\t'"ucp-${replica}-uid"$'\tpart-of=radius\tspec=ucp \tucp=0 \n'
    cp "${MOCK_DIR}/ucp-pod.log" "${MOCK_DIR}/ucp-${replica}.log"
    cp "${MOCK_DIR}/ucp-pod.log" "${MOCK_DIR}/ucp-${replica}.ucp.log"
done
run_check --require-dry-run
assert_status 2
assert_output_contains "missing Radius component: applications-rp"

echo "Test: enforce mode requires enforce startup and scans denied lines"
ENFORCE_DIR="${TEST_ROOT}/enforce-logs"
mkdir -p "${ENFORCE_DIR}"
MOCK_PODS=''
for component in ucp applications-rp dynamic-rp controller; do
    MOCK_PODS+="${component}-pod"$'\t'"${component}-uid"$'\tpart-of=radius\tspec='"${component} "$'\t'"${component}=0 "$'\n'
    printf '{"message":"authz mode=enforce","authzMode":"enforce"}\n' \
        >"${ENFORCE_DIR}/${component}-pod.${component}.log"
    cp "${ENFORCE_DIR}/${component}-pod.${component}.log" "${ENFORCE_DIR}/${component}-pod.log"
done
export MOCK_LOGS="${ENFORCE_DIR}"
run_check --mode enforce --require-startup
assert_status 0
assert_output_contains "Verified enforce startup for all four Radius components"
assert_output_contains "No authorization denied log lines found"

echo "Test: enforce mode reports denied lines and ignores would-deny lines"
printf '{"message":"authorization check denied request","authzDenied":true,"authzCode":"AuthorizationFailed"}\n' \
    >>"${ENFORCE_DIR}/applications-rp-pod.log"
run_check --mode enforce --require-startup --logs-dir "${FIXTURES}/would-deny"
assert_status 1
assert_output_contains "denied: applications-rp-pod: "
assert_output_contains "Found 1 authorization denied log line(s)"

echo "Test: allowlist entries without modes do not apply to denied lines"
printf 'radius-project/radius#1 "authzCode":"AuthorizationFailed"\n' >"${TEST_ROOT}/enforce-allowlist.txt"
run_check --mode enforce --require-startup --allowlist "${TEST_ROOT}/enforce-allowlist.txt"
assert_status 1
assert_output_contains "Found 1 authorization denied log line(s)"

echo "Test: allowlist entries that list enforce apply to denied lines"
printf 'radius-project/radius#1 modes=dryRun,enforce "authzCode":"AuthorizationFailed"\n' >"${TEST_ROOT}/enforce-allowlist.txt"
run_check --mode enforce --require-startup --allowlist "${TEST_ROOT}/enforce-allowlist.txt"
assert_status 0
assert_output_contains "No authorization denied log lines found (1 allowlisted)"

echo "Test: allowlist entries that list only enforce do not apply to would-deny lines"
printf 'radius-project/radius#1 modes=enforce "authzCode":"AuthorizationFailed"\n' >"${TEST_ROOT}/enforce-only-allowlist.txt"
run_check --logs-dir "${FIXTURES}/would-deny" --allowlist "${TEST_ROOT}/enforce-only-allowlist.txt"
assert_status 1
assert_output_contains "would-deny: applications-rp-5c6d7e8f9-fghij:"
assert_output_not_contains "allowed (radius-project/radius#1)"
assert_output_contains "Found 2 authorization would-deny log line(s)"

echo "Test: allowlist modes must name dryRun or enforce"
printf 'radius-project/radius#1 modes=off "authzCode":"AuthorizationFailed"\n' >"${TEST_ROOT}/bad-modes-allowlist.txt"
run_check --logs-dir "${FIXTURES}/clean" --allowlist "${TEST_ROOT}/bad-modes-allowlist.txt"
assert_status 2
assert_output_contains "bad-modes-allowlist.txt:1: modes must list dryRun, enforce, or both"

echo "Test: the denied Make target requires live enforce evidence"
STATUS=0
OUTPUT="$(AUTHZ_WOULD_DENY_ALLOWLIST="${TEST_ROOT}/no-allowlist.txt" PATH="${TEST_ROOT}/bin:${PATH}" \
    make --no-print-directory -C "${SCRIPT_DIR}/../.." authz-denied-check 2>&1)" || STATUS=$?
# make reports a failed recipe as status 2.
assert_status 2
assert_output_contains "Verified enforce startup for all four Radius components"
assert_output_contains "Found 1 authorization denied log line(s)"

echo "Test: enforce mode refuses dryRun startup"
printf '{"message":"authz mode=dryRun","authzMode":"dryRun"}\n' \
    >"${ENFORCE_DIR}/controller-pod.controller.log"
run_check --mode enforce --require-startup
assert_status 2
assert_output_contains "controller-pod/controller did not start in enforce"

echo "Test: --require-dry-run conflicts with --mode enforce"
run_check --mode enforce --require-dry-run
assert_status 2
assert_output_contains "--require-dry-run requires --mode dryRun"

echo "Test: unsupported mode is rejected"
run_check --mode off
assert_status 2
assert_output_contains "--mode must be dryRun or enforce: off"

echo ""
echo "Results: ${PASS} passed, ${FAIL} failed"
if [[ "${FAIL}" -gt 0 ]]; then
    exit 1
fi
