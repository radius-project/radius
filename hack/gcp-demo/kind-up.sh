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
# Radius with UCP's GCP plane pointed at the fake. Nothing calls Google. See README.md.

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
GOOS=linux GOARCH="${ARCH}" CGO_ENABLED=0 go build -o deploy/gcp-fake/gcp-fake ./cmd/gcp-fake
docker build --platform "linux/${ARCH}" -t "${REGISTRY}/gcp-fake:${TAG}" deploy/gcp-fake
docker push "${REGISTRY}/gcp-fake:${TAG}"

echo "==> rad CLI"
go build -o "${REPO_ROOT}/dist/gcp-demo/rad" ./cmd/rad
readonly RAD="${REPO_ROOT}/dist/gcp-demo/rad"

echo "==> Install Radius"
kubectl --context "${CONTEXT}" create namespace radius-system --dry-run=client -o yaml | kubectl --context "${CONTEXT}" apply -f -
sed "s#image: gcp-fake:dev#image: ${REGISTRY}/gcp-fake:${TAG}#" deploy/gcp-fake/gcp-fake.yaml | kubectl --context "${CONTEXT}" apply -f -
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
  --set ucp.gcp.endpoint="http://gcp-fake.radius-system:8080" \
  --set ucp.gcp.staticToken="${FAKE_TOKEN}"
kubectl --context "${CONTEXT}" rollout status deployment -n radius-system --timeout 300s
kubectl --context "${CONTEXT}" get pods -n radius-system

echo "==> Done. Use ${RAD} with kubectl context ${CONTEXT}, then run hack/gcp-demo/demo.sh."
