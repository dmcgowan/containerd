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

package rootfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	apitypes "github.com/containerd/containerd/api/types"
	"github.com/containerd/log"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"

	"github.com/containerd/containerd/v2/cmd/containerd-shim-erofsfuse-v2/internal/erofsfuse"
	"github.com/containerd/containerd/v2/cmd/containerd-shim-erofsfuse-v2/internal/layered"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/pkg/blockfill"
)

// Mode selects how a rootfs is assembled.
type Mode string

const (
	// ModeAuto serves the layers over FUSE, and copies them into the rootfs
	// when FUSE cannot be mounted.
	ModeAuto Mode = "auto"
	// ModeFUSE serves the layers over FUSE and fails when it cannot.
	ModeFUSE Mode = "fuse"
	// ModeCopy copies the merged layers into the rootfs directory. It needs
	// no mount privilege, but reads every file up front and discards the
	// snapshot's upper directory: writes go to the rootfs directory and are
	// lost when the container is deleted.
	ModeCopy Mode = "copy"
)

// Mounter assembles container rootfs from EROFS layer mounts.
type Mounter struct {
	Mode Mode

	mu     sync.Mutex
	active map[string]*active
}

type active struct {
	closers []io.Closer
	server  *fuse.Server
	// copied is set when the layers were copied into the rootfs directory,
	// which the bundle cleanup expects to find empty.
	copied bool
}

func (a *active) close() {
	for _, c := range a.closers {
		c.Close()
	}
	a.closers = nil
}

// MountRootfs mounts an EROFS layer chain at rootfs. Other mounts are
// returned unchanged.
func (m *Mounter) MountRootfs(ctx context.Context, mounts []*apitypes.Mount, rootfs, workdir string) (_ []*apitypes.Mount, retErr error) {
	plan, ok, err := ParsePlan(mounts)
	if err != nil {
		return nil, err
	}
	if !ok {
		return mounts, nil
	}
	a := &active{}
	defer func() {
		if retErr != nil {
			a.close()
		}
	}()
	var layers []*layered.Layer
	for _, spec := range plan.Lowers {
		l, err := openLayer(ctx, spec, a)
		if err != nil {
			return nil, err
		}
		layers = append(layers, l)
	}
	view, err := layered.New(layers...)
	if err != nil {
		return nil, err
	}

	mode := m.Mode
	if mode == "" {
		mode = ModeAuto
	}
	if mode != ModeCopy {
		err := mountFUSE(ctx, a, view, plan, rootfs, workdir)
		if err == nil {
			m.track(rootfs, a)
			return nil, nil
		}
		if mode == ModeFUSE {
			return nil, err
		}
		log.G(ctx).WithError(err).Warn("erofsfuse: cannot serve the rootfs over FUSE; copying the layers into the rootfs directory instead")
	}
	if err := Copy(ctx, view, rootfs); err != nil {
		return nil, fmt.Errorf("erofsfuse: copy layers into rootfs: %w", err)
	}
	if plan.Upper != "" {
		log.G(ctx).WithField("upperdir", plan.Upper).Warn("erofsfuse: rootfs copied without an overlay; writes are not kept in the snapshot")
	}
	// The layers are no longer read.
	a.close()
	a.copied = true
	m.track(rootfs, a)
	return nil, nil
}

func (m *Mounter) track(rootfs string, a *active) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		m.active = map[string]*active{}
	}
	m.active[rootfs] = a
}

// UnmountRootfs stops serving the layers of rootfs.
func (m *Mounter) UnmountRootfs(ctx context.Context, rootfs string) error {
	m.mu.Lock()
	a, ok := m.active[rootfs]
	delete(m.active, rootfs)
	m.mu.Unlock()
	if !ok {
		return nil
	}
	var errs []error
	if a.server != nil {
		// The overlay or bind mount over the FUSE mount is normally gone
		// already: the init process unmounts the rootfs on delete.
		if err := unix.Unmount(rootfs, unix.MNT_DETACH); err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
			errs = append(errs, fmt.Errorf("unmount %s: %w", rootfs, err))
		}
		if err := a.server.Unmount(); err != nil {
			errs = append(errs, fmt.Errorf("unmount fuse: %w", err))
		}
	}
	a.close()
	if a.copied {
		if err := removeContents(rootfs); err != nil {
			errs = append(errs, fmt.Errorf("remove copied rootfs: %w", err))
		}
	}
	return errors.Join(errs...)
}

// removeContents removes everything inside dir, including read-only
// directories, leaving dir itself.
func removeContents(dir string) error {
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			os.Chmod(p, 0o700)
		}
		return nil
	})
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range ents {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func openLayer(ctx context.Context, spec LayerSpec, a *active) (*layered.Layer, error) {
	if spec.Lazy {
		// The container reads the layer after the request that mounts it
		// returns; the session ends when the rootfs is unmounted.
		src, err := blockfill.Open(context.WithoutCancel(ctx), spec.Path)
		if err != nil {
			return nil, err
		}
		a.closers = append(a.closers, src)
		log.G(ctx).WithField("path", spec.Path).WithField("size", src.Size()).WithField("complete", src.Complete()).
			Info("erofsfuse: opened lazily filled layer")
		return layered.NewLayer(src)
	}
	f, err := os.Open(spec.Path)
	if err != nil {
		return nil, err
	}
	a.closers = append(a.closers, f)
	var devices []io.ReaderAt
	for _, d := range spec.Devices {
		df, err := os.Open(d)
		if err != nil {
			return nil, err
		}
		a.closers = append(a.closers, df)
		devices = append(devices, df)
	}
	return layered.NewLayer(f, devices...)
}

func mountFUSE(ctx context.Context, a *active, view *layered.View, plan *Plan, rootfs, workdir string) error {
	if _, err := os.Stat("/dev/fuse"); err != nil {
		return fmt.Errorf("fuse unavailable: %w", err)
	}
	lower := filepath.Join(workdir, "erofs")
	if err := os.MkdirAll(lower, 0o755); err != nil {
		return err
	}
	srv, err := erofsfuse.Mount(lower, view)
	if err != nil {
		return fmt.Errorf("mount fuse at %s: %w", lower, err)
	}
	m := mount.Mount{Type: "bind", Source: lower, Options: []string{"rbind", "ro"}}
	if plan.Upper != "" {
		m = mount.Mount{
			Type:    "overlay",
			Source:  "overlay",
			Options: append([]string{"lowerdir=" + lower, "upperdir=" + plan.Upper, "workdir=" + plan.Work}, plan.Options...),
		}
	}
	if err := m.Mount(rootfs); err != nil {
		srv.Unmount()
		return fmt.Errorf("mount %s over fuse: %w", m.Type, err)
	}
	a.server = srv
	log.G(ctx).WithField("rootfs", rootfs).WithField("type", m.Type).Info("erofsfuse: serving rootfs over FUSE")
	return nil
}
