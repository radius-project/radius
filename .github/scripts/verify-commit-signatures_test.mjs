// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

import assert from "node:assert/strict";
import { test } from "node:test";

import verify from "./verify-commit-signatures.mjs";

const signed = {
  oid: "a".repeat(40),
  signature: { isValid: true, state: "VALID" }
};
const unsigned = { oid: "b".repeat(40), signature: null };

const run = async (commits) => {
  const comments = [];
  const failures = [];
  const github = {
    graphql: async () => ({
      repository: {
        pullRequest: {
          commits: {
            nodes: commits.map((commit) => ({ commit })),
            pageInfo: { hasNextPage: false, endCursor: null }
          }
        }
      }
    }),
    paginate: async () => [],
    rest: {
      issues: {
        listComments: () => {},
        createComment: async ({ body }) => comments.push(body)
      }
    }
  };
  const core = {
    getInput: () => "13831",
    info: () => {},
    setFailed: (message) => failures.push(message)
  };

  await verify({ github, context: { repo: { owner: "o", repo: "r" } }, core });
  return { comments, failures };
};

test("fails and comments when a commit is not verified", async () => {
  const { comments, failures } = await run([signed, unsigned]);

  assert.equal(comments.length, 1);
  assert.match(comments[0], /bbbbbbb/);
  assert.doesNotMatch(comments[0], /aaaaaaa/);
  assert.deepEqual(failures, [
    "1 commit(s) do not have Verified signatures. " +
      "Re-sign them and force-push the branch."
  ]);
});

test("passes without commenting when every commit is verified", async () => {
  const { comments, failures } = await run([signed]);

  assert.deepEqual(comments, []);
  assert.deepEqual(failures, []);
});
