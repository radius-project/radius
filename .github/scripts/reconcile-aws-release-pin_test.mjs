// Copyright 2026 The Radius Authors. Licensed under the Apache License, Version 2.0.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { capture, verifyIntent } from "./aws-pin-plan.mjs";
import controller, { reconcile } from "./reconcile-aws-release-pin.mjs";

const product = "b934a5984d5a6798f52643c8c4d0ad47bf535962";
const wrong = "6816fbfe9e9aeb84f7aba1046967061ce90f76c0";
const aws = "radius-project/bicep-types-aws";
const channel = "0.63",
  version = "v0.63.0-rc.1",
  target = `release/${channel}`;
const actor = { login: "radius-release[bot]", type: "Bot", id: 123 };

// Use actual Git objects for the input, signed proposal and squash merge.
// Only GitHub's identity/signature/rules and PR transport are simulated.
function fixture(t, state = "wrong") {
  const dir = mkdtempSync(join(tmpdir(), "aws-pin-test-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const git = (...args) =>
    execFileSync(
      "git",
      [
        "-c",
        "user.name=Fixture",
        "-c",
        "user.email=fixture@example.invalid",
        "-c",
        "commit.gpgsign=false",
        "-C",
        dir,
        ...args
      ],
      { encoding: "utf8" }
    ).trim();
  git("init", "--quiet", "-b", "main");
  writeFileSync(join(dir, "keep"), "original\n");
  git("add", "keep");
  if (state !== "legacy" && state !== "missing-config") {
    const url =
      state === "foreign-url" ?
        "https://github.com/attacker/radius"
      : "https://github.com/radius-project/radius";
    writeFileSync(
      join(dir, ".gitmodules"),
      `[submodule "radius"]\n\tpath = radius\n\turl = ${url}\n`
    );
    git("add", ".gitmodules");
  }
  if (state !== "legacy" && state !== "file")
    git(
      "update-index",
      "--add",
      "--cacheinfo",
      `160000,${state === "match" ? product : wrong},radius`
    );
  if (state === "file") {
    writeFileSync(join(dir, "radius"), "not a gitlink\n");
    git("add", "radius");
  }
  git("commit", "-qm", "base");
  if (state === "removed") {
    git("update-index", "--force-remove", "radius");
    git("commit", "-qm", "remove submodule");
  }
  const base = git("rev-parse", "HEAD");
  const siblings = [
    { name: "recipes", sourceCommit: "2".repeat(40) },
    { name: "dashboard", sourceCommit: "3".repeat(40) },
    {
      name: "bicep-types-aws",
      repository: aws,
      sourceRef: "main",
      sourceCommit: base
    }
  ];
  const config = {
    signed: true,
    actor,
    committer: "web-flow",
    landedSigned: true,
    landedActor: actor,
    landedCommitter: "web-flow",
    rules: true,
    build: "success",
    blockedPolls: 0,
    // createRef: "lost" writes then drops the response, "failed" never writes.
    refResponse: undefined,
    refStatus: 502,
    // A concurrent writer that created the ref at this SHA first.
    refWinner: undefined,
    refLag: 0,
    staleRef: undefined,
    staleReads: 0,
    waits: []
  };
  const calls = [];
  const pulls = [];
  const result = (data) => ({ data });
  const github = {
    paginate: async (route, params, map) =>
      map ? map(await route(params))
      : route === github.rest.pulls.list ? (await route(params)).data
      : params.repo === "radius" ? [{ type: "update" }, { type: "deletion" }]
      : config.rules ?
        [
          {
            type: "required_status_checks",
            parameters: {
              required_status_checks: [
                { context: "Build and test", integration_id: 15368 }
              ]
            }
          }
        ]
      : [],
    rest: {
      checks: {
        async listForRef({ ref, check_name }) {
          assert.ok(pulls.some((pr) => pr.head.sha === ref));
          assert.equal(check_name, "Build and test");
          if (config.blockedPolls-- > 0)
            return result({ total_count: 0, check_runs: [] });
          return result({
            total_count: 1,
            check_runs: [
              {
                app: { id: 15368 },
                name: check_name,
                head_sha: ref,
                status: "completed",
                conclusion: config.build,
                html_url: "https://example.invalid/build"
              }
            ]
          });
        }
      },
      git: {
        async getRef({ ref }) {
          if (`refs/${ref}` === config.staleRef && config.staleReads > 0) {
            config.staleReads--;
            throw Object.assign(new Error("not found"), { status: 404 });
          }
          const exists = git(
            "for-each-ref",
            "--format=%(objectname)",
            `refs/${ref}`
          );
          if (!exists)
            throw Object.assign(new Error("not found"), { status: 404 });
          return result({ ref: `refs/${ref}`, object: { sha: exists } });
        },
        async createRef({ ref, sha }) {
          calls.push("ref");
          const failure = Object.assign(new Error("ref response lost"), {
            status: config.refStatus
          });
          if (config.refResponse === "failed") throw failure;
          git("update-ref", ref, config.refWinner ?? sha, "0".repeat(40));
          config.staleRef = ref;
          config.staleReads = config.refLag;
          if (config.refResponse === "lost") throw failure;
        },
        async createTree({ base_tree, tree }) {
          assert.deepEqual(tree, [
            { path: "radius", type: "commit", mode: "160000", sha: product }
          ]);
          git("read-tree", base_tree);
          git("update-index", "--cacheinfo", `160000,${product},radius`);
          return result({ sha: git("write-tree") });
        },
        async createCommit({ tree, parents, message, ...args }) {
          calls.push("commit");
          assert.deepEqual(args, {
            owner: "radius-project",
            repo: "bicep-types-aws"
          });
          assert.match(message, /Signed-off-by: radius-release\[bot\]/);
          return result({
            sha: git("commit-tree", tree, "-p", parents[0], "-m", message)
          });
        }
      },
      users: { getByUsername: async () => result(actor) },
      repos: {
        getCommit: async ({ ref }) => {
          const landed = pulls.some((pr) => pr.merge_commit_sha === ref);
          return result({
            sha: ref,
            author: landed ? config.landedActor : config.actor,
            committer: {
              login: landed ? config.landedCommitter : config.committer
            },
            parents: [{ sha: git("rev-parse", `${ref}^`) }],
            commit: {
              message: git("log", "-1", "--format=%B", ref),
              tree: { sha: git("rev-parse", `${ref}^{tree}`) },
              verification: {
                verified: landed ? config.landedSigned : config.signed
              }
            }
          });
        },
        async compareCommitsWithBasehead({ basehead }) {
          const [from, to] = basehead.split("...");
          const ancestor = (a, b) => {
            try {
              git("merge-base", "--is-ancestor", a, b);
              return true;
            } catch {
              return false;
            }
          };
          const commits = git("rev-list", "--reverse", `${from}..${to}`)
            .split("\n")
            .filter(Boolean)
            .map((sha) => ({
              sha,
              commit: { tree: { sha: git("rev-parse", `${sha}^{tree}`) } }
            }));
          const status =
            from === to ? "identical"
            : ancestor(from, to) ? "ahead"
            : "diverged";
          return result({ status, total_commits: commits.length, commits });
        }
      },
      pulls: {
        async list({ head, base, state }) {
          // Only the detail endpoint includes the merged boolean.
          return result(
            pulls
              .filter(
                (pr) =>
                  (!head || head === `radius-project:${pr.head.ref}`) &&
                  pr.base.ref === base &&
                  (state === "all" || pr.state === state)
              )
              .map(({ merged, ...summary }) => summary)
          );
        },
        async create({ head, base }) {
          calls.push("pr");
          const pull = {
            user: actor,
            state: "open",
            number: 42 + pulls.length,
            mergeable_state: "clean",
            head: {
              ref: head,
              sha: git("rev-parse", head),
              repo: { full_name: aws }
            },
            base: { ref: base, repo: { full_name: aws } }
          };
          pulls.push(pull);
          return result(pull);
        },
        get: async ({ pull_number }) =>
          result(pulls.find((pr) => pr.number === pull_number)),
        async merge({
          pull_number,
          sha,
          merge_method,
          commit_title,
          commit_message
        }) {
          const pull = pulls.find((pr) => pr.number === pull_number);
          assert.equal(sha, pull.head.sha);
          assert.equal(merge_method, "squash");
          assert.equal(
            commit_title,
            `chore(release): pin Radius for ${version} (#${pull.number})`
          );
          assert.match(
            commit_message,
            /^Signed-off-by: radius-release\[bot\] <123\+radius-release\[bot\]@users\.noreply\.github\.com>$/
          );
          if (config.mergeStatus)
            throw Object.assign(new Error("Merge method not allowed"), {
              status: config.mergeStatus
            });
          calls.push("merge");
          let tip = git("rev-parse", `refs/heads/${target}`);
          if (config.advanceBeforeMerge) {
            const next = git(
              "commit-tree",
              `${tip}^{tree}`,
              "-p",
              tip,
              "-m",
              "concurrent change"
            );
            git("update-ref", `refs/heads/${target}`, next, tip);
            tip = next;
          }
          const tree = git(
            "rev-parse",
            `${config.badMerge ? tip : sha}^{tree}`
          );
          // GitHub's default would use the PR body; only the passed message is kept.
          const message =
            config.dropSignoff ? commit_title : (
              `${commit_title}\n\n${commit_message}`
            );
          const landed = git(
            "commit-tree",
            tree,
            "-p",
            tip,
            "-m",
            config.overrideMessage ?? message
          );
          git("update-ref", `refs/heads/${target}`, landed, tip);
          Object.assign(pull, {
            merged: true,
            merged_at: "2026-12-16T00:00:00Z",
            merge_commit_sha: landed,
            state: "closed"
          });
          if (config.dropResponse) throw new Error("response lost");
          return result({ merged: true });
        }
      }
    }
  };
  const plan = () =>
    capture(
      {
        channel,
        source: { productCommit: product },
        siblingRepositories: structuredClone(siblings)
      },
      dir
    );
  const approve = async (input = plan()) => {
    const source = input[2];
    if (!source.radiusPin) return source.sourceCommit;
    verifyIntent(dir, source, product);
    return reconcile({
      github,
      base,
      baseTree: git("rev-parse", `${base}^{tree}`),
      product,
      tree: source.radiusPin.expectedTree,
      channel,
      version,
      sourceRef: source.sourceRef,
      log() {},
      wait: async (milliseconds) => {
        config.waits.push(milliseconds);
      }
    });
  };
  // Commit on parent with the given keep content and optional Radius gitlink.
  const child = (parent, keep, link, message = "child") => {
    writeFileSync(join(dir, "keep"), keep);
    git("read-tree", parent);
    git("update-index", "keep");
    if (link) git("update-index", "--cacheinfo", `160000,${link},radius`);
    return git("commit-tree", git("write-tree"), "-p", parent, "-m", message);
  };
  return {
    plan,
    approve,
    child,
    config,
    calls,
    pulls,
    git,
    github,
    dir,
    siblings,
    base
  };
}

async function inspect(
  f,
  siblingRepositories,
  { releaseType = "rc", previousVersion } = {}
) {
  const file = join(f.dir, "plan.json");
  writeFileSync(
    file,
    JSON.stringify({
      schemaVersion: 2,
      version,
      channel,
      releaseType,
      ...(previousVersion ? { previousVersion } : {}),
      source: { productCommit: product },
      siblingRepositories
    })
  );
  const output = {};
  await controller({
    github: f.github,
    context: { repo: { owner: "radius-project", repo: "radius" } },
    core: {
      getInput: (key) =>
        ({ MODE: "inspect", PLAN_FILE: file, AWS_CHECKOUT: f.dir })[key],
      setOutput: (key, value) => {
        output[key] = value;
      },
      summary: { addRaw: () => ({ write: async () => {} }) }
    }
  });
  return output.commit;
}

test("inspection returns a legacy SHA but never the base as a pending pin's release SHA", async (t) => {
  const f = fixture(t);
  assert.equal(await inspect(f, f.siblings), f.base);
  assert.equal(await inspect(f, f.plan()), "");
  assert.deepEqual(f.calls, []);
});

test("legacy final inspection still validates the RC-to-final boundary", async (t) => {
  const f = fixture(t, "legacy");
  await assert.rejects(
    inspect(f, f.siblings, {
      releaseType: "final",
      previousVersion: "not-an-rc"
    }),
    /Final release does not reference its last validated RC/
  );
  assert.deepEqual(f.calls, []);
});

test("first RC corrects the wrong-repository SHA; replay adopts the exact signed squash result", async (t) => {
  const f = fixture(t);
  f.config.dropResponse = true;
  f.config.blockedPolls = 2;
  const frozen = f.plan();
  assert.equal(frozen[2].sourceCommit, f.base);
  assert.equal(frozen[2].radiusPin.productCommit, product);
  assert.deepEqual(f.calls, []);
  const landed = await f.approve(frozen);
  assert.equal(landed, f.git("rev-parse", target));
  assert.equal(f.git("rev-parse", `${landed}:radius`), product);
  assert.equal(f.git("rev-parse", `${landed}^`), f.base);
  assert.equal(f.git("diff", "--name-only", f.base, landed), "radius");
  assert.match(
    f.git("log", "-1", "--format=%B", landed),
    /^chore\(release\): pin Radius for v0\.63\.0-rc\.1 \(#42\)\n\nSigned-off-by: radius-release\[bot\] </
  );
  assert.deepEqual(frozen.slice(0, 2), f.siblings.slice(0, 2));
  assert.equal(frozen[2].sourceRef, "main");
  assert.equal(
    frozen[2].radiusPin.expectedTree,
    f.git("rev-parse", `${landed}^{tree}`)
  );
  // The PR head may have been deleted, and the protected branch may have
  // legitimately advanced after merge. Neither changes the approved tree.
  f.git(
    "update-ref",
    "-d",
    `refs/heads/automation/radius-pin-${version}-${product.slice(0, 12)}-${f.base.slice(0, 12)}`
  );
  const next = f.git(
    "commit-tree",
    `${landed}^{tree}`,
    "-p",
    landed,
    "-m",
    "later change"
  );
  f.git("update-ref", `refs/heads/${target}`, next);
  assert.equal(await f.approve(frozen), landed);
  assert.deepEqual(f.calls, ["ref", "commit", "ref", "pr", "merge"]);
});

test("a lost ref creation response is adopted once its lagging ref is visible", async (t) => {
  const f = fixture(t);
  f.config.refResponse = "lost";
  f.config.refLag = 2;
  const landed = await f.approve();
  assert.equal(f.git("rev-parse", `${landed}:radius`), product);
  assert.deepEqual(f.config.waits, [1000, 2000, 1000, 2000]);
});

for (const status of [409, 422]) {
  test(`an HTTP ${status} ref creation is adopted when the ref has the intended SHA`, async (t) => {
    const f = fixture(t);
    f.config.refResponse = "lost";
    f.config.refStatus = status;
    f.config.refLag = 1;
    const landed = await f.approve();
    assert.equal(f.git("rev-parse", `${landed}:radius`), product);
    assert.deepEqual(f.config.waits, [1000, 1000]);
  });
}

test("an HTTP 409 ref creation fails when another writer's ref has a different SHA", async (t) => {
  const f = fixture(t);
  f.git("branch", target, f.base);
  f.config.refResponse = "lost";
  f.config.refStatus = 409;
  f.config.refWinner = f.base;
  f.config.refLag = 1;
  await assert.rejects(f.approve(), /ref response lost/);
  assert.deepEqual(f.config.waits, [1000]);
  assert.ok(!f.calls.includes("pr"));
});

for (const status of [401, 403]) {
  test(`an HTTP ${status} ref creation fails without reading back`, async (t) => {
    const f = fixture(t);
    f.config.refResponse = "lost";
    f.config.refStatus = status;
    await assert.rejects(f.approve(), /ref response lost/);
    assert.deepEqual(f.config.waits, []);
    assert.deepEqual(f.calls, ["ref"]);
  });
}

test("a ref creation that never lands rethrows its error after waiting", async (t) => {
  const f = fixture(t);
  f.config.refResponse = "failed";
  await assert.rejects(f.approve(), /ref response lost/);
  assert.deepEqual(f.config.waits, [1000, 2000, 4000, 8000]);
  assert.deepEqual(f.calls, ["ref"]);
});

for (const state of ["match", "legacy", "file", "removed"]) {
  test(`frozen ${state} source cannot trigger an AWS write`, async (t) => {
    const f = fixture(t, state);
    if (state === "file" || state === "removed") assert.throws(f.plan);
    else {
      const frozen = f.plan();
      assert.equal(frozen[2].sourceCommit, f.base);
      if (state === "legacy") assert.equal(frozen[2].radiusPin, undefined);
      else {
        assert.deepEqual(f.calls, []);
        f.git("branch", target, f.base);
        assert.equal(await f.approve(frozen), f.base);
      }
    }
    assert.deepEqual(f.calls, []);
  });
}

for (const state of ["foreign-url", "missing-config"]) {
  test(`frozen ${state} Radius submodule mapping is rejected`, async (t) => {
    const f = fixture(t, state);
    assert.throws(f.plan, /Malformed radius submodule/);
    assert.deepEqual(f.calls, []);
  });
}

for (const [description, options, failure] of [
  ["unsigned proposal", { signed: false }, /not signed by the release App/],
  [
    "wrong author",
    { actor: { login: "someone", type: "User" } },
    /not signed by the release App/
  ],
  [
    "unexpected signer",
    { committer: "contributor" },
    /not signed by the release App/
  ],
  ["skipped required build", { build: "skipped" }, /Build and test skipped/],
  ["failed required build", { build: "failure" }, /Build and test failure/],
  [
    "missing required check",
    { rules: false },
    /Require the GitHub Actions check/
  ],
  ["landed tree differs", { badMerge: true }, /exactly the planned pin/]
]) {
  test(`no tagged AWS source on ${description}`, async (t) => {
    const f = fixture(t);
    Object.assign(f.config, options);
    await assert.rejects(f.approve(), failure);
    assert.equal(f.siblings[2].sourceCommit, f.base);
    if (!options.badMerge) assert.ok(!f.calls.includes("merge"));
    if (options.rules === false) assert.deepEqual(f.calls, []);
  });
}

for (const [description, options, failure] of [
  [
    "an unsigned squash",
    { landedSigned: false },
    /did not land as a verified commit authored by the release App/
  ],
  [
    "a squash authored by someone else",
    { landedActor: { login: "someone", type: "User" } },
    /did not land as a verified commit authored by the release App/
  ],
  [
    "a squash committed by an unexpected signer",
    { landedCommitter: "contributor" },
    /did not land as a verified commit authored by the release App/
  ],
  [
    "a squash without the release App sign-off",
    { dropSignoff: true },
    /lost the release App sign-off/
  ],
  [
    "a manually titled squash with the PR body instead of the sign-off",
    { overrideMessage: "Pin Radius manually\n\nOnly the submodule changes." },
    /lost the release App sign-off/
  ],
  [
    "a squash on an unexpected same-tree parent",
    { advanceBeforeMerge: true },
    /exactly the planned pin/
  ],
  [
    "an unsigned squash after a lost merge response",
    { landedSigned: false, dropResponse: true },
    /did not land as a verified commit authored by the release App/
  ]
]) {
  test(`AWS pin is not released with ${description}, even when retried`, async (t) => {
    const f = fixture(t);
    Object.assign(f.config, options);
    await assert.rejects(f.approve(), failure);
    assert.equal(f.siblings[2].sourceCommit, f.base);
    const calls = ["ref", "commit", "ref", "pr", "merge"];
    assert.deepEqual(f.calls, calls);
    // The rejected merge already moved the release branch to the landed pin.
    await assert.rejects(f.approve(), failure);
    assert.deepEqual(f.calls, calls);
  });
}

test("a merge method rejected by the AWS ruleset names the squash requirement", async (t) => {
  const f = fixture(t);
  f.config.mergeStatus = 405;
  await assert.rejects(
    f.approve(),
    /not squash-merged: Merge method not allowed.*ruleset must allow squash/
  );
  assert.ok(!f.calls.includes("merge"));
});

test("an unrelated re-pin after reverting a rejected squash cannot become the tag target", async (t) => {
  const f = fixture(t);
  const frozen = f.plan();
  f.config.dropSignoff = true;
  await assert.rejects(f.approve(frozen), /lost the release App sign-off/);
  const rejected = f.git("rev-parse", target);
  const revert = f.child(rejected, "original\n", wrong);
  const unrelated = f.child(revert, "original\n", product);
  f.git("update-ref", `refs/heads/${target}`, unrelated, rejected);
  const before = [...f.calls];
  await assert.rejects(f.approve(frozen), /no matching merged release App PR/);
  assert.deepEqual(f.calls, before);
});

function mergedPin(f, parent, mergedAt) {
  const subject = `chore(release): pin Radius for ${version}`;
  const signoff = `Signed-off-by: ${actor.login} <123+${actor.login}@users.noreply.github.com>`;
  const message = `${subject}\n\n${signoff}`;
  const head = f.child(parent, "original\n", product, message);
  const pinned = f.git(
    "-c",
    "user.name=GitHub",
    "commit-tree",
    `${head}^{tree}`,
    "-p",
    parent,
    "-m",
    message
  );
  f.git("update-ref", `refs/heads/${target}`, pinned);
  f.pulls.push({
    number: 402,
    state: "closed",
    user: actor,
    merged_at: mergedAt,
    merge_commit_sha: pinned,
    base: { ref: target, repo: { full_name: aws } },
    head: {
      sha: head,
      ref: `automation/radius-pin-${version}-${product.slice(0, 12)}-${parent.slice(0, 12)}`,
      repo: { full_name: aws }
    }
  });
  return pinned;
}

test("an unsigned historical rebase is reused with its matching merged App PR", async (t) => {
  const f = fixture(t);
  const frozen = f.plan();
  const pinned = mergedPin(f, f.base, "2026-12-04T05:40:37Z");
  f.config.landedSigned = false;
  assert.equal(await f.approve(frozen), pinned);
  assert.deepEqual(f.calls, []);
});

test("a later verified pin supersedes a rejected squash, not just any same-tree commit", async (t) => {
  const f = fixture(t);
  const frozen = f.plan();
  f.config.dropSignoff = true;
  await assert.rejects(f.approve(frozen), /lost the release App sign-off/);
  const next = f.child(f.git("rev-parse", target), "original\n", product);
  f.git("update-ref", `refs/heads/${target}`, next);
  await assert.rejects(f.approve(frozen), /lost the release App sign-off/);
  const pinned = mergedPin(f, next, "2026-12-16T00:05:00Z");
  assert.equal(await f.approve(frozen), pinned);
});

test("a reviewed revert of a rejected squash allows a fresh pin and replay", async (t) => {
  const f = fixture(t);
  const frozen = f.plan();
  f.config.dropSignoff = true;
  await assert.rejects(f.approve(frozen), /lost the release App sign-off/);
  const rejected = f.git("rev-parse", target);
  const revert = f.child(rejected, "original\n", wrong);
  f.git("update-ref", `refs/heads/${target}`, revert, rejected);
  f.config.dropSignoff = false;
  const landed = await f.approve(frozen);
  assert.equal(f.git("rev-parse", `${landed}^`), revert);
  assert.equal(await f.approve(frozen), landed);
  assert.equal(f.pulls.length, 2);
});

test("tampered product or expected tree and intervening backports cannot cause a pin write", async (t) => {
  const f = fixture(t);
  const frozen = f.plan();
  for (const key of ["productCommit", "expectedTree"]) {
    const edited = structuredClone(frozen);
    edited[2].radiusPin[key] = "e".repeat(40);
    await assert.rejects(f.approve(edited), /approved AWS pin intent/);
  }
  f.git("branch", target, f.child(f.base, "backport\n"));
  await assert.rejects(f.approve(frozen), /outside the approved plan/);
  assert.deepEqual(f.calls, []);
});

test("a matching base needs no proposal even after unrelated AWS backports", async (t) => {
  const f = fixture(t, "match");
  const frozen = f.plan();
  f.git("branch", target, f.child(f.base, "backport\n"));
  assert.equal(await f.approve(frozen), f.base);
  assert.deepEqual(f.calls, []);
});

test("inspection rejects unplanned AWS release-branch changes before approval", async (t) => {
  const f = fixture(t);
  const frozen = f.plan();
  f.git("branch", target, f.child(f.base, "backport\n"));
  await assert.rejects(inspect(f, frozen), /outside the approved plan/);
  assert.deepEqual(f.calls, []);
});

test("after a reviewed revert the pin is proposed on the current AWS tip", async (t) => {
  const f = fixture(t);
  const frozen = f.plan();
  const revert = f.child(f.child(f.base, "backport\n"), "original\n");
  f.git("branch", target, revert);
  assert.equal(await inspect(f, frozen), "");
  const landed = await f.approve(frozen);
  assert.equal(f.git("rev-parse", `${landed}^`), revert);
  assert.equal(
    f.git("rev-parse", `${landed}^{tree}`),
    frozen[2].radiusPin.expectedTree
  );
  assert.deepEqual(f.calls, ["commit", "ref", "pr", "merge"]);
});

test("reverting only the backport does not yield a verified pin", async (t) => {
  const f = fixture(t);
  const frozen = f.plan();
  const backport = f.child(f.base, "backport\n");
  const pinned = f.child(backport, "backport\n", product);
  f.git("branch", target, pinned);
  await assert.rejects(f.approve(frozen), /outside the approved plan/);
  const revert = f.child(pinned, "original\n", product);
  f.git("update-ref", `refs/heads/${target}`, revert);
  await assert.rejects(f.approve(frozen), /no matching merged release App PR/);
  assert.deepEqual(f.calls, []);
});
