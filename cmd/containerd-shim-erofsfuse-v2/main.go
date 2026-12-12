//go:build linux

/*
   Copyright The containerd Authors.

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

// containerd-shim-erofsfuse-v2 is the runc shim with EROFS layers served
// from the shim over FUSE. Lazily filled layers are read through the
// BlockFill service, so a container starts before its image is fully
// downloaded, and no loop device or kernel EROFS support is needed.
package main

import (
	"context"
	"os"

	bootapi "github.com/containerd/containerd/api/runtime/bootstrap/v1"
	"github.com/containerd/containerd/api/types"

	"github.com/containerd/containerd/v2/cmd/containerd-shim-erofsfuse-v2/internal/rootfs"
	"github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/manager"
	"github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/runc"
	_ "github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/task/plugin"
	"github.com/containerd/containerd/v2/pkg/shim"
)

// modeEnv selects how the rootfs is assembled; see rootfs.Mode.
const modeEnv = "CONTAINERD_EROFSFUSE_MODE"

func main() {
	runc.SetRootfsMounter(&rootfs.Mounter{Mode: rootfs.Mode(os.Getenv(modeEnv))})
	shim.RunShim(context.Background(), &shimManager{Shim: manager.NewShimManager("io.containerd.erofsfuse.v2")})
}

// shimManager is the runc shim manager reporting this shim's mount
// capabilities.
type shimManager struct {
	shim.Shim
}

// Start starts the shim and reports that it mounts block layers itself,
// together with the format and mkdir transforms of the chains built on them.
func (m *shimManager) Start(ctx context.Context, params *bootapi.BootstrapParams) (*bootapi.BootstrapResult, error) {
	result, err := m.Shim.Start(ctx, params)
	if err != nil {
		return nil, err
	}
	// Replace the runc manager's mount capabilities, which depend on loop
	// devices this shim does not use.
	var exts []*bootapi.Extension
	for _, e := range result.GetExtensions() {
		if !e.GetValue().MessageIs(&types.MountCapabilities{}) {
			exts = append(exts, e)
		}
	}
	result.Extensions = exts
	if err := result.AddExtension(&types.MountCapabilities{
		Types:      []string{"block", "erofs"},
		Transforms: []string{"format", "mkdir"},
	}); err != nil {
		return nil, err
	}
	return result, nil
}
