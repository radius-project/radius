# Contributing to GitHub Actions workflows

## Purpose

This is the primary doc for adding or changing the CI/CD workflows that build, test, and release Radius. It is reference material for anyone editing the automation under `.github/workflows/`. The detailed, rule-by-rule conventions live in the [GitHub Workflows instruction file](../../../../.github/instructions/github-workflows.instructions.md), which Copilot applies automatically to any `.github/workflows/*.yml`/`*.yaml` file you edit; this doc gives the map of where the workflows live and how to change them safely.

## Where these files live

- `.github/workflows/` — the workflow definitions that run on every push, pull request, and release.
- Reusable/shared workflows are referenced from the org-level [`radius-project/.github`](https://github.com/radius-project/.github) repository (for example the spellcheck and linter workflows), so a fix there can affect every repo.

## Conventions

Follow the [GitHub Workflows instruction file](../../../../.github/instructions/github-workflows.instructions.md). Its emphasis for Radius:

- **Fork-testability** — a workflow must be runnable from a fork without access to repository secrets; gate secret-dependent steps rather than assuming they exist.
- **Least privilege** — set explicit `permissions:` blocks; default to read-only and grant write only where needed.
- **Pin and cache** — pin action versions and cache dependencies to keep runs fast and reproducible.

### Manual tests with registry write access

`long-running-azure` publishes Bicep test recipes to GHCR, and `repo-radius-state-e2e` writes and deletes GHCR state artifacts. Both require `packages: write`; a test package name does not limit the token to that package. In the canonical repository, scheduled and manual runs of these workflows require protected main so arbitrary dispatched branches do not execute with that authority. Fork-local manual state tests remain available against the fork's own package.

These restrictions do not change the release pipelines, release tag requirements, snapshot artifacts, or main CLI `edge` publication. Cloud functional-test credential isolation is separate. Workflow conditions supplement, rather than replace, repository protections and registry authorization policies.

### Deploy trusted cloud helpers before workflow activation

Trusted helpers loaded from `main` must merge there before the workflows that import them. Include their local imports, actions, and tool dependencies in the prerequisite change. Helpers present only in a candidate or merge-group checkout cannot satisfy a checkout of `main`; rebasing onto an unmerged helper branch is not sufficient.

Pass the trusted repository variable `TEST_BICEP_TYPES_REGISTRY` to the helpers through the workflow environment, never through candidate receipts or artifacts. The helper accepts a bare lowercase ACR hostname ending in `.azurecr.io`, with a 5 to 50 character alphanumeric registry name, and fixes the types repository to `/test/radius`; changing the configured hostname does not require a helper edit. Hostname validation checks syntax, not registry ownership: repository configuration and Azure authorization remain the trust boundary. GHCR image and recipe destinations remain fixed under `ghcr.io/radius-project/dev`.

Run `make test-cloud-test-helpers` with Node.js 24 for credential-free helper tests and offline prepared-base dependency checks. The target installs pinned yq automatically. The dependency checks load helper exports in a temporary base tree, check local-action and installer dependencies, and fail if required files are removed. Keep that explicit inventory current when helper imports or tool dependencies change. These checks do not verify workflow checkout selection, candidate isolation, or the activation job graph; tests accompanying workflow activation must cover those separately.

Run `make test-cloud-test-helpers-native` with Node.js 24, OpenSSL, curl, Docker, GNU `timeout`, and free localhost port 5000 to verify real TLS export. This separate target installs pinned yq and ORAS automatically; Docker is not required for `make test-cloud-test-helpers`. Both targets add their install directories to the test process's PATH in the same invocation, defaulting to `$HOME/.local/bin`; override `YQ_INSTALL_DIR` and `ORAS_INSTALL_DIR` for isolated installations. First-time tool installation requires network access. The native fixture uses a digest-pinned registry image and retries transient pulls on a cache miss. It removes only its own container and temporary files, verifies OCI bytes, and reproduces the failure without `--from-plain-http=false`; it does not contact Azure, GHCR, or ACR.

The native target also reproduces both ORAS's post-copy manifest read failure and explicit tag readback failure against a TLS loopback registry. It tests bounded digest/tag visibility, stalled or dropped manifest reads, rejected writes, authorization failures, and mismatched content without repeating uploads. To run only these transport cases without Docker, use `node --test --test-name-pattern='native publisher' .github/scripts/cloud-test-artifacts.integration.test.mjs` with the pinned ORAS on PATH, Node.js 24, and OpenSSL. These are local transport tests, not cloud acceptance. Cloud helper changes must reach protected `main` before live PR, merge-queue, or deployment-engine dispatch runs can exercise them: Setup selects that revision as `TRUSTED_SHA`, even when a manual dispatch selects a candidate source branch. Confirm the uploader checkout contains the changed helper and the cloud functional test jobs actually execute and pass before claiming cloud acceptance.

### Shared Terraform state storage for cloud tests

`functional-test-cloud.yaml` and the daily `long-running-azure.yaml` suite pass the trusted repository variables `TEST_TERRAFORM_STATE_RESOURCE_GROUP` and `TEST_TERRAFORM_STATE_STORAGE_ACCOUNT` through the workflow environment, the same way as `TEST_BICEP_TYPES_REGISTRY`. They name the long-lived account that holds `Test_TerraformCloudBackend_AzureRM` state, and `purge-azure-test-resources.yaml` uses them to delete old test containers. See [Shared Terraform state storage account](../contributing-code-tests/running-functional-tests.md#shared-terraform-state-storage-account) for why it exists and how to recreate it.

### Native stacks in cloud functional CI

GitHub [runs `pull_request_target` workflows from the default branch](https://github.blog/changelog/2025-11-07-actions-pull_request_target-and-environment-branch-protections-changes/), so cloud Setup requires `github.ref` to be `refs/heads/main` even for release and feature PRs. Separately, the PR must target a protected `main`, `features/*`, or `release/*` branch in `radius-project/radius`. For an ordinary PR the target is `pull_request.base.ref`; for a [native stack](https://docs.github.com/en/pull-requests/how-tos/merge-and-close-pull-requests/optimizing-ci-for-stacked-pull-requests) it is `pull_request.stack.base.ref`, not the layer below.

For native stacks, Setup reads the live PR and fails closed unless its head, immediate base, and stack metadata match the event. After a stack changes, request a fresh PR event: rerunning an old event reuses its snapshot. Checkout uses the event's head SHA and diffs against the immediate base SHA. The same fork and approval gates apply. Because Setup imports `.github/scripts/cloud-test-context.mjs` from protected `main`, changes to it take effect only after they merge. Run `make test-cloud-test-helpers test-publishing-isolation` to test it locally.

### Cloud publishing credential isolation

Cloud builds have read-only tokens and generate images, recipes and types in a TLS-local registry, then hand off a raw OCI archive through native Actions artifacts. Fresh trusted jobs check the exact run/source/artifact identity and trusted test destinations, reject unsupported OCI content, and use ORAS to copy data without executing candidate code. Images/recipes retain fixed `ghcr.io/radius-project/dev` paths; test types use the registry selected by the repository variable `TEST_BICEP_TYPES_REGISTRY` and the fixed repository path `test/radius`.

**Approved cloud tests are intentionally allowed to write to Test ACR.** Both the `upload-test-types` job and candidate test jobs use the existing `AZURE_SP_TESTS_APPID`, `AZURE_SP_TESTS_TENANTID`, and `AZURE_SUBSCRIPTIONID_TESTS` settings. There is no separate Test ACR publisher identity, environment, or federation prerequisite. Existing contributor approval remains required; Test ACR is a shared test resource, not a credential-isolation boundary against approved candidate code.

The trusted uploader validates source/artifact identity before Azure login and publication, uses producer tags, and records receipts. `TEST_BICEP_TYPES_REGISTRY` must be a bare lowercase public ACR hostname with a 5-50 character alphanumeric registry name followed by `.azurecr.io`; missing values, URLs, paths, ports, and other suffixes are rejected. Login derives the ACR name only after validation and passes it as a quoted argument. The value comes from repository settings, never candidate artifact or receipt metadata. Both uploader checkouts, including its Azure login helper, use `TRUSTED_SHA` rather than a merge-group candidate revision. The trusted helper must support this validated variable contract on protected `main` before workflow activation; editing only the candidate helper or login is insufficient. GHCR destinations remain fixed and write credentials stay isolated in `upload-ghcr`; candidate tests have only `packages: read`. Production registries and credentials are untouched. No live Azure roles, federation, environments, secrets, or registry variables are changed by this workflow update, and it does not claim live access verification.

The build owns the canonical `test-<UNIQUE_ID>-<run_id>-<producing_attempt>` tag, where `UNIQUE_ID` is `func` followed by ten lowercase hexadecimal characters. It exports `REL_VERSION` for both upload jobs and all test image/recipe consumers. Validators bind this tag to the trusted unique ID and authenticated producing run/attempt, including archive metadata and publication receipts. Rerunning only uploads or tests reuses the successful producer's tag; rebuilding generates a new attempt tag even if setup is not rerun. Publication receipts and the final report identify the actual producer tag. Old `pr-func...` artifacts are rejected: start a fresh workflow run rather than retrying old-format work.

Before each upload, the publisher independently hashes the imported root and checks its size and media type against the receipt. Registry diagnostics identify `copy`, `digest-readback`, and `tag-readback` phases and emit only sanitized HTTP methods, allowlisted paths, status codes, and recognized request IDs; raw ORAS debug output, headers, response bodies, and signed URLs are not emitted. A failed copy is recoverable only when its final two traced requests are a successful root tag PUT followed by the expected root digest GET, and that GET returned 404 or got no response before ORAS exited with code 1 or the publisher's timeout stopped it. The publisher never repeats the copy: it verifies both digest and tag against the expected bytes, retrying only a manifest GET that returned 404 or got no response, at most five reads per reference with 1/2/4/8-second waits and a ten-second timeout per read. Missing or unrecognized evidence, authorization failures, a stall on any other request, and digest mismatches fail closed. Receipts record only fully verified publications, and a publisher failure still prevents cloud tests from running. Capture remains a standalone sparse-checkout helper; the full trusted publisher also requires `.github/scripts/release-reconciliation.mjs` for the shared bounded visibility policy.

**Before merging cloud isolation:** configure the repository Actions secrets `RADIUS_TERRAFORM_PRIVATE_MODULES_CLIENT_ID` and `RADIUS_TERRAFORM_PRIVATE_MODULES_PRIVATE_KEY` for a dedicated App installed only on `radius-project/terraform-private-modules`, with **Contents: read** and implicit **Metadata: read**. Verify the App installation, permissions, and repository read access; secret-name presence does not verify them. Each test job checks both credentials and mints a short-lived installation token immediately before running tests, requesting only that repository and Contents read. The token is passed as `GH_TOKEN`, is not exported across jobs or uploaded as an artifact, and uses the action's default post-job revocation. Minting after setup leaves the one-hour lifetime sufficient for the remainder of the 60-minute job.

The dedicated read-only App private key is deliberately used on the same runner as candidate code. Candidate code could obtain that key and mint additional tokens within the App's installation permissions; short token lifetime and revocation do not isolate the key. Keep this App narrowly installed and read-only; it must not be the broad reporting App. The broad functional-test App key stays on trusted controller/reporting runners, never candidate tests. Per-suite results keep the existing checks/PR-scoped `GITHUB_TOKEN`, with contents and packages read-only. Cloud tests retain contributor approval and necessary Test-tenant identities. Verify the full new controller path **after merge from protected main**, or in an explicitly approved isolated environment, not by privileged dispatch from a PR ref.

Cloud tests do not publish production Bicep extensions. Keep elevated workflow definitions and production write credentials on trusted publishers, including on maintained PR base branches. Test identities must have no production rights. GHCR grants are repository-scoped; read-only defaults, `dev/` prefixes and environment names are not package ACLs. The workflows do not configure secrets, registries or package access.

## Steps

1. Find the workflow under `.github/workflows/` and identify any reusable workflows, Make targets, or scripts it calls.
2. Put multi-step build, test, or deployment logic in a Make target or script that contributors can run locally. Keep workflow YAML focused on triggers, permissions, runner setup, identity, and orchestration.
3. During development, add or enable `workflow_dispatch` when a safe manual trigger is needed. Do not merge a manual trigger for a workflow that must only run from another event.
4. Gate jobs that require organization secrets or infrastructure so the build and validation portions still run from a fork.
5. Set the smallest explicit `permissions:` block at the workflow or job level.
6. Open the pull request as a draft and run the workflow from your branch. Confirm its trigger, job graph, artifacts, and failure behavior before marking the pull request ready.

### Go module downloads

After setting up Go, use the local `.github/actions/go-mod-download` composite action before compiling Go. It runs `go mod download` with HTTP/2 disabled and up to five attempts, waiting 5, 10, 20, and 40 seconds between attempts. Set `working-directory` when the source checkout is not at the workspace root. The `module-directories` input defaults to `.` and accepts one module directory per line, relative to `working-directory`.

Jobs that run `make build`, `make docker-build`, or `make docker-multi-arch-push` must download the independent test modules as well as the root module:

```yaml
- name: Download Go modules
  uses: ./.github/actions/go-mod-download
  with:
    module-directories: |
      .
      test/magpiego
      test/testrp
```

Jobs that compile only the root module, including the current GoReleaser builds, can keep the default. Module downloads do not cover unrelated `go install` commands outside these modules.

### Docker image pulls

The `.github/actions/create-local-registry` composite action first runs `use-docker-hub-mirror.sh`, which adds `https://mirror.gcr.io` to the Docker daemon's `registry-mirrors` and reloads the daemon without restarting it. Docker then pulls Docker Hub images from the mirror first and falls back to Docker Hub if the mirror fails. Image names and digests don't change. The Script Tests job runs the same script before its tests that pull from Docker Hub. If the script can't apply the mirror, it prints a warning and pulls go to Docker Hub as before.

The action then uses a cached `registry:2` image when available. Otherwise, it pulls the image with up to five attempts. Each pull has a 60-second timeout. The waits start at 5, 10, 20, and 40 seconds, with a random addition of up to the same delay to spread retries across jobs. Known permanent errors, such as authentication failures and missing manifests, stop without retry. For Docker Hub images, `unauthorized: authentication required` is retried, because Docker Hub sometimes briefly rejects anonymous pulls of public images. The script preserves Docker's final exit code and output. The pull step has a 10-minute timeout.

### GitHub Packages cleanup

When you first publish a `dev/` package, add its exact name (for example, `dev/controller`) on its own line in the [cleanup inventory](../../../../.github/scripts/purge-old-images-packages.txt). The workflow token cannot enumerate organization packages, so cleanup queries only the names in this file. An omitted package receives no cleanup and produces no warning.

Before relying on scheduled deletion, a package administrator must verify **each inventory entry**: open the package's **Package settings → Manage Actions access** and confirm that `radius-project/radius` has the **Admin** role. Record the package name and verified role, or flag it for an Admin grant if access is missing. Scope any required grants to those `dev/` packages, not release packages. The job's `packages: write` permission does not establish this package-level role. See [GitHub's package access guide](https://docs.github.com/en/packages/learn-github-packages/configuring-a-packages-access-control-and-visibility#ensuring-workflow-access-to-your-package).

Both scheduled cleanup and manual dry runs execute only on protected `main` in `radius-project/radius`. To preview, run `gh workflow run purge-old-images.yaml -R radius-project/radius --ref main -f dry_run=true`. Compare the `Checked dev/...` lines with the inventory; `Would delete` identifies eligible versions without deleting them. A successful dry run verifies read access, not deletion authority.

The scheduled `purge-old-images.yaml` workflow uses `.github/scripts/purge-old-images.sh` to remove old `dev/*` package versions whose tags all start with `pr-`. Deleting a version removes every tag on it, and identical content pushed under another tag, such as a functional test run's `test-*` tag, shares the same version, so versions with any other tag are kept. Package and version list requests use the shared bounded HTTP retry policy. Deletes use the same selective retry policy; HTTP 404 is accepted because a previous attempt may have completed before its response failed. HTTP 400 is skipped only when the response is a single valid JSON object whose `.message` exactly equals `Publicly visible package versions with more than 5000 downloads cannot be deleted. Contact GitHub support for further assistance.` or `You cannot delete the last tagged version of a package. You must delete the package instead.` The script warns that the version is protected, keeps the version and package, does not count it as deleted or already deleted, and continues with later versions and packages. All other HTTP 400 responses, plus HTTP 409 and 422, fail the run and log the GitHub error message. HTTP 403 with `Retry-After` is retried within the existing 300-second request budget, unless `x-ratelimit-remaining` is 0. If the wait exceeds that budget, retries are exhausted, or the primary rate limit is reached, the script writes a warning and stops without failing; the next scheduled run starts cleanup again. Authentication, authorization, and other permanent errors fail at once. Error messages from the GitHub API are written to the log. Manual workflow runs default to dry-run mode so contributors can verify the selected versions before enabling deletion. Run `bash .github/scripts/purge-old-images_test.sh` to check retries, filtering, pagination, and deletes without GitHub access.

### Keep change detection separate from executable helper code

[`__changes.yml`](../../../../.github/workflows/__changes.yml) first checks out the caller-selected repository and ref to inspect changes as data. Its Filter step must finish in that checkout at the workspace root. For `pull_request_target` and `workflow_run`, a second checkout then restores `.github/scripts/changes.mjs` from `github.repository` at `github.sha` before Set result imports it. Do not select this executable helper using the comparison inputs or a PR/workflow-run head SHA. A failed trusted checkout or import must fail the job without falling back to PR content.

Before Filter, the workflow checks that the comparison base commit exists locally. It uses `base_sha` when supplied, otherwise the PR or merge-group base SHA. If missing, it fetches that commit and its history from `github.repository` using a command-scoped read token, without changing the checked-out head or persisting credentials. A full-history fork checkout can still lack newer upstream commits; increasing fetch depth does not fix that. A failed base fetch must fail the job rather than continue with an incomplete comparison.

The comparison checkout's `allow-unsafe-pr-checkout: true` permits fetching fork content for inspection; it does not make that content safe to execute. Do not insert repository scripts, local actions, or package installation between comparison checkout and trusted restoration. Ordinary `pull_request` and `merge_group` calls retain their existing behavior. The `files`, `ref`, `repository`, `base_sha`, and string-valued `only_changed` interface is unchanged: PR and merge-group events use the filter result, other events with a base SHA use it, and events without either return `"false"` so downstream work runs.

Run `make test-workflow-changes` for the helper and workflow wiring tests. They cover output/error behavior, release-metadata and mixed-input file sets, required-check failure propagation, import fixtures, and the actual base-fetch command against local Git repositories, including a full-history fork missing its upstream base, an already-present base, and an unavailable base. They do not run the live checkout action.

### Filter release metadata without skipping release validation

The shared skip allowlist includes `CHANGELOG.md`, `versions.yaml`, `docs/release-notes/v*.md`, and `.github/release-plans/v*.yaml`. All changed paths must match the allowlist before consumers skip expensive work, including deletions, type changes, and both sides of renames. The existing changed-files action counts all paths and matching paths; its `only_changed` output is insufficient because it omits deletions. Metadata mixed with source, build inputs, tests, or any workflow still runs the full work, including workflows that would otherwise match the existing skip patterns. Selection depends on paths, not a PR's title, author, labels, or number.

For matching-only release-metadata PRs and merge groups, snapshot/CLI/image builds, full Go and Windows CLI tests, cloud and non-cloud functional tests, Bicep validation, and reference-doc generation skip. The required `Lint` job instead runs `test-workflow-changes`, `test-release-version-format`, `test-changelog-range`, `test-changelog-config`, `test-prepare-release`, and `test-release-plan`. It does not compile Go, install Helm, or regenerate code. The shared `release_metadata` output limits this path to release-related changes: ordinary documentation, configuration, and publisher-only changes retain their existing skip behavior, including skipping `Lint`. Run the focused targets locally with the [basic prerequisites](../contributing-code-prerequisites/), Node.js 24, yq, jq, and git-cliff available. The `make install-yq install-jq install-git-cliff` targets install the pinned tools.

The trusted `release-plan.yaml` workflow keeps the actual changed-file list separate from the files the validator reads. Both PR and merge-group snapshots download the changed files plus `CHANGELOG.md`, once each, from the captured PR head SHA. An RC leaves the root changelog unchanged, but validation still compares its contents. Do not add that unchanged file to the changed-file list or fetch it from current `main`; missing or unreadable snapshot inputs must fail validation.

Run `bash .github/scripts/validate-release-plan_test.sh --snapshots-only` to exercise both production snapshot scripts with mocked GitHub responses, fresh head directories, and the real validator. These regressions also run through `make test-release-plan`; the full suite additionally checks both snapshots against real release preparation.

`Build Check`, `Lint`, `Unit Test Run`, and the app-owned `Functional Test Run` still complete for filtered changes and fail if change detection fails. When a newer push cancels a run, they end canceled instead of failing; a canceled check still blocks merging. `Build Check` and `Unit Test Run` also check each needed job and matrix leg through the Jobs API (`.github/scripts/check-needed-jobs.mjs`), because `needs` can report a matrix job as successful when a leg was cancelled before a runner picked it up. Jobs inside a reusable workflow call may be skipped, since which ones run depends on the event. For the same reason, the check names each matrix leg of a direct job and fails if one is missing, but for a reusable workflow call it only requires at least one job and checks the result of each job it finds. An absent or invalid path count is an error, not permission to skip; an empty diff runs the full work. Cloud status aggregation also includes authorization, setup, and skip-report failures. The independent trusted `release-plan.yaml` validator, PR policy checks, and tag-build, staged-installation, approval, and publication gates remain unchanged. Pushes, schedules, and dispatches without a comparison base still run the full work.

After a filter change merges, refresh an existing generated release PR through Prepare Release rather than rerunning an old workflow attempt. PR workflows need the updated revision, and cloud tests use the trusted base revision. A plan whose product source is `HEAD` must be regenerated when `main` advances; the release-plan validator deliberately rejects the stale source pin.

### Main Bicep publishing

[`build-main.yaml`](../../../../.github/workflows/build-main.yaml) calls [`__publish-bicep-types.yaml`](../../../../.github/workflows/__publish-bicep-types.yaml) to publish the Radius development tag, `edge`, to GHCR. It uses the main queue, Helm gate and protected `publish-bicep` environment. It does not publish release tags, regenerate types externally or mirror them to production ACR.

The publisher accepts protected canonical main pushes and manual main runs. Successful `only_changed=true` detection permits a skip; failed/missing detection, unexpected skips, and publication failures fail Build Summary. These main-only requirements do not add a precondition to release-tag publishing.

Read-only generation captures a native Bicep OCI tar once, using pinned tools, isolated `ociEnabled=true` configuration, and a local registry without credentials. A fresh trusted uploader validates source/run/artifact identity, native digest verification and the Bicep provider contract, then uses ORAS without executing downloaded code. Standard source/revision annotations retain provenance.

One serialized job publishes `ghcr.io/radius-project/bicep-types-radius:edge` with `GITHUB_TOKEN`, verifies the uploaded digest, checks Public visibility, and anonymously hashes the manifest by digest before reporting success. GHCR can briefly answer 404 for a manifest it just accepted, including ORAS's own read right after the tag write, and a tag read can briefly return the previous manifest. Only ORAS's exact `not found` message for that manifest, or a tag that still serves other bytes, is re-read, up to 5 reads with 15 seconds of waits in total, without another upload. Any other error, or other bytes read by digest, fails at once. If the re-reads run out, the job fails with a digest mismatch when the last read returned other bytes, or reports that the manifest was not visible when it was still missing. It neither requests a private ACR copy nor mints a private Bicep App token. `build-main.yaml` no longer forwards publisher App secrets to this reusable workflow; Deployment Engine release operations use the release App instead.

The `bicep-types-radius-<run-id>.tar` snapshot and per-attempt receipts have 30-day retention. Current-main retries reuse the snapshot and original generation evidence without rebuilding. A stale first attempt skips before mutation; a superseded retry fails closed because previous writes may be partial. Inspect the GHCR tag and receipts before recovery from current main; missing/expired snapshots require a new approved run. New receipts contain GHCR evidence only. Historical mirror receipts are not rewritten or accepted as GHCR-only retry state.

#### Package access and upload recovery

The source repository's `GITHUB_TOKEN` needs permission to publish the canonical package; the trusted uploader requests `packages: write`. No PAT is needed. Keep snapshot generation read-only and manual writes restricted to trusted publishers.

The first GHCR upload may create a private package. Radius uploads, verifies and persists its digest before checking public visibility and anonymous digest access. Private/internal visibility, lookup failure or failed anonymous access leaves an honest `uploaded` receipt with the GHCR digest and fails the job. A package admin must use **Packages -> bicep-types-radius -> Package settings -> Change visibility -> Public**, then rerun using the original snapshot. Visibility is never changed automatically; `published` requires all three checks.

Run the focused checks without registry credentials:

```bash
make install-yq
PATH="${YQ_INSTALL_DIR:-$HOME/.local/bin}:$PATH" node --test .github/scripts/bicep-types.test.mjs
actionlint .github/workflows/build-main.yaml .github/workflows/__publish-bicep-types.yaml
```

For the actual main-publisher capture-to-prepare roundtrip, have Docker running and Node.js, curl and tar available, then run:

```bash
make install-bicep install-oras install-yq
PATH="$HOME/.local/bin:$PATH" make test-bicep-types-native
```

The test checks the tool versions against `build/tools.yaml` and uses the committed generated Radius types without regenerating or copying them. It runs the real `capture()` and `prepare()` with native Bicep and ORAS against an owned plaintext registry on a random loopback port. An OCI-disabled control uses the same absolute index path; successful capture exercises the publisher's isolated scratch configuration. It checks the raw archive, native manifest/config/layer digests and bytes, source-only annotation stamping, and original-generation evidence across preparation retries. The owned container, volume and temporary files are removed afterward. No credentials, external registry publishing or global trust changes are used. A second case runs the pinned ORAS against a loopback registry that accepts writes but answers manifest reads with 404, and checks that its error text still matches what the publisher re-reads, while a rejected manifest write and a digest missing from the source layout do not. Ubuntu unit CI installs the tools in a preceding step and runs this target separately from the cloud TLS capture test.

### Bicep extension consumers

Active Radius configs read `ghcr.io/radius-project/bicep-types-radius` and `ghcr.io/radius-project/bicep-types-aws` with `experimentalFeaturesEnabled.ociEnabled=true`. Development uses `edge`, not the former ACR development `latest`; release channels, full version/RC tags and digest pins retain their meaning. The shared CLI config writer and general Bicep image configs use these defaults; existing user configs are not rewritten. Tagged Bicep image builds instead pass `BICEP_RELEASE_PLAN` and the exact `BICEP_EXTENSION_TAG`: approved `ghcr-v1` plans select GHCR full-version refs with OCI enabled, selector-free legacy plans retain ACR full-version refs, and unknown selectors fail closed.

When changing consumer defaults, inspect the config generated by the target CLI and verify anonymous restore/build against both packages at the references the consumer actually uses. A successful `edge` restore does not verify a channel, full version, RC or digest pin. Preserve exact historical manifest digests for pinned consumers; do not rebuild missing historical artifacts.

The secure CI registry certificate already covers `localhost` and `radius-registry`. Native Bicep OCI publication treats loopback names as HTTP, so Bicep extension and recipe targets use `radius-registry:5000`; Docker/ORAS capture retains `localhost:5000`. The secure Kind action adds the registry's network address to CoreDNS because Docker's alias alone is not visible to pods; workloads retain the existing `global.rootCA.cert` trust mount. Exercise native `bicep publish-extension`, `rad bicep publish-extension`, restore/build and recipe publication with isolated certificates; JSON checks alone do not verify transport. A failed loopback publication does not imply loopback restore fails. Local generic OCI success is not proof that the public GHCR packages or AWS release artifacts exist.

#### Consumer coverage and remaining ACR references

The active production defaults use canonical GHCR refs in the shared CLI/init writer, downloaded-template fallback, general image generator, `ghcr-v1` release-container config, checked-in root/`.radius`/dynamic-RP configs, functional cloud/noncloud/long-running config writers, state-test generator, local functional runner's AWS extension, and isolated vendored recipe-pack compiler. The local runner retains its built Radius and `testresources` extensions. Existing user configs and explicit custom registries are not rewritten; full-version, channel and digest pins are not silently replaced by `edge`. Recipe and container-image registries are separate from extension defaults.

The long-running workflow migrates canonical production refs in both the temporary released-source root config and its nested dynamic-RP config. Only ACR development `latest` maps to GHCR `edge`; existing GHCR `latest`, exact tags and digest pins keep their meaning. Custom refs, unrelated extensions and formatting are retained; only the nested test config gets the existing private `testresources` and credential settings. This does not edit the release branch or its approved plan. Missing versioned GHCR refs fail rather than falling back to edge.

Use this inventory to distinguish historical ACR references and Test ACR from active production publishing:

| Class                                                   | Files or surfaces                                                                                                                                               | Required treatment                                                                                                                          |
|---------------------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------|
| Retired transitional publishing and readback            | Main private-copy interface, release mirror staging, private promotion helper and mandatory GHCR-to-ACR parity readback                                         | Removed together in final retirement. New publication verifies GHCR only.                                                                   |
| Explicit legacy approved contract                       | `release-bicep-extensions.mjs`, `verify-release-build-contract.sh` and selector-free plan handling                                                              | Preserve exact historical ACR semantics; reject new mutation requiring the retired writer before approval/tag creation.                     |
| Historical evidence and intentional compatibility tests | `.github/release-plans/`, `.github/release-parity/baselines/`, release collector/promotion/parity/manifest/build-contract tests, historical `eng/design-notes/` | Retain published plans, locks, digest evidence and tests of the legacy path. They are not active consumer defaults.                         |
| Exact old-to-new reference migration                    | Long-running workflow's canonical-registry match                                                                                                                | Retain the old hostname only to recognize old released-source configs. It is not a read or publish destination.                             |
| Test-only or explicit overrides                         | `TEST_BICEP_TYPES_REGISTRY`, private `testresources`, `purge-azure-test-resources.yaml` targeting `test/radius`, custom config/pin tests                        | Outside production extension retirement; retain Test ACR and user-selected references. Unrelated image/recipe registries are also excluded. |

#### Release producers and finalization

For each `ghcr-v1` release, the AWS companion workflow publishes the immutable AWS full version. The Radius controller authenticates its generation evidence before creating the Radius tag. The tagged [`build-release.yaml`](../../../../.github/workflows/build-release.yaml) calls [`__publish-release-bicep.yaml`](../../../../.github/workflows/__publish-release-bicep.yaml) to publish the immutable Radius full version and records both digests in `bicep-extension-lock.json`. The [v0.63.0 paired lock](https://github.com/radius-project/radius/releases/download/v0.63.0/bicep-extension-lock.json) identifies the [AWS producer](https://github.com/radius-project/bicep-types-aws/actions/runs/47441579210) and the [Radius tag build](https://github.com/radius-project/radius/actions/runs/47444163166). It is evidence for that release, not a substitute for checking the next one.

The Radius release finalizer, not either full-version producer, owns both packages' `X.Y` and stable `latest` aliases. After attestation, staged installation and final/patch approval, it rechecks the approved manifest and anonymous access to both full-version tags at the locked digests before moving eligible aliases. RCs do not move stable aliases, and older releases cannot roll them back. See the [Bicep extension release contract](../../contributing-releases/README.md#bicep-extension-release-contract) for receipts and retry rules. Reconciliation needs package read access; finalization needs GHCR write access to both packages, not production Azure credentials.

Published resume authenticates the exact Radius tag/source, retained verified release manifest and existing AWS tag. It does not recreate tags, regenerate missing AWS evidence or run Bicep publication again. Tagged workflows that depend on the retired private publisher cannot resume. Keep ACR readable for historical consumers and preserve published plans, release branches, locks and receipts; read-only reconciliation does not authorize new ACR writes or deletion of historical data or shared credentials.

## Verification

- The workflow you changed runs green on your pull request (open it as a draft first if you want to iterate).
- Any Make target or script called by the workflow runs successfully from the repository root.
- Run `make test-scripts` for changes to workflow, release, or build scripts. Add the test target for a new script as a `test-scripts` prerequisite in `build/test.mk` so CI runs it.
- A fork run reaches all steps that do not require organization credentials and skips credential-dependent work with an explicit condition.
- The [github-workflows.instructions.md](../../../../.github/instructions/github-workflows.instructions.md) checklist is satisfied — especially the fork-testability and `permissions:` items.
- Run `bash .github/actions/go-mod-download/test.sh` for changes to the module download action. It checks retries, exponential backoff, failure propagation, directory handling, and input validation without network access. The unit-test workflow also exercises the action on Ubuntu and Windows.
- Run `bash .github/actions/create-local-registry/test.sh` for changes to the image pull retry. It checks cached images, retry limits, random-delay bounds, timeout settings, permanent errors, and exit codes with fake commands, so it needs no network.
- Run `make test-docker-hub-mirror` for changes to `use-docker-hub-mirror.sh`. It checks the daemon config merge, reload, and warning paths with fake `sudo`, `systemctl`, and `docker`, so it needs no network or root.
- Run `bash .github/scripts/purge-old-images_test.sh` for changes to package cleanup. It checks transient read and delete retries, package and tag filtering, pagination, protected-version skips, rejected versions, primary and secondary rate limits, and permanent failure handling with fake HTTP responses.
- With Node.js and OpenSSL installed, run `make test-cloud-test-helpers test-publishing-isolation test-build-summary`. The prerequisite owns runtime, producer-tag, retry, and base-dependency tests. Activation tests independently parse the current workflow to validate checkout refs and helper imports against a separate prepared-base directory; mutations to candidate refs or missing required base helpers must fail. Set `CLOUD_TEST_PREPARED_BASE` to an exported prerequisite tree to check that exact base instead of copying dependencies from the workspace. These are offline contract checks, not a simulation of GitHub checkout or proof of a live merge-group run.
- Run `make test-cloud-test-helpers-native` with the prerequisites described above for pinned-ORAS TLS capture. The activation reuses that target and adds no duplicate native fixture or CI execution.

## Troubleshooting

- **A workflow does not appear in the Actions tab.** Push the workflow to the branch, wait for GitHub to index it, and confirm that its trigger includes your event or a temporary `workflow_dispatch`.
- **A fork run fails on a secret.** Move the secret-dependent operation behind a repository or event condition; do not replace the missing secret with a fallback value.
- **Logic works in CI but cannot be reproduced locally.** Extract the logic into a Make target or script and keep only GitHub-specific orchestration in the YAML.
- **A reusable workflow change has unexpected callers.** Search `.github/workflows/` and the [`radius-project/.github`](https://github.com/radius-project/.github) repository for every `uses:` reference before changing its inputs, secrets, or outputs.
- **Change detection fails after Filter.** Inspect the trusted checkout and import failure. Do not bypass the failed step or import the helper from the PR to recover.
- **Cloud tests report missing private-module App credentials or token creation fails.** Have a maintainer verify both repository Actions secrets, the dedicated App installation, and its repository read permission; do not restore the status App key to candidate jobs. Dispatch the cloud controller from main and supply the candidate branch through its `branch` input.
- **An upload rejects an artifact.** Inspect the validation error; rerun the producer for missing/expired inputs rather than relaxing source, digest or destination checks. Downstream-only reruns reuse the same run's validated inputs.

## Related docs

- [Building the repo](../contributing-code-building/README.md) — the `make` targets that CI invokes.
- [Testing](../contributing-code-tests/README.md) — the test tiers the workflows run.
- [Documentation index](../../README.md) — every contributing doc.
