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

package sharedrwx

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	mib            = 1024 * 1024
	roundedExpand  = 64 * mib
	requestedBytes = roundedExpand - 103
)

type fakeExecutor struct {
	scripts []string
	output  string
	err     error
}

func (f *fakeExecutor) Run(_ context.Context, script string) (string, error) {
	f.scripts = append(f.scripts, script)
	return f.output, f.err
}

func (f *fakeExecutor) lastScript(t *testing.T) string {
	t.Helper()
	if len(f.scripts) == 0 {
		t.Fatal("no script was executed")
	}
	return f.scripts[len(f.scripts)-1]
}

func testConfig(settings Settings) Config {
	return Config{DriverName: "shared.test", BackingDir: "/backing", Controls: NewControls(settings)}
}

var (
	mountCapability = &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}}
	blockCapability = &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}}
)

func expectCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if got := status.Code(err); got != want {
		t.Fatalf("expected gRPC code %s, got %s (%v)", want, got, err)
	}
}

func TestControllerExpandVolume(t *testing.T) {
	tests := map[string]struct {
		settings     Settings
		execOutput   string
		wantCode     codes.Code
		wantCapacity int64
		wantNodeStep bool
	}{
		"rounds capacity and requires node expansion": {
			settings:     Settings{CapacityRoundingBytes: mib, NodeExpansionRequired: true},
			wantCapacity: roundedExpand,
			wantNodeStep: true,
		},
		"node expansion not required": {
			settings:     Settings{CapacityRoundingBytes: mib},
			wantCapacity: roundedExpand,
		},
		"no rounding": {
			settings:     Settings{NodeExpansionRequired: true},
			wantCapacity: requestedBytes,
			wantNodeStep: true,
		},
		"missing volume": {
			settings:   Settings{CapacityRoundingBytes: mib},
			execOutput: "missing",
			wantCode:   codes.NotFound,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			exec := &fakeExecutor{output: tc.execOutput}
			controller := NewController(testConfig(tc.settings), exec)
			resp, err := controller.ControllerExpandVolume(context.Background(), &csi.ControllerExpandVolumeRequest{
				VolumeId:      "pvc-1",
				CapacityRange: &csi.CapacityRange{RequiredBytes: requestedBytes},
			})
			expectCode(t, err, tc.wantCode)
			if tc.wantCode != codes.OK {
				return
			}
			if resp.CapacityBytes != tc.wantCapacity || resp.NodeExpansionRequired != tc.wantNodeStep {
				t.Errorf("expected capacity %d and node expansion %v, got %d and %v", tc.wantCapacity, tc.wantNodeStep, resp.CapacityBytes, resp.NodeExpansionRequired)
			}
			if script := exec.lastScript(t); !strings.Contains(script, "'/backing/pvc-1.img'") || !strings.Contains(script, "truncate -s "+strconv.FormatInt(tc.wantCapacity, 10)) {
				t.Errorf("expected the block backing file to grow to %d bytes, got script:\n%s", tc.wantCapacity, script)
			}
		})
	}
}

func TestControllerExpansionDisabled(t *testing.T) {
	config := testConfig(Settings{})
	config.DisableControllerExpansion = true
	controller := NewController(config, &fakeExecutor{})

	caps, err := controller.ControllerGetCapabilities(context.Background(), &csi.ControllerGetCapabilitiesRequest{})
	expectCode(t, err, codes.OK)
	for _, c := range caps.Capabilities {
		if c.GetRpc().GetType() == csi.ControllerServiceCapability_RPC_EXPAND_VOLUME {
			t.Error("controller must not advertise EXPAND_VOLUME when controller expansion is disabled")
		}
	}

	// The external-resizer falls back to node-only expansion only if the
	// controller endpoint advertises node expansion.
	nodeCaps, err := controller.NodeGetCapabilities(context.Background(), &csi.NodeGetCapabilitiesRequest{})
	expectCode(t, err, codes.OK)
	if nodeCaps.Capabilities[0].GetRpc().GetType() != csi.NodeServiceCapability_RPC_EXPAND_VOLUME {
		t.Errorf("expected node EXPAND_VOLUME on the controller endpoint, got %v", nodeCaps.Capabilities)
	}

	_, err = controller.ControllerExpandVolume(context.Background(), &csi.ControllerExpandVolumeRequest{VolumeId: "pvc-1"})
	expectCode(t, err, codes.Unimplemented)
}

func TestCreateVolume(t *testing.T) {
	tests := map[string]struct {
		capability *csi.VolumeCapability
		wantScript string
	}{
		"filesystem": {capability: mountCapability, wantScript: "mkdir -p '/backing/pvc-1'"},
		"block":      {capability: blockCapability, wantScript: "truncate -s 33554432 '/backing/pvc-1.img'"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			exec := &fakeExecutor{}
			controller := NewController(testConfig(Settings{CapacityRoundingBytes: mib}), exec)
			resp, err := controller.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
				Name:               "pvc-1",
				CapacityRange:      &csi.CapacityRange{RequiredBytes: 32*mib - 1},
				VolumeCapabilities: []*csi.VolumeCapability{tc.capability},
			})
			expectCode(t, err, codes.OK)
			if resp.Volume.VolumeId != "pvc-1" || resp.Volume.CapacityBytes != 32*mib {
				t.Errorf("unexpected volume %+v", resp.Volume)
			}
			if resp.Volume.AccessibleTopology != nil {
				t.Error("volumes must not be restricted to one node")
			}
			if script := exec.lastScript(t); !strings.Contains(script, tc.wantScript) {
				t.Errorf("expected script to contain %q, got:\n%s", tc.wantScript, script)
			}
		})
	}
}

func TestInvalidVolumeID(t *testing.T) {
	exec := &fakeExecutor{}
	config := testConfig(Settings{})
	_, err := NewController(config, exec).DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: "../etc"})
	expectCode(t, err, codes.InvalidArgument)
	_, err = NewNode(config, "node-a", exec).NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
		VolumeId: ".hidden", TargetPath: "/target", VolumeCapability: mountCapability,
	})
	expectCode(t, err, codes.InvalidArgument)
	if len(exec.scripts) != 0 {
		t.Errorf("no script may run for an invalid volume ID, got %q", exec.scripts)
	}
}

func TestNodeExpandVolume(t *testing.T) {
	tests := map[string]struct {
		settings     Settings
		execOutput   string
		execErr      error
		wantCode     codes.Code
		wantCapacity int64
		wantNoScript bool
	}{
		"capacity omitted": {
			settings:   Settings{CapacityRoundingBytes: mib},
			execOutput: "mounted",
		},
		"rounded capacity reported": {
			settings:     Settings{CapacityRoundingBytes: mib, NodeReportsCapacity: true},
			execOutput:   "mounted",
			wantCapacity: roundedExpand,
		},
		"injected failure": {
			settings:     Settings{NodeExpandFailAboveBytes: 32 * mib},
			wantCode:     codes.InvalidArgument,
			wantNoScript: true,
		},
		"request below failure limit": {
			settings:   Settings{NodeExpandFailAboveBytes: roundedExpand},
			execOutput: "mounted",
		},
		"not mounted": {
			execOutput: "missing",
			wantCode:   codes.NotFound,
		},
		"helper failure": {
			execErr:  errors.New("exec failed"),
			wantCode: codes.Internal,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			exec := &fakeExecutor{output: tc.execOutput, err: tc.execErr}
			node := NewNode(testConfig(tc.settings), "node-a", exec)
			resp, err := node.NodeExpandVolume(context.Background(), &csi.NodeExpandVolumeRequest{
				VolumeId:         "pvc-1",
				VolumePath:       "/var/lib/kubelet/pods/uid/volumes/kubernetes.io~csi/pv/mount",
				CapacityRange:    &csi.CapacityRange{RequiredBytes: requestedBytes},
				VolumeCapability: mountCapability,
			})
			expectCode(t, err, tc.wantCode)
			if tc.wantNoScript && len(exec.scripts) != 0 {
				t.Errorf("expected no script, got %q", exec.scripts)
			}
			if tc.wantCode == codes.OK && resp.CapacityBytes != tc.wantCapacity {
				t.Errorf("expected capacity %d, got %d", tc.wantCapacity, resp.CapacityBytes)
			}
		})
	}
}

func TestFilesystemPublishNeverRemovesSharedData(t *testing.T) {
	exec := &fakeExecutor{}
	node := NewNode(testConfig(Settings{}), "node-a", exec)
	target := "/var/lib/kubelet/pods/uid/volumes/kubernetes.io~csi/pv/mount"

	_, err := node.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{VolumeId: "pvc-1", TargetPath: target, VolumeCapability: mountCapability})
	expectCode(t, err, codes.OK)
	if script := exec.lastScript(t); !strings.Contains(script, "mount --bind '/backing/pvc-1' '"+target+"'") {
		t.Errorf("expected a bind mount of the backing directory, got:\n%s", script)
	}

	_, err = node.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{VolumeId: "pvc-1", TargetPath: target})
	expectCode(t, err, codes.OK)
	if script := exec.lastScript(t); strings.Contains(script, "rm -r") {
		t.Errorf("unpublish must not remove directories recursively, got:\n%s", script)
	}
}

func TestBlockVolumeUsesNodeLocalLoopDevice(t *testing.T) {
	exec := &fakeExecutor{output: "/dev/loop7"}
	node := NewNode(testConfig(Settings{}), "node-a", exec)
	target := "/var/lib/kubelet/plugins/kubernetes.io/csi/volumeDevices/publish/pv/uid"
	ctx := context.Background()

	_, err := node.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{VolumeId: "pvc-1", TargetPath: target, VolumeCapability: blockCapability})
	expectCode(t, err, codes.OK)
	if script := exec.lastScript(t); !strings.Contains(script, "losetup \"$candidate\" '/backing/pvc-1.img'") {
		t.Errorf("expected the backing file to be attached to a loop device, got:\n%s", script)
	}

	// Publishing again must not attach a second loop device.
	_, err = node.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{VolumeId: "pvc-1", TargetPath: target, VolumeCapability: blockCapability})
	expectCode(t, err, codes.OK)
	if len(exec.scripts) != 1 {
		t.Errorf("expected one publish script, got %d", len(exec.scripts))
	}

	_, err = node.NodeExpandVolume(ctx, &csi.NodeExpandVolumeRequest{
		VolumeId: "pvc-1", VolumePath: target, VolumeCapability: blockCapability,
		CapacityRange: &csi.CapacityRange{RequiredBytes: requestedBytes},
	})
	expectCode(t, err, codes.OK)
	if script := exec.lastScript(t); !strings.Contains(script, "losetup -c '/dev/loop7'") {
		t.Errorf("expected the loop device size to be refreshed, got:\n%s", script)
	}

	// Another node never attached the volume and must not touch this node's device.
	other := NewNode(testConfig(Settings{}), "node-b", exec)
	_, err = other.NodeExpandVolume(ctx, &csi.NodeExpandVolumeRequest{
		VolumeId: "pvc-1", VolumePath: target, VolumeCapability: blockCapability,
	})
	expectCode(t, err, codes.NotFound)

	_, err = node.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{VolumeId: "pvc-1", TargetPath: target})
	expectCode(t, err, codes.OK)
	if script := exec.lastScript(t); !strings.Contains(script, "losetup -d '/dev/loop7'") {
		t.Errorf("expected the loop device to be detached, got:\n%s", script)
	}
	_, err = node.NodeExpandVolume(ctx, &csi.NodeExpandVolumeRequest{VolumeId: "pvc-1", VolumePath: target, VolumeCapability: blockCapability})
	expectCode(t, err, codes.NotFound)
}

func TestRecorderInterceptor(t *testing.T) {
	recorder := &Recorder{}
	ctx := context.Background()

	identity := recorder.Interceptor("node-a")
	_, _ = identity(ctx, &csi.ProbeRequest{}, &grpc.UnaryServerInfo{FullMethod: "/csi.v1.Identity/Probe"},
		func(context.Context, any) (any, error) { return &csi.ProbeResponse{}, nil })
	if calls := recorder.Calls(); len(calls) != 0 {
		t.Fatalf("identity calls must not be recorded, got %+v", calls)
	}

	nodeA := recorder.Interceptor("node-a")
	_, _ = nodeA(ctx,
		&csi.NodeExpandVolumeRequest{VolumeId: "pvc-1", VolumePath: "/target", CapacityRange: &csi.CapacityRange{RequiredBytes: requestedBytes}},
		&grpc.UnaryServerInfo{FullMethod: "/csi.v1.Node/NodeExpandVolume"},
		func(context.Context, any) (any, error) { return &csi.NodeExpandVolumeResponse{}, nil })
	controller := recorder.Interceptor(ControllerNode)
	_, _ = controller(ctx,
		&csi.ControllerExpandVolumeRequest{VolumeId: "pvc-1", CapacityRange: &csi.CapacityRange{RequiredBytes: requestedBytes}},
		&grpc.UnaryServerInfo{FullMethod: "/csi.v1.Controller/ControllerExpandVolume"},
		func(context.Context, any) (any, error) {
			return nil, status.Error(codes.Internal, "boom")
		})

	calls := recorder.Calls()
	if len(calls) != 2 || recorder.LastSeq() != 2 {
		t.Fatalf("expected two calls, got %+v", calls)
	}
	nodeCall := calls[0]
	if nodeCall.Seq != 1 || nodeCall.Node != "node-a" || nodeCall.Method != "NodeExpandVolume" ||
		nodeCall.VolumeID != "pvc-1" || nodeCall.Path != "/target" || nodeCall.RequiredBytes != requestedBytes ||
		nodeCall.ResponseBytes != 0 || !nodeCall.Succeeded() {
		t.Errorf("unexpected node call %+v", nodeCall)
	}
	controllerCall := calls[1]
	if controllerCall.Node != ControllerNode || controllerCall.Code != codes.Internal || controllerCall.Succeeded() || controllerCall.Error == "" {
		t.Errorf("unexpected controller call %+v", controllerCall)
	}
}

func TestShellQuote(t *testing.T) {
	if got, want := shellQuote("a'b"), `'a'\''b'`; got != want {
		t.Errorf("expected %s, got %s", want, got)
	}
}
