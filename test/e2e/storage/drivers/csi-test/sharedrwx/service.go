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

// Package sharedrwx implements a CSI driver for e2e tests that publishes the
// same volume on several nodes from one shared backing directory.
//
// The gRPC services run inside the e2e.test binary. Every file system or
// device operation is a shell script executed in a helper container which
// sees the shared backing directory and, for node services, the kubelet
// directories of its node. Filesystem volumes are subdirectories that are
// bind-mounted onto the kubelet publish target. Block volumes are sparse
// files that each node attaches to its own loop device.
//
// Capacity is simulated: the controller reports capacity rounded according
// to Settings, independent of the space available in the backing directory.
package sharedrwx

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"strings"
	"sync"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// DefaultCapacityBytes is used when CreateVolume does not request a size.
const DefaultCapacityBytes = 32 * 1024 * 1024

// Executor runs a shell script and returns its trimmed standard output.
type Executor interface {
	Run(ctx context.Context, script string) (string, error)
}

// Settings are the knobs a test can turn while the driver is running.
type Settings struct {
	// CapacityRoundingBytes rounds provisioned and expanded capacity up to
	// a multiple of this value. Values below 1 disable rounding.
	CapacityRoundingBytes int64
	// NodeExpansionRequired is returned by ControllerExpandVolume.
	NodeExpansionRequired bool
	// NodeReportsCapacity makes NodeExpandVolume return the rounded capacity.
	// The capacity is omitted from the response otherwise.
	NodeReportsCapacity bool
	// NodeExpandFailAboveBytes makes NodeExpandVolume fail with
	// InvalidArgument for larger requests. Zero disables the failure.
	NodeExpandFailAboveBytes int64
}

func (s Settings) roundUp(bytes int64) int64 {
	if s.CapacityRoundingBytes < 1 || bytes%s.CapacityRoundingBytes == 0 {
		return bytes
	}
	return (bytes/s.CapacityRoundingBytes + 1) * s.CapacityRoundingBytes
}

// Controls holds Settings that are shared by the controller and all node
// services and may change while gRPC calls are in flight.
type Controls struct {
	mutex    sync.Mutex
	settings Settings
}

// NewControls returns Controls initialized with the given settings.
func NewControls(settings Settings) *Controls {
	return &Controls{settings: settings}
}

// Get returns the current settings.
func (c *Controls) Get() Settings {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.settings
}

// Update changes the settings atomically.
func (c *Controls) Update(update func(*Settings)) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	update(&c.settings)
}

// Config is shared by the controller and node services of one driver instance.
type Config struct {
	DriverName string
	// BackingDir is the shared directory as seen by the helper containers.
	BackingDir string
	// DisableControllerExpansion removes the EXPAND_VOLUME controller
	// capability so that the external-resizer performs node-only expansion.
	DisableControllerExpansion bool
	Controls                   *Controls
}

var volumeIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

func (c Config) backingPaths(volumeID string) (dir, image string, err error) {
	if !volumeIDPattern.MatchString(volumeID) {
		return "", "", status.Errorf(codes.InvalidArgument, "invalid volume ID %q", volumeID)
	}
	return path.Join(c.BackingDir, volumeID), path.Join(c.BackingDir, volumeID+".img"), nil
}

type identity struct {
	csi.UnimplementedIdentityServer
	driverName string
}

func (i *identity) GetPluginInfo(context.Context, *csi.GetPluginInfoRequest) (*csi.GetPluginInfoResponse, error) {
	return &csi.GetPluginInfoResponse{Name: i.driverName, VendorVersion: "0.1.0"}, nil
}

func (i *identity) GetPluginCapabilities(context.Context, *csi.GetPluginCapabilitiesRequest) (*csi.GetPluginCapabilitiesResponse, error) {
	return &csi.GetPluginCapabilitiesResponse{
		Capabilities: []*csi.PluginCapability{
			{Type: &csi.PluginCapability_Service_{Service: &csi.PluginCapability_Service{Type: csi.PluginCapability_Service_CONTROLLER_SERVICE}}},
			{Type: &csi.PluginCapability_VolumeExpansion_{VolumeExpansion: &csi.PluginCapability_VolumeExpansion{Type: csi.PluginCapability_VolumeExpansion_ONLINE}}},
		},
	}, nil
}

func (i *identity) Probe(context.Context, *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	return &csi.ProbeResponse{Ready: wrapperspb.Bool(true)}, nil
}

// Controller implements the CSI identity and controller services. It also
// answers NodeGetCapabilities because the external-resizer asks the
// controller endpoint whether node-only expansion is possible.
type Controller struct {
	identity
	csi.UnimplementedControllerServer
	csi.UnimplementedNodeServer
	config Config
	exec   Executor
}

// NewController returns a controller whose executor sees the backing directory.
func NewController(config Config, exec Executor) *Controller {
	return &Controller{identity: identity{driverName: config.DriverName}, config: config, exec: exec}
}

func (c *Controller) ControllerGetCapabilities(context.Context, *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	rpcs := []csi.ControllerServiceCapability_RPC_Type{csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME}
	if !c.config.DisableControllerExpansion {
		rpcs = append(rpcs, csi.ControllerServiceCapability_RPC_EXPAND_VOLUME)
	}
	resp := &csi.ControllerGetCapabilitiesResponse{}
	for _, rpc := range rpcs {
		resp.Capabilities = append(resp.Capabilities, &csi.ControllerServiceCapability{
			Type: &csi.ControllerServiceCapability_Rpc{Rpc: &csi.ControllerServiceCapability_RPC{Type: rpc}},
		})
	}
	return resp, nil
}

func (c *Controller) NodeGetCapabilities(context.Context, *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return nodeCapabilities(), nil
}

func (c *Controller) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume name is required")
	}
	if len(req.GetVolumeCapabilities()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "volume capabilities are required")
	}
	dir, image, err := c.config.backingPaths(req.GetName())
	if err != nil {
		return nil, err
	}
	required := req.GetCapacityRange().GetRequiredBytes()
	if required == 0 {
		required = DefaultCapacityBytes
	}
	capacity := c.config.Controls.Get().roundUp(required)

	script := fmt.Sprintf("mkdir -p %s", shellQuote(dir))
	if isBlock(req.GetVolumeCapabilities()...) {
		script = fmt.Sprintf("[ -e %[1]s ] || truncate -s %[2]d %[1]s", shellQuote(image), capacity)
	}
	if _, err := c.exec.Run(ctx, script); err != nil {
		return nil, status.Errorf(codes.Internal, "creating backing storage for %s: %v", req.GetName(), err)
	}
	return &csi.CreateVolumeResponse{Volume: &csi.Volume{VolumeId: req.GetName(), CapacityBytes: capacity}}, nil
}

func (c *Controller) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	dir, image, err := c.config.backingPaths(req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	if _, err := c.exec.Run(ctx, fmt.Sprintf("rm -rf %s %s", shellQuote(dir), shellQuote(image))); err != nil {
		return nil, status.Errorf(codes.Internal, "deleting backing storage for %s: %v", req.GetVolumeId(), err)
	}
	return &csi.DeleteVolumeResponse{}, nil
}

func (c *Controller) ValidateVolumeCapabilities(ctx context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	if _, _, err := c.config.backingPaths(req.GetVolumeId()); err != nil {
		return nil, err
	}
	return &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{VolumeCapabilities: req.GetVolumeCapabilities()},
	}, nil
}

func (c *Controller) ControllerExpandVolume(ctx context.Context, req *csi.ControllerExpandVolumeRequest) (*csi.ControllerExpandVolumeResponse, error) {
	if c.config.DisableControllerExpansion {
		return nil, status.Error(codes.Unimplemented, "controller expansion is disabled")
	}
	dir, image, err := c.config.backingPaths(req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	settings := c.config.Controls.Get()
	capacity := settings.roundUp(req.GetCapacityRange().GetRequiredBytes())

	// Block volumes grow their backing file. Filesystem volumes only change
	// the reported capacity.
	script := fmt.Sprintf(`if [ -f %[1]s ]; then
  [ "$(stat -c %%s %[1]s)" -ge %[3]d ] || truncate -s %[3]d %[1]s
elif [ ! -d %[2]s ]; then
  echo missing
fi`, shellQuote(image), shellQuote(dir), capacity)
	out, err := c.exec.Run(ctx, script)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "expanding backing storage for %s: %v", req.GetVolumeId(), err)
	}
	if out == "missing" {
		return nil, status.Errorf(codes.NotFound, "volume %s does not exist", req.GetVolumeId())
	}
	return &csi.ControllerExpandVolumeResponse{CapacityBytes: capacity, NodeExpansionRequired: settings.NodeExpansionRequired}, nil
}

// Node implements the CSI identity and node services for one node.
type Node struct {
	identity
	csi.UnimplementedNodeServer
	config Config
	nodeID string
	exec   Executor

	mutex sync.Mutex
	// loopDevices maps volume ID and publish target to the loop device
	// which this node attached for a block volume.
	loopDevices map[string]map[string]string
}

// NewNode returns a node service whose executor sees the backing directory
// and the kubelet directories of the node with the given ID.
func NewNode(config Config, nodeID string, exec Executor) *Node {
	return &Node{
		identity:    identity{driverName: config.DriverName},
		config:      config,
		nodeID:      nodeID,
		exec:        exec,
		loopDevices: map[string]map[string]string{},
	}
}

func nodeCapabilities() *csi.NodeGetCapabilitiesResponse {
	return &csi.NodeGetCapabilitiesResponse{
		Capabilities: []*csi.NodeServiceCapability{{
			Type: &csi.NodeServiceCapability_Rpc{Rpc: &csi.NodeServiceCapability_RPC{Type: csi.NodeServiceCapability_RPC_EXPAND_VOLUME}},
		}},
	}
}

func (n *Node) NodeGetCapabilities(context.Context, *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return nodeCapabilities(), nil
}

func (n *Node) NodeGetInfo(context.Context, *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{NodeId: n.nodeID}, nil
}

func (n *Node) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	dir, image, err := n.config.backingPaths(req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	target := req.GetTargetPath()
	if target == "" {
		return nil, status.Error(codes.InvalidArgument, "target path is required")
	}
	if req.GetVolumeCapability() == nil {
		return nil, status.Error(codes.InvalidArgument, "volume capability is required")
	}
	if isBlock(req.GetVolumeCapability()) {
		return n.publishBlock(ctx, req.GetVolumeId(), image, target)
	}

	script := fmt.Sprintf(`set -e
[ -d %[1]s ] || { echo "backing directory %[1]s is missing" >&2; exit 1; }
mkdir -p %[2]s
mountpoint -q %[2]s || mount --bind %[1]s %[2]s`, shellQuote(dir), shellQuote(target))
	if req.GetReadonly() {
		script += fmt.Sprintf("\nmount -o remount,bind,ro %s", shellQuote(target))
	}
	if _, err := n.exec.Run(ctx, script); err != nil {
		return nil, status.Errorf(codes.Internal, "publishing %s at %s: %v", req.GetVolumeId(), target, err)
	}
	return &csi.NodePublishVolumeResponse{}, nil
}

func (n *Node) publishBlock(ctx context.Context, volumeID, image, target string) (*csi.NodePublishVolumeResponse, error) {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	if _, ok := n.loopDevices[volumeID][target]; ok {
		return &csi.NodePublishVolumeResponse{}, nil
	}

	// The node's /dev is static inside a kind node, so a free loop device
	// may need a device node. Other processes can grab the same device
	// between "losetup -f" and attaching it, hence the retries.
	script := fmt.Sprintf(`set -e
[ -f %[1]s ] || { echo "backing file %[1]s is missing" >&2; exit 1; }
dev=""
for i in 1 2 3 4 5; do
  candidate=$(losetup -f)
  [ -b "$candidate" ] || mknod "$candidate" b 7 "${candidate#/dev/loop}"
  if losetup "$candidate" %[1]s; then dev=$candidate; break; fi
  sleep 1
done
[ -n "$dev" ] || { echo "no free loop device" >&2; exit 1; }
mkdir -p "$(dirname %[2]s)"
[ -e %[2]s ] || touch %[2]s
mount --bind "$dev" %[2]s || { losetup -d "$dev"; exit 1; }
echo "$dev"`, shellQuote(image), shellQuote(target))
	device, err := n.exec.Run(ctx, script)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "publishing block volume %s at %s: %v", volumeID, target, err)
	}
	if n.loopDevices[volumeID] == nil {
		n.loopDevices[volumeID] = map[string]string{}
	}
	n.loopDevices[volumeID][target] = device
	return &csi.NodePublishVolumeResponse{}, nil
}

func (n *Node) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	if _, _, err := n.config.backingPaths(req.GetVolumeId()); err != nil {
		return nil, err
	}
	target := req.GetTargetPath()
	if target == "" {
		return nil, status.Error(codes.InvalidArgument, "target path is required")
	}

	n.mutex.Lock()
	defer n.mutex.Unlock()
	device := n.loopDevices[req.GetVolumeId()][target]

	// Never remove the target recursively: while still mounted, it is the
	// shared backing directory.
	script := fmt.Sprintf(`set -e
if mountpoint -q %[1]s; then umount %[1]s; fi
if [ -d %[1]s ]; then rmdir %[1]s; else rm -f %[1]s; fi`, shellQuote(target))
	if device != "" {
		script += fmt.Sprintf("\nlosetup -d %s", shellQuote(device))
	}
	if _, err := n.exec.Run(ctx, script); err != nil {
		return nil, status.Errorf(codes.Internal, "unpublishing %s from %s: %v", req.GetVolumeId(), target, err)
	}
	delete(n.loopDevices[req.GetVolumeId()], target)
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

func (n *Node) NodeExpandVolume(ctx context.Context, req *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	if _, _, err := n.config.backingPaths(req.GetVolumeId()); err != nil {
		return nil, err
	}
	if req.GetVolumePath() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume path is required")
	}
	settings := n.config.Controls.Get()
	required := req.GetCapacityRange().GetRequiredBytes()
	if settings.NodeExpandFailAboveBytes > 0 && required > settings.NodeExpandFailAboveBytes {
		return nil, status.Errorf(codes.InvalidArgument, "requested %d bytes, node expansion is limited to %d bytes", required, settings.NodeExpandFailAboveBytes)
	}

	var err error
	if isBlock(req.GetVolumeCapability()) {
		err = n.refreshLoopDevices(ctx, req.GetVolumeId())
	} else {
		err = n.checkMounted(ctx, req.GetVolumePath())
	}
	if err != nil {
		return nil, err
	}

	resp := &csi.NodeExpandVolumeResponse{}
	if settings.NodeReportsCapacity {
		resp.CapacityBytes = settings.roundUp(required)
	}
	return resp, nil
}

func (n *Node) checkMounted(ctx context.Context, volumePath string) error {
	out, err := n.exec.Run(ctx, fmt.Sprintf("mountpoint -q %s && echo mounted || echo missing", shellQuote(volumePath)))
	if err != nil {
		return status.Errorf(codes.Internal, "checking %s: %v", volumePath, err)
	}
	if out != "mounted" {
		return status.Errorf(codes.NotFound, "volume path %s is not mounted", volumePath)
	}
	return nil
}

// refreshLoopDevices re-reads the backing file size for all loop devices
// this node attached for the volume. Loop devices of other nodes keep their
// old size, so a missed NodeExpandVolume call stays visible inside the pod.
func (n *Node) refreshLoopDevices(ctx context.Context, volumeID string) error {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	devices := n.loopDevices[volumeID]
	if len(devices) == 0 {
		return status.Errorf(codes.NotFound, "volume %s is not published on node %s", volumeID, n.nodeID)
	}
	var script strings.Builder
	script.WriteString("set -e")
	for _, device := range devices {
		fmt.Fprintf(&script, "\nlosetup -c %s", shellQuote(device))
	}
	if _, err := n.exec.Run(ctx, script.String()); err != nil {
		return status.Errorf(codes.Internal, "refreshing loop devices of %s: %v", volumeID, err)
	}
	return nil
}

func isBlock(capabilities ...*csi.VolumeCapability) bool {
	for _, capability := range capabilities {
		if capability.GetBlock() != nil {
			return true
		}
	}
	return false
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
