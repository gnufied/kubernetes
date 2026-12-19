# Plan: test ReadWriteMany volume expansion on kind

Build an opt-in end-to-end suite for [OCPBUGS-151303](https://redhat.atlassian.net/browse/OCPBUGS-151303).
Two kind workers publish the same CSI volume from a shared host directory, but each
worker has its own kubelet, CSI node service, and actual state of the world (ASOW).
The suite should detect both failure modes: a node that keeps calling `NodeExpandVolume`
after success, and a node that skips its first required call because another node
already updated the shared PVC.

## 1. Run a dedicated cluster from the checkout

Proposed entry point, run from the repository root once implemented:

```sh
test/e2e/testing-manifests/storage-csi/rwx-expansion/run_kind_e2e.sh
```

Use the [snapshot metadata e2e runner](test/e2e/testing-manifests/storage-csi/external-snapshot-metadata/run_snapshot_metadata_e2e.sh)
as the model for building a node image from the checkout, building the e2e binaries,
creating a cluster, and invoking `hack/ginkgo-e2e.sh`. The
[volume group snapshot helper](test/e2e/storage/utils/volume_group_snapshot.go)
operates on an already-running cluster; the RWX suite does not need snapshot CRDs
or a snapshot controller.

- Create a run-specific cluster name, kubeconfig, and empty backing directory. Use
  the named cluster and its kubeconfig throughout, leaving existing clusters alone.
- Build the node image from the working tree so the tests exercise uncommitted
  kubelet changes. Accept a prebuilt node image to run the same e2e binary against
  an unpatched baseline.
- Generate a kind configuration with one control plane and two workers. Give
  both workers the **same absolute host path**, as shown below. On macOS, choose
  a backing directory accessible to the container runtime.

```yaml
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
- role: control-plane
- role: worker
  extraMounts:
  - hostPath: /absolute/path/to/run-specific/backing
    containerPath: /var/local/rwx-e2e
- role: worker
  extraMounts:
  - hostPath: /absolute/path/to/run-specific/backing
    containerPath: /var/local/rwx-e2e
```

Before installing CSI, write a unique marker through worker A and read it through
worker B. Fail early if the contents differ: two directories with the same path
are not necessarily shared. Run only the RWX expansion specs, serially. On success
or failure, collect per-node kubelet logs, CSI calls, PV/PVC state, and Ginkgo
results before deleting the run's cluster and backing directory.

## 2. Publish the shared directory through CSI

A plain `hostPath` PV bypasses `NodeExpandVolume`. The existing
[CSI mock setup](test/e2e/storage/drivers/csi.go) starts a combined controller
and node service on one node. Its [publish implementation](test/e2e/storage/drivers/csi-test/mock/service/node.go)
creates a target directory rather than bind-mounting shared data. Add a two-node
fixture alongside that setup; keep the existing single-node default.

| Component | Responsibility |
| --- | --- |
| One CSI controller with external-provisioner and external-resizer | Provision one volume handle and backing subdirectory per PVC. Accept `MULTI_NODE_MULTI_WRITER`, allow expansion, and avoid single-worker PV affinity. Let the real resizer write the PV and PVC in the primary test. |
| CSI node service and registrar on each worker | Register one driver name with distinct node IDs. Bind-mount `/var/local/rwx-e2e/<volume-handle>` onto the kubelet publish target with mount propagation so the pod sees it. Keep kubelet directories, registration sockets, and node-local resize state separate. |
| Test controls and observations | Configure controller capacity rounding and `node_expansion_required`, inject node success or failure, and optionally omit node response capacity. Record node ID, volume handle, requested bytes, and result for each `NodeExpandVolume` call. |

The directory provides real shared data. Capacity is simulated: `df` describes the
host filesystem, not the capacity reported by CSI. Assert data visibility through
the pods, sizes on API objects, and CSI calls on each worker.

## 3. First milestone: reproduce the 103-byte loop

Proposed spec: `test/e2e/storage/csimock/csi_rwx_volume_expansion.go`.

1. Provision a `32Mi` filesystem PVC with `ReadWriteMany` and an expandable
   StorageClass. Pin one pod to each worker and wait for both mounts before resizing.
2. Write a token through A's PVC mount and read it from B; repeat in the other
   direction. Checking the kind nodes alone would not catch a CSI driver that
   accidentally publishes separate directories.
3. Request **67,108,761 bytes** (`64Mi - 103`). Have `ControllerExpandVolume`
   report **67,108,864 bytes** (`64Mi`) and `node_expansion_required=true`.
   Have `NodeExpandVolume` succeed with its optional capacity omitted. Verify
   that PV capacity is 103 bytes above `PVC.status.allocatedResources.storage`.
4. Verify that **each worker** receives a node expansion request for 67,108,761
   bytes. After both succeed and `allocatedResourceStatuses.storage` clears,
   keep both pods mounted and assert that per-node call counts stay stable
   across subsequent reconciles. A cluster-wide count could hide a missed call
   on B or a loop on A.
5. Request a genuinely larger allocation. Both nodes must expand again and then
   stop. This distinguishes convergence from disabling expansion.

**Acceptance:** with the same fixture and spec, the unpatched kubelet fails on
continued successful calls; the patched kubelet converges on both nodes. Produce
the size gap through the controller response, without hand-editing PVC status.

## 4. Additional scenarios

| Scenario | Setup and assertion |
| --- | --- |
| A completes before B observes the resize | With both pods mounted, briefly pause B's kubelet **before** changing the PVC. Let A finish and clear resize status, then resume B without restarting it. B must still expand and converge using its existing ASOW. Bound the pause and always resume in cleanup. Delaying a CSI call already issued by B would be too late to test the precheck. |
| Explicit node resize when `PV > allocation == ASOW` | Exercise `NodeResizePending` and `NodeResizeInProgress`. Use a separate, explicitly seeded status fixture if the pinned resizer cannot produce the states deterministically. Verify the node step is scheduled while pending and retries stop after status clears. |
| Node expansion not required | Return `node_expansion_required=false`; verify the resizer's `volume.kubernetes.io/node-expansion-not-required` annotation and no node expansion calls for that resize. |
| Node-only recovery with a smaller retry | Follow the existing [CSI mock recovery specs](test/e2e/storage/csimock/csi_volume_expansion.go): fail a large node-only target, then request a smaller valid size above the old PVC status capacity. Assert the next operation uses the new allocation rather than the stale larger PV size. |
| Late mount and kubelet restart | Test these separately from the paused-kubelet case. Capture B's mount-time and online calls independently to distinguish mount-time expansion from later catch-up. Restart discards the local resize history that the pause test must preserve. |
| Capacity reporting compatibility | Cover the historical `PVC.status.capacity == allocatedResources < PV capacity` representation. If kubelet starts recording driver-confirmed capacity, also return the rounded size from `NodeExpandVolume` and verify convergence with that representation. |

## 5. Second milestone: raw block

The directory fixture exercises the kubelet size comparison without depending on
loop devices. For the original `volumeMode: Block` path, add a separately gated
test that publishes one sector-aligned backing file as a block device to two pods
using `volumeDevices`. Check the device size **on each worker** before and after
expansion. Require Linux loop-device support in the kind runtime for this test
only. Neither fixture validates Trident's SAN rescan implementation.

Land the runner, two-node filesystem fixture, and failing-baseline/passing-fix
test first. Add the timing and recovery cases against that baseline, then the
raw-block variant.
