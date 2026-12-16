# Patching CVEs in released Radius images with Copacetic

- **Author**: Karishma Chawla (@kachawla)
- **Date**: 2026-12
- **Status**: In review

## Current state

Radius images contain Go binaries on small base images. `applications-rp` and `dynamic-rp` are built on Alpine Linux, `controller` on Debian, and `ucpd` and `pre-upgrade` on distroless Debian. `bicep` is also Alpine, but it holds the Bicep CLI instead of a Go binary. New CVEs keep getting published for OS packages and Go modules after a release ships. Organizations that scan images before running them block an image as soon as their scanner flags a CVE that has a fix. Dependabot and the weekly tool updates bring fixes to `main`, but Dependabot doesn't look inside images, and users only get the fixes in the next release.

The usual fix is a patch release. That takes time: the fixes have to be backported to the release branch, and the release has to go through the full release process. An older release branch may also need release tooling changes backported before it can ship at all. Until then, anyone whose scanner blocks the images can't install Radius.

## Proposal

Add a manual GitHub Actions workflow to the Radius repo that takes a published release, patches its images with Copacetic (copa), checks the result with Trivy, and publishes signed images under a new tag. Users swap in the patched images with the Helm chart's existing per-image tag settings. Nothing in Radius is rebuilt from scratch, and the release tag never changes.

Copacetic is a CNCF project that patches container images in place: it reads a scanner report, upgrades only the vulnerable packages, and adds them as a new image layer. Azure Container Registry's continuous patching feature is built on it.

We use Trivy to scan because it's copa's default scanner. Copa reads Trivy reports directly, while other scanners need a plugin. Azure Container Registry pairs the same two tools.

## Objectives

Goals:

- Fix OS package CVEs in a released image without a new Radius release.
- Optionally fix Go module CVEs in a released image, when a scanner flags them.
- Publish patched images that a user can verify were built by the Radius repo.
- Never publish a patched image that still has a fixable HIGH or CRITICAL finding in the packages the run patches.

Non-goals:

- Replacing patch releases. This covers the gap until the next release ships.
- Patching the `rad` CLI. It isn't an image.
- Patching images Radius doesn't build, such as Contour. Their owners publish fixes.
- Running on a schedule. We start with manual runs so a maintainer or on-call engineer decides when a patched tag is worth publishing. A scheduled scan that reports new findings can come later.

## Design

A maintainer or on-call engineer runs the workflow with a release version, for example `0.62.0`. The version must be a published GitHub Release, not a draft. Published release candidates, such as `0.62.0-rc.1`, are allowed. By default the run covers every Radius-built image in the release, and the maintainer can list specific images instead. Which kind of patching applies depends on the image:

- `applications-rp` and `dynamic-rp`: Alpine with Go binaries. OS patching and Go patching both apply.
- `bicep`: Alpine with the Bicep CLI, not a Go binary. Only OS patching applies.
- `controller`: Debian with a Go binary. OS patching covers it.
- `ucpd` and `pre-upgrade`: distroless with almost no OS packages, so they're usually only patched when Go patching is on.

Before scanning, the workflow checks that each image's `<version>` tag still points at the digest the release recorded in its image lock assets (`production-image-digests.json`, or `<image>-image-digests.json`). If the asset or the image's entry is missing, or the tag has moved, the run fails. Every later scan and patch reads the image by the lock's digest reference, not the tag, so moving the tag after this check changes nothing. This way only images the release actually published get patched and signed.

For each image, the workflow:

1. Scans every platform of the release image (amd64, arm64, arm/v7) with Trivy. Copa only upgrades the packages a scan report lists, so this scan tells it what to fix. Each platform gets its own scan because the platforms are separate images. The scan includes findings with unknown severity, because some Go advisories don't have a severity rating yet and copa would otherwise skip them. If no platform has a fixable HIGH or CRITICAL finding in the run's scope (OS packages, plus Go when Go patching is on), the image is skipped: it isn't patched or published, and the run summary lists it as skipped, nothing to fix, along with any Go or other-language findings this run doesn't patch. That isn't a failure, but listed Go findings mean a rerun with Go patching may help.
2. Runs copa with those reports. By default copa only upgrades the vulnerable OS packages and leaves the Radius binaries untouched. This is copa's stable mode and takes seconds per image.
3. Scans the patched image again. If any fixable HIGH or CRITICAL finding remains in what this run patches (OS packages, plus Go when Go patching is on), that image fails and isn't published. Findings outside that scope, such as other languages, are listed in the run summary but don't fail it.
4. Pushes the image to a new tag, `ghcr.io/radius-project/<image>:<version>-patched.<N>`, where `<N>` is the next free number for that image and version (the first run is `.1`). No existing tag is ever overwritten. Runs for the same version wait for each other, so two runs can't pick the same `<N>`. Rerunning a failed publish reuses the round that already holds the same image instead of adding another one.

copa and Trivy run in a job that can't push or sign. Separate jobs that never run them push and sign the images. The signing job signs each pushed image with GitHub's build provenance. It's the only job allowed to sign as the Radius repo, so copa and Trivy can't sign anything, even if one of those tools were compromised. The release workflow signs official images the same way today. Only a run dispatched from `main` in the Radius repo publishes and signs: the push and signing jobs check the repository and branch before they start, and the check below also pins `refs/heads/main`. Forks and runs from other branches patch and scan only. A user checks the signature with:

```bash
gh attestation verify oci://ghcr.io/radius-project/<image>:<version>-patched.<N> \
  --repo radius-project/radius \
  --signer-workflow radius-project/radius/.github/workflows/patch-release-images.yaml \
  --source-ref refs/heads/main
```

The run summary then lists each published image and tag, and gives two commands that install only those images with the release's own chart. For example, after a run that published `applications-rp` and `bicep` for `0.62.0`:

```bash
helm pull oci://ghcr.io/radius-project/helm-chart/radius --version 0.62.0
rad install kubernetes --reinstall --chart radius-0.62.0.tgz \
  --set rp.tag=0.62.0-patched.1 --set bicep.tag=0.62.0-patched.1
```

`--chart` pins the chart. Without it, `rad install` picks the newest chart in the CLI's channel, which can be a later patch release or a newer CLI's chart. `--chart` only takes a local file, so the chart is pulled first. `--reinstall` replaces the images on a cluster that already runs Radius.

The command sets a tag only for each image the run published, because a tag that doesn't exist would fail to pull. When `ucpd` or `pre-upgrade` is published, it also sets `controlPlaneReadiness.tag`, because the chart's readiness hook otherwise runs the `pre-upgrade` image with the `ucpd` tag. If you set `controlPlaneReadiness.image` or a custom `preupgrade.image`, remove that `--set`, so the hook keeps its own tag. The command can't see the cluster's stored values, so it can't decide this itself. On a run that publishes `ucpd` but not `pre-upgrade`, the readiness hook uses the newest patched `pre-upgrade` tag for that version that carries this workflow's signature, so an earlier patch isn't undone. If there is none, it uses the release tag.

If Radius was installed with `--skip-contour-install`, pass it again. Radius doesn't store it, so `--reinstall` would install Contour.

If the cluster has `preupgrade.enabled=true`, add `--set preupgrade.checks.version=false` to the install command. The pre-upgrade hook otherwise rejects reinstalling the same version, and the patched images never roll out. When you later clear the patch pins, add `--set preupgrade.checks.version=true` to the `rad upgrade kubernetes` command to turn the check back on.

If you mirror Radius images into your own registry, copy each patched tag into the mirror before installing. Set each `<key>.image` to the mirror repository without a tag, for example `controller.image=myregistry.example.com/radius/controller`, so the `<key>.tag` the command sets picks the patched image. A tag inside `<key>.image` overrides `<key>.tag`, isn't cleared on a later upgrade, and with `global.appendRootCA.cert` gives the `applications-rp` init containers an invalid image, so if a stored `<key>.image` includes a tag, replace it with the tagless repository. If you pin `global.imageTag`, set it to the new release when you upgrade later.

Afterwards, check that the pods run the digests the run summary lists, and which images the chart's hooks use. The hook Jobs are deleted after they succeed, so `helm get hooks` shows their images. Compare digests, not tag names: when two tags share a digest, the container runtime can report either name.

```bash
kubectl get pods -n radius-system -o jsonpath='{range .items[*]}{.metadata.name}{range .status.initContainerStatuses[*]}{" "}{.imageID}{end}{range .status.containerStatuses[*]}{" "}{.imageID}{end}{"\n"}{end}'
helm get hooks radius -n radius-system | grep 'image:'
```

Patched tags are a stopgap. Once a newer patch release of the same minor version ships, users should move to it and drop the patched tags.

The `--set` values are stored on the Helm release, and `rad upgrade kubernetes` keeps stored values, so a later upgrade would keep the patched images. When upgrading to a later release, clear the patch pins with the commands below, which the run summary also prints. Set `target` to the release you're upgrading to. The commands pass it to `rad upgrade kubernetes --version`, because a stable `rad` otherwise targets its own version, which is the patched release, and its preflight rejects that. They read the stored values and set to empty only the keys the install command sets: each Radius image's `<key>.tag` that ends in `-patched.<N>`, and `controlPlaneReadiness.tag` when it ends in `-patched.<N>` or still holds the release tag the command set with a patched `ucpd`. An empty value falls back to the new chart's default. Other stored settings stay, including tags of other charts such as `database.tag` and tag pins you set yourself. If `helm` fails, nothing is upgraded. They work in bash and zsh:

```bash
target=X.Y.Z
flags="$(set -o pipefail; helm get values radius -n radius-system -o json | jq -er '"-patched\\.[1-9][0-9]*$" as $p | . as $v | ($v.ucp.tag? // "" | if type == "string" and test($p) then sub($p; "") else null end) as $ucp | [("rp", "dynamicrp", "bicep", "controller", "ucp", "preupgrade") as $k | $v[$k].tag? | select(type == "string" and test($p)) | $k] + [$v.controlPlaneReadiness.tag? | select(type == "string" and (test($p) or . == $ucp)) | "controlPlaneReadiness"] | map(. + ".tag=") | join(",")')" &&
  if [ -n "${flags}" ]; then rad upgrade kubernetes --version "${target}" --set "${flags}"; else rad upgrade kubernetes --version "${target}"; fi
```

Don't use `--reset-values`: it also drops every other setting.

### Go modules (opt-in)

If a scanner flags Go modules, the maintainer or on-call engineer turns on Go patching. Copa then also rebuilds the Radius binaries from the source commit the release recorded in its image lock, not the movable release tag, with the vulnerable modules upgraded (up to a newer minor version when the fix needs it) and Go moved to the latest patch of the release's Go version. Many runs won't need this: scanners don't all flag the same Go findings, and some report only OS packages for these images. Go findings also often affect parts of a module the Radius binaries don't use. It's off by default because it's an experimental copa feature and takes about 25 minutes, mostly for arm/v7.

Each run patches the release image, not an earlier round, so if an earlier round of an image used Go patching, keep it on, or the new round won't have those Go fixes. The run summary says which package types the run patched.

The rebuild keeps the same build settings, so the version Radius reports doesn't change. One thing a user may notice: the rebuilt binaries report their module version with `+dirty` added, for example `v0.62.0+dirty`, in their build info. Go adds `+dirty` whenever the source was changed before the build, which is true here because the dependency list was bumped. It only shows up in tools that read Go build info.

## Error handling

Each image is handled on its own. An image is pushed only if it passes the second scan. Images that pass are still pushed and signed when another image fails; the run is marked failed, and each image's Publish job shows whether it was published.

- If the version isn't a published GitHub Release, the run stops before patching anything.
- If the release has no image lock asset, or the asset has no entry for a selected image, the run stops before patching anything.
- If an image's `<version>` tag no longer points at the digest the release recorded, that image fails and isn't patched.
- If a release image doesn't exist, that image fails.
- If copa can't patch a package or a platform, that image fails and isn't pushed.
- If Go patching is on and the release's image lock has no full source commit for an image, that image fails before copa runs.
- If Go patching is on and the rebuild fails, that image fails. The maintainer or on-call engineer can rerun with Go patching off to ship the OS fixes alone.
- If the second scan still finds a fixable HIGH or CRITICAL issue, that image fails and the run lists the findings.
- If Trivy itself fails, that image fails and the run reports a scan error for that platform.
- If signing fails after the push, the images exist but are unsigned. The maintainer or on-call engineer reruns the signing job.

## Test plan

- Done locally on 0.62.0: copa patched `applications-rp`, `dynamic-rp`, and `bicep` on all three platforms, with and without Go patching. With Go patching, Trivy found nothing at any severity afterward. Without it, every Alpine package finding with a fix available is fixed. The patched images keep the same user and entrypoint, and the binaries start.
- Done locally: installed 0.62.0 on a throwaway k3d cluster with only those three patched images swapped in. Deployed a Radius.* app with Bicep recipes, a user-defined type with a Terraform recipe, an Applications.Core app, and a GitOps deployment that runs the patched Bicep image. All worked, with no errors from either resource provider.
- Before merging: run the workflow from a fork whose default branch contains it. GitHub only dispatches a `workflow_dispatch` workflow that exists on the default branch, and this one isn't on `main` yet, so a branch in the Radius repo can't run it. The run should reach the platform scan jobs and skip publishing and signing, which only run from `main` in the Radius repo. The signature is checked on the first real run after merge.

## Open questions

- Should the release docs tell users about patched tags, or should we share them case by case?

## Alternatives considered

- **Hand-written Dockerfiles that run `apk upgrade`.** This fixes OS packages but not Go modules, and someone has to write and maintain a Dockerfile per image.
- **Wait for the next release.** The date depends on other release work, and users stay blocked until then.
- **Patch images by hand outside CI.** Works, but the images aren't signed, so users can't verify where they came from.
