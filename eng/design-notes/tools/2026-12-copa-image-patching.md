# Patching CVEs in released Radius images with Copacetic

- **Author**: Karishma Chawla (@kachawla)
- **Date**: 2026-12
- **Status**: In review

## Current state

Radius images are built on Alpine Linux and contain Go binaries. New CVEs keep getting published for Alpine packages and Go modules after a release ships. Organizations that scan images before running them block an image as soon as their scanner flags a CVE that has a fix. Dependabot and the weekly tool updates bring fixes to `main`, but Dependabot doesn't look inside images, and users only get the fixes in the next release.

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

A maintainer or on-call engineer runs the workflow with a release version, for example `0.62.0`, and the images to patch (default: `bicep`, `applications-rp`, `dynamic-rp`).

For each image, the workflow:

1. Scans every platform of the release image (amd64, arm64, arm/v7) with Trivy. Copa only upgrades the packages a scan report lists, so this scan tells it what to fix. Each platform gets its own scan because the platforms are separate images. The scan includes findings with unknown severity, because some Go advisories don't have a severity rating yet and copa would otherwise skip them.
2. Runs copa with those reports. By default copa only upgrades the vulnerable Alpine packages and leaves the Radius binaries untouched. This is copa's stable mode and takes seconds per image.
3. Scans the patched image again. If any fixable HIGH or CRITICAL finding remains in what this run patches (OS packages, plus Go modules when Go patching is on), the run fails and nothing is published. Findings outside that scope are listed in the run summary but don't fail it.
4. Pushes the image as `ghcr.io/radius-project/<image>:<version>-patched`.

A second job in the same workflow then signs each pushed image with GitHub's build provenance. It's the only job allowed to sign as the Radius repo, so the job that runs copa and Trivy can't sign anything, even if one of those tools were compromised. The release workflow signs official images the same way today. A user checks the signature with:

```bash
gh attestation verify oci://ghcr.io/radius-project/applications-rp:<version>-patched --repo radius-project/radius
```

A user installs the patched images with the `rad` CLI from the same release, which installs that release's chart. `--reinstall` replaces the images on a cluster that already runs Radius:

```bash
rad install kubernetes --reinstall --set rp.tag=<version>-patched --set dynamicrp.tag=<version>-patched --set bicep.tag=<version>-patched
```

Patched tags are a stopgap. Once a newer patch release of the same minor version ships, users should move to it and drop the patched tags. `rad install` picks the newest patch chart of its minor version, so after that release the chart would no longer match the patched images.

### Go modules (opt-in)

If a scanner flags Go modules, the maintainer or on-call engineer turns on Go patching. Copa then also rebuilds the Radius binaries from the release's own source tag with only the vulnerable modules bumped. Many runs won't need this: scanners don't all flag the same Go findings, and some report only OS packages for these images. Go findings also often affect parts of a module the Radius binaries don't use. It's off by default because it's an experimental copa feature and takes about 25 minutes, mostly for arm/v7.

The rebuild keeps the same build settings, so the version Radius reports doesn't change. One thing a user may notice: the rebuilt binaries report their module version with `+dirty` added, for example `v0.62.0+dirty`, in their build info. Go adds `+dirty` whenever the source was changed before the build, which is true here because the dependency list was bumped. It only shows up in tools that read Go build info.

## Error handling

Nothing is pushed unless the patched image passes the second scan, so most failures leave the registry unchanged.

- If the release image or version doesn't exist, the first scan fails and the run stops.
- If copa can't patch a package or a platform, the run fails and nothing is pushed for that image.
- If Go patching is on and the rebuild fails, the run fails. The maintainer or on-call engineer can rerun with Go patching off to ship the OS fixes alone.
- If the second scan still finds a fixable HIGH or CRITICAL issue, the run fails and lists the findings.
- If signing fails after the push, the images exist but are unsigned. The maintainer or on-call engineer reruns the signing job.

## Test plan

- Done locally on 0.62.0: copa patched all three images on all three platforms, with and without Go patching. With Go patching, Trivy found nothing at any severity afterward. Without it, every Alpine package finding with a fix available is fixed. The patched images keep the same user and entrypoint, and the binaries start.
- Done locally: installed 0.62.0 on a throwaway k3d cluster with only the three patched images swapped in. Deployed a Radius.* app with Bicep recipes, a user-defined type with a Terraform recipe, an Applications.Core app, and a GitOps deployment that runs the patched Bicep image. All worked, with no errors from either resource provider.
- Before merging: run the workflow from a fork. The push and signing steps only run in the Radius repo, so a fork run patches and scans every platform without publishing anything. The signature is checked on the first real run after merge.

## Open questions

- Should a second round of patches for the same release (a new CVE next month) use `<version>-patched.2`, or overwrite `<version>-patched`?
- Should the release docs tell users about patched tags, or should we share them case by case?

## Alternatives considered

- **Hand-written Dockerfiles that run `apk upgrade`.** This fixes OS packages but not Go modules, and someone has to write and maintain a Dockerfile per image.
- **Wait for the next release.** The date depends on other release work, and users stay blocked until then.
- **Patch images by hand outside CI.** Works, but the images aren't signed, so users can't verify where they came from.
