#!/bin/bash
# Copyright 2026 The Radius Authors.
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

# Run a command while collecting every observed Radius container incarnation.
# Requires Bash, jq, kubectl, and Perl. AUTHZ_LOG_DIR must be a new directory.
# The namespace must already have pods unless AUTHZ_ALLOW_EMPTY_NAMESPACE=true,
# which a command that installs Radius itself sets; the pod watch then collects
# every component the command starts.

set -euo pipefail

# Give each background job its own process group, including on macOS where
# setsid is not installed. Workers disable monitor mode for their descendants.
set -m

OUTPUT="${AUTHZ_LOG_DIR-dist/authz-logs}"
NAMESPACE="${AUTHZ_NAMESPACE-radius-system}"
ALLOW_EMPTY="${AUTHZ_ALLOW_EMPTY_NAMESPACE-false}"
WORK_DIR=""
WATCH_PID=""
EVENT_BUFFER=""
PIDS=()
KEYS=()
PODS=()
CONTAINERS=()
STREAM_PIDS=()
LOST=()
ACTIVE=()
RUNNING=()

die() {
    echo "authz log collection failed: $*" >&2
    exit 2
}

spawn() {
    "$@" &
    SPAWN_PID=$!
    PIDS+=("${SPAWN_PID}")
}

finished() {
    ! kill -0 "$1" 2>/dev/null
}

exit_status() {
    JOB_STATUS=0
    wait "$1" || JOB_STATUS=$?
}

bounded() {
    local pid deadline
    spawn "$@"
    pid="${SPAWN_PID}"
    deadline=$((SECONDS + 30))
    while ! finished "${pid}"; do
        [[ "${SECONDS}" -lt "${deadline}" ]] ||
            die "kubectl timed out after 30 seconds"
        sleep .1
    done
    exit_status "${pid}"
    BOUNDED_STATUS="${JOB_STATUS}"
    stop "${pid}"
    unset "PIDS[$((${#PIDS[@]} - 1))]"
}

run_bounded() {
    bounded "$@"
    [[ "${BOUNDED_STATUS}" -eq 0 ]] ||
        die "kubectl exited with status ${BOUNDED_STATUS}"
}

stop() {
    local pid="$1" attempt
    if kill -0 -- "-${pid}" 2>/dev/null; then
        kill -TERM -- "-${pid}" ||
            ! kill -0 -- "-${pid}" 2>/dev/null
        for ((attempt = 0; attempt < 30; attempt++)); do
            kill -0 -- "-${pid}" 2>/dev/null || break
            sleep .1
        done
        if kill -0 -- "-${pid}" 2>/dev/null; then
            kill -KILL -- "-${pid}" ||
                ! kill -0 -- "-${pid}" 2>/dev/null
        fi
    fi
    # Signals sent by this script are expected during cleanup.
    wait "${pid}" || :
}

# shellcheck disable=SC2329 # Invoked by the EXIT trap.
cleanup() {
    local status=$? i
    trap - EXIT INT TERM
    # Bash 3.2 treats empty arrays as unset under nounset.
    if [[ -n "${PIDS[*]:-}" ]]; then
        for ((i = ${#PIDS[@]} - 1; i >= 0; i--)); do
            stop "${PIDS[i]}"
        done
    fi
    if [[ -n "${WORK_DIR}" ]]; then
        rm -rf "${WORK_DIR}"
    fi
    exit "${status}"
}

trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'die "command failed at line ${LINENO}"' ERR
set -E

inventory() {
    # kubectl's generic JSON list drops the API list's resourceVersion.
    run_bounded kubectl get --raw "${PODS_URL}" \
        --request-timeout=20s >"${WORK_DIR}/inventory.json"
    jq -e '.items | type == "array"' \
        "${WORK_DIR}/inventory.json" >/dev/null
}

# A pod deleted before kubectl attaches to its logs, such as by an uninstall
# the command runs, returns NotFound before any line is read; the logs it had
# are already in the snapshot. Accept only that case, and only once the pod
# with this UID is gone. Any other failure could have lost streamed lines.
pod_deleted() {
    local name="$1" uid="$2" errors="$3" current
    grep -F "(NotFound)" "${errors}" >/dev/null || return 1
    run_bounded kubectl get pod "${name}" --namespace "${NAMESPACE}" \
        --ignore-not-found --request-timeout=20s -o json \
        >"${WORK_DIR}/deleted.json"
    current="$(jq -r '.metadata.uid' "${WORK_DIR}/deleted.json")"
    [[ "${current}" != "${uid}" ]]
}

# Returns 1 without collecting when the pod was deleted first.
log_snapshot() {
    local path="$1" name="$2" uid="$3"
    shift 3
    bounded kubectl "$@" --request-timeout=20s \
        >>"${path}" 2>"${WORK_DIR}/snapshot.err"
    [[ "${BOUNDED_STATUS}" -ne 0 ]] || return 0
    cat "${WORK_DIR}/snapshot.err" >&2
    pod_deleted "${name}" "${uid}" "${WORK_DIR}/snapshot.err" ||
        die "kubectl exited with status ${BOUNDED_STATUS}"
    return 1
}

follow() {
    local key="$1" path="$2"
    shift 2
    spawn kubectl "$@" --follow \
        >>"${path}" 2>"${WORK_DIR}/stream.${key}.err"
}

observe() {
    local pod="$1" deleted="${2:-false}"
    local name uid rows container restart state key path i index key_count
    name="$(jq -er '.metadata.name |
        select(test("^[a-z0-9][a-z0-9.-]*$"))' <<<"${pod}")"
    uid="$(jq -er '.metadata.uid |
        select(test("^[a-zA-Z0-9-]+$"))' <<<"${pod}")"
    # Only Radius components log authorization decisions. Other pods in the
    # namespace, such as Contour, are skipped so their missing logs cannot
    # fail collection. Like authz-would-deny-check.sh, fail on a Radius
    # component without the label rather than skip it silently.
    if ! jq -e '.metadata.labels["app.kubernetes.io/part-of"] == "radius"' \
        <<<"${pod}" >/dev/null; then
        container="$(jq -r '
            [(.spec.containers // [])[].name,
             (.status.containerStatuses // [])[].name] |
            map(select(IN("ucp", "applications-rp", "dynamic-rp",
                "controller"))) | first // empty' <<<"${pod}")"
        [[ -z "${container}" ]] ||
            die "pod ${name} runs Radius component ${container} without the app.kubernetes.io/part-of=radius label"
        return 0
    fi
    for i in "${!KEYS[@]}"; do
        if [[ "${KEYS[i]}" == "${uid}."* ]]; then
            ACTIVE[i]=false
        fi
    done
    rows="$(jq -r '
        [.status.containerStatuses // [],
         .status.initContainerStatuses // [],
         .status.ephemeralContainerStatuses // []] | add | .[] |
        if (.name | type == "string" and
                test("^[a-z0-9][a-z0-9.-]*$")) and
            (.restartCount | type == "number" and . >= 0 and
                . == floor)
        then [.name, .restartCount,
            (if .state.running then "running"
             elif .state.terminated then "terminated"
             else "waiting" end)] | @tsv
        else error("invalid container status") end' <<<"${pod}")"
    while IFS=$'\t' read -r container restart state; do
        [[ -n "${container}" ]] || continue
        key="${uid}.${container}.${restart}"
        path="${OUTPUT}/${name}.${key}.log"
        local args=(logs "${name}" --namespace "${NAMESPACE}"
            --container "${container}" --timestamps=true --tail=-1)
        if [[ "${restart}" -gt 0 &&
            ! -f "${WORK_DIR}/previous.${key}" ]]; then
            log_snapshot "${path%.log}.previous.log" "${name}" "${uid}" \
                "${args[@]}" --previous || return 0
            touch "${WORK_DIR}/previous.${key}"
        fi
        [[ "${state}" != waiting ]] || continue
        key_count=0
        if [[ -n "${KEYS[*]:-}" ]]; then
            key_count="${#KEYS[@]}"
        fi
        index="${key_count}"
        for i in "${!KEYS[@]}"; do
            if [[ "${KEYS[i]}" == "${key}" ]]; then
                index="${i}"
                break
            fi
        done
        if [[ "${index}" -eq "${key_count}" ]]; then
            log_snapshot "${path}" "${name}" "${uid}" "${args[@]}" ||
                return 0
            follow "${key}" "${path}" "${args[@]}"
            KEYS+=("${key}")
            PODS+=("${name}")
            CONTAINERS+=("${container}")
            STREAM_PIDS+=("${SPAWN_PID}")
        fi
        ACTIVE[index]=true
        [[ "${deleted}" == false ]] || ACTIVE[index]=false
        RUNNING[index]=false
        [[ "${state}" != running ]] || RUNNING[index]=true
    done <<<"${rows}"
}

# Bound raw input before jq can buffer an unfinished object or string.
# shellcheck disable=SC2329 # Invoked in the background by watch_pods.
limit_watch_input() {
    LC_ALL=C perl -e '
        use strict;
        use warnings;
        $| = 1;
        my ($size, $depth, $string, $escape) = (0, 0, 0, 0);
        while (1) {
            my $read = sysread(STDIN, my $chunk, 65536);
            defined($read) or die "cannot read pod watch: $!\n";
            last if $read == 0;
            # Count each run of bytes that cannot change the state at once,
            # so large strings and padding do not cost one loop per byte.
            while ($chunk =~ /\G(?:([ \t\r\n]+)|([^ \t\r\n"\\{}\[\]]+)|(.))/gs) {
                my ($space, $plain, $char) = ($1, $2, $3);
                if (!defined $char) {
                    next if !$size && defined $space;
                    ($size += length($space // $plain)) <= 16777216
                        or die "pod watch object exceeded 16 MiB\n";
                    # An escape applies only to the first byte of the run.
                    $escape = 0;
                    next;
                }
                ++$size <= 16777216
                    or die "pod watch object exceeded 16 MiB\n";
                if ($string) {
                    if ($escape) { $escape = 0; }
                    elsif ($char eq "\\") { $escape = 1; }
                    elsif ($char eq "\"") { $string = 0; }
                } elsif ($char eq "\"") {
                    $string = 1;
                } elsif ($char eq "{" || $char eq "[") {
                    ++$depth;
                } elsif ($char eq "}" || $char eq "]") {
                    --$depth;
                    $size = 0 if $depth == 0;
                }
            }
            print $chunk or die "cannot forward pod watch: $!\n";
        }
    '
}

# shellcheck disable=SC2329 # Invoked as a background job by spawn.
watch_pods() {
    set +m
    trap - ERR EXIT INT TERM
    local source limiter parser status=0 source_status=0 limit_status=0
    kubectl get --raw "$1" --request-timeout=0 \
        >"${WORK_DIR}/watch-pipe" &
    source=$!
    limit_watch_input <"${WORK_DIR}/watch-pipe" \
        >"${WORK_DIR}/parse-pipe" &
    limiter=$!
    jq --unbuffered -c . <"${WORK_DIR}/parse-pipe" &
    parser=$!
    # Stop only the source first. jq must consume EOF and reject truncated
    # JSON before final collection can be marked complete.
    trap '
        if finished "${source}"; then
            echo "pod watch source ended before final collection" >&2
            status=2
        else
            kill -TERM "${source}" || ! kill -0 "${source}" 2>/dev/null
        fi
        wait "${source}" || :
        wait "${limiter}" || status=$?
        wait "${parser}" || status=$?
        exit "${status}"
    ' TERM
    wait "${parser}" || status=$?
    if ! finished "${source}"; then
        kill -TERM "${source}" || ! kill -0 "${source}" 2>/dev/null
    fi
    wait "${source}" || source_status=$?
    wait "${limiter}" || limit_status=$?
    [[ "${status}" -ne 0 ]] || status="${limit_status}"
    [[ "${status}" -ne 0 ]] || status="${source_status}"
    return "${status}"
}

finish_watch() {
    local attempt
    check_watch
    kill -TERM "${WATCH_PID}"
    for ((attempt = 0; attempt < 50; attempt++)); do
        finished "${WATCH_PID}" && break
        sleep .1
    done
    finished "${WATCH_PID}" || die "pod watch reader did not stop"
    exit_status "${WATCH_PID}"
    [[ "${JOB_STATUS}" -eq 0 ]] ||
        die "pod watch failed during final collection: ${JOB_STATUS}"
}

drain_events() {
    local line event kind pod
    while true; do
        line=""
        if IFS= read -r line <&3; then
            event="${EVENT_BUFFER}${line}"
            EVENT_BUFFER=""
            [[ "${#event}" -le 16777216 ]] ||
                die "pod watch object exceeded 16 MiB"
            kind="$(jq -er '.type' <<<"${event}")"
            case "${kind}" in
                ADDED | MODIFIED | DELETED)
                    pod="$(jq -ce '.object' <<<"${event}")"
                    if [[ "${kind}" == DELETED ]]; then
                        observe "${pod}" true
                    else
                        observe "${pod}"
                    fi
                    ;;
                *) die "unexpected pod watch event: ${event}" ;;
            esac
        else
            # A regular-file reader can reach EOF midway through a jq write.
            EVENT_BUFFER+="${line}"
            [[ "${#EVENT_BUFFER}" -le 16777216 ]] ||
                die "pod watch object exceeded 16 MiB"
            break
        fi
    done
}

check_watch() {
    if finished "${WATCH_PID}"; then
        exit_status "${WATCH_PID}"
        die "pod watch ended before the command: ${JOB_STATUS}"
    fi
}

check_streams() {
    local i key uid restart current path
    for i in "${!KEYS[@]}"; do
        [[ "${LOST[i]:-}" != true ]] || continue
        finished "${STREAM_PIDS[i]}" || continue
        exit_status "${STREAM_PIDS[i]}"
        if [[ "${JOB_STATUS}" -ne 0 ]]; then
            path="${WORK_DIR}/stream.${KEYS[i]}.err"
            cat "${path}" >&2
            pod_deleted "${PODS[i]}" "${KEYS[i]%%.*}" "${path}" ||
                die "log stream failed for ${PODS[i]}/${CONTAINERS[i]}: ${JOB_STATUS}"
            LOST[i]=true
            ACTIVE[i]=false
            RUNNING[i]=false
            continue
        fi
        if [[ "${ACTIVE[i]}" != true || "${RUNNING[i]}" != true ]]; then
            continue
        fi
        run_bounded kubectl get pod "${PODS[i]}" --namespace "${NAMESPACE}" \
            --ignore-not-found --request-timeout=20s -o json \
            >"${WORK_DIR}/current.json"
        key="${KEYS[i]}"
        uid="${key%%.*}"
        restart="${key##*.}"
        # Empty output is only accepted for an explicit NotFound. A failed
        # lookup above is fatal, not evidence that the container disappeared.
        current="$(jq -r --arg uid "${uid}" \
            --arg container "${CONTAINERS[i]}" --argjson restart "${restart}" '
            select(.metadata.uid == $uid) |
            [.status.containerStatuses // [],
             .status.initContainerStatuses // [],
             .status.ephemeralContainerStatuses // []] | add | .[] |
            select(.name == $container and .restartCount == $restart) |
            if .state.running then "running" else "stopped" end
            ' "${WORK_DIR}/current.json")"
        ACTIVE[i]=false
        RUNNING[i]=false
        [[ -n "${current}" ]] || continue
        ACTIVE[i]=true
        [[ "${current}" == running ]] || continue
        RUNNING[i]=true
        # Re-read without a timestamp cutoff: duplicate lines are harmless,
        # whereas equal-timestamp lines could otherwise be lost.
        path="${OUTPUT}/${PODS[i]}.${key}.log"
        follow "${key}" "${path}" logs "${PODS[i]}" \
            --namespace "${NAMESPACE}" --container "${CONTAINERS[i]}" \
            --timestamps=true --tail=-1
        STREAM_PIDS[i]="${SPAWN_PID}"
    done
}

finish() {
    local pod i uid attempt
    drain_events
    check_watch
    inventory
    jq -c '.items[]' "${WORK_DIR}/inventory.json" \
        >"${WORK_DIR}/final-pods"
    while IFS= read -r pod; do
        observe "${pod}"
        uid="$(jq -er '.metadata.uid' <<<"${pod}")"
        for i in "${!KEYS[@]}"; do
            if [[ "${KEYS[i]}" == "${uid}."* &&
                "${ACTIVE[i]}" == true ]]; then
                log_snapshot "${OUTPUT}/${PODS[i]}.${KEYS[i]}.log" \
                    "${PODS[i]}" "${uid}" \
                    logs "${PODS[i]}" --namespace "${NAMESPACE}" \
                    --container "${CONTAINERS[i]}" \
                    --timestamps=true --tail=-1 || :
            fi
        done
    done <"${WORK_DIR}/final-pods"
    finish_watch
    drain_events
    [[ -z "${EVENT_BUFFER}" ]] || die "incomplete JSON from pod watch"
    check_streams
    for i in "${!KEYS[@]}"; do
        [[ "${ACTIVE[i]}" == false && "${LOST[i]:-}" != true ]] || continue
        for ((attempt = 0; attempt < 50; attempt++)); do
            finished "${STREAM_PIDS[i]}" && break
            sleep .1
        done
        finished "${STREAM_PIDS[i]}" ||
            die "retired log stream did not stop: ${PODS[i]}/${CONTAINERS[i]}"
        exit_status "${STREAM_PIDS[i]}"
        [[ "${JOB_STATUS}" -eq 0 ]] ||
            die "retired log stream failed: ${PODS[i]}/${CONTAINERS[i]}"
    done
}

[[ $# -gt 0 ]] || die "Usage: $0 command [args...]"
for tool in jq kubectl perl; do
    command -v "${tool}" >/dev/null || die "${tool} is required"
done
[[ -n "${NAMESPACE}" ]] || die "AUTHZ_NAMESPACE must not be empty"
[[ "${ALLOW_EMPTY}" == true || "${ALLOW_EMPTY}" == false ]] ||
    die "AUTHZ_ALLOW_EMPTY_NAMESPACE must be true or false"
[[ -n "${OUTPUT}" ]] || die "AUTHZ_LOG_DIR must not be empty"
while [[ "${OUTPUT}" == */ && "${OUTPUT}" != / ]]; do
    OUTPUT="${OUTPUT%/}"
done
[[ "${OUTPUT}" == /* ]] || OUTPUT="./${OUTPUT}"
mkdir -p "$(dirname "${OUTPUT}")"
mkdir "${OUTPUT}"
WORK_DIR="$(mktemp -d)"
NAMESPACE_URI="$(jq -rn --arg namespace "${NAMESPACE}" \
    '$namespace | @uri')"
PODS_URL="/api/v1/namespaces/${NAMESPACE_URI}/pods"
inventory
[[ "${ALLOW_EMPTY}" == true ]] ||
    jq -e '.items | length > 0' "${WORK_DIR}/inventory.json" >/dev/null ||
    die "no pods in ${NAMESPACE}"
VERSION="$(jq -er '.metadata.resourceVersion |
    select(type == "string" and length > 0) | @uri' \
    "${WORK_DIR}/inventory.json")" ||
    die "pod inventory is missing a nonempty resourceVersion"
WATCH_URL="${PODS_URL}"
WATCH_URL+="?watch=true&resourceVersion=${VERSION}&timeoutSeconds=5400"
touch "${WORK_DIR}/events"
mkfifo "${WORK_DIR}/watch-pipe" "${WORK_DIR}/parse-pipe"
exec 3<"${WORK_DIR}/events"
spawn watch_pods "${WATCH_URL}" >"${WORK_DIR}/events"
WATCH_PID="${SPAWN_PID}"
jq -c '.items[]' "${WORK_DIR}/inventory.json" >"${WORK_DIR}/initial-pods"
while IFS= read -r POD; do
    observe "${POD}"
done <"${WORK_DIR}/initial-pods"
drain_events
check_watch
check_streams
spawn "$@"
COMMAND_PID="${SPAWN_PID}"
while ! finished "${COMMAND_PID}"; do
    drain_events
    check_watch
    check_streams
    sleep .1
done
exit_status "${COMMAND_PID}"
COMMAND_STATUS="${JOB_STATUS}"
finish
for ((INDEX = ${#PIDS[@]} - 1; INDEX >= 0; INDEX--)); do
    stop "${PIDS[INDEX]}"
done
PIDS=()
# A namespace that started empty proves nothing unless the command started pods.
[[ "${ALLOW_EMPTY}" == false ]] || compgen -G "${OUTPUT}/*.log" >/dev/null ||
    die "no Radius pod logs collected from ${NAMESPACE}"
touch "${OUTPUT}/complete"
exit "${COMMAND_STATUS}"
