#!/usr/bin/env bash
# Copyright 2026 The Radius Authors.
# Licensed under the Apache License, Version 2.0.
# Run the user-facing RBAC demo on a cluster installed by poc.sh up.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CLUSTER="${RBAC_POC_CLUSTER:-radius-user-rbac-poc}"
STATE="${ROOT}/dist/user-rbac-poc"
if [[ "${CLUSTER}" != radius-user-rbac-poc ]]; then
    STATE="${ROOT}/dist/${CLUSTER}"
fi
CONTEXT="kind-${CLUSTER}"
DEMO="${STATE}/demo"
LOG="${DEMO}/demo.log"
export GOMAXPROCS="${GOMAXPROCS:-4}"

PLANE=/planes/radius/local
GROUP_NAME=rbac-demo
GROUP="${PLANE}/resourceGroups/${GROUP_NAME}"
STAGING="${GROUP}/providers/Radius.Core/environments/staging"
PRODUCTION="${GROUP}/providers/Radius.Core/environments/production"
PASSED=0
FAILED=0

usage() {
    cat <<'EOF'
Usage: bash hack/user-rbac/demo.sh

Runs the user-facing RBAC demo on a fresh cluster from poc.sh up:
  1. The Radius administrator defines roles and assigns them with Bicep.
  2. The platform engineer (alice) deploys environments and edits a recipe.
  3. The developer (bob) deploys an application that uses the recipe.
  4. Denials: bob cannot create environments or recipes or use production;
     alice cannot create roles or grant access.

Environment:
  RBAC_POC_CLUSTER  Cluster created by poc.sh up (default radius-user-rbac-poc).
  DEMO_PAUSE=true   Wait for Enter before each step.
  DEMO_SKIP_BUILD=true Reuse the built rad binary and Bicep extension.

Radius is installed with user authorization enforced, and the cluster
administrator who installed it is the first Radius administrator. alice and
bob sign in to Kubernetes with their own client certificates, which setup
issues through the Kubernetes certificates API. Run once per fresh cluster.
Output: dist/<cluster>/demo/demo.log
EOF
}

die() {
    echo "[ERROR] $*" >&2
    exit 1
}

log() {
    printf '%s\n' "$*" | tee -a "${LOG}"
}

step() {
    log ""
    log "=== $* ==="
    if [[ "${DEMO_PAUSE:-false}" == true ]]; then
        read -r -p "Press Enter to continue..." </dev/tty
    fi
}

record() {
    local verdict="$1" description="$2"
    if [[ "${verdict}" == PASS ]]; then
        PASSED=$((PASSED + 1))
    else
        FAILED=$((FAILED + 1))
    fi
    log "[${verdict}] ${description}"
}

# rad_as runs the built CLI as one demo identity in that identity's workspace.
rad_as() {
    local identity="$1"
    shift
    local workspace=(--config "${DEMO}/rad.json" --workspace "${identity}")
    # rad bicep commands only talk to registries and take no workspace.
    if [[ "$1" == bicep ]]; then
        workspace=()
    fi
    (
        cd "${DEMO}"
        HOME="${DEMO}/home" KUBECONFIG="${DEMO}/home/.kube/config" \
            RADIUS_PREVIEW=false "${RAD}" "$@" ${workspace[@]+"${workspace[@]}"}
    )
}

# run_as prints the command and its output, and returns rad's exit status.
run_as() {
    local identity="$1" status=0
    shift
    log "\$ rad $* (as ${identity})"
    OUTPUT="$(rad_as "${identity}" "$@" 2>&1)" || status=$?
    printf '%s\n' "${OUTPUT}" | sed 's/^/    /' | tee -a "${LOG}"
    log "    exit status: ${status}"
    return "${status}"
}

expect_success() {
    local description="$1"
    shift
    if run_as "$@"; then
        record PASS "${description}"
    else
        record FAIL "${description}"
    fi
}

expect_denied() {
    local description="$1" permission="$2"
    shift 2
    if run_as "$@"; then
        record FAIL "${description}: the command succeeded"
    elif grep -q AuthorizationFailed <<<"${OUTPUT}" &&
        grep -qiF "${permission}" <<<"${OUTPUT}"; then
        record PASS "${description}: denied, missing ${permission}"
    else
        record FAIL "${description}: failed without an AuthorizationFailed for ${permission}"
    fi
}

# cluster runs kubectl with the cluster-admin credentials for setup and checks.
cluster() {
    kubectl --kubeconfig "${STATE}/kubeconfig" --context "${CONTEXT}" "$@"
}

owned() {
    [[ -f "${STATE}/owner" ]] || die "no ownership marker; run poc.sh up first"
    [[ "$(cat "${STATE}/owner")" == "${CLUSTER}" ]] ||
        die "ownership marker names another cluster"
}

# issue_user gets a Kubernetes client certificate for one person: CN is the
# user name and O the group, signed by the cluster's client CA.
issue_user() {
    local name="$1" group="$2" key="${DEMO}/users/$1.key" attempt certificate=""
    openssl genrsa -out "${key}" 2048 2>/dev/null
    openssl req -new -key "${key}" -subj "/CN=${name}/O=${group}" -out "${DEMO}/users/${name}.csr"
    cluster delete csr "rbac-demo-${name}" --ignore-not-found >/dev/null
    jq -n --arg name "rbac-demo-${name}" --arg request "$(base64 <"${DEMO}/users/${name}.csr" | tr -d '\n')" '{
        apiVersion: "certificates.k8s.io/v1", kind: "CertificateSigningRequest",
        metadata: {name: $name},
        spec: {request: $request, signerName: "kubernetes.io/kube-apiserver-client",
            expirationSeconds: 86400, usages: ["client auth"]}}' | cluster apply -f - >/dev/null
    cluster certificate approve "rbac-demo-${name}" >/dev/null
    for ((attempt = 0; attempt < 30; attempt++)); do
        certificate="$(cluster get csr "rbac-demo-${name}" -o jsonpath='{.status.certificate}')"
        [[ -z "${certificate}" ]] || break
        sleep 1
    done
    [[ -n "${certificate}" ]] || die "Kubernetes did not issue ${name}'s certificate"
    printf '%s' "${certificate}" >"${DEMO}/users/${name}.crt.b64"
    base64 <"${key}" | tr -d '\n' >"${DEMO}/users/${name}.key.b64"
}

prepare_cli() {
    RAD="${ROOT}/dist/$(go env GOOS)_$(go env GOARCH)/release/rad"
    command -v bicep >/dev/null || die "missing bicep; run make install-bicep"
    export BICEP="${BICEP:-$(command -v bicep)}"
    if [[ "${DEMO_SKIP_BUILD:-false}" != true ]]; then
        make -C "${ROOT}" build-rad
        go run "${ROOT}/pkg/ucp/authorization/internal/bicepgen" \
            --types "${ROOT}/hack/bicep-types-radius/generated/radius/radius.core/2025-08-01-preview/types.json"
        "${BICEP}" publish-extension "${ROOT}/hack/bicep-types-radius/generated/index.json" \
            --target "${DEMO}/radius.tgz" --force
    fi
    [[ -x "${RAD}" ]] || die "rad is not built; rerun without DEMO_SKIP_BUILD"
    [[ -f "${DEMO}/radius.tgz" ]] || die "Bicep extension missing; rerun without DEMO_SKIP_BUILD"
    cp "${ROOT}"/hack/user-rbac/demo/*.bicep "${DEMO}/"
    jq -n --arg extension "${DEMO}/radius.tgz" '{extensions: {radius: $extension}}' \
        >"${DEMO}/bicepconfig.json"

    # The administrator uses the cluster-admin credentials that installed
    # Radius. alice and bob use their own Kubernetes client certificates.
    mkdir -p "${DEMO}/home/.kube" "${DEMO}/users"
    chmod 700 "${DEMO}/users"
    issue_user alice platform-engineers
    issue_user bob app-developers
    cluster config view --minify --flatten -o json |
        jq --rawfile aliceCert "${DEMO}/users/alice.crt.b64" --rawfile aliceKey "${DEMO}/users/alice.key.b64" \
            --rawfile bobCert "${DEMO}/users/bob.crt.b64" --rawfile bobKey "${DEMO}/users/bob.key.b64" '
            .clusters[0].name as $cluster |
            def context($name): {name: "demo-\($name)", context: {cluster: $cluster, user: $name}};
            def certificate($cert; $key): {"client-certificate-data": ($cert | rtrimstr("\n")),
                "client-key-data": ($key | rtrimstr("\n"))};
            .contexts = [context("radius-admin"), context("alice"), context("bob")] |
            .users = [{name: "radius-admin", user: .users[0].user},
                {name: "alice", user: certificate($aliceCert; $aliceKey)},
                {name: "bob", user: certificate($bobCert; $bobKey)}] |
            ."current-context" = "demo-bob"' >"${DEMO}/home/.kube/config"
    chmod 600 "${DEMO}/home/.kube/config"
    jq -n --arg group "${GROUP}" --arg staging "${STAGING}" '
        def workspace($name): {connection: {kind: "kubernetes", context: "demo-\($name)"}, scope: $group};
        {workspaces: {default: "bob", items: {
            "radius-admin": workspace("radius-admin"),
            alice: workspace("alice"),
            bob: (workspace("bob") + {environment: $staging})}}}' >"${DEMO}/rad.json"
}

prepare_cluster() {
    cluster apply -f "${ROOT}/hack/user-rbac/demo/registry.yaml"
    local namespace environment account
    for environment in "${STAGING}" "${PRODUCTION}"; do
        namespace="rbac-demo-${environment##*/}"
        cluster create namespace "${namespace}" --dry-run=client -o yaml | cluster apply -f -
        # Radius deploys into a namespace it did not create only when the namespace
        # binds ClusterRole radius-template to the environment's template identity.
        account="radius-template-$(printf '%s' "${environment}" | tr '[:upper:]' '[:lower:]' |
            shasum -a 256 | cut -c1-20)"
        cluster -n "${namespace}" create rolebinding radius-template --clusterrole=radius-template \
            --serviceaccount="radius-deployers:${account}" --dry-run=client -o yaml | cluster apply -f -
    done
    cluster -n rbac-demo-registry rollout status deployment/registry --timeout=180s
}

# The push goes straight to the OCI registry; Radius is not involved. In a
# real setup, the registry's own credentials decide who may publish recipes.
publish_recipe() {
    local pid port attempt
    cluster -n rbac-demo-registry port-forward --address 127.0.0.1 service/registry :5000 \
        >"${DEMO}/registry-forward.log" 2>&1 &
    pid=$!
    for ((attempt = 0; attempt < 30; attempt++)); do
        port="$(sed -n 's/^Forwarding from 127.0.0.1:\([0-9]*\).*$/\1/p' \
            "${DEMO}/registry-forward.log" | head -1)"
        [[ -z "${port}" ]] || break
        sleep 1
    done
    if [[ -z "${port}" ]]; then
        kill "${pid}" 2>/dev/null || true
        die "registry port-forward failed; see ${DEMO}/registry-forward.log"
    fi
    local status=0
    expect_success "Platform engineer publishes the Redis recipe" alice bicep publish \
        --file "${DEMO}/redis-recipe.bicep" \
        --target "br:localhost:${port}/recipes/redis:1.0" --plain-http || status=$?
    kill "${pid}" 2>/dev/null || true
    wait "${pid}" 2>/dev/null || true
    return "${status}"
}

main() {
    [[ "${CLUSTER}" =~ ^radius-user-rbac-poc(-[a-z0-9-]+)?$ ]] ||
        die "use a clearly dedicated radius-user-rbac-poc[-suffix] name"
    owned
    for tool in go make kubectl jq openssl; do
        command -v "${tool}" >/dev/null || die "missing ${tool}"
    done
    mkdir -p "${DEMO}"
    chmod 700 "${DEMO}"
    : >"${LOG}"
    prepare_cli
    local issuer source
    issuer="$(cat "${STATE}/issuer")"
    source="registry.rbac-demo-registry.svc.cluster.local:5000/recipes/redis:1.0"

    step "Setup: start an in-cluster recipe registry and the demo namespaces"
    prepare_cluster

    step "1. Radius enforces user authorization from install; the installing cluster admin is its administrator"
    expect_success "Administrator checks the identity Radius sees" radius-admin auth whoami
    if run_as radius-admin auth enforcement show -o json && grep -q '"Enforce"' <<<"${OUTPUT}"; then
        record PASS "User authorization is already enforced"
    else
        record FAIL "User authorization is not enforced"
    fi

    step "2. The administrator creates the team's resource group, roles, and assignments with Bicep"
    expect_success "Administrator creates resource group ${GROUP_NAME}" \
        radius-admin group create "${GROUP_NAME}"
    expect_success "Administrator deploys platform-access.bicep (alice, and bob in staging)" \
        radius-admin deploy "${DEMO}/platform-access.bicep" --yes \
        --parameters "identityIssuer=${issuer}" --parameters "stagingEnvironment=${STAGING}"
    expect_success "Administrator deploys developer-access.bicep (bob)" \
        radius-admin deploy "${DEMO}/developer-access.bicep" --yes \
        --parameters "identityIssuer=${issuer}"
    # rad deploy lists resource providers. Bicep assignments must be scoped
    # inside the deployment's resource group, so this plane grant uses rad.
    expect_success "Administrator creates the resource-type-discovery role" radius-admin auth role \
        create resource-type-discovery --scope "${PLANE}" \
        --permission System.Resources/providers/read --yes
    expect_success "Administrator lets authenticated Kubernetes users discover resource types" radius-admin \
        auth assignment create signed-in-discovery --scope "${PLANE}" \
        --role "${PLANE}/providers/Radius.Core/roleDefinitions/resource-type-discovery" \
        --principal group:system:authenticated --issuer "${issuer}" --yes
    expect_success "Administrator lists the team's role assignments" \
        radius-admin auth assignment list --scope "${GROUP}"

    step "3. The platform engineer publishes her recipe and deploys environments that use it"
    expect_success "Alice checks the identity Radius sees" alice auth whoami
    publish_recipe
    expect_success "Alice deploys platform.bicep" alice deploy "${DEMO}/platform.bicep" \
        --parameters "recipeSource=${source}"
    expect_success "Alice lists environments" alice env list

    step "4. The platform engineer edits the recipe"
    expect_success "Alice changes the recipe's maxMemory to 128mb" alice deploy \
        "${DEMO}/platform.bicep" --parameters "recipeSource=${source}" \
        --parameters maxMemory=128mb
    if run_as alice recipe-pack show redis-pack -o json && grep -q 128mb <<<"${OUTPUT}"; then
        record PASS "The recipe pack now passes maxMemory=128mb"
    else
        record FAIL "The recipe pack does not show maxMemory=128mb"
    fi

    step "5. The developer cannot create environments or recipes"
    expect_success "Bob checks the identity Radius sees" bob auth whoami
    expect_denied "Bob deploys his own environment" Radius.Core/environments/write \
        bob deploy "${DEMO}/developer-environment.bicep" \
        --parameters "recipePack=${GROUP}/providers/Radius.Core/recipePacks/redis-pack"
    expect_denied "Bob publishes his own recipe pack" Radius.Core/recipePacks/write \
        bob deploy "${DEMO}/developer-recipe-pack.bicep" --parameters "recipeSource=${source}"

    step "6. The developer deploys an application that uses the recipe in staging"
    expect_success "Bob deploys storefront.bicep to staging" bob deploy "${DEMO}/storefront.bicep"
    expect_success "Bob shows his application" bob app show storefront
    expect_success "Bob shows the Redis cache the recipe created" bob resource show \
        Radius.Data/redisCaches storefront-cache -o json
    local columns='NAME:.metadata.name,STATUS:.status.phase,ARGS:.spec.containers[0].args'
    log "\$ kubectl get pods -n rbac-demo-staging -l resource=storefront-cache -o custom-columns=${columns} (cluster administrator)"
    # The recipe labels the pods, not the Deployment.
    cluster -n rbac-demo-staging wait --for=condition=Ready pod -l resource=storefront-cache \
        --timeout=120s >/dev/null 2>&1 || true
    OUTPUT="$(cluster -n rbac-demo-staging get pods -l resource=storefront-cache \
        -o "custom-columns=${columns}" 2>&1)" || true
    printf '%s\n' "${OUTPUT}" | sed 's/^/    /' | tee -a "${LOG}"
    if grep -q 'Running.*128mb' <<<"${OUTPUT}"; then
        record PASS "The recipe ran Redis in staging with alice's edited maxMemory"
    else
        record FAIL "No Redis deployment with maxMemory=128mb in rbac-demo-staging"
    fi

    step "7. The developer cannot deploy outside staging"
    # rad deploy reads the environment first; bob cannot even see production.
    expect_denied "Bob deploys storefront to production" Radius.Core/environments/read \
        bob deploy "${DEMO}/storefront.bicep" --environment "${PRODUCTION}" \
        --parameters applicationName=storefront-prod
    if run_as radius-admin app show storefront-prod --group "${GROUP_NAME}"; then
        record FAIL "The denied production application exists"
    elif grep -q "was not found" <<<"${OUTPUT}"; then
        record PASS "The denied production application was not created"
    else
        record FAIL "Could not confirm the production application is absent"
    fi
    expect_success "Administrator explains bob's production denial" radius-admin auth access explain \
        --principal user:bob --issuer "${issuer}" \
        --action Radius.Core/environments/use/action --target "${PRODUCTION}" --scope "${PRODUCTION}"

    step "8. Only the administrator can create roles or grant access"
    expect_denied "Alice deploys a role and grants it to herself" Radius.Core/roleDefinitions/write \
        alice deploy "${DEMO}/platform-self-grant.bicep" --yes \
        --parameters "identityIssuer=${issuer}" --parameters "assignmentScope=${GROUP}"
    expect_denied "Alice creates a role with rad" Radius.Core/roleDefinitions/write \
        alice auth role create alice-viewer --scope "${GROUP}" \
        --permission Radius.Core/environments/read --yes
    expect_denied "Alice assigns her role to bob" Radius.Core/roleAssignments/write \
        alice auth assignment create bob-platform --scope "${GROUP}" \
        --role "${GROUP}/providers/Radius.Core/roleDefinitions/platform-engineer" \
        --principal user:bob --issuer "${issuer}" --yes
    expect_success "Administrator creates the same role" radius-admin auth role create \
        environment-viewer --scope "${GROUP}" --permission Radius.Core/environments/read --yes

    log ""
    log "Demo finished: ${PASSED} passed, ${FAILED} failed. Log: ${LOG}"
    [[ "${FAILED}" -eq 0 ]]
}

case "${1:-run}" in
    run) main ;;
    -h | --help) usage ;;
    *) usage; exit 1 ;;
esac
