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

// Package block registers an fsview.FSHandler for `type="block"` mounts,
// the lazily filled EROFS images served by the block mount handler. The
// spec builder (pkg/oci/spec_opts.go:withReadonlyFS) uses it to resolve
// users and groups from /etc/passwd and /etc/group without mounting the
// image.
//
// A mount marked with the BlockFill option is read through the socket next
// to its source, so every range
// read is filled first. Other block mounts are read directly.
//
// If the image cannot be opened as EROFS, the handler returns
// errdefs.ErrNotImplemented and the spec builder falls back to mounting.
package block

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/internal/fsview"
	"github.com/containerd/containerd/v2/pkg/blockfill"
	"github.com/containerd/errdefs"
	"github.com/erofs/go-erofs"
)

// MountType is the mount entry type this handler claims.  Matches
// plugins/mount/block.MountType.
const MountType = "block"

func init() {
	fsview.Register(fsview.FSHandler{
		HandleMount: handleMount,
		Getxattr:    getxattr,
		IsWhiteout:  isWhiteout,
	})
}

// handleMount opens the image of a block mount as an EROFS file system.
func handleMount(m mount.Mount) (fsview.View, error) {
	if m.Type != MountType {
		return nil, errdefs.ErrNotImplemented
	}

	var (
		ra io.ReaderAt
		c  io.Closer
	)
	if blockfill.Enabled(m.Options) {
		// fsview has no context; a read waits while the daemon is down.
		src, err := blockfill.Open(context.Background(), m.Source)
		if err != nil {
			return nil, errdefs.ErrNotImplemented
		}
		ra, c = src, src
	} else {
		f, err := os.Open(m.Source)
		if err != nil {
			return nil, errdefs.ErrNotImplemented
		}
		ra, c = f, f
	}

	efs, err := erofs.Open(ra)
	if err != nil {
		c.Close()
		return nil, errdefs.ErrNotImplemented
	}

	rlfs, ok := efs.(fs.ReadLinkFS)
	if !ok {
		c.Close()
		return nil, fmt.Errorf("block fsview: filesystem does not implement fs.ReadLinkFS: %w", errdefs.ErrNotImplemented)
	}

	return &blockView{
		ReadLinkFS: rlfs,
		closers:    []io.Closer{c},
	}, nil
}

type blockView struct {
	fs.ReadLinkFS
	closers []io.Closer
}

func (v *blockView) Close() error {
	var errs []error
	for _, c := range v.closers {
		errs = append(errs, c.Close())
	}
	return errors.Join(errs...)
}

// getxattr mirrors the erofs fsview handler — go-erofs returns
// *erofs.Stat via fs.FileInfo.Sys(), and Xattrs is a map[string]string
// on that struct.
func getxattr(f fs.File, name string) (string, bool) {
	fi, err := f.Stat()
	if err != nil {
		return "", false
	}
	estatfi, ok := fi.Sys().(*erofs.Stat)
	if !ok {
		return "", false
	}
	val, ok := estatfi.Xattrs[name]
	return val, ok
}

// isWhiteout: EROFS encodes overlay whiteouts as character devices
// with rdev == 0.  Same semantics as the existing erofs fsview handler.
func isWhiteout(fi fs.FileInfo) bool {
	if (fi.Mode() & fs.ModeCharDevice) == 0 {
		return false
	}
	estatfi, ok := fi.Sys().(*erofs.Stat)
	if !ok {
		return false
	}
	return estatfi.Rdev == 0
}
