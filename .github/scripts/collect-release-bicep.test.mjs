// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createHash } from "node:crypto";
import test from "node:test";
import { tool } from "./bicep-types.mjs";
import collect, {
  authenticateAwsGeneration,
  authenticateAwsSnapshot,
  awsCaptureJob,
  awsWorkflow,
  evidencePath,
  requestPath,
  requestAwsPublication,
  persistAwsEvidence,
  readAwsEvidence,
  selectAwsPublication,
  validateAwsEvidence
} from "./collect-release-bicep.mjs";
import {
  bicepExtensionTargets,
  plannedBicepExtensions
} from "./release-bicep-extensions.mjs";

const sourceSha = "a".repeat(40);
const awsSha = "b".repeat(40);
const controllerSha = "c".repeat(40);
const digest = `sha256:${"c".repeat(64)}`;
const plan = {
  schemaVersion: 2,
  version: "v0.62.0-rc.1",
  channel: "0.62",
  releaseType: "rc",
  expectedOutputs: {
    repository: "radius-project/radius",
    bicepExtensionsContract: "ghcr-v1",
    ociArtifacts: bicepExtensionTargets
  },
  siblingRepositories: [
    {
      name: "bicep-types-aws",
      repository: "radius-project/bicep-types-aws",
      sourceRef: "main",
      sourceCommit: awsSha
    }
  ]
};

test("legacy plans make no AWS calls or state writes; changed snapshot bytes cannot persist", async (t) => {
  const directory = await mkdtemp(join(tmpdir(), "aws-evidence-test-"));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const planFile = join(directory, "plan.json");
  const legacy = structuredClone(plan);
  delete legacy.expectedOutputs.bicepExtensionsContract;
  legacy.expectedOutputs.ociArtifacts = legacy.expectedOutputs.ociArtifacts.map(
    (entry) => ({
      ...entry,
      repository: `biceptypes.azurecr.io/${entry.name === "aws-bicep-types" ? "aws" : "radius"}`
    })
  );
  const inputs = {
    directory,
    plan_file: planFile,
    source_sha: sourceSha,
    operation: "snapshot"
  };
  const outputs = {};
  const core = {
    getInput: (name) => inputs[name],
    setOutput: (name, value) => {
      outputs[name] = value;
    }
  };
  await writeFile(planFile, JSON.stringify(legacy));
  await collect({ github: undefined, core });
  assert.equal(outputs.ghcr, "false");
  const f = fixture();
  await writeFile(planFile, JSON.stringify(plan));
  await writeFile(
    join(directory, "aws-evidence.json"),
    JSON.stringify(f.evidence)
  );
  await mkdir(join(directory, "snapshot"));
  await writeFile(join(directory, "snapshot/capture.tar"), "changed");
  await assert.rejects(
    collect({ github: f.github, core }),
    /snapshot digest differs/
  );
  assert.equal(f.state.refWrites, 0);
});

test("controller rejects a differently configured App before reading state", async (t) => {
  const directory = await mkdtemp(join(tmpdir(), "configured-release-app-"));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const planFile = join(directory, "plan.json");
  await writeFile(planFile, JSON.stringify(plan));
  const inputs = {
    directory,
    plan_file: planFile,
    source_sha: sourceSha,
    operation: "read",
    release_app_slug: "another-app"
  };
  await assert.rejects(
    collect({
      github: undefined,
      core: { getInput: (name) => inputs[name], setOutput() {} }
    }),
    /Configured release App identity mismatch/
  );
});
function fixture() {
  const record = {
    ...plannedBicepExtensions(plan, sourceSha)[0],
    digest,
    generation: {
      workflow: awsWorkflow,
      runId: 10,
      runAttempt: 1,
      artifactId: 20,
      artifactDigest: digest
    }
  };
  const evidence = {
    schemaVersion: 1,
    version: plan.version,
    releaseSourceCommit: sourceSha,
    artifact: record,
    publishing: {
      workflow: awsWorkflow,
      runId: 11,
      runAttempt: 2,
      artifactId: 21,
      artifactDigest: digest
    }
  };
  const run = {
    id: 10,
    run_attempt: 1,
    head_sha: controllerSha,
    head_branch: "main",
    display_title: `Publish AWS ${plan.version} at ${awsSha}`,
    path: awsWorkflow,
    event: "repository_dispatch",
    repository: { full_name: record.source.repository },
    head_repository: { full_name: record.source.repository },
    status: "completed",
    conclusion: "success"
  };
  const job = {
    name: awsCaptureJob,
    status: "completed",
    conclusion: "success",
    started_at: "2026-10-01T10:00:00Z",
    completed_at: "2026-10-01T10:02:00Z"
  };
  const artifact = {
    id: 20,
    name: "bicep-types-aws-10.tar",
    digest,
    expired: false,
    size_in_bytes: 100,
    created_at: "2026-10-01T10:01:00Z",
    workflow_run: { id: 10, head_sha: controllerSha, head_branch: "main" }
  };
  const state = {
    evidence: undefined,
    verification: { verified: true },
    author: { type: "Bot", login: "radius-release[bot]", id: 294554884 },
    contentReads: 0,
    parent: sourceSha,
    files: [{ filename: evidencePath, status: "added" }],
    refWrites: 0,
    failCreate: false,
    // Reads that still return 404 for the ref after it is created.
    lag: 0,
    staleReads: 0
  };
  const notFound = () => {
    throw Object.assign(new Error("not found"), { status: 404 });
  };
  const github = {
    paginate: async (method, args) => method(args),
    rest: {
      actions: {
        getWorkflowRunAttempt: async ({ run_id, attempt_number }) => {
          assert.equal(run_id, 10);
          assert.equal(attempt_number, 1);
          return { data: run };
        },
        getArtifact: async () => ({ data: artifact }),
        listJobsForWorkflowRunAttempt: async ({ run_id } = {}) =>
          run_id === 11 ?
            [
              {
                ...job,
                name: "Publish full AWS Bicep version",
                steps: [{ ...job, name: "Retain the single R3 record" }]
              }
            ]
          : [job],
        listWorkflowRuns: async () => [{ ...run, id: 11, run_attempt: 2 }],
        listWorkflowRunArtifacts: async () => [
          {
            ...artifact,
            id: 21,
            name: "aws-bicep-extension-11-2",
            workflow_run: { ...artifact.workflow_run, id: 11 }
          }
        ]
      },
      git: {
        getRef: async () => {
          if (state.staleReads > 0) {
            state.staleReads--;
            return notFound();
          }
          return state.evidence ?
              { data: { object: { sha: "d".repeat(40) } } }
            : notFound();
        },
        getCommit: async () => ({ data: { tree: { sha: "e".repeat(40) } } }),
        createTree: async ({ tree }) => {
          assert.equal(tree.length, 1);
          assert.ok([evidencePath, requestPath].includes(tree[0].path));
          state.files = [{ filename: tree[0].path, status: "added" }];
          state.pending = JSON.parse(tree[0].content);
          return { data: { sha: "f".repeat(40) } };
        },
        createCommit: async ({ parents }) => {
          assert.deepEqual(parents, [sourceSha]);
          return { data: { sha: "d".repeat(40) } };
        },
        createRef: async ({ ref }) => {
          assert.ok(
            [
              "refs/heads/automation/bicep-release-state-0.62.0-rc.1",
              "refs/heads/automation/aws-bicep-request-0.62.0-rc.1"
            ].includes(ref)
          );
          state.refWrites++;
          if (state.evidence)
            throw Object.assign(new Error("exists"), { status: 422 });
          state.evidence = state.pending;
          state.staleReads = state.lag;
          if (state.failCreate)
            throw Object.assign(new Error("uncertain create response"), {
              status: state.createStatus
            });
        }
      },
      repos: {
        compareCommits: async ({ base, head }) => {
          assert.equal(head, controllerSha);
          return {
            data: {
              status:
                [awsSha, controllerSha].includes(base) ? "ahead" : "diverged"
            }
          };
        },
        getCommit: async ({ ref }) =>
          ref.startsWith("refs/tags/") ? { data: { sha: awsSha } }
          : ref === "refs/heads/main" ? { data: { sha: controllerSha } }
          : {
              data: {
                parents: [{ sha: state.parent }],
                files: state.files,
                commit: { verification: state.verification },
                author: state.author
              }
            },
        getContent: async () => {
          state.contentReads++;
          return {
            data: {
              type: "file",
              encoding: "base64",
              content: Buffer.from(JSON.stringify(state.evidence)).toString(
                "base64"
              )
            }
          };
        }
      }
    }
  };
  return { github, record, evidence, run, artifact, job, state };
}

test("stored evidence and request markers require a GitHub-verified Bot commit before content reads", async () => {
  for (const kind of ["evidence", "request"]) {
    for (const metadata of [
      { verification: { verified: false }, author: { type: "Bot" } },
      { verification: undefined, author: { type: "Bot" } },
      { verification: { verified: true }, author: { type: "User" } },
      { verification: { verified: true }, author: undefined }
    ]) {
      const f = fixture();
      const dispatch = dispatcher();
      if (kind === "evidence") {
        await persistAwsEvidence(f.github, plan, sourceSha, f.evidence);
      } else {
        await requestAwsPublication(f.github, dispatch, plan, sourceSha);
      }
      Object.assign(f.state, metadata);
      const reads = f.state.contentReads;
      const writes = f.state.refWrites;
      const calls = dispatch.calls.length;
      await assert.rejects(
        kind === "evidence" ?
          readAwsEvidence(f.github, plan, sourceSha)
        : requestAwsPublication(f.github, dispatch, plan, sourceSha),
        /GitHub-verified App commit/
      );
      assert.equal(f.state.contentReads, reads);
      assert.equal(f.state.refWrites, writes);
      assert.equal(dispatch.calls.length, calls);
    }
  }
});

test("unverified marker readback and uncertain evidence creation fail closed", async () => {
  for (const kind of ["evidence", "request"]) {
    const f = fixture();
    const dispatch = dispatcher();
    const create = f.github.rest.git.createRef;
    f.github.rest.git.createRef = async (args) => {
      await create(args);
      f.state.verification = { verified: false };
      if (kind === "evidence") throw new Error("uncertain write");
    };
    await assert.rejects(
      kind === "evidence" ?
        persistAwsEvidence(f.github, plan, sourceSha, f.evidence)
      : requestAwsPublication(f.github, dispatch, plan, sourceSha),
      /GitHub-verified App commit/
    );
    assert.equal(f.state.contentReads, 0);
    assert.equal(dispatch.calls.length, 0);
  }
});

test("both state kinds reject a verified unrelated bot or renamed identity before reading content", async () => {
  for (const kind of ["evidence", "request"]) {
    for (const author of [
      { type: "Bot", login: "other-app[bot]", id: 1 },
      { type: "Bot", login: "radius-release[bot]", id: 1 }
    ]) {
      const f = fixture();
      const dispatch = dispatcher();
      if (kind === "evidence")
        await persistAwsEvidence(f.github, plan, sourceSha, f.evidence);
      else await requestAwsPublication(f.github, dispatch, plan, sourceSha);
      f.state.author = author;
      const before = f.state.contentReads;
      await assert.rejects(
        kind === "evidence" ?
          readAwsEvidence(f.github, plan, sourceSha)
        : requestAwsPublication(f.github, dispatch, plan, sourceSha),
        /release App/
      );
      assert.equal(f.state.contentReads, before);
    }
  }
});

test("publication requires its successful publisher upload step and timestamp", async () => {
  for (const mode of [
    "capture-only",
    "skipped-job",
    "skipped-upload",
    "missing-upload",
    "wrong-time"
  ]) {
    const f = fixture();
    const publisher = {
      ...f.job,
      name: "Publish full AWS Bicep version",
      steps: [{ ...f.job, name: "Retain the single R3 record" }]
    };
    if (mode === "skipped-job") publisher.conclusion = "skipped";
    if (mode === "skipped-upload") publisher.steps[0].conclusion = "skipped";
    if (mode === "missing-upload") publisher.steps = [];
    if (mode === "wrong-time")
      publisher.steps[0].started_at = "2026-10-01T10:01:30Z";
    f.github.rest.actions.listJobsForWorkflowRunAttempt = async () =>
      mode === "capture-only" ? [f.job] : [publisher];
    await assert.rejects(selectAwsPublication(f.github, plan, sourceSha));
  }
});

test("discovery waits for active matches before choosing an unambiguous publisher", async () => {
  for (const conclusion of ["failure", "success"]) {
    const f = fixture();
    const list = f.github.rest.actions.listWorkflowRuns;
    let active = true;
    let waits = 0;
    f.github.rest.actions.listWorkflowRuns = async () => [
      ...(await list()),
      {
        ...f.run,
        id: 12,
        status: active ? "in_progress" : "completed",
        conclusion: active ? null : conclusion
      }
    ];
    f.github.rest.actions.getWorkflowRunAttempt = async ({
      run_id,
      attempt_number
    }) => {
      assert.equal(run_id, 12);
      assert.equal(attempt_number, 1);
      return { data: (await f.github.rest.actions.listWorkflowRuns())[1] };
    };
    const promise = selectAwsPublication(f.github, plan, sourceSha, {
      sleep: async () => {
        active = false;
        waits++;
      }
    });
    if (conclusion === "success") await assert.rejects(promise, /Ambiguous/);
    else assert.equal((await promise).runId, 11);
    assert.equal(waits, 1);
  }
});

test("unfiltered history finds matching work beyond the event-search cap", async () => {
  const f = fixture();
  const list = f.github.rest.actions.listWorkflowRuns;
  f.github.rest.actions.listWorkflowRuns = async (args) => {
    assert.equal(args.event, undefined);
    assert.equal(args.branch, undefined);
    return [
      ...Array.from({ length: 1001 }, (_, id) => ({
        id: id + 100,
        event: "push",
        display_title: "unrelated"
      })),
      ...(await list())
    ];
  };
  await selectAwsPublication(f.github, plan, sourceSha, {
    dispatch: async () => assert.fail("older success must prevent dispatch")
  });
});

test("published GHCR evidence cannot be regenerated when missing, substituted or unreadable", async (t) => {
  const directory = await mkdtemp(join(tmpdir(), "published-aws-evidence-"));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const planFile = join(directory, "plan.json");
  await writeFile(planFile, JSON.stringify(plan));
  for (const mode of ["missing", "substituted", "API failure"]) {
    const f = fixture();
    if (mode === "substituted")
      f.state.evidence = { ...f.evidence, releaseSourceCommit: "f".repeat(40) };
    if (mode === "API failure")
      f.github.rest.git.getRef = async () => {
        throw new Error("403 denied");
      };
    const inputs = {
      directory,
      plan_file: planFile,
      source_sha: sourceSha,
      operation: "read",
      release_app_slug: "radius-release",
      published: "true"
    };
    await assert.rejects(
      collect({
        github: f.github,
        core: { getInput: (name) => inputs[name], setOutput() {} }
      })
    );
    assert.equal(f.state.refWrites, 0);
    assert.equal(f.state.pending, undefined);
  }
});

test("trusted-main A1 authenticates distinct publication and original capture attempts", async () => {
  const f = fixture();
  assert.deepEqual(
    await selectAwsPublication(f.github, plan, sourceSha),
    f.evidence.publishing
  );
  await authenticateAwsGeneration(f.github, plan, sourceSha, f.record);
  validateAwsEvidence(plan, sourceSha, f.evidence);
});

for (const [name, mutate] of [
  [
    "source",
    (f) => {
      f.run.head_sha = sourceSha;
    }
  ],
  [
    "fork",
    (f) => {
      f.run.head_repository.full_name = "fork/bicep-types-aws";
    }
  ],
  [
    "tag",
    (f) => {
      f.run.head_branch = plan.version;
    }
  ],
  [
    "workflow",
    (f) => {
      f.run.path = ".github/workflows/other.yaml";
    }
  ],
  [
    "event",
    (f) => {
      f.run.event = "pull_request";
    }
  ],
  [
    "attempt",
    (f) => {
      f.run.run_attempt = 2;
    }
  ],
  [
    "expired",
    (f) => {
      f.artifact.expired = true;
    }
  ],
  [
    "digest",
    (f) => {
      f.artifact.digest = `sha256:${"d".repeat(64)}`;
    }
  ],
  [
    "ownership",
    (f) => {
      f.artifact.workflow_run.id = 12;
    }
  ],
  [
    "capture failure",
    (f) => {
      f.job.conclusion = "failure";
    }
  ],
  [
    "capture timestamp",
    (f) => {
      f.artifact.created_at = "2026-10-01T09:00:00Z";
    }
  ]
]) {
  test(`rejects invalid AWS generation ${name}`, async () => {
    const f = fixture();
    mutate(f);
    await assert.rejects(
      authenticateAwsGeneration(f.github, plan, sourceSha, f.record)
    );
  });
}

test("missing, failed, ambiguous and unauthorized AWS publication never succeeds", async () => {
  for (const type of ["missing", "failed", "ambiguous", "unauthorized"]) {
    const f = fixture();
    f.github.rest.actions.listWorkflowRuns = async () => {
      if (type === "unauthorized")
        throw Object.assign(new Error("denied"), { status: 403 });
      if (type === "missing") return [];
      if (type === "failed") return [{ ...f.run, conclusion: "failure" }];
      return [f.run, { ...f.run, id: 12 }];
    };
    let time = 0;
    await assert.rejects(
      selectAwsPublication(f.github, plan, sourceSha, {
        now: () => time,
        sleep: async () => {
          time += 600_000;
        }
      })
    );
  }
});

test("dedicated state creates once, reads back and never changes DE state", async () => {
  const f = fixture();
  assert.equal(await readAwsEvidence(f.github, plan, sourceSha), undefined);
  await persistAwsEvidence(f.github, plan, sourceSha, f.evidence);
  await persistAwsEvidence(f.github, plan, sourceSha, f.evidence);
  assert.equal(f.state.refWrites, 1);
  assert.deepEqual(
    await readAwsEvidence(f.github, plan, sourceSha),
    f.evidence
  );
  const changed = structuredClone(f.evidence);
  changed.artifact.digest = `sha256:${"e".repeat(64)}`;
  await assert.rejects(
    persistAwsEvidence(f.github, plan, sourceSha, changed),
    /conflicts/
  );
});

test("uncertain state creation recovers only identical committed content", async () => {
  const f = fixture();
  f.state.failCreate = true;
  await persistAwsEvidence(f.github, plan, sourceSha, f.evidence);
  assert.equal(f.state.refWrites, 1);
});

function persistState(f, kind, client, sleeps = []) {
  const options = {
    core: { info() {} },
    sleep: async (milliseconds) => sleeps.push(milliseconds)
  };
  return kind === "evidence" ?
      persistAwsEvidence(f.github, plan, sourceSha, f.evidence, options)
    : requestAwsPublication(f.github, client, plan, sourceSha, options);
}

test("state readback waits for a just-created ref; only the create winner dispatches", async () => {
  for (const kind of ["evidence", "request"]) {
    for (const failCreate of [false, true]) {
      const f = fixture();
      const client = dispatcher();
      const sleeps = [];
      f.state.lag = 2;
      f.state.failCreate = failCreate;
      await persistState(f, kind, client, sleeps);
      assert.deepEqual(sleeps, [1000, 2000]);
      assert.equal(f.state.refWrites, 1);
      assert.equal(
        client.calls.length,
        kind === "request" && !failCreate ? 1 : 0
      );
    }
  }
});

test("an HTTP 409 create adopts identical state, and a recovered marker never dispatches", async () => {
  for (const kind of ["evidence", "request"]) {
    for (const lag of [0, 1]) {
      const f = fixture();
      const client = dispatcher();
      const sleeps = [];
      f.state.failCreate = true;
      f.state.createStatus = 409;
      f.state.lag = lag;
      await persistState(f, kind, client, sleeps);
      assert.deepEqual(sleeps, lag ? [1000] : []);
      assert.equal(f.state.refWrites, 1);
      assert.equal(client.calls.length, 0);
    }
  }
});

test("an HTTP 409 create with different verified state fails as a conflict", async () => {
  for (const kind of ["evidence", "request"]) {
    const f = fixture();
    const client = dispatcher();
    const create = f.github.rest.git.createRef;
    f.github.rest.git.createRef = async (args) => {
      await create(args);
      const other = structuredClone(f.state.evidence);
      if (kind === "evidence")
        other.artifact.digest = `sha256:${"e".repeat(64)}`;
      else other.clientPayload.sourceCommit = sourceSha;
      f.state.evidence = other;
      throw Object.assign(new Error("conflict"), { status: 409 });
    };
    await assert.rejects(
      persistState(f, kind, client),
      kind === "evidence" ?
        /Concurrent AWS evidence conflicts/
      : /Concurrent AWS request conflicts/
    );
    assert.equal(client.calls.length, 0);
  }
});

test("an HTTP 401 or 403 create fails without reading state back", async () => {
  for (const kind of ["evidence", "request"]) {
    for (const status of [401, 403]) {
      const f = fixture();
      const client = dispatcher();
      const sleeps = [];
      f.state.failCreate = true;
      f.state.createStatus = status;
      const reads = f.state.contentReads;
      await assert.rejects(
        persistState(f, kind, client, sleeps),
        (error) => error.status === status
      );
      assert.equal(f.state.contentReads, reads);
      assert.deepEqual(sleeps, []);
      assert.equal(client.calls.length, 0);
    }
  }
});

test("state that never becomes visible fails without dispatch", async () => {
  for (const kind of ["evidence", "request"]) {
    const f = fixture();
    const client = dispatcher();
    const sleeps = [];
    f.state.lag = Infinity;
    await assert.rejects(
      persistState(f, kind, client, sleeps),
      new RegExp(
        `AWS ${kind === "evidence" ? "evidence on automation/bicep-release-state" : "request marker on automation/aws-bicep-request"}-0\\.62\\.0-rc\\.1 was not visible after 5 attempts`
      )
    );
    assert.deepEqual(sleeps, [1000, 2000, 4000, 8000]);
    assert.equal(client.calls.length, 0);
  }
});

test("state rejects wrong parent, altered files, source and new unknown selector", async () => {
  for (const mutate of [
    (f) => {
      f.state.parent = awsSha;
    },
    (f) => {
      f.state.files.push({ filename: "other", status: "added" });
    },
    (f) => {
      f.state.files[0].status = "modified";
    },
    (f) => {
      f.evidence.artifact.source.commit = sourceSha;
    }
  ]) {
    const f = fixture();
    f.state.evidence = f.evidence;
    mutate(f);
    await assert.rejects(readAwsEvidence(f.github, plan, sourceSha));
  }
  const f = fixture();
  await assert.rejects(
    readAwsEvidence(
      f.github,
      {
        ...plan,
        expectedOutputs: {
          ...plan.expectedOutputs,
          bicepExtensionsContract: "unknown"
        }
      },
      sourceSha
    ),
    /Unknown/
  );
});

test("publishing and original generation authenticate independent main controllers", async () => {
  const f = fixture();
  const newer = "d".repeat(40);
  f.github.rest.actions.listWorkflowRuns = async () => [
    {
      ...f.run,
      id: 11,
      run_attempt: 2,
      head_sha: newer
    }
  ];
  const artifacts = f.github.rest.actions.listWorkflowRunArtifacts;
  f.github.rest.actions.listWorkflowRunArtifacts = async () =>
    (await artifacts()).map((artifact) => ({
      ...artifact,
      workflow_run: { ...artifact.workflow_run, head_sha: newer }
    }));
  const observed = [];
  f.github.rest.repos.compareCommits = async ({ base }) => {
    observed.push(base);
    return { data: { status: "ahead" } };
  };
  await selectAwsPublication(f.github, plan, sourceSha);
  await authenticateAwsGeneration(f.github, plan, sourceSha, f.record);
  assert.ok(observed.includes(newer));
  assert.ok(observed.includes(controllerSha));
  assert.ok(observed.includes(awsSha));
});

test("run title never authorizes a wrong publishing origin or planned tag", async () => {
  for (const mutate of [
    (f) => {
      f.run.head_branch = plan.version;
    },
    (f) => {
      f.run.head_sha = "d".repeat(40);
    },
    (f) => {
      f.run.path = ".github/workflows/other.yaml";
    },
    (f) => {
      f.run.repository.full_name = "fork/bicep-types-aws";
    },
    (f) => {
      f.github.rest.repos.getCommit = async () => ({
        data: { sha: sourceSha }
      });
    },
    (f) => {
      f.github.rest.repos.compareCommits = async () => {
        throw Object.assign(new Error("denied"), { status: 403 });
      };
    }
  ]) {
    const f = fixture();
    mutate(f);
    let dispatched = false;
    await assert.rejects(
      selectAwsPublication(f.github, plan, sourceSha, {
        dispatch: async () => {
          dispatched = true;
        }
      })
    );
    assert.equal(dispatched, false);
  }
});

test("raw snapshot binds frozen source and original controller only after hashing", async (t) => {
  const directory = await mkdtemp(join(tmpdir(), "aws-controller-source-"));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const f = fixture();
  const metadata = {
    source: {
      repository: f.record.source.repository,
      ref: `refs/tags/${plan.version}`,
      commit: awsSha,
      workflow: awsWorkflow,
      runId: 10,
      generationAttempt: 1,
      controller: {
        repository: f.record.source.repository,
        ref: "refs/heads/main",
        commit: controllerSha
      }
    },
    manifestDigest: digest
  };
  const file = join(directory, "snapshot.tar");
  await writeFile(join(directory, "source.json"), JSON.stringify(metadata));
  await tool(["tar", "-cf", file, "-C", directory, "source.json"]);
  const { readFile } = await import("node:fs/promises");
  const bytes = await readFile(file);
  f.record.generation.artifactDigest = `sha256:${createHash("sha256").update(bytes).digest("hex")}`;
  f.artifact.digest = f.record.generation.artifactDigest;
  await authenticateAwsSnapshot(f.github, plan, sourceSha, f.record, file);
  for (const mutate of [
    (m) => {
      m.source.commit = sourceSha;
    },
    (m) => {
      m.source.ref = "refs/tags/v9.0.0";
    },
    (m) => {
      m.source.repository = "fork/bicep-types-aws";
    },
    (m) => {
      m.source.workflow = ".github/workflows/other.yaml";
    },
    (m) => {
      m.source.runId = 11;
    },
    (m) => {
      m.source.generationAttempt = 2;
    },
    (m) => {
      m.source.controller.commit = awsSha;
    },
    (m) => {
      m.source.controller.ref = `refs/tags/${plan.version}`;
    },
    (m) => {
      m.source.controller.repository = "fork/bicep-types-aws";
    },
    (m) => {
      delete m.source.controller;
    },
    (m) => {
      m.manifestDigest = "bad";
    }
  ]) {
    const changed = structuredClone(metadata);
    mutate(changed);
    await assert.rejects(
      authenticateAwsSnapshot(
        f.github,
        plan,
        sourceSha,
        f.record,
        file,
        async () => JSON.stringify(changed)
      )
    );
  }
  await writeFile(file, "corrupt");
  await assert.rejects(
    authenticateAwsSnapshot(
      f.github,
      plan,
      sourceSha,
      f.record,
      file,
      async () => {
        assert.fail("must not parse before hash validation");
      }
    ),
    /snapshot digest differs/
  );
});

function dispatcher() {
  const calls = [];
  return {
    calls,
    rest: {
      repos: {
        createDispatchEvent: async (args) => {
          calls.push(args);
        }
      }
    }
  };
}

test("one dispatch survives a long approval and schema refresh and verifies the same receipt", async () => {
  const f = fixture();
  const client = dispatcher();
  const actions = f.github.rest.actions;
  const [publisher] = await actions.listWorkflowRuns();
  let time = 0;
  let scans = 0;
  const messages = [];
  const observed = () => ({
    ...publisher,
    status:
      time < 5 * 60_000 ? "waiting"
      : time < 21 * 60_000 ? "in_progress"
      : "completed"
  });
  actions.listWorkflowRuns = async () => {
    scans++;
    return client.calls.length ? [observed()] : [];
  };
  actions.getWorkflowRunAttempt = async ({ run_id, attempt_number }) => {
    assert.equal(run_id, publisher.id);
    assert.equal(attempt_number, publisher.run_attempt);
    return { data: observed() };
  };
  const result = await selectAwsPublication(f.github, plan, sourceSha, {
    dispatch: () => requestAwsPublication(f.github, client, plan, sourceSha),
    now: () => time,
    sleep: async (ms) => {
      time += ms;
    },
    log: (message) => messages.push(message)
  });
  assert.equal(client.calls.length, 1);
  assert.equal(scans, 3);
  assert.ok(
    messages.some((m) =>
      m.includes(
        "/runs/11/attempts/2: waiting; check pending environment approvals"
      )
    )
  );
  assert.deepEqual(result, f.evidence.publishing);
});

test("a publisher timeout retains its request for discovery-only recovery", async () => {
  const f = fixture();
  const client = dispatcher();
  const actions = f.github.rest.actions;
  const [publisher] = await actions.listWorkflowRuns();
  let status = "waiting";
  let time = 0;
  actions.listWorkflowRuns = async () =>
    client.calls.length ? [{ ...publisher, status }] : [];
  actions.getWorkflowRunAttempt = async () => ({
    data: { ...publisher, status }
  });
  const options = {
    dispatch: () => requestAwsPublication(f.github, client, plan, sourceSha),
    now: () => time,
    sleep: async (ms) => {
      time += ms;
    }
  };
  await assert.rejects(
    selectAwsPublication(f.github, plan, sourceSha, options),
    /Timed out.*runs\/11\/attempts\/2 \(waiting\)/
  );
  assert.equal(time, 10_000 + 35 * 60_000);
  status = "completed";
  assert.deepEqual(
    await selectAwsPublication(f.github, plan, sourceSha, options),
    f.evidence.publishing
  );
  assert.equal(client.calls.length, 1);
  assert.equal(f.state.refWrites, 1);
});

test("incomplete confirmation history retries without accepting a partial result or redispatching", async () => {
  for (const reappears of [true, false]) {
    const f = fixture();
    const actions = f.github.rest.actions;
    const [publisher] = await actions.listWorkflowRuns();
    const other = { ...publisher, id: 12, conclusion: "failure" };
    let time = 0;
    let scans = 0;
    actions.listWorkflowRuns = async () => {
      scans++;
      if (scans === 1) return [{ ...publisher, status: "in_progress" }, other];
      if (scans === 2) return [];
      return reappears && scans >= 4 ? [publisher, other] : [publisher];
    };
    actions.getWorkflowRunAttempt = async () => ({ data: publisher });
    const receipt = selectAwsPublication(f.github, plan, sourceSha, {
      dispatch: async () => assert.fail("must not redispatch"),
      now: () => time,
      sleep: async (ms) => {
        time += ms;
      }
    });
    if (reappears) {
      assert.deepEqual(await receipt, f.evidence.publishing);
      assert.equal(scans, 4);
    } else {
      await assert.rejects(
        receipt,
        /Timed out confirming AWS publishing attempts/
      );
      assert.equal(time, 35 * 60_000);
    }
  }
});

test("a different successful attempt cannot replace the publisher after waiting", async () => {
  const f = fixture();
  const actions = f.github.rest.actions;
  const [publisher] = await actions.listWorkflowRuns();
  let done = false;
  actions.listWorkflowRuns = async () => [
    done ?
      { ...publisher, run_attempt: 3 }
    : { ...publisher, status: "in_progress" }
  ];
  actions.getWorkflowRunAttempt = async () => {
    done = true;
    return { data: publisher };
  };
  await assert.rejects(
    selectAwsPublication(f.github, plan, sourceSha, { sleep: async () => {} }),
    /runs changed/
  );
});

test("request winner dispatches once; existing and concurrent markers only discover", async () => {
  const f = fixture();
  const client = dispatcher();
  await Promise.all([
    requestAwsPublication(f.github, client, plan, sourceSha),
    requestAwsPublication(f.github, client, plan, sourceSha)
  ]);
  await requestAwsPublication(f.github, client, plan, sourceSha);
  assert.equal(client.calls.length, 1);
  const { request, ...payload } = client.calls[0];
  assert.equal(request.retries, 0);
  assert.deepEqual(payload, {
    owner: "radius-project",
    repo: "bicep-types-aws",
    event_type: "aws-bicep-release",
    client_payload: { version: plan.version, sourceCommit: awsSha }
  });
  assert.equal(f.state.files[0].filename, requestPath);
  assert.equal(f.state.evidence.releaseSourceCommit, sourceSha);
});

test("lost POST and crash before POST retain the marker and never repost on resume", async () => {
  for (const beforePost of [false, true]) {
    const f = fixture();
    const client = dispatcher();
    let posts = 0;
    client.rest.repos.createDispatchEvent = async () => {
      posts++;
      throw new Error("accepted but response lost");
    };
    if (beforePost) f.state.failCreate = true;
    if (beforePost)
      await requestAwsPublication(f.github, client, plan, sourceSha);
    else
      await assert.rejects(
        requestAwsPublication(f.github, client, plan, sourceSha),
        /response lost/
      );
    assert.ok(f.state.evidence);
    await requestAwsPublication(f.github, client, plan, sourceSha);
    assert.equal(posts, beforePost ? 0 : 1);
  }
});

test("request marker rejects conflicting identity/history and all read/auth failures", async () => {
  for (const mutate of [
    (f) => {
      f.state.evidence.clientPayload.sourceCommit = sourceSha;
    },
    (f) => {
      f.state.evidence.clientPayload.version = "v9.0.0";
    },
    (f) => {
      f.state.evidence.repository = "fork/bicep-types-aws";
    },
    (f) => {
      f.state.parent = awsSha;
    },
    (f) => {
      f.state.files[0].filename = evidencePath;
    },
    (f) => {
      f.state.files[0].status = "modified";
    },
    (f) => {
      f.github.rest.git.getRef = async () => {
        throw Object.assign(new Error("denied"), { status: 403 });
      };
    }
  ]) {
    const f = fixture();
    const client = dispatcher();
    await requestAwsPublication(f.github, client, plan, sourceSha);
    mutate(f);
    await assert.rejects(
      requestAwsPublication(f.github, client, plan, sourceSha)
    );
    assert.equal(client.calls.length, 1);
  }
  for (const status of [401, 403]) {
    const f = fixture();
    const client = dispatcher();
    f.github.rest.git.createRef = async () => {
      throw Object.assign(new Error("denied"), { status });
    };
    await assert.rejects(
      requestAwsPublication(f.github, client, plan, sourceSha)
    );
    assert.equal(client.calls.length, 0);
  }
});

test("marker readback must succeed before POST", async () => {
  const f = fixture();
  const client = dispatcher();
  const create = f.github.rest.git.createRef;
  f.github.rest.git.createRef = async (args) => {
    await create(args);
    f.state.parent = awsSha;
  };
  await assert.rejects(
    requestAwsPublication(f.github, client, plan, sourceSha)
  );
  assert.equal(client.calls.length, 0);
});

test("bounded discovery dispatches only after an empty authenticated search", async () => {
  for (const kind of [
    "absent",
    "active",
    "success",
    "failed",
    "unauthorized"
  ]) {
    const f = fixture();
    let time = 0;
    let calls = 0;
    const original = f.github.rest.actions.listWorkflowRuns;
    f.github.rest.actions.listWorkflowRuns = async () => {
      if (kind === "unauthorized")
        throw Object.assign(new Error("denied"), { status: 403 });
      if (kind === "absent") return [];
      const runs = await original();
      if (kind === "active") runs[0].status = "in_progress";
      if (kind === "failed") runs[0].conclusion = "failure";
      return runs;
    };
    const promise = selectAwsPublication(f.github, plan, sourceSha, {
      dispatch: async () => {
        calls++;
      },
      now: () => time,
      sleep: async () => {
        time += 600_000;
      }
    });

    if (kind === "success") await promise;
    else await assert.rejects(promise);
    assert.equal(calls, kind === "absent" ? 1 : 0);
  }
});

test("incomplete or over-budget discovery cannot authorize a dispatch", async () => {
  for (const paginate of [
    async () => {
      throw new Error("later history page failed");
    },
    async (method, options, map) => {
      map({ data: [] });
      return [];
    }
  ]) {
    const f = fixture();
    let time = 0;
    let dispatched = false;
    f.github.paginate = async (...args) => {
      time = 600_000;
      return paginate(...args);
    };
    await assert.rejects(
      selectAwsPublication(f.github, plan, sourceSha, {
        now: () => time,
        dispatch: async () => {
          dispatched = true;
        }
      })
    );
    assert.equal(dispatched, false);
  }
});

test("frozen release-branch source is independent of trusted-main controller ancestry", async () => {
  const f = fixture();
  const releasePlan = structuredClone(plan);
  releasePlan.siblingRepositories[0].sourceRef = "release/0.62";
  const releaseHead = "d".repeat(40);
  const getCommit = f.github.rest.repos.getCommit;
  f.github.rest.repos.getCommit = async (args) =>
    args.ref === "refs/heads/release/0.62" ?
      { data: { sha: releaseHead } }
    : getCommit(args);
  f.github.rest.repos.compareCommits = async ({ base, head }) => ({
    data: {
      status:
        (
          (base === awsSha && head === releaseHead) ||
          (base === controllerSha && head === controllerSha)
        ) ?
          "ahead"
        : "diverged"
    }
  });
  await selectAwsPublication(f.github, releasePlan, sourceSha);
  await authenticateAwsGeneration(f.github, releasePlan, sourceSha, f.record);
  f.run.head_sha = awsSha;
  await assert.rejects(
    selectAwsPublication(f.github, releasePlan, sourceSha),
    /ancestor/
  );
  await assert.rejects(
    authenticateAwsGeneration(f.github, releasePlan, sourceSha, f.record),
    /ancestor/
  );
});

test("invalid or unreachable planned AWS source refs fail without dispatch", async () => {
  for (const ref of [
    undefined,
    "",
    "release/0.63",
    "feature/source",
    "refs/heads/main",
    "release/0.62"
  ]) {
    const f = fixture();
    const input = structuredClone(plan);
    input.siblingRepositories[0].sourceRef = ref;
    let dispatched = false;
    const getCommit = f.github.rest.repos.getCommit;
    f.github.rest.repos.getCommit = async (args) =>
      args.ref === "refs/heads/release/0.62" ?
        { data: { sha: controllerSha } }
      : getCommit(args);
    f.github.rest.repos.compareCommits = async () => ({
      data: { status: ref === "release/0.62" ? "diverged" : "ahead" }
    });
    await assert.rejects(
      selectAwsPublication(f.github, input, sourceSha, {
        dispatch: async () => {
          dispatched = true;
        }
      })
    );
    await assert.rejects(
      authenticateAwsGeneration(f.github, input, sourceSha, f.record)
    );
    assert.equal(dispatched, false);
  }
});

test("discovery refreshes main after dispatch and before validating a newer controller", async () => {
  const f = fixture();
  const newer = "d".repeat(40);
  let main = controllerSha;
  let dispatched = false;
  const getCommit = f.github.rest.repos.getCommit;
  f.github.rest.repos.getCommit = async (args) =>
    args.ref === "refs/heads/main" ? { data: { sha: main } } : getCommit(args);
  const runs = f.github.rest.actions.listWorkflowRuns;
  f.github.rest.actions.listWorkflowRuns = async () =>
    dispatched ? (await runs()).map((r) => ({ ...r, head_sha: newer })) : [];
  const artifacts = f.github.rest.actions.listWorkflowRunArtifacts;
  f.github.rest.actions.listWorkflowRunArtifacts = async () =>
    (await artifacts()).map((a) => ({
      ...a,
      workflow_run: { ...a.workflow_run, head_sha: newer }
    }));
  f.github.rest.repos.compareCommits = async ({ base, head }) => ({
    data: { status: base === awsSha || base === head ? "ahead" : "diverged" }
  });
  const result = await selectAwsPublication(f.github, plan, sourceSha, {
    dispatch: async () => {
      dispatched = true;
      main = newer;
    },
    sleep: async () => {}
  });
  assert.equal(result.runId, 11);
});

test("main refresh read failure cannot accept a discovered run or redispatch", async () => {
  const f = fixture();
  const getCommit = f.github.rest.repos.getCommit;
  let dispatches = 0;
  f.github.rest.repos.getCommit = async (args) => {
    if (args.ref === "refs/heads/main" && dispatches)
      throw Object.assign(new Error("main read forbidden"), { status: 403 });
    return getCommit(args);
  };
  const runs = f.github.rest.actions.listWorkflowRuns;
  f.github.rest.actions.listWorkflowRuns = async () =>
    dispatches ? runs() : [];
  await assert.rejects(
    selectAwsPublication(f.github, plan, sourceSha, {
      dispatch: async () => {
        dispatches++;
      },
      sleep: async () => {}
    }),
    /main read forbidden/
  );
  assert.equal(dispatches, 1);
});
