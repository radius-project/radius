# Ship the Argo CD plugin image and install files with each Radius release

- **Author**: @nithyatsu
- **Status**: In review
- **Feature spec**: [Radius Integration with Argo CD](2026-10-argocd-feature-spec.md)
- **Issue**: [#14003](https://github.com/radius-project/radius/issues/14003)
- **Authoring notes**: AI-drafted from the original proposal and the implementation in [#14096](https://github.com/radius-project/radius/pull/14096). The release workflow, render script, release checks, and patch summary were read in that PR, and their script tests were run. The install commands were not run against a published release, because no release ships these files yet.

## Review guide

Approve decisions D1–D4. D5 is informational. Release engineering should confirm that the release checks fit the retained-image flow.

## Decisions for review

| #  | Decision                                                                    | Options considered                         | Recommendation           | Risk if wrong                                                            | Status |
|----|-----------------------------------------------------------------------------|--------------------------------------------|--------------------------|--------------------------------------------------------------------------|--------|
| D1 | [How install files pin the plugin image](#d1-pinning-the-plugin-image)      | Tag / digest / tag plus digest             | Tag plus digest          | A moved tag silently changes what a release installs                     | Open   |
| D2 | [Where install files come from](#d2-templates-on-main-rendered-per-release) | Hand-maintained per release / rendered     | Rendered from templates  | Files drift from the release, or `main` points at an image that's absent | Open   |
| D3 | [What the plugin image contains](#d3-build-from-the-release-cli)            | Rebuild `rad` / use the release's `rad`    | The release's `rad`      | The plugin runs a different `rad` than the release ships                 | Open   |
| D4 | [How release image patching treats the plugin](#d4-copa-patching)           | Exclude / patch, repin files / patch only  | Patch, files stay pinned | Users can't get CVE fixes, or release assets change after release        | Open   |
| D5 | [Edge install files](#d5-no-edge-install-files)                             | Publish edge copies / use `main` templates | Use `main` templates     | Edge users pin nothing                                                   | Open   |

## Overview

Installing Argo CD for Radius means passing `deploy/argocd-plugin/argocd-values.yaml` from `main` to `helm install`. That file isn't versioned, so it can be ahead of the installed Radius version. It also defaults the plugin sidecar to `ghcr.io/radius-project/argocd-plugin:latest`, which releases never publish, so users must override it with `:edge` ([#14003](https://github.com/radius-project/radius/issues/14003)).

This design makes each release publish, from the same commit:

- The plugin image `ghcr.io/radius-project/argocd-plugin:<version>`, for linux/amd64 and linux/arm64.
- Three install files attached to the GitHub release, with the sidecar pinned to that release's image: `argocd-values.yaml` for Helm, plus `argocd-repo-server-patch.yaml` and `argocd-cm-patch.yaml` for manifest or Kustomize installs.

Users install from the release that matches their Radius version. The copies on `main` stay as templates and default to `:edge`. Nothing breaks: the old `main` URL keeps working, and now points at an image that exists.

## Terms and definitions

| Term           | Definition                                                                                                     |
|----------------|----------------------------------------------------------------------------------------------------------------|
| CMP            | Argo CD Config Management Plugin. Radius runs as a CMP sidecar named `radius-bicep` in `argocd-repo-server`.   |
| Install files  | The three YAML files above, attached to a GitHub release.                                                      |
| Image lock     | The release asset `argocd-plugin-image-digests.json`, which records the digest published for the plugin image. |
| Retained image | An image the release workflow builds and publishes itself, instead of promoting it from the candidate build.   |
| Copa           | [Copacetic](https://github.com/project-copacetic/copacetic), used by the release image patching workflow.      |

## Objectives

> **Issue Reference:** [#14003](https://github.com/radius-project/radius/issues/14003)

### Goals

- Every release publishes the plugin image at its version, for amd64 and arm64.
- Every release attaches install files that install exactly the image it shipped.
- Users can install Argo CD fresh, or add the plugin to an existing Helm, manifest, or Kustomize install.
- The release checks fail a release that's missing the image or any install file.
- Release image patching covers the plugin image.

### Non goals

- Supporting operator-managed Argo CD (Argo CD Operator, OpenShift GitOps). See [Open Questions](#open-questions).
- Testing specific `argo/argo-cd` chart versions per release. See [Open Questions](#open-questions).
- User documentation. The guide is in the companion docs PR, radius-project/docs#2109.

### User scenarios (optional)

#### User story 1

As a platform engineer without Argo CD, I install Argo CD with the Radius plugin and health checks in one command, at my Radius version.

#### User story 2

As a platform engineer with an existing Argo CD, I add the Radius plugin without losing my own repo-server sidecars, volumes, or `argocd-cm` settings.

#### User story 3

As a platform engineer whose scanner blocks the plugin image, I apply a patched plugin image for my release.

## User Experience (if applicable)

**Sample Input:**

Fresh Argo CD install:

```bash
helm repo add argo https://argoproj.github.io/argo-helm
helm upgrade --install argocd argo/argo-cd -n argocd --create-namespace \
  -f https://github.com/radius-project/radius/releases/download/v<version>/argocd-values.yaml
```

Existing install with the `argo/argo-cd` chart: your values first, the Radius file last.

```bash
helm upgrade argocd argo/argo-cd -n argocd \
  -f your-values.yaml \
  -f https://github.com/radius-project/radius/releases/download/v<version>/argocd-values.yaml
```

Helm merges maps but replaces lists. If your values set `repoServer.extraContainers` (for example, another CMP) or `repoServer.volumes`, copy the Radius entries into your lists; otherwise yours are dropped. `configs.cm."resource.customLabels"` is a single string, so append the Radius labels to any existing value.

Existing install with manifests:

```bash
kubectl -n argocd patch deployment argocd-repo-server \
  --patch-file <(curl -sL https://github.com/radius-project/radius/releases/download/v<version>/argocd-repo-server-patch.yaml)
kubectl -n argocd patch configmap argocd-cm \
  --patch-file <(curl -sL https://github.com/radius-project/radius/releases/download/v<version>/argocd-cm-patch.yaml)
```

These are strategic merge patches. The sidecar and volume merge by name, so existing containers and `argocd-cm` keys stay. Kustomize users add the two files as `patches`, so the next apply keeps them.

Use the release that matches your Radius version, not `releases/latest`.

**Sample Output:**

In each install file, the sidecar image is pinned:

```yaml
image: ghcr.io/radius-project/argocd-plugin:<version>@sha256:<digest>
```

**Sample Recipe Contract:**

No recipe contract change.

## Design

### High Level Design

- A separate release job, `build-and-push-argocd-plugin-image`, builds the plugin image from the release's own `rad` binaries. It runs after `build-and-push-bicep-types`, because the image pre-fetches the release's full-version Radius Bicep extensions. The retained-image matrix stays `bicep` only.
- After the image lock is written, a render step copies the `main` templates and replaces the `:edge` image with the locked reference. The workflow attaches the results to the release.
- The release checks require the image, its lock, and the three files whenever the release targets include `argocd-plugin`.
- The release image patching workflow patches the plugin like other Radius-built images. Its job summary explains how to roll out the patched image in Argo CD.

### Architecture Diagram

```mermaid
flowchart LR
    CLI[Release rad binaries<br/>linux amd64, arm64] --> Build[NEW: build argocd-plugin image]
    Build --> GHCR[(ghcr.io argocd-plugin:version)]
    Build --> Lock[NEW: argocd-plugin-image-digests.json]
    Tpl[deploy/argocd-plugin templates<br/>image :edge] --> Render[NEW: render install files]
    Lock --> Render
    Render --> Rel[GitHub release assets]
    Lock --> Rel
    Rel --> Checks[Release contract and parity checks]
    GHCR --> Copa[Release image patching]
    Copa --> Summary[Job summary: Argo CD rollout steps]
```

### Data flow and sequence

```mermaid
sequenceDiagram
    participant WF as build-release workflow
    participant Rel as Draft GitHub release
    participant GHCR as ghcr.io
    WF->>WF: wait for the staged Bicep extensions
    WF->>Rel: download rad_linux_{amd64,arm64} and .sha256
    WF->>WF: verify checksums
    WF->>GHCR: publish argocd-plugin:<version> (multi-arch, immutable)
    WF->>WF: write argocd-plugin-image-digests.json
    WF->>WF: render install files pinned to version@digest
    WF->>Rel: attach the three install files and the lock (immutable upload)
    WF->>WF: attest release, including the plugin lock
```

1. The binaries come from the draft release, so the image runs the same `rad` users download. A checksum mismatch fails the job.
2. Publish is immutable. A rerun reuses an existing lock instead of publishing a second digest.
3. Rendering fails if a template doesn't contain the expected `:edge` image, so a template change can't silently ship an unpinned file.

### Detailed Design

#### Decision details

##### D1: Pinning the plugin image

**Context:** The install files outlive the release. Whatever they reference is what users install months later.

**Options:**

| Option          | Advantages                                       | Disadvantages                          |
|-----------------|--------------------------------------------------|----------------------------------------|
| Tag             | Easy to read                                     | A retag changes what the files install |
| Digest          | Can't change after release                       | Hard to tell which version it is       |
| Tag plus digest | Readable, and the runtime pulls the exact digest | Longer reference                       |

**Proposed Option:** Tag plus digest (`argocd-plugin:<version>@sha256:...`). The digest comes from the image lock the release already writes, so it adds no new mechanism.

**Consequences:** Each release's files install exactly the image that release verified and attested.

**How we'll know it's right:** The render tests fail if a file isn't pinned to the locked digest. On a release, the files' image matches the lock.

**Outcome:**

##### D2: Templates on main, rendered per release

**Context:** The files already exist on `main` and are used by edge users and tests. Release files must differ only in the image.

**Options:**

| Option                      | Advantages                     | Disadvantages                   |
|-----------------------------|--------------------------------|---------------------------------|
| Hand-maintained per release | No tooling                     | Drifts; easy to forget          |
| Rendered from templates     | One source; only image changes | Needs a render step and a check |

**Proposed Option:** Keep the files on `main` as templates with the image `ghcr.io/radius-project/argocd-plugin:edge`, which the edge build publishes. Render them at release time.

**Consequences:** `main` no longer references a nonexistent `:latest`. The template headers describe the fresh and existing install paths.

**How we'll know it's right:** The render tests cover every file, and the release contract check requires all three assets.

**Outcome:**

##### D3: Build from the release CLI

**Context:** The plugin image wraps `rad`. Rebuilding `rad` in the release job could produce a different binary than the release ships.

**Options:**

| Option                  | Advantages                 | Disadvantages                         |
|-------------------------|----------------------------|---------------------------------------|
| Rebuild `rad`           | Self-contained             | Second build of the same version      |
| Use the release's `rad` | Same binary users download | Depends on the draft release's assets |

**Proposed Option:** Download `rad_linux_amd64` and `rad_linux_arm64` from the draft release, verify their checksums, and build the image with them in its own job after `build-and-push-bicep-types`. Building it in the retained-image matrix would deadlock a fresh release: the image pre-fetches the full-version Bicep extensions, which are published only after that matrix finishes.

**Consequences:** The image and the CLI release share binaries. The job runs only after the CLI and the Bicep extensions are staged, and release attestation waits for it.

**How we'll know it's right:** A checksum mismatch fails the job. The contract check requires the separate plugin job, its dependency on `build-and-push-bicep-types`, and that the retained-image matrix excludes the plugin.

**Outcome:**

##### D4: Copa patching

**Context:** Release image patching publishes `<version>-patched.<N>` images to fix CVEs without a new release. Release assets are immutable.

**Options:**

| Option                     | Advantages                        | Disadvantages                                       |
|----------------------------|-----------------------------------|-----------------------------------------------------|
| Exclude the plugin         | Install files always current      | Scanned clusters can't get fixes until next release |
| Patch, and repin the files | Files install the fix             | Changes release assets after release                |
| Patch; files stay pinned   | Fixes available; assets unchanged | Users roll out the patched image themselves         |

**Proposed Option:** Patch the plugin by default, and leave the release install files pinned to the original image. Patches are applied outside a release, so they don't change what the release ships.

**Consequences:** The patch job summary gives the patched reference `ghcr.io/radius-project/argocd-plugin:<version>-patched.<N>@<digest>` and the rollout steps:

- Helm: set the `radius-bicep` image in your own values file, then `helm upgrade`. Don't use `--set repoServer.extraContainers[0].image=...`, because Helm replaces the whole list item.
- Manifests or Kustomize: `kubectl -n argocd set image deployment/argocd-repo-server radius-bicep=<image>`, or update the Kustomize patch.

**How we'll know it's right:** The patch script tests cover default inclusion and the Argo CD summary.

**Outcome:**

##### D5: No edge install files

**Context:** The original proposal listed publishing edge copies of the install files as optional.

**Options:**

| Option               | Advantages                  | Disadvantages                         |
|----------------------|-----------------------------|---------------------------------------|
| Publish edge copies  | Edge users get pinned files | New artifact and publish path         |
| Use `main` templates | No new artifact             | Edge files use the moving `:edge` tag |

**Proposed Option:** Use the `main` templates for edge. They already reference `:edge`.

**Consequences:** Edge is unpinned, which matches how edge images are consumed.

**How we'll know it's right:** No edge-specific failures reported.

**Outcome:**

### API design (if applicable)

No API changes.

### CLI Design (if applicable)

No CLI changes.

### Implementation Details

Release tooling only; no control plane changes. See the [Appendix](#appendix-optional) for the change list.

- **Release workflow:** a new `build-and-push-argocd-plugin-image` job runs after `build-and-push-bicep-types`; the retained-image matrix stays `bicep` only. The job reuses the retained-image intent, lock, and unclaimed-tag guards, downloads and verifies the CLI, publishes the image, and writes its lock. After the lock, it renders and attaches the install files. `attest-release` waits for the job and includes the lock in the release attestation.
- **Release targets:** `argocd-plugin` is a Radius-built, non-Go image for linux/amd64 and linux/arm64.
- **Release checks:** when the targets include `argocd-plugin`, the parity manifest requires the three files and allows the plugin lock, and the build contract check requires the plugin publish, render, and upload steps.
- **Release image patching:** includes `argocd-plugin` by default for releases whose targets declare it; older releases skip it. The summary prints an Argo CD section for it instead of the generic "No chart key is known" message.

### Error Handling

| Scenario                                  | Detection                  | User sees           | Recovery                |
|-------------------------------------------|----------------------------|---------------------|-------------------------|
| Staged CLI checksum mismatch              | Checksum step              | Release job fails   | Re-stage the CLI, rerun |
| Template lacks the expected `:edge` image | Render script              | Release job fails   | Fix the template        |
| Release missing a file or the lock        | Contract and parity checks | Release check fails | Rerun the attach step   |
| Publish job rerun after partial failure   | Existing image lock        | Same digest reused  | None needed             |

## Test plan

- Script tests: render (pinning, every file, missing `:edge`), build contract, release cutover job graph, parity manifest (plugin assets present, each missing, and a release without the plugin), and release image patching (default inclusion and the Argo CD summary). All run with `make test`.
- Go tests in `deploy/argocd-plugin` for the template image.
- End to end on the next release candidate: check the three assets, inspect the multi-arch image, and install Argo CD on kind with the release's values URL.

## Security

- The image is built from checksum-verified release binaries, published immutably, and included in the release attestation through its lock.
- Install files pin by digest, so moving a tag can't change what they install.
- Patched images go through the existing release image patching signing and verification.
- No new secrets or credentials. The workflow uses the existing release registry permissions.

## Compatibility

No breaking change. The `main` files now default to `:edge` instead of the unpublished `:latest`. Users already overriding the image are unaffected.

## Monitoring and Logging

The release job summary and logs show the published plugin digest. The patch job summary shows the patched plugin reference and rollout steps.

## Development plan

| Work item                                                  | Where                                                         |
|------------------------------------------------------------|---------------------------------------------------------------|
| Release image, install files, checks, patch summary, tests | [#14096](https://github.com/radius-project/radius/pull/14096) |
| User guide for fresh and existing installs                 | radius-project/docs#2109                                      |

## Open Questions

- **Argo CD versions:** which `argo/argo-cd` chart versions does each release test with? Should the release notes name them?
- **Operator-managed Argo CD:** the Argo CD Operator and OpenShift GitOps revert direct patches. Should we document the equivalent `ArgoCD` resource settings (`spec.repo.sidecarContainers`, `spec.resourceHealthChecks`)?

## Alternatives considered

- **Keep installing from `main`:** rejected; not versioned, and the image didn't exist.

## Appendix (optional)

| Where                                                                                      | Change                                                               |
|--------------------------------------------------------------------------------------------|----------------------------------------------------------------------|
| `.github/workflows/build-release.yaml`                                                     | Build and publish the plugin image; render and attach install files. |
| `.github/scripts/render-argocd-install-files.sh` and its test                              | Render the pinned install files.                                     |
| `.github/release-parity/targets.json`                                                      | Add the `argocd-plugin` target.                                      |
| `.github/scripts/release-parity-manifest.sh`                                               | Require the install files and allow the plugin lock.                 |
| `.github/scripts/verify-release-build-contract.sh` and its test, `release-cutover_test.sh` | Require the plugin image and install-file steps.                     |
| `.github/scripts/patch-release-images.sh` and its test                                     | Argo CD section in the patch summary.                                |
| `deploy/argocd-plugin/*.yaml`, `health_test.go`                                            | Default to `:edge`; describe fresh and existing installs.            |
| `build/test.mk`                                                                            | Run the render tests in `make test`.                                 |

## Design Review Notes
