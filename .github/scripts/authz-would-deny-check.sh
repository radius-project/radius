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
# Authorization Dry-Run Would-Deny Check
#
# Fails when a Radius component logged that an authorization check would deny
# a request (the authzWouldDeny log field from pkg/authz). Run it after the
# functional tests on an installation with global.rbac.dryRun=true to catch
# false positives before enforcement is turned on.
#
# With --mode enforce it instead fails on requests that enforce rejected (the
# authzDenied log field), which catches background denials that no test
# observes, and startup verification requires enforce.
#
# By default it reads current and previous container logs from every Radius
# pod (labeled app.kubernetes.io/part-of=radius) in the radius-system namespace.
# Other pods, such as Contour, log no authorization decisions and are skipped.
# With --logs-dir it scans saved log files instead; add --cluster to scan both. --require-dry-run also reads the cluster
# and requires current startup logs from all four Radius components. With
# --collector-dir, startup evidence comes from a completed collector's files
# matching each current pod UID and container restart count.
#
# Known, tracked would-deny lines can be listed in an allowlist file. Each
# non-comment line is "<issue> [modes=<mode>[,<mode>]] <pattern>", where
# <issue> is a GitHub issue URL or owner/repo#number and <pattern> is an
# extended regular expression matched against the log line. An entry applies
# only in the modes it lists; without modes= it applies only in dryRun, so a
# dryRun diagnostic never hides a request that enforce rejected.
#
# Exit codes: 0 no unexpected would-deny lines, 1 would-deny lines found,
# 2 usage, collection, scan, or dry-run verification error.
# ============================================================================

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly SCRIPT_DIR
readonly WOULD_DENY_PATTERN='authzWouldDeny"?[[:space:]]*[:=][[:space:]]*"?true'
readonly DENIED_PATTERN='authzDenied"?[[:space:]]*[:=][[:space:]]*"?true'
readonly ISSUE_PATTERN='^(https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/issues/[0-9]+|[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+#[0-9]+)$'
# One line per pod: "<pod>\t<uid>\tpart-of=<label>\tspec=<container> ...\t<container>=<restartCount> ...".
# The label and spec fields have prefixes so an empty value does not produce an empty field.
# spec lists declared containers, which exist before the pod reports container statuses.
readonly PODS_JSONPATH='{range .items[*]}{.metadata.name}{"\t"}{.metadata.uid}{"\t"}part-of={.metadata.labels.app\.kubernetes\.io/part-of}{"\t"}spec={range .spec.containers[*]}{.name}{" "}{end}{"\t"}{range .status.containerStatuses[*]}{.name}{"="}{.restartCount}{" "}{end}{"\n"}{end}'

NAMESPACE="${AUTHZ_NAMESPACE:-radius-system}"
ALLOWLIST="${AUTHZ_WOULD_DENY_ALLOWLIST:-${SCRIPT_DIR}/authz-would-deny-allowlist.txt}"
ALLOWLIST_REQUIRED=false
SCAN_CLUSTER=false
REQUIRE_STARTUP=false
REQUIRE_DRY_RUN_FLAG=false
MODE=dryRun
COLLECTOR_DIR=""
readonly RADIUS_COMPONENTS=(ucp applications-rp dynamic-rp controller)
LOG_DIRS=()
ALLOW_ISSUES=()
ALLOW_PATTERNS=()
readonly MODES_PATTERN='^modes=(dryRun|enforce)(,(dryRun|enforce))?$'

usage() {
    cat <<EOF
Usage: $(basename "$0") [--mode dryRun|enforce] [--namespace NAME] [--allowlist FILE] [--logs-dir DIR]... [--collector-dir DIR] [--cluster] [--require-startup | --require-dry-run]

  --mode MODE       dryRun (default) scans for would-deny lines; enforce scans for denied lines.

  --namespace NAME  Namespace to read pod logs from (default: radius-system, env: AUTHZ_NAMESPACE).
  --allowlist FILE  Allowlist of tracked lines; entries apply only in their modes (env: AUTHZ_WOULD_DENY_ALLOWLIST).
  --logs-dir DIR    Scan log files under DIR instead of the cluster. Repeatable.
  --collector-dir DIR  Scan completed collector logs; use matching current container files for startup evidence.
  --cluster         Also scan cluster pod logs when --logs-dir is set.
  --require-startup  Verify all four Radius components' current startup logs report MODE. Implies --cluster.
  --require-dry-run  --require-startup for --mode dryRun.
EOF
}

die() {
    echo "error: $*" >&2
    exit 2
}

trim() {
    local value="$1"
    value="${value#"${value%%[![:space:]]*}"}"
    value="${value%"${value##*[![:space:]]}"}"
    printf '%s' "${value}"
}

load_allowlist() {
    if [[ ! -f "${ALLOWLIST}" ]]; then
        [[ "${ALLOWLIST_REQUIRED}" != true ]] || die "allowlist not found: ${ALLOWLIST}"
        return 0
    fi

    local line line_no=0 issue pattern status modes
    while IFS= read -r line || [[ -n "${line}" ]]; do
        ((++line_no))
        line="$(trim "${line}")"
        [[ -z "${line}" || "${line}" == \#* ]] && continue

        issue="${line%%[[:space:]]*}"
        pattern="$(trim "${line#"${issue}"}")"
        [[ "${issue}" =~ ${ISSUE_PATTERN} ]] \
            || die "${ALLOWLIST}:${line_no}: entry must start with an issue reference (https://github.com/OWNER/REPO/issues/N or OWNER/REPO#N)"
        modes=modes=dryRun
        if [[ "${pattern}" == modes=* ]]; then
            modes="${pattern%%[[:space:]]*}"
            pattern="$(trim "${pattern#"${modes}"}")"
            [[ "${modes}" =~ ${MODES_PATTERN} ]] \
                || die "${ALLOWLIST}:${line_no}: modes must list dryRun, enforce, or both: ${modes}"
        fi
        [[ -n "${pattern}" ]] || die "${ALLOWLIST}:${line_no}: entry is missing a pattern"

        status=0
        grep -Eq -- "${pattern}" </dev/null || status=$?
        [[ "${status}" -le 1 ]] || die "${ALLOWLIST}:${line_no}: invalid pattern: ${pattern}"

        [[ ",${modes#modes=}," == *",${MODE},"* ]] || continue
        ALLOW_ISSUES+=("${issue}")
        ALLOW_PATTERNS+=("${pattern}")
    done <"${ALLOWLIST}"
}

# grep returns 1 for no matches, but 2 for an unreadable file or other error.
# Do not use -q: it can return success before discovering an I/O error.
match_lines() {
    local pattern="$1" file="$2" output="$3" status=0
    grep -Ea -- "${pattern}" "${file}" >"${output}" || status=$?
    [[ "${status}" -le 1 ]] || die "could not scan log file: ${file}"
}

verify_dry_run() {
    local pod="$1" uid="$2" container="$3" restarts="$4" line
    local startup_file="${WORK_DIR}/component.log"
    if [[ -n "${COLLECTOR_DIR}" ]]; then
        [[ -n "${uid}" && "${restarts}" =~ ^[0-9]+$ ]] \
            || die "missing current container identity for ${pod}/${container}"
        startup_file="${COLLECTOR_DIR}/${pod}.${uid}.${container}.${restarts}.log"
        [[ -f "${startup_file}" ]] \
            || die "collector log not found for ${pod}/${container}: ${startup_file}"
    else
        kubectl logs "${pod}" --namespace "${NAMESPACE}" --container "${container}" \
            >"${startup_file}" \
            || die "could not read current logs for ${pod}/${container}"
    fi
    match_lines 'authz mode=[[:alnum:]_]+' \
        "${startup_file}" "${WORK_DIR}/startup.log"
    [[ -s "${WORK_DIR}/startup.log" ]] \
        || die "missing authz startup log for ${pod}/${container}"
    while IFS= read -r line; do
        [[ "${line}" =~ authz\ mode=${MODE}([^[:alnum:]_]|$) ]] \
            || die "${pod}/${container} did not start in ${MODE}: ${line}"
    done <"${WORK_DIR}/startup.log"
}

collect_cluster_logs() {
    local out_dir="$1" pods pod uid part_of declared containers entry container restarts total=0
    local component verified=" "
    command -v kubectl >/dev/null || die "kubectl is required to read pod logs"
    pods="$(kubectl get pods --namespace "${NAMESPACE}" --output "jsonpath=${PODS_JSONPATH}")" \
        || die "could not list pods in namespace ${NAMESPACE}"
    [[ -n "${pods//[[:space:]]/}" ]] || die "no pods found in namespace ${NAMESPACE}"

    mkdir -p "${out_dir}"
    while IFS=$'\t' read -r pod uid part_of declared containers; do
        [[ -n "${pod}" ]] || continue
        if [[ "${part_of}" != "part-of=radius" ]]; then
            # A Radius component without the label would otherwise be skipped silently. Check
            # declared containers too: a starting pod reports no container statuses yet.
            for entry in ${declared#spec=} ${containers}; do
                for component in "${RADIUS_COMPONENTS[@]}"; do
                    [[ "${entry%%=*}" != "${component}" ]] \
                        || die "pod ${pod} runs Radius component ${component} without the app.kubernetes.io/part-of=radius label"
                done
            done
            continue
        fi
        ((++total))

        kubectl logs "${pod}" --namespace "${NAMESPACE}" \
            --all-containers --prefix >"${out_dir}/${pod}.log" \
            || die "could not read logs for pod ${pod}"

        for entry in ${containers}; do
            container="${entry%%=*}"
            restarts="${entry#*=}"
            if [[ "${REQUIRE_STARTUP}" == true ]]; then
                for component in "${RADIUS_COMPONENTS[@]}"; do
                    if [[ "${container}" == "${component}" ]]; then
                        verify_dry_run "${pod}" "${uid}" "${container}" "${restarts}"
                        verified+="${component} "
                    fi
                done
            fi
            [[ "${restarts}" =~ ^[0-9]+$ && "${restarts}" -gt 0 ]] || continue
            kubectl logs "${pod}" --namespace "${NAMESPACE}" --container "${container}" --previous \
                >>"${out_dir}/${pod}.previous.log" \
                || die "could not read previous logs for container ${container} in pod ${pod}"
        done
    done <<<"${pods}"

    ((total > 0)) || die "no Radius pods found in namespace ${NAMESPACE}"
    if [[ "${REQUIRE_STARTUP}" == true ]]; then
        for component in "${RADIUS_COMPONENTS[@]}"; do
            [[ "${verified}" == *" ${component} "* ]] \
                || die "missing Radius component: ${component}"
        done
        echo "Verified ${MODE} startup for all four Radius components."
    fi
    echo "Read logs from ${total} pod(s) in namespace ${NAMESPACE}."
}

# Prints the issue for the first allowlist entry that matches the line.
allowlisted_issue() {
    local i
    for i in "${!ALLOW_PATTERNS[@]}"; do
        if grep -Eq -- "${ALLOW_PATTERNS[i]}" <<<"$1"; then
            printf '%s' "${ALLOW_ISSUES[i]}"
            return 0
        fi
    done
    return 1
}

source_label() {
    local rel="${1#"$2"/}"
    case "${rel}" in
        *.previous.log) printf '%s (previous)' "${rel%.previous.log}" ;;
        *.log) printf '%s' "${rel%.log}" ;;
        *) printf '%s' "${rel}" ;;
    esac
}

FOUND=0
ALLOWED=0

scan_dir() {
    local dir="$1" file label line issue
    find "${dir}" -type f -print0 >"${WORK_DIR}/files" \
        || die "could not enumerate logs in ${dir}"
    [[ -s "${WORK_DIR}/files" ]] \
        || die "no log files found in ${dir}"
    while IFS= read -r -d '' file; do
        label="$(source_label "${file}" "${dir}")"
        match_lines "${SCAN_PATTERN}" "${file}" "${WORK_DIR}/matches"
        while IFS= read -r line; do
            if issue="$(allowlisted_issue "${line}")"; then
                echo "allowed (${issue}): ${label}: ${line}"
                ((++ALLOWED))
            else
                echo "${FINDING}: ${label}: ${line}"
                ((++FOUND))
            fi
        done <"${WORK_DIR}/matches"
    done <"${WORK_DIR}/files"
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --namespace)
            [[ $# -ge 2 ]] || die "--namespace requires a value"
            NAMESPACE="$2"
            shift 2
            ;;
        --allowlist)
            [[ $# -ge 2 ]] || die "--allowlist requires a value"
            ALLOWLIST="$2"
            ALLOWLIST_REQUIRED=true
            shift 2
            ;;
        --logs-dir)
            [[ $# -ge 2 ]] || die "--logs-dir requires a value"
            LOG_DIRS+=("${2%/}")
            shift 2
            ;;
        --collector-dir)
            [[ $# -ge 2 && -n "$2" ]] \
                || die "--collector-dir requires a value"
            [[ -z "${COLLECTOR_DIR}" ]] \
                || die "--collector-dir may only be specified once"
            COLLECTOR_DIR="${2%/}"
            LOG_DIRS+=("${COLLECTOR_DIR}")
            shift 2
            ;;
        --mode)
            [[ $# -ge 2 ]] || die "--mode requires a value"
            [[ "$2" == dryRun || "$2" == enforce ]] || die "--mode must be dryRun or enforce: $2"
            MODE="$2"
            shift 2
            ;;
        --cluster)
            SCAN_CLUSTER=true
            shift
            ;;
        --require-startup)
            REQUIRE_STARTUP=true
            SCAN_CLUSTER=true
            shift
            ;;
        --require-dry-run)
            REQUIRE_STARTUP=true
            REQUIRE_DRY_RUN_FLAG=true
            SCAN_CLUSTER=true
            shift
            ;;
        -h | --help)
            usage
            exit 0
            ;;
        *)
            usage >&2
            die "unknown argument: $1"
            ;;
    esac
done

[[ "${REQUIRE_DRY_RUN_FLAG}" != true || "${MODE}" == dryRun ]] \
    || die "--require-dry-run requires --mode dryRun; use --require-startup"
if [[ "${MODE}" == enforce ]]; then
    SCAN_PATTERN="${DENIED_PATTERN}"
    FINDING=denied
    FINDING_TEXT="authorization denied"
    FINDING_HINT="Enforce rejected these requests."
else
    SCAN_PATTERN="${WOULD_DENY_PATTERN}"
    FINDING=would-deny
    FINDING_TEXT="authorization would-deny"
    FINDING_HINT="In dry-run mode these requests would be rejected under enforcement."
fi
readonly SCAN_PATTERN FINDING FINDING_TEXT FINDING_HINT

[[ "${#LOG_DIRS[@]}" -gt 0 ]] || SCAN_CLUSTER=true
for dir in "${LOG_DIRS[@]+"${LOG_DIRS[@]}"}"; do
    [[ -d "${dir}" ]] || die "logs directory not found: ${dir}"
done
if [[ -n "${COLLECTOR_DIR}" ]]; then
    [[ -f "${COLLECTOR_DIR}/complete" ]] \
        || die "collector completion marker not found: ${COLLECTOR_DIR}/complete"
fi

load_allowlist

WORK_DIR="$(mktemp -d)"
readonly WORK_DIR
trap 'rm -rf "${WORK_DIR}"' EXIT

if [[ "${SCAN_CLUSTER}" == true ]]; then
    collect_cluster_logs "${WORK_DIR}/cluster"
    LOG_DIRS+=("${WORK_DIR}/cluster")
fi

for dir in "${LOG_DIRS[@]}"; do
    scan_dir "${dir}"
done

if [[ "${FOUND}" -gt 0 ]]; then
    echo ""
    echo "Found ${FOUND} ${FINDING_TEXT} log line(s). ${FINDING_HINT}"
    echo "Each line is a bug: fix the check or the caller. ${ALLOWLIST} is only for tracked diagnostics that no fix removes."
    exit 1
fi

if [[ "${ALLOWED}" -gt 0 ]]; then
    echo "No ${FINDING_TEXT} log lines found (${ALLOWED} allowlisted)."
else
    echo "No ${FINDING_TEXT} log lines found."
fi
