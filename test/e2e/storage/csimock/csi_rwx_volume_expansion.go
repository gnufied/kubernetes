/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package csimock

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/kubernetes/test/e2e/feature"
	"k8s.io/kubernetes/test/e2e/framework"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	e2epv "k8s.io/kubernetes/test/e2e/framework/pv"
	"k8s.io/kubernetes/test/e2e/storage/drivers"
	"k8s.io/kubernetes/test/e2e/storage/drivers/csi-test/sharedrwx"
	"k8s.io/kubernetes/test/e2e/storage/testsuites"
	"k8s.io/kubernetes/test/e2e/storage/utils"
	imageutils "k8s.io/kubernetes/test/utils/image"
	admissionapi "k8s.io/pod-security-admission/api"
)

// Sizes for https://redhat.atlassian.net/browse/OCPBUGS-151303: the
// controller rounds a request that is 103 bytes below a MiB boundary up to
// that boundary, so PV capacity ends up above the PVC allocation.
const (
	mib               = 1024 * 1024
	rwxInitialBytes   = 32 * mib
	rwxRoundedBytes   = 64 * mib
	rwxRequestBytes   = rwxRoundedBytes - 103
	rwxLargerRounded  = 96 * mib
	rwxLargerRequest  = rwxLargerRounded - 103
	rwxNodeLimitBytes = 80 * mib

	rwxMountPath  = "/mnt/volume"
	rwxDevicePath = "/dev/rwx-block"

	// Kubelet re-reads the PV and PVC of mounted volumes once per pod sync.
	// Call counts must stay unchanged for several syncs to count as stable.
	rwxMinStableWindow = 45 * time.Second
	rwxMaxKubeletPause = 2 * time.Minute
)

var _ = utils.SIGDescribe("CSI Mock ReadWriteMany volume expansion", feature.RWXVolumeExpansion, framework.WithSerial(), func() {
	f := framework.NewDefaultFramework("csi-rwx-expansion")
	f.NamespacePodSecurityLevel = admissionapi.LevelPrivileged

	roundingDriver := func(nodeReportsCapacity bool) drivers.SharedRWXCSIDriverOpts {
		return drivers.SharedRWXCSIDriverOpts{Settings: sharedrwx.Settings{
			CapacityRoundingBytes: mib,
			NodeExpansionRequired: true,
			NodeReportsCapacity:   nodeReportsCapacity,
		}}
	}

	for _, nodeReportsCapacity := range []bool{false, true} {
		name := "should expand on every node and converge when the controller rounds capacity up"
		if nodeReportsCapacity {
			name += " and NodeExpandVolume reports the rounded capacity"
		}
		ginkgo.It(name, func(ctx context.Context) {
			t := newRWXExpansionTest(ctx, f, roundingDriver(nodeReportsCapacity), v1.PersistentVolumeFilesystem)
			t.createClaim(ctx)
			t.startPods(ctx, t.driver.Nodes...)
			t.checkSharedData(ctx)

			pvc := t.expandOnAllNodes(ctx, rwxRequestBytes, rwxRoundedBytes)
			capacity := pvc.Status.Capacity[v1.ResourceStorage]
			if nodeReportsCapacity {
				// Kubelet may record either the allocation or the
				// driver-confirmed size; both must converge.
				gomega.Expect(capacity.Value()).To(gomega.BeElementOf(int64(rwxRequestBytes), int64(rwxRoundedBytes)), "PVC status capacity")
			} else {
				gomega.Expect(capacity.Value()).To(gomega.Equal(int64(rwxRequestBytes)), "PVC status capacity must equal the allocation, below the PV capacity")
			}

			ginkgo.By("expanding to a genuinely larger size")
			t.expandOnAllNodes(ctx, rwxLargerRequest, rwxLargerRounded)
			t.checkSharedData(ctx)
		})
	}

	ginkgo.It("should expand on a node that observes the resize after another node finished it", func(ctx context.Context) {
		t := newRWXExpansionTest(ctx, f, roundingDriver(false), v1.PersistentVolumeFilesystem)
		nodeA, nodeB := t.driver.Nodes[0], t.driver.Nodes[1]
		t.createClaim(ctx)
		t.startPods(ctx, nodeA, nodeB)
		t.checkSharedData(ctx)

		// Pausing before the PVC changes keeps node B from seeing any
		// intermediate resize status. Delaying B's CSI call instead would
		// be too late to exercise kubelet's precheck.
		pause := t.driver.PauseKubelet(ctx, nodeB, rwxMaxKubeletPause)
		since := t.driver.LastCallSeq()
		t.expand(ctx, rwxRequestBytes)
		t.waitForPVCapacity(ctx, rwxRoundedBytes)
		// Kubelet re-reads the PV on its next pod sync; an update makes A sync now.
		t.syncPod(ctx, nodeA)
		t.waitForNodeExpansion(ctx, nodeA, rwxRequestBytes, since)
		t.waitForResizeFinished(ctx, rwxRequestBytes)
		gomega.Expect(t.nodeExpandCalls(nodeB, since)).To(gomega.BeEmpty(), "node %s must not expand while its kubelet is paused", nodeB)

		pause.Resume(ctx)
		t.waitForNodeExpansion(ctx, nodeB, rwxRequestBytes, since)
		t.waitForStableNodeExpansion(ctx, since)
		t.checkSharedData(ctx)
	})

	ginkgo.It("should run node expansion while the resize is pending or in progress on the node and stop once it finished", func(ctx context.Context) {
		t := newRWXExpansionTest(ctx, f, roundingDriver(false), v1.PersistentVolumeFilesystem)
		t.createClaim(ctx)
		t.startPods(ctx, t.driver.Nodes...)
		t.expandOnAllNodes(ctx, rwxRequestBytes, rwxRoundedBytes)

		// Now PV capacity > allocation == size in kubelet's actual state on
		// both nodes. The external-resizer only produces node resize states
		// transiently, so they are seeded here.
		for _, resizeStatus := range []v1.ClaimResourceStatus{v1.PersistentVolumeClaimNodeResizePending, v1.PersistentVolumeClaimNodeResizeInProgress} {
			ginkgo.By(fmt.Sprintf("seeding resize status %s", resizeStatus))
			since := t.driver.LastCallSeq()
			t.setResizeStatus(ctx, resizeStatus)
			t.syncPods(ctx)
			gomega.Eventually(ctx, func() []sharedrwx.Call {
				return t.successfulNodeExpansions("", rwxRequestBytes, since)
			}).WithTimeout(csiResizeWaitPeriod).WithPolling(resizePollInterval).ShouldNot(gomega.BeEmpty(),
				"some node must expand while the resize status is %s", resizeStatus)
			t.waitForResizeFinished(ctx, rwxRequestBytes)
			t.waitForStableNodeExpansion(ctx, since)
		}
	})

	ginkgo.It("should not call NodeExpandVolume when the controller does not require node expansion", func(ctx context.Context) {
		opts := roundingDriver(false)
		opts.Settings.NodeExpansionRequired = false
		t := newRWXExpansionTest(ctx, f, opts, v1.PersistentVolumeFilesystem)
		t.createClaim(ctx)
		t.startPods(ctx, t.driver.Nodes...)

		since := t.driver.LastCallSeq()
		t.expand(ctx, rwxRequestBytes)
		t.waitForPVCapacity(ctx, rwxRoundedBytes)
		pvc := t.waitForResizeFinished(ctx, rwxRequestBytes)
		gomega.Expect(pvc.Annotations).To(gomega.HaveKey("volume.kubernetes.io/node-expansion-not-required"))
		t.syncPods(ctx)
		gomega.Consistently(ctx, func() []sharedrwx.Call {
			return t.nodeExpandCalls("", since)
		}).WithTimeout(t.stableWindow).WithPolling(resizePollInterval).Should(gomega.BeEmpty(), "no node may call NodeExpandVolume")
		t.checkSharedData(ctx)
	})

	ginkgo.It("should expand to the new allocation after recovering from a failed node-only expansion", func(ctx context.Context) {
		t := newRWXExpansionTest(ctx, f, drivers.SharedRWXCSIDriverOpts{
			DisableControllerExpansion: true,
			Settings:                   sharedrwx.Settings{NodeExpandFailAboveBytes: rwxNodeLimitBytes},
		}, v1.PersistentVolumeFilesystem)
		t.createClaim(ctx)
		t.startPods(ctx, t.driver.Nodes...)

		ginkgo.By("expanding beyond what the nodes accept")
		t.expand(ctx, 128*mib)
		framework.ExpectNoError(waitForResizeStatus(ctx, t.pvc, f.ClientSet, v1.PersistentVolumeClaimNodeResizeInfeasible))
		since := t.waitForQuietDriver(ctx)

		ginkgo.By("recovering with a smaller size above the old capacity")
		recovered := int64(48 * mib)
		t.expand(ctx, recovered)
		t.waitForResizeFinished(ctx, recovered)
		for _, node := range t.driver.Nodes {
			t.waitForNodeExpansion(ctx, node, recovered, since)
		}
		t.waitForStableNodeExpansion(ctx, since)
		for _, call := range t.nodeExpandCalls("", since) {
			gomega.Expect(call.RequiredBytes).To(gomega.Equal(recovered), "after recovery, node %s requested a stale size: %+v", call.Node, call)
		}
	})

	ginkgo.It("should expand at mount time on a node that mounts the volume after the resize", func(ctx context.Context) {
		t := newRWXExpansionTest(ctx, f, roundingDriver(false), v1.PersistentVolumeFilesystem)
		nodeA, nodeB := t.driver.Nodes[0], t.driver.Nodes[1]
		t.createClaim(ctx)
		t.startPods(ctx, nodeA)

		since := t.driver.LastCallSeq()
		t.expand(ctx, rwxRequestBytes)
		t.waitForPVCapacity(ctx, rwxRoundedBytes)
		t.waitForNodeExpansion(ctx, nodeA, rwxRequestBytes, since)
		t.waitForResizeFinished(ctx, rwxRequestBytes)
		t.waitForStableNodeExpansion(ctx, since)

		ginkgo.By(fmt.Sprintf("mounting the volume on node %s after the resize finished", nodeB))
		sinceMount := t.driver.LastCallSeq()
		t.startPods(ctx, nodeB)
		t.waitForNodeExpansion(ctx, nodeB, rwxRequestBytes, sinceMount)
		t.waitForStableNodeExpansion(ctx, sinceMount)

		atMount, online := t.classifyNodeExpansions(nodeB, sinceMount)
		framework.Logf("node %s: %d NodeExpandVolume calls at mount time, %d online", nodeB, len(atMount), len(online))
		if len(atMount) > 0 {
			gomega.Expect(online).To(gomega.BeEmpty(), "node %s expanded at mount time and must not catch up online again", nodeB)
		}
		t.checkSharedData(ctx)
	})

	ginkgo.It("should converge after a kubelet restart and still expand later resizes", func(ctx context.Context) {
		t := newRWXExpansionTest(ctx, f, roundingDriver(false), v1.PersistentVolumeFilesystem)
		nodeA, nodeB := t.driver.Nodes[0], t.driver.Nodes[1]
		t.createClaim(ctx)
		t.startPods(ctx, nodeA, nodeB)
		t.expandOnAllNodes(ctx, rwxRequestBytes, rwxRoundedBytes)

		// A restart discards kubelet's in-memory resize history, which is why
		// this is tested separately from the paused kubelet. The new kubelet
		// may publish the reconstructed volume again and expand it while
		// doing so, but it must not keep expanding it online.
		since := t.driver.LastCallSeq()
		t.driver.RestartKubelet(ctx, nodeB)
		framework.ExpectNoError(e2epod.WaitForPodNameRunningInNamespace(ctx, f.ClientSet, t.pods[nodeB].Name, f.Namespace.Name))
		t.syncPods(ctx)
		t.waitForStableNodeExpansion(ctx, since)
		gomega.Expect(t.nodeExpandCalls(nodeA, since)).To(gomega.BeEmpty(), "node %s kept running and must not expand again", nodeA)
		atMount, online := t.classifyNodeExpansions(nodeB, since)
		framework.Logf("node %s after kubelet restart: %d NodeExpandVolume calls at mount time, %d online", nodeB, len(atMount), len(online))
		gomega.Expect(online).To(gomega.BeEmpty(), "node %s must not expand the converged volume online after the restart", nodeB)
		t.checkSharedData(ctx)

		ginkgo.By("expanding to a genuinely larger size after the restart")
		t.expandOnAllNodes(ctx, rwxLargerRequest, rwxLargerRounded)
	})
})

var _ = utils.SIGDescribe("CSI Mock ReadWriteMany raw block volume expansion", feature.RWXVolumeExpansionRawBlock, framework.WithSerial(), func() {
	f := framework.NewDefaultFramework("csi-rwx-block-expansion")
	f.NamespacePodSecurityLevel = admissionapi.LevelPrivileged

	ginkgo.It("should grow the block device on every node when the controller rounds capacity up", func(ctx context.Context) {
		t := newRWXExpansionTest(ctx, f, drivers.SharedRWXCSIDriverOpts{Settings: sharedrwx.Settings{
			CapacityRoundingBytes: mib,
			NodeExpansionRequired: true,
		}}, v1.PersistentVolumeBlock)
		framework.ExpectNoError(t.driver.CheckLoopDevices(ctx), "raw block expansion tests need loop devices on the nodes")
		t.createClaim(ctx)
		t.startPods(ctx, t.driver.Nodes...)
		t.expectDeviceSizes(ctx, rwxInitialBytes)

		// Each node refreshes only its own loop device in NodeExpandVolume,
		// so a node that skipped expansion keeps seeing the old size.
		t.expandOnAllNodes(ctx, rwxRequestBytes, rwxRoundedBytes)
		t.expectDeviceSizes(ctx, rwxRoundedBytes)
	})
})

// rwxExpansionTest is one ReadWriteMany volume published by the shared RWX
// driver, with at most one pod per node.
type rwxExpansionTest struct {
	f            *framework.Framework
	driver       *drivers.SharedRWXCSIDriver
	volumeMode   v1.PersistentVolumeMode
	stableWindow time.Duration

	pvc      *v1.PersistentVolumeClaim
	volumeID string
	pods     map[string]*v1.Pod
}

func newRWXExpansionTest(ctx context.Context, f *framework.Framework, opts drivers.SharedRWXCSIDriverOpts, volumeMode v1.PersistentVolumeMode) *rwxExpansionTest {
	t := &rwxExpansionTest{
		f:          f,
		driver:     drivers.DeploySharedRWXCSIDriver(ctx, f, opts),
		volumeMode: volumeMode,
		pods:       map[string]*v1.Pod{},
	}
	t.stableWindow = rwxMinStableWindow
	for _, node := range t.driver.Nodes {
		sync, err := t.driver.KubeletSyncFrequency(ctx, node)
		framework.ExpectNoError(err)
		t.stableWindow = max(t.stableWindow, 2*sync+15*time.Second)
	}
	framework.Logf("NodeExpandVolume call counts count as stable after %v without changes", t.stableWindow)
	return t
}

func (t *rwxExpansionTest) createClaim(ctx context.Context) {
	cs := t.f.ClientSet
	pvc := &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "rwx-", Namespace: t.f.Namespace.Name},
		Spec: v1.PersistentVolumeClaimSpec{
			AccessModes:      []v1.PersistentVolumeAccessMode{v1.ReadWriteMany},
			StorageClassName: &t.driver.StorageClassName,
			VolumeMode:       &t.volumeMode,
			Resources: v1.VolumeResourceRequirements{
				Requests: v1.ResourceList{v1.ResourceStorage: *resource.NewQuantity(rwxInitialBytes, resource.BinarySI)},
			},
		},
	}
	pvc, err := cs.CoreV1().PersistentVolumeClaims(pvc.Namespace).Create(ctx, pvc, metav1.CreateOptions{})
	framework.ExpectNoError(err, "creating PVC")
	t.pvc = pvc

	// Cleanup runs in reverse order: record state, then delete the PVC
	// and wait for the driver to delete the volume before it is removed.
	ginkgo.DeferCleanup(func(ctx context.Context) {
		framework.ExpectNoError(e2epv.DeletePersistentVolumeClaim(ctx, cs, pvc.Name, pvc.Namespace))
		if pvc.Spec.VolumeName != "" {
			framework.ExpectNoError(e2epv.WaitForPersistentVolumeDeleted(ctx, cs, pvc.Spec.VolumeName, framework.Poll, csiResizeWaitPeriod))
		}
	})
	ginkgo.DeferCleanup(t.writeVolumeReport)

	pvs, err := e2epv.WaitForPVClaimBoundPhase(ctx, cs, []*v1.PersistentVolumeClaim{pvc}, framework.ClaimProvisionTimeout)
	framework.ExpectNoError(err, "waiting for PVC to be bound")
	pvc.Spec.VolumeName = pvs[0].Name
	t.volumeID = pvs[0].Spec.CSI.VolumeHandle
	gomega.Expect(pvs[0].Spec.NodeAffinity).To(gomega.BeNil(), "the shared volume must not be bound to one node")
}

func (t *rwxExpansionTest) writeVolumeReport(ctx context.Context) {
	if framework.TestContext.ReportDir == "" {
		return
	}
	report := map[string]any{"nodeExpandVolumeCalls": t.nodeExpandCalls("", 0)}
	if pvc, err := t.f.ClientSet.CoreV1().PersistentVolumeClaims(t.pvc.Namespace).Get(ctx, t.pvc.Name, metav1.GetOptions{}); err == nil {
		report["pvc"] = pvc
	}
	if t.pvc.Spec.VolumeName != "" {
		if pv, err := t.f.ClientSet.CoreV1().PersistentVolumes().Get(ctx, t.pvc.Spec.VolumeName, metav1.GetOptions{}); err == nil {
			report["pv"] = pv
		}
	}
	data, err := json.MarshalIndent(report, "", "  ")
	framework.ExpectNoError(err)
	file := filepath.Join(framework.TestContext.ReportDir, fmt.Sprintf("shared-rwx-volume-%s-%s.json", t.f.UniqueName, t.pvc.Name))
	if err := os.WriteFile(file, data, 0644); err != nil {
		framework.Logf("writing volume report: %v", err)
	}
}

// startPods starts one pod per node, each using the claim, and waits until all run.
func (t *rwxExpansionTest) startPods(ctx context.Context, nodes ...string) {
	cs := t.f.ClientSet
	for _, node := range nodes {
		pod := &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "rwx-client-", Namespace: t.f.Namespace.Name},
			Spec: v1.PodSpec{
				Containers: []v1.Container{{
					Name:    "client",
					Image:   imageutils.GetE2EImage(imageutils.BusyBox),
					Command: []string{"sh", "-c", "trap exit TERM; while true; do sleep 1; done"},
				}},
				Volumes: []v1.Volume{{
					Name:         "data",
					VolumeSource: v1.VolumeSource{PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{ClaimName: t.pvc.Name}},
				}},
			},
		}
		if t.volumeMode == v1.PersistentVolumeBlock {
			pod.Spec.Containers[0].VolumeDevices = []v1.VolumeDevice{{Name: "data", DevicePath: rwxDevicePath}}
		} else {
			pod.Spec.Containers[0].VolumeMounts = []v1.VolumeMount{{Name: "data", MountPath: rwxMountPath}}
		}
		e2epod.SetNodeSelection(&pod.Spec, e2epod.NodeSelection{Name: node})
		pod, err := cs.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{})
		framework.ExpectNoError(err, "creating pod on node %s", node)
		ginkgo.DeferCleanup(e2epod.DeletePodWithWait, cs, pod)
		t.pods[node] = pod
	}
	for _, node := range nodes {
		framework.ExpectNoError(e2epod.WaitTimeoutForPodRunningInNamespace(ctx, cs, t.pods[node].Name, t.f.Namespace.Name, csiPodRunningTimeout),
			"waiting for the pod on node %s", node)
	}
}

func (t *rwxExpansionTest) podExec(ctx context.Context, node, script string) string {
	stdout, stderr, err := e2epod.ExecShellInPodWithFullOutput(ctx, t.f, t.pods[node].Name, script)
	framework.ExpectNoError(err, "running %q in the pod on node %s, stderr: %s", script, node, stderr)
	return stdout
}

// checkSharedData writes a token through each pod and reads it through the
// others. Checking the kind nodes alone would miss a driver that publishes
// separate directories.
func (t *rwxExpansionTest) checkSharedData(ctx context.Context) {
	ginkgo.By("checking that all pods see the same data")
	nodes := slices.Sorted(maps.Keys(t.pods))
	for _, writer := range nodes {
		token := rand.String(12)
		file := fmt.Sprintf("%s/token-%s", rwxMountPath, writer)
		t.podExec(ctx, writer, fmt.Sprintf("echo %s > %s && sync", token, file))
		for _, reader := range nodes {
			gomega.Expect(t.podExec(ctx, reader, "cat "+file)).To(gomega.Equal(token), "node %s must read what node %s wrote", reader, writer)
		}
	}
}

func (t *rwxExpansionTest) expectDeviceSizes(ctx context.Context, bytes int64) {
	for node := range t.pods {
		gomega.Expect(t.podExec(ctx, node, "blockdev --getsize64 "+rwxDevicePath)).To(gomega.Equal(fmt.Sprint(bytes)),
			"size of the block device on node %s", node)
	}
}

func (t *rwxExpansionTest) expand(ctx context.Context, bytes int64) {
	ginkgo.By(fmt.Sprintf("requesting %d bytes", bytes))
	pvc, err := testsuites.ExpandPVCSize(ctx, t.pvc, *resource.NewQuantity(bytes, resource.BinarySI), t.f.ClientSet)
	framework.ExpectNoError(err, "expanding PVC")
	t.pvc = pvc
}

// expandOnAllNodes requests the size, which the controller rounds up, and
// waits until every node with a pod expanded the volume and stopped calling
// NodeExpandVolume.
func (t *rwxExpansionTest) expandOnAllNodes(ctx context.Context, request, rounded int64) *v1.PersistentVolumeClaim {
	since := t.driver.LastCallSeq()
	t.expand(ctx, request)
	pv := t.waitForPVCapacity(ctx, rounded)
	pvc := t.getPVC(ctx)
	allocated := pvc.Status.AllocatedResources[v1.ResourceStorage]
	gomega.Expect(allocated.Value()).To(gomega.Equal(request), "PVC allocation")
	pvCapacity := pv.Spec.Capacity[v1.ResourceStorage]
	framework.Logf("PV capacity %d is %d bytes above the PVC allocation %d", pvCapacity.Value(), pvCapacity.Value()-allocated.Value(), allocated.Value())

	for node := range t.pods {
		t.waitForNodeExpansion(ctx, node, request, since)
	}
	pvc = t.waitForResizeFinished(ctx, request)
	t.waitForStableNodeExpansion(ctx, since)
	return pvc
}

func (t *rwxExpansionTest) getPVC(ctx context.Context) *v1.PersistentVolumeClaim {
	pvc, err := t.f.ClientSet.CoreV1().PersistentVolumeClaims(t.pvc.Namespace).Get(ctx, t.pvc.Name, metav1.GetOptions{})
	framework.ExpectNoError(err, "getting PVC")
	return pvc
}

func (t *rwxExpansionTest) waitForPVCapacity(ctx context.Context, bytes int64) *v1.PersistentVolume {
	ginkgo.By(fmt.Sprintf("waiting for PV capacity %d", bytes))
	var pv *v1.PersistentVolume
	gomega.Eventually(ctx, func(ctx context.Context) (int64, error) {
		var err error
		pv, err = t.f.ClientSet.CoreV1().PersistentVolumes().Get(ctx, t.pvc.Spec.VolumeName, metav1.GetOptions{})
		if err != nil {
			return 0, err
		}
		capacity := pv.Spec.Capacity[v1.ResourceStorage]
		return capacity.Value(), nil
	}).WithTimeout(csiResizeWaitPeriod).WithPolling(resizePollInterval).Should(gomega.Equal(bytes))
	return pv
}

// waitForResizeFinished waits until the allocation matches and no resize is in progress.
func (t *rwxExpansionTest) waitForResizeFinished(ctx context.Context, allocated int64) *v1.PersistentVolumeClaim {
	ginkgo.By(fmt.Sprintf("waiting for the resize to %d bytes to finish", allocated))
	var pvc *v1.PersistentVolumeClaim
	gomega.Eventually(ctx, func(ctx context.Context) error {
		pvc = t.getPVC(ctx)
		size := pvc.Status.AllocatedResources[v1.ResourceStorage]
		capacity := pvc.Status.Capacity[v1.ResourceStorage]
		resizeStatus := pvc.Status.AllocatedResourceStatuses[v1.ResourceStorage]
		if size.Value() != allocated || resizeStatus != "" || capacity.Value() < allocated {
			return fmt.Errorf("allocation %d, capacity %d, resize status %q", size.Value(), capacity.Value(), resizeStatus)
		}
		return nil
	}).WithTimeout(csiResizeWaitPeriod).WithPolling(resizePollInterval).Should(gomega.Succeed())
	return pvc
}

func (t *rwxExpansionTest) setResizeStatus(ctx context.Context, resizeStatus v1.ClaimResourceStatus) {
	patch, err := json.Marshal(map[string]any{"status": map[string]any{
		"allocatedResourceStatuses": map[v1.ResourceName]v1.ClaimResourceStatus{v1.ResourceStorage: resizeStatus},
	}})
	framework.ExpectNoError(err)
	_, err = t.f.ClientSet.CoreV1().PersistentVolumeClaims(t.pvc.Namespace).Patch(ctx, t.pvc.Name, types.MergePatchType, patch, metav1.PatchOptions{}, "status")
	framework.ExpectNoError(err, "setting PVC resize status %s", resizeStatus)
}

// syncPod updates the pod on the node so that its kubelet re-reads the
// PV and PVC now instead of on its next periodic pod sync.
func (t *rwxExpansionTest) syncPod(ctx context.Context, node string) {
	patch := fmt.Sprintf(`{"metadata":{"annotations":{"storage.e2e.kubernetes.io/sync":%q}}}`, time.Now().Format(time.RFC3339Nano))
	_, err := t.f.ClientSet.CoreV1().Pods(t.f.Namespace.Name).Patch(ctx, t.pods[node].Name, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	if apierrors.IsNotFound(err) {
		return
	}
	framework.ExpectNoError(err, "updating the pod on node %s", node)
}

func (t *rwxExpansionTest) syncPods(ctx context.Context) {
	for node := range t.pods {
		t.syncPod(ctx, node)
	}
}

// nodeExpandCalls returns NodeExpandVolume calls for the volume after the
// given sequence number, on the given node or on all nodes for "".
func (t *rwxExpansionTest) nodeExpandCalls(node string, since int64) []sharedrwx.Call {
	var calls []sharedrwx.Call
	for _, call := range t.driver.Calls() {
		if call.Seq > since && call.Method == "NodeExpandVolume" && call.VolumeID == t.volumeID && (node == "" || call.Node == node) {
			calls = append(calls, call)
		}
	}
	return calls
}

func (t *rwxExpansionTest) successfulNodeExpansions(node string, bytes, since int64) []sharedrwx.Call {
	var calls []sharedrwx.Call
	for _, call := range t.nodeExpandCalls(node, since) {
		if call.Succeeded() && call.RequiredBytes == bytes {
			calls = append(calls, call)
		}
	}
	return calls
}

func (t *rwxExpansionTest) waitForNodeExpansion(ctx context.Context, node string, bytes, since int64) {
	ginkgo.By(fmt.Sprintf("waiting for node %s to expand the volume to %d bytes", node, bytes))
	gomega.Eventually(ctx, func() []sharedrwx.Call {
		return t.successfulNodeExpansions(node, bytes, since)
	}).WithTimeout(csiResizeWaitPeriod).WithPolling(resizePollInterval).ShouldNot(gomega.BeEmpty(),
		"node %s did not expand the volume to %d bytes", node, bytes)
}

func (t *rwxExpansionTest) nodeExpandCounts(since int64) map[string]int {
	counts := map[string]int{}
	for _, node := range t.driver.Nodes {
		counts[node] = len(t.nodeExpandCalls(node, since))
	}
	return counts
}

// waitForStableNodeExpansion waits until no node called NodeExpandVolume for
// the volume during the stability window. Kubelet may repeat a successful
// call until its next pod sync re-reads the PVC, but must stop eventually;
// counting per node keeps a loop on one node from hiding behind another.
func (t *rwxExpansionTest) waitForStableNodeExpansion(ctx context.Context, since int64) {
	ginkgo.By(fmt.Sprintf("waiting for NodeExpandVolume calls to stop for %v", t.stableWindow))
	counts := t.nodeExpandCounts(since)
	lastChange := time.Now()
	gomega.Eventually(ctx, func() error {
		current := t.nodeExpandCounts(since)
		if !maps.Equal(current, counts) {
			counts, lastChange = current, time.Now()
		}
		if quiet := time.Since(lastChange); quiet < t.stableWindow {
			return fmt.Errorf("NodeExpandVolume calls per node %v, last change %v ago", counts, quiet.Round(time.Second))
		}
		return nil
	}).WithTimeout(csiResizeWaitPeriod+t.stableWindow).WithPolling(resizePollInterval).Should(gomega.Succeed(),
		"kubelet kept calling NodeExpandVolume after the resize finished")
	framework.Logf("NodeExpandVolume calls per node since call %d: %v", since, counts)
}

// waitForQuietDriver waits until no node calls NodeExpandVolume for a few
// seconds and returns the latest call sequence number.
func (t *rwxExpansionTest) waitForQuietDriver(ctx context.Context) int64 {
	const quietPeriod = 10 * time.Second
	last := t.driver.LastCallSeq()
	lastChange := time.Now()
	gomega.Eventually(ctx, func() bool {
		if current := t.driver.LastCallSeq(); current != last {
			last, lastChange = current, time.Now()
		}
		return time.Since(lastChange) >= quietPeriod
	}).WithTimeout(csiResizeWaitPeriod).WithPolling(time.Second).Should(gomega.BeTrue(), "the driver kept receiving calls")
	return last
}

// classifyNodeExpansions splits the node's NodeExpandVolume calls into
// those issued right after NodePublishVolume, i.e. during mount, and later
// online expansions.
func (t *rwxExpansionTest) classifyNodeExpansions(node string, since int64) (atMount, online []sharedrwx.Call) {
	previous := ""
	for _, call := range t.driver.Calls() {
		if call.Seq <= since || call.Node != node || call.VolumeID != t.volumeID {
			continue
		}
		switch call.Method {
		case "NodePublishVolume", "NodeUnpublishVolume":
			previous = call.Method
		case "NodeExpandVolume":
			if previous == "NodePublishVolume" {
				atMount = append(atMount, call)
			} else {
				online = append(online, call)
			}
			previous = call.Method
		}
	}
	return atMount, online
}
