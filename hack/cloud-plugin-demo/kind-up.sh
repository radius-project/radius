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

# Creates a kind cluster with a local registry, builds Radius from this checkout, installs it with no cloud provider,
# then installs the STACKIT and GCP providers with rad cloud install, each against its fake. Nothing calls a cloud.
# See README.md.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly REPO_ROOT
readonly CLUSTER="${CLUSTER:-cloud-plugin}"
readonly REGISTRY_NAME="${REGISTRY_NAME:-${CLUSTER}-registry}"
readonly REGISTRY_PORT="${REGISTRY_PORT:-5012}"
readonly REGISTRY="localhost:${REGISTRY_PORT}/radius"
readonly TAG="${TAG:-cp-dev}"
readonly DE_IMAGE="${DE_IMAGE:-localhost/deployment-engine:gcp-dev}"
read -r -a IMAGES <<< "${IMAGES:-ucpd applications-rp dynamic-rp controller pre-upgrade bicep}"
readonly IMAGES
readonly CONTEXT="kind-${CLUSTER}"
readonly STACKIT_DIR="${STACKIT_DIR:-${REPO_ROOT}/../radius-cloud-stackit}"
readonly GCP_DIR="${GCP_DIR:-${REPO_ROOT}/../radius-cloud-gcp}"
readonly SKIP_RADIUS_IMAGES="${SKIP_RADIUS_IMAGES:-}"
ARCH="$(docker info --format '{{.Architecture}}')"
case "${ARCH}" in
  aarch64 | arm64) ARCH=arm64 ;;
  x86_64 | amd64) ARCH=amd64 ;;
  *) echo "unsupported Docker architecture ${ARCH}" >&2; exit 1 ;;
esac
readonly ARCH
readonly RAD="${REPO_ROOT}/dist/cloud-plugin/rad"

for dir in "${STACKIT_DIR}" "${GCP_DIR}"; do
  if [[ ! -f "${dir}/cloud.yaml" ]]; then
    echo "${dir} has no cloud.yaml; set STACKIT_DIR and GCP_DIR to the provider repositories" >&2
    exit 1
  fi
done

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

if [[ -z "${SKIP_RADIUS_IMAGES}" ]]; then
  echo "==> Radius images ${REGISTRY}/*:${TAG} (linux/${ARCH})"
  make copy-manifests
  for image in "${IMAGES[@]}"; do
    make "docker-build-${image}" "docker-push-${image}" DOCKER_REGISTRY="${REGISTRY}" DOCKER_TAG_VERSION="${TAG}" DOCKER_BUILD_ARCH="${ARCH}"
  done
  docker tag "${DE_IMAGE}" "${REGISTRY}/deployment-engine:${TAG}"
  docker push "${REGISTRY}/deployment-engine:${TAG}"
  # Some of the chart's images are IfNotPresent, so drop the node's copies of the ones rebuilt.
  for node in $(kind get nodes --name "${CLUSTER}"); do
    for image in "${IMAGES[@]}"; do
      docker exec "${node}" crictl rmi "${REGISTRY}/${image}:${TAG}" > /dev/null 2>&1 || true
    done
  done
  if kubectl --context "${CONTEXT}" get deployment -n radius-system ucp > /dev/null 2>&1; then
    kubectl --context "${CONTEXT}" rollout restart deployment -n radius-system ucp applications-rp dynamic-rp controller
  fi
fi

echo "==> rad CLI"
go build -o "${RAD}" ./cmd/rad

echo "==> Install Radius, with no cloud provider"
reinstall=()
if helm --kube-context "${CONTEXT}" status radius -n radius-system > /dev/null 2>&1; then
  reinstall=(--reinstall)
fi
"${RAD}" install kubernetes --context "${CONTEXT}" --chart deploy/Chart/ "${reinstall[@]}" \
  --set global.imageRegistry="${REGISTRY}" \
  --set global.imageTag="${TAG}" \
  --set de.image="${REGISTRY}/deployment-engine" \
  --set de.tag="${TAG}" \
  --set dashboard.enabled=false
for deployment in ucp applications-rp dynamic-rp controller bicep-de; do
  kubectl --context "${CONTEXT}" rollout status deployment -n radius-system "${deployment}" --timeout 300s
done

echo "==> STACKIT: the provider's image, its fake, and rad cloud install"
make -C "${STACKIT_DIR}" push ARCH="${ARCH}" IMAGE="${REGISTRY}/stackit-provider:${TAG}"
sed "s#image: IMAGE#image: ${REGISTRY}/stackit-provider:${TAG}#" "${STACKIT_DIR}/deploy/fake.yaml" | kubectl --context "${CONTEXT}" apply -f -
kubectl --context "${CONTEXT}" rollout status deployment -n radius-system stackit-fake --timeout 120s
"${RAD}" cloud install "${STACKIT_DIR}" --context "${CONTEXT}" --image "${REGISTRY}/stackit-provider:${TAG}" \
  --env RADIUS_CLOUD_ENDPOINT=http://stackit-fake.radius-system:8080 \
  --env RADIUS_CLOUD_TOKEN_URL=http://stackit-fake.radius-system:8080/token

echo "==> GCP: the provider's image, the GCP fake, and rad cloud install"
make -C "${GCP_DIR}" push ARCH="${ARCH}" IMAGE="${REGISTRY}/gcp-provider:${TAG}"
GOOS=linux GOARCH="${ARCH}" CGO_ENABLED=0 go build -o deploy/gcp-fake/gcp-fake ./cmd/gcp-fake
docker build --platform "linux/${ARCH}" -t "${REGISTRY}/gcp-fake:${TAG}" deploy/gcp-fake
docker push "${REGISTRY}/gcp-fake:${TAG}"
sed "s#image: gcp-fake:dev#image: ${REGISTRY}/gcp-fake:${TAG}#" deploy/gcp-fake/gcp-fake.yaml | kubectl --context "${CONTEXT}" apply -f -
kubectl --context "${CONTEXT}" rollout status deployment -n radius-system gcp-fake --timeout 120s
"${RAD}" cloud install "${GCP_DIR}" --context "${CONTEXT}" --image "${REGISTRY}/gcp-provider:${TAG}" \
  --env RADIUS_CLOUD_ENDPOINT=http://gcp-fake.radius-system:8080 \
  --env RADIUS_CLOUD_STATIC_TOKEN=fake-token

kubectl --context "${CONTEXT}" get pods -n radius-system
echo "==> Done. Run hack/cloud-plugin-demo/demo.sh."
