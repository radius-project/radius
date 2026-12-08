import assert from "node:assert/strict";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import coordinateRelease, {
  coordinationTasks,
  coordinateTask,
  checkReleaseCandidate
} from "./coordinate-release.mjs";

const snapshots = { docs: "d".repeat(40), samples: "5".repeat(40) };

for (const [releaseType, version, expected] of [
  [
    "rc",
    "v0.62.0-rc.2",
    [
      ["docs", "validate-release.yaml", "edge", {}],
      ["samples", "test.yaml", "edge", {}]
    ]
  ],
  [
    "final",
    "v0.62.0",
    [
      ["docs", "release.yaml", "edge", { commit: snapshots.docs }],
      ["samples", "release.yaml", "edge", { commit: snapshots.samples }],
      ["samples", "test.yaml", "v0.62", {}]
    ]
  ],
  ["patch", "v0.62.1", [["samples", "test.yaml", "v0.62", {}]]]
]) {
  test(`${releaseType} coordinates only its intended downstream workflows`, () => {
    const tasks = coordinationTasks(releaseType, version, snapshots);
    assert.deepEqual(
      tasks.map(({ repo, workflow, ref, inputs }) => [
        repo,
        workflow,
        ref,
        inputs
      ]),
      expected.map(([repo, workflow, ref, extra]) => [
        repo,
        workflow,
        ref,
        { version: version.slice(1), ...extra }
      ])
    );
  });
}

test("a final cannot be coordinated without both validated RC snapshots", () => {
  for (const partial of [
    {},
    { docs: snapshots.docs },
    { ...snapshots, samples: "edge" }
  ]) {
    assert.throws(
      () => coordinationTasks("final", "v0.62.0", partial),
      /commit validated by its last RC/
    );
  }
});

async function coordinationStep(t, state, getOctokit) {
  const workflow = (
    await readFile(
      new URL("../workflows/build-release.yaml", import.meta.url),
      "utf8"
    )
  ).replace(/\r\n/g, "\n");
  const step = workflow.match(
    /        id: coordinate\n[\s\S]*?          script: \|\n([\s\S]*?)(?=\n      - name:)/
  );
  assert.ok(step, "the downstream coordination step must exist");
  assert.match(step[0], /          retries: 5\n/);
  const AsyncFunction = Object.getPrototypeOf(async function () {}).constructor;
  const stepScript = new AsyncFunction(
    "github",
    "getOctokit",
    "context",
    "core",
    "process",
    step[1].replace(/^            /gm, "")
  );
  const directory = await mkdtemp(path.join(os.tmpdir(), "coordination-"));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const inputs = {
    PLAN_FILE: path.join(directory, "plan.json"),
    SOURCE_SHA: state.sourceSha
  };
  return async (plan, recipeToken = "") => {
    await writeFile(inputs.PLAN_FILE, JSON.stringify(plan));
    let results;
    await stepScript(
      state.github,
      getOctokit,
      state.context,
      {
        getInput: (key) => inputs[key] ?? "",
        setOutput: (_, json) => {
          results = JSON.parse(json);
        }
      },
      {
        env: {
          COORDINATION_TOKEN: "docs-samples",
          RECIPE_TOKEN: recipeToken,
          GITHUB_WORKSPACE: new URL("../../", import.meta.url).href.replace(
            /\/$/,
            ""
          )
        }
      }
    );
    return results;
  };
}

// Records the successful receipts that an RC's coordination writes.
function recordCandidate(state, version, commits = snapshots) {
  for (const task of coordinationTasks("rc", version)) {
    const id = 1000 + state.deployments.length;
    state.deployments.push({
      id,
      environment: "release-coordination",
      task: `release-coordination:${version}:${task.id}`,
      sha: state.sourceSha,
      payload: { task, version, sourceSha: state.sourceSha, ref: task.ref }
    });
    state.statuses.push({
      id: 1000 + state.statuses.length,
      deployment_id: id,
      state: "success",
      environment_url: `https://github.com/radius-project/${task.repo}/commit/${commits[task.repo]}`
    });
  }
}

// A downstream API that gives every dispatch its own run on the requested ref.
function downstreamRemote(state, title = () => "Release") {
  const runs = new Map();
  state.dispatches = [];
  return async (route, request) => {
    state.calls.push({ route, request });
    if (route.endsWith("/dispatches")) {
      const id = 100 + runs.size;
      state.dispatches.push({ id, ...request });
      runs.set(id, {
        id,
        repo: request.repo,
        workflow_id: request.workflow_id,
        head_branch: request.ref,
        event: "workflow_dispatch",
        head_sha: state.heads[`${request.repo}:${request.ref}`],
        status: "completed",
        conclusion:
          state.conclusions[`${request.repo}:${request.workflow_id}`] ??
          "success",
        run_attempt: 1,
        html_url: `https://github.com/radius-project/${request.repo}/actions/runs/${id}`
      });
      return { data: { workflow_run_id: id } };
    }
    if (route.endsWith("/rerun-failed-jobs")) {
      const run = runs.get(request.run_id);
      run.run_attempt++;
      run.conclusion =
        state.conclusions[`${run.repo}:${run.workflow_id}`] ?? "success";
      return {};
    }
    if (route.endsWith("/{run_id}")) {
      const run = runs.get(request.run_id);
      return { data: { ...run, display_title: title(run) } };
    }
    if (route.endsWith("/{workflow_id}"))
      return { data: { id: request.workflow_id } };
    if (route.endsWith("/compare/{basehead}"))
      return {
        data: {
          status: "diverged",
          merge_base_commit: { sha: snapshots[request.repo] }
        }
      };
    if (route === "GET /repos/{owner}/{repo}")
      return { data: { default_branch: "edge" } };
    throw new Error(`Unexpected ${route}`);
  };
}

test("workflow uses the App client remotely and the job client for receipts", async (t) => {
  const state = fixture();
  const version = "v0.62.1";
  state.run.head_branch = "v0.62";
  state.run.html_url =
    "https://github.com/radius-project/samples/actions/runs/77";
  state.github.rest.repos.listReleases = async () => [
    { tag_name: version, draft: false }
  ];
  state.github.request = Object.assign(
    async () => assert.fail("the job client must not call remote repositories"),
    {
      defaults: () =>
        assert.fail(
          "request defaults cannot replace the job client's authentication"
        )
    }
  );
  const tokens = [];
  const run = await coordinationStep(t, state, (token) => {
    tokens.push(token);
    return { request: state.remote };
  });
  const results = await run({ version, releaseType: "patch" });
  assert.deepEqual(tokens, ["docs-samples"]);
  assert.equal(state.deployments.length, 1);
  assert.equal(state.deployments[0].repo, "radius");
  assert.ok(state.statuses.length > 0);
  assert.ok(state.statuses.every(({ repo }) => repo === "radius"));
  assert.ok(state.calls.length > 0);
  assert.ok(state.calls.every(({ request }) => request.repo === "samples"));
  const dispatch = state.calls.find(({ route }) =>
    route.endsWith("/dispatches")
  );
  assert.equal(dispatch.request.ref, "v0.62");
  assert.equal(dispatch.request.request.retries, 0);
  assert.ok(
    state.calls
      .filter(({ route }) => route.startsWith("GET "))
      .every(({ request }) => request.request.retries === 5)
  );
  assert.equal(results[0].state, "success");
});

test("only a pinned public final coordinates the exact recipe run with its isolated token", async (t) => {
  const state = fixture();
  const version = "v0.62.0";
  const candidate = "v0.62.0-rc.1";
  const identifier = `${version}-${state.sourceSha}`;
  const recipeSource = "b".repeat(40);
  const release = {
    tag_name: version,
    draft: false,
    prerelease: false,
    published_at: "2026-09-10T10:00:00Z"
  };
  state.github.rest.repos.listReleases = async () => [
    release,
    { tag_name: candidate, draft: false }
  ];
  recordCandidate(state, candidate);
  state.heads = {
    "samples:v0.62": "c".repeat(40),
    "docs:edge": "e".repeat(40),
    "samples:edge": "e".repeat(40)
  };
  state.context.ref = `refs/tags/${version}`;
  const plan = {
    version,
    releaseType: "final",
    previousVersion: candidate,
    docsSourceCommit: snapshots.docs,
    samplesSourceCommit: snapshots.samples
  };
  let title = `bicep-recipes / ${version}-${"c".repeat(40)}`;
  const downstream = downstreamRemote(state, (run) =>
    run.repo === "resource-types-contrib" ? title : "Release"
  );
  const runStep = await coordinationStep(t, state, (token) => ({
    request: async (route, request) => {
      const recipe = request.repo === "resource-types-contrib";
      assert.equal(token, recipe ? "recipe-only" : "docs-samples");
      if (recipe && route.endsWith("/dispatches"))
        assert.equal(request.ref, "main");
      return downstream(route, request);
    }
  }));
  const run = () => runStep(plan, "recipe-only");
  const recipeDispatches = () =>
    state.dispatches.filter(({ repo }) => repo === "resource-types-contrib");

  assert.equal((await runStep(plan)).length, 3); // Replay an unpinned final.
  plan.recipeSourceCommit = recipeSource;
  release.draft = true;
  await assert.rejects(run, /not a published release/);
  release.draft = false;
  release.prerelease = true;
  await assert.rejects(run, /public final tag/);
  release.prerelease = false;
  plan.releaseType = "patch";
  await assert.rejects(run, /public final tag/);
  plan.releaseType = "final";
  assert.deepEqual(recipeDispatches(), []);

  await assert.rejects(run, /does not match 'bicep-recipes/);
  const [dispatch] = recipeDispatches();
  assert.equal(dispatch.workflow_id, "publish-bicep-recipes.yaml");
  assert.equal(dispatch.ref, "main");
  assert.deepEqual(dispatch.inputs, {
    release_version: "0.62.0",
    recipe_source_commit: recipeSource,
    release_identifier: identifier
  });
  const receipt = state.deployments.find(({ task }) =>
    task.endsWith(`${version}:bicep-recipes`)
  );
  assert.equal(receipt.sha, state.sourceSha);
  assert.deepEqual(receipt.payload.task.inputs, dispatch.inputs);
  title = `bicep-recipes / ${identifier}`;
  assert.equal(
    (await run()).find(({ name }) => name === "bicep-recipes").url,
    `https://github.com/radius-project/resource-types-contrib/actions/runs/${dispatch.id}`
  );
  await state.github.rest.repos.createDeploymentStatus({
    deployment_id: receipt.id,
    state: "queued",
    log_url: ""
  });
  await assert.rejects(run, /Dispatch outcome unknown/);
  plan.recipeSourceCommit = "d".repeat(40);
  await assert.rejects(run, /Conflicting coordination payload/);
  assert.equal(recipeDispatches().length, 1);
});

function fixture() {
  const sourceSha = "a".repeat(40);
  const version = "v0.61.0";
  const task = coordinationTasks("final", version, snapshots)[0];
  const deployments = [];
  const statuses = [];
  const calls = [];
  const run = {
    id: 77,
    workflow_id: 3,
    head_branch: "edge",
    event: "workflow_dispatch",
    head_sha: sourceSha,
    status: "completed",
    conclusion: "success",
    run_attempt: 1,
    html_url: "https://github.com/radius-project/docs/actions/runs/77"
  };
  const state = {};
  const github = {
    rest: {
      repos: {
        listDeployments: async (request) =>
          deployments.filter(
            (entry) =>
              entry.environment === request.environment &&
              entry.task === request.task
          ),
        createDeployment: async (request) => {
          const deployment = {
            ...request,
            sha: request.ref,
            id: 12 + deployments.length
          };
          deployments.push(deployment);
          return { data: deployment };
        },
        listDeploymentStatuses: async (request) =>
          statuses.filter(
            (entry) => entry.deployment_id === request.deployment_id
          ),
        createDeploymentStatus: async (request) => {
          statuses.push({ ...request, id: statuses.length + 1 });
          return { data: statuses.at(-1) };
        },
        listReleases: async () => [{ tag_name: "v0.61.0-rc.1", draft: false }]
      },
      git: {
        getRef: async () => ({
          data: { object: { type: "commit", sha: sourceSha } }
        })
      }
    },
    paginate: async (method, request) => method(request)
  };
  const remote = async (route, request) => {
    calls.push({ route, request });
    if (route.endsWith("/dispatches"))
      return { data: { workflow_run_id: 77, html_url: run.html_url } };
    if (route.endsWith("/rerun-failed-jobs")) {
      run.run_attempt++;
      run.conclusion = "success";
      return {};
    }
    if (route.endsWith("/{run_id}")) return { data: { ...run } };
    if (route.endsWith("/{workflow_id}")) return { data: { id: 3 } };
    if (route.endsWith("/compare/{basehead}"))
      return {
        data: {
          status: state.comparison,
          merge_base_commit: { sha: state.mergeBase }
        }
      };
    return { data: { default_branch: state.defaultBranch } };
  };
  return Object.assign(state, {
    github,
    remote,
    context: { repo: { owner: "radius-project", repo: "radius" } },
    task,
    version,
    sourceSha,
    deadline: Date.now() + 10000,
    sleep: async () => {},
    deployments,
    statuses,
    calls,
    run,
    heads: {},
    conclusions: {},
    defaultBranch: "edge",
    comparison: "ahead",
    mergeBase: snapshots.docs
  });
}

const commitField = (task) =>
  task.repo === "docs" ? "docsCommit" : "samplesCommit";

function validationFixture(
  releaseType = "rc",
  version = "v0.61.0-rc.1",
  id = "sample-tests"
) {
  const state = fixture();
  state.task = coordinationTasks(releaseType, version, snapshots).find(
    (task) => task.id === id
  );
  state.version = version;
  state.head = "b".repeat(40);
  state.nextRunStatus = "completed";
  state.nextRunConclusion = "failure";
  state.runs = [];
  const remote = state.remote;
  state.remote = async (route, request) => {
    if (route.endsWith("/dispatches")) {
      state.calls.push({ route, request });
      assert.equal(state.statuses.at(-1).state, "queued");
      assert.equal(state.statuses.at(-1).log_url, "");
      assert.equal(request.repo, state.task.repo);
      assert.equal(request.workflow_id, state.task.workflow);
      assert.equal(request.ref, state.task.ref);
      assert.deepEqual(request.inputs, { version: version.slice(1) });
      assert.equal(request.request.retries, 0);
      const id = 77 + state.runs.length;
      state.runs.push({
        ...state.run,
        id,
        head_branch: state.task.ref,
        head_sha: state.head,
        status: state.nextRunStatus,
        conclusion: state.nextRunConclusion,
        html_url: `https://github.com/radius-project/${state.task.repo}/actions/runs/${id}`
      });
      return { data: { workflow_run_id: id } };
    }
    if (route.endsWith("/{run_id}")) {
      state.calls.push({ route, request });
      const run = state.runs.find((entry) => entry.id === request.run_id);
      assert.ok(run, `unknown validation run ${request.run_id}`);
      return { data: { ...run } };
    }
    assert.ok(
      !route.endsWith("/rerun") && !route.endsWith("/rerun-failed-jobs"),
      "validation retries must dispatch a new complete workflow"
    );
    return remote(route, request);
  };
  return state;
}

for (const [releaseType, version, id] of [
  ["rc", "v0.61.0-rc.1", "docs-validation"],
  ["rc", "v0.61.0-rc.1", "sample-tests"],
  ["final", "v0.61.0", "sample-tests"],
  ["patch", "v0.61.1", "sample-tests"]
]) {
  test(`${releaseType} ${id} retries dispatch the current branch on the same receipt`, async () => {
    for (const conclusion of ["failure", "cancelled", "timed_out"]) {
      const state = validationFixture(releaseType, version, id);
      state.nextRunConclusion = conclusion;
      await assert.rejects(() => coordinateTask(state), /failed: .*commit b/);
      assert.equal(state.runs.length, 1, "initial failure must not loop");
      const receipt = structuredClone(state.deployments[0]);
      const originalRun = { ...state.runs[0] };
      state.head = "c".repeat(40);
      state.nextRunConclusion = "success";

      const result = await coordinateTask(state);

      assert.equal(result.runId, 78);
      assert.equal(result[commitField(state.task)], state.head);
      assert.deepEqual(state.runs[0], originalRun);
      assert.equal(state.runs[1].run_attempt, 1);
      assert.deepEqual(state.deployments, [receipt]);
      assert.equal(receipt.sha, state.sourceSha);
      assert.equal(receipt.payload.version, version);
      assert.equal(receipt.payload.ref, state.task.ref);
      assert.equal(state.statuses.at(-1).state, "success");
      assert.equal(state.statuses.at(-1).log_url, state.runs[1].html_url);
      assert.equal(
        state.statuses.at(-1).environment_url,
        `https://github.com/radius-project/${state.task.repo}/commit/${state.head}`
      );
      assert.equal(result.deploymentId, receipt.id);
      assert.equal(
        state.calls.filter(({ route }) => route.endsWith("/dispatches")).length,
        2
      );
      assert.ok(
        state.statuses.some(
          (status) =>
            status.state === "failure" &&
            status.log_url === originalRun.html_url
        )
      );
    }
  });
}

test("a fresh sample-test failure waits for the next resume before redispatching", async () => {
  const state = validationFixture();
  for (const runCount of [1, 2, 3]) {
    await assert.rejects(() => coordinateTask(state), /sample-tests failed/);
    assert.equal(state.runs.length, runCount);
    assert.equal(state.statuses.at(-1).log_url, state.runs.at(-1).html_url);
  }
});

test("pending and successful sample-test runs are reused even when edge advances", async () => {
  for (const status of ["queued", "in_progress"]) {
    const state = validationFixture();
    state.nextRunStatus = status;
    state.nextRunConclusion = null;
    let clock = 0;
    state.now = () => clock;
    state.deadline = 10;
    state.sleep = async (milliseconds) => {
      clock += milliseconds;
    };
    await assert.rejects(() => coordinateTask(state), /Timed out monitoring/);
    state.head = "c".repeat(40);
    clock = 0;
    await assert.rejects(() => coordinateTask(state), /Timed out monitoring/);
    assert.equal(state.runs.length, 1);

    state.runs[0].status = "completed";
    state.runs[0].conclusion = "success";
    const result = await coordinateTask(state);
    assert.equal(result.runId, 77);
    assert.equal(result.samplesCommit, "b".repeat(40));
    await coordinateTask(state);
    assert.equal(state.runs.length, 1, "a completed gate must not be repeated");
  }
});

test("a timed-out replacement remains bound for the next resume", async () => {
  const state = validationFixture();
  await assert.rejects(() => coordinateTask(state), /sample-tests failed/);
  state.head = "c".repeat(40);
  state.nextRunStatus = "in_progress";
  state.nextRunConclusion = null;
  let clock = 0;
  state.now = () => clock;
  state.deadline = 10;
  state.sleep = async (milliseconds) => {
    clock += milliseconds;
  };
  await assert.rejects(() => coordinateTask(state), /Timed out monitoring/);
  assert.equal(state.statuses.at(-1).log_url, state.runs[1].html_url);
  state.runs[1].status = "completed";
  state.runs[1].conclusion = "success";
  const result = await coordinateTask(state);
  assert.equal(result.runId, 78);
  assert.equal(result.samplesCommit, "c".repeat(40));
  assert.equal(state.runs.length, 2);
});

test("an explicitly rejected sample-test replacement can be dispatched on resume", async () => {
  for (const status of [403, 429]) {
    const state = validationFixture();
    await assert.rejects(() => coordinateTask(state), /sample-tests failed/);
    const remote = state.remote;
    state.remote = async (route, request) => {
      if (route.endsWith("/dispatches")) {
        state.calls.push({ route, request });
        throw Object.assign(new Error("replacement rejected"), { status });
      }
      return remote(route, request);
    };
    await assert.rejects(() => coordinateTask(state), /replacement rejected/);
    assert.equal(state.statuses.at(-1).state, "failure");
    assert.equal(state.statuses.at(-1).log_url, "");
    assert.match(
      state.statuses.at(-1).description,
      /Dispatch rejected with HTTP/
    );
    assert.equal(state.runs.length, 1);

    state.remote = remote;
    state.head = "c".repeat(40);
    state.nextRunConclusion = "success";
    const result = await coordinateTask(state);
    assert.equal(result.runId, 78);
    assert.equal(result.samplesCommit, "c".repeat(40));
    assert.equal(state.deployments.length, 1);
    assert.equal(
      state.calls.filter(({ route }) => route.endsWith("/dispatches")).length,
      3
    );
  }
});

test("uncertain sample-test replacement outcomes stop without another dispatch", async () => {
  for (const mode of [
    "lost-response",
    "server-error",
    "missing-run-id",
    "receipt-write"
  ]) {
    const state = validationFixture();
    await assert.rejects(() => coordinateTask(state), /sample-tests failed/);
    const remote = state.remote;
    const record = state.github.rest.repos.createDeploymentStatus;
    state.nextRunConclusion = "success";
    state.remote = async (route, request) => {
      const result = await remote(route, request);
      if (route.endsWith("/dispatches")) {
        if (mode === "lost-response") throw new Error("lost dispatch response");
        if (mode === "server-error")
          throw Object.assign(new Error("dispatch server error"), {
            status: 500
          });
        if (mode === "missing-run-id") return { data: {} };
      }
      return result;
    };
    if (mode === "receipt-write") {
      state.github.rest.repos.createDeploymentStatus = async (request) => {
        if (request.log_url?.endsWith("/78"))
          throw new Error("receipt unavailable");
        return record(request);
      };
    }
    await assert.rejects(
      () => coordinateTask(state),
      /lost dispatch response|dispatch server error|no run ID|receipt unavailable/
    );
    assert.equal(state.runs.length, 2, mode);
    assert.equal(state.statuses.at(-1).state, "queued");
    assert.equal(state.statuses.at(-1).log_url, "");
    state.remote = remote;
    state.github.rest.repos.createDeploymentStatus = record;
    await assert.rejects(
      () => coordinateTask(state),
      /Dispatch outcome unknown/
    );
    assert.equal(state.runs.length, 2, mode);
  }
});

test("an unresolved legacy sample-test rerun marker is not replaced blindly", async () => {
  const state = validationFixture();
  await assert.rejects(() => coordinateTask(state), /sample-tests failed/);
  state.statuses.push({
    id: state.statuses.length + 1,
    deployment_id: state.deployments[0].id,
    state: "queued",
    log_url: state.runs[0].html_url,
    description: "Retry after attempt 1"
  });
  let clock = 0;
  state.now = () => clock;
  state.deadline = 10;
  state.sleep = async (milliseconds) => {
    clock += milliseconds;
  };
  await assert.rejects(() => coordinateTask(state), /Timed out monitoring/);
  assert.equal(state.runs.length, 1);

  state.runs[0].run_attempt = 2;
  state.head = "c".repeat(40);
  state.nextRunConclusion = "success";
  const result = await coordinateTask(state);
  assert.equal(result.runId, 78);
  assert.equal(result.samplesCommit, "c".repeat(40));
});

test("replacement sample tests require the recorded workflow, event, ref and a commit", async () => {
  for (const mismatch of [
    { workflow_id: 99 },
    { event: "push" },
    { head_branch: "v0.61" },
    { head_sha: "edge" },
    { head_sha: null }
  ]) {
    const state = validationFixture();
    await assert.rejects(() => coordinateTask(state), /sample-tests failed/);
    state.nextRunConclusion = "success";
    const remote = state.remote;
    state.remote = async (route, request) => {
      const result = await remote(route, request);
      if (route.endsWith("/{run_id}") && request.run_id === 78)
        Object.assign(result.data, mismatch);
      return result;
    };
    await assert.rejects(
      () => coordinateTask(state),
      Object.hasOwn(mismatch, "head_sha") ?
        /no valid samples commit/
      : /does not match/
    );
    assert.notEqual(state.statuses.at(-1).state, "success");
    assert.equal(state.runs.length, 2);
  }
});

test("an accepted replacement receipt is reused after its response is lost", async () => {
  const state = validationFixture();
  await assert.rejects(() => coordinateTask(state), /sample-tests failed/);
  state.head = "c".repeat(40);
  state.nextRunConclusion = "success";
  const record = state.github.rest.repos.createDeploymentStatus;
  state.github.rest.repos.createDeploymentStatus = async (request) => {
    const result = await record(request);
    if (request.log_url?.endsWith("/78"))
      throw new Error("lost receipt response");
    return result;
  };
  await assert.rejects(() => coordinateTask(state), /lost receipt response/);
  state.github.rest.repos.createDeploymentStatus = record;
  const result = await coordinateTask(state);
  assert.equal(result.runId, 78);
  assert.equal(result.samplesCommit, "c".repeat(40));
  assert.equal(state.runs.length, 2);
  assert.equal(state.deployments.length, 1);
});

test("uses native dispatch run IDs and resumes without duplicate work", async () => {
  const state = fixture();
  const result = await coordinateTask(state);
  assert.equal(result.runId, 77);
  assert.equal(result.docsCommit, snapshots.docs);
  await coordinateTask(state);
  const dispatches = state.calls.filter((call) =>
    call.route.endsWith("/dispatches")
  );
  assert.equal(dispatches.length, 1);
  assert.equal(
    dispatches[0].request.headers["X-GitHub-Api-Version"],
    "2026-03-10"
  );
  assert.equal(dispatches[0].request.request.retries, 0);
  assert.deepEqual(dispatches[0].request.inputs, {
    version: "0.61.0",
    commit: snapshots.docs
  });
  assert.deepEqual(state.deployments[0].required_contexts, []);
  assert.equal(state.deployments[0].auto_merge, false);
  assert.equal(state.deployments[0].environment, "release-coordination");
  assert.equal(
    state.deployments[0].task,
    "release-coordination:v0.61.0:docs-release"
  );
  assert.equal(
    state.statuses.at(-1).environment_url,
    "https://github.com/radius-project/docs/tree/v0.61"
  );
});

test("a release must branch vX.Y from the validated snapshot and keep edge as the default branch", async () => {
  for (const [field, value, message] of [
    ["defaultBranch", "v0.61", /default branch is v0.61, not edge/],
    // A channel cut from a newer edge commit still contains the snapshot.
    ["mergeBase", "e".repeat(40), /not published from validated commit d{40}/],
    ["comparison", "identical", /not published from validated commit/],
    ["comparison", "behind", /not published from validated commit/]
  ]) {
    const state = fixture();
    state[field] = value;
    await assert.rejects(() => coordinateTask(state), message);
    assert.notEqual(state.statuses.at(-1).state, "success");
    state[field] = fixture()[field];
    await coordinateTask(state);
    assert.equal(state.statuses.at(-1).state, "success");
    assert.equal(
      state.calls.filter((call) => call.route.endsWith("/dispatches")).length,
      1,
      "verification failures resume the same run"
    );
    assert.ok(
      state.calls.some(
        ({ route, request }) =>
          route.endsWith("/compare/{basehead}") &&
          request.basehead === "edge...v0.61"
      )
    );
  }
  // edge advancing after publication leaves the branch point unchanged.
  const state = fixture();
  state.comparison = "diverged";
  await coordinateTask(state);
  assert.equal(state.statuses.at(-1).state, "success");
});

test("uncertain dispatch fails closed and cannot be repeated by resume", async () => {
  const state = fixture();
  const remote = state.remote;
  state.remote = async (route, request) => {
    if (route.endsWith("/dispatches"))
      throw new Error("lost response after acceptance");
    return remote(route, request);
  };
  await assert.rejects(() => coordinateTask(state), /lost response/);
  state.remote = remote;
  await assert.rejects(() => coordinateTask(state), /outcome unknown/);
  assert.equal(
    state.calls.some((call) => call.route.endsWith("/dispatches")),
    false
  );
});

test("an explicitly rejected dispatch can be dispatched again on resume", async () => {
  for (const status of [403, 429]) {
    const state = fixture();
    const remote = state.remote;
    state.remote = async (route, request) => {
      if (route.endsWith("/dispatches")) {
        state.calls.push({ route, request });
        throw Object.assign(new Error("dispatch rejected"), { status });
      }
      return remote(route, request);
    };
    await assert.rejects(() => coordinateTask(state), /dispatch rejected/);
    assert.equal(state.statuses.at(-1).state, "failure", `${status}`);
    state.remote = remote;
    const result = await coordinateTask(state);
    assert.equal(result.runId, 77, `${status}`);
    assert.equal(
      state.calls.filter((call) => call.route.endsWith("/dispatches")).length,
      2,
      `${status}`
    );
  }
});

test("failed downstream work retries the same run ID", async () => {
  const state = fixture();
  state.run.conclusion = "failure";
  await assert.rejects(() => coordinateTask(state), /docs-release failed/);
  await coordinateTask(state);
  assert.equal(state.run.run_attempt, 2);
  assert.equal(
    state.calls.filter((call) => call.route.endsWith("/dispatches")).length,
    1
  );
  assert.equal(
    state.calls.filter((call) => call.route.endsWith("/rerun-failed-jobs"))
      .length,
    1
  );
});

test("an explicitly rejected rerun can be requested again on resume", async () => {
  for (const status of [403, 429]) {
    const state = fixture();
    const remote = state.remote;
    state.run.conclusion = "failure";
    await assert.rejects(() => coordinateTask(state), /docs-release failed/);
    state.remote = async (route, request) => {
      if (route.endsWith("/rerun-failed-jobs")) {
        state.calls.push({ route, request });
        throw Object.assign(new Error("rerun rejected"), { status });
      }
      return remote(route, request);
    };
    await assert.rejects(() => coordinateTask(state), /rerun rejected/);
    assert.equal(state.statuses.at(-1).state, "failure", `${status}`);
    state.remote = remote;
    await coordinateTask(state);
    assert.equal(state.run.run_attempt, 2, `${status}`);
    assert.equal(
      state.calls.filter((call) => call.route.endsWith("/rerun-failed-jobs"))
        .length,
      2,
      `${status}`
    );
  }
});

test("an uncertain rerun outcome is never requested twice", async () => {
  const state = fixture();
  const remote = state.remote;
  let clock = 0;
  state.deadline = 10;
  state.now = () => clock;
  state.sleep = async () => {
    clock += 10;
  };
  state.run.conclusion = "failure";
  await assert.rejects(() => coordinateTask(state), /docs-release failed/);
  state.remote = async (route, request) => {
    if (route.endsWith("/rerun-failed-jobs")) {
      state.calls.push({ route, request });
      throw new Error("lost response after acceptance");
    }
    return remote(route, request);
  };
  await assert.rejects(() => coordinateTask(state), /lost response/);
  assert.equal(state.statuses.at(-1).description, "Retry after attempt 1");
  await assert.rejects(() => coordinateTask(state), /Timed out monitoring/);
  assert.equal(
    state.calls.filter((call) => call.route.endsWith("/rerun-failed-jobs"))
      .length,
    1
  );
});

test("rejects a conflicting source, snapshot or ref and a receipt pointing to another workflow", async () => {
  const state = fixture();
  await coordinateTask(state);
  state.sourceSha = "b".repeat(40);
  await assert.rejects(() => coordinateTask(state), /Conflicting/);
  state.sourceSha = "a".repeat(40);
  state.task = coordinationTasks("final", state.version, {
    ...snapshots,
    docs: "e".repeat(40)
  })[0];
  await assert.rejects(() => coordinateTask(state), /Conflicting/);
  state.task = { ...coordinationTasks("final", state.version, snapshots)[0] };
  state.deployments[0].payload.ref = "v0.61";
  await assert.rejects(() => coordinateTask(state), /Conflicting/);
  state.deployments[0].payload.ref = "edge";
  state.run.workflow_id = 88;
  await assert.rejects(() => coordinateTask(state), /does not match/);
});

test("final preparation rejects an RC without complete coordination receipts", async () => {
  const state = fixture();
  await assert.rejects(
    () =>
      checkReleaseCandidate({
        ...state,
        plan: {
          releaseType: "final",
          version: "v0.61.0",
          previousVersion: "v0.61.0-rc.1"
        }
      }),
    /docs-validation is not verified/
  );
  assert.deepEqual(
    await checkReleaseCandidate({ ...state, plan: { releaseType: "patch" } }),
    {}
  );
});

test("final preparation returns the RC's validated snapshots and rejects a later failure", async () => {
  const candidate = "v0.61.0-rc.1";
  const plan = {
    releaseType: "final",
    version: "v0.61.0",
    previousVersion: candidate
  };
  let state = fixture();
  recordCandidate(state, candidate);
  assert.deepEqual(await checkReleaseCandidate({ ...state, plan }), snapshots);
  state.statuses.push({
    id: 2000,
    deployment_id: state.deployments[1].id,
    state: "failure"
  });
  await assert.rejects(
    () => checkReleaseCandidate({ ...state, plan }),
    /sample-tests is not verified/
  );

  for (const environmentUrl of [
    undefined,
    "",
    "https://github.com/radius-project/docs/pull/5",
    "https://github.com/radius-project/samples/commit/" + "d".repeat(40),
    "https://github.com/radius-project/docs/commit/edge"
  ]) {
    state = fixture();
    recordCandidate(state, candidate);
    state.statuses[0].environment_url = environmentUrl;
    await assert.rejects(
      () => checkReleaseCandidate({ ...state, plan }),
      /docs-validation recorded no validated docs commit/
    );
  }
});

test("later final gates require the plan to pin exactly the RC's validated snapshots", async () => {
  const candidate = "v0.61.0-rc.1";
  const plan = {
    releaseType: "final",
    version: "v0.61.0",
    previousVersion: candidate
  };
  const state = fixture();
  recordCandidate(state, candidate);
  // Preparation reads the snapshots before the plan exists.
  assert.deepEqual(await checkReleaseCandidate({ ...state, plan }), snapshots);
  await assert.rejects(
    () => checkReleaseCandidate({ ...state, plan, requirePins: true }),
    /no valid docsSourceCommit; rerun Prepare Release/
  );
  const pinned = {
    ...plan,
    docsSourceCommit: snapshots.docs,
    samplesSourceCommit: snapshots.samples
  };
  assert.deepEqual(
    await checkReleaseCandidate({ ...state, plan: pinned, requirePins: true }),
    snapshots
  );
  for (const change of [
    { samplesSourceCommit: "e".repeat(40) },
    { docsSourceCommit: "edge" }
  ]) {
    await assert.rejects(
      () =>
        checkReleaseCandidate({
          ...state,
          plan: { ...pinned, ...change },
          requirePins: true
        }),
      /pins samples e{40}, but v0\.61\.0-rc\.1 validated 5{40}|no valid docsSourceCommit/
    );
  }
  // A receipt replaced after approval no longer matches the approved pin.
  state.statuses.push({
    id: 2000,
    deployment_id: state.deployments[0].id,
    state: "success",
    environment_url: `https://github.com/radius-project/docs/commit/${"e".repeat(40)}`
  });
  await assert.rejects(
    () => checkReleaseCandidate({ ...state, plan: pinned, requirePins: true }),
    /pins docs d{40}, but v0\.61\.0-rc\.1 validated e{40}; cut another RC/
  );
});

test("a successful validation is final even if its remote run is rerun later", async () => {
  const state = validationFixture();
  state.nextRunConclusion = "success";
  const first = await coordinateTask(state);
  assert.equal(first.samplesCommit, "b".repeat(40));
  // Someone reruns the remote run and it fails; edge has also advanced.
  state.runs[0].run_attempt = 2;
  state.runs[0].conclusion = "failure";
  state.head = "c".repeat(40);
  const statuses = state.statuses.length;
  const result = await coordinateTask(state);
  assert.deepEqual(result, first);
  assert.equal(state.statuses.length, statuses, "the receipt is not rewritten");
  assert.equal(state.runs.length, 1, "no replacement run is dispatched");
});

test("monitor timeout retains exact run correlation for the next resume", async () => {
  const state = fixture();
  let clock = 0;
  state.deadline = 10;
  state.now = () => clock;
  state.sleep = async () => {
    clock += 10;
  };
  state.run.status = "in_progress";
  await assert.rejects(() => coordinateTask(state), /Timed out monitoring/);
  assert.equal(state.statuses.at(-1).log_url, state.run.html_url);
  state.run.status = "completed";
  await coordinateTask(state);
  assert.equal(
    state.calls.filter((call) => call.route.endsWith("/dispatches")).length,
    1
  );
});

test("Prepare Release reads both validated RC snapshots into its step outputs", async (t) => {
  const workflow = (
    await readFile(
      new URL("../workflows/prepare-release.yaml", import.meta.url),
      "utf8"
    )
  ).replace(/\r\n/g, "\n");
  const step = workflow.match(
    /        id: content-snapshots\n[\s\S]*?          script: \|\n([\s\S]*?)(?=\n\n      - name:)/
  );
  assert.ok(step, "the snapshot step must exist");
  assert.match(step[0], /          INPUT_MODE: read-rc\n/);
  assert.match(
    workflow,
    /DOCS_SOURCE_COMMIT: \$\{\{ steps\.content-snapshots\.outputs\.docs-commit \}\}/
  );
  assert.match(
    workflow,
    /SAMPLES_SOURCE_COMMIT: \$\{\{ steps\.content-snapshots\.outputs\.samples-commit \}\}/
  );
  const AsyncFunction = Object.getPrototypeOf(async function () {}).constructor;
  const stepScript = new AsyncFunction(
    "github",
    "context",
    "core",
    "process",
    step[1].replace(/^            /gm, "")
  );
  const directory = await mkdtemp(path.join(os.tmpdir(), "read-rc-"));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const state = fixture();
  const candidate = "v0.61.0-rc.1";
  recordCandidate(state, candidate);
  const env = {
    INPUT_MODE: "read-rc",
    VERSION: "v0.61.0",
    RELEASE_CANDIDATE: candidate,
    RUNNER_TEMP: directory,
    GITHUB_WORKSPACE: new URL("../../", import.meta.url).href.replace(/\/$/, "")
  };
  const outputs = {};
  // Like actions/core, inputs come from INPUT_* variables the step may set.
  const core = {
    getInput: (name, options) => {
      const value = env[`INPUT_${name}`] ?? "";
      if (options?.required && !value) throw new Error(`Missing ${name}`);
      return value;
    },
    setOutput: (name, value) => {
      outputs[name] = value;
    }
  };
  await stepScript(state.github, state.context, core, { env });
  assert.deepEqual(outputs, {
    "docs-commit": snapshots.docs,
    "samples-commit": snapshots.samples
  });

  // An RC without a validated receipt yields no snapshot to pin.
  const missing = fixture();
  await assert.rejects(
    () => stepScript(missing.github, missing.context, core, { env }),
    /docs-validation is not verified/
  );
});

test("a final publishes its RC's snapshots, not newer edge, and then tests the stable branch", async (t) => {
  const directory = await mkdtemp(
    path.join(os.tmpdir(), "coordinate-release-")
  );
  t.after(() => rm(directory, { recursive: true, force: true }));
  const state = fixture();
  state.remote = downstreamRemote(state);
  state.github.rest.repos.listReleases = async () => [
    { tag_name: "v0.63.0-rc.1", draft: false },
    { tag_name: "v0.63.0", draft: false }
  ];
  const coordinate = async (plan) => {
    const planFile = path.join(directory, `${plan.version}.json`);
    await writeFile(planFile, JSON.stringify(plan));
    const outputs = {};
    state.core = {
      getInput: (name) =>
        ({ PLAN_FILE: planFile, SOURCE_SHA: state.sourceSha })[name] ?? "",
      setOutput: (name, value) => {
        outputs[name] = value;
      }
    };
    try {
      await coordinateRelease(state);
    } finally {
      state.results = outputs.results && JSON.parse(outputs.results);
    }
  };

  state.heads = {
    "docs:edge": snapshots.docs,
    "samples:edge": snapshots.samples
  };
  await coordinate({ version: "v0.63.0-rc.1", releaseType: "rc" });
  assert.deepEqual(
    state.results.map(({ name, docsCommit, samplesCommit }) => [
      name,
      docsCommit ?? samplesCommit
    ]),
    [
      ["docs-validation", snapshots.docs],
      ["sample-tests", snapshots.samples]
    ]
  );

  // edge moves on after the RC; the final must not pick that content up.
  state.heads = {
    "docs:edge": "e".repeat(40),
    "samples:edge": "e".repeat(40),
    "samples:v0.63": "f".repeat(40)
  };
  state.dispatches.length = 0;
  state.conclusions["samples:release.yaml"] = "failure";
  const final = {
    version: "v0.63.0",
    releaseType: "final",
    previousVersion: "v0.63.0-rc.1",
    docsSourceCommit: snapshots.docs,
    samplesSourceCommit: snapshots.samples
  };
  // A final without approved pins cannot be coordinated.
  await assert.rejects(
    () =>
      coordinate({
        version: final.version,
        releaseType: "final",
        previousVersion: final.previousVersion
      }),
    /rerun Prepare Release/
  );
  assert.deepEqual(state.dispatches, []);
  await assert.rejects(() => coordinate(final), /wait for the samples release/);
  assert.deepEqual(
    state.dispatches.map(({ repo, workflow_id, ref, inputs }) => [
      repo,
      workflow_id,
      ref,
      inputs
    ]),
    [
      [
        "docs",
        "release.yaml",
        "edge",
        { version: "0.63.0", commit: snapshots.docs }
      ],
      [
        "samples",
        "release.yaml",
        "edge",
        { version: "0.63.0", commit: snapshots.samples }
      ]
    ]
  );
  assert.equal(
    state.results.find(({ name }) => name === "sample-tests").state,
    "incomplete"
  );

  // Resume reruns the failed publication job; only then do final tests start.
  delete state.conclusions["samples:release.yaml"];
  state.dispatches.length = 0;
  await coordinate(final);
  assert.equal(
    state.calls.filter(({ route }) => route.endsWith("/rerun-failed-jobs"))
      .length,
    1
  );
  assert.deepEqual(
    state.dispatches.map(({ repo, workflow_id, ref, inputs }) => [
      repo,
      workflow_id,
      ref,
      inputs
    ]),
    [["samples", "test.yaml", "v0.63", { version: "0.63.0" }]]
  );
  assert.equal(
    state.results.find(({ name }) => name === "sample-tests").samplesCommit,
    "f".repeat(40)
  );
});
