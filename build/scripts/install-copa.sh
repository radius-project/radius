#!/usr/bin/env bash

set -euo pipefail

# shellcheck source=build/scripts/retry-curl.sh
source "$(dirname "${BASH_SOURCE[0]}")/retry-curl.sh"

# Installs copa into a user-owned directory for the current platform.

readonly REPO="project-copacetic/copacetic"
readonly RELEASES_URL="https://github.com/${REPO}/releases"

WORKDIR=""

log() { echo "[install-copa] $*" >&2; }
fail() {
    echo "[install-copa] ERROR: $*" >&2
    exit 1
}

cleanup() {
    if [[ -n "${WORKDIR:-}" && -d "${WORKDIR}" ]]; then
        rm -rf "${WORKDIR}"
    fi
}

gh_curl() {
    local headers=(-H "User-Agent: copa-installer")
    if [[ -n "${GITHUB_TOKEN:-}" ]]; then
        headers+=(-H "Authorization: Bearer ${GITHUB_TOKEN}")
    fi
    retry_curl \
        "${headers[@]}" "$@"
}

resolve_latest_version() {
    local effective_url
    effective_url="$(
        gh_curl -fsSLI -o /dev/null -w '%{url_effective}' \
            "${RELEASES_URL}/latest"
    )" || fail "could not resolve the latest copa version"
    printf '%s\n' "${effective_url##*/tag/}"
}

checksum_from_release() {
    local version="$1"
    local asset="$2"
    local version_no_v="${version#v}"
    local checksum_url

    checksum_url="${RELEASES_URL}/download/${version}/"
    checksum_url+="copacetic_checksums.txt"
    if ! gh_curl -fsSL "${checksum_url}" \
        -o "${WORKDIR}/checksums.txt"; then
        fail "could not download checksums for ${version}"
    fi
    awk -v asset="${asset}" '$2 == asset { print $1 }' \
        "${WORKDIR}/checksums.txt"
}

verify_checksum() {
    local expected="$1"
    local file="$2"

    if command -v sha256sum > /dev/null 2>&1; then
        echo "${expected}  ${file}" | sha256sum -c - > /dev/null
    elif command -v shasum > /dev/null 2>&1; then
        echo "${expected}  ${file}" | shasum -a 256 -c - > /dev/null
    else
        fail "neither sha256sum nor shasum is available"
    fi
}

installed_version() {
    copa --version 2> /dev/null | awk '{ print $3; exit }'
}

main() {
    local install_dir
    local os
    local arch
    local platform
    local version
    local version_no_v
    local asset
    local checksum
    local actual_version
    local version_output

    command -v curl > /dev/null 2>&1 || fail "curl is required"
    command -v tar > /dev/null 2>&1 || fail "tar is required"

    install_dir="${1:-${COPA_INSTALL_DIR:-}}"
    [[ -n "${install_dir}" ]] || install_dir="${HOME}/.local/bin"

    case "$(uname -s)" in
        Linux) os="linux" ;;
        Darwin) os="darwin" ;;
        *)
            fail "unsupported OS '$(uname -s)' (supported: Linux, Darwin)"
            ;;
    esac
    case "$(uname -m)" in
        x86_64 | amd64) arch="amd64" ;;
        aarch64 | arm64) arch="arm64" ;;
        *) fail "unsupported architecture '$(uname -m)'" ;;
    esac
    platform="${os}_${arch}"

    version="${COPA_VERSION:-}"
    version="${version//[[:space:]]/}"
    if [[ -z "${version}" ]]; then
        log "resolving latest copa version..."
        version="$(resolve_latest_version)"
    elif [[ "${version}" =~ ^[0-9] ]]; then
        version="v${version}"
    fi
    [[ -n "${version}" ]] || fail "could not determine the version to install"

    if command -v copa > /dev/null 2>&1; then
        if [[ "$(installed_version)" == "${version#v}" ]]; then
            log "copa ${version} already installed: $(command -v copa)"
            return 0
        fi
    fi

    version_no_v="${version#v}"
    asset="copa_${version_no_v}_${os}_${arch}.tar.gz"
    case "${platform}" in
        linux_amd64) checksum="${COPA_CHECKSUM_LINUX_AMD64:-}" ;;
        linux_arm64) checksum="${COPA_CHECKSUM_LINUX_ARM64:-}" ;;
        darwin_amd64) checksum="${COPA_CHECKSUM_DARWIN_AMD64:-}" ;;
        darwin_arm64) checksum="${COPA_CHECKSUM_DARWIN_ARM64:-}" ;;
        *) fail "unsupported platform '${platform}'" ;;
    esac

    WORKDIR="$(mktemp -d)"
    if [[ -z "${checksum}" ]]; then
        log "reading ${asset} checksum from the ${version} release..."
        checksum="$(checksum_from_release "${version}" "${asset}")"
    fi
    if [[ ! "${checksum}" =~ ^[0-9a-f]{64}$ ]]; then
        fail "could not determine the SHA-256 checksum for ${asset}"
    fi

    log "downloading ${asset} ${version}..."
    gh_curl -fsSL "${RELEASES_URL}/download/${version}/${asset}" \
        -o "${WORKDIR}/${asset}" || fail "could not download ${asset}"
    verify_checksum "${checksum}" "${WORKDIR}/${asset}"
    if ! tar -xzf "${WORKDIR}/${asset}" -C "${WORKDIR}"; then
        fail "could not extract ${asset}"
    fi
    [[ -f "${WORKDIR}/copa" ]] || fail "expected copa binary not found"

    chmod 0755 "${WORKDIR}/copa"
    mkdir -p "${install_dir}"
    mv "${WORKDIR}/copa" "${install_dir}/copa"
    version_output="$("${install_dir}/copa" --version 2> /dev/null)"
    actual_version="$(awk '{ print $3; exit }' \
        <<< "${version_output}")"
    if [[ "${actual_version}" != "${version_no_v}" ]]; then
        fail "installed copa version does not match ${version}"
    fi
    log "installed copa ${version} to ${install_dir}/copa"

    if [[ -n "${GITHUB_PATH:-}" ]]; then
        echo "${install_dir}" >> "${GITHUB_PATH}"
    fi
}

trap cleanup EXIT
main "$@"
