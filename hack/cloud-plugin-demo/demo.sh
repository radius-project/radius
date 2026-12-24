#!/usr/bin/env bash
# ------------------------------------------------------------
# Copyright 2026 The Radius Authors.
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

# Runs the cloud provider plugin demo against the cluster kind-up.sh made: an environment with a STACKIT and a GCP
# scope, a STACKIT credential, one deploy with a STACKIT bucket, a GCP bucket, and a Radius container that connects to
# both, an unchanged redeploy, the application graph, and delete. It prints the calls each fake got. See README.md.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly REPO_ROOT
readonly CLUSTER="${CLUSTER:-cloud-plugin}"
readonly CONTEXT="kind-${CLUSTER}"
readonly ENV_NAME="${ENV_NAME:-cloud-plugin-demo}"
readonly STACKIT_DIR="${STACKIT_DIR:?set STACKIT_DIR to the radius-cloud-stackit repository}"
readonly GCP_DIR="${GCP_DIR:?set GCP_DIR to the radius-cloud-gcp repository}"
readonly STACKIT_PROJECT="${STACKIT_PROJECT:-9b8f1c6e-0000-4000-8000-000000000001}"
readonly WORK="${REPO_ROOT}/dist/cloud-plugin/work"
readonly RAD_BIN="${REPO_ROOT}/dist/cloud-plugin/rad"
readonly RAD_CONFIG="${REPO_ROOT}/dist/cloud-plugin/config.yaml"
readonly STACKIT_FAKE_PORT="${STACKIT_FAKE_PORT:-18091}"
readonly ENV_ID="/planes/radius/local/resourceGroups/default/providers/Radius.Core/environments/${ENV_NAME}"

rad() {
  "${RAD_BIN}" --config "${RAD_CONFIG}" "$@"
}

kube() {
  kubectl --context "${CONTEXT}" "$@"
}

stackit_calls=0
gcp_lines=0
mark() {
  stackit_calls="$(curl --silent --fail "http://127.0.0.1:${STACKIT_FAKE_PORT}/_fake/calls" | jq length)"
  gcp_lines="$(kube logs -n radius-system deploy/gcp-fake | wc -l)"
}

# calls prints the calls each fake got since mark.
calls() {
  echo "--- STACKIT fake calls:"
  curl --silent --fail "http://127.0.0.1:${STACKIT_FAKE_PORT}/_fake/calls" | jq -r ".[${stackit_calls}:][] | \"\(.method) \(.path) \(.status)\""
  echo "--- GCP fake calls:"
  kube logs -n radius-system deploy/gcp-fake | tail -n "+$((gcp_lines + 1))" | cut -d' ' -f3-
}

step() {
  echo
  echo "==> $*"
}

mkdir -p "${WORK}"
cp "${REPO_ROOT}"/hack/cloud-plugin-demo/templates/* "${WORK}/"
cp "${STACKIT_DIR}/stackit.tgz" "${GCP_DIR}/gcp.tgz" "${WORK}/"
cd "${WORK}"

kube port-forward -n radius-system svc/stackit-fake "${STACKIT_FAKE_PORT}:8080" > /dev/null &
readonly PORT_FORWARD_PID=$!
trap 'if ps -p "${PORT_FORWARD_PID}" > /dev/null; then kill "${PORT_FORWARD_PID}"; fi' EXIT
sleep 2

step "1. The planes UCP serves: one per installed cloud provider, and no cloud code in UCP"
kube get configmap -n radius-system ucp-cloud-providers -o jsonpath='{.data}' | jq .
for cloud in stackit gcp; do
  kube get --raw "/apis/api.ucp.dev/v1alpha3/planes/${cloud}/${cloud}?api-version=2023-10-01-preview" | jq -c '{type: .properties.type, scope: .properties.scopeSegments, credentials: .properties.credentialKinds, terraform: .properties.terraform.source}'
done

step "2. Workspace, group, and an environment with a STACKIT and a GCP scope (providers.clouds)"
rad workspace create kubernetes "${CLUSTER}" --context "${CONTEXT}" --force
rad group create default
rad group switch default
kube create namespace "${ENV_NAME}" --dry-run=client -o yaml | kube apply -f -
rad env create "${ENV_NAME}" --kubernetes-namespace "${ENV_NAME}"
rad env switch "${ENV_NAME}"
rad env update "${ENV_NAME}" \
  --cloud-scope "stackit=projects/${STACKIT_PROJECT}/regions/eu01" \
  --cloud-scope "gcp=projects/contoso-dev/locations/us-central1"
rad env show "${ENV_NAME}"

step "3. STACKIT credential: the fake's service account key; UCP stores it and sends it on every call"
rad cloud credential register stackit --kind serviceAccountKey --file "key=${STACKIT_DIR}/testdata/fake-key.json"

step "4. Deploy a STACKIT bucket, a GCP bucket, and a container that connects to both"
mark
rad deploy app.bicep -p environment="${ENV_ID}" -p stackitProject="${STACKIT_PROJECT}"
calls
kube get deploy -n "${ENV_NAME}" frontend -o jsonpath='{.spec.template.spec.containers[0].env}'
echo

step "5. Deploy the same template again: UCP only reads the clouds"
mark
rad deploy app.bicep -p environment="${ENV_ID}" -p stackitProject="${STACKIT_PROJECT}"
calls

step "6. The application graph"
rad app graph cloud-plugin-demo

step "7. Delete: the app, then the cloud resources by alias"
mark
rad app delete cloud-plugin-demo --yes
rad resource delete STACKIT.ObjectStorage/Bucket uploads --yes
rad resource delete GCP.Storage/Bucket archive --yes
calls
