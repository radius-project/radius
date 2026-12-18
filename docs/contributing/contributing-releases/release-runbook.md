# Release runbook

## Purpose

The steps to ship a Radius RC, final, or patch release. For why the release works this way, see the [release guide](./README.md).

Run each workflow from its **Run workflow** button in the GitHub Actions UI (branch `main`). Every workflow step also lists the equivalent `gh` command. Those commands use shell variables; set them once in your terminal, and replace any other `<placeholder>` with your value:

```bash
CHANNEL=<X.Y>              # the channel you are releasing
RELEASE_TYPE=<rc|final|patch>
```

To pin a first RC to an earlier cutoff than the current `main`, also set the Radius commit (a full SHA reachable from `main`):

```bash
PRODUCT_COMMIT=<full-40-char-SHA>
```

After step 4, also set the version and source commit that the Release controller reports:

```bash
VERSION=v<X.Y.Z[-rc.N]>    # with the leading v
SOURCE_COMMIT=<full-40-char-SHA>
```

## Before you start

- [ ] `gh auth status` succeeds and you can approve the `release` environment.
- [ ] One-time setup is done (first release only): [setup and readiness](./README.md#prerequisites).
- [ ] Every `supported` version in [`versions.yaml`](../../../versions.yaml) already has a Radius Git tag.
- [ ] AWS channel prerequisites are in place and no AWS backports merge between preparation and tagging: [AWS prerequisites](./README.md#verify-the-approved-aws-source).
- [ ] **Existing channel only (a later RC or a patch):** every fix you want in the release is backported. A *backport* is a copy of a fix already merged to `main` onto the release branch `release/X.Y`, so the release gets the fix without taking everything else on `main`. For each fix:
  1. Merge the fix to `main` first.
  2. Add the label `backport release/X.Y` to the merged PR. Automation opens a backport PR targeting `release/X.Y`.
  3. Review that backport PR, then **rebase-merge** it (not squash or merge commit, so the cherry-pick trailer is kept).
  4. Repeat in `bicep-types-aws`, `dashboard`, and `recipes` if they have fixes for this release.
  5. Note the `main` PR numbers; you pass them to Prepare Release as `backport-pr-numbers` in step 2.

  A first RC of a new channel has no backports: it releases from `main`.

## Steps

### 1. Release resource types and recipe packs (only if they changed)

1. In `radius-project/resource-types-contrib`, run [Release Namespace](https://github.com/radius-project/resource-types-contrib/actions/workflows/release-namespace.yaml) from `main` for each namespace under `resourceTypes` in [`deploy/manifest/defaults.yaml`](../../../deploy/manifest/defaults.yaml); unchanged namespaces are skipped. Set `bump` by the size of the change since that namespace's last release: `patch` for fixes, `minor` for backward-compatible additions (new resource types or properties), `major` for breaking changes; leave `prerelease_label` empty, `dry_run` and `force` off.
2. Run [Release Recipe Pack](https://github.com/radius-project/resource-types-contrib/actions/workflows/release-recipe-pack.yaml) from `main` for each pack under `recipePacks` in the same file, with the same settings. Unchanged packs are skipped.
3. Wait for each workflow to succeed. For each published release, confirm [Notify Radius](https://github.com/radius-project/resource-types-contrib/actions/workflows/notify-radius.yaml) succeeds and triggers Radius's [Update Resource Types](https://github.com/radius-project/radius/actions/workflows/update-resource-types.yaml).
4. Review the generated `chore(resource-types-contrib): updates` PR (branch `bot/update-resource-types`) in `radius`. Confirm `deploy/manifest/defaults.yaml` pins the intended stable releases and the copied manifests and generated artifacts are included. If it changes the `kubernetes` pack pin, it should also update `deploy/manifest/recipe-packs/kubernetes/default.json`, unless the new release left the pack's Bicep unchanged.
5. After checks and approval, merge it into `main` before preparing.
6. For a later RC or patch, label that PR `backport release/X.Y` and rebase-merge its backport into `release/X.Y`.
7. Post the namespace and pack releases and the merged PR in the Teams release thread.

Stop if the update is missing or incomplete. If nothing changed and Radius already has the intended pins, no PR is needed. If a workflow or the generated PR fails, see [Troubleshooting](#troubleshooting).

### 2. Prepare the release

Choose the release type:

| Type    | When to use it |
|---------|----------------|
| `rc`    | First or subsequent candidate for a new minor release. |
| `final` | Promote the last RC after its docs validation and sample tests succeed. Do not add untested product, Deployment Engine, docs or samples changes. |
| `patch` | Release fixes on an existing stable channel. |

Run [Prepare Release](https://github.com/radius-project/radius/actions/workflows/prepare-release.yaml) from `main` with these inputs:

- `release-type`: `rc`, `final`, or `patch`
- `channel`: `X.Y`
- `backport-pr-numbers` (existing channel only): comma-separated PR numbers
- `product-commit` (first RC only, optional): a full SHA reachable from `main`. Leave it empty to freeze the current `main` commit, and for later RCs, finals, and patches.

Or with the CLI:

```bash
gh workflow run prepare-release.yaml --repo radius-project/radius --ref main \
  -f release-type="${RELEASE_TYPE}" -f channel="${CHANNEL}"
```

Add `-f backport-pr-numbers="<pr-number>,<pr-number>"` for an existing channel, and `-f product-commit="${PRODUCT_COMMIT}"` for a first RC with an earlier cutoff.

Open the run, then **Summary > Release pull request**. If the CLI printed no run URL, find your run on the workflow's Actions page.

### Rerun Prepare Release (only if needed)

The release PR stays open and unmerged until step 3. Rerun Prepare Release with the same `release-type` and `channel` when the PR needs regenerating before you merge it:

- Preparation reported a pending backport: merge that backport, then rerun.
- The generated PR is stale or wrong, for example a sibling repository fix landed after preparation, the PR can't merge because the base advanced, or a check on it failed because of a source that has since been fixed.

Leave `product-commit` empty on reruns. A rerun of a first RC keeps the product cutoff, sibling commits, AWS pin intent, release date, and the Highlights and Upgrading you already wrote, and regenerates everything else. Then re-check the PR (step 3).

- If the PR shows the wrong product cutoff, rerunning fails because a different cutoff is rejected. Close the PR, delete only its `automation/prepare-release-*` branch, and run Prepare Release again with the right `product-commit`.
- If you edited the notes while a rerun was running, the update fails. Rerun it.
- If the PR is already merged, do not rerun. Continue with step 4, or use Resume (step 6) if a stage failed.

### 3. Review and merge the release PR

1. Check the version, product commit, sibling commits (including the `bicep-types-aws` commit), and backports.
2. For RC/final notes, edit only **Highlights** and **Upgrading**. Keep the image-pinning warning. Patch notes are generated.
3. Final only: review the frozen sources.
   - `docsSourceCommit` and `samplesSourceCommit` are the commits the last RC validated; the final publishes exactly those.
   - `recipeSourceCommit` (in `resource-types-contrib`) is frozen from its `main` during final preparation, so it can include changes made after the RC and is not RC-validated. Confirm its `main` push published the signed recipe inventory.
4. Mark ready, get approval from both PMs (release notes and docs) and engineers, and **squash-merge** into `main`. A frozen first RC does not need regeneration because `main` advanced.
5. Existing channel only (a later RC, the stable release, or a patch): also **rebase-merge** the generated metadata backport PR into `release/X.Y`.

### 4. Approve reconciliation

1. Open the [Release controller](https://github.com/radius-project/radius/actions/workflows/release-controller.yaml). Existing channel: use the run started by the metadata backport, showing **State: validated and ready to reconcile**.
2. Record the **version** and **source commit** from its summary.
3. Read **Validate release plan and source → Report release protection settings (advisory)** in the run. It does not block approval; ask a maintainer to check Settings for anything **Not visible** or missing ([details](./README.md#release-protection-report)).
4. Under **Review deployments**, approve **Approve release reconciliation**.
5. First RC: after approval, the controller creates a signed release commit. Record the **resolved source SHA** from the summary and use it for any resume.

The controller creates the Deployment Engine tag and the Radius tag itself.

### 5. Check the build and approve publication

1. Open the [release build](https://github.com/radius-project/radius/actions/workflows/build-release.yaml) run for the version. Its source commit must match the controller summary.
2. Wait for **Verify release manifest and staged installation** to pass and inspect its `release-manifest.json` evidence.
3. **RC:** nothing to approve. **Final/patch:** approve **Approve final or patch publication** in the `release` environment.
4. Wait for **Publish sibling GitHub Releases** to pass.

### 6. Finish downstream work

| Type  | Do this |
|-------|---------|
| RC    | Confirm docs validation and sample tests succeed on `edge`. The summary records the tested docs and samples commits; both successful receipts are required before preparing the final. |
| Final | Confirm docs and samples publish `vX.Y` from the plan's pinned commits, sample tests pass on `vX.Y`, and the Bicep recipes run succeeds (below). |
| Patch | Confirm sample tests succeed on `vX.Y`. |

There are no docs or samples upmerge PRs. To include later docs or samples content in a final, fix it on `edge` and cut another RC. See [changing docs or samples content after an RC](./README.md#changing-docs-or-samples-content-after-an-rc).

Resume a release (only if a stage failed, or after fixing a failed validation), using the version and source commit from step 4. For a first RC use the resolved release commit; before resolution, use the merged metadata PR commit. Existing channels use the metadata backport merge commit. Resume keeps matching tags and locked digests, and approvals may be required again.

Run [Resume Release](https://github.com/radius-project/radius/actions/workflows/resume-release.yaml) from `main` with `version` (with the leading `v`) and `source-commit`, or:

```bash
gh workflow run resume-release.yaml --repo radius-project/radius --ref main \
  -f version="${VERSION}" -f source-commit="${SOURCE_COMMIT}"
```

Final recipes:

- **Plan has `recipeSourceCommit`:** follow the `bicep-recipes / v<X.Y.Z>-<full Radius release commit>` run from the release summary and wait for it to succeed. Do not launch a second publisher. If the receipt has no run URL, [reconcile the unknown dispatch](./README.md#lost-dispatch-response).
- **Legacy final without `recipeSourceCommit`:** after the stable Radius release is public, confirm `resource-types-contrib` `main` has the intended recipes and no publication for this version is running or has succeeded, then run [Publish Bicep Recipes](https://github.com/radius-project/resource-types-contrib/actions/workflows/publish-bicep-recipes.yaml) from `main` with `release_version` set to the final version without the `v`, or the command below. Record the run URL. Never use it to recover a pinned final.

```bash
gh workflow run publish-bicep-recipes.yaml --repo radius-project/resource-types-contrib --ref main \
  -f release_version="${VERSION#v}"
```

## Verification

- [ ] Release build and all downstream stages succeeded; no approval pending.
- [ ] The GitHub Release is public with the right version.
- [ ] RC: both coordination receipts succeeded and recorded docs and samples commits. Final: docs and samples `vX.Y` came from the plan's pinned commits, and Bicep recipes published.
- [ ] Version, source commit, PR links, and run URLs posted in the Teams release thread.

## Troubleshooting

Never move approved tags, delete locks, overwrite published artifacts, edit an approved plan, or disable verification. When resuming, never use the raw product cutoff or a branch tip as the source commit.

| Symptom                                    | Fix                                                                                                                                                       |
|--------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------|
| Release Namespace or Release Recipe Pack failed | Open the failed run and fix the reported cause (for example, a recipe image in a pack that can't be pulled). Run the workflow again from `main`. Nothing is published to Radius until it succeeds. |
| Notify Radius failed, or no `chore(resource-types-contrib): updates` PR appeared | Update Resource Types only runs when Notify Radius dispatches it, so re-run the failed Notify Radius run from its Actions page, then check Radius's [Update Resource Types](https://github.com/radius-project/radius/actions/workflows/update-resource-types.yaml) runs. If the PR still doesn't appear, stop and ask in the release thread; do not edit `deploy/manifest/defaults.yaml` by hand. |
| The generated update PR pins the wrong release, or misses the `kubernetes` pack pin | Don't merge it. Release the missing namespace or pack (step 1), wait for Notify Radius to refresh the same PR, and re-review it. |
| A stage failed or was interrupted          | Fix the cause, then run the resume command from step 6 using the failed summary's version and source commit. |
| Controller never started after merge       | [Manual-start recovery](./README.md#controller-never-started-after-merge), then run Approve Release.                                                      |
| Open first-RC prep predates frozen-source support | Rerun step 2 once with the same type and channel (see [Approve the plan](./README.md#approve-the-plan)); the PR returns to draft for review. Do not reprepare a merged or tagged release; resume it. |
| Open prep predates `changelogPolicy: stable-only` | Rerun step 2 to adopt it. Merged or tagged plans keep their original contract; do not recreate a release to change it. |
| Sibling GitHub Release publication failed | Resume the same version and source. Investigate source or classification conflicts; do not delete releases or move tags. |
| Preparation blocked                        | Merge the missing backport or finish the previous release, then rerun step 2 with the same inputs.                                                        |
| AWS pin validation fails                   | Do not merge a mismatched plan or change a frozen tag. If it reports AWS changes outside the approved plan, revert them through a reviewed AWS PR and resume the same version ([details](./README.md#verify-the-approved-aws-source)). Otherwise [break-glass recovery](./README.md#break-glass-recovery). |
| Release can't resume (retired `azure-octo/radius-publisher` in tagged workflows) | Resume needs the current GHCR-only Bicep and Deployment Engine contract. See [break-glass recovery](./README.md#break-glass-recovery). |
| Downstream dispatch outcome unknown                   | Inspect the publisher run first; do not redispatch. See [lost dispatch recovery](./README.md#lost-dispatch-response).                                     |
| Docs validation or sample tests failed     | Merge the fix into `edge` (`vX.Y` for final/patch sample tests), then resume. See [retrying failed validation](./README.md#retrying-failed-docs-validation-or-sample-tests). |
| Attestation or verification failed         | Transient error: resume. Missing or mismatched attestation: investigate.                                                                   |
| Fix needed in already-tagged build code    | [Break-glass recovery](./README.md#break-glass-recovery).                                                                                                 |
