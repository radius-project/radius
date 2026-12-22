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

# Creates a kind cluster with a local registry, builds Radius and the GCP fake from this checkout, and installs
# Radius. With GCP_MODE=fake (the default), UCP's GCP plane calls the GCP fake and nothing calls Google. With
# GCP_MODE=real, UCP calls Google with workload identity federation, and the script runs the gcp-kubernetes Recipe
# Pack's one-time setup from a resource-types-contrib checkout. See README.md.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly REPO_ROOT
readonly CLUSTER="${CLUSTER:-gcp-demo}"
readonly REGISTRY_NAME="${REGISTRY_NAME:-${CLUSTER}-registry}"
readonly REGISTRY_PORT="${REGISTRY_PORT:-5011}"
readonly REGISTRY="localhost:${REGISTRY_PORT}/radius"
readonly TAG="${TAG:-gcp-dev}"
readonly DE_IMAGE="${DE_IMAGE:-localhost/deployment-engine:gcp-dev}"
readonly FAKE_TOKEN="fake-token"
readonly IMAGES=(ucpd applications-rp dynamic-rp controller pre-upgrade bicep)
readonly CONTEXT="kind-${CLUSTER}"
readonly GCP_MODE="${GCP_MODE:-fake}"
readonly GCP_PROJECT="${GCP_PROJECT:-}"
readonly GCP_PROJECT_NUMBER="${GCP_PROJECT_NUMBER:-}"
readonly BUCKET_PREFIX="${BUCKET_PREFIX:-}"
readonly GCP_NAMESPACES="${GCP_NAMESPACES:-gcp-demo}"
readonly CONTRIB_DIR="${CONTRIB_DIR:-}"
readonly GCP_SETUP_DRY_RUN="${GCP_SETUP_DRY_RUN:-}"
case "${GCP_MODE}" in
  fake) ;;
  real)
    if [[ -z "${GCP_PROJECT}" || -z "${GCP_PROJECT_NUMBER}" || -z "${BUCKET_PREFIX}" || -z "${CONTRIB_DIR}" ]]; then
      echo "GCP_MODE=real needs GCP_PROJECT, GCP_PROJECT_NUMBER, BUCKET_PREFIX, and CONTRIB_DIR (a resource-types-contrib checkout with the gcp-kubernetes pack)" >&2
      exit 1
    fi
    ;;
  *) echo "GCP_MODE must be fake or real, not ${GCP_MODE}" >&2; exit 1 ;;
esac
ARCH="$(docker info --format '{{.Architecture}}')"
case "${ARCH}" in
  aarch64 | arm64) ARCH=arm64 ;;
  x86_64 | amd64) ARCH=amd64 ;;
  *) echo "unsupported Docker architecture ${ARCH}" >&2; exit 1 ;;
esac
readonly ARCH

cd "${REPO_ROOT}"

echo "==> Local registry ${REGISTRY_NAME} on port ${REGISTRY_PORT}"
if [[ "$(docker ps --all --filter "name=^${REGISTRY_NAME}$" --format '{{.Names}}')" != "${REGISTRY_NAME}" ]]; then
  docker run --detach --restart=always --publish "127.0.0.1:${REGISTRY_PORT}:5000" --name "${REGISTRY_NAME}" registry:3.1.3
elif [[ "$(docker inspect --format '{{.State.Running}}' "${REGISTRY_NAME}")" != "true" ]]; then
  docker start "${REGISTRY_NAME}"
fi

echo "==> kind cluster ${CLUSTER}"
if ! kind get clusters | grep -x "${CLUSTER}" > /dev/null; then
  kind create cluster --name "${CLUSTER}" --wait 120s --config - <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
containerdConfigPatches:
  - |-
    [plugins."io.containerd.grpc.v1.cri".registry]
      config_path = "/etc/containerd/certs.d"
EOF
fi
for node in $(kind get nodes --name "${CLUSTER}"); do
  docker exec "${node}" mkdir -p "/etc/containerd/certs.d/localhost:${REGISTRY_PORT}"
  printf '[host."http://%s:5000"]\n' "${REGISTRY_NAME}" | docker exec -i "${node}" cp /dev/stdin "/etc/containerd/certs.d/localhost:${REGISTRY_PORT}/hosts.toml"
done
if [[ "$(docker inspect --format '{{json .NetworkSettings.Networks.kind}}' "${REGISTRY_NAME}")" == "null" ]]; then
  docker network connect kind "${REGISTRY_NAME}"
fi

echo "==> Images ${REGISTRY}/*:${TAG} (linux/${ARCH})"
make copy-manifests
for image in "${IMAGES[@]}"; do
  make "docker-build-${image}" "docker-push-${image}" DOCKER_REGISTRY="${REGISTRY}" DOCKER_TAG_VERSION="${TAG}" DOCKER_BUILD_ARCH="${ARCH}"
done
docker tag "${DE_IMAGE}" "${REGISTRY}/deployment-engine:${TAG}"
docker push "${REGISTRY}/deployment-engine:${TAG}"

echo "==> GCP fake"
# The fake is built in both modes, so switching modes needs no rebuild.
GOOS=linux GOARCH="${ARCH}" CGO_ENABLED=0 go build -o deploy/gcp-fake/gcp-fake ./cmd/gcp-fake
docker build --platform "linux/${ARCH}" -t "${REGISTRY}/gcp-fake:${TAG}" deploy/gcp-fake
docker push "${REGISTRY}/gcp-fake:${TAG}"

echo "==> rad CLI"
go build -o "${REPO_ROOT}/dist/gcp-demo/rad" ./cmd/rad
readonly RAD="${REPO_ROOT}/dist/gcp-demo/rad"

echo "==> Install Radius"
kubectl --context "${CONTEXT}" create namespace radius-system --dry-run=client -o yaml | kubectl --context "${CONTEXT}" apply -f -
gcp_values=()
if [[ "${GCP_MODE}" == "fake" ]]; then
  sed "s#image: gcp-fake:dev#image: ${REGISTRY}/gcp-fake:${TAG}#" deploy/gcp-fake/gcp-fake.yaml | kubectl --context "${CONTEXT}" apply -f -
  gcp_values=(--set ucp.gcp.endpoint="http://gcp-fake.radius-system:8080" --set ucp.gcp.staticToken="${FAKE_TOKEN}")
else
  kubectl --context "${CONTEXT}" delete --ignore-not-found -f deploy/gcp-fake/gcp-fake.yaml
  gcp_values=(--set global.gcp.workloadIdentity.enabled=true --set-string global.gcp.workloadIdentity.projectNumber="${GCP_PROJECT_NUMBER}")
fi
reinstall=()
if helm --kube-context "${CONTEXT}" status radius -n radius-system > /dev/null 2>&1; then
  reinstall=(--reinstall)
fi
"${RAD}" install kubernetes --context "${CONTEXT}" --chart deploy/Chart/ "${reinstall[@]}" \
  --set global.imageRegistry="${REGISTRY}" \
  --set global.imageTag="${TAG}" \
  --set de.image="${REGISTRY}/deployment-engine" \
  --set de.tag="${TAG}" \
  --set dashboard.enabled=false \
  "${gcp_values[@]}"
kubectl --context "${CONTEXT}" rollout status deployment -n radius-system --timeout 300s
kubectl --context "${CONTEXT}" get pods -n radius-system

if [[ "${GCP_MODE}" == "real" ]]; then
  echo "==> One-time GCP setup: pool, provider with this cluster's keys, and grants (re-run after the cluster is recreated)"
  setup_args=(--project "${GCP_PROJECT}" --project-number "${GCP_PROJECT_NUMBER}" --bucket-prefix "${BUCKET_PREFIX}" --context "${CONTEXT}")
  for namespace in ${GCP_NAMESPACES}; do
    setup_args+=(--namespace "${namespace}")
  done
  if [[ -n "${GCP_SETUP_DRY_RUN}" ]]; then
    setup_args+=(--dry-run)
  fi
  "${CONTRIB_DIR}/recipe-packs/gcp-kubernetes/setup/gcp-setup.sh" "${setup_args[@]}"
fi

echo "==> Done. Use ${RAD} with kubectl context ${CONTEXT}, then run hack/gcp-demo/demo.sh."
