#!/usr/bin/env bash

set -euo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/purge-terraform-state-containers.sh"
readonly SCRIPT
command -v yq >/dev/null 2>&1 || { echo "yq v4 is required for the purge workflow tests." >&2; exit 1; }
WORK_DIR="$(mktemp -d)"
readonly WORK_DIR
trap 'rm -rf "${WORK_DIR}"' EXIT

fail() {
    echo "FAIL: $*" >&2
    exit 1
}

# 2026-12-01T12:00:00Z. The default window is six hours, so the cutoff is 06:00.
readonly NOW=1796126400
readonly OLD="tfstate-0123456789abcdef0123"
readonly OLD_FRACTION="tfstate-aaaaaaaaaaaaaaaaaaaa"
readonly NEW="tfstate-bbbbbbbbbbbbbbbbbbbb"

mkdir -p "${WORK_DIR}/bin"
cat >"${WORK_DIR}/bin/az" <<'MOCK'
#!/bin/bash
set -euo pipefail
echo "$*" >>"${MOCK_CALLS}"
case "$3" in
    list)
        [[ "${MOCK_LIST_FAILS:-}" != true ]] || { echo "list failed" >&2; exit 1; }
        cat "${MOCK_LIST}"
        ;;
    delete)
        [[ " $* " != *" --name ${MOCK_DELETE_FAILS:-none} "* ]] || { echo "delete failed" >&2; exit 1; }
        ;;
esac
MOCK
chmod +x "${WORK_DIR}/bin/az"

cat >"${WORK_DIR}/containers.json" <<JSON
[
  {"name": "${OLD}", "lastModifiedTime": "2026-12-01T05:59:59+00:00"},
  {"name": "${OLD_FRACTION}", "lastModifiedTime": "2026-11-20T01:02:03.456789+00:00"},
  {"name": "${NEW}", "lastModifiedTime": "2026-12-01T06:00:01+00:00"},
  {"name": "tfstate", "lastModifiedTime": "2026-01-01T00:00:00+00:00"},
  {"name": "tfstate-0123456789abcdef0123-x", "lastModifiedTime": "2026-01-01T00:00:00+00:00"},
  {"name": "tfstate-0123456789ABCDEF0123", "lastModifiedTime": "2026-01-01T00:00:00+00:00"},
  {"name": "keep-me", "lastModifiedTime": "2026-01-01T00:00:00+00:00"}
]
JSON

run_purge() {
    local name="$1"
    shift
    : >"${WORK_DIR}/calls"
    : >"${WORK_DIR}/summary"
    env -i PATH="${WORK_DIR}/bin:${PATH}" HOME="${HOME}" \
        MOCK_CALLS="${WORK_DIR}/calls" MOCK_LIST="${WORK_DIR}/containers.json" \
        GITHUB_STEP_SUMMARY="${WORK_DIR}/summary" PURGE_NOW_EPOCH="${NOW}" \
        TEST_TERRAFORM_STATE_RESOURCE_GROUP="rg-functest.shared(1)" \
        TEST_TERRAFORM_STATE_STORAGE_ACCOUNT="functeststate01" \
        "$@" bash "${SCRIPT}" >"${WORK_DIR}/output" 2>&1 && status=0 || status=$?
    echo "--- ${name}: exit ${status}"
}

deleted() {
    sed -n 's/.* --name \([^ ]*\) --yes$/\1/p' "${WORK_DIR}/calls" | sort | tr '\n' ' '
}

expect_rejected() {
    local name="$1" message="$2"
    shift 2
    run_purge "${name}" "$@"
    ((status != 0)) || fail "${name}: expected failure"
    grep -Fq -- "${message}" "${WORK_DIR}/output" || fail "${name}: expected '${message}'"
    [[ ! -s "${WORK_DIR}/calls" ]] || fail "${name}: must not call Azure"
}

run_purge "deletes only old test containers"
((status == 0)) || fail "unexpected failure: $(cat "${WORK_DIR}/output")"
[[ "$(deleted)" == "${OLD} ${OLD_FRACTION} " ]] || fail "deleted: $(deleted)"
grep -Fq -- "storage container-rm list --resource-group rg-functest.shared(1) --storage-account functeststate01 --output json" \
    "${WORK_DIR}/calls" || fail "list call: $(cat "${WORK_DIR}/calls")"
grep -Fq -- ":wastebasket: ${OLD}" "${WORK_DIR}/summary" || fail "summary missing ${OLD}"

run_purge "honors MAX_AGE_SECONDS" MAX_AGE_SECONDS=$((30 * 24 * 60 * 60))
((status == 0)) || fail "unexpected failure: $(cat "${WORK_DIR}/output")"
[[ -z "$(deleted)" ]] || fail "deleted inside a 30 day window: $(deleted)"

# NEW is 3 hours old at this time. Read as octal, 021600 is 9088 seconds, which would
# delete NEW, and the padded epoch is not valid octal at all.
run_purge "reads zero-padded values as decimal" MAX_AGE_SECONDS=021600 PURGE_NOW_EPOCH=0$((NOW - 3 * 60 * 60 + 1))
((status == 0)) || fail "unexpected failure: $(cat "${WORK_DIR}/output")"
[[ "$(deleted)" == "${OLD_FRACTION} " ]] || fail "deleted with a zero-padded window: $(deleted)"

# Octal rejects 08 outright.
run_purge "accepts zero-padded digits octal rejects" MAX_AGE_SECONDS=08
((status == 0)) || fail "unexpected failure: $(cat "${WORK_DIR}/output")"
[[ "$(deleted)" == "${OLD} ${OLD_FRACTION} ${NEW} " ]] || fail "deleted with an 8 second window: $(deleted)"

run_purge "skips when not configured" TEST_TERRAFORM_STATE_RESOURCE_GROUP= TEST_TERRAFORM_STATE_STORAGE_ACCOUNT=
((status == 0)) || fail "unconfigured purge must succeed"
[[ ! -s "${WORK_DIR}/calls" ]] || fail "unconfigured purge must not call Azure"

expect_rejected "missing group" "TEST_TERRAFORM_STATE_RESOURCE_GROUP is required" TEST_TERRAFORM_STATE_RESOURCE_GROUP=
expect_rejected "missing account" "TEST_TERRAFORM_STATE_STORAGE_ACCOUNT is required" TEST_TERRAFORM_STATE_STORAGE_ACCOUNT=
expect_rejected "invalid account" "must be 3 to 24 lowercase" "TEST_TERRAFORM_STATE_STORAGE_ACCOUNT=Bad;name"
expect_rejected "invalid group" "must be an Azure resource group name" "TEST_TERRAFORM_STATE_RESOURCE_GROUP=rg name"
expect_rejected "group ending in a period" "must be an Azure resource group name" "TEST_TERRAFORM_STATE_RESOURCE_GROUP=rg."
for group in radtest-shared samplestest-shared tfrgshared RadTest-Shared; do
    expect_rejected "group ${group}" "which the scheduled purge deletes" "TEST_TERRAFORM_STATE_RESOURCE_GROUP=${group}"
done
expect_rejected "invalid age" "must be whole seconds" "MAX_AGE_SECONDS=6*60*60"

run_purge "continues after a failed delete" MOCK_DELETE_FAILS="${OLD}"
((status != 0)) || fail "a failed delete must fail the step"
[[ "$(deleted)" == "${OLD} ${OLD_FRACTION} " ]] || fail "must still try every container: $(deleted)"
grep -Fq -- ":x: ${OLD}" "${WORK_DIR}/summary" || fail "summary must report the failed delete"

run_purge "fails when listing fails" MOCK_LIST_FAILS=true
((status != 0)) || fail "a failed list must fail the step"
[[ -z "$(deleted)" ]] || fail "must not delete after a failed list"

cat >"${WORK_DIR}/containers.json" <<JSON
[
  {"name": "${OLD}", "lastModifiedTime": "2026-01-01T00:00:00+00:00"},
  {"name": "${OLD_FRACTION}", "lastModifiedTime": "2026-01-01T00:00:00-07:00"}
]
JSON
run_purge "refuses an unreadable timestamp"
((status != 0)) || fail "an unreadable timestamp must fail the step"
[[ -z "$(deleted)" ]] || fail "must not delete anything when a timestamp is unreadable: $(deleted)"

# The whole-group purge runs before the container purge, so its discovery step must
# skip the shared state group itself, even if a name slipped past validation.
yq -e -r '.jobs.purge_azure_resources.steps[] | select(.name == "Find old test resource groups") | .run' \
    "$(dirname "${SCRIPT}")/../workflows/purge-azure-test-resources.yaml" >"${WORK_DIR}/discover.sh"
cat >"${WORK_DIR}/bin/az" <<'MOCK'
#!/bin/bash
set -euo pipefail
[[ "$1 $2" == "group list" ]] || exit 0
printf '%s\tNone\n' radtest-old radtest-shared-state tfrgkeep rg-unrelated
MOCK
discover() {
    : >"${WORK_DIR}/summary"
    (cd "${WORK_DIR}" && rm -f groups.txt && env -i PATH="${WORK_DIR}/bin:${PATH}" HOME="${HOME}" \
        GITHUB_STEP_SUMMARY="${WORK_DIR}/summary" AZURE_RG_DELETE_LIST_FILE=groups.txt \
        VALID_RESOURCE_WINDOW='6*60*60' AZURE_SUBSCRIPTIONID_TESTS=sub "$@" \
        bash -e "${WORK_DIR}/discover.sh" >/dev/null) || fail "discovery failed"
    LC_ALL=C sort "${WORK_DIR}/groups.txt" | tr '\n' ' '
}
[[ "$(discover TEST_TERRAFORM_STATE_RESOURCE_GROUP=RadTest-Shared-State)" == "radtest-old tfrgkeep " ]] ||
    fail "discovery must skip the shared state group in any case: $(cat "${WORK_DIR}/groups.txt")"
grep -Fq ":lock: radtest-shared-state" "${WORK_DIR}/summary" || fail "summary must show the kept group"
[[ "$(discover)" == "radtest-old radtest-shared-state tfrgkeep " ]] ||
    fail "discovery without the variable must keep today's behavior: $(cat "${WORK_DIR}/groups.txt")"

echo "PASS: purge-terraform-state-containers"
