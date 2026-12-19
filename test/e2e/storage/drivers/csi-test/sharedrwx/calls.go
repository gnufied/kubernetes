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
	"encoding/json"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
)

// ControllerNode is the Call.Node value of calls handled by the controller.
const ControllerNode = ""

// Call is one completed controller or node gRPC call.
type Call struct {
	// Seq orders calls by completion across all services of a driver.
	Seq    int64     `json:"seq"`
	Time   time.Time `json:"time"`
	Node   string    `json:"node,omitempty"`
	Method string    `json:"method"`

	VolumeID string `json:"volumeID,omitempty"`
	// Path is the target path of publish calls and the volume path of NodeExpandVolume.
	Path          string `json:"path,omitempty"`
	RequiredBytes int64  `json:"requiredBytes,omitempty"`
	// ResponseBytes is the capacity returned by the driver, zero when omitted.
	ResponseBytes         int64 `json:"responseBytes,omitempty"`
	NodeExpansionRequired bool  `json:"nodeExpansionRequired,omitempty"`

	Code  codes.Code `json:"code"`
	Error string     `json:"error,omitempty"`
}

// Succeeded returns true if the call returned without error.
func (c Call) Succeeded() bool {
	return c.Code == codes.OK
}

// Recorder keeps all controller and node calls of one driver instance.
type Recorder struct {
	mutex sync.Mutex
	calls []Call
}

// Calls returns a copy of all recorded calls in completion order.
func (r *Recorder) Calls() []Call {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return append([]Call(nil), r.calls...)
}

// LastSeq returns the sequence number of the latest call, zero if there is none.
func (r *Recorder) LastSeq() int64 {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return int64(len(r.calls))
}

func (r *Recorder) add(call Call) Call {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	call.Seq = int64(len(r.calls) + 1)
	r.calls = append(r.calls, call)
	return call
}

// Interceptor records every non-identity call handled by the service of
// the given node. Use ControllerNode for the controller.
func (r *Recorder) Interceptor(node string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		resp, err := handler(ctx, req)
		if strings.HasPrefix(info.FullMethod, "/csi.v1.Identity/") {
			return resp, err
		}
		call := newCall(node, path.Base(info.FullMethod), req, resp, err)
		call = r.add(call)
		if data, jsonErr := json.Marshal(call); jsonErr == nil {
			klog.Infof("sharedRWXCall: %s", data)
		}
		return resp, err
	}
}

func newCall(node, method string, req, resp any, err error) Call {
	call := Call{Time: time.Now(), Node: node, Method: method, Code: status.Code(err)}
	if err != nil {
		call.Error = err.Error()
	}
	switch req := req.(type) {
	case *csi.CreateVolumeRequest:
		call.RequiredBytes = req.GetCapacityRange().GetRequiredBytes()
		if resp, ok := resp.(*csi.CreateVolumeResponse); ok {
			call.VolumeID = resp.GetVolume().GetVolumeId()
			call.ResponseBytes = resp.GetVolume().GetCapacityBytes()
		}
	case *csi.DeleteVolumeRequest:
		call.VolumeID = req.GetVolumeId()
	case *csi.ControllerExpandVolumeRequest:
		call.VolumeID = req.GetVolumeId()
		call.RequiredBytes = req.GetCapacityRange().GetRequiredBytes()
		if resp, ok := resp.(*csi.ControllerExpandVolumeResponse); ok {
			call.ResponseBytes = resp.GetCapacityBytes()
			call.NodeExpansionRequired = resp.GetNodeExpansionRequired()
		}
	case *csi.NodePublishVolumeRequest:
		call.VolumeID = req.GetVolumeId()
		call.Path = req.GetTargetPath()
	case *csi.NodeUnpublishVolumeRequest:
		call.VolumeID = req.GetVolumeId()
		call.Path = req.GetTargetPath()
	case *csi.NodeExpandVolumeRequest:
		call.VolumeID = req.GetVolumeId()
		call.Path = req.GetVolumePath()
		call.RequiredBytes = req.GetCapacityRange().GetRequiredBytes()
		if resp, ok := resp.(*csi.NodeExpandVolumeResponse); ok {
			call.ResponseBytes = resp.GetCapacityBytes()
		}
	}
	return call
}
