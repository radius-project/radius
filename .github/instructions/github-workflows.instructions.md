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

## Shared workflows and synced files

`radius-project/.github` is the source of truth for the workflows and configuration shared across the organization.

- **Synced files:** a file whose header says it is synced from `radius-project/.github` is overwritten by the next sync. Change it in `radius-project/.github`, not in the consuming repository.
- **Reusable workflows:** shared logic lives in `radius-project/.github/.github/workflows/__<name>.yml`. Repositories call it from a thin caller workflow that references `@main`, for example `uses: radius-project/.github/.github/workflows/__pr-author.yml@main`. These callers intentionally track `main`; if the repository runs pinact or another pin checker, exempt these callers rather than pinning them.
- **Required checks:** a required status check is identified by its job name, for example `Check PR title`. Do not rename a job that backs a required check, and keep it as a direct job when moving it into a reusable workflow would change the reported check name.

## Design principles

### 1. Put core logic in the task runner and scripts

Workflow YAML should handle triggers, runner setup, identity, permissions and control flow. Put multi-step build, test, release or deployment logic in the repository's task runner (Make or Task) and invoke it from the workflow, so it can run and be debugged locally.

- Extract logic to the task runner when it has several steps, is reused across workflows, needs environment-specific configuration or benefits from local testing.
- Inline YAML is fine for a single command, GitHub-specific setup (checkout, cache, artifacts), simple conditions and environment variable assignments.
- Task runner targets should call scripts for complex logic rather than contain it; follow `shell.instructions.md` for those scripts.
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

After (testable through the task runner):

```yaml
- name: Publish test artifacts
  run: make workflow-publish-test-artifacts
  env:
    TEST_REGISTRY: ${{ vars.TEST_REGISTRY }}
```

### 2. Make workflows testable and safe on forks

Contributors should be able to run a workflow on their fork without the upstream repository's secrets.

- Core build and test jobs should succeed without secrets wherever possible.
- Guard jobs and steps that need secrets, publish artifacts, deploy or change shared state so they run only in the upstream organization. Use a repository-agnostic guard such as `github.repository_owner == 'radius-project'`, not a hardcoded repository name.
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

Scheduled runs waste fork runner minutes and fail without upstream secrets. Guard every job in a scheduled workflow:

```yaml
on:
  schedule:
    - cron: "0 0 * * 0"

jobs:
  scheduled-task:
    if: github.repository_owner == 'radius-project'
    runs-on: ubuntu-24.04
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

Pass configuration to task runner targets and scripts through environment variables, so the same code runs locally, in CI and against different environments.

- Set values with `env:` at the narrowest scope that needs them (workflow, job or step).
- Pass `${{ }}` expressions to `run:` scripts through `env:`, then reference the shell variable. Interpolating expressions, especially event data such as titles and branch names, directly into a script allows script injection.
- Document required variables, provide sensible defaults where appropriate and never hardcode secrets.

### 8. Avoid duplicated logic

Reuse logic in this order:

1. **Task runner targets** for logic that must work locally and in CI.
2. **Reusable workflows** (`__<name>.yml`) for complete job patterns. Use the shared workflows in `radius-project/.github` when one fits, and propose a shared workflow there when several repositories need the same job.
3. **Composite actions** for GitHub-specific setup sequences.
4. **Scripts** for complex logic invoked by the task runner.

## Workflow conventions

- **Schema and document start:** begin each workflow with `# yaml-language-server: $schema=https://www.schemastore.org/github-workflow.json` followed by `---`.
- **Permissions:** set `permissions: {}` at the workflow level and grant each job only the scopes it needs. Add a write scope only to the job that writes.
- **Action pinning:** pin every third-party action to a full commit SHA with a trailing version comment, for example `uses: actions/checkout@<sha> # vX.Y.Z`. Dependabot keeps these pins current. Reusable workflow callers to `radius-project/.github` are the only `@main` references.
- **Trusted actions:** prefer actions from `actions/*`, `github/*` and verified publishers. Review community actions before adopting them, and prefer the `gh` CLI when it can do the job.
- **Checkout:** use `persist-credentials: false` unless a later step pushes with the checkout credentials, and keep the default shallow clone unless the job needs history.
- **Runners:** use a pinned runner image such as `ubuntu-24.04` rather than `ubuntu-latest`, so image upgrades are deliberate.
- **Timeouts:** set `timeout-minutes` on every job.
- **Concurrency:** use a `concurrency` group for workflows that should not run in parallel for the same ref, with `cancel-in-progress: true` where superseded runs can be dropped.
- **Step names:** give every step a descriptive `name:` for readable logs.

## Security

- Access secrets only through `${{ secrets.NAME }}`, pass them to steps through `env:` and never print them, even masked.
- Use OpenID Connect for cloud authentication (Azure, AWS, GCP) instead of long-lived credentials.
- Use GitHub environments with required reviewers for production deployments and other sensitive jobs.
- Treat `pull_request_target` and `workflow_run` as privileged: never check out or run untrusted pull request code in a job that has secrets or a write token.
- Keep dependency review, secret scanning and code scanning enabled where the repository supports them.

## Performance

- Cache package manager downloads with keys based on `hashFiles()` of lockfiles, with `restore-keys` for fallbacks; prefer the built-in caching of setup actions where available.
- Use `strategy.matrix` with `fail-fast: false` for independent operating system or version combinations.
- Pass build outputs between jobs as artifacts with an appropriate `retention-days` instead of rebuilding.
- Use `paths` and `branches` filters so workflows run only when relevant files change, unless the workflow backs a required check that must always report.

## Review checklist

- [ ] Multi-step logic lives in the task runner and scripts, and can run locally.
- [ ] Jobs and steps that use secrets, publish, deploy or run on a schedule have a repository-agnostic fork guard.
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
- [ ] Every job has `timeout-minutes` and a pinned runner image.

## Troubleshooting

- **Workflow does not trigger:** check the `on` events and their `branches`, `paths` and `types` filters, and any job-level `if` conditions. A `workflow_dispatch` or `schedule` trigger only works from the default branch.
- **Job skipped on a fork:** expected for jobs behind a fork guard. Run the task runner target locally, or test on the upstream repository through a pull request.
- **`Resource not accessible by integration`:** the job lacks a permission scope, or it runs on a fork pull request with a read-only token. Grant the scope to that job only, or guard the step.
- **Cache misses:** confirm the cache key hashes the right lockfiles and that `path` matches where dependencies are installed.
