// Copyright 2026 The Radius Authors. Licensed under the Apache License, Version 2.0.
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { setTimeout as sleep } from "node:timers/promises";
import { awsSource, git, requireCheck, verifyIntent } from "./aws-pin-plan.mjs";
import {
  createReleaseAppCommit,
  readReceipt,
  releaseBot,
  signedByReleaseApp,
  writeReceipt
} from "./aws-pin-receipt.mjs";
import { waitForWrittenState } from "./release-reconciliation.mjs";
import { verifyFinalInputs } from "./verify-aws-final-inputs.mjs";

const owner = "radius-project";
const repo = "bicep-types-aws";
const repository = `${owner}/${repo}`;
const actionsApp = 15368;
const buildCheck = "Build and test";
const sha = /^[a-f0-9]{40}$/;
// bicep-types-aws#407 (v0.63.0) was the last pin merged by the rebase-only controller.
const lastRebaseMerge = Date.parse("2026-12-04T22:49:02Z");

function assert(ok, message) {
  if (!ok) throw new Error(message);
}

async function getRef(github, branch) {
  try {
    const { data } = await github.rest.git.getRef({
      owner,
      repo,
      ref: `heads/${branch}`
    });
    assert(
      data.ref === `refs/heads/${branch}` && sha.test(data.object.sha),
      `Unexpected ref returned for ${branch}`
    );
    return data.object.sha;
  } catch (error) {
    if (error.status !== 404) throw error;
    return null;
  }
}

// Never update or force an existing ref. Recover a lost create response only
// when the two writers agree about what the branch was created for. GitHub
// can briefly return 404 for a ref it has just created, so absence is retried.
async function createRef(github, branch, commit, { log, wait }) {
  try {
    await github.rest.git.createRef({
      owner,
      repo,
      ref: `refs/heads/${branch}`,
      sha: commit
    });
  } catch (error) {
    const observed = await waitForWrittenState(
      async () => (await getRef(github, branch)) ?? undefined,
      {
        core: { info: log },
        sleep: wait,
        cause: error,
        failureError: error,
        description: `AWS branch ${branch}`
      }
    );
    if (observed !== commit) throw error;
  }
}

async function commitAt(github, ref) {
  return (await github.rest.repos.getCommit({ owner, repo, ref })).data;
}

function verifyContent(commit, parent, tree) {
  assert(
    commit.parents.length === 1 &&
      commit.parents[0].sha === parent &&
      commit.commit.tree.sha === tree,
    `AWS commit ${commit.sha} does not contain exactly the planned pin on ${parent}`
  );
}

function verifyProposal(commit, parent, tree) {
  verifyContent(commit, parent, tree);
  assert(
    signedByReleaseApp(commit),
    `AWS pin proposal ${commit.sha} is not signed by the release App`
  );
}

async function signedProposal(
  github,
  branch,
  parent,
  baseTree,
  product,
  tree,
  version,
  timing
) {
  const existing = await getRef(github, branch);
  if (existing) {
    const proposal = await commitAt(github, existing);
    verifyProposal(proposal, parent, tree);
    return proposal;
  }
  const { data: replacement } = await github.rest.git.createTree({
    owner,
    repo,
    base_tree: baseTree,
    tree: [{ path: "radius", mode: "160000", type: "commit", sha: product }]
  });
  assert(replacement.sha === tree, "GitHub returned an unexpected AWS tree");
  const head = await createReleaseAppCommit(
    github,
    { owner, repo },
    parent,
    tree,
    `chore(release): pin Radius for ${version}`
  );
  const proposal = await commitAt(github, head);
  verifyProposal(proposal, parent, tree);
  await createRef(github, branch, head, timing);
  return proposal;
}

async function findPull(github, branch, target) {
  const { data } = await github.rest.pulls.list({
    owner,
    repo,
    head: `${owner}:${branch}`,
    base: target,
    state: "all",
    per_page: 2
  });
  assert(data.length < 2, `Ambiguous AWS pin PR for ${branch}`);
  return data[0];
}

async function ensurePull(github, branch, target, head, product, version) {
  let pull = await findPull(github, branch, target);
  if (!pull) {
    try {
      ({ data: pull } = await github.rest.pulls.create({
        owner,
        repo,
        head: branch,
        base: target,
        title: `chore(release): pin Radius for ${version}`,
        body: `Prepare Release selected Radius \`${product}\` for \`${version}\`. Only the \`radius\` submodule changes.`
      }));
    } catch (error) {
      pull = await findPull(github, branch, target);
      if (!pull) throw error;
    }
  }
  assert(
    pull.user.login === releaseBot &&
      pull.head.repo?.full_name === repository &&
      pull.head.ref === branch &&
      pull.head.sha === head &&
      pull.base.repo.full_name === repository &&
      pull.base.ref === target,
    `Unexpected owner, head or base for AWS pin PR #${pull.number}`
  );
  return pull.number;
}

async function buildPassed(github, head) {
  const { data } = await github.rest.checks.listForRef({
    owner,
    repo,
    ref: head,
    check_name: buildCheck,
    filter: "latest",
    per_page: 100
  });
  assert(data.total_count <= 100, `Ambiguous AWS build results for ${head}`);
  const runs = data.check_runs.filter(
    (run) =>
      run.app?.id === actionsApp &&
      run.name === buildCheck &&
      run.head_sha === head
  );
  for (const run of runs) {
    if (run.status === "completed") {
      assert(
        run.conclusion === "success",
        `AWS ${buildCheck} ${run.conclusion}: ${run.html_url}`
      );
    }
  }
  return runs.length > 0 && runs.every((run) => run.conclusion === "success");
}

// The repository's squash default would use only the PR body, which has no
// DCO sign-off, so the proposal's own sign-off is passed through explicitly.
function squashMessage(proposal, pr) {
  const [subject, ...rest] = proposal.commit.message.trim().split("\n\n");
  const signoff = rest.join("\n\n");
  assert(
    /^Signed-off-by: radius-release\[bot\] <\d+\+radius-release\[bot\]@users\.noreply\.github\.com>$/.test(
      signoff
    ),
    `AWS pin proposal ${proposal.sha} has no release App sign-off`
  );
  return { title: `${subject} (#${pr})`, signoff };
}

// A squash merge by GitHub keeps the App-authored PR's author and signs the
// landed commit, so the tag target shows Verified. Rebase merges drop that
// signature, so the landed commit must prove it, not just carry the tree.
async function verifyLanded(github, pull, parent, tree, signoff) {
  assert(
    await buildPassed(github, pull.head.sha),
    `Missing successful AWS build for merged pin PR #${pull.number}`
  );
  assert(
    sha.test(pull.merge_commit_sha),
    `Missing landed SHA on AWS pin PR #${pull.number}`
  );
  const commit = await commitAt(github, pull.merge_commit_sha);
  verifyContent(commit, parent, tree);
  assert(
    signedByReleaseApp(commit),
    `AWS pin ${commit.sha} did not land as a verified commit authored by the release App`
  );
  assert(
    commit.commit.message.split("\n").includes(signoff),
    `AWS pin ${commit.sha} lost the release App sign-off`
  );
  return commit.sha;
}

// The actual merge parent may have raced the tip check, and a maintainer
// can edit the squash title. Neither identifies the original proposal.
async function adoptPin(github, target, pins, prefix, tree) {
  const pulls = await github.paginate(github.rest.pulls.list, {
    owner,
    repo,
    base: target,
    state: "closed",
    per_page: 100
  });
  const proposals = new Map(
    pulls
      .filter(
        (pr) =>
          pr.merged_at &&
          pr.user.login === releaseBot &&
          pr.head.repo?.full_name === repository &&
          pr.head.ref.startsWith(prefix)
      )
      .map((pr) => [pr.merge_commit_sha, pr])
  );
  // Prefer a replacement proposal, not an unrelated later same-tree commit.
  const landed = pins.findLast((pin) => proposals.has(pin));
  assert(
    landed,
    `AWS ${target} has the planned tree but no matching merged release App PR; verify the merge or restore the base tree through a reviewed PR, then resume the release`
  );
  const pull = proposals.get(landed);
  if (Date.parse(pull.merged_at) <= lastRebaseMerge) return landed;

  const proposal = await commitAt(github, pull.head.sha);
  const parent = proposal.parents[0]?.sha;
  assert(
    sha.test(parent) && pull.head.ref === prefix + parent.slice(0, 12),
    `Unexpected proposal branch for AWS pin PR #${pull.number}`
  );
  verifyProposal(proposal, parent, tree);
  const { signoff } = squashMessage(proposal, pull.number);
  return verifyLanded(github, pull, parent, tree, signoff);
}

async function land(github, pr, proposal, target, parent, tree, wait) {
  const args = { owner, repo, pull_number: pr };
  const head = proposal.sha;
  const { title, signoff } = squashMessage(proposal, pr);
  for (let attempt = 0; attempt < 75; attempt++) {
    const { data: pull } = await github.rest.pulls.get(args);
    assert(
      pull.head.sha === head && pull.base.ref === target,
      `AWS pin PR #${pr} changed`
    );
    if (pull.merged) {
      return verifyLanded(github, pull, parent, tree, signoff);
    }
    assert(
      pull.state === "open",
      `AWS pin PR #${pr} was closed without merging`
    );
    assert(
      (await getRef(github, target)) === parent,
      `AWS ${target} advanced during preparation`
    );
    assert(pull.mergeable_state !== "dirty", `AWS pin PR #${pr} conflicts`);
    if ((await buildPassed(github, head)) && pull.mergeable_state === "clean") {
      try {
        const { data } = await github.rest.pulls.merge({
          ...args,
          sha: head,
          merge_method: "squash",
          commit_title: title,
          commit_message: signoff
        });
        assert(data.merged, `AWS pin PR #${pr} did not merge`);
      } catch (error) {
        if ((await github.rest.pulls.get(args)).data.merged) continue;
        if (error.status !== 405) throw error;
        throw new Error(
          `AWS pin PR #${pr} was not squash-merged: ${error.message}. If GitHub rejected the merge method, the AWS release ruleset must allow squash merges.`,
          { cause: error }
        );
      }
      continue;
    }
    await wait(20_000);
  }
  throw new Error(
    `Timed out waiting for required checks or reviews: https://github.com/${repository}/pull/${pr}`
  );
}

// Read-only. The release branch may only hold the approved content: the
// captured tree, or that tree with the planned pin (which is then reused).
async function pinState(github, target, base, baseTree, tree, sourceRef) {
  const tip = await getRef(github, target);
  assert(
    tip || sourceRef === "main",
    `Captured AWS branch ${sourceRef} disappeared`
  );
  if (baseTree === tree) return { tip, pins: [base] };
  if (!tip) return { tip, parent: base };
  // Unpaged compare responses stop at 250 commits.
  let status;
  const commits = await github.paginate(
    github.rest.repos.compareCommitsWithBasehead,
    { owner, repo, basehead: `${base}...${tip}`, per_page: 100 },
    ({ data }) => ((status = data.status), data.commits)
  );
  assert(
    ["ahead", "identical"].includes(status),
    `AWS ${target} no longer descends from ${base}`
  );
  // Restoring the reviewed base retires any rejected pin before the revert.
  const restored = commits.findLastIndex((c) => c.commit.tree.sha === baseTree);
  const pins = commits
    .slice(restored + 1)
    .filter((c) => c.commit.tree.sha === tree)
    .map((c) => c.sha);
  if (pins.length) return { tip, pins };
  const tipTree =
    tip === base ? baseTree : (
      commits.find((c) => c.sha === tip)?.commit.tree.sha
    );
  assert(
    tipTree === baseTree,
    `AWS ${target} has changes outside the approved plan; revert them through a reviewed pull request, then resume the release`
  );
  return { tip, parent: tip };
}

export async function reconcile({
  github,
  base,
  baseTree,
  product,
  tree,
  channel,
  version,
  sourceRef,
  log,
  wait = sleep
}) {
  const target = `release/${channel}`;
  await requireCheck(github, repo, target, buildCheck);
  const { tip, pins, parent } = await pinState(
    github,
    target,
    base,
    baseTree,
    tree,
    sourceRef
  );
  if (!tip) await createRef(github, target, base, { log, wait });
  const prefix = `automation/radius-pin-${version}-${product.slice(0, 12)}-`;
  if (pins) {
    if (pins[0] === base) return base;
    return adoptPin(github, target, pins, prefix, tree);
  }
  const branch = prefix + parent.slice(0, 12);
  const proposal = await signedProposal(
    github,
    branch,
    parent,
    baseTree,
    product,
    tree,
    version,
    { log, wait }
  );
  const pr = await ensurePull(
    github,
    branch,
    target,
    proposal.sha,
    product,
    version
  );
  log(`AWS pin proposal: https://github.com/${repository}/pull/${pr}`);
  return land(github, pr, proposal, target, parent, tree, wait);
}

function parsePlan(raw) {
  return JSON.parse(
    execFileSync("yq", ["-o=json", ".", "-"], { input: raw, encoding: "utf8" })
  );
}

function blob(raw) {
  return execFileSync("git", ["hash-object", "--stdin"], {
    input: raw,
    encoding: "utf8"
  }).trim();
}

async function finalParity(github, plan, checkout) {
  const rc = plan.previousVersion;
  assert(
    /^v\d+\.\d+\.0-rc\.[1-9]\d*$/.test(rc) && rc.split("-")[0] === plan.version,
    "Final release does not reference its last validated RC"
  );
  const path = `.github/release-plans/${rc}.yaml`;
  const raw = execFileSync("git", ["show", `refs/tags/${rc}:${path}`]);
  const previous = parsePlan(raw);
  const prior = awsSource(previous);
  const lock =
    prior.radiusPin && (await readReceipt(github, previous, blob(raw)));
  assert(
    !prior.radiusPin || lock,
    "Last RC is missing its approved AWS pin receipt"
  );
  const landed = lock ? lock.landedCommit : prior.sourceCommit;
  assert(
    git(checkout, "rev-parse", `refs/tags/${rc}^{commit}`) === landed,
    "The AWS RC tag no longer identifies its validated inputs"
  );
  verifyFinalInputs({
    radius: ".",
    aws: checkout,
    rcPlan: previous,
    version: rc,
    product: plan.source.productCommit,
    landed,
    base: awsSource(plan).sourceCommit
  });
}

export default async function controller({ github, core, context }) {
  const mode = core.getInput("MODE", { required: true });
  assert(
    context.repo.owner === owner && context.repo.repo === "radius",
    "Unexpected release repository"
  );
  const raw = readFileSync(core.getInput("PLAN_FILE", { required: true }));
  const plan = parsePlan(raw),
    planBlob = blob(raw);
  const aws = awsSource(plan),
    base = aws.sourceCommit,
    product = plan.source.productCommit;
  const checkout = core.getInput("AWS_CHECKOUT");
  if (mode === "inspect" && plan.releaseType === "final")
    await finalParity(github, plan, checkout);
  if (!Object.hasOwn(aws, "radiusPin")) {
    assert(mode === "inspect", "Legacy plans cannot create an AWS pin record");
    core.setOutput("commit", base);
    return;
  }
  assert(
    /^v(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)(?:-rc\.[1-9]\d*)?$/.test(
      plan.version
    ) && plan.version.startsWith(`v${plan.channel}.`),
    "Invalid release version"
  );
  const branch = `automation/release-state-aws-${plan.version.slice(1)}`;
  if (mode === "inspect") {
    verifyIntent(checkout, aws, product);
    const rules = await github.paginate(
      "GET /repos/{owner}/{repo}/rules/branches/{branch}",
      { owner, repo: "radius", branch, per_page: 100 }
    );
    assert(
      ["update", "deletion"].every((type) =>
        rules.some((rule) => rule.type === type)
      ),
      `Protect ${branch} against updates and deletion before releasing`
    );
    await requireCheck(github, repo, `release/${plan.channel}`, buildCheck);
    const record = await readReceipt(github, plan, planBlob);
    if (!record) {
      try {
        await github.rest.git.getRef({
          owner,
          repo,
          ref: `tags/${plan.version}`
        });
        throw new Error(
          "AWS tag exists without its approved pin receipt; refusing to adopt it"
        );
      } catch (error) {
        if (error.status !== 404) throw error;
      }
      // Catch unplanned AWS release-branch changes before approval.
      await pinState(
        github,
        `release/${plan.channel}`,
        base,
        git(checkout, "rev-parse", `${base}^{tree}`),
        aws.radiusPin.expectedTree,
        aws.sourceRef
      );
    }
    // No releasable SHA until the approved pin is locked. The base is only a preflight input.
    core.setOutput("commit", record?.landedCommit ?? "");
    await core.summary
      .addRaw(
        `AWS ${plan.version}: base \`${base}\`, Radius product \`${product}\`, expected tree \`${aws.radiusPin.expectedTree}\`, receipt \`${branch}\`.`
      )
      .write();
    return;
  }
  assert(
    core.getInput("APP_SLUG") === "radius-release",
    "Unexpected release App identity"
  );
  if (mode === "pin") {
    verifyIntent(checkout, aws, product);
    const commit = await reconcile({
      github,
      base,
      baseTree: git(checkout, "rev-parse", `${base}^{tree}`),
      product,
      tree: aws.radiusPin.expectedTree,
      channel: plan.channel,
      version: plan.version,
      sourceRef: aws.sourceRef,
      log: core.info
    });
    core.setOutput("commit", commit);
  } else if (mode === "lock") {
    const record = await writeReceipt(
      github,
      plan,
      planBlob,
      core.getInput("LANDED_COMMIT", { required: true }),
      { core }
    );
    core.setOutput("commit", record.landedCommit);
  } else throw new Error(`Unknown AWS pin mode: ${mode}`);
}
