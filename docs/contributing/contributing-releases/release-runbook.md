# Release runbook

## Purpose

Use this checklist to run a Radius RC, final, or patch release. The [full release guide](./README.md) covers setup and exceptional recovery. Commands below use channel `0.62` as an example; replace it with your target channel and use the version that Prepare Release generates.

## Prerequisites

- Have maintainer access, an authenticated GitHub CLI (`gh auth status`), and an available reviewer for the `release` environment.
- Complete the [one-time setup](./README.md#prerequisites), including App permissions, package access, environment protection, branch rules, and the current release pipeline on the target branch. Follow the [first-production readiness checks](./README.md#confirm-readiness-before-the-first-production-cycle); green CI alone is not that evidence.
- If resource types or recipe packs changed, [release them and merge the generated Radius update](./README.md#release-resource-type-namespaces-and-recipe-packs) first. Unchanged, already-pinned releases need no action.
- For an existing channel, select only PRs merged into `main`, label them `backport release/X.Y`, and **rebase-merge** their generated backports before preparation. Automation processes one PR at a time in main's merge order, regardless of input order. Keep each source marker and cherry-pick trailer; require `Validate release branch commits` in the branch rules. Every `supported` version in [`versions.yaml`](../../../versions.yaml) must already have its Radius tag; finish any pending release first.
- Use the same label and shared backport workflow in `bicep-types-aws`, `dashboard`, and `recipes`, and in `deployment-engine` from channel `0.64`, after their [caller and credential rollout](https://github.com/radius-project/.github/blob/main/eng/SYNC.md#release-backports). Merge those backports before preparation freezes sibling commits; a change only on a sibling's `main` does not enter an existing release channel. For the first `0.64` release, merge the Deployment Engine Sync PR that installs the caller before preparing: the frozen Deployment Engine commit becomes `release/0.64`, and a caller added later is not on that branch.
- Confirm the [AWS channel prerequisites](./README.md#verify-the-approved-aws-source): backported receipt readers, required **Build and test** on AWS `release/X.Y`, the protected receipt refs, and the release App's AWS permissions. Do not merge AWS backports for this channel between preparation and tagging.

## Steps

### 1. Run Prepare Release

Choose the release type:

| Type    | When to use it                                                                                                                                   |
|---------|--------------------------------------------------------------------------------------------------------------------------------------------------|
| `rc`    | First or subsequent candidate for a new minor release.                                                                                           |
| `final` | Promote the last RC after its docs validation and sample tests succeed. Do not add untested product, Deployment Engine, docs or samples changes. |
| `patch` | Release fixes on an existing stable channel.                                                                                                     |

Run [Prepare Release](https://github.com/radius-project/radius/actions/workflows/prepare-release.yaml) from `main`:

```bash
gh workflow run prepare-release.yaml --repo radius-project/radius --ref main -f release-type=rc -f channel=0.62
```

For a final or patch, change `release-type=rc` to `release-type=final` or `release-type=patch`. Preparation computes the full version; do not choose an RC number yourself. For an existing channel, optionally select merged main PRs with `-f backport-pr-numbers="12345,12346"`, using their actual numbers.

For a first RC, preparation freezes the checked-out `main` commit by default. To select an earlier reachable cutoff, add `-f product-commit="<full-40-character-SHA>"`; preparation verifies that its release metadata and build tooling are compatible. The AWS pin intent uses this cutoff, and the controller lands the pin only after release approval. Later `main` or merge-queue changes do not enter that release. This override is not available for subsequent RCs, finals, or patches.

Open the run and follow **Summary > Release pull request**. If the CLI did not return a run URL, find your invocation in that workflow's Actions page.

While the first-RC PR remains open, rerunning with the same type/channel retains its cutoff, sibling commits, AWS pin intent, release date, and curated Highlights/Upgrading. Normally omit `product-commit` on reruns; a different cutoff for the same open preparation is rejected.

### 2. Review and merge the release PR

Review the generated draft PR: version, product commit, sibling commits, selected backports, and expected outputs in `.github/release-plans/`. For RC/final notes, edit only **Highlights** and **Upgrading**; retain the image-pinning warning. Patch notes are fully generated.

For a new final, review `recipeSourceCommit` in `resource-types-contrib` and confirm its `main` push published the signed recipe inventory. This is separate from the `recipes` sibling commit. Preparation retries retain the original recipe SHA. Also review `docsSourceCommit` and `samplesSourceCommit`: preparation pins the commits the last RC validated, and the final publishes exactly those.

Root `CHANGELOG.md` contains finals and patches only. RC.1 and final notes cover the full new-version changes; later RCs show only changes since the preceding RC, and patches only changes since the preceding stable tag in that channel. Entries are newest first within each category. New plans record `changelogPolicy: stable-only`; an RC changes three metadata files, leaving the root changelog unchanged.

Mark the PR ready, obtain approval, and **squash-merge into `main`**. A frozen first-RC plan does not need regeneration just because `main` advanced.

For an existing `release/X.Y` channel, also review and **rebase-merge the generated metadata backport**. The controller waits for this; the main PR merge alone is not enough. For a first RC, automation creates the release branch.

### 3. Approve release reconciliation

Open the automatically started [Release controller](https://github.com/radius-project/radius/actions/workflows/release-controller.yaml). For an existing channel, select the run started by the metadata backport merge and confirm **State: validated and ready to reconcile**, not the initial main-merge run that reports waiting. Review its version, Radius source commit, Deployment Engine commit, and frozen sibling commits. Record the exact **version and source commit** from this run's summary for recovery.

- **Until v0.63.0 final ships:** confirm the Deployment Engine commit includes radius-project/deployment-engine#705 (`e537d7e4b`). This release removes the AWS routes that older Deployment Engines call.

Before approving, read **Validate release plan and source → Report release protection settings (advisory)**. **Present** and **Verified missing** describe the named setting in the effective rulesets or environment policy GitHub returned. **Not visible** means the read was inconclusive (including HTTP 403/404); ask a maintainer to check Settings rather than granting the workflow more access. Review missing settings there too. The report checks Radius and AWS release-branch rules and this version's Radius source, lock, and receipt refs; it does not inspect classic branch protections or ruleset bypass lists. Confirm only the release App can bypass ref restrictions.

The `release` and `publish-bicep` jobs use the `main` branch and `v*` tags; a branch pattern named `v*` does not permit tags. The `release-coordination` environment stores receipts and must remain unprotected. These observations do not block reconciliation or replace the mandatory `release` reviewer check.

In **Review deployments**, approve **Approve release reconciliation** in the `release` environment.

For a frozen first RC, the controller then creates or reuses a signed release-App commit based on the frozen product cutoff, adding only the reviewed release metadata files, including the PM notes. The release branch, tag, builds, and artifact locks use this resolved commit, not the later `main` squash commit. Record the resolved source SHA from the summary for subsequent recovery.

Automation creates the Deployment Engine tag when missing, waits up to 15 minutes for its image while unlocked, locks the verified full-version GHCR index digest, reconciles sibling tags, and creates the Radius tag last. From `v0.64.0-rc.1`, the plan freezes the Deployment Engine commit and automation first creates a missing `release/X.Y` at it; a final reuses the commit its last RC locked. **Do not manually create tags or dispatch individual publishers on the normal path.**

### 4. Check the build and approve stable publication

Open the [release build workflow](https://github.com/radius-project/radius/actions/workflows/build-release.yaml) and select the run for the approved version. Confirm its source commit matches the controller summary. Wait for **Verify release manifest and staged installation** to succeed and inspect its `release-manifest.json` evidence. It also requires the build provenance that **Attest release provenance** signs for the CLI assets, Radius-built images, and Helm chart.

- **RC:** publication continues automatically after verification.
- **Final or patch:** approve **Approve final or patch publication** in the `release` environment only for the verified version/source pair.

Automation rechecks artifacts, promotes eligible stable aliases for finals/patches, and publishes the GitHub Release. RCs do not move stable aliases.

Then require **Publish sibling GitHub Releases** to succeed for recipes, dashboard, AWS Bicep types, and Deployment Engine. Each entry uses GitHub-generated notes and its verified source. RCs are prereleases; finals/patches become GitHub's Latest only if no newer stable release exists. This does not change registry `latest` tags.

### 5. Finish downstream work

Follow the exact downstream run links in the release summary:

| Type  | Maintainer action                                                                                                                                                                      |
|-------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| RC    | Confirm docs validation and sample tests succeed on `edge`. The summary records the tested docs and samples commits; both successful receipts are required before preparing the final. |
| Final | Confirm docs and samples publish `vX.Y` from the plan's pinned `docsSourceCommit` and `samplesSourceCommit`, sample tests pass on `vX.Y`, and the final Bicep recipe run succeeds.     |
| Patch | Confirm sample tests succeed on `vX.Y`; docs and samples are not republished.                                                                                                          |

Docs and samples have no upmerges, and `edge` stays their default branch. Fix their content on `edge` first; a final never ships content its last RC did not validate, so cut another RC to include it. Backport a fix a supported release needs with a separate PR into that repository's `vX.Y`. See [docs and samples snapshots](./README.md#monitor-and-approve-publication).

**Finals with `recipeSourceCommit`:** follow the `bicep-recipes / vX.Y.0-<full Radius release commit>` run from the release summary. It publishes the version tags and eligible `latest` aliases from the approved recipe inventory. If the receipt has no run URL, [reconcile the unknown dispatch](./README.md#lost-dispatch-response); do not launch a second publisher.

**Legacy finals approved without `recipeSourceCommit`:** Radius does not dispatch the publisher. Once the stable Radius release is public, confirm that contrib `main` contains the intended recipes and that no publication for this version is running or has succeeded. Run the command below with the final version **without `v`** (replace `0.62.0`), then record the successful run URL. Do not use this command to recover a pinned final.

```bash
gh workflow run publish-bicep-recipes.yaml --repo radius-project/resource-types-contrib --ref main -f release_version=0.62.0
```

## Verification

- [ ] The release build and required downstream stages succeeded; no approval is still pending.
- [ ] The GitHub Release is public with the correct version, and `release-manifest.json` and staged-installation evidence match the approved source.
- [ ] RC: both coordination receipts succeeded and recorded docs and samples commits. Final/patch: eligible aliases were promoted from verified digests. Final: docs and samples `vX.Y` branch from the plan's pinned commits, and Bicep recipe publication succeeded.
- [ ] Save the version, source commit, PR links, workflow URLs, and verification evidence in the Teams release thread. A public GitHub Release alone does not mean downstream work is complete.

## Troubleshooting

**Resume a failed or interrupted release:** fix the reported cause, then use [Resume Release](https://github.com/radius-project/radius/actions/workflows/resume-release.yaml) from `main`. Prefer the exact command in the failed summary. Otherwise replace both example inputs below with that summary's version and full source SHA:

```bash
gh workflow run resume-release.yaml --repo radius-project/radius --ref main -f version=v0.63.0-rc.1 -f source-commit="<source-commit-from-summary>"
```

Resume requires the current GHCR-only Bicep and Deployment Engine release contract, including for published releases. A release whose tagged workflows still use the retired `azure-octo/radius-publisher` cannot resume.

For a frozen first RC, use the resolved release commit from the summary. Before resolution, use the merged metadata PR commit; replaying that same approval identity reuses the original resolved commit. Legacy first RCs and existing-channel releases retain their original release PR squash or metadata-backport commit. **Never substitute the raw product cutoff or current branch tip.** Resume preserves matching tags and locked digests; approvals may be required again.

**Older open first-RC preparation:** after frozen-source support is deployed, rerun preparation once with the same type/channel to migrate an unmerged `productRef: HEAD` plan. This retains its cutoff and PM curation and returns the PR to draft for renewed review. Do not migrate or reprepare a merged or tagged release; resume its existing identity.

**Older open changelog contract:** rerun preparation to adopt `changelogPolicy: stable-only`. Already merged/tagged plans without this marker keep their original four-file contract and recovery identity. Do not recreate an existing release to change its changelog policy.

**Sibling GitHub Release publication failed:** resume the same version/source. Matching entries and their generated notes are reused, even when Radius is already public. Investigate source/classification conflicts rather than deleting releases or moving tags.

**Downstream dispatch outcome unknown:** inspect the correlated publisher run and destination artifacts before resuming, including after cancellation. Do not blindly redispatch; see [lost dispatch recovery](./README.md#lost-dispatch-response).

**Provenance attestation or verification failed:** for a transient GitHub or Sigstore error, resume the same release; signing the same staged digests again is safe. A missing or mismatched attestation means the artifact did not come from this tag build. Investigate it instead of bypassing verification.

**Docs validation or sample tests failed:** merge the fix into `edge` (or `vX.Y` for final and patch sample tests), then resume the same release. The coordinator dispatches one fresh run on that branch; for an RC, its commit becomes the snapshot the final publishes. See [retrying failed validation](./README.md#retrying-failed-docs-validation-or-sample-tests).

**Controller never started after merge:** follow [manual-start recovery](./README.md#controller-never-started-after-merge) to get the version and source commit from the merged release PR or metadata backport, then run [Approve Release](https://github.com/radius-project/radius/actions/workflows/approve-release.yaml) from `main`. This starts reconciliation; it does not bypass environment approval.

**Preparation blocked:** merge missing backports or finish the preceding release, then rerun Prepare Release with the same inputs. Never edit the generated plan to bypass validation.

**AWS pin validation fails:** do not merge a mismatched plan or change a frozen tag. If it reports AWS changes outside the approved plan, revert them through a reviewed AWS PR and resume the same version, as described in [Verify the approved AWS source](./README.md#verify-the-approved-aws-source).

Never move approved tags, delete locks, overwrite published artifacts, or disable verification. Follow [break-glass recovery](./README.md#break-glass-recovery) for conflicts or fixes needed in already-tagged build code.
