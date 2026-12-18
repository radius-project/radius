// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

export default async function report({ github, context }) {
  const title = "AWS test-network cleanup failed";
  const issues = await github.paginate(github.rest.issues.listForRepo, {
    ...context.repo,
    state: "open",
    labels: "test-failure",
    per_page: 100
  });
  const issue = issues.find(
    (item) => !item.pull_request && item.title === title
  );
  const body = [
    "## Bug information",
    "",
    "AWS test-network cleanup failed. Owned resources may remain allocated.",
    `Latest failed run: ${context.serverUrl}/${context.repo.owner}/${context.repo.repo}/actions/runs/${context.runId}`,
    "",
    "Check the run logs and AWS permissions, then rerun the cleanup workflow.",
    "This issue is updated on each failure and is not closed automatically."
  ].join("\n");
  if (issue) {
    await github.rest.issues.update({
      ...context.repo,
      issue_number: issue.number,
      body
    });
  } else {
    await github.rest.issues.create({
      ...context.repo,
      title,
      labels: ["test-failure"],
      body
    });
  }
}
