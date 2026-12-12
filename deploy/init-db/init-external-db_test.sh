#!/bin/bash

# ============================================================================
# Runs init-external-db.sh in Azure mode against a local PostgreSQL server.
# Stub pgaadauth functions stand in for the Azure extension, once with the
# documented result columns and once with the columns servers return.
# Requires Docker.
# ============================================================================

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly SCRIPT_DIR
readonly IMAGE="${POSTGRES_TEST_IMAGE:-docker.io/library/postgres:16-bookworm@sha256:cd0e9518bda5f2ea667ff84d22795d089720c883f288e215d97ce57437e8ef37}"
readonly CONTAINER="radius-init-external-db-test-$$"
readonly OBJECT_ID="aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
readonly OTHER_ID="99999999-8888-7777-6666-555555555555"
readonly READY_MESSAGE="External PostgreSQL is ready for Radius"

TEST_DIR="$(mktemp -d)"
readonly TEST_DIR
readonly OUTPUT="${TEST_DIR}/output"

cleanup() {
    docker rm --force "${CONTAINER}" >/dev/null 2>&1 || true
    rm -rf "${TEST_DIR}"
}
trap cleanup EXIT

fail_test() {
    echo "FAIL: $*" >&2
    if [[ -f "${OUTPUT}" ]]; then
        sed 's/^/    /' "${OUTPUT}" >&2
    fi
    exit 1
}

admin_sql() {
    docker exec --interactive --env PGOPTIONS='-c client_min_messages=warning' \
        "${CONTAINER}" psql -v ON_ERROR_STOP=1 -qtA -U postgres --dbname "${1}"
}

# Runs the initializer with the given object ID and records its exit status.
run_init() {
    STATUS=0
    docker exec \
        --env PGHOST=127.0.0.1 \
        --env PGUSER=postgres \
        --env PGPASSWORD=test \
        --env RADIUS_DB_AUTH_MODE=azure \
        --env RADIUS_DB_AZURE_USER=radius \
        --env RADIUS_DB_AZURE_OBJECT_ID="${1}" \
        "${CONTAINER}" bash /init/init-external-db.sh >"${OUTPUT}" 2>&1 ||
        STATUS=$?
}

expect_success() {
    [[ "${STATUS}" -eq 0 ]] || fail_test "${1}: exit ${STATUS}"
    grep --quiet --fixed-strings "${2}" "${OUTPUT}" ||
        fail_test "${1}: missing '${2}'"
    grep --quiet --fixed-strings "${READY_MESSAGE}" "${OUTPUT}" ||
        fail_test "${1}: missing success message"
}

expect_failure() {
    [[ "${STATUS}" -ne 0 ]] || fail_test "${1}: exit 0"
    grep --quiet --fixed-strings "${2}" "${OUTPUT}" ||
        fail_test "${1}: missing '${2}'"
    if grep --quiet --fixed-strings "${READY_MESSAGE}" "${OUTPUT}"; then
        fail_test "${1}: printed success message"
    fi
}

expect_grants() {
    local db grants
    for db in ucp applications_rp dynamic_rp; do
        grants="$(admin_sql "${db}" <<'EOSQL'
SELECT string_agg(privilege_type, ',' ORDER BY privilege_type)
FROM information_schema.role_table_grants
WHERE grantee = 'radius' AND table_name = 'resources';
EOSQL
)"
        [[ "${grants}" == "DELETE,INSERT,SELECT,UPDATE" ]] ||
            fail_test "${1}: radius has '${grants}' on ${db}.resources"
    done
}

reset_server() {
    admin_sql postgres <<'EOSQL'
DROP DATABASE IF EXISTS ucp;
DROP DATABASE IF EXISTS applications_rp;
DROP DATABASE IF EXISTS dynamic_rp;
DROP ROLE IF EXISTS radius;
TRUNCATE public.aad_principals;
EOSQL
}

# Replaces the pgaadauth_list_principals stub. $1 is the role column and $2 is
# the object ID column, as they appear in the function's result.
use_list_columns() {
    admin_sql postgres <<EOSQL
DROP FUNCTION IF EXISTS pg_catalog.pgaadauth_list_principals(boolean);
CREATE FUNCTION pg_catalog.pgaadauth_list_principals(admins_only boolean)
RETURNS TABLE (${1} name, principaltype text, ${2} text, tenantid text,
    ismfa integer, isadmin integer)
LANGUAGE sql AS \$\$
    SELECT role_name, 'service', object_id, 'tenant', 0, 0
    FROM public.aad_principals
\$\$;
EOSQL
}

# Pull with bounded retries so a short Docker Hub outage doesn't fail the test.
INPUT_IMAGE="${IMAGE}" INPUT_RETRIES=5 INPUT_RETRY_WAIT_SECONDS=5 \
    INPUT_PULL_TIMEOUT_SECONDS=120 \
    bash "${SCRIPT_DIR}/../../.github/actions/create-local-registry/pull-image.sh"

docker run --detach --name "${CONTAINER}" \
    --env POSTGRES_PASSWORD=test \
    --volume "${SCRIPT_DIR}:/init:ro" \
    "${IMAGE}" -c allow_system_table_mods=on >/dev/null

# The image's entrypoint first starts a socket-only server, so wait for TCP.
for _ in {1..60}; do
    if docker exec "${CONTAINER}" pg_isready -q -h 127.0.0.1 -U postgres; then
        break
    fi
    sleep 1
done
docker exec "${CONTAINER}" pg_isready -q -h 127.0.0.1 -U postgres ||
    fail_test "PostgreSQL did not start"

admin_sql postgres <<'EOSQL'
CREATE TABLE public.aad_principals (role_name name PRIMARY KEY, object_id text);
CREATE FUNCTION pg_catalog.pgaadauth_create_principal_with_oid(
    role_name text, object_id text, object_type text,
    is_admin boolean, is_mfa boolean)
RETURNS text LANGUAGE plpgsql AS $$
BEGIN
    EXECUTE format('CREATE ROLE %I LOGIN', role_name);
    INSERT INTO public.aad_principals VALUES (role_name, object_id);
    RETURN format('Created role for %s', role_name);
END
$$;
EOSQL

# Microsoft documents rolename and objectId; servers return rolname and
# objectid.
for columns in 'rolename "objectId"' 'rolname objectid'; do
    read -r role_column id_column <<<"${columns}"
    use_list_columns "${role_column}" "${id_column}"
    reset_server

    run_init "${OBJECT_ID}"
    expect_success "new role (${columns})" \
        "Creating role radius for object ID ${OBJECT_ID}"
    expect_grants "new role (${columns})"

    run_init "${OBJECT_ID^^}"
    expect_success "existing matching role (${columns})" \
        "Role radius already maps to ${OBJECT_ID^^}"
    expect_grants "existing matching role (${columns})"

    run_init "${OTHER_ID}"
    expect_failure "mismatched object ID (${columns})" \
        "role radius is mapped to object ID ${OBJECT_ID}, not ${OTHER_ID}"

    reset_server
    admin_sql postgres <<<'CREATE ROLE radius LOGIN;'
    run_init "${OBJECT_ID}"
    expect_failure "role without an Entra mapping (${columns})" \
        "role radius exists but is not a Microsoft Entra principal"
done

echo "init-external-db.sh tests passed"
