// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

import assert from "node:assert/strict";
import { test } from "node:test";
import report from "./report-aws-network-cleanup-failure.mjs";

const context = {
  repo: { owner: "owner", repo: "repo" },
  serverUrl: "https://github.example",
  runId: 123
};

for (const existing of [false, true]) {
  test(
    existing ?
      "updates the existing failure issue"
    : "creates one failure issue",
    async () => {
      const calls = [];
      const github = {
        paginate: async (_method, options) => {
          assert.equal(options.state, "open");
          assert.equal(options.labels, "test-failure");
          return [
            { number: 1, title: "Another test failed" },
            {
              number: 2,
              title: "AWS test-network cleanup failed",
              pull_request: {}
            },
            ...(existing ?
              [{ number: 3, title: "AWS test-network cleanup failed" }]
            : [])
          ];
        },
        rest: {
          issues: {
            listForRepo() {},
            create: async (args) => calls.push(["create", args]),
            update: async (args) => calls.push(["update", args])
          }
        }
      };
      await report({ github, context });
      assert.equal(calls.length, 1);
      const [method, args] = calls[0];
      assert.equal(method, existing ? "update" : "create");
      assert.equal(args.owner, "owner");
      assert.equal(args.repo, "repo");
      assert.match(
        args.body,
        /https:\/\/github.example\/owner\/repo\/actions\/runs\/123/
      );
      if (existing) assert.equal(args.issue_number, 3);
      else assert.deepEqual(args.labels, ["test-failure"]);
    }
  );
}

test("does not create an issue after discovery fails", async () => {
  const failure = new Error("forbidden");
  await assert.rejects(
    report({
      github: {
        paginate: async () => {
          throw failure;
        },
        rest: { issues: { listForRepo() {} } }
      },
      context
    }),
    failure
  );
});
