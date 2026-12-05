# Develop the Radius CLI

## Purpose

This is the authoritative guide for developing the Radius CLI (`rad`). It covers running `rad` from source, installing a local build, debugging it in VS Code, and the error-handling conventions for CLI code. The CLI entry point is [cmd/rad/main.go](../../../../cmd/rad/main.go); commands live under [cmd/rad/cmd/](../../../../cmd/rad/cmd/) and their implementations under [pkg/cli/](../../../../pkg/cli/). For most CLI work you build `rad` from source instead of using a released binary, so you can test your changes and pick up other contributors' changes. The [first-commit CLI steps](../contributing-code-first-commit/first-commit-03-working-on-cli/index.md) link here for the canonical workflow.

## Prerequisites

- The repository cloned locally and a working build. See [Building the code](../contributing-code-building/README.md).
- Go installed (the version pinned in [go.mod](../../../../go.mod)).
- For debugging: [VS Code](https://code.visualstudio.com/) with the Go extension. The repo ships launch configurations in [.vscode/launch.json](../../../../.vscode/launch.json).

## Steps

### Run rad from source

The fastest way to test a CLI change is `go run`, which builds and runs in one step:

```sh
go run ./cmd/rad/main.go
```

Pass arguments after the path, for example `go run ./cmd/rad/main.go env list`. This must be run from inside the repository so Go can resolve modules.

If you prefer a built binary, run `make build-rad` (see [Building the code](../contributing-code-building/README.md)) and run the binary it writes to `./dist/<GOOS>_<GOARCH>/release/rad`.

### Configure durable archival

`rad startup` and `rad shutdown` require `RADIUS_STATE_REGISTRY` to name an OCI repository without a tag. Modeled `rad app graph app.bicep` output in GitHub Actions requires `RADIUS_GRAPH_REGISTRY`. Authenticate to the registry with Docker credentials; workflows must grant package access and log in before invoking these commands. `RADIUS_STATE_BACKEND` may be unset or `oci`. See [Durable state archive](../../../architecture/state-archive.md#selecting-an-archive) for configuration and GHCR visibility requirements.

Local modeled graph output writes `app-graph.json` without a registry. Missing archive configuration does not prevent `rad version --cli` or other non-archival commands from initializing. Archive failures never fall back to local files. Unit tests for the graph archive adapter use injected archive sessions.

### Diagnose type-version skew

Before resource writes, `rad deploy` checks the CLI release, the selected workspace's control-plane release, and the configured Radius extension pin. Differences produce a warning, not a deployment error. The control-plane release comes from the workspace API's `/version` endpoint, including the Kubernetes API path base, rather than from Helm or the current Kubernetes context. Older targets that do not expose this endpoint produce an explicit unknown-version warning.

Bicep compilation resolves the nearest source `bicepconfig.json` reference, including its relative `extends` chain, and returns it as a `RadiusExtensionPin` alongside the template, rather than writing it into the template's metadata, so generated manifests and published artifacts are not altered by this bookkeeping. The nearest non-null Radius extension declaration wins; cycles, unreadable parents, and chains longer than Bicep's 64-file limit are reported as unverified. This is a configured pin, not proof of the resolved artifact: inline extension declarations can bypass that pin, mutable tags and cached packages can differ, and the compiler does not report the Radius artifact release. Missing configuration, local or digest-pinned extensions, custom tags, floating channel tags, development builds, and configuration that cannot be read as JSON remain unverified. The resolved pin applies only to Radius resources declared directly in the root template; resources declared inside a nested Bicep module always report an unknown pin, since Bicep does not expose per-module pin configuration. The compiler's `imports.version` and `metadata._generator.version` are not Radius release versions.

Use a published exact-version pin for the target release, or upgrade the CLI and target together. The check does not rewrite configuration, refresh the Bicep cache, validate individual properties against server schemas, or assert that matching versions prove compatibility. A deployment failure retains its original error.

Run the portable compatibility scenarios without a cluster:

```sh
go test ./test/functional-portable/cli/compatibility -count=1
```

These scenarios run the command, workspace transport, and deployment HTTP client against in-process services. They use a compiler subprocess fixture and exercise the UCP version route. They verify that warnings precede writes, do not block submission, and do not replace the target's error. They do not replace live-cluster functional tests.

### Configure Bicep

After upgrading `rad`, run `rad bicep download` to install the compiler pinned by that release. If `BICEP` overrides the compiler path, update that executable separately. Remote-template compilation requires Bicep v0.49.2 or later for `--config`.

Local templates retain Bicep's normal per-directory configuration discovery. For a remote template, Radius passes the nearest working-directory `bicepconfig.json` to Bicep using `--config`, preserving relative `extends` paths and other config-relative references without copying the configuration away from its parents. If no working-directory configuration exists, Radius creates its default extension configuration beside the temporary source. Compatibility reporting uses the same selected configuration as compilation.

Bicep v0.48.1 and later require explicit trust for custom Azure cloud endpoint/authority pairs. Built-in Azure profiles remain trusted. Approve only the exact endpoints you intend to use, for example:

```sh
export BICEP_TRUSTED_CLOUDS='[{"resourceManagerEndpoint":"https://management.example.test","activeDirectoryAuthority":"https://login.example.test"}]'
```

On PowerShell, assign the same JSON string to `$env:BICEP_TRUSTED_CLOUDS`. Radius passes the process environment to Bicep; it does not automatically trust a custom cloud. This setting is separate from `BICEP_TRUSTED_REGISTRIES` and does not disable TLS certificate verification.

### Create a wrapper script (optional)

If you frequently run a local build of `rad`, wrap `go run` in a script so it behaves like the real command. Create a file named `dev-rad` on your `PATH`:

```sh
#!/bin/sh
set -eu
go run /path/to/radius/cmd/rad/main.go "$@"
```

Replace `/path/to/radius` with your repository root, then `chmod +x dev-rad`. Because the script uses `go run` with an absolute path, you can run `dev-rad` from any directory.

### Install a local build

Use the Makefile to install a local build without an elevated shell:

```sh
make install
```

The default destination matches the release installer: `$HOME/.local/bin/rad` for non-root macOS/Linux users and `%LOCALAPPDATA%\radius\rad.exe` on Windows. When run as root on macOS/Linux, it uses `/usr/local/bin/rad`. Make creates the destination directory if needed.

Override the destination with `RAD_LOCATION`, using the full executable path (`rad.exe` on Windows). Quote paths that contain spaces:

```sh
make RAD_LOCATION="$HOME/my custom bin/rad" install
```

You can also set `RAD_LOCATION` in the environment; a Make command-line assignment takes precedence. Ensure the destination directory is on your `PATH`. On macOS/Linux, add `export PATH="$HOME/.local/bin:$PATH"` to your shell profile if needed. On Windows, add `%LOCALAPPDATA%\radius` to your user `PATH` and open a new shell.

### Test Windows background execution

Run the focused Windows process tests on a native Windows host:

```powershell
go test ./pkg/process ./pkg/cli/style ./test/windowless -count=1 -timeout=2m
```

The process unit tests verify the Windows no-window creation flags. When `RADIUS_TEST_RAD_BINARY` is unset, the integration test builds `rad.exe`; otherwise, it uses the binary at that path. It launches `rad.exe` non-detached with piped output inside a kill-on-close Windows Job Object and verifies `rad version --cli --output json`, a windowless Bicep child, and process-tree cancellation. CI prebuilds the binary outside the Go test process and runs these tests on Windows amd64 and arm64.

### Debug rad in VS Code

The repo's [.vscode/launch.json](../../../../.vscode/launch.json) defines the **"Debug rad CLI (prompt for args)"** configuration, which launches [cmd/rad/main.go](../../../../cmd/rad/main.go) and prompts you for the command-line arguments to run.

1. Set a breakpoint — click the gutter to the left of the line numbers. For example, break at the start of the `Run` method in [pkg/cli/cmd/version/version.go](../../../../pkg/cli/cmd/version/version.go) to debug `rad version`.
2. Open the **Run and Debug** pane and select **"Debug rad CLI (prompt for args)"** from the drop-down.
3. Click the green triangle to start. The project builds first (this can take a moment).
4. When prompted, enter the arguments to debug (for example `version`, or `env list`) and confirm. Execution stops at your breakpoint.

> ⚠️ VS Code debugging does not support interactive user input. To debug a command that prompts for confirmation, pass `--yes` in the arguments to bypass the prompt. This does not apply to `rad init`, which is always interactive.
>
> 📝 On **macOS**, the first debug session with a new Go version may take 1–2 minutes and prompt for your password — this is expected.

### Write code for the CLI

Use the injected `output.Interface` for command output: `WriteFormatted` for result data and `LogInfo`/`BeginStep` for status messages. The root command routes status messages to stderr in JSON mode (including Bicep helper messages and legacy package-level logging), while keeping table-mode output unchanged. Errors go to stderr. Do not write diagnostics directly to stdout.

Commands returning data with `--output json` must emit a single JSON document, including when a list is empty; status-only commands need not invent a JSON result. Honor the requested format instead of hard-coding table output (for example, `rad rollback kubernetes --list-revisions --output json`). Regression tests should parse the complete captured stdout, not just extract its JSON portion, and check errors separately. Do not merge stderr into stdout when piping JSON to another tool.

`rad init` is an interactive wizard with a human-readable progress display and summary, not a machine-readable result. It has no supported output-format parameter. For backward compatibility, a hidden `--output`/`-o` flag accepts any value but is ignored with a warning on stderr. For unattended setup, use the explicit installation, workspace, resource-group, and environment commands with the required inputs instead.

Classify errors as *expected* or *unexpected*:

- **Expected** — a known state that is not a bug, such as "application not found". Return these as plain user-facing messages using `clierrors.Message` or `clierrors.MessageWithCause`. Write complete sentences ending with a period, for example `"The application could not be found."`.
- **Unexpected** — an unknown state that could be a Radius bug, such as a partial HTTP response. Return these as-is so the user sees full troubleshooting information, optionally wrapping them with context.

```go
// Classify expected errors and return them as basic user-facing messages.
result, err := findApplication(id)
if errors.Is(err, NotFoundError{}) {
    return clierrors.Message("The application %q could not be found.", applicationName)
} else if err != nil {
    // optional: wrap the error to add context.
    return fmt.Errorf("error retrieving application: %w", err)
}
```

## Verification

- `go run ./cmd/rad/main.go version` prints version information that includes your local changes.
- After `make install`, running `rad version` from any directory resolves to your freshly installed build. Check `command -v rad` on macOS/Linux or `Get-Command rad -All` in PowerShell to verify which executable your shell resolves.
- A breakpoint set in `cmd/rad/` is hit when you run **"Debug rad CLI (prompt for args)"**.
- On Windows, the focused process tests pass on the native architecture.

## Troubleshooting

- **`go run` fails to resolve modules.** Run it from inside the repository; Go needs the module context.
- **The debugger never stops at your breakpoint.** Confirm you selected **"Debug rad CLI (prompt for args)"** and that the breakpoint is on an executable line in code the command actually reaches.
- **A debugged command hangs waiting for input.** Add `--yes` to the prompted arguments (except for `rad init`).
- **`make install` is denied.** Check the selected destination's permissions and any `RAD_LOCATION` override. Use a user-writable directory instead of `sudo` for a user-local install.
- **`rad` still runs an older release.** Check `command -v rad` on macOS/Linux or `Get-Command rad -All` in PowerShell. Put the local build's directory before other installations on `PATH`; refresh your shell's command cache or open a new shell.
- **Archival reports a configuration error.** Configure `RADIUS_STATE_REGISTRY` for startup/shutdown or `RADIUS_GRAPH_REGISTRY` for GitHub Actions graph output, authenticate to that registry, and unset `RADIUS_STATE_BACKEND` or set it to `oci`.
