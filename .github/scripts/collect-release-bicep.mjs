// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { lstat, mkdir, readFile, readdir, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { tool } from "./bicep-types.mjs";
import { waitForWrittenState } from "./release-reconciliation.mjs";
import {
  plannedBicepExtensions,
  usesGhcrBicepExtensions,
  validateBicepExtensionRecord,
  verifyBicepExtensionOutput
} from "./release-bicep-extensions.mjs";

// Proposed A1 protocol. Its implementation and deployment are a merge gate.
export const awsWorkflow = ".github/workflows/publish-release-bicep.yaml";
export const awsCaptureJob = "Capture versioned AWS Bicep types";
export const evidencePath = ".github/release-state/bicep-extensions.json";
export const requestPath = ".github/release-state/aws-bicep-request.json";
export const awsEvent = "aws-bicep-release";
export const releaseAppSlug = "radius-release";
const releaseBotId = 294554884;
const aws = { owner: "radius-project", repo: "bicep-types-aws" };
const radius = { owner: "radius-project", repo: "radius" };
const digestPattern = /^sha256:[a-f0-9]{64}$/;
const positive = (n) => Number.isSafeInteger(n) && n > 0;
const hash = (bytes) =>
  `sha256:${createHash("sha256").update(bytes).digest("hex")}`;
const save = (file, value) =>
  writeFile(file, JSON.stringify(value, null, 2) + "\n");
const load = async (file) => JSON.parse(await readFile(file, "utf8"));
const request = () => ({ signal: AbortSignal.timeout(20_000) });

export async function observeExtension(record, run = tool) {
  const descriptor = JSON.parse(
    await run(["oras", "manifest", "fetch", "--descriptor", record.reference])
  );
  assert.equal(
    descriptor.digest,
    record.digest,
    "Bicep full-version tag changed"
  );
  const bytes = await run([
    "oras",
    "manifest",
    "fetch",
    `${record.reference.slice(0, record.reference.lastIndexOf(":"))}@${record.digest}`
  ]);
  assert.equal(hash(bytes), record.digest, "Bicep manifest bytes changed");
  const observed = {
    name: record.name,
    reference: record.reference,
    descriptor,
    manifest: JSON.parse(bytes)
  };
  verifyBicepExtensionOutput(record, observed);
  return observed;
}

async function validateAncestry(github, commit, head, ref) {
  assert.match(commit, /^[a-f0-9]{40}$/);
  const { data: comparison } = await github.rest.repos.compareCommits({
    ...aws,
    base: commit,
    head,
    request: request()
  });
  assert.ok(
    ["identical", "ahead"].includes(comparison.status),
    `AWS source or controller is not an ancestor of ${ref}`
  );
}

async function mainCommit(github) {
  const { data } = await github.rest.repos.getCommit({
    ...aws,
    ref: "refs/heads/main",
    request: request()
  });
  assert.match(data.sha, /^[a-f0-9]{40}$/);
  return data.sha;
}

async function validatePlannedSource(github, plan, expected) {
  const sibling = plan.siblingRepositories.find(
    (entry) => entry.repository === expected.source.repository
  );
  const channel = plan.version.slice(1).split(".").slice(0, 2).join(".");
  assert.equal(
    plan.channel,
    channel,
    "AWS source channel differs from release version"
  );
  assert.ok(
    sibling.sourceRef === "main" || sibling.sourceRef === `release/${channel}`,
    "Invalid approved AWS sourceRef"
  );
  const { data: branch } = await github.rest.repos.getCommit({
    ...aws,
    ref: `refs/heads/${sibling.sourceRef}`,
    request: request()
  });
  assert.match(branch.sha, /^[a-f0-9]{40}$/);
  await validateAncestry(
    github,
    expected.source.commit,
    branch.sha,
    sibling.sourceRef
  );
}

async function validateRun(github, run, expected, attempt, main) {
  assert.ok(positive(run.id) && positive(attempt));
  assert.equal(run.run_attempt, attempt);
  assert.equal(run.repository.full_name, expected.source.repository);
  assert.equal(run.head_repository.full_name, expected.source.repository);
  assert.equal(run.head_branch, "main");
  assert.equal(run.path, awsWorkflow);
  assert.equal(run.event, "repository_dispatch");
  await validateAncestry(github, run.head_sha, main, "main");
}

function validateArtifact(artifact, run, name, maxSize) {
  assert.ok(positive(artifact.id));
  assert.equal(artifact.name, name);
  assert.equal(
    artifact.expired,
    false,
    "AWS evidence expired; recover original evidence"
  );
  assert.ok(artifact.size_in_bytes > 0 && artifact.size_in_bytes <= maxSize);
  assert.match(artifact.digest, digestPattern);
  assert.equal(artifact.workflow_run.id, run.id);
  assert.equal(artifact.workflow_run.head_sha, run.head_sha);
  assert.equal(artifact.workflow_run.head_branch, run.head_branch);
}

export async function selectAwsPublication(
  github,
  plan,
  sourceSha,
  {
    dispatch,
    now = Date.now,
    log = console.info,
    sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms))
  } = {}
) {
  const expected = plannedBicepExtensions(plan, sourceSha)[0];
  const { data: tag } = await github.rest.repos.getCommit({
    ...aws,
    ref: `refs/tags/${plan.version}`,
    request: request()
  });
  assert.equal(
    tag.sha,
    expected.source.commit,
    "AWS tag differs from frozen source"
  );
  await validatePlannedSource(github, plan, expected);
  let deadline = now() + 10 * 60_000;
  let discovered;
  let timeoutMessage =
    "AWS discovery budget exhausted; dispatch acceptance may be unknown. Inspect AWS runs and reconcile manually; never clear the request marker to retry";
  const checkDeadline = () => assert.ok(now() < deadline, timeoutMessage);
  let firstDiscovery = true;
  while (true) {
    checkDeadline();
    const runs = await github.paginate(
      github.rest.actions.listWorkflowRuns,
      {
        ...aws,
        workflow_id: awsWorkflow.split("/").at(-1),
        per_page: 100,
        request: request()
      },
      (response) => {
        checkDeadline();
        return response.data;
      }
    );
    const matching = runs.filter(
      (run) =>
        run.event === "repository_dispatch" &&
        run.display_title ===
          `Publish AWS ${plan.version} at ${expected.source.commit}`
    );
    const main = await mainCommit(github);
    for (const run of matching)
      await validateRun(github, run, expected, run.run_attempt, main);
    checkDeadline();
    const attempts = matching.map(
      (run) => `${run.id}/${run.run_attempt}/${run.head_sha}`
    );
    if (discovered) {
      const missing = new Set(discovered);
      assert.ok(
        attempts.every((attempt) => missing.delete(attempt)),
        "AWS publishing runs changed while waiting; reconcile original evidence before resuming"
      );
      if (missing.size) {
        timeoutMessage = `Timed out confirming AWS publishing attempts (${[...missing].join(", ")}); inspect the runs and resume without redispatch`;
        await sleep(10_000);
        continue;
      }
    }
    const successful = matching.filter(
      (run) => run.status === "completed" && run.conclusion === "success"
    );
    if (matching.every((run) => run.status === "completed"))
      assert.ok(
        successful.length <= 1,
        "Ambiguous AWS publishing runs; reconcile original evidence before resuming"
      );
    if (
      successful.length &&
      matching.every((run) => run.status === "completed")
    ) {
      const run = successful[0];
      const artifacts = await github.paginate(
        github.rest.actions.listWorkflowRunArtifacts,
        {
          ...aws,
          run_id: run.id,
          per_page: 100,
          request: request()
        }
      );
      const name = `aws-bicep-extension-${run.id}-${run.run_attempt}`;
      const matches = artifacts.filter((artifact) => artifact.name === name);
      assert.equal(
        matches.length,
        1,
        "Missing or ambiguous successful AWS record"
      );
      validateArtifact(matches[0], run, name, 1024 * 1024);
      const created = Date.parse(matches[0].created_at);
      const jobs = await github.paginate(
        github.rest.actions.listJobsForWorkflowRunAttempt,
        {
          ...aws,
          run_id: run.id,
          attempt_number: run.run_attempt,
          per_page: 100,
          request: request()
        }
      );
      const publishers = jobs.filter(
        (job) => job.name === "Publish full AWS Bicep version"
      );
      assert.equal(
        publishers.length,
        1,
        "Missing or ambiguous AWS publisher job"
      );
      assert.equal(publishers[0].status, "completed");
      assert.equal(publishers[0].conclusion, "success");
      const uploads = publishers[0].steps?.filter(
        (step) => step.name === "Retain the single R3 record"
      );
      assert.equal(
        uploads?.length,
        1,
        "Missing or ambiguous AWS record upload step"
      );
      assert.equal(uploads[0].status, "completed");
      assert.equal(uploads[0].conclusion, "success");
      assert.ok(
        created >= Date.parse(uploads[0].started_at) &&
          created <= Date.parse(uploads[0].completed_at),
        "AWS record was not uploaded during its successful publisher upload step"
      );
      return {
        workflow: awsWorkflow,
        runId: run.id,
        runAttempt: run.run_attempt,
        artifactId: matches[0].id,
        artifactDigest: matches[0].digest
      };
    }
    if (matching.length && matching.every((run) => run.status === "completed"))
      throw new Error(
        "AWS publishing failed; recover the original capture in the source-owned producer"
      );
    if (matching.length) {
      if (!discovered) {
        discovered = attempts;
        deadline = now() + 35 * 60_000;
      }
      for (const candidate of matching.filter(
        (run) => run.status !== "completed"
      )) {
        const url = `https://github.com/${expected.source.repository}/actions/runs/${candidate.id}/attempts/${candidate.run_attempt}`;
        let run = candidate;
        let lastStatus;
        while (run.status !== "completed") {
          if (run.status !== lastStatus) {
            const approval =
              run.status === "waiting" ?
                "; check pending environment approvals"
              : "";
            log(`AWS publisher ${url}: ${run.status}${approval}`);
            lastStatus = run.status;
          }
          timeoutMessage = `Timed out waiting for AWS publisher ${url} (${run.status}); inspect the run and resume without redispatch`;
          await sleep(30_000);
          checkDeadline();
          ({ data: run } = await github.rest.actions.getWorkflowRunAttempt({
            ...aws,
            run_id: candidate.id,
            attempt_number: candidate.run_attempt,
            request: request()
          }));
          assert.equal(run.id, candidate.id);
          assert.equal(run.run_attempt, candidate.run_attempt);
          assert.equal(run.head_sha, candidate.head_sha);
        }
        log(`AWS publisher ${url}: completed (${run.conclusion})`);
      }
      // Re-scan before accepting evidence: another matching run may have appeared.
      continue;
    }
    if (firstDiscovery && dispatch) await dispatch();
    firstDiscovery = false;
    checkDeadline();
    await sleep(10_000);
  }
}

export async function authenticateAwsGeneration(
  github,
  plan,
  sourceSha,
  record
) {
  const expected = plannedBicepExtensions(plan, sourceSha)[0];
  validateBicepExtensionRecord(expected, record);
  const generation = record.generation;
  assert.equal(generation.workflow, awsWorkflow);
  const { data: run } = await github.rest.actions.getWorkflowRunAttempt({
    ...aws,
    run_id: generation.runId,
    attempt_number: generation.runAttempt,
    request: request()
  });
  assert.equal(run.id, generation.runId, "AWS generation run ID mismatch");
  const main = await mainCommit(github);
  await validateRun(github, run, expected, generation.runAttempt, main);
  await validatePlannedSource(github, plan, expected);
  const { data: tag } = await github.rest.repos.getCommit({
    ...aws,
    ref: `refs/tags/${plan.version}`,
    request: request()
  });
  assert.equal(
    tag.sha,
    expected.source.commit,
    "AWS tag differs from frozen source"
  );
  const { data: artifact } = await github.rest.actions.getArtifact({
    ...aws,
    artifact_id: generation.artifactId,
    request: request()
  });
  assert.equal(artifact.id, generation.artifactId, "AWS snapshot ID mismatch");
  validateArtifact(
    artifact,
    run,
    `bicep-types-aws-${run.id}.tar`,
    64 * 1024 * 1024
  );
  assert.equal(artifact.digest, generation.artifactDigest);
  const jobs = await github.paginate(
    github.rest.actions.listJobsForWorkflowRunAttempt,
    {
      ...aws,
      run_id: generation.runId,
      attempt_number: generation.runAttempt,
      per_page: 100,
      request: request()
    }
  );
  const captures = jobs.filter(
    (job) =>
      job.name === awsCaptureJob || job.name.endsWith(` / ${awsCaptureJob}`)
  );
  assert.equal(captures.length, 1, "Missing or ambiguous AWS capture job");
  assert.equal(captures[0].status, "completed");
  assert.equal(captures[0].conclusion, "success");
  const created = Date.parse(artifact.created_at);
  assert.ok(
    created >= Date.parse(captures[0].started_at) &&
      created <= Date.parse(captures[0].completed_at),
    "AWS snapshot capture attempt mismatch"
  );
  return run;
}

export async function authenticateAwsSnapshot(
  github,
  plan,
  sourceSha,
  record,
  file,
  run = tool
) {
  const stat = await lstat(file);
  assert.ok(stat.isFile() && stat.size <= 64 * 1024 * 1024);
  assert.equal(
    hash(await readFile(file)),
    record.generation.artifactDigest,
    "Downloaded AWS snapshot digest differs from original generation"
  );
  const generation = await authenticateAwsGeneration(
    github,
    plan,
    sourceSha,
    record
  );
  const metadata = JSON.parse(await run(["tar", "-xOf", file, "source.json"]));
  assert.deepEqual(Object.keys(metadata).sort(), ["manifestDigest", "source"]);
  assert.match(metadata.manifestDigest, digestPattern);
  assert.deepEqual(
    metadata.source,
    {
      repository: record.source.repository,
      ref: `refs/tags/${plan.version}`,
      commit: record.source.commit,
      workflow: awsWorkflow,
      runId: record.generation.runId,
      generationAttempt: record.generation.runAttempt,
      controller: {
        repository: record.source.repository,
        ref: "refs/heads/main",
        commit: generation.head_sha
      }
    },
    "AWS snapshot source/controller differs from the original generation"
  );
}

export function validateAwsEvidence(plan, sourceSha, evidence) {
  const expected = plannedBicepExtensions(plan, sourceSha)[0];
  assert.deepEqual(
    Object.keys(evidence).sort(),
    [
      "schemaVersion",
      "version",
      "releaseSourceCommit",
      "artifact",
      "publishing"
    ].sort()
  );
  assert.equal(evidence.schemaVersion, 1);
  assert.equal(evidence.version, plan.version);
  assert.equal(evidence.releaseSourceCommit, sourceSha);
  validateBicepExtensionRecord(expected, evidence.artifact);
  assert.equal(evidence.artifact.generation.workflow, awsWorkflow);
  assert.equal(evidence.publishing.workflow, awsWorkflow);
  for (const key of ["runId", "runAttempt", "artifactId"])
    assert.ok(positive(evidence.publishing[key]));
  assert.match(evidence.publishing.artifactDigest, digestPattern);
}

export async function readAwsEvidence(github, plan, sourceSha) {
  plannedBicepExtensions(plan, sourceSha);
  const branch = `automation/bicep-release-state-${plan.version.slice(1)}`;
  const evidence = await readState(github, sourceSha, branch, evidencePath);
  if (evidence) validateAwsEvidence(plan, sourceSha, evidence);
  return evidence;
}

async function readState(github, sourceSha, branch, path) {
  let ref;
  try {
    ({ data: ref } = await github.rest.git.getRef({
      ...radius,
      ref: `heads/${branch}`,
      request: request()
    }));
  } catch (error) {
    if (error.status === 404) return undefined;
    throw error;
  }
  const { data: commit } = await github.rest.repos.getCommit({
    ...radius,
    ref: ref.object.sha,
    request: request()
  });
  assert.deepEqual(
    commit.parents.map((parent) => parent.sha),
    [sourceSha],
    "Bicep evidence ref has unexpected history"
  );
  assert.ok(
    commit.commit?.verification?.verified === true &&
      commit.author?.type === "Bot",
    `Bicep state commit ${ref.object.sha} on ${branch} is not a GitHub-verified App commit`
  );
  assert.equal(
    commit.author.login,
    `${releaseAppSlug}[bot]`,
    "State commit was not authored by the release App"
  );
  assert.equal(
    commit.author.id,
    releaseBotId,
    "State commit release App ID mismatch"
  );
  assert.equal(
    commit.files?.length,
    1,
    "Bicep evidence commit changed unexpected files"
  );
  assert.equal(commit.files[0].filename, path);
  assert.equal(commit.files[0].status, "added");
  const { data: file } = await github.rest.repos.getContent({
    ...radius,
    path,
    ref: ref.object.sha,
    request: request()
  });
  assert.equal(file.type, "file");
  assert.equal(file.encoding, "base64");
  return JSON.parse(Buffer.from(file.content, "base64").toString("utf8"));
}

export async function requestAwsPublication(
  stateGithub,
  dispatchGithub,
  plan,
  sourceSha,
  { core = console, sleep } = {}
) {
  const expected = plannedBicepExtensions(plan, sourceSha)[0];
  const branch = `automation/aws-bicep-request-${plan.version.slice(1)}`;
  const marker = {
    schemaVersion: 1,
    releaseSourceCommit: sourceSha,
    repository: expected.source.repository,
    eventType: awsEvent,
    clientPayload: {
      version: plan.version,
      sourceCommit: expected.source.commit
    }
  };
  const read = () => readState(stateGithub, sourceSha, branch, requestPath);
  const existing = await read();
  if (existing) {
    assert.deepEqual(existing, marker, "Immutable AWS request conflicts");
    return;
  }
  const { data: source } = await stateGithub.rest.git.getCommit({
    ...radius,
    commit_sha: sourceSha,
    request: request()
  });
  const { data: tree } = await stateGithub.rest.git.createTree({
    ...radius,
    base_tree: source.tree.sha,
    tree: [
      {
        path: requestPath,
        mode: "100644",
        type: "blob",
        content: JSON.stringify(marker, null, 2) + "\n"
      }
    ],
    request: request()
  });
  const { data: commit } = await stateGithub.rest.git.createCommit({
    ...radius,
    message: `chore(release): record AWS Bicep request for ${plan.version}`,
    tree: tree.sha,
    parents: [sourceSha],
    request: request()
  });
  let createError;
  try {
    await stateGithub.rest.git.createRef({
      ...radius,
      ref: `refs/heads/${branch}`,
      sha: commit.sha,
      request: { ...request(), retries: 0 }
    });
  } catch (error) {
    createError = error;
  }
  // GitHub can briefly return 404 for a ref it has just created.
  const persisted = await waitForWrittenState(read, {
    core,
    sleep,
    cause: createError,
    failureError: createError,
    description: `AWS request marker on ${branch}`
  });
  if (createError) {
    assert.deepEqual(persisted, marker, "Concurrent AWS request conflicts");
    // Only the confirmed create winner may dispatch, even if this write landed.
    return;
  }
  assert.deepEqual(
    persisted,
    marker,
    "AWS request persistence readback failed"
  );
  try {
    await dispatchGithub.rest.repos.createDispatchEvent({
      ...aws,
      event_type: awsEvent,
      client_payload: marker.clientPayload,
      request: { ...request(), retries: 0 }
    });
  } catch (error) {
    throw new Error(
      `AWS dispatch did not return success; acceptance may be unknown. Retain ${branch} and reconcile AWS runs before manual recovery: ${error.message}`,
      { cause: error }
    );
  }
}

export async function persistAwsEvidence(
  github,
  plan,
  sourceSha,
  evidence,
  { core = console, sleep } = {}
) {
  validateAwsEvidence(plan, sourceSha, evidence);
  const existing = await readAwsEvidence(github, plan, sourceSha);
  if (existing) {
    assert.deepEqual(existing, evidence, "Immutable AWS evidence conflicts");
    return;
  }
  const { data: source } = await github.rest.git.getCommit({
    ...radius,
    commit_sha: sourceSha,
    request: request()
  });
  const { data: tree } = await github.rest.git.createTree({
    ...radius,
    base_tree: source.tree.sha,
    tree: [
      {
        path: evidencePath,
        mode: "100644",
        type: "blob",
        content: JSON.stringify(evidence, null, 2) + "\n"
      }
    ],
    request: request()
  });
  const { data: commit } = await github.rest.git.createCommit({
    ...radius,
    message: `chore(release): lock AWS Bicep evidence for ${plan.version}`,
    tree: tree.sha,
    parents: [sourceSha],
    request: request()
  });
  const branch = `automation/bicep-release-state-${plan.version.slice(1)}`;
  let createError;
  try {
    await github.rest.git.createRef({
      ...radius,
      ref: `refs/heads/${branch}`,
      sha: commit.sha,
      request: request()
    });
  } catch (error) {
    createError = error;
  }
  // GitHub can briefly return 404 for a ref it has just created.
  const persisted = await waitForWrittenState(
    () => readAwsEvidence(github, plan, sourceSha),
    {
      core,
      sleep,
      cause: createError,
      failureError: createError,
      description: `AWS evidence on ${branch}`
    }
  );
  assert.deepEqual(
    persisted,
    evidence,
    createError ?
      "Concurrent AWS evidence conflicts"
    : "AWS evidence persistence readback failed"
  );
}

export default async function collect({
  github,
  core,
  stateGithub,
  dispatchGithub
}) {
  const directory = core.getInput("directory", { required: true });
  const plan = await load(core.getInput("plan_file", { required: true }));
  const sourceSha = core.getInput("source_sha", { required: true });
  const ghcr = usesGhcrBicepExtensions(plan.expectedOutputs);
  core.setOutput("ghcr", String(ghcr));
  if (!ghcr) return;
  plannedBicepExtensions(plan, sourceSha);
  await mkdir(directory, { recursive: true });
  const operation = core.getInput("operation", { required: true });
  if (stateGithub || ["read", "persist"].includes(operation)) {
    assert.equal(
      core.getInput("release_app_slug"),
      releaseAppSlug,
      "Configured release App identity mismatch"
    );
  }
  if (operation === "read") {
    const evidence = await readAwsEvidence(github, plan, sourceSha);
    assert.ok(
      evidence || core.getInput("published") !== "true",
      "Published release is missing its trusted AWS evidence; do not dispatch or regenerate it"
    );
    core.setOutput("exists", String(Boolean(evidence)));
    if (evidence) {
      await observeExtension(evidence.artifact);
      await save(join(directory, "aws-evidence.json"), evidence);
    }
  } else if (operation === "select") {
    assert.ok(
      stateGithub && dispatchGithub,
      "AWS dispatch requires separate state and sibling clients"
    );
    const publishing = await selectAwsPublication(github, plan, sourceSha, {
      dispatch: () =>
        requestAwsPublication(stateGithub, dispatchGithub, plan, sourceSha, {
          core
        })
    });
    await save(join(directory, "publishing.json"), publishing);
    core.setOutput("run_id", publishing.runId);
    core.setOutput("artifact_id", publishing.artifactId);
  } else if (operation === "authenticate") {
    assert.deepEqual(
      await readdir(join(directory, "record")),
      ["aws-bicep-extension.json"],
      "AWS record artifact contains unexpected files"
    );
    const file = join(directory, "record/aws-bicep-extension.json");
    const stat = await lstat(file);
    assert.ok(stat.isFile() && stat.size <= 1024 * 1024);
    const artifact = await load(file);
    await authenticateAwsGeneration(github, plan, sourceSha, artifact);
    const evidence = {
      schemaVersion: 1,
      version: plan.version,
      releaseSourceCommit: sourceSha,
      artifact,
      publishing: await load(join(directory, "publishing.json"))
    };
    validateAwsEvidence(plan, sourceSha, evidence);
    await save(join(directory, "aws-evidence.json"), evidence);
    core.setOutput("generation_run_id", artifact.generation.runId);
    core.setOutput("generation_artifact_id", artifact.generation.artifactId);
  } else if (operation === "snapshot") {
    const evidence = await load(join(directory, "aws-evidence.json"));
    validateAwsEvidence(plan, sourceSha, evidence);
    const files = await readdir(join(directory, "snapshot"));
    assert.equal(files.length, 1, "Expected one raw AWS snapshot");
    const file = join(directory, "snapshot", files[0]);
    await authenticateAwsSnapshot(
      github,
      plan,
      sourceSha,
      evidence.artifact,
      file
    );
  } else if (operation === "persist") {
    const evidence = await load(join(directory, "aws-evidence.json"));
    validateAwsEvidence(plan, sourceSha, evidence);
    await observeExtension(evidence.artifact);
    await persistAwsEvidence(github, plan, sourceSha, evidence, { core });
  } else {
    throw new Error(`Unknown Bicep evidence operation: ${operation}`);
  }
}
