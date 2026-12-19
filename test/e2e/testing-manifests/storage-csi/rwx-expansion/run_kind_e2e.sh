#!/usr/bin/env bash
# Copyright The Kubernetes Authors.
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

# Runs the ReadWriteMany volume expansion e2e tests
# ([Feature:RWXVolumeExpansion]) on a dedicated kind cluster whose two
# workers mount the same host directory at /var/local/rwx-e2e.
#
# Must be run from the root of a Kubernetes checkout:
#
#   test/e2e/testing-manifests/storage-csi/rwx-expansion/run_kind_e2e.sh
#
# Every run uses its own cluster name, kubeconfig and backing directory and
# deletes them on exit. Existing clusters and ~/.kube/config are not touched.
#
# Settings:
# KIND_NODE_IMAGE:        Use this node image instead of building one from the
#                         working tree, e.g. an unpatched baseline. The e2e
#                         binaries are still built from the working tree.
#                         Building a node image needs docker buildx.
# RWX_E2E_RAW_BLOCK:      "false" (default) runs the filesystem tests, "true"
#                         adds the raw block test, "only" runs just the raw
#                         block test. Raw block needs loop devices.
# KUBELET_SYNC_FREQUENCY: Kubelet pod sync period (default 10s). Kubelet
#                         re-reads PV and PVC sizes once per period, so this
#                         bounds how quickly nodes react and how long the
#                         tests watch for repeated calls. Set to "" for the
#                         kubelet default.
# SKIP_E2E_BUILD:         "true" reuses kubectl, e2e.test and ginkgo from
#                         _output, e.g. for a second run against a baseline.
# FOCUS, SKIP:            Ginkgo regular expressions. FOCUS defaults to the
#                         tests selected by RWX_E2E_RAW_BLOCK.
# RUN_ID:                 Suffix for the cluster, node image and directories.
# ARTIFACTS:              Results directory (default _artifacts/rwx-e2e-$RUN_ID).
# KEEP_CLUSTER:           "true" keeps the cluster, kubeconfig and backing
#                         directory for debugging. Delete them with the
#                         commands printed at exit.
# KIND_EXPERIMENTAL_PROVIDER: Honored like kind does (docker or podman).

set -o errexit -o nounset -o pipefail

readonly BACKING_MOUNT=/var/local/rwx-e2e
readonly NODE_LABEL=storage.e2e.kubernetes.io/rwx-shared-backing

RUN_ID=${RUN_ID:-$(date +%Y%m%d%H%M%S)-$$}
CLUSTER_NAME=rwx-e2e-${RUN_ID}
ARTIFACTS=${ARTIFACTS:-${PWD}/_artifacts/rwx-e2e-${RUN_ID}}
RWX_E2E_RAW_BLOCK=${RWX_E2E_RAW_BLOCK:-false}
KUBELET_SYNC_FREQUENCY=${KUBELET_SYNC_FREQUENCY-10s}
CONTAINER_RUNTIME=${KIND_EXPERIMENTAL_PROVIDER:-docker}
BUILT_NODE_IMAGE=""
CLUSTER_CREATED=false
CLEANED_UP=false
GINKGO_PID=""

log() {
  echo "+++ [rwx-e2e] $*" >&2
}

node_exec() {
  local node=$1
  shift
  "${CONTAINER_RUNTIME}" exec "${node}" "$@"
}

collect_artifacts() {
  log "collecting artifacts in ${ARTIFACTS}"
  local state="${ARTIFACTS}/cluster-state"
  mkdir -p "${state}"
  for resource in pv pvc storageclass csidriver csinode volumeattachments nodes; do
    kubectl get "${resource}" --all-namespaces -o yaml >"${state}/${resource}.yaml" 2>&1 || true
  done
  kubectl get events --all-namespaces --sort-by=.lastTimestamp >"${state}/events.txt" 2>&1 || true
  kubectl get pods --all-namespaces -o wide >"${state}/pods.txt" 2>&1 || true
  # Per-node kubelet and container logs.
  kind export logs "${ARTIFACTS}/kind-logs" --name "${CLUSTER_NAME}" || true
}

cleanup() {
  if [[ "${CLEANED_UP}" == true ]]; then
    return
  fi
  CLEANED_UP=true
  if [[ "${CLUSTER_CREATED}" == true ]]; then
    collect_artifacts
    if [[ "${KEEP_CLUSTER:-false}" == true ]]; then
      log "keeping cluster ${CLUSTER_NAME}; clean up with:"
      log "  kind delete cluster --name ${CLUSTER_NAME} --kubeconfig ${KUBECONFIG} && rm -rf ${RUN_DIR}"
      return
    fi
    # Files in the backing directory may belong to root on the host.
    node_exec "${CLUSTER_NAME}-worker" sh -c "rm -rf ${BACKING_MOUNT:?}/* ${BACKING_MOUNT:?}/.[!.]*" || true
    kind delete cluster --name "${CLUSTER_NAME}" --kubeconfig "${KUBECONFIG}" || true
  fi
  if [[ -n "${BUILT_NODE_IMAGE}" && "${KEEP_NODE_IMAGE:-false}" != true ]]; then
    "${CONTAINER_RUNTIME}" rmi "${BUILT_NODE_IMAGE}" >/dev/null || true
  fi
  if [[ -n "${RUN_DIR:-}" && "${KEEP_CLUSTER:-false}" != true ]]; then
    rm -rf "${RUN_DIR:?}"
  fi
}

# shellcheck disable=SC2317 # invoked via trap
signal_handler() {
  if [[ -n "${GINKGO_PID}" ]]; then
    kill -TERM "${GINKGO_PID}" || true
  fi
  cleanup
  exit 130
}

build() {
  if [[ -n "${KIND_NODE_IMAGE:-}" ]]; then
    log "using prebuilt node image ${KIND_NODE_IMAGE}"
  else
    BUILT_NODE_IMAGE=kindest/node:rwx-e2e-${RUN_ID}
    KIND_NODE_IMAGE=${BUILT_NODE_IMAGE}
    log "building node image ${KIND_NODE_IMAGE} from ${PWD}, including uncommitted changes"
    kind build node-image "${PWD}" --image "${KIND_NODE_IMAGE}"
  fi

  if [[ "${SKIP_E2E_BUILD:-false}" != true ]]; then
    make all WHAT="cmd/kubectl test/e2e/e2e.test vendor/github.com/onsi/ginkgo/v2/ginkgo"
  fi
  export PATH="${PWD}/_output/bin:${PATH}"
}

create_cluster() {
  # Kubelet logs the sizes it compares for node expansion at level 5.
  local log_level=${KIND_CLUSTER_LOG_LEVEL:-5}
  local kubelet_config=""
  if [[ -n "${KUBELET_SYNC_FREQUENCY}" ]]; then
    kubelet_config="
- |
  kind: KubeletConfiguration
  apiVersion: kubelet.config.k8s.io/v1beta1
  syncFrequency: ${KUBELET_SYNC_FREQUENCY}"
  fi

  # Both workers get the same absolute host path; see verify_shared_backing.
  # kind applies only the kubeadm patches matching the API version it uses.
  cat <<EOF >"${ARTIFACTS}/kind-config.yaml"
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
- role: control-plane
- role: worker
  extraMounts:
  - hostPath: ${BACKING_DIR}
    containerPath: ${BACKING_MOUNT}
- role: worker
  extraMounts:
  - hostPath: ${BACKING_DIR}
    containerPath: ${BACKING_MOUNT}
kubeadmConfigPatches:
- |
  kind: InitConfiguration
  apiVersion: kubeadm.k8s.io/v1beta4
  nodeRegistration:
    kubeletExtraArgs:
      - name: "v"
        value: "${log_level}"
  ---
  kind: JoinConfiguration
  apiVersion: kubeadm.k8s.io/v1beta4
  nodeRegistration:
    kubeletExtraArgs:
      - name: "v"
        value: "${log_level}"
- |
  kind: InitConfiguration
  apiVersion: kubeadm.k8s.io/v1beta3
  nodeRegistration:
    kubeletExtraArgs:
      "v": "${log_level}"
  ---
  kind: JoinConfiguration
  apiVersion: kubeadm.k8s.io/v1beta3
  nodeRegistration:
    kubeletExtraArgs:
      "v": "${log_level}"${kubelet_config}
EOF

  CLUSTER_CREATED=true
  kind create cluster \
    --name "${CLUSTER_NAME}" \
    --image "${KIND_NODE_IMAGE}" \
    --kubeconfig "${KUBECONFIG}" \
    --retain \
    --wait 2m \
    --config "${ARTIFACTS}/kind-config.yaml"
  kubectl version
}

# Two directories with the same path are not necessarily shared, so verify
# through the nodes before installing anything.
verify_shared_backing() {
  local node_a=${CLUSTER_NAME}-worker node_b=${CLUSTER_NAME}-worker2
  local marker
  marker="${RUN_ID}-$(od -An -N8 -tx8 /dev/urandom | tr -d ' ')"
  node_exec "${node_a}" sh -c "echo ${marker} >${BACKING_MOUNT}/.runner-marker"
  local seen
  seen=$(node_exec "${node_b}" cat "${BACKING_MOUNT}/.runner-marker")
  node_exec "${node_b}" rm -f "${BACKING_MOUNT}/.runner-marker"
  if [[ "${seen}" != "${marker}" ]]; then
    log "workers do not share ${BACKING_MOUNT}: wrote '${marker}' on ${node_a}, read '${seen}' on ${node_b}"
    log "on macOS, ${BACKING_DIR} must be shared with the container runtime VM"
    return 1
  fi
  log "workers share ${BACKING_MOUNT} (${BACKING_DIR})"
  kubectl label node "${node_a}" "${node_b}" "${NODE_LABEL}=true"
}

# The nodes' /dev is populated once when a kind node starts, so loop device
# nodes that the kernel creates later are missing inside the nodes.
prepare_loop_devices() {
  local node
  for node in "${CLUSTER_NAME}-worker" "${CLUSTER_NAME}-worker2"; do
    # shellcheck disable=SC2016 # expanded inside the node
    node_exec "${node}" sh -c 'for i in $(seq 0 63); do [ -b /dev/loop$i ] || mknod /dev/loop$i b 7 $i; done; losetup -f' ||
      { log "node ${node} cannot use loop devices, which the raw block test requires"; return 1; }
  done
}

run_tests() {
  local focus
  case "${RWX_E2E_RAW_BLOCK}" in
    false) focus='\[Feature:RWXVolumeExpansion\]' ;;
    true) focus='\[Feature:RWXVolumeExpansion(RawBlock)?\]' ;;
    only) focus='\[Feature:RWXVolumeExpansionRawBlock\]' ;;
    *) log "RWX_E2E_RAW_BLOCK must be false, true or only, got '${RWX_E2E_RAW_BLOCK}'"; return 1 ;;
  esac
  FOCUS=${FOCUS:-${focus}}

  # Skips provider setup in the e2e framework.
  export KUBERNETES_CONFORMANCE_TEST=y
  # Serial on purpose: the tests pause and restart kubelets.
  ./hack/ginkgo-e2e.sh \
    --provider=skeleton --num-nodes=2 \
    "--ginkgo.focus=${FOCUS}" "--ginkgo.skip=${SKIP:-}" \
    "--report-dir=${ARTIFACTS}" --disable-log-dump=true \
    --delete-namespace-on-failure=false &
  GINKGO_PID=$!
  wait "${GINKGO_PID}"
}

main() {
  if [[ ! -x hack/ginkgo-e2e.sh ]]; then
    log "run this script from the root of a Kubernetes checkout"
    return 1
  fi
  mkdir -p "${ARTIFACTS}"
  ARTIFACTS=$(cd "${ARTIFACTS}" && pwd -P)
  export ARTIFACTS

  # The backing directory must be visible to the container runtime. On macOS
  # $TMPDIR is under /var/folders, which Docker Desktop and podman machine share.
  RUN_DIR=$(mktemp -d "${TMPDIR:-/tmp}/rwx-e2e-${RUN_ID}.XXXXXX")
  RUN_DIR=$(cd "${RUN_DIR}" && pwd -P)
  BACKING_DIR=${RUN_DIR}/backing
  mkdir -p "${BACKING_DIR}"
  export KUBECONFIG=${RUN_DIR}/kubeconfig
  log "cluster ${CLUSTER_NAME}, KUBECONFIG=${KUBECONFIG}, backing directory ${BACKING_DIR}, artifacts ${ARTIFACTS}"

  trap cleanup EXIT
  trap signal_handler INT TERM

  kind version
  build
  create_cluster
  verify_shared_backing
  if [[ "${RWX_E2E_RAW_BLOCK}" != false ]]; then
    prepare_loop_devices
  fi
  run_tests
}

main "$@"
