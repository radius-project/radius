import { readFile } from "node:fs/promises";
import { isDeepStrictEqual } from "node:util";

const apiVersion = "2026-03-10";
const versionPattern = /^v\d+\.\d+\.\d+(?:-rc\.[1-9]\d*)?$/;
// Every receipt lives in one environment. The version and task name identify
// a receipt, and the receipt is bound to the Radius source SHA, so releases do
// not create environments of their own.
const receiptEnvironment = "release-coordination";
const receiptTask = (version, task) =>
  `release-coordination:${version}:${task.id}`;
const commitPattern = /^[a-f0-9]{40}$/;
// docs and samples develop on edge, which stays their default branch. Releases
// never merge a stable branch back into it.
const developmentBranch = "edge";
// These runs test exactly the commit they ran on, and a rerun would keep that
// commit, so a failure is replaced by a fresh run on the current branch.
const validationTasks = new Set(["docs-validation", "sample-tests"]);
const commitFields = { docs: "docsCommit", samples: "samplesCommit" };

const channelBranch = (version) =>
  `v${version.slice(1).split(".").slice(0, 2).join(".")}`;

// An RC records the docs and samples commits it validated. Its final publishes
// those snapshots with release configuration; patches test the stable branch.
export function coordinationTasks(releaseType, version, snapshots = {}) {
  const inputs = { version: version.replace(/^v/, "") };
  const tests = (ref) => ({
    id: "sample-tests",
    repo: "samples",
    workflow: "test.yaml",
    ref,
    inputs
  });
  if (releaseType === "rc") {
    return [
      {
        id: "docs-validation",
        repo: "docs",
        workflow: "validate-release.yaml",
        ref: developmentBranch,
        inputs
      },
      tests(developmentBranch)
    ];
  }
  if (releaseType === "final") {
    for (const repo of ["docs", "samples"]) {
      if (!commitPattern.test(snapshots[repo] ?? ""))
        throw new Error(
          `A final publishes the ${repo} commit validated by its last RC`
        );
    }
    return [
      ...["docs", "samples"].map((repo) => ({
        id: `${repo}-release`,
        repo,
        workflow: "release.yaml",
        ref: developmentBranch,
        inputs: { ...inputs, commit: snapshots[repo] }
      })),
      tests(channelBranch(version))
    ];
  }
  return releaseType === "patch" ? [tests(channelBranch(version))] : [];
}

export async function tagCommit(github, context, version) {
  let {
    data: { object }
  } = await github.rest.git.getRef({ ...context.repo, ref: `tags/${version}` });
  for (let depth = 0; object.type === "tag" && depth < 5; depth++) {
    ({
      data: { object }
    } = await github.rest.git.getTag({ ...context.repo, tag_sha: object.sha }));
  }
  if (object.type !== "commit" || !/^[a-f0-9]{40}$/.test(object.sha))
    throw new Error(`Cannot resolve ${version} to a commit`);
  return object.sha;
}

async function deploymentFor(github, context, version, sourceSha, task) {
  const deployments = await github.paginate(github.rest.repos.listDeployments, {
    ...context.repo,
    environment: receiptEnvironment,
    task: receiptTask(version, task),
    per_page: 100
  });
  if (
    deployments.length > 1 ||
    deployments.some((entry) => entry.sha !== sourceSha)
  ) {
    throw new Error(
      `Conflicting coordination receipt for ${version} ${task.id}`
    );
  }
  return deployments[0];
}

function repositoryUrl(context, task) {
  return `${context.serverUrl ?? "https://github.com"}/${context.repo.owner}/${task.repo}`;
}

const commitUrl = (context, task, sha) =>
  `${repositoryUrl(context, task)}/commit/${sha}`;

async function latestStatus(github, context, deployment) {
  const statuses = await github.paginate(
    github.rest.repos.listDeploymentStatuses,
    {
      ...context.repo,
      deployment_id: deployment.id,
      per_page: 100
    }
  );
  return statuses.sort((left, right) => right.id - left.id)[0];
}

async function publishedRelease(github, context, version) {
  const releases = await github.paginate(github.rest.repos.listReleases, {
    ...context.repo,
    per_page: 100
  });
  const matches = releases.filter(
    (release) => release.tag_name === version && !release.draft
  );
  if (matches.length !== 1)
    throw new Error(`${version} is not a published release`);
  return matches[0];
}

// The approved final plan pins the docs and samples commits its last RC
// validated, so a later change to those receipts cannot change what ships.
const snapshotFields = {
  docs: "docsSourceCommit",
  samples: "samplesSourceCommit"
};

// Returns the docs and samples commits the final's last RC validated. Each
// successful validation receipt records its commit as the environment URL.
// With requirePins, the final plan must pin exactly those commits.
export async function checkReleaseCandidate({
  github,
  context,
  plan,
  requirePins = false
}) {
  if (plan.releaseType !== "final") return {};
  const version = plan.previousVersion;
  if (
    !/^v\d+\.\d+\.0-rc\.[1-9]\d*$/.test(version) ||
    version.split("-rc.")[0] !== plan.version
  ) {
    throw new Error("A final release requires the matching last validated RC");
  }
  await publishedRelease(github, context, version);
  const sourceSha = await tagCommit(github, context, version);
  const snapshots = {};
  for (const task of coordinationTasks("rc", version)) {
    const deployment = await deploymentFor(
      github,
      context,
      version,
      sourceSha,
      task
    );
    const status =
      deployment && (await latestStatus(github, context, deployment));
    if (
      status?.state !== "success" ||
      deployment.payload?.version !== version ||
      deployment.payload?.sourceSha !== sourceSha ||
      deployment.payload?.task?.id !== task.id
    ) {
      throw new Error(
        `${version}: ${task.id} is not verified; resume that RC before preparing the final release`
      );
    }
    const commit = recordedCommit(context, task, status);
    if (!commit) {
      throw new Error(
        `${version}: ${task.id} recorded no validated ${task.repo} commit; cut another RC`
      );
    }
    snapshots[task.repo] = commit;
  }
  for (const [repo, field] of Object.entries(snapshotFields)) {
    if (!requirePins && !Object.hasOwn(plan, field)) continue;
    if (!commitPattern.test(plan[field] ?? "")) {
      throw new Error(
        `The final plan has no valid ${field}; rerun Prepare Release`
      );
    }
    if (plan[field] !== snapshots[repo]) {
      throw new Error(
        `The final plan pins ${repo} ${plan[field]}, but ${version} validated ${snapshots[repo]}; cut another RC and prepare the final again`
      );
    }
  }
  return snapshots;
}

function recordedCommit(context, task, status) {
  const prefix = commitUrl(context, task, "");
  const commit =
    status?.environment_url?.startsWith(prefix) ?
      status.environment_url.slice(prefix.length)
    : "";
  return commitPattern.test(commit) ? commit : undefined;
}

export async function coordinateTask({
  github,
  remote,
  context,
  task,
  version,
  sourceSha,
  deadline,
  now = Date.now,
  sleep = (milliseconds) =>
    new Promise((resolve) => setTimeout(resolve, milliseconds))
}) {
  const call = (route, parameters = {}) =>
    remote(route, {
      owner: context.repo.owner,
      repo: task.repo,
      ...parameters,
      headers: { "X-GitHub-Api-Version": apiVersion },
      request: {
        retries: route.startsWith("POST") ? 0 : 5,
        timeout: Math.max(1, Math.min(30000, deadline - now()))
      }
    });
  let deployment = await deploymentFor(
    github,
    context,
    version,
    sourceSha,
    task
  );
  if (!deployment) {
    const request = {
      ...context.repo,
      ref: sourceSha,
      task: receiptTask(version, task),
      environment: receiptEnvironment,
      auto_merge: false,
      required_contexts: [],
      production_environment: false,
      transient_environment: false,
      payload: { version, sourceSha, task, ref: task.ref },
      request: { retries: 0 }
    };
    try {
      ({ data: deployment } =
        await github.rest.repos.createDeployment(request));
    } catch (error) {
      deployment = await deploymentFor(
        github,
        context,
        version,
        sourceSha,
        task
      );
      if (!deployment) throw error;
    }
  }
  if (
    deployment.sha !== sourceSha ||
    deployment.payload?.version !== version ||
    deployment.payload?.ref !== task.ref ||
    !isDeepStrictEqual(deployment.payload?.task, task)
  ) {
    throw new Error(
      `Conflicting coordination payload for ${version} ${task.id}`
    );
  }
  const latest = await latestStatus(github, context, deployment);
  // An explicitly rejected dispatch created no run, so resume may dispatch again.
  let status =
    latest?.description?.startsWith("Dispatch rejected with HTTP ") ?
      undefined
    : latest;
  const runPrefix = `${repositoryUrl(context, task)}/actions/runs/`;
  // A successful validation is final. Rerunning its remote run later cannot
  // change, or invalidate, the commit that the release validated.
  const validated =
    validationTasks.has(task.id) &&
    status?.state === "success" &&
    recordedCommit(context, task, status);
  if (
    validated &&
    status.log_url?.startsWith(runPrefix) &&
    /^\d+$/.test(status.log_url.slice(runPrefix.length))
  ) {
    return {
      name: task.id,
      state: "success",
      runId: Number(status.log_url.slice(runPrefix.length)),
      url: status.log_url,
      [commitFields[task.repo]]: validated,
      deploymentId: deployment.id
    };
  }
  const record = async (state, logUrl, description, environmentUrl) =>
    github.rest.repos.createDeploymentStatus({
      ...context.repo,
      deployment_id: deployment.id,
      state,
      auto_inactive: false,
      log_url: logUrl,
      description,
      environment_url: environmentUrl ?? ""
    });
  const ref = deployment.payload.ref;
  const { data: workflow } = await call(
    "GET /repos/{owner}/{repo}/actions/workflows/{workflow_id}",
    { workflow_id: task.workflow }
  );
  const dispatchRun = async () => {
    await record(
      "queued",
      "",
      "Dispatch requested; missing run URL requires reconciliation"
    );
    let data;
    try {
      ({ data } = await call(
        "POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches",
        {
          workflow_id: task.workflow,
          ref,
          inputs: task.inputs
        }
      ));
    } catch (error) {
      // A 4xx response proves no run was created; keep the marker otherwise.
      const httpStatus = Number(error?.status ?? error?.response?.status ?? 0);
      if (httpStatus >= 400 && httpStatus < 500) {
        await record(
          "failure",
          "",
          `Dispatch rejected with HTTP ${httpStatus}; resume to retry`
        );
      }
      throw error;
    }
    const runID = data.workflow_run_id;
    if (!Number.isSafeInteger(runID) || runID < 1)
      throw new Error(
        "Workflow dispatch returned no run ID; do not redispatch"
      );
    await record(
      "in_progress",
      `${runPrefix}${runID}`,
      "Monitoring exact dispatched run"
    );
    return runID;
  };
  let runID;
  if (status) {
    if (
      !status.log_url?.startsWith(runPrefix) ||
      !/^\d+$/.test(status.log_url.slice(runPrefix.length))
    ) {
      throw new Error(
        `Dispatch outcome unknown for deployment ${deployment.id}; bind its exact remote run URL before resuming. No duplicate was dispatched.`
      );
    }
    runID = Number(status.log_url.slice(runPrefix.length));
  } else {
    runID = await dispatchRun();
  }
  const getRun = async () => {
    const { data } = await call(
      "GET /repos/{owner}/{repo}/actions/runs/{run_id}",
      { run_id: runID }
    );
    if (
      data.workflow_id !== workflow.id ||
      data.head_branch !== ref ||
      data.event !== "workflow_dispatch"
    ) {
      throw new Error(
        `Run ${runID} does not match the recorded workflow and ref`
      );
    }
    if (validationTasks.has(task.id) && !commitPattern.test(data.head_sha))
      throw new Error(`Run ${runID} has no valid ${task.repo} commit`);
    if (task.runName && data.display_title !== task.runName)
      throw new Error(`Run ${runID} does not match '${task.runName}'`);
    return data;
  };
  let run = await getRun();
  let requiredAttempt =
    status?.description?.startsWith("Retry after attempt ") ?
      Number(status.description.slice(20)) + 1
    : 0;
  if (
    validationTasks.has(task.id) &&
    status &&
    status.state !== "success" &&
    run.status === "completed" &&
    run.conclusion !== "success" &&
    (!requiredAttempt || run.run_attempt >= requiredAttempt)
  ) {
    // Reruns retain old workflow code and content; dispatch once per resume
    // so the replacement validates the branch's current commit.
    runID = await dispatchRun();
    status = undefined;
    requiredAttempt = 0;
    run = await getRun();
  }
  if (
    run.status === "completed" &&
    !requiredAttempt &&
    status &&
    status.state !== "success" &&
    run.conclusion !== "success"
  ) {
    requiredAttempt = run.run_attempt + 1;
    await record(
      "queued",
      run.html_url,
      `Retry after attempt ${run.run_attempt}`
    );
    try {
      await call(
        "POST /repos/{owner}/{repo}/actions/runs/{run_id}/rerun-failed-jobs",
        { run_id: runID }
      );
    } catch (error) {
      // A 4xx response proves no attempt was created; keep the marker otherwise.
      const httpStatus = Number(error?.status ?? error?.response?.status ?? 0);
      if (httpStatus >= 400 && httpStatus < 500) {
        await record(
          "failure",
          run.html_url,
          `Rerun rejected with HTTP ${httpStatus}; resume to retry`
        );
      }
      throw error;
    }
  }
  while (run.status !== "completed" || run.run_attempt < requiredAttempt) {
    if (now() >= deadline)
      throw new Error(
        `Timed out monitoring ${run.html_url}; resume the same release`
      );
    await sleep(Math.min(10000, deadline - now()));
    run = await getRun();
  }
  if (run.conclusion !== "success") {
    await record(
      "failure",
      run.html_url,
      `Remote workflow concluded ${run.conclusion}`
    );
    throw new Error(
      `${task.id} failed: ${run.html_url}` +
        (validationTasks.has(task.id) ?
          ` (${task.repo} commit ${run.head_sha})`
        : "")
    );
  }
  let commit;
  let environmentUrl;
  if (validationTasks.has(task.id)) {
    commit = run.head_sha;
    environmentUrl = commitUrl(context, task, commit);
  } else if (task.workflow === "release.yaml") {
    const channel = channelBranch(version);
    commit = task.inputs.commit;
    const { data } = await call("GET /repos/{owner}/{repo}");
    if (data.default_branch !== developmentBranch) {
      throw new Error(
        `${task.repo} default branch is ${data.default_branch}, not ${developmentBranch}`
      );
    }
    // vX.Y must branch from the validated snapshot, not merely contain it:
    // a channel cut from a newer edge commit also descends from the snapshot.
    const { data: comparison } = await call(
      "GET /repos/{owner}/{repo}/compare/{basehead}",
      { basehead: `${developmentBranch}...${channel}` }
    );
    if (
      comparison.merge_base_commit?.sha !== commit ||
      !["ahead", "diverged"].includes(comparison.status)
    ) {
      throw new Error(
        `${task.repo} ${channel} is not published from validated commit ${commit}`
      );
    }
    environmentUrl = `${repositoryUrl(context, task)}/tree/${channel}`;
  }
  await record(
    "success",
    run.html_url,
    "Workflow and required destination verified",
    environmentUrl
  );
  return {
    name: task.id,
    state: "success",
    runId: runID,
    url: run.html_url,
    ...(commit ? { [commitFields[task.repo]]: commit } : {}),
    deploymentId: deployment.id
  };
}

export default async function coordinateRelease({
  github,
  remote = github.request,
  recipeRemote,
  context,
  core,
  now = Date.now,
  sleep
}) {
  const plan = JSON.parse(
    await readFile(core.getInput("PLAN_FILE", { required: true }), "utf8")
  );
  if (
    !versionPattern.test(plan.version) ||
    !["rc", "final", "patch"].includes(plan.releaseType)
  )
    throw new Error("Invalid release coordination plan");
  if (core.getInput("MODE") === "read-rc") {
    const snapshots = await checkReleaseCandidate({ github, context, plan });
    core.setOutput("docs-commit", snapshots.docs ?? "");
    core.setOutput("samples-commit", snapshots.samples ?? "");
    return;
  }
  if (core.getInput("MODE") === "check-rc") {
    await checkReleaseCandidate({ github, context, plan, requirePins: true });
    return;
  }
  const sourceSha = core.getInput("SOURCE_SHA", { required: true });
  if (!/^[a-f0-9]{40}$/.test(sourceSha))
    throw new Error("SOURCE_SHA must be a full commit");
  const release = await publishedRelease(github, context, plan.version);
  if ((await tagCommit(github, context, plan.version)) !== sourceSha)
    throw new Error("Release tag/source conflict");
  const tasks = coordinationTasks(
    plan.releaseType,
    plan.version,
    await checkReleaseCandidate({ github, context, plan, requirePins: true })
  );
  // Only new final plans opt in. Never infer a source for an older release.
  if (Object.hasOwn(plan, "recipeSourceCommit")) {
    if (
      plan.releaseType !== "final" ||
      !/^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.0$/.test(plan.version) ||
      context.ref !== `refs/tags/${plan.version}` ||
      release.draft !== false ||
      release.prerelease !== false ||
      !release.published_at
    )
      throw new Error("Bicep recipes require the verified public final tag");
    if (
      typeof plan.recipeSourceCommit !== "string" ||
      !/^[a-f0-9]{40}$/.test(plan.recipeSourceCommit)
    )
      throw new Error("Invalid recipeSourceCommit in the approved final plan");
    if (!recipeRemote) throw new Error("Missing Bicep recipe dispatch client");
    const identifier = `${plan.version}-${sourceSha}`;
    tasks.push({
      id: "bicep-recipes",
      repo: "resource-types-contrib",
      workflow: "publish-bicep-recipes.yaml",
      ref: "main",
      runName: `bicep-recipes / ${identifier}`,
      inputs: {
        release_version: plan.version.slice(1),
        recipe_source_commit: plan.recipeSourceCommit,
        release_identifier: identifier
      }
    });
  }
  const deadline = now() + 2400000;
  const results = [];
  for (const task of tasks) {
    try {
      if (
        plan.releaseType === "final" &&
        task.id === "sample-tests" &&
        results.find((result) => result.name === "samples-release")?.state !==
          "success"
      ) {
        throw new Error(
          "Final sample tests wait for the samples release; resume the same final afterward"
        );
      }
      if (now() >= deadline)
        throw new Error(
          "Coordination budget exhausted; resume the same release"
        );
      results.push(
        await coordinateTask({
          github,
          remote: task.id === "bicep-recipes" ? recipeRemote : remote,
          context,
          task,
          version: plan.version,
          sourceSha,
          deadline,
          now,
          sleep
        })
      );
    } catch (error) {
      results.push({
        name: task.id,
        state: "incomplete",
        recovery: error.message
      });
    }
  }
  core.setOutput("results", JSON.stringify(results));
  if (results.some((result) => result.state !== "success")) {
    throw new Error(
      results
        .filter((result) => result.recovery)
        .map((result) => result.recovery)
        .join("\n")
    );
  }
}
