import assert from "node:assert/strict";
import test from "node:test";

import verifyReleaseEnvironment from "./verify-release-environment.mjs";
import { reportProtections } from "./report-release-protections.mjs";

const reviewers = {
  type: "required_reviewers",
  reviewers: [{ type: "Team", reviewer: { slug: "maintainers-radius" } }]
};
const mainOnly = { protected_branches: false, custom_branch_policies: true };

/** @param {any} environment @param {any} [error] */
function fixture(environment, error) {
  const calls = [];
  const warnings = [];
  return {
    calls,
    warnings,
    context: { repo: { owner: "radius-project", repo: "radius" } },
    core: {
      getInput: (name) => (name === "ENVIRONMENT" ? "release" : ""),
      info: () => {},
      warning: (message) => warnings.push(message)
    },
    github: {
      rest: {
        repos: {
          getEnvironment: async (parameters) => {
            calls.push(parameters);
            if (error) {
              throw error;
            }
            return { data: environment };
          }
        }
      }
    }
  };
}

test("accepts an environment that requires reviewers", async () => {
  const state = fixture({
    protection_rules: [reviewers],
    deployment_branch_policy: mainOnly
  });
  await verifyReleaseEnvironment(state);
  assert.deepEqual(state.calls, [
    {
      owner: "radius-project",
      repo: "radius",
      environment_name: "release"
    }
  ]);
  assert.deepEqual(state.warnings, []);
});

test("rejects an environment without required reviewers", async () => {
  const state = fixture({
    protection_rules: [{ type: "wait_timer", wait_timer: 5 }],
    deployment_branch_policy: mainOnly
  });
  await assert.rejects(
    () => verifyReleaseEnvironment(state),
    /no required reviewers/
  );
});

test("rejects a reviewer rule that lists nobody", async () => {
  const state = fixture({
    protection_rules: [{ type: "required_reviewers", reviewers: [] }],
    deployment_branch_policy: mainOnly
  });
  await assert.rejects(
    () => verifyReleaseEnvironment(state),
    /no required reviewers/
  );
});

test("rejects a missing environment", async () => {
  const state = fixture(
    undefined,
    Object.assign(new Error("Not Found"), { status: 404 })
  );
  await assert.rejects(
    () => verifyReleaseEnvironment(state),
    /not found or is not visible/
  );
});

test("propagates other API failures", async () => {
  const state = fixture(
    undefined,
    Object.assign(new Error("Server Error"), { status: 500 })
  );
  await assert.rejects(() => verifyReleaseEnvironment(state), /Server Error/);
});

test("warns when any branch can use the environment", async () => {
  const state = fixture({
    protection_rules: [reviewers],
    deployment_branch_policy: null
  });
  await verifyReleaseEnvironment(state);
  assert.equal(state.warnings.length, 1);
  assert.match(state.warnings[0], /any branch/);
});

async function advisory({ rules, policies, getEnvironment }) {
  const info = [];
  const warnings = [];
  const listPolicies = () => assert.fail("policy list must use pagination");
  await reportProtections({
    repo: { owner: "radius-project", repo: "radius" },
    branch: "release/0.63",
    version: "v0.63.0-rc.2",
    core: {
      info: (line) => info.push(line),
      warning: (line) => warnings.push(line)
    },
    github: {
      paginate: (route, params) =>
        route === listPolicies ?
          policies(params.environment_name)
        : rules(params),
      rest: {
        repos: {
          listDeploymentBranchPolicies: listPolicies,
          getEnvironment: ({ environment_name }) => ({
            data: getEnvironment(environment_name)
          })
        }
      }
    }
  });
  return { info: info.join("\n"), warnings: warnings.join("\n") };
}

test("compares effective checks, concrete receipt refs and typed deployment policies without blocking", async () => {
  const expectedRefs = [
    "release-source",
    "release-state",
    "release-state-aws",
    "bicep-release-state",
    "aws-bicep-request"
  ].map((name) => `automation/${name}-0.63.0-rc.2`);
  const inspected = [];
  const { info, warnings } = await advisory({
    rules: ({ repo, branch }) => {
      if (branch.startsWith("automation/")) {
        inspected.push(branch);
        return [{ type: "update" }];
      }
      const context =
        repo === "bicep-types-aws" ? "Build and test" : (
          "Validate release branch commits"
        );
      return [
        {
          type: "required_status_checks",
          parameters: {
            required_status_checks: [{ context, integration_id: 1 }],
            strict_required_status_checks_policy: true,
            do_not_enforce_on_create: false
          }
        }
      ];
    },
    getEnvironment: (name) => ({
      protection_rules: [],
      deployment_branch_policy:
        name === "release-coordination" ? null : mainOnly
    }),
    policies: (name) => [
      { type: "branch", name: "main" },
      { type: name === "release" ? "tag" : "branch", name: "v*" }
    ]
  });
  assert.deepEqual(inspected.sort(), expectedRefs.sort());
  assert.match(
    info,
    /Present: radius:release\/0.63 .*Validate release branch commits/
  );
  assert.match(info, /Present: radius:release\/0.63 .*up-to-date/);
  assert.match(
    warnings,
    /Verified missing: bicep-types-aws:release\/0.63 .*Build and test from GitHub Actions/
  );
  assert.match(
    warnings,
    /Verified missing: radius:release\/0.63 .*initial branch creation/
  );
  assert.match(info, /Present: .*release-source-0.63.0-rc.2 .*restrict update/);
  assert.match(
    warnings,
    /Verified missing: .*aws-bicep-request-0.63.0-rc.2 .*restrict deletion/
  );
  assert.match(info, /Present: radius:release deployment policy/);
  assert.match(info, /Present: radius:release-coordination deployment policy/);
  assert.match(
    warnings,
    /Verified missing: radius:publish-bicep deployment policy/
  );
});

test("permission, not-found and partial responses are unknown, not absent, and do not stop independent observations", async () => {
  const { info, warnings } = await advisory({
    rules: ({ repo }) => {
      if (repo === "bicep-types-aws")
        throw Object.assign(new Error(), { status: 404 });
      return [];
    },
    getEnvironment: (name) => ({
      deployment_branch_policy: name === "publish-bicep" ? null : mainOnly
    }),
    policies: () => {
      throw Object.assign(new Error(), { status: 403 });
    }
  });
  assert.match(
    warnings,
    /Not visible: bicep-types-aws:release\/0.63 .*HTTP 404/
  );
  assert.match(
    warnings,
    /Not visible: radius:release deployment policy \(HTTP 403\)/
  );
  assert.match(
    warnings,
    /Not visible: radius:release-coordination deployment policy/
  );
  assert.doesNotMatch(
    warnings,
    /Verified missing: (?:bicep-types-aws|radius:release deployment|radius:release-coordination)/
  );
  assert.match(
    warnings,
    /Verified missing: radius:publish-bicep deployment policy/
  );
  assert.equal(info, "");
});
