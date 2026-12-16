#!/usr/bin/env bash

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

# Argo CD ConfigManagementPlugin (CMP v2) generation script for Radius Bicep.
# Compiles .bicep files into radapp.io/v1alpha3 DeploymentTemplate manifests on stdout.
# All diagnostic and error output MUST go to stderr so stdout contains only valid YAML.

set -euo pipefail

export HOME="${HOME:-/home/argocd}"
export DOTNET_SYSTEM_GLOBALIZATION_INVARIANT="${DOTNET_SYSTEM_GLOBALIZATION_INVARIANT:-1}"
export DOTNET_BUNDLE_EXTRACT_BASE_DIR="${DOTNET_BUNDLE_EXTRACT_BASE_DIR:-/tmp/.dotnet}"

declare -a TEMP_FILES=()
WRITABLE_HOME=""
cleanup() {
    local f
    for f in "${TEMP_FILES[@]+"${TEMP_FILES[@]}"}"; do
        rm -f "${f}"
    done
    if [[ -n "${WRITABLE_HOME}" ]]; then
        rm -rf "${WRITABLE_HOME}"
    fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if [[ ! -w "${HOME}/.bicep" ]]; then
    WRITABLE_HOME="$(mktemp -d "${TMPDIR:-/tmp}/argocd-home.XXXXXX")"
    if [[ -d "${HOME}/.bicep" ]]; then
        cp -R "${HOME}/.bicep" "${WRITABLE_HOME}/.bicep"
    else
        mkdir -p "${WRITABLE_HOME}/.bicep"
    fi
    if [[ -d "${HOME}/.rad" ]]; then
        cp -R "${HOME}/.rad" "${WRITABLE_HOME}/.rad"
    fi
    export HOME="${WRITABLE_HOME}"
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
RAD_BIN="${RAD_BIN:-rad}"
FALLBACK_BICEPCONFIG="${RADIUS_BICEPCONFIG_FALLBACK:-/etc/radius/bicepconfig.json}"
if [[ ! -f "${FALLBACK_BICEPCONFIG}" && -f "${SCRIPT_DIR}/prefetch/bicepconfig.json" ]]; then
    FALLBACK_BICEPCONFIG="${SCRIPT_DIR}/prefetch/bicepconfig.json"
fi

# get_param resolves a plugin parameter from Argo CD CMP v2 environment variables.
# Argo CD exposes spec.source.plugin.parameters as PARAM_<NAME> and spec.source.plugin.env
# as ARGOCD_ENV_<NAME>.
get_param() {
    local default_val="$1"
    shift
    local var_name
    for var_name in "$@"; do
        if [[ -n "${!var_name:-}" ]]; then
            printf '%s' "${!var_name}"
            return 0
        fi
    done
    printf '%s' "${default_val}"
}

# has_bicepconfig_in_ancestors checks whether bicepconfig.json exists in dir or any parent up to /.
has_bicepconfig_in_ancestors() {
    local dir
    dir="$(cd "$1" && pwd)"
    while true; do
        if [[ -f "${dir}/bicepconfig.json" ]]; then
            return 0
        fi
        if [[ "${dir}" == "/" ]]; then
            break
        fi
        dir="$(dirname "${dir}")"
    done
    return 1
}

# ensure_bicepconfig places a temporary bicepconfig.json in the template directory when no
# bicepconfig.json exists in the directory hierarchy and a fallback config is available.
ensure_bicepconfig() {
    local bicep_file="$1"
    local dir
    dir="$(dirname "${bicep_file}")"
    if has_bicepconfig_in_ancestors "${dir}"; then
        return 0
    fi
    if [[ -f "${FALLBACK_BICEPCONFIG}" && -w "${dir}" ]]; then
        local target="${dir}/bicepconfig.json"
        cp "${FALLBACK_BICEPCONFIG}" "${target}"
        TEMP_FILES+=("${target}")
    fi
}

# resolve_parameters_file auto-detects the parameters file alongside a given .bicep file:
# 1. <dir>/<stem>.parameters.json (if present)
# 2. <dir>/<stem>.bicepparam (if present)
resolve_parameters_file() {
    local bicep_file="$1"
    local dir stem
    dir="$(dirname "${bicep_file}")"
    stem="$(basename "${bicep_file}" .bicep)"

    local json_candidate="${dir}/${stem}.parameters.json"
    local bicepparam_candidate="${dir}/${stem}.bicepparam"
    json_candidate="${json_candidate#./}"
    bicepparam_candidate="${bicepparam_candidate#./}"

    if [[ -f "${json_candidate}" ]]; then
        printf '%s' "${json_candidate}"
    elif [[ -f "${bicepparam_candidate}" ]]; then
        printf '%s' "${bicepparam_candidate}"
    fi
}

# inject_sync_wave adds argocd.argoproj.io/sync-wave: "<wave>" under metadata.annotations.
inject_sync_wave() {
    local manifest="$1"
    local wave="$2"

    if printf '%s\n' "${manifest}" | grep '^  annotations:$' >/dev/null; then
        printf '%s\n' "${manifest}" | awk -v wave="${wave}" '
            /^  annotations:$/ && !done {
                print
                print "    argocd.argoproj.io/sync-wave: \"" wave "\""
                done = 1
                next
            }
            { print }
        '
    else
        printf '%s\n' "${manifest}" | awk -v wave="${wave}" '
            /^metadata:$/ && !done {
                print
                print "  annotations:"
                print "    argocd.argoproj.io/sync-wave: \"" wave "\""
                done = 1
                next
            }
            { print }
        '
    fi
}

main() {
    if ! command -v "${RAD_BIN}" >/dev/null 2>&1; then
        echo "Error: '${RAD_BIN}' binary not found in PATH" >&2
        exit 1
    fi

    local resource_group bicep_files_raw
    resource_group="$(get_param "default" PARAM_RESOURCEGROUP ARGOCD_ENV_PARAM_RESOURCEGROUP ARGOCD_ENV_RESOURCE_GROUP ARGOCD_ENV_RESOURCEGROUP)"
    bicep_files_raw="$(get_param "" PARAM_BICEPFILES ARGOCD_ENV_PARAM_BICEPFILES ARGOCD_ENV_BICEP_FILES ARGOCD_ENV_BICEPFILES)"

    local app_name="${ARGOCD_APP_NAME:-}"
    # Argo CD prefixes non-default Application namespaces with an underscore.
    # Preserve that identity independently of the destination namespace.
    app_name="${app_name//_/-}"
    local source_revision="${ARGOCD_APP_REVISION:-}"

    local -a bicep_files=()

    if [[ -n "${bicep_files_raw}" ]]; then
        local token
        while IFS= read -r token; do
            token="${token#"${token%%[![:space:]]*}"}"
            token="${token%"${token##*[![:space:]]}"}"
            if [[ -n "${token}" ]]; then
                bicep_files+=("${token}")
            fi
        done < <(printf '%s\n' "${bicep_files_raw}" | tr ',' '\n' | tr -s '[:space:]' '\n')

        if [[ "${#bicep_files[@]}" -eq 0 ]]; then
            echo "Error: bicepFiles parameter was set but contained no file names" >&2
            exit 1
        fi

        local f resource_name idx
        local -a seen_names=()
        local -a seen_files=()
        for f in "${bicep_files[@]}"; do
            if [[ ! -f "${f}" ]]; then
                echo "Error: bicep file '${f}' listed in bicepFiles does not exist in $(pwd)" >&2
                exit 1
            fi
            resource_name="$(basename "${f}")"
            for ((idx = 0; idx < ${#seen_names[@]}; idx++)); do
                if [[ "${seen_names[$idx]}" == "${resource_name}" ]]; then
                    echo "Error: bicepFiles entries '${seen_files[$idx]}' and '${f}' produce duplicate DeploymentTemplate name '${resource_name}'" >&2
                    exit 1
                fi
            done
            seen_names+=("${resource_name}")
            seen_files+=("${f}")
        done
    else
        # A failed search must not look like "no .bicep files": that renders
        # nothing and lets Argo CD prune the live application.
        local top_level_files nested_file
        if ! top_level_files="$(find . -maxdepth 1 -type f -name '*.bicep')"; then
            echo "Error: failed to search $(pwd) for .bicep files" >&2
            exit 1
        fi
        while IFS= read -r f; do
            if [[ -n "${f}" ]]; then
                bicep_files+=("${f#./}")
            fi
        done < <(printf '%s\n' "${top_level_files}" | LC_ALL=C sort)

        if [[ "${#bicep_files[@]}" -eq 0 ]]; then
            if ! nested_file="$(find . -type f -name '*.bicep' -print -quit)"; then
                echo "Error: failed to search subfolders of $(pwd) for .bicep files" >&2
                exit 1
            fi
            if [[ -n "${nested_file}" ]]; then
                echo "Error: no .bicep files found in $(pwd), but subfolders contain .bicep files; specify the 'bicepFiles' plugin parameter" >&2
                exit 1
            fi
            # Render nothing so Argo CD prunes the DeploymentTemplate when the
            # application's last .bicep file is removed from Git.
            echo "No .bicep files found in $(pwd); rendering no manifests" >&2
            return 0
        fi

        if [[ "${#bicep_files[@]}" -gt 1 ]]; then
            echo "Error: found multiple .bicep files in $(pwd) (${bicep_files[*]}); specify the 'bicepFiles' plugin parameter to define compilation order" >&2
            exit 1
        fi
    fi

    local i=0
    local bicep_file param_file manifest
    local -a rendered_manifests=()
    for bicep_file in "${bicep_files[@]}"; do
        ensure_bicepconfig "${bicep_file}"
        param_file="$(resolve_parameters_file "${bicep_file}")"

        local -a cmd_args=(
            bicep generate-kubernetes-manifest "${bicep_file}"
            --destination-file -
            --group "${resource_group}"
        )

        if [[ "${#bicep_files[@]}" -eq 1 && -n "${app_name}" ]]; then
            cmd_args+=(--name "${app_name}")
        fi

        if [[ -n "${source_revision}" ]]; then
            cmd_args+=(--source-revision "${source_revision}")
        fi

        if [[ -n "${param_file}" ]]; then
            cmd_args+=(--parameters "@${param_file}")
        fi

        manifest="$("${RAD_BIN}" "${cmd_args[@]}")"

        if [[ "${#bicep_files[@]}" -gt 1 ]]; then
            manifest="$(inject_sync_wave "${manifest}" "${i}")"
        fi

        rendered_manifests+=("${manifest}")
        i=$((i + 1))
    done

    for ((i = 0; i < ${#rendered_manifests[@]}; i++)); do
        if [[ "${i}" -gt 0 ]]; then
            printf -- '---\n'
        fi
        printf '%s\n' "${rendered_manifests[$i]}"
    done
}

main "$@"
