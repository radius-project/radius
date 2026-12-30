// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

const suites = [
  "cli-noncloud",
  "corerp-noncloud",
  "daprrp-noncloud",
  "database-noncloud",
  "kubernetes-noncloud",
  "msgrp-noncloud",
  "multicluster-noncloud",
  "statestore-noncloud",
  "samples-noncloud",
  "ucp-noncloud",
  "authz-noncloud",
  "datastoresrp-noncloud",
  "dynamicrp-noncloud",
  "upgrade-noncloud"
];

const legacySuites = new Set([
  "daprrp-noncloud",
  "datastoresrp-noncloud",
  "msgrp-noncloud"
]);

// A dryRun leg of these suites then moves the same install to enforce and reruns these tests,
// which covers the switch path; rad moves an install to enforce only from dryRun. The authz
// leg checks that every component restarted in enforce and the engine still deploys, and the
// multicluster leg that UCP provisioned the target-cluster identities.
const enforceTests = {
  "authz-noncloud": "Test_AuthzMode_LoggedByEveryComponent|Test_EngineDeploy",
  "multicluster-noncloud":
    "Test_MultiCluster_(TargetProvisioning|TargetIdentity|LegacyContainer|TerraformRecipe)"
};

// Suites that exercise authorization. PR-profile runs skip them unless authorization-related
// paths changed; full runs always include them, in every mode.
const authzModeSuites = new Set(["authz-noncloud"]);

// When authorization modes are selected, every suite also runs on its own cluster with
// authorization in enforce, as independent parallel legs, so the extra coverage does not
// lengthen the run. Full runs (scheduled and dispatched) also run every suite in dryRun;
// authorization PRs run dryRun only for the suites that assert its behavior. The authz
// suite also runs once with the external TLS provider in enforce, which
// Test_Boundary_ExternalModeTokenReplay requires.
const prDryRunSuites = new Set([
  "authz-noncloud",
  "corerp-noncloud",
  "kubernetes-noncloud",
  "multicluster-noncloud"
]);

function leg(name, authzMode, tlsProvider = "") {
  const tests = authzMode === "dryRun" ? (enforceTests[name] ?? "") : "";
  return {
    os: "ubuntu-24.04",
    name,
    authzMode,
    tlsProvider,
    enforceTests: tests
  };
}

export function selectNonCloudTests({
  eventName,
  payload = {},
  authzChanged = true
}) {
  if (!eventName) {
    throw new Error("GitHub event name is required");
  }

  let profile = "full";
  if (eventName === "pull_request") {
    const base = payload.pull_request?.base?.ref;
    if (!base) {
      throw new Error("Pull request base branch is required");
    }
    if (base === "main" || /^features\/[^/]+$/.test(base)) {
      profile = "pr";
    }
  } else if (eventName === "merge_group") {
    const base = payload.merge_group?.base_ref;
    if (!base) {
      throw new Error("Merge group base branch is required");
    }
    if (base === "refs/heads/main") {
      profile = "pr";
    }
  } else if (eventName === "workflow_dispatch") {
    profile = payload.inputs?.["test-profile"] ?? "full";
    if (profile !== "full" && profile !== "pr") {
      throw new Error(`Invalid functional test profile: ${profile}`);
    }
  }

  const includeAuthzModes = profile === "full" || authzChanged !== false;
  // Authorization changes also need the legacy paths exercised with authorization off.
  const selected = suites.filter(
    (name) =>
      includeAuthzModes ||
      (!legacySuites.has(name) && !authzModeSuites.has(name))
  );
  const include = selected.map((name) => leg(name, "off"));
  if (includeAuthzModes) {
    const dryRun =
      profile === "full" ? suites : (
        suites.filter((name) => prDryRunSuites.has(name))
      );
    include.push(...dryRun.map((name) => leg(name, "dryRun", "radius")));
    include.push(...suites.map((name) => leg(name, "enforce", "radius")));
    include.push(leg("authz-noncloud", "enforce", "external"));
  }
  return { profile, authzModes: includeAuthzModes, matrix: { include } };
}
