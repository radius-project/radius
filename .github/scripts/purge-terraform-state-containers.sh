#!/usr/bin/env bash

# ============================================================================
# Deletes Terraform state containers that Test_TerraformCloudBackend_AzureRM
# left in the shared state storage account, for example after a crashed run.
# Only containers named tfstate-<20 hex> and older than MAX_AGE_SECONDS are
# deleted. Does nothing when the shared account is not configured.
# ============================================================================

set -euo pipefail

readonly CONTAINER_PATTERN='^tfstate-[0-9a-f]{20}$'
readonly RESOURCE_GROUP="${TEST_TERRAFORM_STATE_RESOURCE_GROUP:-}"
readonly STORAGE_ACCOUNT="${TEST_TERRAFORM_STATE_STORAGE_ACCOUNT:-}"
MAX_AGE_SECONDS="${MAX_AGE_SECONDS:-21600}"
NOW_EPOCH="${PURGE_NOW_EPOCH:-$(date +%s)}"
readonly SUMMARY_FILE="${GITHUB_STEP_SUMMARY:-/dev/null}"

fail() {
    echo "::error::$*" >&2
    exit 1
}

if [[ -z "${RESOURCE_GROUP}" && -z "${STORAGE_ACCOUNT}" ]]; then
    echo "Shared Terraform state storage account is not configured; nothing to purge."
    exit 0
fi
[[ -n "${RESOURCE_GROUP}" ]] ||
    fail "TEST_TERRAFORM_STATE_RESOURCE_GROUP is required when TEST_TERRAFORM_STATE_STORAGE_ACCOUNT is set."
[[ -n "${STORAGE_ACCOUNT}" ]] ||
    fail "TEST_TERRAFORM_STATE_STORAGE_ACCOUNT is required when TEST_TERRAFORM_STATE_RESOURCE_GROUP is set."
# Same rules as azureSharedStateStorageFromEnv in the functional test.
[[ "${RESOURCE_GROUP}" =~ ^[-A-Za-z0-9_.()]{0,89}[-A-Za-z0-9_()]$ ]] ||
    fail "TEST_TERRAFORM_STATE_RESOURCE_GROUP must be an Azure resource group name."
[[ ! "${RESOURCE_GROUP,,}" =~ ^(radtest-|samplestest-|tfrg) ]] ||
    fail "TEST_TERRAFORM_STATE_RESOURCE_GROUP must not start with radtest-, samplestest- or tfrg, which the scheduled purge deletes."
[[ "${STORAGE_ACCOUNT}" =~ ^[a-z0-9]{3,24}$ ]] ||
    fail "TEST_TERRAFORM_STATE_STORAGE_ACCOUNT must be 3 to 24 lowercase letters and digits."
[[ "${MAX_AGE_SECONDS}" =~ ^[0-9]+$ && "${NOW_EPOCH}" =~ ^[0-9]+$ ]] ||
    fail "MAX_AGE_SECONDS and PURGE_NOW_EPOCH must be whole seconds."
# 10# keeps a zero-padded value decimal; Bash arithmetic reads a leading 0 as octal.
readonly MAX_AGE_SECONDS=$((10#${MAX_AGE_SECONDS}))
readonly NOW_EPOCH=$((10#${NOW_EPOCH}))
readonly CUTOFF_EPOCH=$((NOW_EPOCH - MAX_AGE_SECONDS))

containers="$(az storage container-rm list \
    --resource-group "${RESOURCE_GROUP}" --storage-account "${STORAGE_ACCOUNT}" --output json)"

# Azure reports UTC as +00:00, sometimes with fractional seconds. Any other
# format makes jq fail, so nothing is deleted on a timestamp it cannot read.
stale="$(jq -r --arg pattern "${CONTAINER_PATTERN}" --argjson cutoff "${CUTOFF_EPOCH}" '
    .[]
    | select(.name | test($pattern))
    | select((.lastModifiedTime | sub("\\.[0-9]+"; "") | sub("\\+00:00$"; "Z") | fromdateiso8601) < $cutoff)
    | .name' <<<"${containers}")"

echo "## Terraform state containers in ${STORAGE_ACCOUNT}" >>"${SUMMARY_FILE}"
failed=0
deleted=0
while IFS= read -r name; do
    [[ -n "${name}" ]] || continue
    if az storage container-rm delete --resource-group "${RESOURCE_GROUP}" \
        --storage-account "${STORAGE_ACCOUNT}" --name "${name}" --yes; then
        echo " * :wastebasket: ${name}" >>"${SUMMARY_FILE}"
        deleted=$((deleted + 1))
    else
        echo "::warning::Could not delete Terraform state container ${name}."
        echo " * :x: ${name}" >>"${SUMMARY_FILE}"
        failed=1
    fi
done <<<"${stale}"

echo "Deleted ${deleted} Terraform state container(s) older than ${MAX_AGE_SECONDS} seconds."
((failed == 0)) || fail "Some Terraform state containers could not be deleted."
