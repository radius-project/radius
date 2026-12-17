# External Tool Updater

## Purpose

The external tool updater keeps downloaded CLI versions and SHA-256 checksums in [`build/tools.yaml`](../../build/tools.yaml). [`manifest.go`](manifest.go) validates the manifest, [`updater.go`](updater.go) checks release sources, and [`cmd/tool-updater/main.go`](../../cmd/tool-updater/main.go) exposes the commands used by Make and CI.

The updater and Radius product packages stay independent: neither imports the other, including in tests. The manifest declares consumer file paths, and the updater synchronizes those files without importing their packages. Product code uses its checked-in values.

The generated [`build/tools.generated.mk`](../../build/tools.generated.mk) file is committed and supplies the metadata to the installer recipes in [`build/tools.mk`](../../build/tools.mk). Do not edit the generated file directly.

## Commands

### Update pinned versions

```sh
make update-tools
```

This command checks every configured release source, advances enabled tools to newer releases when available, refreshes platform checksums, synchronizes declared `versionFiles`, and regenerates the committed [`build/tools.generated.mk`](../../build/tools.generated.mk) file. Tools with `update: false` remain pinned at their current version.

`make update-tools` reaches the network and modifies repository files. It does not install tools on the local machine.

GitHub API requests use `GITHUB_TOKEN` or `GH_TOKEN` when set. If an authenticated request receives HTTP 403 explicitly reporting an organization's IP allow list, the updater retries that URL without credentials within its three-attempt request limit. This can read publicly accessible releases without disabling authentication for later source requests. Other authorization failures are not retried anonymously.

If a version or checksum source still cannot be checked, the updater keeps that tool's version and all checksums unchanged, warns, and continues checking the other tools. The warning links to the tool's GitHub releases page, or its configured source URL when no repository is available, and asks you to check manually and update `build/tools.yaml` if a newer version exists. Warnings appear in local output, as GitHub Actions warning annotations, and in the generated pull request body. A warning-only run does not claim that all tools are current. Invalid manifests, version comparison or cooldown errors, canceled operations, and local file errors still fail.

### Install a pinned tool

```sh
make install-yq
make install-kubectl
```

Use `make install-<tool>` to download and install the version pinned in [`build/tools.yaml`](../../build/tools.yaml). Installer targets read versions and checksums from [`build/tools.generated.mk`](../../build/tools.generated.mk) and install into a user-owned binary directory. They do not update the manifest.

### Run the updater binary directly

Make builds the updater into `bin/` before executing it. This stable path is important on Windows, where security software may block the temporary executable created by `go run`.

To invoke the compiled updater directly:

```sh
bin/tool-updater.exe update --manifest build/tools.yaml --makefile build/tools.generated.mk
```

Pass `--pr-body-output <path>` to write the complete automated pull request body. Each adopted tool with a configured `source.repository` links to that version's GitHub release page. The weekly workflow passes this file to the pull request action.

Use `bin/tool-updater` instead of `bin/tool-updater.exe` on non-Windows systems. The other subcommand regenerates only the Make include:

```sh
bin/tool-updater.exe generate-make --manifest build/tools.yaml --output build/tools.generated.mk
```

There is no separate Make target for regeneration only. The `generate-make` subcommand is the binary-level equivalent. Make does not regenerate the include automatically, so `make install-<tool>` works without Go. After you edit the manifest by hand, run `make update-tools` to refresh all consumers; `generate-make` only updates the Make include, not `versionFiles`. The `internal/tooling` tests fail when the committed include or any declared version consumer is stale.

## Manifest reference

The manifest is YAML with the following top-level properties:

| Property        | Type            | Allowed or required values                                                                                         | Description                                                    |
|-----------------|-----------------|--------------------------------------------------------------------------------------------------------------------|----------------------------------------------------------------|
| `schemaVersion` | integer         | `1`                                                                                                                | Manifest schema version.                                       |
| `cooldownDays`  | integer         | Non-negative integer; omitted or `0` disables the cooldown                                                         | Minimum age, in days, before a release is adopted.             |
| `platforms`     | list of strings | One or more unique `<os>_<arch>` values; OS is `linux`, `darwin`, or `windows`, architecture is `amd64` or `arm64` | Required platforms for every tool and generated Make metadata. |
| `tools`         | list of objects | One or more tools                                                                                                  | Tool definitions described below.                              |

### Tool properties

| Property           | Type    | Allowed or required values                                                                                  | Description                                                                                       |
|--------------------|---------|-------------------------------------------------------------------------------------------------------------|---------------------------------------------------------------------------------------------------|
| `name`             | string  | Lowercase letters, numbers, and hyphens; must start with a lowercase letter or number                       | Stable tool identifier.                                                                           |
| `makePrefix`       | string  | Uppercase letters, numbers, and underscores; must start with an uppercase letter                            | Prefix used for generated Make variables such as `YQ_VERSION`.                                    |
| `version`          | string  | Non-empty                                                                                                   | Currently pinned release version. The value may include a leading `v` when the upstream uses one. |
| `update`           | boolean | `true` or `false`; omitted means `true`                                                                     | Set to `false` to check the source while keeping the current version pinned.                      |
| `notes`            | string  | Optional                                                                                                    | Human-readable compatibility or pinning rationale.                                                |
| `source`           | object  | Required                                                                                                    | Describes how the latest version is discovered.                                                   |
| `downloadTemplate` | string  | Required unless `checksumSource.type` is `none`                                                             | URL template for an asset download.                                                               |
| `platforms`        | map     | Required for checksum-bearing tools; must contain every top-level platform; may add tool-specific platforms | Asset and checksum data for each supported platform.                                              |
| `checksumSource`   | object  | Required                                                                                                    | Describes how the updater obtains or computes SHA-256 checksums.                                  |
| `versionFiles`     | list    | Optional                                                                                                    | Additional repository files whose embedded version must stay synchronized.                        |

### `source` properties

| Property     | Type   | Allowed or required values                                 | Description                                                              |
|--------------|--------|------------------------------------------------------------|--------------------------------------------------------------------------|
| `type`       | string | `github-release`, `stable-text`, or `hashicorp-checkpoint` | Version source parser selected by the updater.                           |
| `repository` | string | `owner/repository`; required for `github-release`          | GitHub repository used for release dates and release-note links.         |
| `tagPrefix`  | string | Optional                                                   | Prefix added to the pinned version to form a release tag, such as `jq-`. |
| `latestURL`  | string | Non-empty HTTPS URL                                        | Endpoint queried for the latest version.                                 |

For `github-release`, the endpoint must return a GitHub release object with `tag_name`. `stable-text` reads the trimmed response body, and `hashicorp-checkpoint` reads `current_version` from the JSON response.

The cooldown needs a release date. `github-release` reads `published_at` and `hashicorp-checkpoint` reads `current_release`. A `stable-text` response carries no date, so the updater reads `published_at` from the GitHub release matching the resolved tag in `repository`. When a cooldown is configured, every updatable tool must be able to resolve a date this way or the manifest fails validation.

### `checksumSource` properties

| `type`                | Required properties                                                      | Behavior                                                                                        |
|-----------------------|--------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------|
| `github-release-file` | `fileTemplate`, `format`; also `orderFileTemplate` when `format` is `yq` | Reads a checksum file from the GitHub release.                                                  |
| `url-file`            | `urlTemplate`, `format`                                                  | Reads a checksum file from an arbitrary URL.                                                    |
| `download`            | None                                                                     | Downloads the asset and hashes its bytes locally.                                               |
| `none`                | `integrity`                                                              | Records a non-SHA-256 integrity method, such as `go-sumdb`; the tool has no platform asset map. |

Supported checksum formats are `standard` (filename in the second column), `basename` (compare only the filename after a path), `first` (use the first field), and `yq` (use `checksums_hashes_order` to locate the SHA-256 column). Every stored checksum must be exactly 64 lowercase hexadecimal characters.

### Platform entries

Each platform entry has these properties:

| Property   | Type   | Allowed or required values                | Description                                             |
|------------|--------|-------------------------------------------|---------------------------------------------------------|
| `asset`    | string | Non-empty; may contain template variables | Release asset name.                                     |
| `checksum` | string | Lowercase 64-character SHA-256 value      | Expected checksum for the asset.                        |
| `os`       | string | Optional                                  | Overrides the operating-system value used in templates. |
| `arch`     | string | Optional                                  | Overrides the architecture value used in templates.     |

### Templates

Asset, download, checksum-file, and checksum-URL templates may use these variables:

| Variable         | Value                                                     |
|------------------|-----------------------------------------------------------|
| `{repository}`   | `source.repository`                                       |
| `{tag}`          | `source.tagPrefix` plus the requested version             |
| `{version}`      | Requested version, including its leading `v` when present |
| `{version_no_v}` | Requested version without a leading `v`                   |
| `{asset}`        | Expanded platform asset name                              |
| `{os}`           | Platform OS, or the entry's `os` override                 |
| `{arch}`         | Platform architecture, or the entry's `arch` override     |

Unknown or unterminated template variables are errors.

### Version files

A `versionFiles` entry keeps another repository file synchronized when a tool version changes:

| Property | Type   | Allowed or required values                                   | Description                                                                                                                |
|----------|--------|--------------------------------------------------------------|----------------------------------------------------------------------------------------------------------------------------|
| `path`   | string | Repository-relative path                                     | File to update. Paths outside the repository are rejected.                                                                 |
| `format` | string | `plain`, `replace`, or `go-checksums`                        | Replace the whole file with the version, replace a version between markers, or populate a Go checksum map between markers. |
| `prefix` | string | Required for `replace` and `go-checksums`; empty for `plain` | Text immediately before the embedded version or map entries.                                                               |
| `suffix` | string | Required for `replace` and `go-checksums`; empty for `plain` | Text immediately after the embedded version or map entries.                                                                |

The `replace` and `go-checksums` prefixes must occur exactly once. Terraform uses `versionFiles` for `.terraform-version`, the Go fallback, and the Helm chart default. Bicep uses it for the `rad bicep download` version and SHA-256 map in `pkg/cli/bicep/tools/download_tools.go`. The `go-checksums` format generates entries keyed by expanded asset name, ordered by platform, and formats the Go file. It includes tool-specific platforms, so Bicep's Windows pins are refreshed and embedded without requiring Windows assets for other tools or changing the build installer's supported platforms.

## Update behavior

- The updater checks the latest version source for every tool.
- A version changes only when the source is a greater semantic version; downgrades are ignored.
- A newer release is adopted only once it is at least `cooldownDays` old. A younger release is reported as held and the current version stays pinned until a later run.
- A tool with `update: false` remains pinned, but its source and current-version checks still run.
- Checksums are refreshed for every configured platform at the selected version.
- A tool's version, checksums, and reported changes are adopted together only after its version and every platform checksum have been checked. Failed source checks leave that tool unchanged and do not block updates to other tools.
- The manifest, generated Make include, Terraform compatibility file, and declared version consumers are written after all tools have been processed.
- When CI requests a pull request body file, adopted versions with a GitHub repository link to their release pages.
- The weekly workflow delegates branch, commit, and pull request maintenance to the pinned `peter-evans/create-pull-request` action. It uses the GitHub App token with DCO signoff and bot commit signing enabled, then queries the pull request's commits through the GitHub API and fails if any commit signature is not verified.

## Verification

Run the focused tests and static checks after changing the updater or manifest:

```sh
go test ./internal/tooling ./cmd/tool-updater
go vet ./internal/tooling ./cmd/tool-updater
make --no-print-directory -n update-tools
```

The Make dry run should invoke `bin/tool-updater` or `bin/tool-updater.exe`, not `go run`.

`TestRepositoryVersionFiles` copies every declared `versionFiles` consumer into a temporary directory, runs the updater's synchronization, and checks that the result matches the committed file. This covers versions and checksum maps for all configured tools without network access, repository writes, or imports of product packages.

## Troubleshooting

- **Windows reports an elevation error for `go run`.** Use `make update-tools`, or build and run `bin/tool-updater.exe` directly. The Make target avoids Go's temporary executable directory.
- **A newer release is reported as held.** The release is younger than `cooldownDays`. Wait for it to age, or change `cooldownDays` in the manifest.
- **The updater reports that a source has no release date.** The source stopped returning `published_at` or `current_release`. Confirm the release exists upstream, and check that a `stable-text` source names a `repository` that publishes GitHub releases for its tags.
- **A checksum is not found.** Check the release asset name, version/tag prefix, checksum-file template, and checksum format together. The updater matches the expanded asset name exactly.
- **Manifest validation fails.** Ensure every checksum-bearing tool defines every platform listed at the manifest's top level, every checksum is 64 lowercase hexadecimal characters, and any `versionFiles` path stays inside the repository.
