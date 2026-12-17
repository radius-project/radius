// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

import assert from "node:assert/strict";
import { test } from "node:test";

import check, { parseNeededJobs } from "./check-needed-jobs.mjs";

const neededJobs = `
changes: Changes / *
build: build / *
windows-tests: Windows Tests (amd64)
windows-tests: Windows Tests (arm64)
`;

const job = (name, conclusion = "success", status = "completed") => ({
  name,
  status,
  conclusion: status === "completed" ? conclusion : null
});

const allJobs = () => [
  job("Changes / Changes"),
  job("build / Export linux CLI"),
  job("build / Publish edge ${{ matrix.os }} CLI", "skipped"),
  job("Windows Tests (amd64)"),
  job("Windows Tests (arm64)"),
  job("Summary", null, "in_progress")
];

const needs = (overrides = {}) => ({
  changes: { result: "success" },
  build: { result: "success" },
  "windows-tests": { result: "success" },
  ...overrides
});

// Each element of responses is the jobs list for one call, or an Error to throw.
async function run({
  responses,
  needsValue = needs(),
  jobsText = neededJobs,
  attempt = "1"
}) {
  const failures = [];
  const delays = [];
  const calls = [];
  const github = {
    rest: { actions: { listJobsForWorkflowRunAttempt: "listJobs" } },
    paginate: async (method, params) => {
      calls.push({ method, params });
      const response = responses[Math.min(calls.length, responses.length) - 1];
      if (response instanceof Error) throw response;
      return response;
    }
  };
  const core = {
    getInput: (name) =>
      ({
        NEEDS:
          typeof needsValue === "string" ? needsValue : (
            JSON.stringify(needsValue)
          ),
        NEEDED_JOBS: jobsText
      })[name] ?? "",
    info() {},
    setFailed: (message) => failures.push(message)
  };
  const context = { repo: { owner: "o", repo: "r" }, runId: 42 };
  const previous = process.env.GITHUB_RUN_ATTEMPT;
  process.env.GITHUB_RUN_ATTEMPT = attempt;
  try {
    await check({
      github,
      context,
      core,
      sleep: async (ms) => delays.push(ms)
    });
  } finally {
    if (previous === undefined) delete process.env.GITHUB_RUN_ATTEMPT;
    else process.env.GITHUB_RUN_ATTEMPT = previous;
  }
  return { failures, delays, calls };
}

test("passes when every job and leg succeeded and reusable jobs succeeded or skipped", async () => {
  const { failures, calls } = await run({ responses: [allJobs()] });
  assert.deepEqual(failures, []);
  assert.deepEqual(calls, [
    {
      method: "listJobs",
      params: {
        owner: "o",
        repo: "r",
        run_id: 42,
        attempt_number: 1,
        per_page: 100
      }
    }
  ]);
});

test("reads the jobs of the current run attempt", async () => {
  const { calls } = await run({ responses: [allJobs()], attempt: "3" });
  assert.equal(calls[0].params.attempt_number, 3);
});

test("fails when a matrix leg was cancelled although needs reports success", async () => {
  const jobs = allJobs();
  jobs[4] = job("Windows Tests (arm64)", "cancelled");
  const { failures } = await run({ responses: [jobs] });
  assert.equal(failures.length, 1);
  assert.match(
    failures[0],
    /Windows Tests \(arm64\) \(windows-tests\) ended cancelled/
  );
});

test("fails when a job inside a reusable workflow was cancelled", async () => {
  const jobs = allJobs();
  jobs[1] = job("build / Export linux CLI", "cancelled");
  const { failures } = await run({ responses: [jobs] });
  assert.match(
    failures[0],
    /build \/ Export linux CLI \(build\) ended cancelled/
  );
});

test("fails when a matrix leg is missing from the run", async () => {
  const jobs = allJobs().filter((j) => j.name !== "Windows Tests (amd64)");
  const { failures } = await run({ responses: [jobs] });
  assert.match(
    failures[0],
    /Windows Tests \(amd64\) \(windows-tests\) is missing/
  );
});

test("fails when a reusable workflow has no jobs in the run", async () => {
  const jobs = allJobs().filter((j) => !j.name.startsWith("build / "));
  const { failures } = await run({ responses: [jobs] });
  assert.match(failures[0], /build \/ \* \(build\) is missing/);
});

test("a skipped direct job or leg fails; only reusable workflow jobs may skip", async () => {
  const jobs = allJobs();
  jobs[3] = job("Windows Tests (amd64)", "skipped");
  const { failures } = await run({ responses: [jobs] });
  assert.match(
    failures[0],
    /Windows Tests \(amd64\) \(windows-tests\) ended skipped/
  );
});

test("passes when a needed job was skipped, as on docs-only changes", async () => {
  const jobs = [
    job("Changes / Changes"),
    job("build", "skipped"),
    job("Windows Tests (${{ matrix.arch }})", "skipped")
  ];
  const { failures } = await run({
    responses: [jobs],
    needsValue: needs({
      build: { result: "skipped" },
      "windows-tests": { result: "skipped" }
    })
  });
  assert.deepEqual(failures, []);
});

test("retries API errors with backoff, then passes", async () => {
  const { failures, delays } = await run({
    responses: [new Error("502"), new Error("timeout"), allJobs()]
  });
  assert.deepEqual(failures, []);
  assert.deepEqual(delays, [2000, 4000]);
});

test("fails closed when the API keeps failing", async () => {
  const { failures, delays, calls } = await run({
    responses: [new Error("503 Service Unavailable")]
  });
  assert.equal(calls.length, 5);
  assert.deepEqual(delays, [2000, 4000, 8000, 16000]);
  assert.match(failures[0], /listing the run's jobs failed: 503/);
});

test("waits for a job that has not completed yet", async () => {
  const pending = allJobs();
  pending[3] = job("Windows Tests (amd64)", null, "in_progress");
  const { failures, calls } = await run({ responses: [pending, allJobs()] });
  assert.deepEqual(failures, []);
  assert.equal(calls.length, 2);
});

test("fails closed when a job never completes", async () => {
  const pending = allJobs();
  pending[3] = job("Windows Tests (amd64)", null, "queued");
  const { failures, calls } = await run({ responses: [pending] });
  assert.equal(calls.length, 5);
  assert.match(
    failures[0],
    /Windows Tests \(amd64\) \(windows-tests\) is queued/
  );
});

test("does not retry a job that ended badly", async () => {
  const jobs = allJobs();
  jobs[3] = job("Windows Tests (amd64)", "failure");
  const { calls } = await run({ responses: [jobs] });
  assert.equal(calls.length, 1);
});

test("fails when needs and NEEDED_JOBS disagree", async () => {
  const extra = await run({
    responses: [allJobs()],
    needsValue: needs({ lint: { result: "success" } })
  });
  assert.match(
    extra.failures[0],
    /lint is needed but has no NEEDED_JOBS entry/
  );
  const stale = await run({
    responses: [allJobs()],
    jobsText: `${neededJobs}\nold: Old Job`
  });
  assert.match(stale.failures[0], /NEEDED_JOBS lists old, which is not needed/);
});

test("fails on unreadable inputs before calling the API", async () => {
  for (const [args, pattern] of [
    [{ needsValue: "not json" }, /Can't read the needed jobs/],
    [{ jobsText: "no separator here" }, /invalid NEEDED_JOBS line/],
    [{ attempt: "" }, /GITHUB_RUN_ATTEMPT is not a run attempt/]
  ]) {
    const { failures, calls } = await run({ responses: [allJobs()], ...args });
    assert.equal(calls.length, 0);
    assert.match(failures[0], pattern);
  }
});

test("parseNeededJobs groups names by needs id", () => {
  assert.deepEqual(
    [...parseNeededJobs(neededJobs)],
    [
      ["changes", ["Changes / *"]],
      ["build", ["build / *"]],
      ["windows-tests", ["Windows Tests (amd64)", "Windows Tests (arm64)"]]
    ]
  );
});

test("rejects entries that would match the same job twice", () => {
  for (const text of [
    "a: Windows Tests (amd64)\nb: Windows Tests (amd64)",
    "a: Windows Tests (amd64)\na: Windows Tests (amd64)",
    "a: build / *\nb: build / Export linux CLI",
    "a: build / *\nb: build / *"
  ]) {
    assert.throws(
      () => parseNeededJobs(text),
      /matches .* more than once/,
      text
    );
  }
  assert.doesNotThrow(() =>
    parseNeededJobs("a: build / *\nb: build-cli / *\nc: build")
  );
});
