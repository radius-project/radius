// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

// GitHub's effective branch rules endpoint resolves active inherited rulesets
// and their exclusions even for a branch name that does not exist yet.
const rulesRoute = "GET /repos/{owner}/{repo}/rules/branches/{branch}";
const actionsApp = 15368;

export async function reportProtections({
  github,
  core,
  repo,
  branch,
  version
}) {
  function report(label, present) {
    if (present) core.info(`Present: ${label}`);
    else core.warning(`Verified missing: ${label}`);
  }

  async function inspect(label, read) {
    try {
      await read();
    } catch (error) {
      const status = error.status ?? error.response?.status;
      core.warning(
        `Not visible: ${label} (${status ? `HTTP ${status}` : "incomplete or unavailable API response"}). Verify in repository settings.`
      );
    }
  }

  async function rules(repository, ref) {
    return github.paginate(rulesRoute, {
      ...repository,
      branch: ref,
      per_page: 100
    });
  }

  async function checks(repository, ref, expected, strict, creation) {
    const label = `${repository.repo}:${ref} effective status-check rulesets`;
    await inspect(label, async () => {
      const policies = (await rules(repository, ref))
        .filter((rule) => rule.type === "required_status_checks")
        .map((rule) => rule.parameters);
      const contexts = policies.flatMap((policy) => {
        if (!Array.isArray(policy.required_status_checks))
          throw new Error("Missing check list");
        return policy.required_status_checks;
      });
      for (const [name, app] of expected) {
        report(
          `${label}: ${name}${app ? " from GitHub Actions" : ""}`,
          contexts.some(
            (check) =>
              check.context === name && (!app || check.integration_id === app)
          )
        );
      }
      if (strict)
        report(
          `${label}: require an up-to-date branch`,
          policies.some((policy) => policy.strict_required_status_checks_policy)
        );
      if (creation && policies.length) {
        report(
          `${label}: exempt initial branch creation from every status-check rule`,
          policies.every((policy) => policy.do_not_enforce_on_create)
        );
      }
    });
  }

  async function environment(name) {
    const label = `${repo.repo}:${name} deployment policy`;
    const params = { ...repo, environment_name: name };
    await inspect(label, async () => {
      const { data } = await github.rest.repos.getEnvironment(params);
      if (name === "release-coordination") {
        if (
          !Array.isArray(data.protection_rules) ||
          data.deployment_branch_policy === undefined
        )
          throw new Error("Missing protection settings");
        report(
          `${label}: receipt environment free of protection rules and ref restrictions`,
          data.protection_rules.length === 0 &&
            data.deployment_branch_policy === null
        );
        return;
      }
      const policy = data.deployment_branch_policy;
      const expected = `${label}: only branch main and tag v*`;
      if (policy === null || policy?.protected_branches === true) {
        report(expected, false);
        return;
      }
      if (!policy?.custom_branch_policies)
        throw new Error("Unknown policy mode");
      const entries = await github.paginate(
        github.rest.repos.listDeploymentBranchPolicies,
        { ...params, per_page: 100 }
      );
      if (entries.some((entry) => !entry.type || !entry.name))
        throw new Error("Incomplete typed policies");
      report(
        expected,
        entries.length === 2 &&
          entries.some(
            (entry) => entry.type === "branch" && entry.name === "main"
          ) &&
          entries.some((entry) => entry.type === "tag" && entry.name === "v*")
      );
    });
  }

  await Promise.all([
    checks(
      repo,
      "main",
      [["action-semantic-pull-request"], ["Validate release plan", actionsApp]],
      false,
      false
    ),
    checks(repo, branch, [["Validate release branch commits"]], true, true),
    checks(
      { ...repo, repo: "bicep-types-aws" },
      branch,
      [["Build and test", actionsApp]],
      false,
      true
    ),
    ...[
      "release-source",
      "release-state",
      "release-state-aws",
      "bicep-release-state",
      "aws-bicep-request"
    ].map((prefix) => {
      const ref = `automation/${prefix}-${version.slice(1)}`;
      const label = `${repo.repo}:${ref} effective rulesets`;
      return inspect(label, async () => {
        const effective = await rules(repo, ref);
        for (const type of ["update", "deletion"]) {
          report(
            `${label}: restrict ${type}`,
            effective.some((rule) => rule.type === type)
          );
        }
      });
    }),
    ...["release", "publish-bicep", "release-coordination"].map(environment)
  ]);
}
