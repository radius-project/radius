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

# Runs the GCP demo against the cluster kind-up.sh made: environment, deploy, unchanged redeploy, update, a create-only
# change, an existing reference, a deploy that mixes GCP and a Radius container, and delete. With GCP_MODE=fake (the
# default), it prints the calls the GCP fake got after each step, so you can see what UCP sent to "GCP". With
# GCP_MODE=real, it deploys to the project in GCP_PROJECT. PACK=1 also deploys the gcp-kubernetes Recipe Pack from
# CONTRIB_DIR and associates it with the environment. See README.md.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly REPO_ROOT
readonly CLUSTER="${CLUSTER:-gcp-demo}"
readonly CONTEXT="kind-${CLUSTER}"
readonly ENV_NAME="${ENV_NAME:-gcp-demo}"
readonly GCP_MODE="${GCP_MODE:-fake}"
readonly PROJECT="${GCP_PROJECT:-contoso-dev}"
readonly PROJECT_NUMBER="${GCP_PROJECT_NUMBER:-123456789012}"
readonly REGION="${REGION:-us-central1}"
readonly BUCKET_PREFIX="${BUCKET_PREFIX:-contoso-radius}"
readonly CONTRIB_DIR="${CONTRIB_DIR:-}"
readonly PACK="${PACK:-}"
readonly REGISTRY_NAME="${REGISTRY_NAME:-${CLUSTER}-registry}"
readonly REGISTRY_PORT="${REGISTRY_PORT:-5011}"
readonly WORKLOAD_IDENTITY_PROVIDER="projects/${PROJECT_NUMBER}/locations/global/workloadIdentityPools/radius/providers/kubernetes"
# Bucket names are global, so a real project gets one under the prefix the setup granted.
if [[ "${GCP_MODE}" == "real" ]]; then
  readonly BUCKET="${BUCKET:-${BUCKET_PREFIX}-uploads}"
else
  readonly BUCKET="${BUCKET:-contoso-uploads-7f3a}"
fi
readonly BUCKET_ARGS=(-p "bucketName=${BUCKET}")
if [[ -n "${PACK}" && -z "${CONTRIB_DIR}" ]]; then
  echo "PACK=1 needs CONTRIB_DIR, a resource-types-contrib checkout with the gcp-kubernetes pack" >&2
  exit 1
fi
readonly WORK="${REPO_ROOT}/dist/gcp-demo/work"
readonly RAD_BIN="${REPO_ROOT}/dist/gcp-demo/rad"
readonly RAD_CONFIG="${REPO_ROOT}/dist/gcp-demo/config.yaml"
readonly FAKE_PORT="${FAKE_PORT:-18090}"
readonly ENV_ID="/planes/radius/local/resourceGroups/default/providers/Radius.Core/environments/${ENV_NAME}"

rad() {
  "${RAD_BIN}" --config "${RAD_CONFIG}" "$@"
}

kube() {
  kubectl --context "${CONTEXT}" "$@"
}

fake_lines=0
mark() {
  fake_lines="$(kube logs -n radius-system deploy/gcp-fake | wc -l)"
}

# calls prints the GCP calls since mark, without the log timestamps. It prints nothing with real GCP.
calls() {
  [[ "${GCP_MODE}" == "fake" ]] || return 0
  echo "--- GCP fake calls:"
  kube logs -n radius-system deploy/gcp-fake | tail -n "+$((fake_lines + 1))" | cut -d' ' -f3-
}

fake() {
  [[ "${GCP_MODE}" == "fake" ]] || return 0
  curl --silent --show-error --fail -H "Authorization: Bearer demo" "http://127.0.0.1:${FAKE_PORT}$1"
  echo
}

# bicep_path prints the Bicep CLI rad uses: $BICEP, or the bicep in the directory $BICEP names, or ~/.rad/bin/bicep
# (see pkg/cli/bicep/tools.GetLocalFilepath).
bicep_path() {
  if [[ -d "${BICEP:-}" ]]; then
    echo "${BICEP}/bicep"
  elif [[ -n "${BICEP:-}" ]]; then
    echo "${BICEP}"
  else
    echo "${HOME}/.rad/bin/bicep"
  fi
}

step() {
  echo
  echo "==> $*"
}

mkdir -p "${WORK}"
cp "${REPO_ROOT}"/hack/gcp-demo/templates/* "${WORK}/"
cd "${WORK}"

if [[ "${GCP_MODE}" == "fake" ]]; then
  kube port-forward -n radius-system svc/gcp-fake "${FAKE_PORT}:8080" > /dev/null &
  readonly PORT_FORWARD_PID=$!
  trap 'if ps -p "${PORT_FORWARD_PID}" > /dev/null; then kill "${PORT_FORWARD_PID}"; fi' EXIT
fi

step "Package the gcp Bicep extension"
bicep_bin="$(bicep_path)"
if [[ ! -x "${bicep_bin}" ]]; then
  rad bicep download
fi
"${bicep_bin}" publish-extension "${REPO_ROOT}/hack/bicep-types-gcp/generated/index.json" --target ./gcp.tgz --force

step "1. Workspace, group, and an environment with GCP"
rad workspace create kubernetes "${CLUSTER}" --context "${CONTEXT}" --force
rad group create default
rad group switch default
kube create namespace "${ENV_NAME}" --dry-run=client -o yaml | kube apply -f -
rad env create "${ENV_NAME}" --gcp-project "${PROJECT}" --gcp-region "${REGION}" --kubernetes-namespace "${ENV_NAME}"
rad env switch "${ENV_NAME}"
rad env update "${ENV_NAME}" --gcp-project-number "${PROJECT_NUMBER}"
rad env show "${ENV_NAME}"

if [[ "${GCP_MODE}" == "fake" ]]; then
  step "2. Credentials: none needed, because UCP sends the fake a static token (ucp.gcp.staticToken)"
else
  step "2. Credentials: none needed, because UCP uses its projected token through workload identity federation (global.gcp.workloadIdentity)"
fi

step "3. Deploy the bucket, topic, and subscription"
mark
rad deploy app.bicep "${BUCKET_ARGS[@]}"
calls
fake "/storage/v1/b?project=${PROJECT}"
fake "/v1/projects/${PROJECT}/topics"
fake "/v1/projects/${PROJECT}/subscriptions"

step "4. Deploy the same template again: UCP only reads GCP"
mark
rad deploy app.bicep "${BUCKET_ARGS[@]}"
calls

step "5. Change the topic's label and the subscription's ack deadline: one PATCH each"
mark
rad deploy app.bicep -p @update.parameters.json "${BUCKET_ARGS[@]}"
calls

step "6. Change the bucket's location, which GCP can't change: 400, and no GCP call changes anything"
mark
if rad deploy app.bicep -p @createonly.parameters.json "${BUCKET_ARGS[@]}"; then
  echo "expected the deploy to fail" >&2
  exit 1
fi
calls

step "7. Reference the topic with existing in a second template, and subscribe to it by the name it reads"
mark
rad deploy existing.bicep
calls
fake "/v1/projects/${PROJECT}/subscriptions/jobs-audit"

step "Mixed: a GCP topic and a Radius container in one deployment"
mark
rad deploy mixed.bicep -p environment="${ENV_ID}"
calls
kube get deploy -n "${ENV_NAME}" publisher -o jsonpath='{.spec.template.spec.containers[0].env}'
echo

step "8. Delete: the app with rad app delete, and the GCP resources by alias with rad resource delete"
mark
rad app delete gcp-mixed --yes
for resource in "GCP.PubSub/Topic events" "GCP.PubSub/Subscription jobs-audit" "GCP.PubSub/Subscription jobs-worker" "GCP.PubSub/Topic jobs" "GCP.Storage/Bucket uploads"; do
  # shellcheck disable=SC2086 # Each entry is a type and an alias.
  rad resource delete ${resource} --yes
done
calls
fake "/storage/v1/b?project=${PROJECT}"
fake "/v1/projects/${PROJECT}/topics"
fake "/v1/projects/${PROJECT}/subscriptions"

if [[ -n "${PACK}" ]]; then
  step "9. (Optional) Publish the gcp-kubernetes Recipe Pack's Recipes to ${REGISTRY_NAME}, deploy the pack, and use it"
  # update-bicepconfig.sh adds the gcp extension to the checkout's bicepconfig.json, which the Recipes compile with.
  (
    cd "${CONTRIB_DIR}"
    GCP_BICEP_EXTENSION="${WORK}/gcp.tgz" ./.github/scripts/update-bicepconfig.sh
    RECIPE_REGISTRY_HOST="localhost:${REGISTRY_PORT}" RECIPE_REGISTRY_CLUSTER_HOST="${REGISTRY_NAME}:5000" \
      bash .github/scripts/prepare-local-recipe-pack.sh \
      recipe-packs/gcp-kubernetes/gcp-kubernetes.bicep \
      recipe-packs/gcp-kubernetes/gcp-kubernetes.local.bicep
    rad resource-type create objectStorage --from-file Storage/objectStorage/objectStorage.yaml
    rad deploy recipe-packs/gcp-kubernetes/gcp-kubernetes.local.bicep \
      --parameters workloadIdentityProvider="${WORKLOAD_IDENTITY_PROVIDER}" \
      --parameters objectStorageBucketNamePrefix="${BUCKET_PREFIX}" \
      --parameters routesGatewayName=radius-gateway \
      --parameters containerImagesRegistry="${REGISTRY_NAME}:5000/apps"
    rm recipe-packs/gcp-kubernetes/gcp-kubernetes.local.bicep
  )
  rad env update "${ENV_NAME}" --recipe-packs gcp-kubernetes
  rad env show "${ENV_NAME}"
fi
