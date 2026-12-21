#!/bin/bash

# Copyright 2026 The Radius Authors.
# Licensed under the Apache License, Version 2.0.

# Requires yq v4, jq, Go, and Make; no cluster or cloud credentials.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly SCRIPT_DIR
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
readonly REPO_ROOT
readonly WORKFLOW="${REPO_ROOT}/.github/workflows/long-running-azure.yaml"
readonly FRESH_WORKFLOW="${REPO_ROOT}/.github/workflows/functional-test-noncloud.yaml"

for tool in yq jq go make; do
    command -v "${tool}" >/dev/null 2>&1 || {
        echo "${tool} is required for long-running Azure workflow tests." >&2
        exit 1
    }
done

WORK_DIR="$(mktemp -d)"
readonly WORK_DIR
trap 'rm -rf "${WORK_DIR}"' EXIT
unset MAKEFLAGS MFLAGS GOTEST_OPTS GOTEST_TOOL

fail() {
    echo "FAIL: $*" >&2
    exit 1
}

yq -e -r '.jobs.tests.steps[] |
    select(.name == "Run functional tests") | .run' \
    "${WORKFLOW}" >"${WORK_DIR}/run.sh"
GOTEST_OPTS="$(yq -e -r '.jobs.tests.steps[] |
    select(.name == "Run functional tests") | .env.GOTEST_OPTS' \
    "${WORKFLOW}")"
export GOTEST_OPTS

# Releases with the shared Terraform state fixture read these; older ones ignore them.
for variable in TEST_TERRAFORM_STATE_RESOURCE_GROUP TEST_TERRAFORM_STATE_STORAGE_ACCOUNT; do
    binding="$(yq -e -r ".jobs.tests.steps[] |
        select(.name == \"Run functional tests\") | .env.${variable}" "${WORKFLOW}")" ||
        fail "Run functional tests must forward ${variable}"
    [[ "${binding}" == "\${{ vars.${variable} }}" ]] ||
        fail "${variable} must come from the repository variable, got ${binding}"
done

# Exercise the workflow's quoting and Make's $$ expansion with Go's real -skip.
mkdir -p "${WORK_DIR}/fixture"
printf 'package fixture\nimport "testing"\n' \
    >"${WORK_DIR}/fixture/selection_test.go"
excluded=(
    Test_ACI
    Test_RadiusCore_AzureMySql_PortalLink
    Test_BicepRecipe_ResourceCreationFailure
    Test_AWSNativeTypeRedeployAndDelete
    Test_AuthzMode_LoggedByEveryComponent
)
included=(
    Test_RabbitMQ
    Test_RedisCache
    Test_Container_ManagedSecretConnection
    Test_AuthzMode_LoggedByEveryComponent_AdditionalCheck
    Test_Prefix_Test_AuthzMode_LoggedByEveryComponent
    Test_Boundary_ApplicationsRPCallers
    Test_ExpectedMode
    Test_LoggedMode
    Test_ExpectedTestMode
    Test_ACI_AdditionalCheck
    Test_AWSNativeTypeRedeployAndDelete_Other
    Test_BicepRecipe_ContextParameter
    Test_TerraformCloudBackend_S3
    Test_TerraformCloudBackend_AzureRM
    Test_TerraformCloudBackend_S3_RejectsStateEndpointOverride
    Test_TerraformCloudBackend_AzureRM_RejectsConflictingStateAuth
)
for name in "${excluded[@]}"; do
    printf 'func %s(t *testing.T) { t.Fatal("must be excluded in LRT") }\n' \
        "${name}" >>"${WORK_DIR}/fixture/selection_test.go"
done
for name in "${included[@]}"; do
    printf 'func %s(t *testing.T) {}\n' \
        "${name}" >>"${WORK_DIR}/fixture/selection_test.go"
done

cat >"${WORK_DIR}/run-go-tests.sh" <<'MOCK'
#!/bin/bash
set -euo pipefail
[[ "$1" == ./test/functional-portable/authz/noncloud/... ]]
shift
cd "${SELECTION_FIXTURE}"
GO111MODULE=off GOWORK=off exec go test "$@"
MOCK
export SELECTION_FIXTURE="${WORK_DIR}/fixture"
make --no-print-directory -C "${REPO_ROOT}" -f build/test.mk \
    test-functional-authz-noncloud \
    GOTEST_TOOL="bash '${WORK_DIR}/run-go-tests.sh'" \
    TEST_TIMEOUT=60s >"${WORK_DIR}/selection.log" 2>&1 || {
    cat "${WORK_DIR}/selection.log" >&2
    fail "LRT test selection through Make"
}
for name in "${included[@]}"; do
    grep -Fq -- "--- PASS: ${name} " "${WORK_DIR}/selection.log" \
        || fail "${name} was incorrectly excluded"
done

# Execute the entire workflow step with read-only readiness and test doubles.
export GITHUB_WORKSPACE="${WORK_DIR}/workspace"
mkdir -p "${GITHUB_WORKSPACE}/bin" "${GITHUB_WORKSPACE}/.github/scripts"
cat >"${GITHUB_WORKSPACE}/bin/rad" <<'MOCK'
#!/bin/bash
exit 0
MOCK
cat >"${GITHUB_WORKSPACE}/bin/kubectl" <<'MOCK'
#!/bin/bash
set -euo pipefail
echo "kubectl $*" >>"${MOCK_CALLS}"
if [[ "$3" == "deployment/${MOCK_UNREADY:-}" ]]; then
    echo "deployment ${MOCK_UNREADY} did not become ready" >&2
    exit 42
fi
if [[ "$1" == logs ]]; then
    if [[ -z "${MOCK_NO_LATCH:-}" ]]; then
        echo '{"msg":"Published the non-enforce execution mode latch; enforce mode stays closed","epoch":1,"token":"00000000-0000-4000-8000-000000000001"}'
        echo '{"msg":"Published the non-enforce execution mode latch; enforce mode stays closed","epoch":2,"token":"3f2b8c1e-5d4a-4e6b-9c7d-0a1b2c3d4e5f"}'
    fi
    exit 0
fi
if [[ "$1" == get ]]; then
    if [[ "$3" == "${MOCK_GET_FAILURE:-}" ]]; then
        echo "deployment read failed" >&2
        exit 44
    elif [[ "$3" == "${MOCK_ZERO_READY:-}" ]]; then
        echo '{"status":{"readyReplicas":0}}'
    elif [[ "$3" == "${MOCK_MISSING_READY:-}" ]]; then
        echo '{"status":{}}'
    else
        echo '{"status":{"readyReplicas":1}}'
    fi
fi
MOCK
cat >"${GITHUB_WORKSPACE}/bin/make" <<'MOCK'
#!/bin/bash
set -euo pipefail
echo "make $*" >>"${MOCK_CALLS}"
if [[ "$1" == "${MOCK_FAILED_TARGET:-}" ]]; then
    exit 43
fi
MOCK
cat >"${GITHUB_WORKSPACE}/.github/scripts/run-with-cluster-diagnostics.sh" <<'MOCK'
#!/bin/bash
set -euo pipefail
echo diagnostics >>"${MOCK_CALLS}"
exec "$@"
MOCK
chmod +x "${GITHUB_WORKSPACE}/bin/"*
export FUNCTEST_PREPROVISIONED_RESOURCE_JSON='{
    "AZURE_COSMOS_MONGODB_ACCOUNT_ID": "fixture",
    "AZURE_MSSQL_RESOURCE_ID": "fixture",
    "AZURE_MSSQL_USERNAME": "fixture",
    "AZURE_MSSQL_PASSWORD": "fixture"
}'
export MOCK_CALLS="${WORK_DIR}/calls"

printf 'diagnostics\n' >"${WORK_DIR}/expected"
for component in ucp applications-rp dynamic-rp controller; do
    printf 'kubectl rollout status deployment/%s --namespace radius-system --timeout=120s\n' \
        "${component}" >>"${WORK_DIR}/expected"
    printf 'kubectl get deployment %s --namespace radius-system --request-timeout=10s -o json\n' \
        "${component}" >>"${WORK_DIR}/expected"
done
printf 'make test-functional-all-cloud\nmake test-functional-all-noncloud\n' \
    >>"${WORK_DIR}/expected"

bash "${WORK_DIR}/run.sh" >"${WORK_DIR}/run.log" 2>&1 || {
    cat "${WORK_DIR}/run.log" >&2
    fail "healthy deployments should run both aggregates"
}
diff -u "${WORK_DIR}/expected" "${MOCK_CALLS}"

for component in ucp applications-rp dynamic-rp controller; do
    : >"${MOCK_CALLS}"
    result=0
    MOCK_UNREADY="${component}" bash "${WORK_DIR}/run.sh" \
        >"${WORK_DIR}/run.log" 2>&1 || result=$?
    [[ "${result}" == 42 ]] || {
        cat "${WORK_DIR}/run.log" >&2
        fail "${component} readiness failure was not propagated"
    }
    grep -Fxq diagnostics "${MOCK_CALLS}" \
        || fail "readiness failure bypassed diagnostics"
    grep -Fq "deployment/${component} " "${MOCK_CALLS}" \
        || fail "${component} readiness was not checked"
    if grep -q '^make ' "${MOCK_CALLS}"; then
        fail "functional tests ran after ${component} readiness failed"
    fi
done

for scenario in MOCK_ZERO_READY MOCK_MISSING_READY MOCK_GET_FAILURE; do
    : >"${MOCK_CALLS}"
    result=0
    env "${scenario}=controller" bash "${WORK_DIR}/run.sh" \
        >"${WORK_DIR}/run.log" 2>&1 || result=$?
    [[ "${result}" != 0 ]] || fail "${scenario} did not fail readiness"
    if grep -q '^make ' "${MOCK_CALLS}"; then
        fail "functional tests ran after ${scenario}"
    fi
done

: >"${MOCK_CALLS}"
result=0
MOCK_FAILED_TARGET=test-functional-all-cloud bash "${WORK_DIR}/run.sh" \
    >"${WORK_DIR}/run.log" 2>&1 || result=$?
[[ "${result}" == 43 ]] || fail "cloud test failure was not propagated"
if grep -Fq 'make test-functional-all-noncloud' "${MOCK_CALLS}"; then
    fail "non-cloud tests ran after cloud tests failed"
fi

fresh_options="$(yq -r '.jobs[].steps[] |
    select(.id == "functional-tests") | .env.AUTHZ_EXPECTED_MODE' \
    "${FRESH_WORKFLOW}")"
[[ "${fresh_options}" == "\${{ matrix.authzMode }}" ]] \
    || fail "fresh-install CI no longer checks each leg's authorization mode"
enforce_options="$(yq -r '.jobs[].steps[] |
    select(.id == "enforce-tests") | .env.AUTHZ_EXPECTED_MODE' \
    "${FRESH_WORKFLOW}")"
[[ "${enforce_options}" == "enforce" ]] \
    || fail "fresh-install CI no longer runs the authz boundary tests in enforce mode"
fresh_skip_options="$(yq -r '.jobs[].steps[] | select(.env.GOTEST_OPTS != null) |
    .env.GOTEST_OPTS' "${FRESH_WORKFLOW}")"
if [[ "${fresh_skip_options}" == *Test_AuthzMode_LoggedByEveryComponent* ]]; then
    fail "fresh-install CI excludes the startup-log smoke test"
fi

yq -e -r '.jobs[].steps[] | select(.id == "enforce-tests") | .run' \
    "${FRESH_WORKFLOW}" >"${WORK_DIR}/enforce.sh"
export RADIUS_CHART_LOCATION="${WORK_DIR}/chart with spaces"
export MATRIX_NAME=authz-noncloud
export ENFORCE_TESTS='Test_AuthzMode_LoggedByEveryComponent|Test_EngineDeploy'
cat >"${GITHUB_WORKSPACE}/bin/rad" <<'MOCK'
#!/bin/bash
set -euo pipefail
expected=(install kubernetes --reinstall --chart "${RADIUS_CHART_LOCATION}"
    --set global.rbac.dryRun=false --set global.rbac.enabled=true
    --set de.internalAuth.enabled=true
    --set ucp.executionModeFence.confirmNonEnforceStopped=3f2b8c1e-5d4a-4e6b-9c7d-0a1b2c3d4e5f)
[[ "$#" == "${#expected[@]}" ]]
for arg in "${expected[@]}"; do
    [[ "$1" == "${arg}" ]]
    shift
done
echo rad-enforce >>"${MOCK_CALLS}"
exit "${MOCK_INSTALL_EXIT:-0}"
MOCK
cat >"${GITHUB_WORKSPACE}/bin/helm" <<'MOCK'
#!/bin/bash
echo "Use rad to retain the install's field manager" >&2
exit 45
MOCK
chmod +x "${GITHUB_WORKSPACE}/bin/helm"
: >"${MOCK_CALLS}"
bash "${WORK_DIR}/enforce.sh" >"${WORK_DIR}/enforce.log" 2>&1 || {
    cat "${WORK_DIR}/enforce.log" >&2
    fail "the switch to enforce should reinstall with rad and run the switch-path checks"
}
cat >"${WORK_DIR}/enforce-expected" <<'EXPECTED'
kubectl logs deployment/ucp -n radius-system --tail=-1
rad-enforce
kubectl rollout status deployment/ucp -n radius-system --timeout=5m
kubectl rollout status deployment/applications-rp -n radius-system --timeout=5m
kubectl rollout status deployment/dynamic-rp -n radius-system --timeout=5m
kubectl rollout status deployment/controller -n radius-system --timeout=5m
kubectl rollout status deployment/bicep-de -n radius-system --timeout=5m
make test-functional-authz-noncloud GOTEST_OPTS=-run '^(Test_AuthzMode_LoggedByEveryComponent|Test_EngineDeploy)$$'
EXPECTED
diff -u "${WORK_DIR}/enforce-expected" "${MOCK_CALLS}"

# The authz install args: every dryRun and enforce leg lists Dynamic RP's owned types and enables
# engine internal auth; the authz legs add the boundary mapping; the kubernetes legs map the
# DeploymentTemplate and Flux namespaces and register the Flux GitRepositories.
yq -e -r '.jobs[].steps[] | select(.name == "Select the authorization mode") | .run' \
    "${FRESH_WORKFLOW}" >"${WORK_DIR}/authz-args.sh"
authz_install_args() {
    local env_file="${WORK_DIR}/authz-args.env"
    : >"${env_file}"
    GITHUB_ENV="${env_file}" MATRIX_NAME="$1" AUTHZ_MODE="$2" TLS_PROVIDER="$3" \
        bash "${WORK_DIR}/authz-args.sh"
    sed -n 's/^AUTHZ_INSTALL_ARGS=//p' "${env_file}"
}
dry_run_args=("--set global.rbac.dryRun=true")
enforce_args=("--set global.rbac.enabled=true --set global.rbac.dryRun=false")
common_args=(
    "--set de.internalAuth.enabled=true"
    "'dynamicrp.ownedResourceTypes={MyCompany.Resources/testResources,Test.Resources/externalResource,"
    "Test.Resources/userTypeAlpha}'"
)
authz_only_args=("global.rbac.namespaceMappings.authz-boundary-mapped.revision=1")
template_args=(
    "--set global.rbac.namespaceMappings.dt-env-ns.revision=1"
    "'global.rbac.namespaceMappings.dt-recipe-ns.resourceGroups[0]=/planes/radius/local/resourceGroups/dt-recipe'"
    "'global.rbac.namespaceMappings.dt-pack-ns.environments[0]=/planes/radius/local/resourceGroups/dt-pack/providers/Radius.Core/environments/dt-pack-env'"
    "'global.rbac.namespaceMappings.flux-complex.resourceGroups[0]=/planes/radius/local/resourceGroups/flux-complex'"
    "'global.rbac.namespaceMappings.dt-env-ns.environments[0]=/planes/radius/local/resourceGroups/dt-env/providers/Applications.Core/environments/dt-env-env'"
    "'global.rbac.namespaceMappings.flux-basic.environments[0]=/planes/radius/local/resourceGroups/flux-basic/providers/Applications.Core/environments/flux-basic-env'"
    "'global.rbac.gitopsSources[1].url=http://git-http.git-http-backend.svc.cluster.local:3000/flux-complex-repo.git'"
    "'global.rbac.gitopsSources[1].destinations[0]=flux-complex'"
)
external_args=("--set global.rbac.tls.provider=external")
for leg in authz-noncloud:dryRun:radius kubernetes-noncloud:enforce:radius corerp-noncloud:dryRun:radius \
    authz-noncloud:enforce:external; do
    IFS=: read -r matrix mode provider <<<"${leg}"
    args="$(authz_install_args "${matrix}" "${mode}" "${provider}")"
    expect_args() {
        local wanted="$1"
        shift
        for arg in "$@"; do
            if [[ "${wanted}" == true ]]; then
                [[ "${args}" == *"${arg}"* ]] || fail "${leg} install args miss ${arg}: ${args}"
            elif [[ "${args}" == *"${arg}"* ]]; then
                fail "${leg} install args unexpectedly include ${arg}"
            fi
        done
    }
    expect_args true "${common_args[@]}"
    expect_args "$([[ "${mode}" == dryRun ]] && echo true || echo false)" "${dry_run_args[@]}"
    expect_args "$([[ "${mode}" == enforce ]] && echo true || echo false)" "${enforce_args[@]}"
    expect_args "$([[ "${matrix}" == authz-noncloud ]] && echo true || echo false)" "${authz_only_args[@]}"
    expect_args "$([[ "${matrix}" == kubernetes-noncloud ]] && echo true || echo false)" "${template_args[@]}"
    expect_args "$([[ "${provider}" == external ]] && echo true || echo false)" "${external_args[@]}"
done
result=0
GITHUB_ENV="${WORK_DIR}/authz-args.env" MATRIX_NAME=corerp-noncloud AUTHZ_MODE=off TLS_PROVIDER="" \
    bash "${WORK_DIR}/authz-args.sh" >/dev/null 2>&1 || result=$?
[[ "${result}" != 0 ]] || fail "the authorization mode step accepted an unsupported mode"

# The direct resource regression has one entry point, which the corerp suite runs in every mode.
regression_entries="$(grep -rl --include='*_test.go' 'corerp\.RunRegression' "${REPO_ROOT}/test")"
[[ "${regression_entries}" == "${REPO_ROOT}/test/functional-portable/corerp/noncloud/regression_test.go" ]] \
    || fail "corerp.RunRegression must have one test entry point, found: ${regression_entries}"

for scenario in latch install rollout tests; do
    : >"${MOCK_CALLS}"
    result=0
    case "${scenario}" in
        latch)
            MOCK_NO_LATCH=1 bash "${WORK_DIR}/enforce.sh" \
                >"${WORK_DIR}/enforce.log" 2>&1 || result=$?
            [[ "${result}" == 1 ]] || fail "a missing latch token was not rejected"
            if grep -q '^rad-enforce' "${MOCK_CALLS}"; then
                fail "enforce reinstalled without a latch token"
            fi
            ;;
        install)
            MOCK_INSTALL_EXIT=46 bash "${WORK_DIR}/enforce.sh" \
                >"${WORK_DIR}/enforce.log" 2>&1 || result=$?
            [[ "${result}" == 46 ]] || fail "reinstall failure was not propagated"
            [[ "$(tail -n 1 "${MOCK_CALLS}")" == rad-enforce ]] \
                || fail "enforce checks ran after reinstall failed"
            ;;
        rollout)
            MOCK_UNREADY=applications-rp bash "${WORK_DIR}/enforce.sh" \
                >"${WORK_DIR}/enforce.log" 2>&1 || result=$?
            [[ "${result}" == 42 ]] || fail "enforce rollout failure was not propagated"
            if grep -q '^make ' "${MOCK_CALLS}"; then
                fail "enforce tests ran before rollout completed"
            fi
            ;;
        tests)
            MOCK_FAILED_TARGET=test-functional-authz-noncloud bash "${WORK_DIR}/enforce.sh" \
                >"${WORK_DIR}/enforce.log" 2>&1 || result=$?
            [[ "${result}" == 43 ]] || fail "enforce test failure was not propagated"
            ;;
    esac
done

# Releases do not publish test images, so the LRT pushes each image the released tests start
# under the run-specific tag: Magpie always, and the rogue client when the release has it.
yq -e -r '.jobs.tests.steps[] | select(.name == "Build and push test images") | .run' \
    "${WORKFLOW}" >"${WORK_DIR}/images.sh" || fail "missing the LRT test image step"
for layout in with-rogue without-rogue; do
    release_dir="${WORK_DIR}/release-${layout}"
    mkdir -p "${release_dir}/test/magpiego"
    touch "${release_dir}/test/magpiego/Dockerfile"
    expected='make docker-build-magpiego docker-push-magpiego'
    if [[ "${layout}" == with-rogue ]]; then
        mkdir -p "${release_dir}/test/rogue"
        touch "${release_dir}/test/rogue/Dockerfile"
        expected+=$'\nmake docker-build-rogue-client docker-push-rogue-client'
    fi
    : >"${MOCK_CALLS}"
    (cd "${release_dir}" && PATH="${GITHUB_WORKSPACE}/bin:${PATH}" bash "${WORK_DIR}/images.sh") \
        >"${WORK_DIR}/images.log" 2>&1 || {
        cat "${WORK_DIR}/images.log" >&2
        fail "test image step failed for a release ${layout}"
    }
    [[ "$(cat "${MOCK_CALLS}")" == "${expected}" ]] \
        || fail "test images pushed for a release ${layout}: $(cat "${MOCK_CALLS}")"
done

echo "Long-running Azure workflow tests passed"
