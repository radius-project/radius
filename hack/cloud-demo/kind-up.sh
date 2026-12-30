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

# Creates a kind cluster with a local registry, builds Radius and the plugin base image from this checkout, starts the
# demo fake with the GCP plugin's tests, and installs Radius. It installs no plugin: demo.sh publishes the GCP plugin
# and installs it with rad cloud install. Nothing calls GCP. See README.md.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly REPO_ROOT
readonly CLUSTER="${CLUSTER:-cloud-demo}"
readonly REGISTRY_NAME="${REGISTRY_NAME:-${CLUSTER}-registry}"
readonly REGISTRY_PORT="${REGISTRY_PORT:-5013}"
readonly REGISTRY="localhost:${REGISTRY_PORT}/radius"
readonly TAG="${TAG:-cloud-dev}"
readonly DE_IMAGE="${DE_IMAGE:-localhost/deployment-engine:gcp-dev}"
read -r -a IMAGES <<< "${IMAGES:-ucpd applications-rp dynamic-rp controller pre-upgrade bicep plugin}"
readonly IMAGES
readonly CONTEXT="kind-${CLUSTER}"
readonly GCP_DIR="${GCP_DIR:-${REPO_ROOT}/../plugin-gcp}"
# More plugins' repos whose tests the fake serves, and whose plugins get a static token, separated by spaces.
read -r -a EXTRA_PLUGINS <<< "${EXTRA_PLUGINS:-}"
readonly EXTRA_PLUGINS
readonly SKIP_RADIUS_IMAGES="${SKIP_RADIUS_IMAGES:-}"
readonly BUILD="${REPO_ROOT}/dist/cloud-demo"
ARCH="$(docker info --format '{{.Architecture}}')"
case "${ARCH}" in
  aarch64 | arm64) ARCH=arm64 ;;
  x86_64 | amd64) ARCH=amd64 ;;
  *) echo "unsupported Docker architecture ${ARCH}" >&2; exit 1 ;;
esac
readonly ARCH

if [[ ! -f "${GCP_DIR}/cloud.yaml" ]]; then
  echo "${GCP_DIR} has no cloud.yaml; set GCP_DIR to the GCP plugin's repo, plugin-gcp" >&2
  exit 1
fi

cd "${REPO_ROOT}"
mkdir -p "${BUILD}"

echo "==> Local registry ${REGISTRY_NAME} on port ${REGISTRY_PORT}"
if [[ "$(docker ps --all --filter "name=^${REGISTRY_NAME}$" --format '{{.Names}}')" != "${REGISTRY_NAME}" ]]; then
  docker run --detach --restart=always --publish "127.0.0.1:${REGISTRY_PORT}:5000" --name "${REGISTRY_NAME}" registry:3.1.3
elif [[ "$(docker inspect --format '{{.State.Running}}' "${REGISTRY_NAME}")" != "true" ]]; then
  docker start "${REGISTRY_NAME}"
fi

echo "==> kind cluster ${CLUSTER}"
if ! kind get clusters | grep -x "${CLUSTER}" > /dev/null; then
  kind create cluster --name "${CLUSTER}" --wait 120s --config - <<KIND
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
containerdConfigPatches:
  - |-
    [plugins."io.containerd.grpc.v1.cri".registry]
      config_path = "/etc/containerd/certs.d"
KIND
fi
for node in $(kind get nodes --name "${CLUSTER}"); do
  for host in "localhost:${REGISTRY_PORT}" "${REGISTRY_NAME}:5000"; do
    docker exec "${node}" mkdir -p "/etc/containerd/certs.d/${host}"
    printf '[host."http://%s:5000"]\n' "${REGISTRY_NAME}" | docker exec -i "${node}" cp /dev/stdin "/etc/containerd/certs.d/${host}/hosts.toml"
  done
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
fi

echo "==> The demo fake, serving the examples in ${GCP_DIR}/tests"
rm -rf "${BUILD}/fake"
mkdir -p "${BUILD}/fake"
GOOS=linux GOARCH="${ARCH}" CGO_ENABLED=0 go build -o "${BUILD}/fake/cloud-fake" ./hack/cloud-demo/fake
cp hack/cloud-demo/fake/Dockerfile "${BUILD}/fake/"
cp -R "${GCP_DIR}/tests" "${BUILD}/fake/tests"
tokens=(--set ucp.pluginStaticTokens.gcp=fake-token)
for dir in "${EXTRA_PLUGINS[@]}"; do
  name="$(sed -n 's/^name: *//p' "${dir}/cloud.yaml")"
  cp "${dir}"/tests/*.yaml "${BUILD}/fake/tests/"
  tokens+=(--set "ucp.pluginStaticTokens.${name}=fake-token")
done
docker build --platform "linux/${ARCH}" -t "${REGISTRY}/cloud-fake:${TAG}" "${BUILD}/fake"
docker push "${REGISTRY}/cloud-fake:${TAG}"
kubectl --context "${CONTEXT}" create namespace radius-system --dry-run=client -o yaml | kubectl --context "${CONTEXT}" apply -f -
sed "s#image: IMAGE#image: ${REGISTRY}/cloud-fake:${TAG}#" hack/cloud-demo/fake/fake.yaml | kubectl --context "${CONTEXT}" apply -f -
kubectl --context "${CONTEXT}" rollout restart deployment -n radius-system cloud-fake
kubectl --context "${CONTEXT}" rollout status deployment -n radius-system cloud-fake --timeout 120s

echo "==> rad CLI"
go build -o "${BUILD}/rad" ./cmd/rad

echo "==> Install Radius, with a static token for each plugin, whose calls go to the fake"
reinstall=()
if helm --kube-context "${CONTEXT}" status radius -n radius-system > /dev/null 2>&1; then
  reinstall=(--reinstall)
fi
"${BUILD}/rad" install kubernetes --context "${CONTEXT}" --chart deploy/Chart/ "${reinstall[@]}" \
  --set global.imageRegistry="${REGISTRY}" \
  --set global.imageTag="${TAG}" \
  --set de.image="${REGISTRY}/deployment-engine" \
  --set de.tag="${TAG}" \
  --set dashboard.enabled=false \
  "${tokens[@]}"
if [[ -z "${SKIP_RADIUS_IMAGES}" && ${#reinstall[@]} -gt 0 ]]; then
  kubectl --context "${CONTEXT}" rollout restart deployment -n radius-system ucp applications-rp dynamic-rp controller bicep-de
fi
for deployment in ucp applications-rp dynamic-rp controller bicep-de; do
  kubectl --context "${CONTEXT}" rollout status deployment -n radius-system "${deployment}" --timeout 300s
done
kubectl --context "${CONTEXT}" get pods -n radius-system
echo "==> Done. Run hack/cloud-demo/demo.sh."
