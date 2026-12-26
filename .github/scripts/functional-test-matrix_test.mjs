// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  copyFileSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  writeFileSync
} from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import test from "node:test";

import {
  selectCloudTests,
  selectNonCloudTests
} from "./functional-test-matrix.mjs";

const full = selectNonCloudTests({ eventName: "schedule" }).matrix.include;
const prAuthz = selectNonCloudTests({
  eventName: "pull_request",
  payload: { pull_request: { base: { ref: "main" } } },
  authzChanged: true
}).matrix.include;
const legacyNames = [
  "daprrp-noncloud",
  "datastoresrp-noncloud",
  "msgrp-noncloud"
];

for (const { name, context, profile } of [
  {
    name: "main PR",
    context: {
      eventName: "pull_request",
      payload: { pull_request: { base: { ref: "main" } } }
    },
    profile: "pr"
  },
  {
    name: "feature PR",
    context: {
      eventName: "pull_request",
      payload: { pull_request: { base: { ref: "features/example" } } }
    },
    profile: "pr"
  },
  {
    name: "fork PR",
    context: {
      eventName: "pull_request",
      payload: {
        pull_request: {
          base: { ref: "main" },
          head: { repo: { fork: true } }
        }
      }
    },
    profile: "pr"
  },
  {
    name: "release PR uses the base, not the head branch",
    context: {
      eventName: "pull_request",
      payload: {
        pull_request: { base: { ref: "release/0.60" }, head: { ref: "main" } }
      }
    },
    profile: "full"
  },
  {
    name: "main merge queue",
    context: {
      eventName: "merge_group",
      payload: { merge_group: { base_ref: "refs/heads/main" } }
    },
    profile: "pr"
  },
  {
    name: "unknown PR base retains full coverage",
    context: {
      eventName: "pull_request",
      payload: { pull_request: { base: { ref: "other" } } }
    },
    profile: "full"
  },
  {
    name: "other merge queue",
    context: {
      eventName: "merge_group",
      payload: { merge_group: { base_ref: "refs/heads/release/0.60" } }
    },
    profile: "full"
  },
  {
    name: "manual defaults to full",
    context: { eventName: "workflow_dispatch", payload: { inputs: {} } },
    profile: "full"
  },
  {
    name: "manual PR profile",
    context: {
      eventName: "workflow_dispatch",
      payload: { inputs: { "test-profile": "pr" } }
    },
    profile: "pr"
  },
  {
    name: "manual full profile",
    context: {
      eventName: "workflow_dispatch",
      payload: { inputs: { "test-profile": "full" } }
    },
    profile: "full"
  },
  ...["schedule", "repository_dispatch", "push", "other"].map((eventName) => ({
    name: eventName,
    context: {
      eventName,
      payload: { inputs: { "test-profile": "pr" } }
    },
    profile: "full"
  }))
]) {
  test(`${name} retains all suites for authorization changes or missing detection`, () => {
    for (const authzChanged of [true, undefined]) {
      const result = selectNonCloudTests({ ...context, authzChanged });
      assert.deepEqual(
        result.matrix.include,
        profile === "full" ? full : prAuthz
      );
      assert.equal(result.profile, profile);
      for (const name of legacyNames) {
        const modes =
          profile === "full" ?
            ["off", "dryRun", "enforce"]
          : ["off", "enforce"];
        assert.deepEqual(
          result.matrix.include.filter((leg) => leg.name === name),
          modes.map((authzMode) => ({
            os: "ubuntu-24.04",
            name,
            authzMode,
            tlsProvider: authzMode === "off" ? "" : "radius",
            enforceTests: ""
          }))
        );
      }
    }
  });
}

const allSuites = [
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

test("full runs every suite with authorization off, in dryRun and in enforce", () => {
  const names = (mode, tlsProvider) =>
    full
      .filter(
        (leg) =>
          leg.authzMode === mode &&
          (tlsProvider === undefined || leg.tlsProvider === tlsProvider)
      )
      .map(({ name }) => name);
  assert.deepEqual(names("off", ""), allSuites);
  assert.deepEqual(names("dryRun", "radius"), allSuites);
  assert.deepEqual(names("enforce", "radius"), allSuites);
  assert.deepEqual(names("enforce", "external"), ["authz-noncloud"]);
  assert.equal(full.length, 43);
  for (const leg of full) {
    assert.deepEqual(Object.keys(leg), [
      "os",
      "name",
      "authzMode",
      "tlsProvider",
      "enforceTests"
    ]);
    assert.equal(leg.os, "ubuntu-24.04");
  }
  // Each leg gets its own job, cluster, and artifact names.
  const keys = full.map(
    ({ name, authzMode, tlsProvider }) => `${name}/${authzMode}/${tlsProvider}`
  );
  assert.equal(new Set(keys).size, keys.length);
});

test("authorization PRs run every suite off and in enforce, and dryRun only where asserted", () => {
  const names = (mode, tlsProvider) =>
    prAuthz
      .filter(
        (leg) =>
          leg.authzMode === mode &&
          (tlsProvider === undefined || leg.tlsProvider === tlsProvider)
      )
      .map(({ name }) => name);
  assert.deepEqual(names("off", ""), allSuites);
  assert.deepEqual(names("dryRun", "radius"), [
    "corerp-noncloud",
    "kubernetes-noncloud",
    "multicluster-noncloud",
    "authz-noncloud"
  ]);
  assert.deepEqual(names("enforce", "radius"), allSuites);
  assert.deepEqual(names("enforce", "external"), ["authz-noncloud"]);
  assert.equal(prAuthz.length, 33);
});

test("only the dryRun installs of the authz and multicluster suites move to enforce", () => {
  for (const legs of [full, prAuthz]) {
    assert.deepEqual(
      legs
        .filter(({ enforceTests }) => enforceTests)
        .map(({ name, authzMode, enforceTests }) => [
          name,
          authzMode,
          enforceTests
        ]),
      [
        [
          "multicluster-noncloud",
          "dryRun",
          "Test_MultiCluster_(TargetProvisioning|TargetIdentity|LegacyContainer|TerraformRecipe)"
        ],
        [
          "authz-noncloud",
          "dryRun",
          "Test_AuthzMode_LoggedByEveryComponent|Test_EngineDeploy"
        ]
      ]
    );
  }
});

const prBaseOnly = full.filter(
  ({ name, authzMode }) =>
    !legacyNames.includes(name) &&
    authzMode === "off" &&
    name !== "authz-noncloud"
);

for (const { name, context, expected } of [
  {
    name: "main PR",
    context: {
      eventName: "pull_request",
      payload: { pull_request: { base: { ref: "main" } } }
    },
    expected: prBaseOnly
  },
  {
    name: "feature PR",
    context: {
      eventName: "pull_request",
      payload: { pull_request: { base: { ref: "features/example" } } }
    },
    expected: prBaseOnly
  },
  {
    name: "main merge queue",
    context: {
      eventName: "merge_group",
      payload: { merge_group: { base_ref: "refs/heads/main" } }
    },
    expected: prBaseOnly
  },
  {
    name: "manual PR profile",
    context: {
      eventName: "workflow_dispatch",
      payload: { inputs: { "test-profile": "pr" } }
    },
    expected: prBaseOnly
  },
  {
    name: "release PR keeps every authorization mode",
    context: {
      eventName: "pull_request",
      payload: { pull_request: { base: { ref: "release/0.60" } } }
    },
    expected: full
  },
  ...["schedule", "repository_dispatch", "workflow_dispatch"].map(
    (eventName) => ({
      name: `${eventName} keeps every authorization mode`,
      context: { eventName },
      expected: full
    })
  )
]) {
  test(`${name} without authorization changes selects the intended jobs`, () => {
    const result = selectNonCloudTests({ ...context, authzChanged: false });
    assert.deepEqual(result.matrix.include, expected);
    assert.equal(result.authzModes, expected === full);
  });
}

test("PR profile without authorization changes keeps default-mode suites", () => {
  assert.deepEqual(
    prBaseOnly.map(({ name }) => name),
    [
      "cli-noncloud",
      "corerp-noncloud",
      "database-noncloud",
      "kubernetes-noncloud",
      "multicluster-noncloud",
      "statestore-noncloud",
      "samples-noncloud",
      "ucp-noncloud",
      "dynamicrp-noncloud",
      "upgrade-noncloud"
    ]
  );
});

test("missing authorization change result keeps legacy suites and the authorization legs", () => {
  const context = {
    eventName: "pull_request",
    payload: { pull_request: { base: { ref: "main" } } }
  };
  assert.deepEqual(selectNonCloudTests(context).matrix.include, prAuthz);
  assert.deepEqual(
    selectNonCloudTests({ ...context, authzChanged: true }).matrix.include,
    prAuthz
  );
});

for (const { context, error } of [
  { context: {}, error: /event name is required/ },
  {
    context: { eventName: "pull_request" },
    error: /Pull request base branch is required/
  },
  {
    context: { eventName: "merge_group" },
    error: /Merge group base branch is required/
  },
  {
    context: {
      eventName: "workflow_dispatch",
      payload: { inputs: { "test-profile": "unknown" } }
    },
    error: /Invalid functional test profile/
  }
]) {
  test(`invalid selection fails: ${JSON.stringify(context)}`, () => {
    assert.throws(() => selectNonCloudTests(context), error);
  });
}

test("tests check out the commit the build job built", () => {
  const workflow = readFileSync(
    new URL("../workflows/functional-test-noncloud.yaml", import.meta.url),
    "utf8"
  );
  const sourceRefs = ["build", "tests"].map((jobName) => {
    const job = workflow.match(
      new RegExp(
        `^  ${jobName}:\\n[\\s\\S]*?(?=^  [a-z][\\w-]*:|$(?![\\s\\S]))`,
        "m"
      )
    )?.[0];
    assert.ok(job, `${jobName} job must exist`);
    const checkout = job.match(
      /      - name: Checkout\n[\s\S]*?(?=\n      - )/
    )?.[0];
    assert.ok(checkout, `${jobName} must check out the source`);
    return checkout.match(/^ {10}ref: (.+)$/m)?.[1];
  });
  assert.equal(sourceRefs[0], sourceRefs[1]);
  // The merge queue deletes its branch when it discards an entry, so a ref
  // checkout can fail after the build finishes.
  assert.match(sourceRefs[1], /\|\| github\.sha \}\}$/);
});

for (const { name, context, authzChanged, expected } of [
  ...[undefined, "pr"].map((profile) => ({
    name: `manual ${profile ?? "default"} profile`,
    context: {
      eventName: "workflow_dispatch",
      payload: { inputs: { branch: "release/old", "test-profile": profile } }
    },
    authzChanged: "true",
    expected: profile === "pr" ? prAuthz : full
  })),
  ...["pull_request", "merge_group"].flatMap((eventName) =>
    ["true", "false", undefined].map((authzChanged) => ({
      name: `${eventName} with AUTHZ_CHANGED=${authzChanged}`,
      context: {
        eventName,
        payload: {
          pull_request: { base: { ref: "main" } },
          merge_group: { base_ref: "refs/heads/main" }
        }
      },
      authzChanged,
      expected: authzChanged === "false" ? prBaseOnly : prAuthz
    }))
  )
]) {
  test(`${name} works when the source checkout lacks the selector`, async (t) => {
    const workflow = readFileSync(
      new URL("../workflows/functional-test-noncloud.yaml", import.meta.url),
      "utf8"
    );
    const build = workflow.match(
      /^  build:\n[\s\S]*?(?=^  [a-z][\w-]*:)/m
    )?.[0];
    assert.ok(build, "build job must exist");
    const sourceCheckout = build.match(
      /      - name: Checkout\n[\s\S]*?(?=\n      - )/
    )?.[0];
    assert.ok(sourceCheckout, "source checkout must exist");
    assert.ok(
      sourceCheckout.includes(
        "ref: ${{ github.event_name == 'workflow_dispatch' && format('refs/heads/{0}', github.event.inputs.branch) || github.sha }}"
      ),
      "build artifacts must still come from the selected source branch"
    );
    const checkout = build.match(
      /      - name: Checkout workflow test selector\n[\s\S]*?(?=\n      - )/
    )?.[0];
    assert.ok(checkout, "workflow selector checkout must exist");
    assert.match(checkout, /repository: \$\{\{ github\.repository \}\}/);
    assert.match(checkout, /ref: \$\{\{ github\.workflow_sha \}\}/);
    assert.match(
      checkout,
      /sparse-checkout: \.github\/scripts\/functional-test-matrix\.mjs/
    );
    assert.match(checkout, /sparse-checkout-cone-mode: false/);
    assert.match(checkout, /persist-credentials: false/);
    const checkoutPath = checkout.match(/path: (.+)/)?.[1];
    assert.ok(checkoutPath, "workflow selector needs a separate checkout path");
    const selection = build.match(
      /      - name: Select functional test matrix\n[\s\S]*?(?=\n      - )/
    )?.[0];
    assert.ok(selection, "matrix selection step must exist");
    assert.ok(
      selection.includes(
        "AUTHZ_CHANGED: ${{ needs.changes.outputs.authz_changed }}"
      ),
      "matrix selection must receive the authorization change result"
    );
    assert.ok(build.indexOf(checkout) > build.indexOf(sourceCheckout));
    assert.ok(build.indexOf(selection) > build.indexOf(checkout));

    const root = mkdtempSync(join(tmpdir(), "functional matrix #checkout-"));
    t.after(() => rmSync(root, { recursive: true, force: true }));
    const selectorPath = ".github/scripts/functional-test-matrix.mjs";
    assert.equal(existsSync(join(root, selectorPath)), false);
    const scriptPath = join(root, checkoutPath, selectorPath);
    mkdirSync(dirname(scriptPath), { recursive: true });
    copyFileSync(
      new URL("./functional-test-matrix.mjs", import.meta.url),
      scriptPath
    );

    const script = selection
      .split("          script: |\n")[1]
      .replace(/^ {12}/gm, "");
    const AsyncFunction = Object.getPrototypeOf(
      async function () {}
    ).constructor;
    const runSelector = new AsyncFunction("context", "core", "process", script);
    const outputs = [];
    const summary = {
      addHeading() {
        return this;
      },
      addRaw() {
        return this;
      },
      async write() {}
    };
    await runSelector(
      context,
      {
        setOutput: (name, value) => outputs.push([name, value]),
        info() {},
        summary
      },
      { env: { GITHUB_WORKSPACE: root, AUTHZ_CHANGED: authzChanged } }
    );
    assert.deepEqual(outputs, [["matrix", { include: expected }]]);
  });
}

const cloudSuites = ["corerp-cloud", "ucp-cloud"];
const cloudLegs = (...modes) =>
  modes.flatMap((authzMode) =>
    cloudSuites.map((name) => ({ os: "ubuntu-24.04", name, authzMode }))
  );
const cloudFull = cloudLegs("off", "dryRun", "enforce");
const cloudPrAuthz = cloudLegs("off", "enforce");
const cloudPrBase = cloudLegs("off");
const cloudPr = (ref) => ({
  eventName: "pull_request_target",
  payload: { pull_request: { base: { ref } } }
});

for (const { name, context, profile } of [
  { name: "main PR", context: cloudPr("main"), profile: "pr" },
  { name: "feature PR", context: cloudPr("features/example"), profile: "pr" },
  { name: "release PR", context: cloudPr("release/0.60"), profile: "full" },
  {
    name: "main merge queue",
    context: {
      eventName: "merge_group",
      payload: { merge_group: { base_ref: "refs/heads/main" } }
    },
    profile: "pr"
  },
  {
    name: "other merge queue",
    context: {
      eventName: "merge_group",
      payload: { merge_group: { base_ref: "refs/heads/release/0.60" } }
    },
    profile: "full"
  },
  ...["schedule", "workflow_dispatch", "repository_dispatch"].map(
    (eventName) => ({
      name: eventName,
      context: { eventName },
      profile: "full"
    })
  )
]) {
  test(`cloud ${name} selects the ${profile} authorization legs`, () => {
    for (const authzChanged of [true, false, undefined]) {
      const result = selectCloudTests({ ...context, authzChanged });
      assert.equal(result.profile, profile);
      const expected =
        profile === "full" ? cloudFull
        : authzChanged === false ? cloudPrBase
        : cloudPrAuthz;
      assert.deepEqual(result.matrix.include, expected);
      assert.equal(result.authzModes, expected !== cloudPrBase);
    }
  });
}

for (const { context, error } of [
  { context: {}, error: /GitHub event name is required/ },
  {
    context: { eventName: "pull_request_target", payload: {} },
    error: /Pull request base branch is required/
  },
  {
    context: { eventName: "merge_group", payload: {} },
    error: /Merge group base branch is required/
  }
]) {
  test(`invalid cloud selection fails: ${JSON.stringify(context)}`, () => {
    assert.throws(() => selectCloudTests(context), error);
  });
}

test("cloud tests run the legs the trusted announce job selects", async (t) => {
  const workflow = readFileSync(
    new URL("../workflows/functional-test-cloud.yaml", import.meta.url),
    "utf8"
  );
  const announce = workflow.match(
    /^  announce:\n[\s\S]*?(?=^  [a-z][\w-]*:)/m
  )?.[0];
  assert.ok(announce, "announce job must exist");
  assert.match(
    announce,
    /TEST_MATRIX: \$\{\{ steps\.select-tests\.outputs\.matrix \}\}/
  );
  const checkout = announce.match(
    /      - name: Checkout workflow test selector\n[\s\S]*?(?=\n      - )/
  )?.[0];
  assert.ok(checkout, "announce must check out the trusted selector");
  assert.match(checkout, /repository: \$\{\{ github\.repository \}\}/);
  assert.match(checkout, /ref: \$\{\{ needs\.setup\.outputs\.TRUSTED_SHA \}\}/);
  assert.match(
    checkout,
    /sparse-checkout: \.github\/scripts\/functional-test-matrix\.mjs/
  );
  assert.match(checkout, /persist-credentials: false/);
  const checkoutPath = checkout.match(/path: (.+)/)?.[1];
  assert.ok(checkoutPath, "selector needs a separate checkout path");
  const selection = announce.match(
    /      - name: Select functional test matrix\n[\s\S]*?(?=\n      - |$)/
  )?.[0];
  assert.ok(selection, "matrix selection step must exist");
  assert.ok(
    selection.includes(
      "AUTHZ_CHANGED: ${{ needs.changes.outputs.authz_changed }}"
    )
  );

  const tests = workflow.match(/^  tests:\n[\s\S]*?(?=^  [a-z][\w-]*:)/m)?.[0];
  assert.ok(tests, "tests job must exist");
  assert.match(tests, /needs: \[[^\]]*\bannounce\b[^\]]*\]/);
  assert.match(tests, /needs\.announce\.result == 'success'/);
  assert.match(
    tests,
    /matrix: \$\{\{ fromJSON\(needs\.announce\.outputs\.TEST_MATRIX\) \}\}/
  );
  // Each leg has its own resource group and artifacts.
  const legName =
    "${{ matrix.authzMode == 'off' && matrix.name || format('{0}-authz-{1}', matrix.name, matrix.authzMode == 'dryRun' && 'dryrun' || 'enforce') }}";
  assert.ok(tests.includes(`      LEG_NAME: ${legName}\n`));
  assert.ok(
    tests.includes(
      `AZURE_TEST_RESOURCE_GROUP: radtest-\${{ needs.setup.outputs.UNIQUE_ID }}-${legName}-`
    ),
    "each leg needs its own resource group"
  );
  for (const name of [
    "artifact_name: functional_test_results_${{ env.LEG_NAME }}",
    "name: ${{ env.LEG_NAME }}_container_logs",
    "name: ${{ env.LEG_NAME }}_recipes-pod-logs",
    "AUTHZ_EXPECTED_MODE: ${{ matrix.authzMode }}",
    "${AUTHZ_INSTALL_ARGS:-}"
  ]) {
    assert.ok(tests.includes(name), `tests job must include ${name}`);
  }
  const mode = tests.match(
    /      - name: Select the authorization mode\n[\s\S]*?(?=\n      - )/
  )?.[0];
  assert.ok(mode, "tests must select the authorization mode");
  assert.match(mode, /if: matrix\.authzMode != 'off'/);
  assert.match(mode, /dryRun\) args="--set global\.rbac\.dryRun=true" ;;/);
  assert.match(
    mode,
    /enforce\) args="--set global\.rbac\.enabled=true --set global\.rbac\.dryRun=false" ;;/
  );
  assert.match(mode, /--set de\.internalAuth\.enabled=true/);
  assert.match(
    mode,
    /dynamicrp\.ownedResourceTypes=\{Test\.CloudBackend\/stateResource\}/
  );
  const install = tests.match(
    /      - name: Install Radius\n[\s\S]*?(?=\n      - )/
  )?.[0];
  assert.ok(install.indexOf("AUTHZ_INSTALL_ARGS") > 0);
  assert.ok(tests.indexOf(mode) < tests.indexOf(install));

  const root = mkdtempSync(join(tmpdir(), "cloud-matrix-checkout-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const scriptPath = join(
    root,
    checkoutPath,
    ".github/scripts/functional-test-matrix.mjs"
  );
  mkdirSync(dirname(scriptPath), { recursive: true });
  copyFileSync(
    new URL("./functional-test-matrix.mjs", import.meta.url),
    scriptPath
  );
  const script = selection
    .split("          script: |\n")[1]
    .replace(/^ {12}/gm, "");
  const AsyncFunction = Object.getPrototypeOf(async function () {}).constructor;
  const runSelector = new AsyncFunction("context", "core", "process", script);
  for (const [authzChanged, expected] of [
    ["true", cloudPrAuthz],
    ["false", cloudPrBase],
    [undefined, cloudPrAuthz]
  ]) {
    const outputs = [];
    const summary = {
      addHeading() {
        return this;
      },
      addRaw() {
        return this;
      },
      async write() {}
    };
    await runSelector(
      cloudPr("main"),
      { setOutput: (n, v) => outputs.push([n, v]), info() {}, summary },
      { env: { GITHUB_WORKSPACE: root, AUTHZ_CHANGED: authzChanged } }
    );
    assert.deepEqual(outputs, [["matrix", { include: expected }]]);
  }
});

test("cloud install selects participant images the authorization mode accepts", () => {
  const workflow = readFileSync(
    new URL("../workflows/functional-test-cloud.yaml", import.meta.url),
    "utf8"
  );
  const install = workflow.match(
    /      - name: Install Radius\n[\s\S]*?(?=\n      - )/
  )?.[0];
  assert.ok(install, "tests must install Radius");
  const script = install
    .split("        run: |\n")[1]
    .split('echo "*** Verify manifests are registered ***"')[0]
    .replace(/^ {10}/gm, "");

  const root = mkdtempSync(join(tmpdir(), "cloud-install-"));
  try {
    mkdirSync(join(root, "bin"));
    const argsFile = join(root, "args");
    writeFileSync(
      join(root, "bin", "rad"),
      `#!/usr/bin/env bash\nprintf '%s\\n' "$@" > "${argsFile}"\n`,
      { mode: 0o755 }
    );
    const install = (authzArgs) => {
      execFileSync("bash", ["-euo", "pipefail", "-c", script], {
        env: {
          PATH: process.env.PATH,
          GITHUB_WORKSPACE: root,
          RADIUS_CHART_LOCATION: "deploy/Chart/",
          PROFILING: "false",
          CONTAINER_REGISTRY: "registry.example.io/radius",
          REL_VERSION: "test-1",
          DE_IMAGE: "ghcr.io/radius-project/deployment-engine",
          DE_TAG: "de-1",
          ...(authzArgs === undefined ? {} : { AUTHZ_INSTALL_ARGS: authzArgs })
        },
        stdio: ["ignore", "ignore", "inherit"]
      });
      const args = readFileSync(argsFile, "utf8").trim().split("\n");
      return args
        .flatMap((arg, i) => (args[i - 1] === "--set" ? arg.split(",") : []))
        .sort();
    };
    // Mirrors internalAuthParticipants in pkg/cli/helm/internal_auth_protocol.go.
    const participant = /^(ucp|rp|dynamicrp|controller)\.(image|tag)=/;

    for (const authzArgs of [
      "--set global.rbac.dryRun=true --set de.internalAuth.enabled=true",
      "--set global.rbac.enabled=true --set global.rbac.dryRun=false --set de.internalAuth.enabled=true"
    ]) {
      const values = install(authzArgs);
      assert.deepEqual(
        values.filter((v) => participant.test(v)),
        [],
        `${authzArgs} must not override participant images`
      );
      for (const value of [
        "global.imageRegistry=registry.example.io/radius",
        "global.imageTag=test-1",
        "de.image=ghcr.io/radius-project/deployment-engine",
        "de.tag=de-1",
        "dashboard.image=ghcr.io/radius-project/dashboard"
      ]) {
        assert.ok(values.includes(value), `${authzArgs} must set ${value}`);
      }
    }

    const off = install(undefined);
    for (const value of [
      "rp.image=registry.example.io/radius/applications-rp",
      "dynamicrp.image=registry.example.io/radius/dynamic-rp",
      "controller.image=registry.example.io/radius/controller",
      "ucp.image=registry.example.io/radius/ucpd",
      "ucp.tag=test-1",
      "de.image=ghcr.io/radius-project/deployment-engine"
    ]) {
      assert.ok(off.includes(value), `off must keep ${value}`);
    }
    assert.ok(!off.some((v) => v.startsWith("global.imageRegistry=")));
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});
