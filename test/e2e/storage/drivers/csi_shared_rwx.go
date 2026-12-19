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

package drivers

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/ktesting"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/test/e2e/framework"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	e2eskipper "k8s.io/kubernetes/test/e2e/framework/skipper"
	mockdriver "k8s.io/kubernetes/test/e2e/storage/drivers/csi-test/driver"
	"k8s.io/kubernetes/test/e2e/storage/drivers/csi-test/sharedrwx"
	"k8s.io/kubernetes/test/e2e/storage/drivers/proxy"
	"k8s.io/kubernetes/test/e2e/storage/utils"
)

const (
	// SharedRWXBackingDir is where every node labeled with SharedRWXNodeLabel
	// mounts the same host directory.
	SharedRWXBackingDir = "/var/local/rwx-e2e"
	// SharedRWXNodeLabel marks nodes which mount the shared host directory
	// at SharedRWXBackingDir. See
	// test/e2e/testing-manifests/storage-csi/rwx-expansion/run_kind_e2e.sh.
	SharedRWXNodeLabel = "storage.e2e.kubernetes.io/rwx-shared-backing"

	sharedRWXManifestDir     = "test/e2e/testing-manifests/storage-csi/rwx-expansion"
	sharedRWXDriverName      = "csi-rwx-expansion"
	sharedRWXControllerPod   = "csi-rwx-expansion-controller-0"
	sharedRWXNodeAppLabel    = "csi-rwx-expansion-node"
	sharedRWXHelperContainer = "helper"
	sharedRWXProxyContainer  = "mock"
	sharedRWXProxyPort       = 9000
	sharedRWXPodStartTimeout = 5 * time.Minute
	kubeletStateTimeout      = 3 * time.Minute
)

// SharedRWXCSIDriverOpts configures DeploySharedRWXCSIDriver.
type SharedRWXCSIDriverOpts struct {
	// DisableControllerExpansion makes the external-resizer perform node-only expansion.
	DisableControllerExpansion bool
	// Settings are the initial driver settings. Tests may change them later through Controls.
	Settings sharedrwx.Settings
}

// SharedRWXCSIDriver is a CSI driver deployment for two nodes that share one
// backing directory. Each node has its own kubelet and CSI node service, so
// a ReadWriteMany volume is published independently on both nodes while the
// data is shared.
type SharedRWXCSIDriver struct {
	// Nodes are the two nodes with the shared backing directory. The
	// controller runs on Nodes[0].
	Nodes            []string
	DriverName       string
	StorageClassName string
	Controls         *sharedrwx.Controls

	f         *framework.Framework
	recorder  *sharedrwx.Recorder
	namespace string
	nodePods  map[string]string
}

// DeploySharedRWXCSIDriver deploys the driver for the current test and
// removes it during test cleanup. The test is skipped unless two schedulable
// nodes carry SharedRWXNodeLabel.
func DeploySharedRWXCSIDriver(ctx context.Context, f *framework.Framework, opts SharedRWXCSIDriverOpts) *SharedRWXCSIDriver {
	d := &SharedRWXCSIDriver{
		Nodes:      sharedRWXNodes(ctx, f),
		DriverName: sharedRWXDriverName + "-" + f.UniqueName,
		Controls:   sharedrwx.NewControls(opts.Settings),
		f:          f,
		recorder:   &sharedrwx.Recorder{},
	}

	ginkgo.By(fmt.Sprintf("deploying the shared RWX CSI driver on nodes %v", d.Nodes))
	driverNamespace := utils.CreateDriverNamespace(ctx, f)
	d.namespace = driverNamespace.Name
	cancelLogging := utils.StartPodLogs(ctx, f, driverNamespace)

	patch := utils.PatchCSIOptions{OldDriverName: sharedRWXDriverName, NewDriverName: d.DriverName}
	err := utils.CreateFromManifests(ctx, f, driverNamespace, func(item interface{}) error {
		if err := utils.PatchCSIDeployment(f, patch, item); err != nil {
			return err
		}
		switch item := item.(type) {
		case *appsv1.StatefulSet:
			e2epod.SetNodeSelection(&item.Spec.Template.Spec, e2epod.NodeSelection{Name: d.Nodes[0]})
		case *appsv1.DaemonSet:
			item.Spec.Template.Spec.Affinity = nodeNameAffinity(d.Nodes)
		case *storagev1.StorageClass:
			d.StorageClassName = item.Name
		}
		return nil
	},
		"test/e2e/testing-manifests/storage-csi/external-provisioner/rbac.yaml",
		"test/e2e/testing-manifests/storage-csi/external-resizer/rbac.yaml",
		sharedRWXManifestDir+"/rbac.yaml",
		sharedRWXManifestDir+"/csi-driver.yaml",
		sharedRWXManifestDir+"/storageclass.yaml",
		sharedRWXManifestDir+"/controller.yaml",
		sharedRWXManifestDir+"/node.yaml",
	)
	framework.ExpectNoError(err, "deploying the shared RWX CSI driver")

	d.nodePods = d.waitForNodePods(ctx)
	framework.ExpectNoError(e2epod.WaitTimeoutForPodRunningInNamespace(ctx, f.ClientSet, sharedRWXControllerPod, d.namespace, sharedRWXPodStartTimeout))
	d.verifySharedBacking(ctx)

	// The servers must keep running after the test context is cancelled so
	// that cleanup can delete volumes.
	serverCtx, cancelServers := context.WithCancel(context.Background())
	config := sharedrwx.Config{
		DriverName:                 d.DriverName,
		BackingDir:                 SharedRWXBackingDir,
		DisableControllerExpansion: opts.DisableControllerExpansion,
		Controls:                   d.Controls,
	}
	controller := sharedrwx.NewController(config, d.executor(sharedRWXControllerPod))
	stops := []func(){d.serve(serverCtx, sharedRWXControllerPod, sharedrwx.ControllerNode,
		&mockdriver.CSIDriverServers{Controller: controller, Identity: controller, Node: controller})}
	for _, node := range d.Nodes {
		pod := d.nodePods[node]
		service := sharedrwx.NewNode(config, node, d.executor(pod))
		stops = append(stops, d.serve(serverCtx, pod, node, &mockdriver.CSIDriverServers{Identity: service, Node: service}))
	}

	driverCleanup := generateDriverCleanupFunc(f, "shared RWX", d.namespace, cancelLogging)
	ginkgo.DeferCleanup(func(ctx context.Context) {
		for _, stop := range stops {
			stop()
		}
		cancelServers()
		d.writeCallReport()
		driverCleanup(ctx)
	})

	for _, node := range d.Nodes {
		framework.ExpectNoError(WaitForCSIDriverRegistrationOnNode(ctx, node, d.DriverName, f.ClientSet))
	}
	return d
}

func sharedRWXNodes(ctx context.Context, f *framework.Framework) []string {
	nodes, err := f.ClientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: SharedRWXNodeLabel})
	framework.ExpectNoError(err, "listing nodes with label %s", SharedRWXNodeLabel)
	logger := klog.FromContext(ctx)
	var names []string
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if e2enode.IsNodeReady(logger, node) && e2enode.IsNodeSchedulable(logger, node) {
			names = append(names, node.Name)
		}
	}
	if len(names) < 2 {
		e2eskipper.Skipf("need two ready nodes labeled %s that mount the same host directory at %s, found %v; use %s/run_kind_e2e.sh",
			SharedRWXNodeLabel, SharedRWXBackingDir, names, sharedRWXManifestDir)
	}
	slices.Sort(names)
	return names[:2]
}

// nodeNameAffinity selects any of the nodes. A metadata.name field selector
// accepts a single value, so each node gets its own (ORed) term.
func nodeNameAffinity(nodes []string) *v1.Affinity {
	selector := &v1.NodeSelector{}
	for _, node := range nodes {
		selector.NodeSelectorTerms = append(selector.NodeSelectorTerms, v1.NodeSelectorTerm{
			MatchFields: []v1.NodeSelectorRequirement{{Key: "metadata.name", Operator: v1.NodeSelectorOpIn, Values: []string{node}}},
		})
	}
	return &v1.Affinity{NodeAffinity: &v1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: selector}}
}

func (d *SharedRWXCSIDriver) waitForNodePods(ctx context.Context) map[string]string {
	nodePods := map[string]string{}
	gomega.Eventually(ctx, func(ctx context.Context) error {
		pods, err := d.f.ClientSet.CoreV1().Pods(d.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + sharedRWXNodeAppLabel})
		if err != nil {
			return err
		}
		for _, pod := range pods.Items {
			if pod.Status.Phase == v1.PodRunning && pod.DeletionTimestamp == nil {
				nodePods[pod.Spec.NodeName] = pod.Name
			}
		}
		for _, node := range d.Nodes {
			if nodePods[node] == "" {
				return fmt.Errorf("node plugin pod on %s is not running yet", node)
			}
		}
		return nil
	}).WithTimeout(sharedRWXPodStartTimeout).WithPolling(2 * time.Second).Should(gomega.Succeed())
	return nodePods
}

// verifySharedBacking fails early if the nodes see different directories
// at SharedRWXBackingDir, because identical paths are not necessarily shared.
func (d *SharedRWXCSIDriver) verifySharedBacking(ctx context.Context) {
	ginkgo.By("verifying that both nodes share the backing directory")
	marker := ".marker-" + d.f.UniqueName
	content := rand.String(16)
	markerPath := SharedRWXBackingDir + "/" + marker
	_, err := d.NodeExec(ctx, d.Nodes[0], fmt.Sprintf("echo %s > %s", content, markerPath))
	framework.ExpectNoError(err, "writing a marker on node %s", d.Nodes[0])
	got, err := d.NodeExec(ctx, d.Nodes[1], fmt.Sprintf("cat %s; rm -f %s", markerPath, markerPath))
	framework.ExpectNoError(err, "reading the marker on node %s", d.Nodes[1])
	if got != content {
		framework.Failf("nodes %s and %s do not share %s: wrote %q, read %q", d.Nodes[0], d.Nodes[1], SharedRWXBackingDir, content, got)
	}
}

func (d *SharedRWXCSIDriver) executor(pod string) podExecutor {
	return podExecutor{
		tCtx:      d.f.TContext(context.Background()),
		namespace: d.namespace,
		pod:       pod,
		container: sharedRWXHelperContainer,
	}
}

// serve proxies the CSI socket of the pod to the given services and returns a stop function.
func (d *SharedRWXCSIDriver) serve(ctx context.Context, pod, node string, servers *mockdriver.CSIDriverServers) func() {
	listener, err := proxy.Listen(ctx, d.f.ClientSet, d.f.ClientConfig(), proxy.Addr{
		Namespace:     d.namespace,
		PodName:       pod,
		ContainerName: sharedRWXProxyContainer,
		Port:          sharedRWXProxyPort,
	})
	framework.ExpectNoError(err, "connecting to the CSI proxy in pod %s", pod)
	server := mockdriver.NewCSIDriver(servers)
	framework.ExpectNoError(server.Start(listener, d.recorder.Interceptor(node)), "starting the CSI services for pod %s", pod)
	return func() {
		server.Stop()
		_ = listener.Close()
	}
}

// Calls returns all controller and node calls received so far.
func (d *SharedRWXCSIDriver) Calls() []sharedrwx.Call {
	return d.recorder.Calls()
}

// LastCallSeq returns the sequence number of the latest call.
func (d *SharedRWXCSIDriver) LastCallSeq() int64 {
	return d.recorder.LastSeq()
}

func (d *SharedRWXCSIDriver) writeCallReport() {
	if framework.TestContext.ReportDir == "" {
		return
	}
	data, err := json.MarshalIndent(d.recorder.Calls(), "", "  ")
	if err != nil {
		framework.Logf("encoding CSI calls: %v", err)
		return
	}
	file := filepath.Join(framework.TestContext.ReportDir, "shared-rwx-csi-calls-"+d.f.UniqueName+".json")
	if err := os.WriteFile(file, data, 0644); err != nil {
		framework.Logf("writing CSI calls: %v", err)
	}
}

// NodeExec runs a shell script in the privileged helper container on the
// node. The helper sees the node's PID namespace, /dev, kubelet directories
// and the shared backing directory.
func (d *SharedRWXCSIDriver) NodeExec(ctx context.Context, node, script string) (string, error) {
	pod, ok := d.nodePods[node]
	if !ok {
		return "", fmt.Errorf("node %s is not part of the shared RWX driver deployment", node)
	}
	return d.executor(pod).Run(ctx, script)
}

// CheckLoopDevices returns an error unless the helpers on all nodes can
// find a free loop device.
func (d *SharedRWXCSIDriver) CheckLoopDevices(ctx context.Context) error {
	for _, node := range d.Nodes {
		if out, err := d.NodeExec(ctx, node, "[ -c /dev/loop-control ] && losetup -f"); err != nil {
			return fmt.Errorf("node %s has no usable loop devices (%q): %w", node, out, err)
		}
	}
	return nil
}

// KubeletSyncFrequency returns the pod sync period of the kubelet on the node.
// Kubelet re-reads the PV and PVC of mounted volumes once per period.
func (d *SharedRWXCSIDriver) KubeletSyncFrequency(ctx context.Context, node string) (time.Duration, error) {
	data, err := d.f.ClientSet.CoreV1().RESTClient().Get().Resource("nodes").Name(node).SubResource("proxy").Suffix("configz").DoRaw(ctx)
	if err != nil {
		return 0, fmt.Errorf("reading kubelet configuration of node %s: %w", node, err)
	}
	var configz struct {
		KubeletConfig struct {
			SyncFrequency metav1.Duration `json:"syncFrequency"`
		} `json:"kubeletconfig"`
	}
	if err := json.Unmarshal(data, &configz); err != nil {
		return 0, fmt.Errorf("decoding kubelet configuration of node %s: %w", node, err)
	}
	return configz.KubeletConfig.SyncFrequency.Duration, nil
}

// KubeletPID returns the process ID of the kubelet on the node.
func (d *SharedRWXCSIDriver) KubeletPID(ctx context.Context, node string) (int, error) {
	out, err := d.NodeExec(ctx, node, "pgrep -x kubelet")
	if err != nil {
		return 0, fmt.Errorf("finding kubelet on node %s: %w", node, err)
	}
	pid, err := strconv.Atoi(out)
	if err != nil {
		return 0, fmt.Errorf("expected one kubelet process on node %s, got %q", node, out)
	}
	return pid, nil
}

// otherNode returns a node whose kubelet keeps serving exec requests while
// the kubelet on the given node is unavailable.
func (d *SharedRWXCSIDriver) otherNode(node string) string {
	if node == d.Nodes[0] {
		return d.Nodes[1]
	}
	return d.Nodes[0]
}

// KubeletPause is a kubelet stopped with SIGSTOP. The process and its
// in-memory state survive the pause.
type KubeletPause struct {
	d       *SharedRWXCSIDriver
	node    string
	pid     int
	control string
	resumed bool
}

// PauseKubelet stops the kubelet on the node with SIGSTOP. A detached
// process on the node resumes the kubelet after Resume, or after maxPause
// at the latest, and test cleanup always resumes it.
//
// Exec requests are served by the kubelet of the target node, so the pause
// is coordinated through files in the shared backing directory, read and
// written via the other node.
func (d *SharedRWXCSIDriver) PauseKubelet(ctx context.Context, node string, maxPause time.Duration) *KubeletPause {
	ginkgo.By(fmt.Sprintf("pausing the kubelet on node %s for at most %v", node, maxPause))
	p := &KubeletPause{
		d:       d,
		node:    node,
		control: fmt.Sprintf("%s/.kubelet-pause-%s-%s", SharedRWXBackingDir, d.f.UniqueName, rand.String(5)),
	}
	pid, err := d.KubeletPID(ctx, node)
	framework.ExpectNoError(err)
	p.pid = pid

	// The pause starts after a delay so that this exec request completes
	// before its kubelet stops.
	script := fmt.Sprintf(`set -e
cat > /tmp/kubelet-pause.sh <<'EOF'
pid=$1; control=$2; seconds=$3
sleep 1
kill -STOP "$pid"
echo stopped > "$control.state"
i=0
while [ "$i" -lt "$seconds" ] && [ ! -e "$control.resume" ]; do sleep 1; i=$((i+1)); done
kill -CONT "$pid"
echo resumed > "$control.state"
EOF
setsid sh /tmp/kubelet-pause.sh %d %s %d </dev/null >/dev/null 2>&1 &`, pid, p.control, int(maxPause.Seconds()))
	_, err = d.NodeExec(ctx, node, script)
	framework.ExpectNoError(err, "pausing the kubelet on node %s", node)
	ginkgo.DeferCleanup(func(ctx context.Context) {
		if !p.resumed {
			p.Resume(ctx)
		}
	})

	gomega.Eventually(ctx, p.state).WithTimeout(time.Minute).WithPolling(time.Second).Should(gomega.Equal("stopped"), "kubelet on node %s did not stop", node)
	return p
}

func (p *KubeletPause) state(ctx context.Context) (string, error) {
	return p.d.NodeExec(ctx, p.d.otherNode(p.node), fmt.Sprintf("cat %s.state 2>/dev/null || true", p.control))
}

// Resume continues the paused kubelet and verifies that the same process is
// running again.
func (p *KubeletPause) Resume(ctx context.Context) {
	ginkgo.By(fmt.Sprintf("resuming the kubelet on node %s", p.node))
	other := p.d.otherNode(p.node)
	_, err := p.d.NodeExec(ctx, other, fmt.Sprintf("touch %s.resume", p.control))
	framework.ExpectNoError(err, "requesting kubelet resume on node %s", p.node)
	gomega.Eventually(ctx, p.state).WithTimeout(time.Minute).WithPolling(time.Second).Should(gomega.Equal("resumed"), "kubelet on node %s was not resumed", p.node)
	p.resumed = true
	_, err = p.d.NodeExec(ctx, other, fmt.Sprintf("rm -f %s.state %s.resume", p.control, p.control))
	framework.ExpectNoError(err, "removing kubelet pause control files")

	gomega.Eventually(ctx, func(ctx context.Context) (int, error) {
		return p.d.KubeletPID(ctx, p.node)
	}).WithTimeout(kubeletStateTimeout).WithPolling(2*time.Second).Should(gomega.Equal(p.pid),
		"the kubelet on node %s must be the same process after the pause", p.node)
	if !e2enode.WaitForNodeToBeReady(ctx, p.d.f.ClientSet, p.node, kubeletStateTimeout) {
		framework.Failf("node %s did not become ready after resuming its kubelet", p.node)
	}
}

// RestartKubelet terminates the kubelet on the node, waits for systemd to
// start a new process and for the node to report ready again. The new
// kubelet rebuilds its actual state of the world from the node.
func (d *SharedRWXCSIDriver) RestartKubelet(ctx context.Context, node string) {
	ginkgo.By(fmt.Sprintf("restarting the kubelet on node %s", node))
	pid, err := d.KubeletPID(ctx, node)
	framework.ExpectNoError(err)
	nodeObj, err := d.f.ClientSet.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
	framework.ExpectNoError(err)
	heartbeat := e2enode.GetNodeHeartbeatTime(nodeObj)

	_, err = d.NodeExec(ctx, node, fmt.Sprintf("setsid sh -c 'sleep 1; kill %d' </dev/null >/dev/null 2>&1 &", pid))
	framework.ExpectNoError(err, "terminating the kubelet on node %s", node)
	gomega.Eventually(ctx, func(ctx context.Context) (int, error) {
		return d.KubeletPID(ctx, node)
	}).WithTimeout(kubeletStateTimeout).WithPolling(2*time.Second).ShouldNot(gomega.Equal(pid),
		"systemd did not start a new kubelet on node %s", node)
	e2enode.WaitForNodeHeartbeatAfter(ctx, d.f.ClientSet, node, heartbeat, kubeletStateTimeout)
	if !e2enode.WaitForNodeToBeReady(ctx, d.f.ClientSet, node, kubeletStateTimeout) {
		framework.Failf("node %s did not become ready after restarting its kubelet", node)
	}
}

type podExecutor struct {
	tCtx      ktesting.TContext
	namespace string
	pod       string
	container string
}

func (p podExecutor) Run(ctx context.Context, script string) (string, error) {
	stdout, stderr, err := e2epod.Exec(p.tCtx.WithContext(ctx), e2epod.ExecOptions{
		Command:       []string{"sh", "-c", script},
		Namespace:     p.namespace,
		PodName:       p.pod,
		ContainerName: p.container,
		CaptureStdout: true,
		CaptureStderr: true,
		Quiet:         true,
	})
	if err != nil {
		return stdout, fmt.Errorf("running %q in %s/%s: %w, stderr: %s", strings.SplitN(script, "\n", 2)[0], p.namespace, p.pod, err, stderr)
	}
	return stdout, nil
}
