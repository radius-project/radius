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

##@ Generate (Code and Schema Generation)

GOOS ?= $(shell go env GOOS)

ifeq ($(GOOS),windows)
   CMD_EXT = .cmd
endif

# generate-rad-corerp-client-2025-08-01-preview is a new target, which will replace generate-rad-corerp-client in future, once all resources of Radius.Core are ready and Applications.Core is deprecated.
.PHONY: generate
generate: generate-cleanup generate-rad-corerp-client generate-rad-corerp-client-2025-08-01-preview generate-rad-datastoresrp-client generate-rad-messagingrp-client generate-rad-daprrp-client generate-rad-ucp-client generate-rad-authorization-client generate-genericcliclient generate-go generate-bicep-types generate-ucp-crd generate-controller generate-rbac-catalog ## Generates all targets.

.PHONY: generate-rbac-catalog
generate-rbac-catalog: generate-openapi-spec ## Generates the user-facing RBAC permission catalog.
	go run ./pkg/ucp/authorization/internal/cataloggen/cmd
	go test ./pkg/ucp/authorization -run TestCatalogUpToDate

.PHONY: generate-tsp-installed
generate-tsp-installed: generate-pnpm-installed
	@echo "$(ARROW) Detecting tsp..."
	@pnpm -C typespec exec tsp --help > /dev/null 2>&1 || { \
		echo "$(ARROW) TypeSpec not found. Installing TypeSpec dependencies..."; \
		pnpm -C typespec install --frozen-lockfile --config.confirm-modules-purge=false; \
	}
	@echo "$(ARROW) OK"

.PHONY: generate-pnpm-installed
generate-pnpm-installed: generate-node-installed
	@echo "$(ARROW) Setting up pnpm via corepack..."
	@corepack enable pnpm
	@corepack install
	@echo "$(ARROW) OK"

.PHONY: tsp-format-check
tsp-format-check: generate-tsp-installed ## Checks TypeSpec format
	@echo "$(ARROW) Checking TypeSpec format..."
	pnpm -C typespec exec tsp format --check "**/*.tsp"
	@echo "$(ARROW) OK"

.PHONY: generate-openapi-spec
generate-openapi-spec: # Generates all Radius OpenAPI specs from TypeSpec.
	@echo  "Generating openapi specs from typespec models."
	cd typespec/UCP && pnpm exec tsp compile .
	cd typespec/Applications.Core && pnpm exec tsp compile .
	cd typespec/Applications.Dapr && pnpm exec tsp compile .
	cd typespec/Applications.Messaging && pnpm exec tsp compile .
	cd typespec/Applications.Datastores && pnpm exec tsp compile .
	cd typespec/Radius.Core && pnpm exec tsp compile .
	cd typespec/Radius.Core/authorization && pnpm exec tsp compile .

.PHONY: generate-node-installed
generate-node-installed:
	@echo "$(ARROW) Detecting node..."
	@which node > /dev/null || { echo "node is a required dependency"; exit 1; }
	@echo "$(ARROW) OK"

.PHONY: generate-ucp-crd
generate-ucp-crd: ## Generates the CRDs for UCP APIServer store.
	@echo "$(ARROW) Generating CRDs for ucp.dev..."
	go tool controller-gen object:headerFile=./boilerplate.go.txt paths=./pkg/components/database/apiserverstore/api/ucp.dev/v1alpha1/...
	go tool controller-gen crd paths=./pkg/components/database/apiserverstore/api/ucp.dev/v1alpha1/... output:crd:dir=./deploy/Chart/crds/ucpd

.PHONY: generate-controller
generate-controller: ## Generates the CRDs for the Radius controller.
	@echo "$(ARROW) Generating CRDs for radapp.io..."
	go tool controller-gen object:headerFile=./boilerplate.go.txt paths=./pkg/controller/api/...
	go tool controller-gen crd paths=./pkg/controller/api/... output:crd:dir=./deploy/Chart/crds/radius

.PHONY: generate-cleanup
generate-cleanup: ## Deletes all generated code.
	@echo "$(ARROW) Deleting generated code..."
	find . -type f -name 'zz_*.go' ! -name 'zz_*.deepcopy.go' -delete
	@echo "$(ARROW) Done."

# typespec-go 0.16 infers the Go module from a parent go.mod when the emitter
# output is inside the repository. Generate outside the repository so each
# TypeSpec project's configured module and package name remain authoritative.
define generate-typespec-go-client
@set -e; \
	output_dir=$$(mktemp -d "$${TMPDIR:-/tmp}/radius-typespec-go.XXXXXX"); \
	trap 'rm -rf "$$output_dir"' EXIT; \
	(cd "$(1)" && pnpm exec tsp compile . --emit=@azure-tools/typespec-go --option="@azure-tools/typespec-go.emitter-output-dir=$$output_dir"); \
	rm -f "$(2)"/zz_generated_*.go; \
	cp "$$output_dir"/zz_generated_*.go "$(2)/"; \
	if [ "$(3)" = "true" ]; then \
		rm -f "$(2)"/fake/zz_generated_*.go; \
		cp "$$output_dir"/fake/zz_generated_*.go "$(2)/fake/"; \
	fi; \
	go fmt "./$(2)/..."
endef

.PHONY: generate-rad-corerp-client
generate-rad-corerp-client: generate-tsp-installed generate-openapi-spec ## Generates the corerp client SDK (TypeSpec Go emitter).
	@echo "$(ARROW) Generating 'pkg/corerp/api/v20231001preview'"
	$(call generate-typespec-go-client,typespec/Applications.Core,pkg/corerp/api/v20231001preview,false)
	@echo "$(ARROW) Done."

.PHONY: generate-rad-corerp-client-2025-08-01-preview
generate-rad-corerp-client-2025-08-01-preview: generate-tsp-installed generate-openapi-spec ## Generates the corerp client SDK for 2025-08-01-preview (TypeSpec Go emitter).
	@echo "$(ARROW) Generating 'pkg/corerp/api/v20250801preview'"
	$(call generate-typespec-go-client,typespec/Radius.Core,pkg/corerp/api/v20250801preview,true)
	@echo "$(ARROW) Done."

.PHONY: generate-rad-datastoresrp-client
generate-rad-datastoresrp-client: generate-tsp-installed generate-openapi-spec ## Generates the datastoresrp client SDK (TypeSpec Go emitter).
	@echo "$(ARROW) Generating 'pkg/datastoresrp/api/v20231001preview'"
	$(call generate-typespec-go-client,typespec/Applications.Datastores,pkg/datastoresrp/api/v20231001preview,false)
	@echo "$(ARROW) Done."

.PHONY: generate-rad-messagingrp-client
generate-rad-messagingrp-client: generate-tsp-installed generate-openapi-spec ## Generates the messagingrp client SDK (TypeSpec Go emitter).
	@echo "$(ARROW) Generating 'pkg/messagingrp/api/v20231001preview'"
	$(call generate-typespec-go-client,typespec/Applications.Messaging,pkg/messagingrp/api/v20231001preview,false)
	@echo "$(ARROW) Done."

.PHONY: generate-rad-daprrp-client
generate-rad-daprrp-client: generate-tsp-installed generate-openapi-spec ## Generates the daprrp client SDK (TypeSpec Go emitter).
	@echo "$(ARROW) Generating 'pkg/daprrp/api/v20231001preview'"
	$(call generate-typespec-go-client,typespec/Applications.Dapr,pkg/daprrp/api/v20231001preview,false)
	@echo "$(ARROW) Done."

.PHONY: generate-rad-ucp-client
generate-rad-ucp-client: generate-tsp-installed ## Generates the UCP client SDK (TypeSpec Go emitter).
	@echo "$(ARROW) Generating 'pkg/ucp/api/v20231001preview'"
	$(call generate-typespec-go-client,typespec/UCP,pkg/ucp/api/v20231001preview,true)
	@echo "$(ARROW) Done."

.PHONY: generate-genericcliclient
generate-genericcliclient: generate-tsp-installed ## Generates the generic CLI client SDK (TypeSpec Go emitter).
	@echo "$(ARROW) Generating 'pkg/cli/clients_new/generated'"
	$(call generate-typespec-go-client,typespec/GenericResource,pkg/cli/clients_new/generated,true)
	@echo "$(ARROW) Done."

.PHONY: generate-rad-authorization-client
generate-rad-authorization-client: generate-tsp-installed ## Generates UCP authorization contracts without adding Applications RP routes.
	cd typespec/Radius.Core/authorization && pnpm exec tsp compile .
	@mkdir -p pkg/ucp/api/authorization/v20250801preview/fake
	$(call generate-typespec-go-client,typespec/Radius.Core/authorization,pkg/ucp/api/authorization/v20250801preview,true)

.PHONY: generate-go
generate-go: ## Generates go with 'go generate' (Mocks).
	@echo "$(ARROW) Running go generate..."
	go generate -v ./...

# Generates Bicep types.json files for the default contrib resource type
# namespaces listed in deploy/manifest/defaults.yaml.
#
# Each entry in defaults.yaml uses <namespace>/<typeName> format
# (e.g. Radius.Compute/containers). This target:
#   1. Reads defaults.yaml to discover which types to include.
#   2. Groups entries by namespace.
#   3. For each namespace, passes ALL per-type manifest files to
#      `generate` so they are merged into a single output.
#
# Per-type manifest files live under deploy/manifest/built-in-providers/self-hosted/
# as individual YAML files (e.g. containers.yaml, routes.yaml).
DEFAULTS_YAML := deploy/manifest/defaults.yaml
BICEP_TYPES_CONTRIB_API_VERSION ?= 2025-08-01-preview
# Shared locations for the TypeSpec Bicep emitter package and its generated output.
BICEP_TYPES_EMITTER_DIR := hack/bicep-types-radius/src/typespec-bicep-types
BICEP_TYPES_GENERATED_DIR := hack/bicep-types-radius/generated
BICEP_TYPES_OUTPUT_BASE := $(BICEP_TYPES_GENERATED_DIR)/radius
BICEP_TYPES_CONTRIB_MANIFEST_DIR := deploy/manifest/built-in-providers/self-hosted

.PHONY: generate-bicep-types
generate-bicep-types: ## Generate Bicep extensibility types
	@$(MAKE) generate-bicep-types-core
	@$(MAKE) generate-bicep-types-contrib
	@$(MAKE) rebuild-bicep-types-index

# Install dependencies and compile the TypeSpec Bicep emitter. Factored into its own
# target so the aggregate `generate-bicep-types` path builds it once (via
# generate-bicep-types-core) instead of building it a second time in
# rebuild-bicep-types-index.
.PHONY: generate-bicep-types-emitter
generate-bicep-types-emitter: generate-pnpm-installed
	@echo "$(ARROW) Build the TypeSpec Bicep emitter..."
	CI=true pnpm -C $(BICEP_TYPES_EMITTER_DIR) install && pnpm -C $(BICEP_TYPES_EMITTER_DIR) run build

.PHONY: generate-bicep-types-core
generate-bicep-types-core: generate-tsp-installed generate-bicep-types-emitter ## Generate Bicep extensibility types from TypeSpec.
	@echo "$(ARROW) Generating Bicep extensibility types from TypeSpec..."
	node $(BICEP_TYPES_EMITTER_DIR)/dist/src/cmd/compile-projects.js --typespec-dir typespec --out-dir $(BICEP_TYPES_GENERATED_DIR)

.PHONY: generate-yq-installed
generate-yq-installed:
	@echo "$(ARROW) Detecting yq..."
	@which yq > /dev/null || { echo "yq not found. Run 'make install-yq' to install the pinned version into a user-owned bin dir."; exit 1; }
	@echo "$(ARROW) OK"

.PHONY: generate-bicep-types-contrib
generate-bicep-types-contrib: generate-yq-installed ## Generates Bicep types.json files for default contrib namespaces from defaults.yaml.
	@echo "$(ARROW) Generating Bicep types for default contrib resource type namespaces..."
	@test -f $(BICEP_TYPES_EMITTER_DIR)/dist/src/cmd/generate-contrib-docs.js || $(MAKE) generate-bicep-types-emitter
	build/scripts/generate-bicep-types-contrib.sh \
		"$(DEFAULTS_YAML)" \
		"$(BICEP_TYPES_CONTRIB_MANIFEST_DIR)" \
		"$(BICEP_TYPES_OUTPUT_BASE)" \
		"$(BICEP_TYPES_CONTRIB_API_VERSION)" \
		"$(BICEP_TYPES_EMITTER_DIR)"

# rebuild-bicep-types-index rebuilds the unified index from the per-namespace
# types.json files. It builds the emitter only when it is not already built (e.g.
# when run standalone); the aggregate generate-bicep-types path builds it once in
# generate-bicep-types-core.
.PHONY: rebuild-bicep-types-index
rebuild-bicep-types-index:
	@echo "$(ARROW) Rebuilding unified Bicep types index..."
	@test -f $(BICEP_TYPES_EMITTER_DIR)/dist/src/cmd/rebuild-index.js || $(MAKE) generate-bicep-types-emitter
	node $(BICEP_TYPES_EMITTER_DIR)/dist/src/cmd/rebuild-index.js --out-dir $(BICEP_TYPES_GENERATED_DIR) --release-version ${VERSION}

# Publishing the unified `radius` Bicep extension. Runnable locally against any
# OCI registry (e.g. a local Zot/CRane-backed registry, or ghcr.io
# after `docker login`). Both BICEP_PUBLISH_TARGET and the local Bicep CLI must
# be available. CI workflows (added separately) call this target after
# generating types and authenticating to the registry.
#
# Example (replace your-github-user with your own namespace):
#   make publish-bicep-extension BICEP_PUBLISH_TARGET=br:ghcr.io/your-github-user/bicep-types-radius:dev
BICEP_PUBLISH_INDEX := $(BICEP_TYPES_OUTPUT_BASE)/../index.json
BICEP_PUBLISH_TARGET ?=

.PHONY: publish-bicep-extension
publish-bicep-extension: ## Publish the unified `radius` Bicep extension to BICEP_PUBLISH_TARGET. Requires generate-bicep-types to have been run.
	@if [ -z "$(BICEP_PUBLISH_TARGET)" ]; then \
		echo "ERROR: BICEP_PUBLISH_TARGET must be set (e.g. br:ghcr.io/your-github-user/bicep-types-radius:dev)"; \
		exit 1; \
	fi
	@if [ ! -f "$(BICEP_PUBLISH_INDEX)" ]; then \
		echo "ERROR: $(BICEP_PUBLISH_INDEX) does not exist; run 'make generate-bicep-types' first"; \
		exit 1; \
	fi
	@which bicep > /dev/null || { echo "ERROR: 'bicep' CLI not found in PATH"; exit 1; }
	@echo "$(ARROW) Publishing Bicep extension index $(BICEP_PUBLISH_INDEX) -> $(BICEP_PUBLISH_TARGET)"
	bicep publish-extension "$(BICEP_PUBLISH_INDEX)" --target "$(BICEP_PUBLISH_TARGET)" --force

# The `gcp` Bicep extension and GCP resource schemas, generated from the Magic
# Modules definitions vendored under hack/bicep-types-gcp. Set FETCH=true to
# download the definitions again at the commit pinned in resources.yaml, such as
# after adding a type or changing the commit.
GCP_TYPES_DIR := hack/bicep-types-gcp
GCP_TYPES_PACKAGE ?= $(OUT_DIR)/gcp.tgz

.PHONY: generate-gcp-types
generate-gcp-types: ## Generates the GCP resource schemas and `gcp` Bicep types. Set FETCH=true to download the Magic Modules definitions first.
	@echo "$(ARROW) Generating GCP types..."
	go run ./bicep-tools/cmd/gcp-types --dir $(GCP_TYPES_DIR) $(if $(filter true,$(FETCH)),--fetch)

.PHONY: package-gcp-types
package-gcp-types: generate-gcp-types ## Packages the `gcp` Bicep extension as GCP_TYPES_PACKAGE (default ./dist/gcp.tgz) for use from bicepconfig.json.
	@which bicep > /dev/null || { echo "ERROR: 'bicep' CLI not found in PATH"; exit 1; }
	@mkdir -p $(dir $(GCP_TYPES_PACKAGE))
	bicep publish-extension $(GCP_TYPES_DIR)/generated/bicep/index.json --target "$(GCP_TYPES_PACKAGE)" --force

# go-get-tool will 'go get' any package $2 and install it to $1.
PROJECT_DIR := $(dir $(abspath $(lastword $(MAKEFILE_LIST))))..
define go-get-tool
@[ -f $(1) ] || { \
set -e ;\
TMP_DIR=$$(mktemp -d) ;\
cd $$TMP_DIR ;\
go mod init tmp ;\
echo "Downloading $(2)" ;\
GOBIN=$(PROJECT_DIR)/bin go get -u $(2) ;\
rm -rf $$TMP_DIR ;\
}
endef
