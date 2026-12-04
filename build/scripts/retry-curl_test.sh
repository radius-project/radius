#!/usr/bin/env bash

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly SCRIPT_DIR
# shellcheck source=build/scripts/retry-curl.sh
source "${SCRIPT_DIR}/retry-curl.sh"

unset SECONDS
SECONDS=0
RETRY_CURL_NO_JITTER=true
export RETRY_CURL_NO_JITTER

TEST_DIR="$(mktemp -d)"
readonly TEST_DIR
trap 'rm -rf "${TEST_DIR}"' EXIT

fail_test() {
    echo "FAIL: $*" >&2
    exit 1
}

curl() {
    local output="" headers="" timeout="" speed_limit="" speed_time=""
    local status http_code url="" effective_url="https://example.test/final"

    while (($#)); do
        case "$1" in
            --fail | --fail-with-body)
                printf '%s\n' "$1" > "${TEST_DIR}/fail-flag"
                ;;
            --output) output="$2"; shift ;;
            --dump-header) headers="$2"; shift ;;
            --max-time) timeout="$2"; shift ;;
            --speed-limit) speed_limit="$2"; shift ;;
            --speed-time) speed_time="$2"; shift ;;
            https://*) url="$1" ;;
        esac
        shift
    done
    [[ -n "${output}" && -n "${headers}" ]] ||
        fail_test "curl output paths"
    [[ "${timeout}" -gt 0 && "${timeout}" -le 300 ]] ||
        fail_test "attempt timeout"
    [[ "${speed_limit}" -eq 1024 && "${speed_time}" -eq 30 ]] ||
        fail_test "stalled transfer limits"
    printf '%s\n' "${headers%/*}" > "${TEST_DIR}/request-directory"

    local curl_calls
    curl_calls="$(( $(< "${TEST_DIR}/curl-calls") + 1 ))"
    printf '%s\n' "${curl_calls}" > "${TEST_DIR}/curl-calls"
    printf '%s\n' "${url}" >> "${TEST_DIR}/request-urls"
    status="${RESPONSES[curl_calls - 1]}"
    http_code="${status#*:}"
    status="${status%%:*}"
    printf '%s' "${RESPONSE_HEADERS:-}" > "${headers}"
    printf 'HTTP/2 %s\r\n' "${http_code}" >> "${headers}"
    printf '%s' "${FINAL_RESPONSE_HEADERS:-}" >> "${headers}"
    if [[ -n "${RETRY_AFTER:-}" ]]; then
        printf 'Retry-After: %s\r\n' "${RETRY_AFTER}" >> "${headers}"
    fi
    printf '\r\n' >> "${headers}"
    if ((status == 0)); then
        printf 'complete' > "${output}"
    else
        printf 'partial-%s' "${curl_calls}" > "${output}"
    fi
    printf '%s %s' "${http_code}" "${effective_url}"
    return "${status}"
}

sleep() {
    DELAYS+=("$1")
    SECONDS=$((SECONDS + $1 + ${SLEEP_OVERRUN:-0}))
}

reset_case() {
    RESPONSES=("$@")
    printf '0\n' > "${TEST_DIR}/curl-calls"
    : > "${TEST_DIR}/request-urls"
    DELAYS=()
    RETRY_AFTER=""
    RESPONSE_HEADERS=""
    FINAL_RESPONSE_HEADERS=""
    SECONDS=0
}

reset_case 22:503 56:200 0:200
retry_curl -fsSL -o "${TEST_DIR}/download" \
    https://example.test/file
[[ "$(< "${TEST_DIR}/curl-calls")" -eq 3 ]] ||
    fail_test "transient retry count"
[[ "${DELAYS[*]}" == "1 2" ]] || fail_test "exponential backoff"
[[ "$(< "${TEST_DIR}/download")" == complete ]] ||
    fail_test "partial output retained"

release_url="https://github.com/oras-project/oras/releases/download/v1.3.6/oras.tar.gz"
reset_case 22:618 0:200
retry_curl -fsSL -o "${TEST_DIR}/download" \
    "${release_url}?download=1#asset"
[[ "$(< "${TEST_DIR}/curl-calls")" -eq 2 &&
    "${DELAYS[*]}" == 1 ]] || fail_test "expired release retry"
mapfile -t request_urls < "${TEST_DIR}/request-urls"
for request_url in "${request_urls[@]}"; do
    [[ "${request_url}" == "${release_url}?download=1&_radius_download="*"#asset" ]] ||
        fail_test "release URL path, query or fragment changed"
done
[[ "${request_urls[0]}" != "${request_urls[1]}" ]] ||
    fail_test "release retry reused the cached redirect URL"
[[ "$(< "${TEST_DIR}/download")" == complete ]] ||
    fail_test "expired release did not recover"

reset_case 22:618 22:618
RETRY_CURL_MAX_ATTEMPTS=2
status=0
retry_curl -fsSL -o "${TEST_DIR}/download" \
    "${release_url}" || status=$?
unset RETRY_CURL_MAX_ATTEMPTS
[[ "${status}" -eq 22 && "$(< "${TEST_DIR}/curl-calls")" -eq 2 ]] ||
    fail_test "expired release ignored attempt limit"

for url in \
    https://example.test/releases/download/v1/asset \
    https://github.com.example.test/owner/repo/releases/download/v1/asset \
    https://github.com/owner/repo/archive/v1.tar.gz \
    'https://release-assets.githubusercontent.com/asset?jwt=signed'; do
    reset_case 22:618 0:200
    status=0
    retry_curl -fsSL -o "${TEST_DIR}/download" "${url}" || status=$?
    [[ "${status}" -eq 22 && "$(< "${TEST_DIR}/curl-calls")" -eq 1 ]] ||
        fail_test "retried unrelated 618"
    [[ "$(< "${TEST_DIR}/request-urls")" == "${url}" ]] ||
        fail_test "modified unrelated or signed URL"
done

for response in 22:400 22:401 22:403 22:404 22:501 23:200 60:000; do
    reset_case "${response}" 0:200
    status=0
    retry_curl -fsSL -o "${TEST_DIR}/download" \
        https://example.test/file || status=$?
    [[ "${status}" -eq "${response%%:*}" ]] ||
        fail_test "permanent status ${response}"
    [[ "$(< "${TEST_DIR}/curl-calls")" -eq 1 ]] ||
        fail_test "retried permanent status ${response}"
done

reset_case 22:404
status=0
http_code="$(
    retry_curl -fsSL -o "${TEST_DIR}/download" -w '%{http_code}' \
        https://example.test/file
)" || status=$?
[[ "${status}" -eq 22 && "${http_code}" == 404 ]] ||
    fail_test "HTTP code output on failure"

reset_case 22:429 0:200
RETRY_AFTER=10
retry_curl -fsSL -o "${TEST_DIR}/download" \
    https://example.test/file
[[ "${DELAYS[*]}" == 10 ]] || fail_test "Retry-After"

reset_case 22:403 0:200
RETRY_AFTER=10
retry_curl -fsSL -o "${TEST_DIR}/download" \
    https://example.test/file
[[ "$(< "${TEST_DIR}/curl-calls")" -eq 2 &&
    "${DELAYS[*]}" == 10 ]] || fail_test "403 Retry-After"

reset_case 22:403 0:200
RETRY_AFTER=10
FINAL_RESPONSE_HEADERS=$'X-RateLimit-Remaining: 0\r\n'
status=0
retry_curl -fsSL -o "${TEST_DIR}/download" \
    https://example.test/file || status=$?
[[ "${status}" -eq 22 && "$(< "${TEST_DIR}/curl-calls")" -eq 1 &&
    "${#DELAYS[@]}" -eq 0 ]] || fail_test "403 primary limit was retried"

reset_case 22:403 0:200
RETRY_AFTER=300
status=0
retry_curl -fsSL -o "${TEST_DIR}/download" \
    https://example.test/file || status=$?
[[ "${status}" -eq 22 && "$(< "${TEST_DIR}/curl-calls")" -eq 1 &&
    "${#DELAYS[@]}" -eq 0 ]] || fail_test "403 wait exceeded budget"

reset_case 22:403 0:200
RESPONSE_HEADERS=$'HTTP/2 302\r\nRetry-After: 10\r\n\r\n'
status=0
retry_curl -fsSL -o "${TEST_DIR}/download" \
    https://example.test/file || status=$?
[[ "${status}" -eq 22 && "$(< "${TEST_DIR}/curl-calls")" -eq 1 ]] ||
    fail_test "403 used redirect Retry-After"

reset_case 22:503 0:200
RETRY_AFTER="Thu, 01 Jan 1970 00:20:50 GMT"
date() {
    case "$*" in
        "-u +%s") echo 1000 ;;
        "-u -d "*) echo 1250 ;;
        *) command date "$@" ;;
    esac
}
retry_curl -fsSL -o "${TEST_DIR}/download" \
    https://example.test/file
unset -f date
[[ "${DELAYS[*]}" == 250 ]] || fail_test "HTTP-date Retry-After"

reset_case 22:503 0:200
RESPONSE_HEADERS=$'HTTP/2 302\r\nRetry-After: 300\r\n\r\n'
retry_curl -fsSL -o "${TEST_DIR}/download" \
    https://example.test/file
[[ "${DELAYS[*]}" == 1 ]] || fail_test "redirect Retry-After"

reset_case 22:429 0:200
RETRY_AFTER=300
status=0
retry_curl -fsSL -o "${TEST_DIR}/download" \
    https://example.test/file || status=$?
[[ "${status}" -eq 22 && "$(< "${TEST_DIR}/curl-calls")" -eq 1 ]] ||
    fail_test "server wait exceeded budget"

reset_case 0:200
effective_url="$(
    retry_curl -fsSLI -o /dev/null -w '%{url_effective}' \
        https://example.test/latest
)"
[[ "${effective_url}" == https://example.test/final ]] ||
    fail_test "effective URL"

reset_case 0:200
payload="$(retry_curl -fsSL https://example.test/text)"
[[ "${payload}" == complete ]] || fail_test "stdout payload"

reset_case 22:503 22:503
RETRY_CURL_MAX_ATTEMPTS=2
status=0
retry_curl -fsSL -o "${TEST_DIR}/download" \
    https://example.test/file || status=$?
unset RETRY_CURL_MAX_ATTEMPTS
[[ "${status}" -eq 22 && "$(< "${TEST_DIR}/curl-calls")" -eq 2 ]] ||
    fail_test "attempt limit"

status=0
retry_curl -fsSL http://example.test/file || status=$?
[[ "${status}" -eq 2 ]] || fail_test "HTTP rejection"

reset_case 0:200
retry_curl -o "${TEST_DIR}/download" https://example.test/file
[[ "$(< "${TEST_DIR}/fail-flag")" == --fail ]] ||
    fail_test "default fail flag"

reset_case 22:400
RESPONSE_HEADERS=$'X-Test: kept\r\n'
status=0
retry_curl --fail-with-body --dump-header "${TEST_DIR}/headers" \
    -o "${TEST_DIR}/download" https://example.test/file || status=$?
[[ "${status}" -eq 22 ]] || fail_test "fail-with-body status"
[[ "$(< "${TEST_DIR}/fail-flag")" == --fail-with-body ]] ||
    fail_test "fail-with-body flag"
grep -q '^X-Test: kept' "${TEST_DIR}/headers" ||
    fail_test "response headers were not copied"
grep -q '^HTTP/2 400' "${TEST_DIR}/headers" ||
    fail_test "response status header was not copied"

for response in 0:200 22:400 22:503; do
    reset_case "${response}"
    RETRY_CURL_MAX_ATTEMPTS=1
    status=0
    retry_curl --dump-header "${TEST_DIR}/missing/headers" \
        -o "${TEST_DIR}/download" https://example.test/file \
        2> "${TEST_DIR}/copy-error" || status=$?
    unset RETRY_CURL_MAX_ATTEMPTS
    [[ "${status}" -eq 23 ]] ||
        fail_test "header copy failure status for ${response}"
    [[ -s "${TEST_DIR}/copy-error" ]] ||
        fail_test "header copy failure was not reported"
    [[ ! -d "$(< "${TEST_DIR}/request-directory")" ]] ||
        fail_test "temporary directory retained after header copy failure"
    [[ "$(< "${TEST_DIR}/curl-calls")" -eq 1 ]] ||
        fail_test "header copy failure retried the request"
done

reset_case 0:200
RETRY_CURL_MAX_SECONDS=0
status=0
retry_curl --dump-header "${TEST_DIR}/missing/headers" \
    -o "${TEST_DIR}/download" https://example.test/file \
    2> "${TEST_DIR}/copy-error" || status=$?
unset RETRY_CURL_MAX_SECONDS
[[ "${status}" -eq 23 ]] ||
    fail_test "header copy failure status after deadline"
[[ "$(< "${TEST_DIR}/curl-calls")" -eq 0 ]] ||
    fail_test "request started after deadline"

for mode in permanent exhausted; do
    if [[ "${mode}" == permanent ]]; then
        reset_case 22:400
        expected_calls=1
    else
        reset_case 22:503 22:503
        expected_calls=2
    fi
    RETRY_CURL_MAX_ATTEMPTS=2
    status=0
    payload="$(retry_curl --fail-with-body https://example.test/file)" ||
        status=$?
    unset RETRY_CURL_MAX_ATTEMPTS
    [[ "${status}" -eq 22 ]] ||
        fail_test "${mode} stdout error status"
    [[ "${payload}" == "partial-${expected_calls}" ]] ||
        fail_test "${mode} stdout did not contain only the final error body"
    [[ "$(< "${TEST_DIR}/curl-calls")" -eq "${expected_calls}" ]] ||
        fail_test "${mode} stdout attempt count"
    [[ ! -d "$(< "${TEST_DIR}/request-directory")" ]] ||
        fail_test "${mode} stdout temporary directory retained"
done

reset_case 22:503
RETRY_CURL_MAX_SECONDS=2
SLEEP_OVERRUN=2
status=0
payload="$(retry_curl --fail-with-body https://example.test/file)" ||
    status=$?
unset RETRY_CURL_MAX_SECONDS SLEEP_OVERRUN
[[ "${status}" -eq 28 && "${payload}" == partial-1 ]] ||
    fail_test "deadline discarded the final error body or timeout status"
[[ "$(< "${TEST_DIR}/curl-calls")" -eq 1 ]] ||
    fail_test "deadline started another request"
[[ ! -d "$(< "${TEST_DIR}/request-directory")" ]] ||
    fail_test "deadline stdout temporary directory retained"

for code in 403 429; do
    for format in '%{http_code}' '%{url_effective}'; do
        for header_path in headers missing/headers; do
            reset_case "22:${code}"
            RETRY_AFTER=1
            RETRY_CURL_MAX_SECONDS=2
            SLEEP_OVERRUN=2
            status=0
            metadata="$(
                retry_curl --fail-with-body -o "${TEST_DIR}/download" \
                    --dump-header "${TEST_DIR}/${header_path}" \
                    --write-out "${format}" https://example.test/file
            )" || status=$?
            unset RETRY_CURL_MAX_SECONDS SLEEP_OVERRUN
            if [[ "${format}" == '%{http_code}' ]]; then
                expected="${code}"
            else
                expected="https://example.test/final"
            fi
            [[ "${metadata}" == "${expected}" ]] ||
                fail_test "deadline discarded ${format} for HTTP ${code}"
            if [[ "${header_path}" == headers ]]; then
                [[ "${status}" -eq 28 ]] ||
                    fail_test "deadline lost timeout status"
                grep -q "^HTTP/2 ${code}" "${TEST_DIR}/headers" ||
                    fail_test "deadline discarded final status header"
                grep -q '^Retry-After: 1' "${TEST_DIR}/headers" ||
                    fail_test "deadline discarded Retry-After header"
            else
                [[ "${status}" -eq 23 ]] ||
                    fail_test "deadline lost header copy failure status"
            fi
            [[ "$(< "${TEST_DIR}/download")" == partial-1 ]] ||
                fail_test "deadline discarded final file error body"
            [[ "$(< "${TEST_DIR}/curl-calls")" -eq 1 ]] ||
                fail_test "deadline started another rate-limited request"
            [[ ! -d "$(< "${TEST_DIR}/request-directory")" ]] ||
                fail_test "deadline metadata temporary directory retained"
        done
    done
done

reset_case 22:400
status=0
payload="$(retry_curl https://example.test/file)" || status=$?
[[ "${status}" -eq 22 && -z "${payload}" ]] ||
    fail_test "default failure mode emitted an error body"

reset_case 22:400
status=0
payload="$(
    retry_curl --fail-with-body -o "${TEST_DIR}/download" \
        https://example.test/file
)" || status=$?
[[ "${status}" -eq 22 && -z "${payload}" ]] ||
    fail_test "file output mode emitted the error body on stdout"
[[ "$(< "${TEST_DIR}/download")" == partial-1 ]] ||
    fail_test "file output mode discarded the error body"

echo "retry-curl tests passed"
