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

# Shared Radius release-version policy; source this file from release scripts.
#
# New release candidates use the dotted SemVer form X.Y.Z-rc.N. Historical
# X.Y.Z-rcN tags stay accepted because previous-tag selection, verification,
# and upgrades must still read them. The two forms are never mixed within one
# version: SemVer orders rc.2 before rc1, so a dotted RC that follows a legacy
# RC of the same version would be rejected by the upgrade preflight as a
# downgrade. The dotted form starts with the first RC of a version.
#
# The constants below are readonly, so guard against being sourced twice.
if [[ -n "${RADIUS_RELEASE_VERSION_POLICY_LOADED:-}" ]]; then
    return 0
fi
RADIUS_RELEASE_VERSION_POLICY_LOADED=1

readonly RADIUS_SEMVER_NUMBER='(0|[1-9][0-9]*)'
readonly RADIUS_RC_NUMBER='[1-9][0-9]*'
RADIUS_RELEASE_VERSION_PATTERN="^${RADIUS_SEMVER_NUMBER}\\.${RADIUS_SEMVER_NUMBER}"
RADIUS_RELEASE_VERSION_PATTERN+="\\.${RADIUS_SEMVER_NUMBER}"
RADIUS_RELEASE_VERSION_PATTERN+="(-rc(\\.${RADIUS_RC_NUMBER}|${RADIUS_RC_NUMBER}))?$"
readonly RADIUS_RELEASE_VERSION_PATTERN
readonly RADIUS_LEGACY_RC_PATTERN="-rc${RADIUS_RC_NUMBER}$"

is_radius_release_version() {
    local version="$1"

    [[ "${version}" =~ ${RADIUS_RELEASE_VERSION_PATTERN} ]]
}

is_legacy_rc_version() {
    local version="$1"

    [[ "${version}" =~ ${RADIUS_LEGACY_RC_PATTERN} ]]
}

canonical_radius_rc_version() {
    local version="$1"

    if is_legacy_rc_version "${version}"; then
        printf '%s\n' "${version/-rc/-rc.}"
    else
        printf '%s\n' "${version}"
    fi
}

# Release contract of a plan, selected by release channel (X.Y). Contract 1 is
# the original plan: recipes, dashboard, and bicep-types-aws are pinned in the
# plan, while Deployment Engine is tagged outside the plan from main or the last
# RC lock. Contract 2, which starts at channel 0.64, also pins Deployment Engine
# in the plan, so all four repositories get their release branch and tag from a
# frozen plan commit through the same script. Plans of earlier channels keep
# contract 1 so a release prepared before the boundary resumes unchanged.
readonly RADIUS_UNIFIED_RELEASE_FIRST_MINOR=64

radius_release_plan_contract() {
    local channel="$1"
    local major minor

    if [[ ! "${channel}" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
        return 1
    fi
    major="${BASH_REMATCH[1]}"
    minor="${BASH_REMATCH[2]}"
    if ((10#${major} > 0 || 10#${minor} >= RADIUS_UNIFIED_RELEASE_FIRST_MINOR)); then
        echo 2
    else
        echo 1
    fi
}

# Repositories a plan freezes, as a JSON array in plan order, for a channel. The
# list lives in release-siblings.json so the JavaScript publisher reads the same
# one; deployment-engine is part of it only from contract 2.
radius_release_sibling_names() {
    local contract

    contract="$(radius_release_plan_contract "$1")" || return 1
    jq -cse --argjson contract "${contract}" '
        select(length == 1) | .[0] | select(type == "array") |
        map(select($contract >= 2 or . != "deployment-engine")) |
        select(length > 0 and all(.[]; type == "string" and test("^[a-z][a-z0-9-]*$")))
    ' "$(dirname "${BASH_SOURCE[0]}")/release-siblings.json" || {
        echo "Missing, empty or invalid release-siblings.json for channel $1" >&2
        return 1
    }
}

radius_release_environment() {
    local reference="${GITHUB_REF:-}"
    local version=edge channel=edge chart_version=0.42.42-dev
    local update_release=false git_version pull_number

    case "${reference}" in
        refs/tags/*)
            version="${reference#refs/tags/v}"
            if [[ "${reference}" != refs/tags/v* ]] || ! is_radius_release_version "${version}"; then
                echo "Invalid Radius release tag: ${reference}" >&2
                return 1
            fi
            chart_version="${version}"
            channel="${version}"
            if [[ "${version}" != *-rc* ]]; then
                channel="${version%.*}"
                update_release=true
            fi
            git_version="v${version}"
            ;;
        refs/pull/*)
            pull_number="${reference#refs/pull/}"
            pull_number="${pull_number%%/*}"
            [[ "${pull_number}" =~ ^[1-9][0-9]*$ ]] || return 1
            version="pr-${pull_number}"
            chart_version="0.42.42-pr-${pull_number}"
            ;;
    esac
    if [[ -z "${git_version:-}" ]]; then
        # Release tags are created on release branches, so the nearest tag
        # reachable from main is an older RC. Identify these builds by commit.
        git_version="${version}-$(git describe --always --abbrev=7 --dirty \
            --exclude='*')"
    fi
    printf '%s\n' "REL_VERSION=${version}" "REL_CHANNEL=${channel}" \
        "CHART_VERSION=${chart_version}" "GIT_VERSION=${git_version}" \
        "UPDATE_RELEASE=${update_release}"
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
    set -euo pipefail
    radius_release_environment
fi
