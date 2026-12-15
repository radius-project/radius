import assert from "node:assert/strict";
import test from "node:test";

import reconcileLock, {
  canonicalLock
} from "./reconcile-release-controller-lock.mjs";

const releaseSource = "a".repeat(40);
const deSource = "b".repeat(40);
const digest = `sha256:${"c".repeat(64)}`;
const releaseBot = { login: "radius-release[bot]", type: "Bot", id: 294554884 };
const webFlow = { login: "web-flow", type: "User", id: 19864447 };

function fixture() {
  const inputs = {
    MODE: "read",
    VERSION: "v0.61.0-rc.1",
    RELEASE_SOURCE_SHA: releaseSource,
    DE_SIGNED_TAG: "v0.61.0-rc.1",
    DE_SOURCE_SHA: deSource,
    DE_IMAGE_TAG: "0.61.0-rc.1",
    DE_DIGEST: ""
  };
  const outputs = {};
  const state = {
    ref: undefined,
    content: undefined,
    writes: 0,
    sleeps: [],
    // Reads of the branch that still see the value from before a write.
    lag: { create: 0, write: 0 },
    staleReads: 0,
    staleRef: undefined
  };
  const lagBehind = (reads) => {
    state.staleReads = reads;
    state.staleRef = state.ref;
  };
  const github = {
    graphql: async (_query, { sha }) => {
      assert.equal(sha, state.ref.object.sha);
      return {
        repository: {
          object: {
            signature: {
              isValid: true,
              wasSignedByGitHub: true,
              signer: { databaseId: webFlow.id }
            }
          }
        }
      };
    },
    rest: {
      git: {
        getRef: async ({ ref }) => {
          if (ref.startsWith("tags/")) {
            return { data: { object: { type: "commit", sha: releaseSource } } };
          }
          let observed = state.ref;
          if (state.staleReads > 0) {
            state.staleReads--;
            observed = state.staleRef;
          }
          if (!observed) {
            throw Object.assign(new Error("not found"), { status: 404 });
          }
          return { data: observed };
        },
        createRef: async ({ sha }) => {
          lagBehind(state.lag.create);
          state.ref = { object: { sha } };
        }
      },
      repos: {
        getContent: async ({ ref }) => {
          if (
            !state.content ||
            (ref !== state.ref.object.sha && !ref.startsWith("automation/"))
          ) {
            throw Object.assign(new Error("not found"), { status: 404 });
          }
          return { data: state.content };
        },
        createOrUpdateFileContents: async ({ content }) => {
          state.writes++;
          lagBehind(state.lag.write);
          state.ref = { object: { sha: "d".repeat(40) } };
          state.content = { type: "file", content };
          return { data: { commit: { sha: "d".repeat(40) } } };
        },
        getCommit: async () => ({
          data: {
            parents: [{ sha: releaseSource }],
            author: releaseBot,
            committer: webFlow,
            commit: { verification: { verified: true } }
          }
        })
      }
    }
  };
  const core = {
    info: () => {},
    getInput: (name) => inputs[name] ?? "",
    setOutput: (name, value) => {
      outputs[name] = value;
    }
  };
  return {
    github,
    context: { repo: { owner: "radius-project", repo: "radius" } },
    core,
    sleep: async (milliseconds) => state.sleeps.push(milliseconds),
    inputs,
    outputs,
    state
  };
}

test("reports a missing release lock", async () => {
  const state = fixture();
  await reconcileLock(state);
  assert.equal(state.outputs.exists, "false");
});

function createMode(ctx) {
  ctx.inputs.MODE = "create";
  ctx.inputs.DE_DIGEST = digest;
  return ctx;
}

test("waits for stale reads after creating the branch and the lock", async () => {
  const ctx = createMode(fixture());
  ctx.state.lag = { create: 1, write: 2 };
  await reconcileLock(ctx);
  assert.equal(ctx.outputs.digest, digest);
  assert.equal(ctx.outputs.commit, "d".repeat(40));
  assert.deepEqual(ctx.state.sleeps, [1000, 1000, 2000]);
  assert.equal(ctx.state.writes, 1);
});

test("a lock that never becomes visible fails without output; resume adopts it", async () => {
  const ctx = createMode(fixture());
  ctx.state.lag.write = Infinity;
  await assert.rejects(
    reconcileLock(ctx),
    /Deployment Engine lock on automation\/release-state-0\.61\.0-rc\.1 was not visible after 5 attempts/
  );
  assert.deepEqual(ctx.outputs, {});
  assert.deepEqual(ctx.state.sleeps, [1000, 2000, 4000, 8000]);
  ctx.state.staleReads = 0;
  await reconcileLock(ctx);
  assert.equal(ctx.outputs.digest, digest);
  assert.equal(ctx.state.writes, 1);
});

for (const status of [409, 422, 502]) {
  test(`adopts a release state branch created despite an HTTP ${status} response`, async () => {
    const ctx = createMode(fixture());
    ctx.state.lag.create = 1;
    const create = ctx.github.rest.git.createRef;
    ctx.github.rest.git.createRef = async (args) => {
      await create(args);
      throw Object.assign(new Error("create response"), { status });
    };
    await reconcileLock(ctx);
    assert.equal(ctx.outputs.digest, digest);
    assert.deepEqual(ctx.state.sleeps, [1000]);
  });
}

for (const status of [409, 422, 502]) {
  test(`adopts a lock that landed despite an HTTP ${status} write response`, async () => {
    const ctx = createMode(fixture());
    ctx.state.lag.write = 1;
    const write = ctx.github.rest.repos.createOrUpdateFileContents;
    ctx.github.rest.repos.createOrUpdateFileContents = async (args) => {
      await write(args);
      throw Object.assign(new Error("write response"), { status });
    };
    await reconcileLock(ctx);
    assert.equal(ctx.outputs.digest, digest);
    assert.deepEqual(ctx.state.sleeps, [1000]);
  });
}

for (const status of [401, 403]) {
  test(`rethrows an HTTP ${status} branch or lock write without reading back`, async () => {
    for (const write of ["createRef", "createOrUpdateFileContents"]) {
      const ctx = createMode(fixture());
      const denied = Object.assign(new Error("denied"), { status });
      const api =
        write === "createRef" ? ctx.github.rest.git : ctx.github.rest.repos;
      api[write] = async () => {
        throw denied;
      };
      await assert.rejects(reconcileLock(ctx), (error) => error === denied);
      assert.deepEqual(ctx.outputs, {});
      assert.deepEqual(ctx.state.sleeps, []);
    }
  });
}

test("rejects a branch that shows a different commit than the created lock", async () => {
  const ctx = createMode(fixture());
  const write = ctx.github.rest.repos.createOrUpdateFileContents;
  ctx.github.rest.repos.createOrUpdateFileContents = async (args) => {
    await write(args);
    return { data: { commit: { sha: "e".repeat(40) } } };
  };
  await assert.rejects(
    reconcileLock(ctx),
    new RegExp(
      `points to ${"d".repeat(40)}, not the created lock commit ${"e".repeat(40)}`
    )
  );
  assert.deepEqual(ctx.outputs, {});
});

test("creates and reuses an immutable release lock", async () => {
  const state = fixture();
  state.inputs.MODE = "create";
  state.inputs.DE_DIGEST = digest;
  await reconcileLock(state);
  assert.equal(state.outputs.exists, "true");
  assert.equal(state.outputs.digest, digest);
  assert.equal(state.outputs.commit, "d".repeat(40));

  state.inputs.MODE = "read";
  state.inputs.DE_DIGEST = "";
  state.outputs = {};
  await reconcileLock({
    ...state,
    core: {
      ...state.core,
      setOutput: (name, value) => {
        state.outputs[name] = value;
      }
    }
  });
  assert.equal(state.outputs.exists, "true");
  assert.equal(state.outputs.digest, digest);
});

test("rejects a changed digest after the lock exists", async () => {
  const state = fixture();
  const lock = canonicalLock(
    {
      version: state.inputs.VERSION,
      releaseSourceCommit: releaseSource,
      signedTag: state.inputs.DE_SIGNED_TAG,
      deSourceCommit: deSource,
      imageTag: state.inputs.DE_IMAGE_TAG
    },
    digest
  );
  state.state.ref = { object: { sha: "d".repeat(40) } };
  state.state.content = {
    type: "file",
    content: Buffer.from(JSON.stringify(lock)).toString("base64")
  };
  state.inputs.MODE = "create";
  state.inputs.DE_DIGEST = `sha256:${"e".repeat(64)}`;
  await assert.rejects(() => reconcileLock(state), /digest is locked/);
});

test("rejects release state with unexpected history", async () => {
  const state = fixture();
  const lock = canonicalLock(
    {
      version: state.inputs.VERSION,
      releaseSourceCommit: releaseSource,
      signedTag: state.inputs.DE_SIGNED_TAG,
      deSourceCommit: deSource,
      imageTag: state.inputs.DE_IMAGE_TAG
    },
    digest
  );
  state.state.ref = { object: { sha: "d".repeat(40) } };
  state.state.content = {
    type: "file",
    content: Buffer.from(JSON.stringify(lock)).toString("base64")
  };
  state.github.rest.repos.getCommit = async () => ({
    data: {
      parents: [{ sha: "f".repeat(40) }],
      author: { type: "Bot" },
      commit: { verification: { verified: true } }
    }
  });
  await assert.rejects(() => reconcileLock(state), /unexpected history/);
});

function storeLock(state) {
  const lock = canonicalLock(
    {
      version: state.inputs.VERSION,
      releaseSourceCommit: releaseSource,
      signedTag: state.inputs.DE_SIGNED_TAG,
      deSourceCommit: deSource,
      imageTag: state.inputs.DE_IMAGE_TAG
    },
    digest
  );
  state.state.ref = { object: { sha: "d".repeat(40) } };
  state.state.content = {
    type: "file",
    content: Buffer.from(JSON.stringify(lock)).toString("base64")
  };
}

test("rejects a lock commit written outside the release App", async () => {
  const state = fixture();
  storeLock(state);
  state.github.rest.repos.getCommit = async () => ({
    data: {
      parents: [{ sha: releaseSource }],
      author: { login: "octocat", type: "User" },
      commit: { verification: { verified: true } }
    }
  });
  await assert.rejects(() => reconcileLock(state), /GitHub-verified App/);
});

test("rejects an unsigned lock commit", async () => {
  const state = fixture();
  storeLock(state);
  state.github.rest.repos.getCommit = async () => ({
    data: {
      parents: [{ sha: releaseSource }],
      author: { type: "Bot" },
      commit: { verification: { verified: false } }
    }
  });

  await assert.rejects(() => reconcileLock(state), /GitHub-verified App/);
});

test("binds a release-App author to its committer and signer", async () => {
  const human = { login: "octocat", type: "User", id: 1 };
  for (const [committer, signer, githubSigned, accepted] of [
    [releaseBot, releaseBot, false, true],
    [human, human, false, false],
    [webFlow, human, true, false],
    [webFlow, webFlow, false, false],
    [releaseBot, human, false, false]
  ]) {
    const state = fixture();
    storeLock(state);
    const { data } = await state.github.rest.repos.getCommit();
    state.github.rest.repos.getCommit = async () => ({
      data: { ...data, committer }
    });
    state.github.graphql = async () => ({
      repository: {
        object: {
          signature: {
            isValid: true,
            wasSignedByGitHub: githubSigned,
            signer: { databaseId: signer.id }
          }
        }
      }
    });
    if (accepted) await reconcileLock(state);
    else
      await assert.rejects(
        reconcileLock(state),
        /untrusted committer or signer/
      );
  }
});

test("does not write a lock on a conflicting state branch", async () => {
  const state = fixture();
  let writes = 0;
  state.state.ref = { object: { sha: "f".repeat(40) } };
  state.inputs.MODE = "create";
  state.inputs.DE_DIGEST = digest;
  state.github.rest.repos.createOrUpdateFileContents = async () => {
    writes += 1;
  };
  await assert.rejects(() => reconcileLock(state), /is rooted at/);
  assert.equal(writes, 0);
});

function storeCandidateLock(state, overrides = {}) {
  const candidate = "v0.61.0-rc.2";
  Object.assign(state.inputs, {
    MODE: "release-candidate",
    VERSION: "v0.61.0",
    RELEASE_CANDIDATE: candidate
  });
  const lock = canonicalLock(
    {
      version: candidate,
      releaseSourceCommit: releaseSource,
      signedTag: candidate,
      deSourceCommit: deSource,
      imageTag: candidate.slice(1),
      ...overrides
    },
    digest
  );
  state.state.ref = { object: { sha: "d".repeat(40) } };
  state.state.content = {
    type: "file",
    content: Buffer.from(JSON.stringify(lock)).toString("base64")
  };
}

test("reads the Deployment Engine commit a release candidate locked", async () => {
  const state = fixture();
  storeCandidateLock(state);
  await reconcileLock(state);
  assert.deepEqual(state.outputs, { "de-source-commit": deSource });
});

test("requires the release candidate lock before a final", async () => {
  const state = fixture();
  storeCandidateLock(state);
  state.state.ref = undefined;
  await assert.rejects(
    () => reconcileLock(state),
    /v0\.61\.0-rc\.2 has no Deployment Engine lock/
  );
});

test("rejects a release candidate lock for another Radius source", async () => {
  const state = fixture();
  storeCandidateLock(state, { releaseSourceCommit: "f".repeat(40) });
  await assert.rejects(
    () => reconcileLock(state),
    /does not hold the v0\.61\.0-rc\.2 lock/
  );
});

test("rejects a release candidate lock written outside the release App", async () => {
  for (const data of [
    { author: { login: "octocat", type: "User" }, verified: true },
    { author: { login: "other[bot]", type: "Bot", id: 1 }, verified: true },
    { author: { type: "Bot" }, verified: false }
  ]) {
    const state = fixture();
    storeCandidateLock(state);
    state.github.rest.repos.getCommit = async () => ({
      data: {
        parents: [{ sha: releaseSource }],
        author: data.author,
        commit: { verification: { verified: data.verified } }
      }
    });
    await assert.rejects(() => reconcileLock(state), /GitHub-verified App/);
  }
});

test("rejects a release candidate of another release", async () => {
  const state = fixture();
  storeCandidateLock(state);
  state.inputs.RELEASE_CANDIDATE = "v0.60.0-rc.2";
  await assert.rejects(
    () => reconcileLock(state),
    /v0\.60\.0-rc\.2 is not a release candidate of v0\.61\.0/
  );
});
