# Run functional tests locally

## Purpose

Use this guide to build Radius from your checkout and run the non-cloud functional tests in local k3d clusters. The test runner creates its own Kubernetes clusters, Radius configuration, container registry, and test fixtures. It does not use your current Kubernetes context or Radius workspace.

You do not need a cloud account, GitHub personal access token, or external container registry.

## Prerequisites

Use Debian/Ubuntu Linux (including Windows with WSL 2) or macOS, on an `amd64` or `arm64` processor. Linux certificate setup uses `update-ca-certificates` and `/usr/local/share/ca-certificates`; other Linux distributions are not supported by this runner.

The runner builds `rad` for the host and Linux service images for the Docker daemon's architecture. An arm64 Docker daemon must also support amd64 container emulation because the published dashboard and some test fixtures are amd64-only. Setup checks this before building images or changing host trust.

Install these tools and make sure each command is available on `PATH`:

- Docker
- Git
- Go
- A C compiler for the Go tests (GCC on Linux or Xcode Command Line Tools on macOS)
- GNU Make
- k3d
- kubectl
- Helm
- OpenSSL 1.1.1 or later
- jq
- zip
- envsubst (provided by gettext)
- curl 7.71.0 or later
- Flux CLI 2.6.4
- [yq v4](https://github.com/mikefarah/yq) for Bicep type generation
- Node.js and Corepack (see the [code-generation prerequisites](../contributing-code-prerequisites/README.md#install-code-generation-tools))

Start Docker before running the tests. The test runner installs the repository-pinned Bicep and Dapr CLIs. It adds the temporary registry CA to the host trust store without overriding `SSL_CERT_FILE`, preserving public HTTPS trust and any caller-supplied CA bundle.

The test runner also requires:

- `sudo` access to trust a temporary registry certificate and add `radius-local-registry` to `/etc/hosts`.
- Free TCP ports 5443, 6550-6556, and 30080.
- Sufficient CPU and memory to run up to seven k3d clusters concurrently. Use the selected-group workflow below on resource-constrained machines.
- On Linux, at least 1024 inotify instances per user. Check the current value with `sysctl fs.inotify.max_user_instances`.

### Windows and WSL

Run the workflow inside a Debian/Ubuntu WSL 2 distribution, not PowerShell, Command Prompt, or Git Bash. Install Linux versions of Go and the other tools for the distribution's architecture (`amd64` or `arm64`); do not use Windows executables from the shared Windows `PATH`.

Run Docker Engine inside the WSL distribution. The runner changes the distribution's Linux certificate trust and hosts file; it does not configure Windows or a separate Docker Desktop VM's certificate trust. Use a checkout on the WSL Linux filesystem for better build performance.

### Arm64 container emulation

On an arm64 Docker daemon, this compatibility check must succeed:

```bash
docker run --rm --platform linux/amd64 alpine:3.24.2 /bin/true
```

For an arm64 Linux Docker Engine, an administrator can register amd64 QEMU emulation with the following command. It changes the Docker host's binary-format handlers and requires a trusted daemon:

```bash
docker run --privileged --rm \
  tonistiigi/binfmt@sha256:400a4873b838d1b89194d982c45e5fb3cda4593fbfd7e08a02e76b03b21166f0 \
  --install amd64
```

Rerun the compatibility check afterward. Registration may need repeating after the Docker host or WSL VM restarts. The runner does not register emulators or change these host settings automatically.

### macOS tool selection

Use Docker Desktop with Linux containers. On Apple Silicon, enable support for running `linux/amd64` containers and verify it with the compatibility check above. Radius service images are built natively for the Docker daemon, while `rad` is built for your Mac's native architecture.

If you use Homebrew, make GNU Make, OpenSSL, curl, and envsubst available under the command names used by the runner:

```bash
brew install make openssl@3 curl gettext
export PATH="$(brew --prefix make)/libexec/gnubin:$(brew --prefix openssl@3)/bin:$(brew --prefix curl)/bin:$(brew --prefix gettext)/bin:$PATH"
```

Check `make --version`, `openssl version`, `curl --version`, and `envsubst --version` before continuing. Apple's bundled OpenSSL-compatible tool may not support the certificate-generation flags used by this workflow.

## Steps

### 1. Generate the Radius Bicep extension

From the repository root, run:

```bash
make generate-bicep-types
```

This command creates the Bicep extension used to compile the test templates against the resource types in your checkout.

### 2. Run all local non-cloud functional tests

Run:

```bash
make test-functional-local-noncloud
```

This target:

1. Builds the `rad` CLI for your host and Radius Linux container images for the Docker daemon's architecture (`amd64` or `arm64`) from your checkout.
2. Creates a local container registry and a k3d cluster.
3. Installs Radius and deploys `test/infra/radius/legacy-test-environment.bicep`, selecting its full `Applications.Core` environment ID directly in the isolated workspace configuration. This keeps legacy tests independent of the `Radius.Core`-only `rad env` commands. Then installs Flux, Git HTTP, and Dapr concurrently with recipe publishing. Publishes Bicep recipes with at most four workers; other callers of the publisher remain serial unless they set `BICEP_RECIPE_PUBLISH_PARALLELISM` to 2, 3, or 4. Waits for every fixture to be ready, restores and verifies the local Bicep extensions, and copies the validated cache into independent worker caches before parallel template compilation.
4. Runs the UCP group first, preserving the custom-provider discovery coverage in Core RP, then runs the other seven standard groups through three concurrent, sequential worker lanes. Each group has its own HOME, Radius configuration, Bicep extension cache, and container-log directory. Core RP retains ten parallel test slots; other standard groups use five.
5. Concurrently runs Dynamic RP, database, multicluster, statestore, and upgrade groups in separate clusters. Dynamic RP uses five parallel test slots and serializes shared provider/type registration; the other isolated groups retain one slot each. Dynamic RP's custom provider metadata is kept out of the standard cluster so it cannot interfere with provider-discovery tests.

Each setup refreshes the retained samples checkout from its `edge` branch and archives previous test reports and container logs before starting a new run. The full lifecycle controls concurrency independently of Make's parallel settings. Manually selected groups still run sequentially, even when your Make settings request parallel execution. All deletion and post-delete checks remain enabled.

Do not start another local functional test run at the same time. Fixture publication and test execution each hold the shared Bicep fixture lock and temporarily configure Bicep to use the extensions published from your checkout. Both phases drain their workers before restoring the original files and releasing the lock, including on failure or interruption.

### 3. Clean up

After reviewing the results, remove the clusters, registry, trusted certificate, and `/etc/hosts` entry:

```bash
make test-functional-local-noncloud-cleanup
```

The command retains logs and test configuration under `dist/local-functional/`. `make test-functional-noncloud-cleanup` is an alias for the same cleanup.

### Run fewer tests

Use this workflow only when you do not need the complete test suite.

First generate the Bicep extension and create the standard test environment:

```bash
make generate-bicep-types
bash build/scripts/local-functional.sh setup
```

To troubleshoot the control plane in an isolated test cluster, prefix the setup command with `LOCAL_FUNCTIONAL_PROFILING=true`. For a manual cloud or non-cloud functional workflow run, select `control-plane-profiling`. Either option enables the profiling listener on UCP, the applications RP, and the dynamic RP for the shared Radius install. The controller does not start a profiler listener. Leave it off for routine tests. The listeners have no authentication and bind to all pod interfaces on ports 6060 (UCP, applications RP) and 6062 (dynamic RP). Restrict access to trusted operators and remove the test cluster after diagnosis.

Run one standard test group by passing its Make target:

```bash
bash build/scripts/local-functional.sh test test-functional-corerp-noncloud
```

Run one test by passing Go test options through Make:

```bash
bash build/scripts/local-functional.sh test test-functional-cli-noncloud \
  GOTEST_OPTS='-count=1 -run Test_CLI_version'
```

Run one group that needs a separate cluster:

```bash
bash build/scripts/local-functional.sh isolated database
```

Replace `database` with `multicluster`, `statestore`, `upgrade`, or `dynamicrp` as needed. Manually selected isolated groups are serialized; do not launch separate runner commands concurrently.

## Verification

The complete test run succeeds when `make test-functional-local-noncloud` exits with status 0.

Test output and per-group gotestsum JSON files are stored under `dist/local-functional/results/`. During the full lifecycle, each worker writes a separate `.log` file there; the runner prints these logs after the workers finish and fails if any worker failed. Container logs are stored under `dist/local-functional/container_logs/`, with separate subdirectories for full-lifecycle groups.

The results and container-log directories contain diagnostics only for the current setup. Previous reports and logs are retained together under `dist/local-functional/results-history/run.*/`, in `results/` and `container_logs/` respectively; do not use those archived files to determine whether the current run passed.

Before cleanup, confirm that Radius is running in the standard test cluster:

```bash
bash build/scripts/local-functional.sh exec kubectl get pods -n radius-system
```

After cleanup, the command prints:

```text
Infrastructure removed; logs and isolated CLI configuration remain in dist/local-functional.
```

For manually selected groups, each package prints `ok` or a successful `gotestsum` summary. A successful end-to-end group creates its expected Radius resources, verifies their state, and removes them according to the selected cleanup mode.

Run `make test-local-functional-runner` to check the runner's amd64/arm64 platform and emulation preflight, image architecture selection, bounded Gateway API discovery readiness, explicit legacy environment deployment and selection, fixture locking/restoration, diagnostics rotation, bounded full-lifecycle concurrency, worker failure propagation, serial selected-group execution, and cleanup using mocked infrastructure commands. These regression checks also run as part of `make test-scripts` and do not require Docker, Kubernetes, or sudo access.

Run `make test-docker-build` to verify the default amd64 and explicit amd64/arm64 Make image recipes without Docker or Go builds. These checks also run as part of `make test-scripts`.

Run `make test-publish-recipes` to check serial and bounded concurrent recipe publishing, module-file exclusion, failure propagation, and worker draining without a registry. These checks also run as part of `make test-scripts`.

## Troubleshooting

### Arm64 setup fails its amd64 compatibility check

Read the Docker error printed before the runner's emulation message. Resolve image-pull or daemon connectivity errors first. An `exec format error` means the Docker host cannot execute the amd64 probe; enable emulation as described in [Arm64 container emulation](#arm64-container-emulation), then retry. Do not just set `DOCKER_DEFAULT_PLATFORM`: that selects images but does not install an emulator.

### Existing test infrastructure

Setup stops instead of replacing an existing test cluster or registry. Remove the previous test infrastructure, then start the test run again:

```bash
make test-functional-local-noncloud-cleanup
make test-functional-local-noncloud
```

### Linux inotify limit is too low

If setup reports that `fs.inotify.max_user_instances` is below 1024, raise it for the current boot:

```bash
sudo sysctl -w fs.inotify.max_user_instances=1024
```

An exhausted inotify limit can leave the Kubernetes API server running without a registered node.

### An isolated test group failed

The runner keeps a failed isolated cluster for inspection. Select the failed group and run a command against its cluster:

```bash
LOCAL_FUNCTIONAL_SUITE=database \
  bash build/scripts/local-functional.sh exec kubectl get pods -A
```

Replace `database` with `multicluster`, `statestore`, `upgrade`, or `dynamicrp`.

Retry the matching test target against the retained cluster:

```bash
LOCAL_FUNCTIONAL_SUITE=database \
  bash build/scripts/local-functional.sh test test-functional-database-noncloud
```

### A complete test run failed

Review `dist/local-functional/results/` and `dist/local-functional/container_logs/`. Run cleanup before starting another complete test run because failed tests can leave resources and provider registrations behind.

### Gateway API discovery is not ready after installation

Newly installed Gateway API resources may not appear immediately in Kubernetes API discovery. The runner refreshes discovery and waits up to three minutes for both GatewayClass and Gateway resource types before checking the Contour gateway. If that wait fails, inspect the Gateway API CRDs and the Radius installation in the retained cluster; authentication and API connection errors fail immediately rather than being retried as missing resources.

### Bicep reports that a local extension has not been restored

`BCP190` for `br:radius-local-registry:5443/radius:<tag>` or `br:radius-local-registry:5443/testresources:<tag>` is a local extension-cache error, not a deployed-resource failure. The runner restores both extensions serially in the selected suite's isolated HOME and verifies a template with `--no-restore` before launching the tests. This avoids relying on concurrent builds to populate a shared cold cache.

The runner uses its existing certificate-covered `radius-local-registry` alias for Bicep extension and recipe publication and consumption. With OCI enabled in the root config, native Bicep publication treats `localhost` as HTTP; using the alias keeps the TLS-only registry working without disabling certificate validation. Docker image pushes and the HTTPS readiness probe retain their localhost endpoints.

Temporary test configs also enable OCI and read the public AWS extension from `br:ghcr.io/radius-project/bicep-types-aws:edge`. Radius and `testresources` continue to use the locally built extensions; recipe/image registries and caller-provided configs restored after the run are unchanged.

If this preparation fails, inspect the restore/build error and confirm that the setup completed and the local registry is running. Tests do not start after a failed extension preparation. Keep the same checkout commit between setup and test commands, because the published extension tags are derived from that commit.

### An older runner left a fixture lock

If the runner reports `Another local functional test run owns the Bicep fixtures`, first confirm that no local functional test run is still active. An older version of the runner used an empty file at `dist/local-functional/test.lock`; the current version uses a directory containing its owner's process ID.

Only when no test run is active, remove the legacy file if it exists:

```bash
if test -f dist/local-functional/test.lock; then
  rm dist/local-functional/test.lock
fi
```

Do not remove an active runner's lock directory. Clean up and restart the complete run as described above.

## Functional test reference

The local workflow above is the recommended path for running all non-cloud functional tests. The following reference material covers manual environments, individual Make targets, cleanup behavior, and CI.

### Existing environment or cloud tests

To run functional tests against an existing environment:

1. Place `rad` on your path.
2. Download Bicep with `rad bicep download`.
3. Complete the [local development environment setup](../contributing-code-debugging/radius-os-processes-debugging.md).
4. For tests that publish packages to GHCR, create a GitHub personal access token and log in to your organization's registry:

   ```bash
   export CR_PAT=<your_pat>
   echo "${CR_PAT}" | docker login ghcr.io -u <your_username> --password-stdin
   ```

5. Publish the Bicep test recipes:

   ```bash
   BICEP_RECIPE_REGISTRY=<registry-name> make publish-test-bicep-recipes
   ```

6. Publish the Terraform test recipes:

   ```bash
   make publish-test-terraform-recipes
   ```

   The publisher uses Bash, `zip`, and `kubectl`; Python is not required for recipe publishing. Run `make test-publish-recipes` to check both recipe publishers without a registry or cluster (`zip` and `unzip` are required).

   Set `TF_RECIPE_MODULE_SERVER_URL` to the URL that test deployments can reach. CI and the local runner use `http://tf-module-server.radius-test-tf-module-server.svc.cluster.local`; direct local tests default to `http://localhost:8999`.

7. Make packages published for the tests publicly readable.

The tests assume the current Kubernetes namespace is `default`.

### Local Bicep registry trust

Bicep rejects registry hosts outside its trusted allowlist. For the secure local registry used by `functional-test-noncloud.yaml`, trust `localhost` and `radius-registry` only for the commands that need them:

```bash
BICEP_TRUSTED_REGISTRIES=localhost,radius-registry \
  BICEP_RECIPE_REGISTRY=localhost:5000 make publish-test-bicep-recipes
BICEP_TRUSTED_REGISTRIES=localhost,radius-registry \
  BICEP_RECIPE_REGISTRY=radius-registry:5000 make test-functional-cli-noncloud
```

Use bare hostnames without `br:`, ports, or paths. Registry trust does not bypass TLS or certificate verification.

### Run tests against an existing environment

To provision Azure resources and run the cloud-capable Core RP, Messaging RP, Dapr RP, and Datastores RP groups:

```bash
./test/executeFunctionalTest.sh <resource-group-name>
```

To run a group directly, call its Make target:

```bash
make test-functional-corerp-noncloud
make test-functional-all-noncloud
```

The supported groups, including `authz`, and variants are defined in [`build/test.mk`](../../../../build/test.mk).

The cloud workflow (`functional-test-cloud.yaml`) selects its jobs with `selectCloudTests` in [`functional-test-matrix.mjs`](../../../../.github/scripts/functional-test-matrix.mjs). The `corerp-cloud` and `ucp-cloud` groups always run with authorization off. They also run on fresh `(authz enforce)` installations when authorization-related paths change, and on scheduled and dispatched runs, which add `(authz dry run)` jobs. Those installations add `--set de.internalAuth.enabled=true` and list `Test.CloudBackend/stateResource` in `dynamicrp.ownedResourceTypes`. Each job uses its own Azure resource group and artifact names.

The `authz` group (`make test-functional-authz-noncloud`) covers internal component authorization. Its startup-log smoke test reads the installed Helm values and checks that every Radius component logs the matching `authz mode=<mode>`. This check requires startup messages to remain available in the current pod logs; use a fresh installation because log rotation can remove those messages from long-running pods. The `authz-noncloud` CI leg installs Radius with `--set global.rbac.dryRun=true --set de.internalAuth.enabled=true` so the test checks a non-default mode with deployment engine internal authentication on; to reproduce that locally, run `rad install kubernetes --reinstall --set global.rbac.dryRun=true --set de.internalAuth.enabled=true` before the tests. The install does not list the user-defined resource types that the `ucp` and `dynamicrp` suites register in `dynamicrp.ownedResourceTypes`: in enforce, Dynamic RP owns a type as soon as the suite registers it in UCP, so those suites also check runtime type registration. Only the `kubernetes-noncloud` legs map the DeploymentTemplate and Flux fixture namespaces; each maps both its resource group and the environment its template creates, because a resource-group grant never covers an environment reference. The `authz-noncloud (authz dry run)` leg then switches the same installation to enforce with `rad install kubernetes --reinstall --chart "${RADIUS_CHART_LOCATION}" --set global.rbac.dryRun=false --set global.rbac.enabled=true --set de.internalAuth.enabled=true`, confirming the UCP execution mode latch token, and reruns only `Test_AuthzMode_LoggedByEveryComponent` and `Test_EngineDeploy` with `AUTHZ_EXPECTED_MODE=enforce` to check the switch path. Every group, including the full `authz` group, runs on a fresh enforce installation in its own `(authz enforce)` job, so the switch step does not rerun them. The deployment engine follows the global mode. In enforce, Applications RP accepts an environment whose Kubernetes namespace already exists only when that namespace has a `radius-template` RoleBinding to the environment's template service account; tests that pre-create an environment namespace create the namespace and that binding with `rp.PrepareEnvironmentNamespace`, as an administrator would. The helpers create the binding only when `AUTHZ_EXPECTED_MODE` is `dryRun` or `enforce` (dryRun would otherwise log a would-deny), so off-mode runs keep the setup an off-mode user has. Use the same chart and `rad` installer for both modes: reinstall preserves stored image and registry values. `Test_EngineDeploy` runs `rad deploy` for each template shape and must reach a deployed state in every mode. Enforce deployments need a deployment engine with UCP credential broker support; CI installs the `edge` deployment engine image, so a local run against an older engine fails in enforce. In enforce, UCP approves `extension kubernetes` resources only in the namespace of an environment the deployment binds, so the `KubernetesExtensionFirstDeploy` case writes its ConfigMap into the environment namespace. Enforce's preflight rejects some deployments that fail in every mode before a resource provider runs, so `Test_InvalidResourceIDs`, `Test_BicepRecipe_ResourceCreationFailure` and `Test_RecipePacks_NoProvider_Failure` expect UCP's error text in enforce; each still checks that the deployment fails. `Test_Kubernetes_Extensibility` deploys a template of only `extension kubernetes` resources, which enforce rejects by design, so in enforce it checks the rejection and that the Secret was not created. To run the `authz` group locally, start from a `rad` workspace whose default environment exists, such as the standard test environment above. `Test_EngineDeploy` creates the environment it deploys into for the `ApplicationByID` and `KubernetesExtensionFirstDeploy` cases and passes it to `rad deploy --environment`; the `FullTemplate` and `EnvironmentOnly` templates create their own, but `rad deploy` still validates the workspace default when one is set. `Test_Boundary_ControllerNamespaceMapping` skips unless Radius is installed with the namespace mapping CI uses: `--set global.rbac.namespaceMappings.authz-boundary-mapped.revision=1 --set 'global.rbac.namespaceMappings.authz-boundary-mapped.resourceGroups[0]=/planes/radius/local/resourceGroups/authz-boundary-mapped'`.

The authorization leg selects Radius participant images through `global.imageRegistry` and `global.imageTag`, because non-Off protocol checks reject per-component image overrides.

`Test_Boundary_InternalCallers` checks each legitimate internal caller in every mode: `rad` through the Kubernetes aggregation proxy, asynchronous operation polling, and health and metrics scrapes. Each positive case shows that the caller is served; each negative case calls the same path without credentials and expects enforce to reject it and off and dryRun to serve it. The metrics listener must not serve API paths in any mode. CI also runs it in the `corerp-noncloud` leg with authorization off.

#### Applications.Core regression suite

`Test_ApplicationsCoreRegression` runs automatically in the Core RP jobs through the shared `corerp.RunRegression` entry point. Add direct API resource regressions there, not to workflow selectors. Its resource type cases are derived from the self-hosted built-in provider manifests in [`deploy/manifest/built-in-providers/self-hosted`](../../../../deploy/manifest/built-in-providers/self-hosted), so they cover every registered user resource type except the deployment engine's `Microsoft.Resources/deployments`. Each case lists the type through UCP and reads a missing resource, which must return the handler's `NotFound` error targeting that resource ID rather than the router's fallback error, which has no target. These calls do not use the deployment engine, so they also pass in enforce. Its secretStore cases cover create, GET redaction, PATCH, listSecrets, deletion, repeat deletion, recreation, explicit references, application/environment-derived namespaces, and namespace overrides. Backing Secret UID and state assertions distinguish owned, adopted, labeled, replaced, shared, and missing Secrets. A protected-looking name in an ordinary namespace must remain usable; the dry-run jobs' zero-would-deny gate remains unchanged. Standalone secretStore `properties.environment` is not currently honored; environment-derived coverage goes through an application.

Run the suite against the current disposable installation and workspace:

```bash
make test-functional-corerp-noncloud GOTEST_OPTS='-count=1 -run ^Test_ApplicationsCoreRegression$$'
```

The `authz` group runs the same suite in the installed mode, and every Core RP job runs it, including `corerp-noncloud (authz enforce)`, so ordinary secretStore use is checked under enforcement. Admission denials for protected control-plane references are covered by unit tests.

`Test_SecretStores_Upgrade` runs in the isolated `upgrade-noncloud` job. It installs the released **0.62.0 chart and binaries**, creates a record, upgrades in place to the candidate chart and images, and verifies read/update/delete/recreate behavior and retention of the pre-upgrade Secret. The baseline intentionally predates UID ownership; do not replace it with a version-renamed candidate chart. This test uninstalls Radius and requires a disposable cluster. It also requires network access to the released chart and images. Run it with `make test-functional-upgrade-noncloud GOTEST_OPTS='-count=1 -run ^Test_SecretStores_Upgrade$$'`.

The deterministic UID-precondition race runs separately in `make test`: `TestDeleteRadiusSecret_UIDPreconditionAPIServer` replaces a Secret between the controller's GET and DELETE against an isolated real API server. It verifies the conflict, retryable Radius record, and preservation of the replacement on retry. For a targeted run, set `KUBEBUILDER_ASSETS` using `go tool setup-envtest use -p path '1.30.*'` and run `go test ./pkg/corerp/frontend/controller/secretstores -run '^TestDeleteRadiusSecret_UIDPreconditionAPIServer$' -count=1`.

Tests that use the rogue client helper (`test/rogue`) run a pod from the `rogue-client` image, which is built from source like `magpiego` and `testrp` and resolved from `DOCKER_REGISTRY` and `REL_VERSION`. It is never published to `ghcr.io/radius-project`: `make docker-build` and `make docker-push` include it, but the GoReleaser publish configuration excludes it, so it exists only in CI and local registries. To use it locally, build and push it to a registry your cluster can pull from, for example `make docker-build-rogue-client docker-push-rogue-client DOCKER_REGISTRY=<registry> DOCKER_TAG_VERSION=<tag>`, then run the tests with the same `DOCKER_REGISTRY` and `REL_VERSION=<tag>`.

### Run a special test group

`make test-functional-all-noncloud` excludes these isolated groups:

| Target                                       | Requirements and behavior                                                                                                                          |
|----------------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------|
| `make test-functional-multicluster-noncloud` | Requires a second Kubernetes cluster, a target-cluster Secret mounted into Radius, and `RADIUS_TEST_EXTERNAL_KUBECONFIG` for the test process.     |
| `make test-functional-database-noncloud`     | Requires Radius installed with `--set database.enabled=true` (PostgreSQL-backed control plane) instead of the default Kubernetes API server store. |
| `make test-functional-statestore-noncloud`   | Destructive lifecycle test that installs, purges, and reinstalls Radius. Run it only on a dedicated cluster.                                       |
| `make test-functional-upgrade-noncloud`      | Exercises the Radius upgrade path, including `rad upgrade kubernetes`, and performs its own install/upgrade lifecycle.                             |

The local runner provisions dedicated clusters for these groups. When running them manually, do not use a shared development cluster.

The upgrade group includes `Test_RadUpgradeFromReleasedVersion`, which downloads the published v0.62.0 CLI for the host platform, verifies its release SHA-256 checksum, installs its actual chart and images, and upgrades to the build under test. It requires access to GitHub release assets and the published Helm chart and images. Before installing the baseline, it removes the two controller CRDs left by earlier installs, refusing to proceed if either still has instances; use a dedicated cluster. This covers the SSA-installed `RollingUpdate` to `Recreate` migration, release status, Deployment identity, and controller readiness. Keep the baseline pinned to a release with the old strategy while this compatibility path is supported. `Test_RadUpgradeKubernetes` separately exercises flags and value preservation using copies of the current chart with changed version metadata; those copies do not provide released-version compatibility coverage.

For database tests, install Radius into a fresh cluster with `--set database.enabled=true`.

For multicluster tests, create a `target-kubeconfig` Secret in `radius-system`, install Radius with `global.targetCluster.enabled=true`, and set `RADIUS_TEST_EXTERNAL_KUBECONFIG` to the host-side kubeconfig. The target kubeconfig must verify TLS. With `global.rbac.enabled`, also set `de.internalAuth.enabled=true`. UCP then provisions the shared [target cluster prerequisites](../../../../deploy/Chart/README.md#target-cluster-prerequisites-under-component-authorization) when the kubeconfig may, and returns `TargetClusterNotReady` naming anything still missing. UCP creates the test namespaces, per-environment template service accounts and their bindings on the target; tests that deploy into a namespace Radius did not create, including an environment namespace that already exists such as `default`, need an administrator RoleBinding there.

The `multicluster-noncloud` CI leg runs these tests with authorization off, and its authorization dry-run leg runs them in dryRun. After the dry-run leg's would-deny check, the workflow's generic enforce-mode step switches the same install to enforce, turning on `de.internalAuth.enabled` in the same reinstall, and reruns the tests named by the leg's `enforceTests` regex in `.github/scripts/functional-test-matrix.mjs`. For this leg those are `Test_MultiCluster_TargetProvisioning`, which runs only when `AUTHZ_EXPECTED_MODE=enforce` and checks the identities UCP created on the target, `Test_MultiCluster_TargetIdentity`, `Test_MultiCluster_LegacyContainer` and `Test_MultiCluster_TerraformRecipe`. `Test_MultiCluster_BicepContainer` is not run in enforce until the Deployment Engine deploys with broker-issued target tokens ([azure-octo/deployment-engine#764](https://github.com/azure-octo/deployment-engine/pull/764)).

#### Exercise persisted-hash compatibility during an upgrade

[`Test_HashCompatibilityUpgrade`](../../../../test/functional-portable/upgrade/hash_compatibility_test.go) is an opt-in, destructive scenario within the isolated upgrade group. Supply distinct baseline and candidate control-plane images, accessible to the dedicated cluster, and keep the repository's development chart unchanged:

```bash
RADIUS_HASH_BASELINE_REGISTRY=<baseline-registry> \
RADIUS_HASH_BASELINE_TAG=<baseline-tag> \
DOCKER_REGISTRY=<candidate-registry> \
REL_VERSION=<candidate-tag> \
make test-functional-upgrade-noncloud \
  GOTEST_OPTS='-count=1 -run ^Test_HashCompatibilityUpgrade$'
```

Both baseline variables are required; omitting both skips this scenario, and providing an incomplete or identical baseline/candidate pair fails before installation. Use the normal custom-build workflow to prepare the images. Preserve the baseline source revision and image digests with the run's evidence. Set `DE_IMAGE` and `DE_TAG` together when using a custom registry, as for the other upgrade tests. `RADIUS_HASH_WORKLOAD_IMAGE` can override the default Alpine test workload with an image that provides `/bin/sh` and `sleep`.

The test installs its own small Terraform module server using the existing module-server manifest. Its Terraform fixture uses the built-in `terraform_data` resource, so no cloud account or external Terraform provider is required. It pauses only the Radius control-plane Deployments while preparing test-owned legacy datastore, tracking, and Terraform-state identities, restores the baseline, then performs a real image upgrade with version preflight enabled. After the upgrade it waits up to 10 minutes for every component to record a completed SHA-256 migration in the `radius-sha256-migration` ConfigMap. The scenario checks workload pod/template/ReplicaSet/restart identities, that each legacy record was moved to its current name exactly once, that the Terraform state moved with its lineage and managed-resource identity and left its legacy lock held, that the workload kept its secret hash and gained the recorded `radapp.io/secret-hash-sha256` annotation, writes during rollout, no-op and intentional updates, and deletion.

This is historical-format fixture coverage using actual baseline and candidate binaries. It does not establish the safety of mixed writers when one binary understands only SHA-1. A release-to-release claim still needs real release artifacts and a supported incremental version route; do not obtain it by inventing chart versions or disabling preflight.

### Check authorization logs for would-deny and denied requests

Every `(authz dry run)` job except `authz-noncloud` fails if any component logged that an authorization check would deny a request (`authzWouldDeny=true`). Under enforcement those requests would be rejected, so this catches false positives before enforcement is turned on. Every `(authz enforce)` job except the `authz-noncloud` ones fails if any component logged a denial (`authzDenied=true`), which catches background requests that are rejected without failing a test. The `authz-noncloud` jobs are exempt from both checks because their tests send requests that must be denied. Treat every reported line as a bug to fix in the check or the caller. To run the same checks locally, install Radius in the mode, run a group, then check the current kube context:

```bash
rad install kubernetes --set global.rbac.dryRun=true
make test-functional-corerp-noncloud
make authz-would-deny-check

rad install kubernetes --reinstall --set global.rbac.enabled=true --set global.rbac.dryRun=false --set de.internalAuth.enabled=true
make test-functional-corerp-noncloud
make authz-denied-check
```

The check reads current and previous container logs from every Radius pod (labeled `app.kubernetes.io/part-of=radius`) in `radius-system`. Other pods, such as Contour, are skipped. A pod that runs a Radius component container without the label fails the check. Set `AUTHZ_NAMESPACE` to read another namespace, or pass extra arguments with `AUTHZ_WOULD_DENY_ARGS`, such as `AUTHZ_WOULD_DENY_ARGS="--cluster --logs-dir ./dist/authz-logs"` to also scan saved logs. Both targets share [`.github/scripts/authz-would-deny-allowlist.txt`](../../../../.github/scripts/authz-would-deny-allowlist.txt). It is only for tracked diagnostics that no fix removes; each entry must start with the issue reference. Do not add entries for lines a fix can remove.

CI wraps the entire functional-test command with [`.github/scripts/run-with-authz-logs.sh`](../../../../.github/scripts/run-with-authz-logs.sh), which requires Bash (including macOS Bash 3.2), `jq`, `kubectl`, and Perl. It watches pods from the initial inventory's resource version, follows each container incarnation, and retains logs for replaced pods until the command finishes. Perl bounds each raw watch object to 16 MiB before `jq` parses it, including incomplete objects. It collects logs only from pods labeled `app.kubernetes.io/part-of=radius`, because only Radius components log authorization decisions; other pods in the namespace, such as Contour, are skipped. A pod that runs a Radius component container without the label fails collection. The collector uses a separate directory containing only `radius-system` logs; the test-owned `dist/container_logs` streams can stop when their first test ends and are not reliable gate evidence. Collection failures, including an interrupted watch, fail the job. CI requires the collector's `complete` marker before scanning its files and uploads the files even on failure. The collector's process-level tests remain in Python and run alongside the gate's shell tests with `make test-authz-would-deny-check`. To collect the same evidence locally, use a new directory for each run:

```bash
AUTHZ_LOG_DIR=./dist/authz-logs-run1 \
  bash .github/scripts/run-with-authz-logs.sh make test-functional-corerp-noncloud
make authz-would-deny-check AUTHZ_WOULD_DENY_ARGS="--collector-dir ./dist/authz-logs-run1"
```

`make authz-would-deny-check` passes `--require-dry-run`, and `make authz-denied-check` passes `--mode enforce --require-startup`; each requires startup logs reporting the matching `authz mode=dryRun` or `authz mode=enforce` from `ucp`, `applications-rp`, `dynamic-rp`, and `controller`, checking every current replica. With `--collector-dir DIR`, the check requires the collector's `complete` marker and reads startup evidence only from `<pod>.<uid>.<container>.<restart>.log` files matching the live pod UID and container restart count. This preserves startup evidence after kubelet log rotation without accepting logs from replaced pods or earlier container restarts. All retained collector logs are still scanned for would-deny or denied lines, including replaced pods. Without `--collector-dir`, startup verification reads live container logs; arbitrary `--logs-dir` files and previous-container logs cannot substitute for startup evidence. Missing components, missing matching collector files or startup messages, and other modes fail the check. Pod-listing failures, unreadable current or previous logs, file traversal/read errors, and empty saved-log directories also fail rather than reporting a clean run. An allowlist cannot bypass these errors. To scan saved logs without accessing a cluster or verifying startup modes, invoke the script directly with `--logs-dir DIR`.

### Configure test execution

| Variable                          | Purpose                                                                                                                                                                |
|-----------------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `TEST_TIMEOUT`                    | Overrides the Go test timeout. The default in `build/test.mk` is `1h`.                                                                                                 |
| `DE_IMAGE`, `DE_TAG`              | Select the Deployment Engine repository and tag for every test-owned upgrade-test install and upgrade. Set both together or leave both empty to retain chart defaults. |
| `RADIUS_TEST_EXTERNAL_KUBECONFIG` | Points multicluster tests at the external workload cluster.                                                                                                            |
| `TF_RECIPE_MODULE_SERVER_URL`     | Overrides the Terraform recipe module server URL.                                                                                                                      |
| `RADIUS_TEST_FAST_CLEANUP`        | Selects standard or fast cleanup.                                                                                                                                      |

Set `RADIUS_REGISTRY_CERT_FILE` when Radius images come from a registry that uses a private CA.

### Control test cleanup

- **Standard cleanup** is the default for local development. It waits for resource deletion and surfaces failures.
- **Fast cleanup** is the default in CI. It starts deletion without waiting and relies on removal of the per-run cluster and cloud resource group.

Set `RADIUS_TEST_FAST_CLEANUP=true` only for disposable environments. Do not use fast cleanup to validate teardown behavior because it intentionally ignores deletion errors.

### Resource deletion order

Tests delete applications, application-scoped resources, environments, and recipe packs in that order. Recipe-backed resources must be deleted before their environment or recipe pack because deletion loads environment configuration.

### Run or debug tests in VS Code

Set `go.testTimeout` to `60m` and add `-v` to `go.testFlags`. Set `RAD_PATH` in `go.testEnvVars` when CodeLens cannot resolve the locally built CLI.

### How the tests run in CI

The `functional-test-noncloud.yaml` and `functional-test-cloud.yaml` workflows build Radius, publish test assets, create isolated infrastructure, run each selected group, capture diagnostics, and remove the test infrastructure.

[`.github/scripts/functional-test-matrix.mjs`](../../../../.github/scripts/functional-test-matrix.mjs) selects the non-cloud jobs. Each job installs Radius on its own cluster in one authorization mode, and the jobs run in parallel, so extra modes add jobs rather than wall time:

| Run | Off | DryRun | Enforce | Jobs |
| --- | --- | --- | --- | --- |
| Full: scheduled, release PRs, deployment-engine dispatches, manual `full` | All 14 groups | All 14 groups | All 14 groups, plus `authz-noncloud` with the external TLS provider | 43 |
| PRs to `main` or `features/*` and the `main` merge queue that change `authz` paths | All 14 groups | `authz-noncloud`, `corerp-noncloud`, `kubernetes-noncloud` and `multicluster-noncloud` | All 14 groups, plus `authz-noncloud` with the external TLS provider | 33 |
| Other PRs to `main` or `features/*` and the `main` merge queue | 10 groups, omitting `daprrp`, `datastoresrp`, `msgrp`, and `authz` | None | None | 10 |

The `authz` paths are defined in [`.github/workflows/__changes.yml`](../../../../.github/workflows/__changes.yml). Missing change-detection results select the authorization set. Off jobs keep the group name; the other jobs append `(authz dry run)` or `(authz enforce)`. Enforce jobs install with `global.rbac.enabled=true` and `global.rbac.dryRun=false`. DryRun jobs install with `global.rbac.dryRun=true`. Both modes set `de.internalAuth.enabled=true`, because the deployment engine follows the global mode. The external TLS job also sets `global.rbac.tls.provider=external` so `Test_Boundary_ExternalModeTokenReplay` runs. The `statestore` and `upgrade` groups install Radius themselves and read the mode from `AUTHZ_EXPECTED_MODE`. `Test_RadUpgradeFromReleasedVersion` and `Test_SecretStores_Upgrade` start from the v0.62.0 release, which predates internal authorization, so they run only in Off and skip in the other modes with that reason. `Test_DeploymentTemplate_Recipe` skips in enforce because enforce denies recipe provider requests under a DeploymentTemplate or GitOps source ([#14306](https://github.com/radius-project/radius/issues/14306)). Cloud coverage is unchanged.

The Off `corerp-noncloud` job also verifies that authorization is off by default. The authorization jobs do not cover user-facing RBAC. The `authz` path filter covers the internal authentication code (UCP's ingress, request-header and execution authorization, UCP configuration, and the controller and dynamic-rp service wiring), the `rad install kubernetes` and `rad upgrade kubernetes` certificate, TLS provider and protocol paths in `pkg/cli/helm`, and the relevant controller, model, conversion, shared helper, regression-suite, test-target (`build/test.mk`), and self-hosted built-in manifest changes. Preserve explicit both-disabled coverage when user-facing RBAC lands.

The Dapr Redis readiness and startup diagnostics unit tests run on every PR through `make test-dapr-helpers`. `make test` checks the legacy suites' inventory so new tests require a coverage decision.

Scheduled runs (01:00, 13:00, and 19:00 UTC), release PRs, deployment-engine dispatches, and manual runs retain full coverage. Manual runs lack a comparison base, so `test-profile: pr` runs the 32-job authorization PR set. Regressions outside the `authz` paths may escape reduced PR coverage until a scheduled run. Local Make targets still run their complete groups.

The scheduled purge workflows remove cloud resources left by cancelled or timed-out runs. The `long-running-azure.yaml` workflow uses published Radius artifacts while running diagnostics from the `main` workflow checkout.

Download the `all_container_logs` artifact to investigate a run. Treat downloaded logs as potentially sensitive.

Run `make test-cluster-diagnostics` to test the diagnostic scripts without accessing a cluster.

### Diagnose Terraform provider failures

Failed `corerp-cloud` jobs print a selected Terraform diagnostic summary in the **Collect cluster diagnostics** step. The same summary is saved as `corerp-cloud-terraform-diagnostics.log` in the `corerp-cloud_container_logs` artifact. Collection is limited to 120 seconds, with a 15-second limit per request, and does not replace the test result.

The summary includes runner memory, node capacity and pressure, warning event identities, and the state of `applications-rp` and `dynamic-rp` containers. It includes current and previous termination reasons, exit codes, signals, timestamps, memory requests and limits. For running containers, it reads available cgroup memory usage, peak, limit, OOM counters, CPU counters, and task counts. These are post-test snapshots and container-lifetime counters, not measurements of an individual provider process. A provider can be killed without restarting its parent container; check cgroup OOM counters as well as pod termination state. Unavailable cgroup files are omitted. If no counters can be read, or a container or request is inaccessible, collection reports the failure.

Provider error summaries count JSON log records that match schema errors, provider-start timeouts, or a plugin that did not respond. They read at most the last 40 minutes, 2000 lines, and 1 MiB per container, including the previous container when it has restarted. Counts are not failed-operation counts; one error can appear in several records. Non-JSON records are counted but their contents are not printed. The summary excludes raw provider logs, event and termination messages, pod environment values, and process command lines. This collection does not enable Terraform trace logging.

To collect the same summary locally, use a Linux host with Bash, `kubectl`, `jq`, GNU coreutils (`timeout`), procps (`free`), and access to your selected cluster. Run `bash .github/scripts/collect-terraform-diagnostics.sh` on that host. The collector does not support native macOS execution. Run `make test-cluster-diagnostics` to check the collector with stub commands; it does not require a cluster.

### Diagnose long-running Azure test failures

The scheduled `long-running-azure.yaml` workflow uses a published release for the CLI, control plane, and test source. Releases do not publish test images, so the workflow builds the Magpie test image from that test source and pushes it to the functional-test registry under a run-specific `test-` tag. Its diagnostics scripts run from the workflow checkout on `main`, so diagnostic improvements do not require a new Radius release.

LRT excludes only `Test_AuthzMode_LoggedByEveryComponent` from authorization coverage because persistent pods can outlive startup-log retention ([#13558](https://github.com/radius-project/radius/issues/13558)). Before running the cloud and non-cloud aggregates, it checks rollout readiness for `ucp`, `applications-rp`, `dynamic-rp`, and `controller` in `radius-system`, with a 120-second rollout timeout per deployment and diagnostics enabled. Each deployment must also have at least one ready replica; a completed rollout scaled to zero does not pass. A readiness failure stops the run without restarting pods. Other authorization tests remain selected, and fresh-install CI still requires the startup-mode message. These readiness checks do not verify the effective authorization mode; LRT no longer performs that startup-log assertion.

The LRT setup script [`.github/scripts/manage-radius-installation.sh`](../../../../.github/scripts/manage-radius-installation.sh) defines the required Helm overrides in `REQUIRED_CHART_VALUES`, shared by fresh installs, upgrades, and existing same-version reconciliation. These include a `1Gi` memory limit for `dynamic-rp` to avoid Terraform AWS provider startup stalls caused by memory reclaim. For matching versions, setup checks both AWS IRSA token volumes and the `dynamic-rp` memory limit, reconciles missing or outdated settings through a Helm upgrade, and verifies both settings afterward. Keep LRT-specific configuration in that array rather than changing global chart defaults or using `kubectl set resources`, which can cause field-ownership conflicts on later upgrades.

Download the `all_container_logs` artifact from a successful or failed run. Alongside the released test harness's logs, it contains:

- `all-tests-pod-states.log`: final pod, node, and event descriptions.
- `all-diagnostics/window-start.txt`: the UTC start of the test command, used to filter the final container log sweep.
- `all-diagnostics/events-*.log`: timestamped event JSON and `radius-system` pod summaries sampled throughout the test command, with a 60-second delay between samples. These preserve events that may expire before the final snapshot.
- `all-diagnostics/radius-system/containers.tsv`: pod UIDs, restart counts, images, and separate current/previous container identities and start/finish timestamps, without pod environment values. Missing fields are `-`; a running container has no current finish time. The column order is recorded in `collection.log`.
- `all-diagnostics/radius-system/*.current.log` and `*.previous.log`: timestamped retained container logs from the test window. Previous logs are requested for containers reporting a restart.
- `all-diagnostics/collection.log` and `sampler.log`: requested windows, collection times, command outcomes, capture failures, and limit notices.

The sampler stops with the wrapped command, including on cancellation, without replacing its exit status. A 130-minute safety ceiling exceeds the workflow's existing 120-minute test-step timeout. Sampling is capped at 20 MiB. The final container log sweep has a 120-second budget, a 10 MiB cap per capture, and a 100 MiB combined cap; individual requests are bounded to 15 seconds plus a two-second termination grace period. Final diagnostic collection has a five-minute workflow timeout and runs before artifact upload and cluster cleanup.

Container logs cannot recover deleted pods or rotated history, and `--previous` covers at most one restart of a surviving container. An old OOM termination is not evidence of an OOM during this run; compare its timestamp with `window-start.txt`. A quiet log interval alone does not prove rotation or a stalled collector. `FAILED` entries, output caps, cancellation, or a collection timeout can leave incomplete captures. Use the cluster's existing Azure monitoring for historical CPU, memory, throttling, and logs no longer retained by Kubernetes. Treat downloaded logs as potentially sensitive.

To collect the same diagnostics locally, use Bash, `kubectl`, `jq`, and GNU coreutils (`timeout`) with your selected cluster. Use an absolute output path and a fresh directory for each run:

```bash
export RADIUS_CONTAINER_LOG_PATH="$PWD/dist/lrt-diagnostics-local"
export DIAGNOSTICS_NAME=all
bash .github/scripts/run-with-cluster-diagnostics.sh \
  make test-functional-corerp-noncloud
# Run this even if the test command fails.
DIAGNOSTICS_LOG_NAMESPACES=radius-system \
  bash .github/scripts/collect-cluster-diagnostics.sh
```

`DIAGNOSTICS_SAMPLE_INTERVAL` overrides the sampling delay in seconds. `DIAGNOSTICS_SINCE_TIME` overrides the saved window with a UTC timestamp such as `2026-09-17T10:00:00Z`; without either window, the collector records that container logs were skipped rather than fetching unbounded history. `DIAGNOSTICS_COLLECTION_SECONDS` overrides the container sweep's time budget. Other functional workflows retain their existing snapshot behavior unless they opt in with `DIAGNOSTICS_LOG_NAMESPACES`.

Run `make test-cluster-diagnostics` to exercise collection, limits, failures, command status preservation, and sampler cancellation with a stubbed `kubectl`; it does not access a cluster. This optional target requires `jq` and GNU coreutils (`timeout`). The Run Script Tests CI job invokes it separately; it is not a prerequisite of `make test` or `make test-scripts`, so those commands do not acquire these additional tool requirements.

### AWS test-network cleanup

The DocumentDB and MSK mechanics tests each create their own VPC, subnets, cluster, and, for DocumentDB, subnet group. Test-local cleanup runs after assertion failures and waits for dependencies before deleting the network. In CI, the VPC and subnets also receive repository, workflow run, run attempt, and fixture-kind tags when they are created. These tags allow recovery even if setup stops before it returns the resource IDs.

The [AWS network cleanup workflow](../../../../.github/workflows/cleanup-aws-test-networks.yaml) runs on a separate runner when the cloud functional workflow completes, including failure or cancellation. It runs trusted `main` code, checks that the owning run attempt has completed, and deletes only that attempt's tagged networks and their named test dependencies. All invocations use one concurrency group with `queue: max` and never cancel active cleanup or replace a pending run, so scheduled and post-run recovery cannot delete the same resources at the same time. An hourly recovery pass checks all tagged networks without an age delay, but still requires the owning run attempt to have completed. Active runs and resources without complete ownership tags are not claimed. A failed ownership check, GitHub lookup, AWS request, or deletion fails cleanup rather than reporting success. On failure, the workflow creates or updates one open `test-failure` issue titled `AWS test-network cleanup failed` with a link to the latest failed run. Existing untagged leaks need an owner's review; this workflow does not claim them.

The cleanup runner needs the existing AWS test role, the configured `AWS_REGION`, and a GitHub token with Actions read and Issues write access. The role must permit EC2 VPC/subnet discovery and deletion, DocumentDB cluster/subnet-group/snapshot discovery and deletion, and MSK cluster discovery and deletion. It must also permit reading the dependency tags. DocumentDB cleanup attempts deletion in `available`, `failed`, `incompatible-network`, and `incompatible-restore` states with `SkipFinalSnapshot=true`; AWS state rejections are retried. Both recovery and test-local cleanup retain the DocumentDB subnet group and network if final snapshots remain or cannot be checked, so a later recovery pass can find them through the tagged VPC. No shared network is introduced, and cleanup never force-deletes AWS-managed network interfaces. Local runs retain test-local cleanup; a stopped local test process has no CI recovery workflow.

Run the recovery regression tests without cloud credentials:

```bash
go test ./test/functional-portable/corerp/cloud/mechanics -run '^TestAWSNetwork' -count=1 -race -timeout 5m
go test ./test/functional-portable/corerp/cloud/mechanics -run '^TestAWSNetwork' -skip '^TestAWSNetworkStatefulRecovery' -count=20 -race -timeout 5m
node --test .github/scripts/report-aws-network-cleanup-failure.test.mjs
```

They exercise ownership and run-state checks, partial setup, failed tests, repeated deletion, dependency ordering, and discovery errors against local HTTP endpoints and an in-memory AWS transport. An entry-point regression runs `Test_AWSCleanupNetworks` in both modes with fake AWS and GitHub endpoints, including paginated discovery, recent networks, run selection, and active-run protection. The stateful cases keep clusters and final snapshots present until deletion, delay their disappearance, and reject foreign resources and denied requests. They also cover clusters left in terminal failure states after creation. These cases use the normal polling delays and take about 90 seconds; the second command repeats only the faster checks. The destructive `Test_AWSCleanupNetworks` entry point is skipped unless `RADIUS_TEST_AWS_NETWORK_CLEANUP` is explicitly set by the cleanup workflow or the isolated regression process. The Node.js tests check failure-issue creation, updates, and discovery errors without GitHub access.

### Cloud credentials in CI (federated identity)

The cloud CI workflows - `functional-test-cloud.yaml`, the long-running test `long-running-azure.yaml` ("LRT"), and the two scheduled purge jobs - authenticate to Azure and AWS with **federated identity only**. No static cloud secrets (service-principal passwords or AWS access keys) are stored in GitHub; every credential is a short-lived token minted from an OIDC trust. Two distinct trusts are in play:

- **Runner -> cloud.** The GitHub Actions runner gets tokens from GitHub's OIDC provider (`token.actions.githubusercontent.com`), and Azure CLI / `aws-actions/configure-aws-credentials` exchange them for short-lived credentials that the test and purge code use to verify and delete cloud resources. Every such job sets `permissions: id-token: write`. The cloud functional workflow uses [`.github/scripts/azure-oidc-login.mjs`](../../../../.github/scripts/azure-oidc-login.mjs) for Azure login. The Test ACR uploader loads this script from `github.repository` at `needs.setup.outputs.TRUSTED_SHA`; candidate test jobs load it from `github.repository` at `github.sha`. Both use a separate helper checkout, so older PR branches do not need to contain it. The build job runs candidate code without Azure login; the trusted uploader does not execute candidate code. The helper retries only GitHub token request timeouts, selected connection errors, and HTTP 408, 429, 500, 502, 503, and 504 responses, with at most three requests, a 30-second limit per request, and two- and four-second delays. Permission, certificate, invalid-response, Azure login, and subscription errors fail without retry. Each Azure-authenticated job clears the Azure CLI account cache after cleanup. Run `make test-azure-oidc-login` to check this path locally without cloud access.
- **Radius control plane -> cloud.** The Radius pods (service accounts `ucp`, `applications-rp`, and `dynamic-rp` in `radius-system`; only `ucp` when authorization is enforced, where the resource providers use brokered tokens) assume a cloud identity through the *cluster's own* OIDC issuer - Azure Workload Identity on Azure, IRSA on AWS - using a projected service-account token (audience `sts.amazonaws.com` for AWS). Radius reads the target identity from the credential registered with `rad credential register azure wi` and `rad credential register aws irsa`; enabling it requires installing the chart with `--set global.azureWorkloadIdentity.enabled=true` and `--set global.aws.irsa.enabled=true` (the LRT does this in [`.github/scripts/manage-radius-installation.sh`](../../../../.github/scripts/manage-radius-installation.sh)).

The identities are carried in repository secrets rather than in the workflow files:

| Secret                                             | Assumed by                                                          | Trust                                                     |
|----------------------------------------------------|---------------------------------------------------------------------|-----------------------------------------------------------|
| `AWS_GH_ACTIONS_ROLE`                              | the runner, via `configure-aws-credentials`                         | GitHub OIDC -> IAM role                                   |
| `FUNC_TEST_RAD_IRSA_ROLE`                          | the Radius pods, via IRSA                                           | cluster OIDC issuer -> IAM role                           |
| `AZURE_SP_TESTS_APPID` + `AZURE_SP_TESTS_TENANTID` | both the runner (Azure CLI) and the Radius pods (workload identity) | GitHub OIDC and AKS OIDC -> AAD app federated credentials |
| `FUNCTEST_AWS_ACCOUNT_ID`                          | the AWS account id in the environment `awsScope` (not a credential) | -                                                         |

#### Provision the AWS identities

The AWS identity resources are owned by the [`radius-project/wellknown`](https://github.com/radius-project/wellknown) Terraform layers. Do not create OIDC providers or edit role trust policies manually because a later Terraform apply will overwrite that drift.

Apply the layers in order whenever the LRT cluster is created or rotated:

1. `modules/20-functional-tests` publishes `workload_identity_issuers`, containing both the blob-hosted KinD issuer and the managed AKS issuer, plus the Radius service-account subjects.
2. [`modules/21-functional-tests-aws`](https://github.com/radius-project/wellknown/tree/main/modules/21-functional-tests-aws) creates or reuses an IAM OIDC provider for each issuer. It creates the IRSA role trusted by every issuer and the GitHub Actions role trusted by the Radius repository.
3. `modules/30-functional-tests-github` publishes the resulting role ARNs as `FUNC_TEST_RAD_IRSA_ROLE` and `AWS_GH_ACTIONS_ROLE`.

The GitHub Actions role allows 5400-second sessions, and the LRT workflow requests that duration to leave headroom over the 60-minute functional-test window. Its generated subject patterns include branch refs, so the scheduled `main` run uses `repo:radius-project/radius:ref:refs/heads/main` without a separate trust-policy edit.

### Terraform provider configuration test

`Test_TerraformRecipe_AzureResourceGroup` in `test/functional-portable/corerp/cloud/resources` checks both the registered Azure provider and a custom provider alias. The custom case loads the tenant from a secret store, loads the client ID through `envSecrets`, and enables OIDC through `env`. Invalid environment defaults ensure the explicit provider fields and secret-backed environment value must take effect. It uses the registered Azure workload identity and replaces the skipped PostgreSQL provider test; no database or fixed readiness delay is needed. The custom case uses a separate fixture, `corerp-resources-terraform-azurerg-custom-provider.bicep`, so neither fixture needs conditional resources.

Both cases keep their Kubernetes state Secret until normal Terraform destroy completes. The Terraform driver does not record Azure scope IDs, such as resource groups, as output resources, so the test uses the Azure SDK instead. It checks that the Azure resource group exists after deployment and that both the group and state Secret are absent after deletion, even when `RADIUS_TEST_FAST_CLEANUP=true`. The resource group checks poll for up to three minutes, because Azure Resource Manager reads can trail a completed create or delete. The test recipes pin azurerm `~> 4.54`. From 4.54.0 the provider treats a lagging `404` while listing the group's resources during delete as "no resources" instead of failing the destroy. SDK fallback cleanup runs only after those checks and cannot turn a failed destroy into a passing test.

Use the normal cloud-suite setup, including `AZURE_SUBSCRIPTION_ID`, the Terraform module server, and the same Entra service principal for the runner and Radius pods. The custom case reads `AZURE_SP_TESTS_TENANTID` and `AZURE_SP_TESTS_APPID`, or the service-principal identity from `az account show`. Publish both `azure-rg` and `azure-rg-custom-provider` with `make publish-test-terraform-recipes`, then run:

```bash
go test ./test/functional-portable/corerp/cloud/resources \
  -run '^Test_TerraformRecipe_AzureResourceGroup$' -count=20 -timeout 60m -v
```

### Terraform cloud backend lifecycle tests

`Test_TerraformCloudBackend_S3` and `Test_TerraformCloudBackend_AzureRM` live in `test/functional-portable/corerp/cloud/resources`. The existing `functional-test-cloud.yaml` → `corerp-cloud` matrix leg → `make test-functional-corerp-cloud` discovers both without build tags or an opt-in flag. Missing cloud credentials or configuration fail these tests rather than silently skipping them. They use the management API through `RPTest` to create `Radius.Core/terraformSettings`, a recipe pack, an environment and an application, then deploy real Terraform recipes through two resources.

All tests in this group deploy through the user-defined type `Test.CloudBackend/stateResource`, registered from `testdata/cloudbackend-resourcetypes.yaml` by `registerCloudBackendResourceType`, rather than `Applications.Core/extenders`, which is being deprecated. Registration is idempotent and resource types are shared, so it is not cleaned up. The type's schema is empty because the backend recipes declare no outputs.

Each backend test creates two independent states, updates only the first resource's `revision` tag, and destroys the resources separately. It reads the actual S3 objects or Azure blobs at independently calculated 40-hex state keys, verifies distinct lineages, stable lineage and increasing serial across the update, and checks the other state's bytes remain unchanged. SDK reads verify actual recipe-managed bucket/resource-group tags and disappearance before fallback cleanup runs. After each destroy, that resource's own state object must be gone, because Radius deletes the empty state Terraform leaves behind; this is what exercises the conditional delete against the real storage APIs. The other resource's state, the backing storage, and a decoy object seeded under the same prefix that Radius never owns must all survive untouched, and no lock or extra objects may remain. Both backends use a nested `e2e/<test name>` prefix: `keyPrefix` is required, so neither exercises a default. Full state contents and access tokens are never printed.

These tests always perform synchronous destruction and state-removal checks, even when CI sets `RADIUS_TEST_FAST_CLEANUP=true`. Unique, test-owned backend storage is deleted only afterward by bounded cleanup callbacks; cleanup failures fail the test. The S3 test creates an unversioned private state bucket and two empty recipe-managed buckets. The Azure test creates a private `tfstate-<20 hex>` container and two empty recipe-managed resource groups. The container goes in the [shared Terraform state storage account](#shared-terraform-state-storage-account) when one is configured. Otherwise the test first creates a Standard LRS storage account with shared-key authentication disabled in the CI-owned resource group. Do not run against production accounts or subscriptions. Process termination can interrupt cleanup; use the test's unique `tfbackend-` names (`tfauth-` for the guard regressions below) and `radiustest=terraform-cloud-backend` cloud tags to investigate leftovers.

Without a shared account, Azure setup has independent **10-minute ARM provisioning** and **10-minute Blob permission-propagation** budgets; provisioning does not consume the propagation allowance. The readiness probe writes a temporary `radius-readiness-probe` blob, reads that blob's properties, and deletes it. Blob reads and writes are DataActions that the runner's subscription Contributor role does not grant; reading container metadata does not check those permissions. Terraform reads blob properties before it locks state, and that read can return 403 even after a write succeeds. The probe must complete all three operations before setup proceeds. Only that probe retries expected authorization-propagation 403 responses, transient DNS/network failures, and SDK-retryable HTTP 408/429/500/502/503/504 responses. It uses `pkg/retry` at five-second intervals within the propagation budget. Permanent authentication, certificate and other HTTP failures stop immediately. Cancellation is preserved, and timeout diagnostics report the last error category/status without raw response bodies or tokens.

#### Shared Terraform state storage account

CI keeps `Test_TerraformCloudBackend_AzureRM` state in one long-lived storage account, named by the repository variables `TEST_TERRAFORM_STATE_RESOURCE_GROUP` and `TEST_TERRAFORM_STATE_STORAGE_ACCOUNT`. The CI service principal was granted Storage Blob Data Contributor on that account once. Each run creates its own `tfstate-<20 hex>` container through ARM and deletes it during cleanup, so runs never share state.

A role assignment created during the run propagates inconsistently: blob calls can be allowed and then denied again for minutes. Terraform took the state lock and then got 403 releasing it ([#13545](https://github.com/radius-project/radius/issues/13545)), and a readiness probe cannot rule that out. An assignment made long before the run has finished propagating.

- Set both variables or neither. They are trusted repository variables passed through the workflow environment, like `TEST_BICEP_TYPES_REGISTRY`. An invalid resource group or storage account name fails the test before any Azure call. The resource group must not start with `radtest-`, `samplestest-` or `tfrg`, because the scheduled purge deletes whole groups with those prefixes; the purge also skips the configured group by name.
- Without them, the test uses the per-run account, container-scoped assignment and readiness probe described above. That path can still hit #13545, so CI should not depend on it.
- With them, the test does not wait for propagation. A 403 `AuthorizationPermissionMismatch` means the account-scope assignment is missing. Check the assignment instead of retrying.
- The scheduled `purge-azure-test-resources.yaml` workflow runs `.github/scripts/purge-terraform-state-containers.sh`, which deletes `tfstate-<20 hex>` containers older than six hours that a crashed run left behind. It never touches other containers.

The account, its role assignment and both variables are defined in the private `radius-project/wellknown` repository. The `20-functional-tests` module creates the account in the shared functional-test resource group, assigns the role to the functional-test service principal and outputs the variables in `github_actions_variables`. The `30-functional-tests-github` module publishes them to this repository. Both modules are applied by the wellknown Deploy workflow when a change merges to its `main` branch, so recreating the account means merging or rerunning that deployment.

Normal Radius PUT/DELETE operations have a separate **15-minute** limit to allow cold Terraform binary/provider downloads; S3 SDK setup and individual cleanup callbacks remain bounded at **5 minutes**. A timed-out PUT can still be `Updating` server-side, so Radius cleanup retries 409 conflicts within its cleanup budget instead of force-deleting metadata under an active Terraform operation. Persistent conflicts and SDK fallback cleanup failures remain test failures. CI's existing **30-minute Go suite** and **35-minute test-step** ceilings are unchanged: stage limits are ceilings, not guaranteed time reservations, and multiple cold stages can exceed that shared suite budget. The dedicated command below allows 60 minutes for cold-start diagnosis; measure authorized live CI timings before deciding whether a separately budgeted cloud-backend lane is needed. Do not expand unrelated suites or treat timeout/cleanup failures as successful coverage.

`Test_TerraformCloudBackend_AzureRM_RejectsConflictingStateAuth` and `Test_TerraformCloudBackend_S3_RejectsStateEndpointOverride` are the native regressions for the execution-environment guard. Terraform resolves several environment variables ahead of the identity Radius renders into the generated backend block, so a stray one would silently authenticate state access as an unregistered credential. Each test puts one such variable in the TerraformSettings `env` map and asserts the deployment is refused, naming the variable.

Creating the settings must still succeed: those variables are legitimate for recipe providers and are rejected only for executions that use a cloud backend. Because Radius rejects before Terraform is invoked, these tests need no provisioned storage and name storage that does not exist. That is what makes the assertion sharp rather than merely checking that something failed — a working guard fails naming the variable, while a regressed one would reach `terraform init` and fail with a storage error, which the tests assert against explicitly.

The same guard runs on the delete path, so a resource rejected at deploy time cannot be deleted until the offending variable is removed from its TerraformSettings. The tests assert that rejection instead of working around it, which doubles as delete-path regression coverage, and therefore leave the resource record behind on purpose. Nothing was provisioned, so the leftover is a Radius record that leaks no cloud resources; the application, environment, recipe pack and settings are still deleted. Operators who hit this outside tests recover by removing the variable from the settings and retrying the delete.

**Authentication coverage:** CI tests the registered AWS **IRSA** and Azure **Workload Identity** credentials only. The runner uses its existing AWS assumed-role session. For its own Azure calls the test builds a credential rather than relying on the `azure/login` session directly: when the GitHub OIDC inputs (`ACTIONS_ID_TOKEN_REQUEST_URL` and `ACTIONS_ID_TOKEN_REQUEST_TOKEN`) and the service principal identity are both available, it uses `ClientAssertionCredential` and mints a fresh federated assertion on every token acquisition. The identity comes from `AZURE_SP_TESTS_TENANTID`/`AZURE_SP_TESTS_APPID`, falling back to the `az account show` record because this suite runs under `pull_request_target`, where workflow env additions are not visible until they merge. `DefaultAzureCredential` is the fallback used only when those inputs are missing, which is the usual case outside CI. Minting per acquisition is what avoids `AADSTS700024`: the assertion cached by `azure/login` expires within minutes, so a scope not already cached at login — the Blob data plane, for example — otherwise fails later in the job even though the ARM token is still valid. Check this path first when Azure authentication fails. It does not register or replace credentials. AccessKey and ServicePrincipal backend authentication, cross-cloud recipe/backend combinations, migration, and backend immutability are not exercised by these E2E tests. Neither is the precondition-failure branch of the conditional state delete: that branch needs a competing write to land between the read and the delete, which cannot be induced from outside the control plane. It is covered in `pkg/recipes/terraform/backend_cleanup_test.go`, which drives the real S3 and Azure Blob SDKs against a stub that evaluates `If-Match` itself and rewrites the object between the read and the delete.

Prerequisites, in addition to the normal cloud-suite setup:

- Install the Radius build containing cloud backends and publish the checked-out `backend-s3` and `backend-azurerm` recipes with `make publish-test-terraform-recipes`. The existing publisher automatically includes these directories. The cluster must reach the Terraform provider registry.
- Set `TF_RECIPE_MODULE_SERVER_URL`. For S3, set `AWS_REGION` and `AWS_ACCOUNT_ID`, with runner credentials for that account. Runner and registered IRSA roles need S3 bucket creation/deletion, tagging, listing and object read/write/delete permissions; the existing `wellknown/modules/21-functional-tests-aws` test policy provides these. Endpoint overrides are rejected, not redirected to emulators.
- For Azure, set `AZURE_SUBSCRIPTION_ID`, `AZURE_LOCATION` and `INTEGRATION_TEST_RESOURCE_GROUP_NAME`. The runner and registered Workload Identity must use the **same Entra service principal**, as in cloud CI. The runner needs storage-account and resource-group management plus role-assignment create/delete permissions. The existing `wellknown/modules/20-functional-tests` setup grants Contributor and Role Based Access Control Administrator. With the [shared account](#shared-terraform-state-storage-account) configured, that principal needs Storage Blob Data Contributor on it. Otherwise the test temporarily assigns **Storage Blob Data Contributor only on its new container** to this principal, waits for data-plane access, and removes that assignment during cleanup. No account keys or new CI secrets are required. A runner logged in as a personal Azure user is not a supported substitute.

After configuring a dedicated cloud test cluster, run the live checks:

```bash
make publish-test-terraform-recipes
go test ./test/functional-portable/corerp/cloud/resources \
  -run '^Test_TerraformCloudBackend_' -count=1 -timeout 60m -v
```

For local validation **without cloud operations**, compile the E2E package and run only its pure helpers (there is no `TestMain` in this package):

```bash
mkdir -p dist/test
go test -c -o dist/test/cloud-resources.test ./test/functional-portable/corerp/cloud/resources
go test ./test/functional-portable/corerp/cloud/resources -run '^TestTerraformCloud' -count=1
go test ./pkg/recipes/terraform/config/backends ./pkg/corerp/datamodel
terraform fmt -check test/testrecipes/test-terraform-recipes/backend-s3 test/testrecipes/test-terraform-recipes/backend-azurerm
```

If setup fails with Azure authorization errors, verify the documented shared principal and CI role assignments rather than bypassing the failure with a skip or enabling account keys. If a recipe changes, republish its zip before rerunning. Local compilation and helper tests do not demonstrate working cloud authentication; only the live checks do.

### Existing-environment troubleshooting

- **You changed a recipe.** Republish the Bicep or Terraform test recipes so the cluster uses the updated content.
- **A Terraform recipe test cannot find its module.** Run `make publish-test-terraform-recipes` against the test cluster and set `TF_RECIPE_MODULE_SERVER_URL` to the module-server URL reachable from the deployment.
- **Tests cannot pull a package.** Confirm packages published to your organization are publicly readable.
- **Bicep reports that a local registry is not trusted.** Set `BICEP_TRUSTED_REGISTRIES` as described in [Local Bicep registry trust](#local-bicep-registry-trust). Fix certificate errors in the local CA setup rather than disabling verification.
- **You changed the `rad` CLI.** Put the rebuilt binary on `PATH`, or set `RAD_PATH` for CodeLens.
- **Many tests fail immediately.** Confirm the active Kubernetes namespace is `default`.
- **A special test group fails during setup.** Confirm the cluster meets the requirements in [Run a special test group](#run-a-special-test-group).
- **Long-running AWS tests fail with `AccessDenied` on `AssumeRoleWithWebIdentity`.** Confirm the three `radius-project/wellknown` functional-test layers were applied in order and that the current `FUNC_TEST_RAD_IRSA_ROLE` secret matches the generated role ARN.
