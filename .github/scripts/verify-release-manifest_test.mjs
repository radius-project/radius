import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { spawnSync } from "node:child_process";
import {
  cpSync,
  existsSync,
  mkdtempSync,
  realpathSync,
  rmSync,
  symlinkSync,
  writeFileSync
} from "node:fs";
import { mkdtemp, mkdir, readFile, rm, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import test from "node:test";
import {
  verifyReleaseManifest,
  recheckPublication
} from "./verify-release-manifest.mjs";
import {
  bicepExtensionTargets,
  plannedBicepExtensions,
  releaseBicepConfig,
  usesGhcrBicepExtensions
} from "./release-bicep-extensions.mjs";

const targets = JSON.parse(
  await readFile(
    new URL("../release-parity/targets.json", import.meta.url),
    "utf8"
  )
);
// Keep the legacy fixture explicit after new prepared plans move to GHCR.
delete targets.bicepExtensionsContract;
targets.ociArtifacts = targets.ociArtifacts.map((entry) => ({
  ...entry,
  repository: `biceptypes.azurecr.io/${entry.name === "aws-bicep-types" ? "aws" : "radius"}`
}));
const sourceSha = "a".repeat(40);
const parentSha = "b".repeat(40);
const digest = `sha256:${"c".repeat(64)}`;

test("consumer cutover selects full-version GHCR only for approved ghcr-v1 plans", async (t) => {
  const directory = await mkdtemp(
    path.join(os.tmpdir(), "release-bicep-config-")
  );
  t.after(() => rm(directory, { recursive: true, force: true }));
  const script = fileURLToPath(
    new URL("../../build/scripts/generate-bicepconfig.sh", import.meta.url)
  );
  for (const releaseType of ["rc", "final", "patch"]) {
    for (const ghcr of [false, true]) {
      const input = ghcr ? ghcrFixture(releaseType) : fixture(releaseType);
      const version = input.plan.version.slice(1);
      const planFile = path.join(directory, "plan.json");
      await writeFile(planFile, JSON.stringify(input.plan));
      const output = path.join(directory, `${releaseType}-${ghcr}`);
      const result = spawnSync("bash", [script, version, output, planFile], {
        encoding: "utf8"
      });
      assert.equal(result.status, 0, result.stderr);
      const actual = JSON.parse(
        await readFile(path.join(output, "bicepconfig.json"))
      );
      assert.deepEqual(
        actual,
        releaseBicepConfig(input.plan, sourceSha, version)
      );
      assert.equal(
        actual.experimentalFeaturesEnabled?.ociEnabled,
        ghcr ? true : undefined
      );
      const prefix =
        ghcr ?
          "br:ghcr.io/radius-project/bicep-types-"
        : "br:biceptypes.azurecr.io/";
      assert.deepEqual(actual.extensions, {
        radius: `${prefix}radius:${version}`,
        aws: `${prefix}aws:${version}`
      });
    }
  }
  const edge = path.join(directory, "edge");
  assert.equal(spawnSync("bash", [script, "edge", edge]).status, 0);
  assert.deepEqual(
    JSON.parse(await readFile(path.join(edge, "bicepconfig.json"))),
    {
      experimentalFeaturesEnabled: { ociEnabled: true },
      extensions: {
        radius: "br:ghcr.io/radius-project/bicep-types-radius:edge",
        aws: "br:ghcr.io/radius-project/bicep-types-aws:edge"
      }
    }
  );
  for (const marker of ["", null, "unknown"]) {
    const plan = ghcrFixture().plan;
    plan.expectedOutputs.bicepExtensionsContract = marker;
    const planFile = path.join(directory, "invalid.json");
    await writeFile(planFile, JSON.stringify(plan));
    const output = path.join(directory, `invalid-${marker}`);
    assert.notEqual(
      spawnSync("bash", [script, "0.61.0", output, planFile]).status,
      0
    );
    await assert.rejects(
      readFile(path.join(output, "bicepconfig.json")),
      /ENOENT/
    );
  }
  assert.throws(
    () => releaseBicepConfig(ghcrFixture().plan, sourceSha, "0.61"),
    /differs from approved plan/
  );
  assert.throws(
    () => releaseBicepConfig(ghcrFixture().plan, "0".repeat(40), "0.61.0"),
    /Invalid Radius release source/
  );
  const invalid = ghcrFixture().plan;
  invalid.siblingRepositories.find(
    (entry) => entry.name === "bicep-types-aws"
  ).sourceCommit = "invalid";
  assert.throws(
    () => releaseBicepConfig(invalid, sourceSha, "0.61.0"),
    /Invalid frozen AWS source/
  );
  const planFile = path.join(directory, "valid.json");
  await writeFile(planFile, JSON.stringify(ghcrFixture().plan));
  const wrongSource = spawnSync(
    "bash",
    [script, "0.61.0", path.join(directory, "wrong-source"), planFile],
    { encoding: "utf8", env: { ...process.env, GITHUB_SHA: "0".repeat(40) } }
  );
  assert.notEqual(wrongSource.status, 0);
  assert.match(wrongSource.stderr, /checkout differs from the release source/);
});
const dashboardSha = "d".repeat(40);
const awsSha = "e".repeat(40);
const deSha = "f".repeat(40);
const imageSource = (image) =>
  image === "dashboard" ? dashboardSha
  : image === "deployment-engine" ? deSha
  : sourceSha;

function fixture(releaseType = "final") {
  const version =
    releaseType === "rc" ? "0.61.0-rc.1"
    : releaseType === "patch" ? "0.61.1"
    : "0.61.0";
  const channel = releaseType === "rc" ? version : "0.61";
  const plan = {
    schemaVersion: 2,
    version: `v${version}`,
    releaseType,
    channel: "0.61",
    chartVersion: version,
    source: { productCommit: parentSha },
    expectedOutputs: targets,
    siblingRepositories: targets.siblingRepositories.map((repository) => ({
      repository,
      name: repository.split("/")[1],
      sourceCommit:
        repository.endsWith("/dashboard") ? dashboardSha
        : repository.endsWith("/bicep-types-aws") ? awsSha
        : sourceSha
    }))
  };
  const observed = {
    release: {
      tag: plan.version,
      sourceCommit: sourceSha,
      title: `Radius ${plan.version}`,
      prerelease: releaseType === "rc",
      notes: { matchesSource: true }
    },
    cli: {
      assets: targets.cliAssets.map((asset) => ({
        ...asset,
        sha256: "c".repeat(64),
        checksum: { valid: true, declaredSha256: "c".repeat(64) },
        build: {
          goVersion: "go1.26.5",
          settings: { GOOS: asset.os, GOARCH: asset.arch },
          linkerMetadata: {
            channel,
            version: plan.version,
            release: version,
            commit: sourceSha,
            chartVersion: version,
            terraformVersion: "1.15.8"
          }
        }
      })),
      runtimeVersion: {
        version: plan.version,
        release: version,
        commit: sourceSha
      },
      sboms: targets.cliAssets.map((asset) => ({
        name: `${asset.name}.sbom.json`,
        sha256: "c".repeat(64)
      }))
    },
    images: targets.images.map((image) => ({
      name: image.name,
      reference: `${targets.imageRegistry}/${image.name}:${version}`,
      digest,
      platforms: image.requiredPlatforms.map((platform) => ({
        platform,
        config: {
          labels: {
            "org.opencontainers.image.revision": imageSource(image.name)
          }
        }
      }))
    })),
    helm: {
      metadata: { version, appVersion: version },
      descriptor: { digest },
      renderedImages: targets.images
        .filter((image) => targets.helm.expectedImages.includes(image.name))
        .map((image) => `${targets.imageRegistry}/${image.name}:${version}`)
    },
    downstream: {
      repositories: plan.siblingRepositories.map((sibling) => ({
        repository: sibling.repository,
        commit: sibling.sourceCommit
      })),
      ociArtifacts: targets.ociArtifacts.map((artifact) => ({
        name: artifact.name,
        reference: `${artifact.repository}:${version}`,
        descriptor: { digest },
        manifest: {
          artifactType: artifact.artifactType,
          annotations: {
            "org.opencontainers.image.source":
              artifact.name === "aws-bicep-types" ?
                "https://github.com/radius-project/bicep-types-aws"
              : "https://github.com/radius-project/radius",
            "org.opencontainers.image.revision":
              artifact.name === "aws-bicep-types" ? awsSha : sourceSha,
            "org.opencontainers.image.version": version
          }
        }
      }))
    }
  };
  return {
    plan,
    observed,
    targets,
    sourceSha,
    parentSha,
    versions: { supported: [{ version: plan.version, channel: plan.channel }] },
    goVersion: "go1.26.5",
    terraformVersion: "1.15.8",
    imageLocks: targets.images.map((image) => ({
      name: image.name,
      reference: `${targets.imageRegistry}/${image.name}:${version}`,
      digest,
      sourceSha: imageSource(image.name),
      immutableReference: `${targets.imageRegistry}/${image.name}@${digest}`
    })),
    cliLock: {
      version,
      sourceSha,
      artifacts: targets.cliAssets.map((asset) => {
        const repository = `${targets.imageRegistry}/rad/${asset.os}-${asset.arch}`;
        return {
          name: asset.name,
          repository,
          reference: `${repository}:${version}`,
          digest,
          immutableReference: `${repository}@${digest}`
        };
      })
    },
    controllerLock: {
      releaseSourceCommit: sourceSha,
      deploymentEngine: { signedTag: plan.version, sourceCommit: deSha, digest }
    }
  };
}

test("RC, final and patch verify the same mandatory output set", () => {
  for (const releaseType of ["rc", "final", "patch"]) {
    const report = verifyReleaseManifest(fixture(releaseType));
    assert.deepEqual(report.checks, {
      plan: "verified",
      assets: "verified",
      metadata: "verified",
      images: "verified",
      helm: "verified",
      external: "verified",
      installation: "pending"
    });
    assert.equal(
      report.outputs.some((entry) => entry.status === "failed"),
      false
    );
  }
});

test("a unified plan must name the Deployment Engine commit that was locked", () => {
  const input = fixture("final");
  input.plan.releaseContractVersion = 2;
  input.plan.siblingRepositories.push({
    name: "deployment-engine",
    repository: "radius-project/deployment-engine",
    sourceRef: "release/0.61",
    sourceCommit: deSha
  });
  assert.equal(verifyReleaseManifest(input).checks.external, "verified");
  input.plan.siblingRepositories.at(-1).sourceCommit = sourceSha;
  const report = verifyReleaseManifest(input);
  assert.equal(report.checks.external, "failed");
  assert.equal(
    report.outputs.find(
      (entry) => entry.name === "Deployment Engine planned commit"
    ).status,
    "failed"
  );
});

test("the additive changelog policy preserves the schema-v2 publication contract", () => {
  const input = fixture("rc");
  const legacy = verifyReleaseManifest(input);
  input.plan.changelogPolicy = "stable-only";
  const current = verifyReleaseManifest(input);
  assert.deepEqual(current.checks, legacy.checks);
  assert.deepEqual(current.outputs, legacy.outputs);
  assert.notEqual(current.planSha256, legacy.planSha256);
});

test("reports expected and observed mismatches without weakening other checks", () => {
  for (const [name, mutate, check] of [
    [
      "digest",
      (input) => {
        input.imageLocks[0].digest = `sha256:${"d".repeat(64)}`;
      },
      "images"
    ],
    [
      "missing asset",
      (input) => {
        input.observed.cli.assets.pop();
      },
      "assets"
    ],
    [
      "binary source",
      (input) => {
        input.observed.cli.assets[0].build.linkerMetadata.commit = parentSha;
      },
      "metadata"
    ],
    [
      "Go version",
      (input) => {
        input.observed.cli.assets[0].build.goVersion = "go1.1";
      },
      "metadata"
    ],
    [
      "missing platform",
      (input) => {
        input.observed.images[0].platforms.pop();
      },
      "images"
    ],
    [
      "chart alias",
      (input) => {
        input.observed.helm.renderedImages.pop();
      },
      "helm"
    ],
    [
      "sibling source",
      (input) => {
        input.observed.downstream.repositories[0].commit = parentSha;
      },
      "external"
    ],
    [
      "missing Bicep",
      (input) => {
        input.observed.downstream.ociArtifacts.pop();
      },
      "external"
    ],
    [
      "controller lock",
      (input) => {
        input.controllerLock.releaseSourceCommit = parentSha;
      },
      "external"
    ],
    [
      "unapproved parent",
      (input) => {
        input.parentSha = sourceSha;
      },
      "plan"
    ],
    [
      "notes",
      (input) => {
        input.observed.release.notes.matchesSource = false;
      },
      "assets"
    ],
    [
      "supported version",
      (input) => {
        input.versions.supported = [];
      },
      "plan"
    ],
    [
      "duplicate version",
      (input) => {
        input.versions.supported.push(input.versions.supported[0]);
      },
      "plan"
    ],
    [
      "missing SBOM",
      (input) => {
        input.observed.cli.sboms.pop();
      },
      "assets"
    ],
    [
      "image lock repository",
      (input) => {
        input.imageLocks[0].immutableReference = `${targets.imageRegistry}/other@${digest}`;
      },
      "images"
    ],
    [
      "external image source lock",
      (input) => {
        input.imageLocks.find((image) => image.name === "dashboard").sourceSha =
          sourceSha;
      },
      "images"
    ],
    [
      "Bicep channel reference",
      (input) => {
        input.observed.downstream.ociArtifacts[0].reference = `${targets.ociArtifacts[0].repository}:0.61`;
      },
      "external"
    ],
    [
      "Bicep source annotation",
      (input) => {
        input.observed.downstream.ociArtifacts[0].manifest.annotations[
          "org.opencontainers.image.revision"
        ] = parentSha;
      },
      "external"
    ],
    [
      "CLI OCI lock repository",
      (input) => {
        input.cliLock.artifacts[0].immutableReference = `${targets.imageRegistry}/other@${digest}`;
      },
      "images"
    ]
  ]) {
    for (const buildFixture of [fixture, ghcrFixture]) {
      for (const releaseType of ["rc", "final", "patch"]) {
        const input = buildFixture(releaseType);
        mutate(input);
        const report = verifyReleaseManifest(input);
        const context = `${buildFixture.name} ${releaseType}: ${name}`;
        assert.equal(report.checks[check], "failed", context);
        const failure = report.outputs.find(
          (entry) => entry.status === "failed"
        );
        assert.ok(failure, context);
        assert.notDeepEqual(failure.expected, failure.observed, context);
        assert.equal(report.checks.installation, "pending");
      }
    }
  }
});

test("stable gates require immutable chart references while preserving CLI channel metadata", () => {
  for (const releaseType of ["final", "patch"]) {
    const input = fixture(releaseType);
    for (const reference of input.observed.helm.renderedImages) {
      const changed = structuredClone(input);
      changed.observed.helm.renderedImages =
        changed.observed.helm.renderedImages.map((image) =>
          image === reference ? image.replace(/:[^:]+$/, ":0.61") : image
        );
      const report = verifyReleaseManifest(changed);
      assert.equal(report.checks.helm, "failed", reference);
      assert.equal(report.checks.metadata, "verified");
      assert.equal(report.checks.external, "verified");
    }
  }
});

test("approval waits cannot replace verified digests or bypass installation", () => {
  const approved = verifyReleaseManifest(fixture());
  assert.throws(
    () => recheckPublication(verifyReleaseManifest(fixture()), approved),
    /manifest/
  );
  approved.checks.installation = "verified";
  const report = verifyReleaseManifest(fixture());
  recheckPublication(report, approved);
  assert.equal(report.checks.installation, "verified");
  const changed = fixture();
  changed.observed.helm.descriptor.digest = `sha256:${"d".repeat(64)}`;
  const changedReport = verifyReleaseManifest(changed);
  assert.throws(
    () => recheckPublication(changedReport, approved),
    /changed after installation/
  );
  const changedSbom = fixture();
  changedSbom.observed.cli.sboms[0].sha256 = "d".repeat(64);
  assert.throws(
    () => recheckPublication(verifyReleaseManifest(changedSbom), approved),
    /changed after installation/
  );
  const changedLock = fixture();
  changedLock.cliLock.artifacts[0].digest = `sha256:${"d".repeat(64)}`;
  assert.throws(
    () => recheckPublication(verifyReleaseManifest(changedLock), approved),
    /changed after installation/
  );
  const movedImageLock = fixture();
  movedImageLock.imageLocks[0].immutableReference = `${targets.imageRegistry}/other@${digest}`;
  assert.throws(
    () => recheckPublication(verifyReleaseManifest(movedImageLock), approved),
    /changed after installation/
  );
  const changedImageLock = fixture();
  changedImageLock.imageLocks[0].sourceSha = parentSha;
  assert.throws(
    () => recheckPublication(verifyReleaseManifest(changedImageLock), approved),
    /changed after installation/
  );
});

function ghcrFixture(releaseType = "final") {
  const input = fixture(releaseType);
  input.targets = {
    ...structuredClone(targets),
    bicepExtensionsContract: "ghcr-v1",
    ociArtifacts: structuredClone(bicepExtensionTargets)
  };
  input.plan.expectedOutputs = input.targets;
  const artifacts = plannedBicepExtensions(input.plan, sourceSha).map(
    (entry) => ({
      ...entry,
      digest,
      generation: {
        workflow: ".github/workflows/build-release.yaml",
        runId: 123,
        runAttempt: 1,
        artifactId: 456,
        artifactDigest: `sha256:${"e".repeat(64)}`
      }
    })
  );
  input.observed.downstream.bicepExtensionLock = {
    schemaVersion: 1,
    version: input.plan.version,
    releaseSourceCommit: sourceSha,
    artifacts
  };
  input.observed.downstream.ociArtifacts = artifacts.map((artifact) => ({
    name: artifact.name,
    reference: artifact.reference,
    descriptor: { digest: artifact.digest },
    manifest: {
      schemaVersion: 2,
      mediaType: "application/vnd.oci.image.manifest.v1+json",
      artifactType: "application/vnd.ms.bicep.provider.artifact",
      config: {
        mediaType: "application/vnd.ms.bicep.provider.config.v1+json",
        digest,
        size: 2
      },
      layers: [
        {
          mediaType: "application/vnd.ms.bicep.provider.layer.v1.tar+gzip",
          digest,
          size: 20
        }
      ],
      annotations: {
        "bicep.serialization.format": "v1",
        "org.opencontainers.image.source": `https://github.com/${artifact.source.repository}`,
        "org.opencontainers.image.revision": artifact.source.commit,
        "org.opencontainers.image.version": artifact.version
      }
    }
  }));
  return input;
}

test("approved GHCR contract verifies full RC, final and patch pairs", () => {
  assert.equal(usesGhcrBicepExtensions(targets), false);
  for (const type of ["rc", "final", "patch"]) {
    const input = ghcrFixture(type);
    const report = verifyReleaseManifest(input);
    assert.equal(
      report.outputs.some((entry) => entry.status === "failed"),
      false
    );
    assert.equal(report.checks.external, "verified");
    const approved = structuredClone(report);
    approved.checks.installation = "verified";
    recheckPublication(report, approved);
    input.observed.downstream.bicepExtensionLock.artifacts[0].generation
      .runId++;
    assert.throws(
      () => recheckPublication(verifyReleaseManifest(input), approved),
      /changed after installation/
    );
  }
});

test("GHCR contract rejects incomplete, substituted or unapproved evidence", () => {
  const mutations = {
    "missing selector": (input) => {
      delete input.plan.expectedOutputs.bicepExtensionsContract;
    },
    "unknown selector": (input) => {
      input.plan.expectedOutputs.bicepExtensionsContract = "ghcr-v2";
    },
    "null selector": (input) => {
      input.plan.expectedOutputs.bicepExtensionsContract = null;
    },
    "empty selector": (input) => {
      input.plan.expectedOutputs.bicepExtensionsContract = "";
    },
    "wrong target repository": (input) => {
      input.targets.ociArtifacts[0].repository += "-other";
    },
    "missing lock": (input) => {
      delete input.observed.downstream.bicepExtensionLock;
    },
    "unsupported lock": (_input, lock) => {
      lock.schemaVersion++;
    },
    "wrong release": (_input, lock) => {
      lock.version = "v0.60.0";
    },
    "wrong Radius release SHA": (_input, lock) => {
      lock.releaseSourceCommit = parentSha;
    },
    "missing output": (_input, lock) => {
      lock.artifacts.pop();
    },
    "duplicate output": (_input, lock) => {
      lock.artifacts[1] = structuredClone(lock.artifacts[0]);
    },
    "swapped sources": (_input, lock) => {
      lock.artifacts[1].source = lock.artifacts[0].source;
    },
    "wrong AWS source": (_input, lock) => {
      lock.artifacts[0].source.commit = sourceSha;
    },
    "wrong Radius source": (_input, lock) => {
      lock.artifacts[1].source.commit = parentSha;
    },
    "wrong source repo": (_input, lock) => {
      lock.artifacts[0].source.repository = "fork/bicep-types-aws";
    },
    "missing frozen source": (input) => {
      input.plan.siblingRepositories.pop();
    },
    "leading zero version": (input) => {
      input.plan.version = "v00.61.0";
    },
    "version mismatch": (_input, lock) => {
      lock.artifacts[0].version = "0.60.0";
    },
    "channel reference": (_input, lock) => {
      lock.artifacts[0].reference =
        "ghcr.io/radius-project/bicep-types-aws:0.61";
    },
    "ACR reference": (_input, lock) => {
      lock.artifacts[0].reference = "biceptypes.azurecr.io/aws:0.61.0";
    },
    "missing digest": (_input, lock) => {
      delete lock.artifacts[0].digest;
    },
    "missing provenance": (_input, lock) => {
      delete lock.artifacts[0].generation;
    },
    "missing snapshot": (_input, lock) => {
      delete lock.artifacts[0].generation.artifactDigest;
    },
    "invalid run": (_input, lock) => {
      lock.artifacts[0].generation.runId = 0;
    },
    "invalid attempt": (_input, lock) => {
      lock.artifacts[0].generation.runAttempt = "1";
    },
    "invalid artifact": (_input, lock) => {
      lock.artifacts[0].generation.artifactId = -1;
    },
    "invalid workflow": (_input, lock) => {
      lock.artifacts[0].generation.workflow = "../../script";
    },
    "missing observed output": (_input, _lock, observed) => {
      observed.pop();
    },
    "wrong observed digest": (_input, _lock, observed) => {
      observed[0].descriptor.digest = `sha256:${"f".repeat(64)}`;
    },
    "wrong observed reference": (_input, _lock, observed) => {
      observed[0].reference += "-other";
    },
    "wrong media type": (_input, _lock, observed) => {
      observed[0].manifest.artifactType = "other";
    },
    "executable layer": (_input, _lock, observed) => {
      observed[0].manifest.layers.push(observed[0].manifest.layers[0]);
    },
    "foreign blob": (_input, _lock, observed) => {
      observed[0].manifest.config.urls = ["https://example.com"];
    },
    "wrong source annotation": (_input, _lock, observed) => {
      observed[0].manifest.annotations["org.opencontainers.image.revision"] =
        parentSha;
    },
    "wrong version annotation": (_input, _lock, observed) => {
      observed[0].manifest.annotations["org.opencontainers.image.version"] =
        "0.60.0";
    }
  };
  for (const [name, mutate] of Object.entries(mutations)) {
    for (const type of ["rc", "final", "patch"]) {
      const input = ghcrFixture(type);
      mutate(
        input,
        input.observed.downstream.bicepExtensionLock,
        input.observed.downstream.ociArtifacts
      );
      assert.equal(
        verifyReleaseManifest(input).checks.external,
        "failed",
        `${type}: ${name}`
      );
    }
  }
});
test("the manifest command verifies files and rejects a changed approved snapshot", async () => {
  const directory = await mkdtemp(path.join(os.tmpdir(), "release-manifest-"));
  try {
    const input = fixture();
    await mkdir(path.join(directory, "assets"));
    const document = JSON.stringify({
      spdxVersion: "SPDX-2.3",
      SPDXID: "SPDXRef-DOCUMENT",
      name: "radius",
      dataLicense: "CC0-1.0",
      documentNamespace: "https://example.test/sbom",
      creationInfo: {
        created: "2026-09-09T00:00:00Z",
        creators: ["Tool: syft-1.51.0"]
      },
      packages: [
        {
          SPDXID: "SPDXRef-Package-radius",
          name: "radius",
          downloadLocation: "NOASSERTION"
        }
      ],
      relationships: []
    });
    for (const sbom of input.observed.cli.sboms) {
      sbom.sha256 = createHash("sha256").update(document).digest("hex");
      await writeFile(path.join(directory, "assets", sbom.name), document);
    }
    const files = {
      "plan.json": input.plan,
      "targets.json": input.targets,
      "versions.json": input.versions,
      "observed.json": input.observed,
      "release-image-digests.json": input.imageLocks,
      "release-cli-oci.json": input.cliLock,
      "controller-lock.json": input.controllerLock,
      "context.json": {
        sourceSha,
        parentSha,
        goVersion: input.goVersion,
        terraformVersion: input.terraformVersion
      }
    };
    for (const [name, data] of Object.entries(files))
      await writeFile(path.join(directory, name), JSON.stringify(data));
    const script = fileURLToPath(
      new URL("./verify-release-manifest.mjs", import.meta.url)
    );
    const execute = (mode, ...planFiles) =>
      spawnSync(process.execPath, [script, directory, mode, ...planFiles], {
        encoding: "utf8",
        env: {
          ...process.env,
          RELEASE_VERIFY_APPROVED_MANIFEST: path.join(
            directory,
            "approved.json"
          )
        }
      });
    let result = execute("verify");
    assert.equal(result.status, 0, result.stderr);
    const report = JSON.parse(
      await readFile(path.join(directory, "release-manifest.json"), "utf8")
    );
    assert.equal(report.checks.installation, "pending");
    report.checks.installation = "verified";
    await writeFile(
      path.join(directory, "approved.json"),
      JSON.stringify(report)
    );
    result = execute("recheck");
    assert.equal(result.status, 0, result.stderr);
    // Both passes must read the effective input, not a stale plan in the
    // verification evidence (which still records the approved AWS base).
    const effective = path.join(directory, "effective.json");
    const basePlan = structuredClone(input.plan);
    basePlan.siblingRepositories.find(
      (s) => s.name === "bicep-types-aws"
    ).sourceCommit = parentSha;
    await writeFile(
      path.join(directory, "plan.json"),
      JSON.stringify(basePlan)
    );
    await writeFile(effective, JSON.stringify(input.plan));
    assert.match(execute("verify").stderr, /bicep-types-aws tag commit/);
    for (const mode of ["verify", "recheck"]) {
      result = execute(mode, effective);
      assert.equal(result.status, 0, result.stderr);
    }
    await writeFile(
      path.join(directory, "plan.json"),
      JSON.stringify(input.plan)
    );
    const replacedLock = structuredClone(input.cliLock);
    replacedLock.artifacts[0].digest = `sha256:${"d".repeat(64)}`;
    replacedLock.artifacts[0].immutableReference = `${replacedLock.artifacts[0].repository}@${replacedLock.artifacts[0].digest}`;
    await writeFile(
      path.join(directory, "release-cli-oci.json"),
      JSON.stringify(replacedLock)
    );
    result = execute("recheck");
    assert.equal(result.status, 1);
    assert.match(result.stderr, /changed after installation/);
    await writeFile(
      path.join(directory, "release-cli-oci.json"),
      JSON.stringify(input.cliLock)
    );
    input.observed.helm.descriptor.digest = `sha256:${"d".repeat(64)}`;
    await writeFile(
      path.join(directory, "observed.json"),
      JSON.stringify(input.observed)
    );
    result = execute("recheck");
    assert.equal(result.status, 1);
    assert.match(result.stderr, /changed after installation/);
  } finally {
    await rm(directory, { recursive: true, force: true });
  }
});

for (const script of [
  "verify-release-manifest.mjs",
  "release-bicep-extensions.mjs",
  "aws-pin-plan.mjs"
]) {
  test(`${script} runs when reached through a symlinked directory`, (t) => {
    const root = mkdtempSync(
      path.join(os.tmpdir(), "verify-release-manifest-link-")
    );
    t.after(() => rmSync(root, { recursive: true, force: true }));
    const link = path.join(root, "scripts");
    symlinkSync(path.dirname(fileURLToPath(import.meta.url)), link, "dir");
    const result = spawnSync(process.execPath, [path.join(link, script)], {
      env: process.env,
      encoding: "utf8"
    });
    assert.notEqual(
      result.status,
      0,
      "the script did not run its main function"
    );
    assert.match(result.stderr, /\S/);
  });
}

// The entry file can disappear after Node loads it, for example when a temp
// checkout is cleaned up. A script run directly must still run its main
// function, and a script imported from a removed wrapper must not.
const entryScripts = {
  "aws-pin-plan.mjs": /Expected capture/,
  "azure-oidc-login.mjs": /AZURE_CLIENT_ID is required/,
  "release-bicep-extensions.mjs": /ERR_INVALID_ARG_TYPE/,
  "validate-conventional-commits.mjs": /usage: validate-conventional-commits/,
  "verify-release-manifest.mjs": /ERR_INVALID_ARG_TYPE/
};

for (const [script, mainError] of Object.entries(entryScripts)) {
  test(`${script} runs when its entry file is removed after it loads`, (t) => {
    const root = mkdtempSync(
      path.join(os.tmpdir(), "verify-release-manifest-entry-")
    );
    t.after(() => rmSync(root, { recursive: true, force: true }));
    // Copy the scripts so the hook removes a copy, and the script's own imports
    // still resolve.
    const scripts = path.join(root, "scripts");
    cpSync(path.dirname(fileURLToPath(import.meta.url)), scripts, {
      recursive: true
    });
    const entry = path.join(scripts, script);
    const hook = path.join(root, "remove-entry.mjs");
    writeFileSync(
      hook,
      `import { unlinkSync } from "node:fs";
import { registerHooks } from "node:module";
import { fileURLToPath } from "node:url";
registerHooks({
  load(url, context, nextLoad) {
    const result = nextLoad(url, context);
    if (url === ${JSON.stringify(pathToFileURL(realpathSync(entry)).href)}) {
      unlinkSync(fileURLToPath(url));
    }
    return result;
  }
});
`
    );
    const result = spawnSync(
      process.execPath,
      ["--import", pathToFileURL(hook).href, entry],
      { env: process.env, encoding: "utf8" }
    );
    assert.equal(existsSync(entry), false, "the hook did not remove the entry");
    assert.notEqual(
      result.status,
      0,
      "the script did not run its main function"
    );
    assert.match(result.stderr, mainError);
  });

  test(`${script} can be imported after the entry file is removed`, (t) => {
    const root = mkdtempSync(
      path.join(os.tmpdir(), "verify-release-manifest-entry-")
    );
    t.after(() => rmSync(root, { recursive: true, force: true }));
    const entry = path.join(root, "entry.mjs");
    const target = pathToFileURL(
      path.join(path.dirname(fileURLToPath(import.meta.url)), script)
    ).href;
    writeFileSync(
      entry,
      `import { unlinkSync } from "node:fs";
unlinkSync(process.argv[1]);
await import(${JSON.stringify(target)});
console.log("imported");
`
    );
    const result = spawnSync(process.execPath, [entry], {
      env: process.env,
      encoding: "utf8"
    });
    assert.equal(existsSync(entry), false, "the wrapper was not removed");
    assert.equal(result.status, 0, result.stderr);
    assert.equal(result.stdout, "imported\n");
  });
}
