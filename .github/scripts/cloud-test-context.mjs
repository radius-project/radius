import { createHash } from "node:crypto";

const repository = "radius-project/radius";
const shaPattern = /^[0-9a-f]{40}$/;

function requireValue(condition, message) {
  if (!condition) {
    throw new Error(message);
  }
}

export async function setup({ github, context, core }) {
  requireValue(
    context.payload.repository?.full_name === repository,
    "Cloud tests require the canonical repository"
  );
  const repo = { owner: "radius-project", repo: "radius" };
  const { data: main } = await github.rest.repos.getBranch({
    ...repo,
    branch: "main"
  });
  requireValue(
    main.protected && shaPattern.test(main.commit?.sha),
    "The uploader must come from protected main"
  );

  let sourceRepository = repository;
  let sourceSHA = main.commit.sha;
  let baseSHA = "";
  let prNumber = "";
  let deImage = "ghcr.io/radius-project/deployment-engine";
  let deTag = "edge";
  const event = context.eventName;
  if (event === "pull_request_target") {
    requireValue(
      context.ref === "refs/heads/main",
      "The PR workflow must run from protected main"
    );
    const pr = context.payload.pull_request;
    requireValue(
      Number.isSafeInteger(pr?.number) && pr.number > 0,
      "Invalid PR number"
    );
    const stack = pr.stack;
    const targetRef = stack == null ? pr.base?.ref : stack.base?.ref;
    requireValue(
      pr?.base?.repo?.full_name === repository &&
        typeof targetRef === "string" &&
        /^(main|features\/.+|release\/.+)$/.test(targetRef),
      "Unexpected PR base"
    );
    if (stack != null) {
      requireValue(
        Number.isSafeInteger(stack.number) &&
          stack.number > 0 &&
          Number.isSafeInteger(stack.size) &&
          stack.size > 0 &&
          Number.isSafeInteger(stack.position) &&
          stack.position > 0 &&
          stack.position <= stack.size &&
          typeof stack.base?.sha === "string" &&
          shaPattern.test(stack.base?.sha) &&
          pr.head?.repo?.full_name === repository &&
          typeof pr.head.ref === "string" &&
          pr.head.ref.length > 0 &&
          typeof pr.base.ref === "string" &&
          pr.base.ref.length > 0,
        "Invalid native PR stack"
      );
      // Only verified native stack membership can substitute the ultimate target for the direct base.
      // Verify the event snapshot; never replace the approved candidate with live head.
      const sameRevision = (live) =>
        live?.number === pr.number &&
        live.state === "open" &&
        live.head?.repo?.full_name === pr.head.repo.full_name &&
        live.head?.ref === pr.head.ref &&
        live.head?.sha === pr.head.sha &&
        live.base?.repo?.full_name === repository &&
        live.base?.ref === pr.base.ref &&
        live.base?.sha === pr.base.sha;
      const sameStack = (live) =>
        live?.number === stack.number &&
        live.position === stack.position &&
        live.size === stack.size &&
        live.base?.ref === stack.base.ref &&
        live.base?.sha === stack.base.sha;
      const mismatch =
        "Native PR stack changed or does not match the event; start a fresh run";
      const { data: live } = await github.rest.pulls.get({
        ...repo,
        pull_number: pr.number
      });
      requireValue(
        sameRevision(live) && (live.stack == null || sameStack(live.stack)),
        mismatch
      );
      // GET /pulls/{number} can return `stack: null` for a stack member, but the
      // list endpoint returns it. Head and base identify at most one open PR.
      const { data: listed } = await github.rest.pulls.list({
        ...repo,
        state: "open",
        head: `${repo.owner}:${pr.head.ref}`,
        base: pr.base.ref,
        per_page: 2
      });
      requireValue(
        Array.isArray(listed) &&
          listed.length === 1 &&
          sameRevision(listed[0]) &&
          sameStack(listed[0].stack),
        mismatch
      );
    }
    const { data: base } = await github.rest.repos.getBranch({
      ...repo,
      branch: targetRef
    });
    requireValue(base.protected, "The PR target branch must be protected");
    sourceRepository = pr.head?.repo?.full_name;
    sourceSHA = pr.head?.sha;
    baseSHA = pr.base.sha;
    requireValue(shaPattern.test(baseSHA), "Invalid PR base SHA");
    prNumber = String(pr.number);
  } else if (event === "merge_group") {
    const group = context.payload.merge_group;
    requireValue(
      group?.base_ref === "refs/heads/main" &&
        group.head_sha === context.sha &&
        context.ref.startsWith("refs/heads/gh-readonly-queue/main/"),
      "Unexpected merge-group source"
    );
    sourceSHA = context.sha;
  } else {
    requireValue(
      ["schedule", "repository_dispatch", "workflow_dispatch"].includes(
        event
      ) && context.ref === "refs/heads/main",
      "Dispatch the controller from protected main, not a candidate branch"
    );
    if (event === "workflow_dispatch") {
      const branch = context.payload.inputs?.branch;
      requireValue(
        typeof branch === "string" &&
          branch.length > 0 &&
          branch.length <= 255 &&
          !/[\u0000-\u0020\u007f]/u.test(branch),
        "A valid source branch is required"
      );
      const { data: source } = await github.rest.repos.getBranch({
        ...repo,
        branch
      });
      sourceSHA = source.commit?.sha;
    }
    if (event === "repository_dispatch") {
      requireValue(
        context.payload.action === "deployment-engine.run-functional-tests",
        "Unexpected repository dispatch"
      );
      deImage = context.payload.client_payload?.dest_image;
      deTag = context.payload.client_payload?.tag;
      requireValue(
        deImage === "ghcr.io/radius-project/deployment-engine" &&
          typeof deTag === "string" &&
          /^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$/.test(deTag),
        "Invalid deployment-engine reference"
      );
    }
  }
  requireValue(
    typeof sourceRepository === "string" &&
      /^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(sourceRepository) &&
      shaPattern.test(sourceSHA),
    "The test source must identify an exact repository and commit"
  );
  let seed = `RADIUS|${context.sha}|${context.serverUrl}|${repository}|${context.runId}|${process.env.GITHUB_RUN_ATTEMPT}`;
  if (event === "schedule") {
    seed = `${context.runNumber}|${seed}`;
  }
  const uniqueID = `func${createHash("sha1").update(`${seed}\n`).digest("hex").slice(0, 10)}`;
  for (const [name, value] of Object.entries({
    UNIQUE_ID: uniqueID,
    PR_NUMBER: prNumber,
    CHECKOUT_REPO: sourceRepository,
    CHECKOUT_REF: sourceSHA,
    TRUSTED_SHA: main.commit.sha,
    RAD_CLI_ARTIFACT_NAME: "rad_cli_linux_amd64",
    DE_IMAGE: deImage,
    DE_TAG: deTag,
    BASE_SHA: baseSHA
  })) {
    core.setOutput(name, value);
  }
}

export function testStatus(needs) {
  const required = [
    "authorize",
    "setup",
    "changes",
    "announce",
    "build",
    "upload-ghcr",
    "upload-test-types",
    "tests"
  ];
  const results = required.map((name) => needs[name]?.result);
  const skipResult = needs["skip-tests"]?.result;
  if (results.includes("failure") || skipResult === "failure") {
    return "failure";
  }
  if (results.includes("cancelled") || skipResult === "cancelled") {
    return "cancelled";
  }
  if (results.slice(0, 3).some((result) => result !== "success")) {
    return "failure";
  }
  const onlyChanged = needs.changes.outputs?.only_changed;
  if (onlyChanged === "true") {
    return (
        skipResult === "success" &&
          results.slice(3).every((result) => result === "skipped")
      ) ?
        "success"
      : "failure";
  }
  return (
      onlyChanged === "false" &&
        skipResult === "skipped" &&
        results.every((result) => result === "success")
    ) ?
      "success"
    : "failure";
}
