---
applyTo: ".github/workflows/*.yml,.github/workflows/*.yaml"
description: "Guidance for building testable, secure and efficient GitHub Actions workflows that work from forks and follow the radius-project shared workflow conventions."
---

<!--
  This file is synced from the radius-project/.github repository.
  DO NOT EDIT MANUALLY - changes will be overwritten by the next sync.
  Source: https://github.com/radius-project/.github
-->

# GitHub Workflows Guidelines

Use these guidelines when creating, changing or reviewing GitHub Actions workflows. They favor workflows whose core logic runs on a developer machine, that contributors can test from a fork, and that follow the conventions shared across `radius-project` repositories.

Existing repository conventions and the tests that enforce them take precedence over these defaults. Preserve the repository's entry points, runner selection and fork-guard form; do not introduce a new task runner or rewrite working workflows merely to match the examples below.

## Shared workflows and synced files

`radius-project/.github` is the source of truth for the workflows and configuration shared across the organization.

- **Synced files:** a file whose header says it is synced from `radius-project/.github` is overwritten by the next sync. Change it in `radius-project/.github`, not in the consuming repository.
- **Reusable workflows:** shared logic lives in `radius-project/.github/.github/workflows/__<name>.yml`. Repositories call it from a thin caller workflow that references `@main`, for example `uses: radius-project/.github/.github/workflows/__pr-author.yml@main`. These callers intentionally track `main`; if the repository runs pinact or another pin checker, exempt these callers rather than pinning them.
- **Required checks:** a required status check is identified by its job name, for example `Check PR title`. Do not rename a job that backs a required check, and keep it as a direct job when moving it into a reusable workflow would change the reported check name.

## Design principles

### 1. Put core logic in the task runner and scripts

Workflow YAML should handle triggers, runner setup, identity, permissions and control flow. Put multi-step build, test, release or deployment logic behind the repository's existing entry point (Make, Task, package scripts or `scripts/`) and invoke it from the workflow, so it can run and be debugged locally. Never introduce a new task runner for this purpose.

- Extract logic behind the existing entry point when it has several steps, is reused across workflows, needs environment-specific configuration or benefits from local testing.
- Inline YAML is fine for a single command, GitHub-specific setup (checkout, cache, artifacts), simple conditions and environment variable assignments.
- Task runner targets or package scripts should call scripts for complex logic rather than contain it; follow language-specific instructions such as `shell.instructions.md` only if the repository has them.
- If the repository groups CI-only entry points under a prefix (for example `make workflow-<name>`) or a Task namespace, follow that convention.

Before (logic embedded in the workflow):

```yaml
- name: Publish test artifacts
  run: |
    mkdir -p ./bin
    cp ./dist/linux_amd64/release/tool ./bin/tool
    chmod +x ./bin/tool
    export PATH="$GITHUB_WORKSPACE/bin:$PATH"
    tool publish ./testdata/manifest.yaml --target "$TEST_REGISTRY/test:latest"
```

After (testable through the existing entry point; this example assumes the repository uses Make):

```yaml
- name: Publish test artifacts
  run: make workflow-publish-test-artifacts
  env:
    TEST_REGISTRY: ${{ vars.TEST_REGISTRY }}
```

### 2. Make workflows testable and safe on forks

Contributors should be able to run a workflow on their fork without the upstream repository's secrets.

- Core build and test jobs should succeed without secrets wherever possible.
- Guard jobs and steps that need secrets, publish artifacts, deploy or change shared state so they do not run on forks. Follow the repository's existing form: either `github.repository_owner == 'radius-project'` or an exact `github.repository == '<owner>/<repo>'` check.
- For pull request jobs that need write access, check that the pull request comes from the same repository: `github.event.pull_request.head.repo.full_name == github.repository`. Fork pull requests get a read-only token and no secrets.
- Log a short notice when a step is skipped on a fork, so the skip is not mistaken for a pass.

```yaml
- name: Publish image
  if: github.repository_owner == 'radius-project' && github.event_name == 'push'
  env:
    REGISTRY_TOKEN: ${{ secrets.REGISTRY_TOKEN }}
  run: make workflow-publish-image
```

### 3. Do not run scheduled workflows on forks

Scheduled runs waste fork runner minutes and fail without upstream secrets. Guard every job in a scheduled workflow using the repository's existing organization-owner or exact-repository check. The example below uses an organization-owner guard and Make; retain the local guard, runner and entry-point conventions when adapting it:

```yaml
on:
  schedule:
    - cron: "0 0 * * 0"

jobs:
  scheduled-task:
    if: github.repository_owner == 'radius-project'
    runs-on: ubuntu-26.04
    steps:
      - name: Run scheduled task
        run: make workflow-scheduled-task
```

### 4. Add `workflow_dispatch` only when it has an operational use

Add `workflow_dispatch` when maintainers need to run the workflow manually, for example to re-run a scheduled job, apply configuration or backfill data. The shared scheduled and maintenance workflows include it for that reason.

Do not leave `workflow_dispatch` on event-driven workflows only because it was useful while developing them. Enable it on your fork or branch while testing, then remove it or leave it commented out before merging:

```yaml
on:
  pull_request:
    branches:
      - main
  # workflow_dispatch: # Enable while developing on a fork; remove before merging.
```

### 5. Name workflows after their files

The Actions UI lists workflows by `name:`, so it should identify the file at a glance.

- Reusable workflows start with a double underscore and use the file name as `name:`: `__pr-author.yml` has `name: __pr-author`.
- Other workflows use the file name or a readable form of it: `pr-title.yml` has `name: PR Title`.
- Do not rename an existing workflow or job only to follow this rule when its name backs a required check, a branch ruleset or a `workflow_run` trigger.

### 6. Prefer the GitHub CLI for GitHub operations

The `gh` CLI authenticates the same way locally (with the developer's login) and in a workflow (with `GH_TOKEN`), so the same command or script works in both places. Prefer it over third-party actions for creating or updating issues, pull requests, labels and releases, and for other GitHub API calls.

Use actions for runner concerns: checkout, tool setup, caching, artifacts and cloud login.

```yaml
- name: Create release
  run: gh release create "$TAG" --title "Release $TAG" --generate-notes
  env:
    GH_TOKEN: ${{ github.token }}
    TAG: ${{ github.ref_name }}
```

### 7. Configure through environment variables

Pass configuration to the existing entry points and scripts through environment variables, so the same code runs locally, in CI and against different environments.

- Set values with `env:` at the narrowest scope that needs them (workflow, job or step).
- Pass `${{ }}` expressions to `run:` scripts through `env:`, then reference the shell variable. Interpolating expressions, especially event data such as titles and branch names, directly into a script allows script injection.
- Document required variables, provide sensible defaults where appropriate and never hardcode secrets.

For values needed by later steps, write validated values to `GITHUB_ENV`. Values written there become available to subsequent steps, not the current step. Locally, use shell environment variables or the repository's existing `.env` loading convention; do not commit secret-bearing environment files.

```yaml
- name: Select deployment configuration
  env:
    APP_VERSION: ${{ github.sha }}
  run: |
    echo "DEPLOY_ENV=staging" >> "$GITHUB_ENV"
    echo "DEPLOY_REGION=eastus" >> "$GITHUB_ENV"
    echo "APP_VERSION=$APP_VERSION" >> "$GITHUB_ENV"

- name: Deploy
  run: node scripts/deploy.mjs
```

Examples throughout this document are illustrative: use entry points and supported versions already present in the repository. Replace `<SHA>` and `vX.Y.Z` with verified action pins; do not copy placeholder values into runnable workflows.

### 8. Avoid duplicated logic

Reuse logic in this order:

1. **Existing entry points** (Make, Task, package scripts or `scripts/`) for logic that must work locally and in CI.
2. **Reusable workflows** (`__<name>.yml`) for complete job patterns. Use the shared workflows in `radius-project/.github` when one fits, and propose a shared workflow there when several repositories need the same job.
3. **Composite actions** for GitHub-specific setup sequences.
4. **Scripts** for complex logic invoked through the existing entry point.

For a complete repeated job, use typed inputs on a reusable workflow and pass data through `env:` rather than constructing commands from expressions:

```yaml
# .github/workflows/__test.yml
name: __test
on:
  workflow_call:
    inputs:
      suite:
        required: true
        type: string
permissions: {}
jobs:
  test:
    runs-on: ubuntu-26.04
    timeout-minutes: 15
    permissions:
      contents: read
    steps:
      - name: Checkout
        uses: actions/checkout@<SHA> # vX.Y.Z
        with:
          persist-credentials: false
      - name: Test
        env:
          TEST_SUITE: ${{ inputs.suite }}
        run: node scripts/test.mjs
```

The script should validate the suite against its supported values. A caller in the same repository can use `uses: ./.github/workflows/__test.yml` with `with: { suite: unit }`; shared cross-repository callers follow the SSoT convention above. Document reusable inputs, outputs and any required secrets.

## Workflow conventions

- **Schema and document start:** begin each workflow with `# yaml-language-server: $schema=https://www.schemastore.org/github-workflow.json` followed by `---`.
- **Permissions:** set `permissions: {}` at the workflow level and grant each job only the scopes it needs. Add a write scope only to the job that writes.
- **Action pinning:** pin every third-party action to a full commit SHA with a trailing version comment, for example `uses: actions/checkout@<sha> # vX.Y.Z`. Dependabot keeps these pins current. Reusable workflow callers to `radius-project/.github` are the only `@main` references.
- **Trusted actions:** prefer actions from `actions/*`, `github/*` and verified publishers. Review community actions before adopting them, and prefer the `gh` CLI when it can do the job.
- **Checkout:** use `persist-credentials: false` unless a later step pushes with the checkout credentials, and keep the default shallow clone unless the job needs history.
- **Runners:** follow the repository's existing runner convention, including `ubuntu-latest` where its tests require that. For a new repository without a convention, default to a versioned image such as `ubuntu-26.04` so image upgrades are deliberate.
- **Timeouts:** set `timeout-minutes` on every job.
- **Concurrency:** use a `concurrency` group for workflows that should not run in parallel for the same ref, with `cancel-in-progress: true` where superseded runs can be dropped.
- **Step names:** give every step a descriptive `name:` for readable logs.

Use distinct jobs for build, lint, test and deploy. Declare `needs` explicitly; independent jobs can run in parallel. Step outputs become job outputs via `jobs.<job>.outputs`, and downstream jobs consume them through `needs.<job>.outputs`. A path is not a transferred file: use artifacts for files crossing jobs.

For superseded build or test runs, a typical concurrency group is:

```yaml
concurrency:
  group: ${{ github.workflow }}-${{ github.ref }}
  cancel-in-progress: true
```

Deployment concurrency should instead be keyed to the target environment. Do not cancel an in-progress deployment unless its interruption and recovery behavior is safe.

## Security

- Access secrets only through `${{ secrets.NAME }}`, pass them to steps through `env:` and never print them, even masked.
- Use OpenID Connect for cloud authentication (Azure, AWS, GCP) instead of long-lived credentials.
- Use GitHub environments with required reviewers for production deployments and other sensitive jobs.
- Treat `pull_request_target` and `workflow_run` as privileged: never check out or run untrusted pull request code in a job that has secrets or a write token.
- Keep dependency review, secret scanning and code scanning enabled where the repository supports them.

### Environment secrets and OIDC

Put environment-specific secrets behind the corresponding GitHub environment and its protection rules. Guard publishing and deployment jobs against forks using the repository's existing guard. Grant `id-token: write` only to a job that authenticates with OIDC, and configure the provider's trust policy for the intended repository, ref or protected environment.

```yaml
deploy:
  if: github.repository == 'example-org/example-repo' && github.event_name == 'push'
  environment:
    name: production
    url: ${{ vars.PRODUCTION_URL }}
  runs-on: ubuntu-26.04
  timeout-minutes: 20
  permissions:
    contents: read
    id-token: write
  steps:
    - name: Checkout
      uses: actions/checkout@<SHA> # vX.Y.Z
      with:
        persist-credentials: false
    - name: Azure login
      uses: azure/login@<SHA> # vX.Y.Z
      with:
        client-id: ${{ secrets.AZURE_CLIENT_ID }}
        tenant-id: ${{ secrets.AZURE_TENANT_ID }}
        subscription-id: ${{ secrets.AZURE_SUBSCRIPTION_ID }}
    - name: Deploy
      run: node scripts/deploy.mjs
```

Use the equivalent OIDC integration for AWS or GCP when applicable. Authentication does not grant resource access by itself: keep the cloud role narrowly scoped. Never expose a secret or dump the complete GitHub context while debugging.

### Scanning and runner trust

Use the shared dependency-review caller when applicable rather than duplicating it. Preserve configured SAST, dependency and secret-scanning checks; do not downgrade a failing check to a warning merely to make CI green. Follow existing pre-commit secret checks where present and inspect logs for accidental disclosure without copying sensitive output.

For container publishing, follow the repository's image-signing and verification policy. For self-hosted runners, isolate untrusted workloads, restrict network access and avoid exposing persistent credentials or internal services to fork code.

## Optimization and Performance

- Cache package manager downloads with keys based on `hashFiles()` of lockfiles, with `restore-keys` for fallbacks; prefer the built-in caching of setup actions where available.
- Use `strategy.matrix` with `fail-fast: false` for independent operating system or version combinations.
- Pass build outputs between jobs as artifacts with an appropriate `retention-days` instead of rebuilding.
- Use `paths` and `branches` filters so workflows run only when relevant files change, unless the workflow backs a required check that must always report.

### Cache dependencies

Cache package-manager downloads, not credentials or untrusted executable output. Include the operating system, tool version when relevant and dependency lockfile hash in the key. A fallback cache is only a starting point; still run the locked dependency install.

```yaml
- name: Cache npm downloads
  uses: actions/cache@<SHA> # vX.Y.Z
  with:
    path: ~/.npm
    key: ${{ runner.os }}-npm-${{ hashFiles('**/package-lock.json') }}
    restore-keys: |
      ${{ runner.os }}-npm-

- name: Install dependencies
  run: npm ci
```

Use the repository's actual package manager and lockfile, not npm by default. The analogous Go cache targets the module cache with a `go.sum` hash; use setup-action caching when it already provides this. Avoid caching `node_modules` across incompatible operating systems or runtimes.

### Matrix jobs

Parallelize only the combinations the project supports. Keep `fail-fast: false` when results from every combination are useful; cap `max-parallel` when external services or runner capacity require it. Preserve existing runner labels and runtime versions rather than adopting the illustrative values below:

```yaml
test:
  runs-on: ${{ matrix.os }}
  timeout-minutes: 15
  permissions:
    contents: read
  strategy:
    fail-fast: false
    matrix:
      os: [ubuntu-26.04, windows-2025, macos-15]
      node: ["22", "24"]
  steps:
    - name: Checkout
      uses: actions/checkout@<SHA> # vX.Y.Z
      with:
        persist-credentials: false
    - name: Set up Node
      uses: actions/setup-node@<SHA> # vX.Y.Z
      with:
        node-version: ${{ matrix.node }}
    - name: Install and test
      run: npm ci && npm test
```

### Checkout and artifact transfer

Keep `fetch-depth: 1` unless a release, changelog or other verified requirement needs full history (`fetch-depth: 0`). Avoid fetching submodules or large LFS objects unless the job uses them.

Upload build output once and download it in jobs that declare `needs: build`. Use unique artifact names for matrix outputs, explicit paths and a retention period appropriate to the data. Treat artifacts from untrusted runs as untrusted input.

```yaml
# In the build job, after the repository's existing build command:
- name: Upload build output
  uses: actions/upload-artifact@<SHA> # vX.Y.Z
  with:
    name: build-output
    path: dist/
    retention-days: 7

# In a downstream job with needs: build:
- name: Download build output
  uses: actions/download-artifact@<SHA> # vX.Y.Z
  with:
    name: build-output
    path: dist/
```

## Testing in CI/CD

### Unit tests

Run fast unit tests early, through the existing test entry point, with the same dependency versions used locally. Preserve configured coverage thresholds rather than inventing new ones. Publish coverage and test results even when a test fails:

```yaml
- name: Run unit tests
  run: npm run test:unit
- name: Upload test reports
  if: always()
  uses: actions/upload-artifact@<SHA> # vX.Y.Z
  with:
    name: unit-test-reports
    path: |
      coverage/
      test-results/
    retention-days: 7
```

### Integration tests

Use disposable service dependencies, deterministic fixtures and health checks rather than arbitrary sleeps. Isolate tests and clean up their state. The database credentials below are disposable test-only values, never production credentials; bind the exposed service to loopback.

```yaml
integration-tests:
  runs-on: ubuntu-26.04
  timeout-minutes: 15
  permissions:
    contents: read
  services:
    postgres:
      image: postgres:16
      env:
        POSTGRES_USER: test
        POSTGRES_PASSWORD: test-only
        POSTGRES_DB: testdb
      ports:
        - 127.0.0.1:5432:5432
      options: >-
        --health-cmd "pg_isready -U test -d testdb"
        --health-interval 10s
        --health-timeout 5s
        --health-retries 5
  steps:
    - name: Checkout
      uses: actions/checkout@<SHA> # vX.Y.Z
      with:
        persist-credentials: false
    - name: Run integration tests
      env:
        DATABASE_URL: postgresql://test:test-only@localhost:5432/testdb
      run: node scripts/test-integration.mjs
```

Adapt the service version and entry point to the repository, and perform its existing toolchain/dependency setup before invoking tests.

### End-to-end tests and reporting

Run E2E tests against an isolated test deployment or approved staging environment, never production by default. Use `needs: deploy-staging` and pass the deployment's URL through an environment variable:

```yaml
- name: Run E2E tests
  env:
    TEST_ENV_URL: ${{ needs.deploy-staging.outputs.staging_url }}
  run: node scripts/test-e2e.mjs
- name: Upload E2E diagnostics
  if: always()
  uses: actions/upload-artifact@<SHA> # vX.Y.Z
  with:
    name: e2e-diagnostics
    path: |
      test-results/
      screenshots/
      videos/
    retention-days: 7
```

Use stable selectors and condition-based waits. Retry only bounded, understood transient operations; do not hide deterministic failures. Collect JUnit, HTML and coverage reports through existing reporting/annotation integrations. Retain the repository's performance or load-test thresholds where those tests are applicable. Core checks should remain runnable from forks without upstream secrets.

## Deployment and Recovery

Use separate staging and production environments with the existing required reviewers, branch restrictions and secret boundaries. Require successful build/test dependencies before deployment and prevent concurrent deployments to the same target. Choose rolling, blue/green, canary or other rollout strategies according to the application's risk and existing infrastructure, not a generic template.

Before deploying, validate configuration and runtime dependencies. After deploying, run smoke tests and health checks against the target environment. Keep the prior known-good artifact or image available, and document and test the rollback command, permissions and trigger criteria. A Kubernetes application might use its established `kubectl rollout undo` procedure; other platforms should use their native rollback mechanism.

On failed health checks or production degradation, follow the approved rollback procedure promptly, preserve evidence and diagnose in a non-production environment. Monitor application logs, infrastructure metrics and existing distributed traces; route actionable deployment failures to the owning team's alerting system. Never broaden permissions, bypass environment approvals or substitute production credentials just to make a deployment succeed.

## Review checklist

- [ ] Multi-step logic uses the existing entry point and can run locally; no new task runner was introduced.
- [ ] Jobs and steps that use secrets, publish, deploy or run on a schedule have a fork guard in the repository's existing organization-owner or exact-repository form.
- [ ] Core build and test jobs work from a fork without secrets.
- [ ] `workflow_dispatch` is present only when there is an operational need for manual runs.
- [ ] `name:` matches the file name, and reusable workflows use the `__` prefix.
- [ ] No job that backs a required check was renamed.
- [ ] GitHub operations use the `gh` CLI where practical.
- [ ] Configuration comes from environment variables, and no expression is interpolated directly into a script.
- [ ] Logic is not duplicated; a shared `radius-project/.github` workflow is used when one fits.
- [ ] Synced files and shared caller workflows are unchanged locally.
- [ ] `permissions: {}` is set at the workflow level, and each job has the least privilege it needs.
- [ ] Third-party actions are pinned to full commit SHAs with version comments.
- [ ] Checkouts use `persist-credentials: false` unless credentials are needed.
- [ ] Every job has `timeout-minutes` and follows the repository's runner convention.
- [ ] Job dependencies, outputs, concurrency and event filters reflect the intended execution order.
- [ ] OIDC, environment protections, dependency scanning and runner isolation follow existing policies.
- [ ] Cache keys track dependencies; shallow checkouts and artifact reuse avoid unnecessary work.
- [ ] Unit, integration and E2E checks use the existing test entry points; reports survive failures.
- [ ] Deployments have approved environments, post-deployment checks and a tested rollback procedure.
- [ ] Logs, metrics and alerts support diagnosis without exposing secrets; artifact retention is appropriate.

## Troubleshooting

### Workflow not triggering or jobs skipped

Check the event, activity types, branch/tag/path filters, input values, `needs` results and job/step conditions. A manual or scheduled workflow must exist on the default branch to be available; schedules run from that branch. Check concurrency groups for pending or cancelled runs. Required checks can remain pending when workflow-level path filters prevent a run.

Inspect only the necessary non-sensitive context fields, passed through `env:`, rather than dumping contexts containing tokens. Reproduce a complex condition in isolation. For fork skips, run the existing entry point locally with a minimal environment; do not weaken a publishing or secret-access guard.

### Permission and authentication errors

For `Resource not accessible by integration` or `Permission denied`, compare workflow and job permissions, event/token restrictions and the exact operation. Fork PR tokens may be read-only even when a job requests write access. Verify repository, organization and environment secret visibility and pending environment approvals without reading secret values.

For OIDC, inspect issuer, audience and subject trust conditions and the cloud role's resource permissions. Grant only the missing scope to the job that needs it, or move privileged work behind the correct trusted event and protection boundary.

### Cache misses or failed cache creation

Check the resolved key, lockfile hash, runtime/OS compatibility, actual cache path and fallback keys. Avoid timestamps or commit hashes in dependency-cache keys unless justified. Inspect restore logs or use `actions/cache/restore` with `lookup-only: true` when diagnosing cache availability. Check size limits and eviction, and ensure the directory exists before saving.

### Long-running workflows and timeouts

Use job and step timings to identify the bottleneck before changing runners or increasing timeouts. Avoid repeated installs/builds, unnecessary full-history checkouts and unused Docker layers or dependencies. Keep temporary-file cleanup scoped to known generated paths. Cache appropriate downloads and reuse artifacts.

Parallelize independent work with a supported matrix or reusable jobs; consider runner resources only when measurements show resource pressure. For self-hosted runners, keep security isolation and network restrictions intact. Do not split dependent work into loosely ordered workflows merely to shorten YAML.

### Flaky tests

Compare local and CI toolchain versions, service versions and environment settings. Isolate failing tests, use deterministic fixtures, clean up state and replace sleeps with health/readiness checks. Capture logs, screenshots or video without secrets. For E2E tests, prefer stable selectors. Bound retries to understood transient failures and investigate persistent failures instead of masking them.

### Deployment failures

Review deployment and application logs, environment-specific configuration, packaged runtime dependencies and connectivity to backing services. Check firewall/security-group/network-policy changes and the existing health/smoke-test output. Restore the approved known-good release when rollback criteria are met, then diagnose configuration drift or runtime errors in a safe environment. Preserve relevant telemetry and do not bypass approvals or broaden credentials during recovery.
