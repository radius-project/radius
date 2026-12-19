# ------------------------------------------------------------
# Copyright 2023 The Radius Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
# ------------------------------------------------------------

##@ Test

CLI_DOWNLOAD_TEST_SCRIPT := ./build/test-cli-download.sh

# Default values for CLI download test
CLI_DOWNLOAD_OS ?= linux
CLI_DOWNLOAD_ARCH ?= amd64
CLI_DOWNLOAD_FILE ?= rad
CLI_DOWNLOAD_EXT ?=
CLI_DOWNLOAD_MINIMUM_VERSION ?=

.PHONY: test-cli-download
test-cli-download: ## Test CLI download for specified OS and ARCH (defaults to linux/amd64). Usage: make test-cli-download [CLI_DOWNLOAD_OS=linux] [CLI_DOWNLOAD_ARCH=amd64] [CLI_DOWNLOAD_FILE=rad] [CLI_DOWNLOAD_EXT=] [CLI_DOWNLOAD_MINIMUM_VERSION=]
	@bash $(CLI_DOWNLOAD_TEST_SCRIPT) \
		"$(CLI_DOWNLOAD_OS)" \
		"$(CLI_DOWNLOAD_ARCH)" \
		"$(CLI_DOWNLOAD_FILE)" \
		"$(CLI_DOWNLOAD_EXT)" \
		"$(CLI_DOWNLOAD_MINIMUM_VERSION)"

# Will be set by our build workflow, this is just a default
TEST_TIMEOUT ?=1h
# Helm unit tests start isolated API servers serially, including under -race.
UNIT_TEST_TIMEOUT ?=30m
RADIUS_CONTAINER_LOG_PATH ?=./dist/container_logs
REL_VERSION ?=latest
DOCKER_REGISTRY ?=ghcr.io/radius-project/dev
ENVTEST_ASSETS_DIR=$(shell pwd)/bin
K8S_VERSION=1.30.*
ENV_SETUP=go tool setup-envtest

# gotestsum is managed as a Go tool (the 'tool' directive in go.mod) and is invoked via
# 'go tool gotestsum'. It is a drop-in replacement for 'go test' that provides nicer formatted
# output and can also generate JUnit XML reports.
#
# See: https://github.com/gotestyourself/gotestsum
GOTEST_OPTS ?=
GOTESTSUM_JSONFILE_DIR ?=
# We need the double dash here to separate the 'gotestsum' options from the 'go test' options
GOTEST_TOOL ?= go tool gotestsum $(GOTESTSUM_OPTS) $(if $(GOTESTSUM_JSONFILE_DIR),--jsonfile=$(GOTESTSUM_JSONFILE_DIR)/$@.jsonl) --

UNIT_TEST_PACKAGES := ./pkg/... ./deploy/argocd-plugin/... ./cmd/ucpd/... ./test/validation/... ./test/rogue/...
# go list patterns of packages to leave out of make test, such as ./pkg/cli/helm or ./pkg/ucp/.... CI sets it for the
# packages it tests in other jobs. A pattern without /... leaves out only that package.
UNIT_TEST_EXCLUDE ?=
# The packages CI tests in the Run Unit Tests (pkg/ucp) job.
UNIT_TEST_UCP_PACKAGES := ./pkg/ucp/...

.PHONY: test
test: test-get-envtools test-helm ## Runs the Go unit tests and the Helm chart unit tests. Script tests run in make test-scripts.
ifeq ($(strip $(UNIT_TEST_EXCLUDE)),)
	KUBEBUILDER_ASSETS="$(shell $(ENV_SETUP) use -p path ${K8S_VERSION} --arch amd64)" CGO_ENABLED=1 $(GOTEST_TOOL) $(UNIT_TEST_PACKAGES) -timeout $(UNIT_TEST_TIMEOUT) $(GOTEST_OPTS)
else
	packages="$$(go list $(UNIT_TEST_PACKAGES))" || exit 1; \
	excluded="$$(go list $(UNIT_TEST_EXCLUDE))" || exit 1; \
	packages="$$(printf '%s\n' "$$packages" | grep -vxF "$$excluded")"; \
	KUBEBUILDER_ASSETS="$(shell $(ENV_SETUP) use -p path ${K8S_VERSION} --arch amd64)" CGO_ENABLED=1 $(GOTEST_TOOL) $$packages -timeout $(UNIT_TEST_TIMEOUT) $(GOTEST_OPTS)
endif

.PHONY: test-unit-ucp
test-unit-ucp: test-get-envtools ## Runs the pkg/ucp unit tests, which CI runs in their own job
	KUBEBUILDER_ASSETS="$(shell $(ENV_SETUP) use -p path ${K8S_VERSION} --arch amd64)" CGO_ENABLED=1 $(GOTEST_TOOL) $(UNIT_TEST_UCP_PACKAGES) -timeout $(UNIT_TEST_TIMEOUT) $(GOTEST_OPTS)

# CI tests pkg/cli/helm in its own job, in two shards that run at the same time, because its API server tests run one
# at a time and take most of its time. The first shard runs these slow tests and the second runs every other test, so
# each test runs in exactly one shard. A test that is renamed or added runs in the second shard.
CLI_HELM_SHARD_1_TESTS := TestInstallContourWithExistingGatewayAPICRDs|TestInitialCertificateNativeControllerFixtures|TestEncryptionSecretRollback|TestBootstrapNativeInstallPublishesBeforeServingVerification|TestCertManagerPendingReleaseWithHelmStorage|TestEncryptionSecretUpgrade|TestBYORetainedPEMRecovery|TestEncryptionSecretUpgradeRotationRace

.PHONY: test-cli-helm-shard-1
test-cli-helm-shard-1: test-get-envtools ## Runs the slow pkg/cli/helm tests (the first CI shard of the package)
	KUBEBUILDER_ASSETS="$(shell $(ENV_SETUP) use -p path ${K8S_VERSION} --arch amd64)" CGO_ENABLED=1 $(GOTEST_TOOL) ./pkg/cli/helm -run '^($(CLI_HELM_SHARD_1_TESTS))$$' -timeout $(UNIT_TEST_TIMEOUT) $(GOTEST_OPTS)

.PHONY: test-cli-helm-shard-2
test-cli-helm-shard-2: test-get-envtools ## Runs the pkg/cli/helm tests that are not in the first shard
	KUBEBUILDER_ASSETS="$(shell $(ENV_SETUP) use -p path ${K8S_VERSION} --arch amd64)" CGO_ENABLED=1 $(GOTEST_TOOL) ./pkg/cli/helm -skip '^($(CLI_HELM_SHARD_1_TESTS))$$' -timeout $(UNIT_TEST_TIMEOUT) $(GOTEST_OPTS)

.PHONY: test-scripts
test-scripts: test-azure-oidc-login test-cloud-test-helpers test-manage-radius-installation test-purge-old-images test-purge-terraform-state-containers test-release-parity-manifest test-verify-goreleaser-snapshot test-changelog-range test-changelog-config test-build-summary test-capture-release-image-digests test-render-argocd-install-files test-patch-release-images test-release-tag-and-branch test-release-version-format test-prepare-release test-release-plan test-release-branch-commits test-release-cutover test-release-oci-artifacts test-release-sboms test-release-controller test-release-publication test-authz-would-deny-check ## Runs the workflow and tooling script tests (shell, Node.js, and Python)

.PHONY: test-authorization-full-size
test-authorization-full-size: test-get-envtools ## Runs the RBAC policy store tests, including the full-size ones that skip under -race. Do not pass -race.
	KUBEBUILDER_ASSETS="$(shell $(ENV_SETUP) use -p path ${K8S_VERSION} --arch amd64)" CGO_ENABLED=1 $(GOTEST_TOOL) ./pkg/ucp/authorization/... $(GOTEST_OPTS)

.PHONY: test-azure-oidc-login
test-azure-oidc-login: ## Tests cloud CI token request retries and Azure login
	@node --test ./.github/scripts/azure-oidc-login_test.mjs

.PHONY: test-authorization-contracts
test-authorization-contracts: ## Checks generated RBAC contracts, examples, and Applications RP separation.
	@node --test typespec/Radius.Core/authorization/contracts.test.mjs

test-scripts: test-authorization-contracts

.PHONY: test-authorization-bicep
test-authorization-bicep: ## Packages RBAC types and compiles a resource-group Bicep assignment (requires bicep).
	@node --test typespec/Radius.Core/authorization/bicep.test.mjs

.PHONY: test-cloud-test-helpers
test-cloud-test-helpers: install-yq ## Tests cloud helpers and prepared-base dependencies without credentials (requires Node.js; installs pinned yq)
	@PATH="$(YQ_BIN_DIR):$$PATH" \
		node --test .github/scripts/cloud-test-helpers.test.mjs .github/scripts/cloud-test-bootstrap.test.mjs

.PHONY: test-cloud-test-helpers-native
test-cloud-test-helpers-native: install-yq install-oras ## Tests TLS capture (requires Node.js, Docker, free localhost port 5000, OpenSSL and curl; installs pinned yq and ORAS)
	@PATH="$(YQ_BIN_DIR):$(ORAS_BIN_DIR):$$PATH" \
		node --test .github/scripts/cloud-test-artifacts.integration.test.mjs

.PHONY: test-manage-radius-installation
test-manage-radius-installation: ## Tests Radius installation lifecycle reconciliation
	@bash ./.github/scripts/manage-radius-installation_test.sh

.PHONY: test-init-external-db
test-init-external-db: ## Tests the external PostgreSQL initializer's Microsoft Entra setup against a local server (requires Docker and GNU timeout)
	@bash ./deploy/init-db/init-external-db_test.sh

.PHONY: test-docker-hub-mirror
test-docker-hub-mirror: ## Tests the CI Docker Hub mirror setup with fake sudo, systemctl and docker (requires jq)
	@bash ./.github/actions/create-local-registry/use-docker-hub-mirror_test.sh

test-scripts: test-docker-hub-mirror

.PHONY: test-local-functional-runner
test-local-functional-runner: ## Tests local functional runner safety without infrastructure
	@bash ./build/scripts/local-functional_test.sh

test-scripts: test-local-functional-runner

.PHONY: test-publish-recipes
test-publish-recipes: ## Tests recipe publishing without a registry or cluster
	@bash ./.github/scripts/publish-recipes_test.sh
	@bash ./.github/scripts/publish-test-terraform-recipes_test.sh

test-scripts: test-publish-recipes

.PHONY: test-purge-old-images
test-purge-old-images: ## Tests package cleanup retries without GitHub access
	@bash ./.github/scripts/purge-old-images_test.sh

.PHONY: test-purge-terraform-state-containers
test-purge-terraform-state-containers: ## Tests the shared Terraform state container purge without Azure access
	@bash ./.github/scripts/purge-terraform-state-containers_test.sh

.PHONY: test-retry-curl
test-retry-curl: ## Tests bounded curl downloads without network access
	@bash ./build/scripts/retry-curl_test.sh

.PHONY: test-retry-helm-pull
test-retry-helm-pull: ## Tests bounded Helm pulls without registry access
	@bash ./build/scripts/retry-helm-pull_test.sh

test-scripts: test-retry-helm-pull

.PHONY: test-install-bicep
test-install-bicep: test-retry-curl ## Tests bounded Bicep downloads without network access
	@bash ./build/scripts/install-bicep_test.sh

test-scripts: test-install-bicep

.PHONY: test-git-http-backend
test-git-http-backend: ## Tests the Flux test Git server install and port-forward without a cluster
	@bash ./.github/actions/install-git-http-backend/install-git-http-backend_test.sh
	@bash ./.github/scripts/start-git-http-port-forward_test.sh

test-scripts: test-git-http-backend

.PHONY: test-authz-would-deny-check
test-authz-would-deny-check: ## Tests the authorization gate and workflow-owned log collector
	@bash ./.github/scripts/authz-would-deny-check_test.sh
	@python3 ./.github/scripts/run-with-authz-logs_test.py

.PHONY: test-cluster-diagnostics
test-cluster-diagnostics: ## Tests workflow diagnostics without a Kubernetes cluster
	@bash ./.github/scripts/collect-cluster-diagnostics_test.sh
	@bash ./.github/scripts/collect-terraform-diagnostics_test.sh

.PHONY: test-release-parity-manifest
test-release-parity-manifest: ## Tests release parity manifest collection
	@bash ./.github/scripts/release-parity-manifest_test.sh

.PHONY: test-verify-goreleaser-snapshot
test-verify-goreleaser-snapshot: ## Tests the GoReleaser snapshot verifier
	@bash ./.github/scripts/verify-goreleaser-snapshot_test.sh

.PHONY: test-changelog-range
test-changelog-range: ## Tests changelog channel boundary resolution
	@bash ./.github/scripts/changelog-range_test.sh

.PHONY: test-changelog-config
test-changelog-config: install-git-cliff install-jq ## Tests the git-cliff configuration against fixture commits
	@bash ./.github/scripts/changelog-config_test.sh

.PHONY: test-prepare-release
test-prepare-release: install-git-cliff ## Tests release version, changelog, notes, and plan preparation
	@bash ./.github/scripts/prepare-release_test.sh
	@bash ./.github/scripts/verify-deployment-engine-tag_test.sh
	@node --test ./.github/scripts/reconcile-aws-release-pin_test.mjs ./.github/scripts/aws-pin-receipt_test.mjs ./.github/scripts/verify-aws-pin-readers_test.mjs
	@node --test ./.github/scripts/verify-aws-final-inputs_test.mjs

.PHONY: test-release-plan
test-release-plan: install-git-cliff ## Tests release plan schema, policy, source, and file validation
	@bash ./.github/scripts/capture-release-sibling-commits_test.sh
	@bash ./.github/scripts/sibling-repository_test.sh
	@bash ./.github/scripts/validate-release-plan_test.sh
	@bash ./.github/scripts/validate-release-merge-group_test.sh

.PHONY: test-release-controller
test-release-controller: install-git-cliff ## Tests release controller input binding and stage ordering
	@PATH="$(or $(GIT_CLIFF_INSTALL_DIR),$(HOME)/.local/bin):$$PATH" node --test ./.github/scripts/reconcile-frozen-release-source_test.mjs
	@node --test ./.github/scripts/collect-release-bicep.test.mjs
	@node --test ./.github/scripts/dispatch-release-controller_test.mjs
	@node --test ./.github/scripts/reconcile-release-controller-lock_test.mjs
	@node --test ./.github/scripts/resolve-release-controller_test.mjs
	@node --test ./.github/scripts/verify-release-environment_test.mjs
	@bash ./.github/scripts/validate-release-controller-plan_test.sh
	@bash ./.github/scripts/release-controller_test.sh
	@bash ./.github/scripts/release-controller-resume_test.sh
	@bash ./.github/scripts/verify-deployment-engine-image_test.sh
	@bash ./.github/scripts/verify-release-build-contract_test.sh

.PHONY: test-release-branch-commits
test-release-branch-commits: ## Tests backport provenance and commit validation for release branches
	@node --test ./.github/scripts/validate-conventional-commits_test.mjs

.PHONY: test-unit-test-groups
test-unit-test-groups: install-yq ## Tests how make test splits the Go unit tests between the CI jobs (installs pinned yq)
	@PATH="$(or $(YQ_INSTALL_DIR),$(HOME)/.local/bin):$$PATH" bash ./.github/scripts/unit-test-groups_test.sh

test-scripts: test-unit-test-groups

.PHONY: test-needed-jobs
test-needed-jobs: ## Tests the Jobs API check that the summary jobs run on every needed job and matrix leg (requires Node.js)
	@node --test ./.github/scripts/check-needed-jobs.test.mjs

test-scripts: test-needed-jobs

.PHONY: test-verify-commit-signatures
test-verify-commit-signatures: ## Tests the pull request commit signature check (requires Node.js)
	@node --test ./.github/scripts/verify-commit-signatures_test.mjs

test-scripts: test-verify-commit-signatures

.PHONY: test-build-summary
test-build-summary: ## Tests the build job summary rendering shared by the build workflows
	@bash ./.github/scripts/build-summary_test.sh

.PHONY: test-publishing-isolation
test-publishing-isolation: install-yq install-jq ## Tests activation workflow boundaries without credentials (requires Node.js and OpenSSL; installs pinned yq and jq)
	@PATH="$(or $(YQ_INSTALL_DIR),$(HOME)/.local/bin):$(or $(JQ_INSTALL_DIR),$(HOME)/.local/bin):$$PATH" \
		node --test .github/scripts/cloud-test-artifacts.test.mjs

.PHONY: test-bicep-types-native
test-bicep-types-native: ## Tests Bicep capture and preparation with pinned Bicep/ORAS and a local Docker registry (requires Node.js, yq and curl)
	@node --test .github/scripts/bicep-types.integration.test.mjs

.PHONY: test-capture-release-image-digests
test-capture-release-image-digests: ## Tests production release image digest capture
	@bash ./.github/scripts/capture-release-image-digests_test.sh

.PHONY: test-render-argocd-install-files
test-render-argocd-install-files: ## Tests rendering the Argo CD install files attached to releases (requires jq and yq)
	@bash ./.github/scripts/render-argocd-install-files_test.sh

.PHONY: test-patch-release-images
test-patch-release-images: install-yq ## Tests patching, scanning, and pushing of release images with copa (requires jq; installs pinned yq)
	@PATH="$(or $(YQ_INSTALL_DIR),$(HOME)/.local/bin):$$PATH" \
		bash ./.github/scripts/patch-release-images_test.sh

.PHONY: test-release-cutover
test-release-cutover: ## Tests the GoReleaser tag cutover workflow contract
	@bash ./.github/scripts/release-cutover_test.sh
	@bash ./.github/scripts/goreleaser-snapshot-artifacts_test.sh
	@bash ./.github/scripts/normalize-release-checksums_test.sh
	@bash ./.github/scripts/publish-helm-chart_test.sh
	@node --test ./.github/scripts/release-reconciliation_test.mjs \
		./.github/scripts/ensure-draft-release_test.mjs \
		./.github/scripts/release-assets_test.mjs \
		./.github/scripts/publish-draft-release_test.mjs

.PHONY: test-release-oci-artifacts
.PHONY: test-release-publication
test-release-publication: ## Tests mandatory publication gates, staged installation, provenance, coordination, and reporting
	@node --test ./.github/scripts/promote-release-bicep.test.mjs ./.github/scripts/publish-release-bicep.test.mjs
	@node --test ./.github/scripts/verify-release-manifest_test.mjs ./.github/scripts/coordinate-release_test.mjs ./.github/scripts/release-status_test.mjs ./.github/scripts/publish-sibling-releases_test.mjs
	@bash ./.github/scripts/release-verification_test.sh
	@bash ./.github/scripts/release-attestations_test.sh

test-release-oci-artifacts: install-oras ## Tests immutable OCI staging and alias promotion
	@bash ./.github/scripts/release-oci-artifacts_test.sh

.PHONY: test-release-sboms
test-release-sboms: ## Tests release SBOM generation and verification wiring
	@bash ./.github/scripts/release-sboms_test.sh

.PHONY: test-release-tag-and-branch
test-release-tag-and-branch: ## Tests release tag and branch reconciliation
	@bash ./.github/scripts/release-create-tag-and-branch_test.sh

.PHONY: test-release-version-format
test-release-version-format: ## Tests release SemVer validation and tag parsing
	@bash ./.github/scripts/release-version-format_test.sh

.PHONY: test-workflow-changes
test-workflow-changes: install-yq ## Tests reusable workflow change detection (installs pinned yq)
	@PATH="$(abspath $(YQ_BIN_DIR)):$$PATH" node --test ./.github/scripts/changes_test.mjs

test-scripts: test-workflow-changes

.PHONY: test-workflow-functional-matrix
test-workflow-functional-matrix: ## Tests functional test selection without infrastructure
	@node --test ./.github/scripts/functional-test-matrix_test.mjs

test-scripts: test-workflow-functional-matrix

.PHONY: test-long-running-azure
test-long-running-azure: ## Tests persistent-cluster readiness and functional test selection without a cluster
	@bash ./.github/scripts/long-running-azure_test.sh

test-scripts: test-long-running-azure

.PHONY: test-dapr-helpers
test-dapr-helpers: ## Runs Dapr test helper unit tests without a cluster
	CGO_ENABLED=1 $(GOTEST_TOOL) ./test/functional-portable/daprrp/noncloud/resources -run '^(TestWaitForRedis|TestCollectDaprStartupDiagnostics)' -timeout ${TEST_TIMEOUT} $(GOTEST_OPTS)

.PHONY: test-docker-push
test-docker-push: ## Tests image push recovery without Docker or a registry
	@bash ./build/scripts/docker-push_test.sh

test-scripts: test-docker-push

.PHONY: test-docker-build
test-docker-build: ## Tests image architecture selection without Docker
	@bash ./build/scripts/docker-build_test.sh

test-scripts: test-docker-build

.PHONY: test-argocd-plugin
test-argocd-plugin: build-rad ## Tests the Argo CD CMP sidecar script and plugin manifest
	@bash ./deploy/argocd-plugin/radius-generate_test.sh

test-scripts: test-argocd-plugin

.PHONY: test-compile
test-compile: test-get-envtools ## Compiles all tests without running them
	@echo "$(ARROW) Compiling unit tests..."
	@KUBEBUILDER_ASSETS="$(shell $(ENV_SETUP) use -p path ${K8S_VERSION} --arch amd64)" CGO_ENABLED=1 go test -c ./pkg/... ./cmd/ucpd/... -o /dev/null

.PHONY: test-get-envtools
test-get-envtools:
	@echo "$(ARROW) setup-envtest is managed as a Go tool (the 'tool' directive in go.mod); no install needed."
	@echo "$(ARROW) Instructions:"
	@echo "$(ARROW) Set environment variable KUBEBUILDER_ASSETS for tests."
	@echo "$(ARROW) KUBEBUILDER_ASSETS=\"$(shell $(ENV_SETUP) use -p path ${K8S_VERSION} --arch amd64)\""

.PHONY: test-validate-cli
test-validate-cli: ## Run cli integration tests
	CGO_ENABLED=1 $(GOTEST_TOOL) ./pkg/cli/cmd/... ./cmd/rad/... -timeout ${TEST_TIMEOUT} $(GOTEST_OPTS)

.PHONY: test-functional-all
test-functional-all: test-functional-ucp test-functional-kubernetes test-functional-corerp test-functional-cli test-functional-msgrp test-functional-daprrp test-functional-datastoresrp test-functional-samples test-functional-dynamicrp-noncloud ## Runs all functional tests

.PHONY: test-functional-all-noncloud
# Run all functional tests that do not require cloud resources
test-functional-all-noncloud: test-functional-ucp-noncloud test-functional-kubernetes-noncloud test-functional-corerp-noncloud test-functional-cli-noncloud test-functional-msgrp-noncloud test-functional-daprrp-noncloud test-functional-datastoresrp-noncloud test-functional-samples-noncloud test-functional-dynamicrp-noncloud test-functional-authz-noncloud ## Runs all functional tests that do not require cloud resources

.PHONY: test-functional-local-noncloud
test-functional-local-noncloud: ## Builds and installs Radius locally, then runs standard and isolated non-cloud tests on Linux or macOS
	bash build/scripts/local-functional.sh all

.PHONY: test-functional-local-noncloud-cleanup
test-functional-local-noncloud-cleanup: ## Removes local functional test infrastructure while retaining diagnostics
	bash build/scripts/local-functional.sh cleanup

.PHONY: test-functional-noncloud-cleanup
test-functional-noncloud-cleanup: test-functional-local-noncloud-cleanup ## Alias for local non-cloud functional test cleanup

.PHONY: test-functional-all-cloud
# Run all functional tests that require cloud resources
test-functional-all-cloud: test-functional-ucp-cloud test-functional-corerp-cloud

.PHONY: test-functional-ucp
test-functional-ucp: test-functional-ucp-noncloud test-functional-ucp-cloud ## Runs all UCP functional tests (both cloud and non-cloud)

.PHONY: test-functional-ucp-noncloud
test-functional-ucp-noncloud: ## Runs UCP functional tests that do not require cloud resources
	CGO_ENABLED=1 $(GOTEST_TOOL) ./test/functional-portable/ucp/noncloud/... -timeout ${TEST_TIMEOUT} -v -parallel 5 $(GOTEST_OPTS)

.PHONY: test-functional-authz-noncloud
test-functional-authz-noncloud: ## Runs internal component authorization functional tests that do not require cloud resources
	CGO_ENABLED=1 $(GOTEST_TOOL) ./test/functional-portable/authz/noncloud/... -timeout ${TEST_TIMEOUT} -v -parallel 5 $(GOTEST_OPTS)

# Optional overrides for authz-would-deny-check. AUTHZ_WOULD_DENY_ARGS passes extra script arguments,
# for example AUTHZ_WOULD_DENY_ARGS="--cluster --logs-dir ./dist/authz-logs".
AUTHZ_NAMESPACE ?= radius-system
AUTHZ_WOULD_DENY_ARGS ?=

.PHONY: authz-would-deny-check
authz-would-deny-check: ## Fails if a Radius pod in the current kube context logged an authorization dry-run would-deny line
	@bash ./.github/scripts/authz-would-deny-check.sh --require-dry-run --namespace "$(AUTHZ_NAMESPACE)" $(AUTHZ_WOULD_DENY_ARGS)

.PHONY: authz-denied-check
authz-denied-check: ## Fails if a Radius pod in the current kube context logged an authorization enforce denial
	@bash ./.github/scripts/authz-would-deny-check.sh --mode enforce --require-startup --namespace "$(AUTHZ_NAMESPACE)" $(AUTHZ_WOULD_DENY_ARGS)

.PHONY: test-functional-ucp-cloud
test-functional-ucp-cloud: ## Runs UCP functional tests that require cloud resources
	CGO_ENABLED=1 $(GOTEST_TOOL) ./test/functional-portable/ucp/cloud/... -timeout ${TEST_TIMEOUT} -v -parallel 5 $(GOTEST_OPTS)

.PHONY: test-functional-kubernetes
test-functional-kubernetes: test-functional-kubernetes-noncloud ## Runs all Kubernetes functional tests
	CGO_ENABLED=1 $(GOTEST_TOOL) ./test/functional-portable/kubernetes/... -timeout ${TEST_TIMEOUT} -v -parallel 5 $(GOTEST_OPTS)

.PHONY: test-functional-kubernetes-noncloud
test-functional-kubernetes-noncloud: ## Runs Kubernetes functional tests that do not require cloud resources
	CGO_ENABLED=1 $(GOTEST_TOOL) ./test/functional-portable/kubernetes/noncloud/... -timeout ${TEST_TIMEOUT} -v -parallel 5 $(GOTEST_OPTS)

.PHONY: test-functional-corerp
test-functional-corerp: test-functional-corerp-noncloud test-functional-corerp-cloud ## Runs all Core RP functional tests (both cloud and non-cloud)

.PHONY: test-functional-corerp-noncloud
test-functional-corerp-noncloud: ## Runs corerp functional tests that do not require cloud resources
	CGO_ENABLED=1 $(GOTEST_TOOL) ./test/functional-portable/corerp/noncloud/... -timeout ${TEST_TIMEOUT} -v -json -parallel 10 $(GOTEST_OPTS)

.PHONY: test-functional-corerp-cloud
# Radius uses the Kubernetes API server as both its database (apiserverstore) and
# its async queue, so every concurrent deployment multiplies API server load. At
# -parallel 10 all of this suite's tests deployed at once and saturated the
# single-node KinD control plane on a 4-vCPU CI runner: kube-apiserver went
# NotReady without restarting and every `rad deploy` failed with EOF at the same
# instant. Keep concurrency at or below the runner's CPU count.
test-functional-corerp-cloud: ## Runs corerp functional tests that require cloud resources
	CGO_ENABLED=1 $(GOTEST_TOOL) ./test/functional-portable/corerp/cloud/... -timeout ${TEST_TIMEOUT} -v -parallel 4 $(GOTEST_OPTS)

.PHONY: test-functional-msgrp
test-functional-msgrp: test-functional-msgrp-noncloud ## Runs all Messaging RP functional tests (both cloud and non-cloud)

.PHONY: test-functional-msgrp-noncloud
test-functional-msgrp-noncloud: ## Runs Messaging RP functional tests that do not require cloud resources
	CGO_ENABLED=1 $(GOTEST_TOOL) ./test/functional-portable/messagingrp/noncloud/... -timeout ${TEST_TIMEOUT} -v -parallel 2 $(GOTEST_OPTS)

.PHONY: test-functional-cli
test-functional-cli: test-functional-cli-noncloud ## Runs all cli functional tests (both cloud and non-cloud)

.PHONY: test-functional-cli-noncloud
test-functional-cli-noncloud: ## Runs cli functional tests that do not require cloud resources
	CGO_ENABLED=1 $(GOTEST_TOOL) ./test/functional-portable/cli/noncloud/... -timeout ${TEST_TIMEOUT} -v -parallel 10 $(GOTEST_OPTS)

.PHONY: test-functional-daprrp
test-functional-daprrp: test-functional-daprrp-noncloud ## Runs all Dapr RP functional tests (both cloud and non-cloud)

.PHONY: test-functional-daprrp-noncloud
test-functional-daprrp-noncloud: ## Runs Dapr RP functional tests that do not require cloud resources
	CGO_ENABLED=1 $(GOTEST_TOOL) ./test/functional-portable/daprrp/noncloud/... -timeout ${TEST_TIMEOUT} -v -parallel 3 $(GOTEST_OPTS)

.PHONY: test-functional-datastoresrp
test-functional-datastoresrp: test-functional-datastoresrp-noncloud ## Runs all Datastores RP functional tests (non-cloud)

.PHONY: test-functional-datastoresrp-noncloud
test-functional-datastoresrp-noncloud: ## Runs Datastores RP functional tests that do not require cloud resources
	CGO_ENABLED=1 $(GOTEST_TOOL) ./test/functional-portable/datastoresrp/noncloud/... -timeout ${TEST_TIMEOUT} -v -parallel 3 $(GOTEST_OPTS)

.PHONY: test-functional-dynamicrp-noncloud
test-functional-dynamicrp-noncloud: ## Runs Dynamic RP functional tests that do not require cloud resources
	CGO_ENABLED=1 $(GOTEST_TOOL) ./test/functional-portable/dynamicrp/noncloud/... -timeout ${TEST_TIMEOUT} -v -parallel 1 $(GOTEST_OPTS)

.PHONY: test-functional-multicluster-noncloud
test-functional-multicluster-noncloud: ## Runs multi-cluster functional tests that deploy recipes to an external Kubernetes cluster
	# Requires a second (external) cluster: Radius installed with
	# global.targetCluster.enabled=true and the RADIUS_TEST_EXTERNAL_KUBECONFIG
	# env var pointing at the external cluster's kubeconfig so the test can assert
	# recipe-created resources land there. Not part of test-functional-all-noncloud
	# because of that extra setup.
	CGO_ENABLED=1 $(GOTEST_TOOL) ./test/functional-portable/multicluster/noncloud/... -timeout ${TEST_TIMEOUT} -v -parallel 1 $(GOTEST_OPTS)

.PHONY: test-functional-database-noncloud
test-functional-database-noncloud: ## Runs the PostgreSQL-backed control plane (database.enabled=true) functional tests
	# Requires a control plane installed with `rad install kubernetes --set database.enabled=true`.
	# The tests fail against the default apiserver-backed install, so they are not part of
	# test-functional-all-noncloud; CI runs them in the database-noncloud leg.
	CGO_ENABLED=1 $(GOTEST_TOOL) ./test/functional-portable/database/noncloud/... -timeout ${TEST_TIMEOUT} -v -parallel 1 $(GOTEST_OPTS)

.PHONY: test-functional-statestore-noncloud
test-functional-statestore-noncloud: ## Runs the rad startup/shutdown state-storage lifecycle test
	# Destructive: the test installs, uninstalls (--purge), and reinstalls Radius
	# to simulate an ephemeral control plane, so it must run on a dedicated cluster
	# and never alongside other functional legs. Not part of test-functional-all-noncloud.
	CGO_ENABLED=1 $(GOTEST_TOOL) ./test/functional-portable/statestore/noncloud/... -timeout ${TEST_TIMEOUT} -v -parallel 1 $(GOTEST_OPTS)

.PHONY: test-functional-upgrade
test-functional-upgrade: test-functional-upgrade-noncloud ## Runs all Upgrade functional tests

.PHONY: test-functional-upgrade-noncloud
test-functional-upgrade-noncloud: ## Runs Upgrade functional tests that do not require cloud resources
	CGO_ENABLED=1 $(GOTEST_TOOL) ./test/functional-portable/upgrade/... -timeout ${TEST_TIMEOUT} -v -parallel 1 $(GOTEST_OPTS)

.PHONY: test-functional-samples
test-functional-samples: test-functional-samples-noncloud ## Runs all Samples functional tests

.PHONY: test-functional-samples-noncloud
test-functional-samples-noncloud: ## Runs Samples functional tests that do not require cloud resources
	CGO_ENABLED=1 $(GOTEST_TOOL) ./test/functional-portable/samples/noncloud/... -timeout ${TEST_TIMEOUT} -v -parallel 5 $(GOTEST_OPTS)

.PHONY: test-validate-bicep
test-validate-bicep: ## Validates that all .bicep files compile cleanly
	BICEP_PATH="${HOME}/.rad/bin/bicep" ./build/validate-bicep.sh

.PHONY: test-helm
test-helm: ## Runs Helm chart unit tests
	@echo "$(ARROW) Installing helm-unittest plugin if not already installed..."
	@helm plugin list | grep unittest > /dev/null || helm plugin install oci://ghcr.io/helm-unittest/helm-unittest/unittest:1.2.1 --verify=false
	@echo "$(ARROW) Running Helm unit tests..."
	cd deploy/Chart && helm unittest .
