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

# Adds GCP to the Radius on the cluster kind-up.sh made with the GCP plugin, and uses it: init, test, publish, and
# install, then an environment with a GCP scope, one deploy with a bucket, a Cloud Run service, and a queue that a
# Recipe turns into Pub/Sub, an unchanged redeploy, a restart of the plugin's pod, a refused image while resources
# exist, the application graph, and delete. It prints the calls the fake got. Nothing calls GCP. See README.md.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly REPO_ROOT
readonly CLUSTER="${CLUSTER:-cloud-demo}"
readonly CONTEXT="kind-${CLUSTER}"
readonly REGISTRY_NAME="${REGISTRY_NAME:-${CLUSTER}-registry}"
readonly REGISTRY_PORT="${REGISTRY_PORT:-5013}"
readonly ENV_NAME="${ENV_NAME:-cloud-demo}"
readonly GCP_DIR="${GCP_DIR:-${REPO_ROOT}/../plugin-gcp}"
readonly TAG="${TAG:-cloud-dev}"
ARCH="$(docker info --format '{{.Architecture}}')"
case "${ARCH}" in
  aarch64 | arm64) ARCH=arm64 ;;
  *) ARCH=amd64 ;;
esac
readonly ARCH
readonly BASE_IMAGE="localhost:${REGISTRY_PORT}/radius/plugin:${TAG}"
readonly PLUGIN_IMAGE="localhost:${REGISTRY_PORT}/plugin-gcp"
readonly FAKE_ENV="RADIUS_PLUGIN_CLOUD_ENDPOINT=http://cloud-fake.radius-system:8080"
readonly CONTRIB_DIR="${CONTRIB_DIR:?set CONTRIB_DIR to a resource-types-contrib checkout whose GCP Recipes read context.clouds}"
readonly SCOPE="projects/contoso-dev/locations/us-central1"
readonly BUILD="${REPO_ROOT}/dist/cloud-demo"
readonly WORK="${BUILD}/work"
readonly RAD_CONFIG="${BUILD}/config.yaml"
readonly FAKE_PORT="${FAKE_PORT:-18093}"
readonly ENV_ID="/planes/radius/local/resourceGroups/default/providers/Radius.Core/environments/${ENV_NAME}"
readonly QUEUES_RECIPE="recipes/gcp-pubsub-queues:dev"

rad() {
  "${BUILD}/rad" --config "${RAD_CONFIG}" "$@"
}

kube() {
  kubectl --context "${CONTEXT}" "$@"
}

seen=0
mark() {
  seen="$(curl --silent --fail "http://127.0.0.1:${FAKE_PORT}/_fake/calls" | jq length)"
}

# calls prints the calls the fake got since mark.
calls() {
  echo "--- Calls the GCP fake got:"
  curl --silent --fail "http://127.0.0.1:${FAKE_PORT}/_fake/calls" | jq -r ".[${seen}:][] | \"\(.method) \(.url) \(.status)\""
}

step() {
  echo
  echo "==> $*"
}

rm -rf "${WORK}"
mkdir -p "${WORK}"
cp "${REPO_ROOT}"/hack/cloud-demo/templates/* "${WORK}/"
cd "${WORK}"

# A fresh fake, since it plays each test's examples once.
kube rollout restart deployment -n radius-system cloud-fake > /dev/null
kube rollout status deployment -n radius-system cloud-fake --timeout 120s > /dev/null
while [[ "$(kube get pods -n radius-system -l app=cloud-fake -o name | wc -l)" -gt 1 ]]; do
  sleep 2
done
kube port-forward -n radius-system svc/cloud-fake "${FAKE_PORT}:8080" > /dev/null &
readonly PORT_FORWARD_PID=$!
trap 'if ps -p "${PORT_FORWARD_PID}" > /dev/null; then kill "${PORT_FORWARD_PID}"; fi' EXIT
sleep 2

rad workspace create kubernetes "${CLUSTER}" --context "${CONTEXT}" --force > /dev/null

step "1. rad cloud init: read Google's Discovery documents and find the types (into a scratch folder)"
rad cloud init gcp --dir "${WORK}/gcp-init" \
  --spec 'https://storage.googleapis.com/$discovery/rest?version=v1' \
  --spec 'https://pubsub.googleapis.com/$discovery/rest?version=v1' \
  --spec 'https://run.googleapis.com/$discovery/rest?version=v2' \
  --spec 'https://sqladmin.googleapis.com/$discovery/rest?version=v1'

step "2. rad cloud test: run the plugin and Radius's engine against the examples from Google's docs in ${GCP_DIR}/tests"
rad cloud test --dir "${GCP_DIR}"

step "3. rad cloud publish: build the plugin's image, with no Dockerfile, and push it to the local registry"
rad cloud publish "${PLUGIN_IMAGE}:dev" --dir "${GCP_DIR}" --base "${BASE_IMAGE}" --platform "linux/${ARCH}" --plain-http \
  | tee "${WORK}/publish.txt"
image="$(sed -n 's/^Published \(.*\)\.$/\1/p' "${WORK}/publish.txt")"

step "4. rad cloud install: run the plugin in its own pod, and add its types to Radius and Bicep"
rad cloud install "${image}" --plain-http --env "${FAKE_ENV}" --extension "${WORK}/gcp.tgz"
kube get pods -n radius-system -l radapp.io/plugin=gcp
kube get --raw "/apis/api.ucp.dev/v1alpha3/planes/gcp/gcp?api-version=2023-10-01-preview" | jq -c '.properties | {name, scopeSegments, credentialKinds, types, terraform: .terraform.source}'

step "5. An environment with a GCP scope (providers.clouds), and a Recipe Pack with the GCP queue Recipe"
rad group create default > /dev/null
rad group switch default > /dev/null
kube create namespace "${ENV_NAME}" --dry-run=client -o yaml | kube apply -f - > /dev/null
rad env create "${ENV_NAME}" --kubernetes-namespace "${ENV_NAME}" --cloud-scope "gcp=${SCOPE}"
rad env switch "${ENV_NAME}" > /dev/null
rad resource-type create queues --from-file "${CONTRIB_DIR}/Messaging/queues/queues.yaml" > /dev/null
rad bicep publish-extension --from-file "${CONTRIB_DIR}/Messaging/queues/queues.yaml" --target ./radius-messaging.tgz > /dev/null
cp "${CONTRIB_DIR}/Messaging/queues/recipes/gcp/bicep/gcp-pubsub-queues.bicep" .
rad bicep publish --file gcp-pubsub-queues.bicep --target "br:localhost:${REGISTRY_PORT}/${QUEUES_RECIPE}" --plain-http
rad deploy queues-pack.bicep -p queuesRecipe="${REGISTRY_NAME}:5000/${QUEUES_RECIPE}"
packs="$(rad env show "${ENV_NAME}" -o json | jq -r '[.properties.recipePacks[]? | split("/") | last] + ["gcp-queues"] | unique | join(",")')"
rad env update "${ENV_NAME}" --recipe-packs "${packs}"
rad env show "${ENV_NAME}"

step "6. Deploy a bucket, a Cloud Run service, a queue on Pub/Sub, and a container that connects to them"
mark
rad deploy app.bicep -p environment="${ENV_ID}"
calls
kube get deploy -n "${ENV_NAME}-cloud-demo" frontend -o jsonpath='{.spec.template.spec.containers[0].env}' 2> /dev/null \
  || kube get deploy -A -l radapp.io/resource=frontend -o jsonpath='{.items[0].spec.template.spec.containers[0].env}'
echo

step "7. Deploy the same template again: Radius only reads GCP"
mark
rad deploy app.bicep -p environment="${ENV_ID}"
calls

step "8. Restart the plugin's pod: Radius saved every step and reconnects by itself, so deploys keep working"
kube rollout restart deployment -n radius-system plugin-gcp > /dev/null
kube rollout status deployment -n radius-system plugin-gcp --timeout 120s
mark
rad deploy app.bicep -p environment="${ENV_ID}"
calls

step "9. Install an image without Cloud Run while a Cloud Run service exists: Radius refuses, and the plugin goes back"
cp -R "${GCP_DIR}" "${WORK}/gcp-without-run"
rm "${WORK}/gcp-without-run/tests/gcp-run-service.yaml"
rad cloud publish "${PLUGIN_IMAGE}:without-run" --dir "${WORK}/gcp-without-run" --base "${BASE_IMAGE}" --platform "linux/${ARCH}" --plain-http > /dev/null
if rad cloud install "${PLUGIN_IMAGE}:without-run" --plain-http --env "${FAKE_ENV}" --extension "${WORK}/gcp-without-run.tgz"; then
  echo "expected Radius to refuse the change" >&2
  exit 1
fi
kube get deployment -n radius-system plugin-gcp -o jsonpath='{.spec.template.spec.containers[0].image}'
echo

step "10. The application graph"
rad app graph cloud-demo

step "11. Delete: the app with its queue, whose Recipe deletes the topic and subscription, then the GCP resources"
mark
rad app delete cloud-demo --yes
rad resource delete GCP.Storage/Bucket uploads --yes
rad resource delete GCP.Run/Service hello --yes
calls
