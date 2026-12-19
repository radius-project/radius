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

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly SCRIPT_DIR
# shellcheck source=.github/scripts/sibling-repository.sh
source "${SCRIPT_DIR}/sibling-repository.sh"

PASS=0
FAIL=0

fail_test() {
    echo "  ASSERT FAILED: $1"
    ((++FAIL))
}

# Reports the credential configuration that a real git process would receive.
git() {
    printf 'key=%s value=%s args=%s\n' "${GIT_CONFIG_KEY_0:-}" \
        "${GIT_CONFIG_VALUE_0:-}" "$*"
}

test_repository_url() {
    local url

    url="$(sibling_repository_url recipes)"
    if [[ "${url}" != https://github.com/radius-project/recipes.git ]]; then
        fail_test "unexpected default URL: ${url}"
        return
    fi
    url="$(SIBLING_REPOSITORY_ROOT=/tmp/siblings/ sibling_repository_url recipes)"
    if [[ "${url}" != /tmp/siblings/recipes.git ]]; then
        fail_test "unexpected redirected URL: ${url}"
        return
    fi
    ((++PASS))
}

test_token_is_scoped_to_deployment_engine() {
    local expected output

    expected="$(printf 'x-access-token:secret' | base64 | tr -d '\n')"
    output="$(DEPLOYMENT_ENGINE_READ_TOKEN=secret \
        sibling_git deployment-engine ls-remote origin)"
    if [[ "${output}" != "key=http.https://github.com/radius-project/deployment-engine.git.extraheader value=AUTHORIZATION: basic ${expected} args=ls-remote origin" ]]; then
        fail_test "deployment-engine must authenticate with its token: ${output}"
        return
    fi
    if [[ "${output}" == *secret* ]]; then
        fail_test "the token must not appear in the git arguments: ${output}"
        return
    fi
    for name in recipes dashboard bicep-types-aws; do
        output="$(DEPLOYMENT_ENGINE_READ_TOKEN=secret \
            sibling_git "${name}" ls-remote origin)"
        if [[ "${output}" != "key= value= args=ls-remote origin" ]]; then
            fail_test "${name} must not receive the deployment-engine token: ${output}"
            return
        fi
    done
    ((++PASS))
}

test_no_credentials_without_token_or_with_fixture_root() {
    local output

    output="$(sibling_git deployment-engine ls-remote origin)"
    if [[ "${output}" != "key= value= args=ls-remote origin" ]]; then
        fail_test "no token means no credentials: ${output}"
        return
    fi
    output="$(DEPLOYMENT_ENGINE_READ_TOKEN=secret \
        SIBLING_REPOSITORY_ROOT=/tmp/siblings \
        sibling_git deployment-engine ls-remote origin)"
    if [[ "${output}" != "key= value= args=ls-remote origin" ]]; then
        fail_test "a redirected root must not receive the token: ${output}"
        return
    fi
    ((++PASS))
}

main() {
    test_repository_url
    test_token_is_scoped_to_deployment_engine
    test_no_credentials_without_token_or_with_fixture_root

    if ((FAIL > 0)); then
        echo "sibling repository tests failed: ${PASS} passed, ${FAIL} failed"
        exit 1
    fi
    echo "sibling repository tests passed (${PASS} tests)"
}

main "$@"
