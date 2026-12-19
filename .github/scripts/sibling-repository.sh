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

# Shared helpers to read a sibling repository over git. Source this file.
#
# SIBLING_REPOSITORY_ROOT redirects every sibling to a local directory for
# tests. DEPLOYMENT_ENGINE_READ_TOKEN authenticates reads of the private
# deployment-engine repository; no other repository ever receives it.

sibling_repository_url() {
    local name="$1"

    if [[ -n "${SIBLING_REPOSITORY_ROOT:-}" ]]; then
        printf '%s/%s.git\n' "${SIBLING_REPOSITORY_ROOT%/}" "${name}"
    else
        printf 'https://github.com/radius-project/%s.git\n' "${name}"
    fi
}

# Usage: sibling_git <sibling-name> <git arguments...>
sibling_git() {
    local name="$1"
    local header
    shift

    if [[ "${name}" != deployment-engine ||
        -z "${DEPLOYMENT_ENGINE_READ_TOKEN:-}" ||
        -n "${SIBLING_REPOSITORY_ROOT:-}" ]]; then
        git "$@"
        return
    fi

    # The token travels in the environment of this one git process, scoped to
    # the repository URL, so it never appears in a command line.
    header="$(printf 'x-access-token:%s' "${DEPLOYMENT_ENGINE_READ_TOKEN}" |
        base64 | tr -d '\n')"
    GIT_CONFIG_COUNT=1 \
        GIT_CONFIG_KEY_0='http.https://github.com/radius-project/deployment-engine.git.extraheader' \
        GIT_CONFIG_VALUE_0="AUTHORIZATION: basic ${header}" \
        GIT_TERMINAL_PROMPT=0 \
        git "$@"
}
