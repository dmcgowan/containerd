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

// Package erofsfuse serves a layered EROFS view as a read-only FUSE
// filesystem from inside the shim process.
package erofsfuse

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"slices"
	"syscall"
	"time"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/containerd/containerd/v2/cmd/containerd-shim-erofsfuse-v2/internal/layered"
)

// Mount serves view at dir and returns the server. The caller unmounts with
// Server.Unmount. The mount is made with mount(2) when the process may do
// so, and with the fusermount helper otherwise.
func Mount(dir string, view *layered.View) (*fuse.Server, error) {
	root, err := view.Root()
	if err != nil {
		return nil, err
	}
	timeout := time.Hour // the tree never changes
	return gofs.Mount(dir, &node{view: view, entry: root}, &gofs.Options{
		MountOptions: fuse.MountOptions{
			FsName:      "erofs",
			Name:        "erofsfuse",
			DirectMount: true,
			// Lets a container whose processes run as other users, for
			// example in a user namespace, read the mount.
			AllowOther:   true,
			Options:      []string{"ro", "default_permissions"},
			MaxReadAhead: 1 << 20,
		},
		EntryTimeout:    &timeout,
		AttrTimeout:     &timeout,
		NegativeTimeout: &timeout,
	})
}

type node struct {
	gofs.Inode
	view  *layered.View
	entry *layered.Entry
}

var (
	_ gofs.NodeLookuper    = (*node)(nil)
	_ gofs.NodeReaddirer   = (*node)(nil)
	_ gofs.NodeGetattrer   = (*node)(nil)
	_ gofs.NodeOpener      = (*node)(nil)
	_ gofs.NodeReader      = (*node)(nil)
	_ gofs.NodeReadlinker  = (*node)(nil)
	_ gofs.NodeGetxattrer  = (*node)(nil)
	_ gofs.NodeListxattrer = (*node)(nil)
)

func toErrno(err error) syscall.Errno {
	var errno syscall.Errno
	switch {
	case err == nil:
		return 0
	case errors.As(err, &errno):
		return errno
	case errors.Is(err, fs.ErrNotExist):
		return syscall.ENOENT
	case errors.Is(err, fs.ErrInvalid):
		return syscall.ENOTDIR
	default:
		return syscall.EIO
	}
}

// fileType returns the S_IF* bits for mode.
func fileType(mode fs.FileMode) uint32 {
	switch {
	case mode.IsDir():
		return syscall.S_IFDIR
	case mode&fs.ModeSymlink != 0:
		return syscall.S_IFLNK
	case mode&fs.ModeCharDevice != 0:
		return syscall.S_IFCHR
	case mode&fs.ModeDevice != 0:
		return syscall.S_IFBLK
	case mode&fs.ModeNamedPipe != 0:
		return syscall.S_IFIFO
	case mode&fs.ModeSocket != 0:
		return syscall.S_IFSOCK
	default:
		return syscall.S_IFREG
	}
}

func unixMode(mode fs.FileMode) uint32 {
	m := fileType(mode) | uint32(mode.Perm())
	if mode&fs.ModeSetuid != 0 {
		m |= syscall.S_ISUID
	}
	if mode&fs.ModeSetgid != 0 {
		m |= syscall.S_ISGID
	}
	if mode&fs.ModeSticky != 0 {
		m |= syscall.S_ISVTX
	}
	return m
}

func fillAttr(e *layered.Entry, out *fuse.Attr) {
	fi := e.Info
	out.Ino = e.Ino()
	out.Mode = unixMode(fi.Mode())
	out.Size = uint64(fi.Size())
	out.Blocks = (out.Size + 511) / 512
	out.Blksize = 4096
	mtime := fi.ModTime()
	out.SetTimes(&mtime, &mtime, &mtime)
	out.Nlink = 1
	if n, ok := fi.(interface{ Nlink() uint64 }); ok && n.Nlink() > 0 {
		out.Nlink = uint32(n.Nlink())
	}
	if o, ok := fi.(interface {
		UID() uint32
		GID() uint32
	}); ok {
		out.Uid, out.Gid = o.UID(), o.GID()
	}
	if r, ok := fi.(interface{ Rdev() uint64 }); ok {
		out.Rdev = uint32(r.Rdev())
	}
}

func (n *node) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	e, err := n.view.Lookup(n.entry, name)
	if err != nil {
		return nil, toErrno(err)
	}
	fillAttr(e, &out.Attr)
	child := &node{view: n.view, entry: e}
	return n.NewInode(ctx, child, gofs.StableAttr{Mode: fileType(e.Info.Mode()), Ino: e.Ino()}), 0
}

func (n *node) Readdir(ctx context.Context) (gofs.DirStream, syscall.Errno) {
	ents, err := n.view.ReadDir(n.entry)
	if err != nil {
		return nil, toErrno(err)
	}
	out := make([]fuse.DirEntry, 0, len(ents))
	for _, e := range ents {
		out = append(out, fuse.DirEntry{Name: e.Name, Mode: fileType(e.Info.Mode()), Ino: e.Ino()})
	}
	return gofs.NewListDirStream(out), 0
}

func (n *node) Getattr(ctx context.Context, f gofs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	fillAttr(n.entry, &out.Attr)
	return 0
}

func (n *node) Open(ctx context.Context, flags uint32) (gofs.FileHandle, uint32, syscall.Errno) {
	if flags&(syscall.O_WRONLY|syscall.O_RDWR|syscall.O_TRUNC|syscall.O_APPEND) != 0 {
		return nil, 0, syscall.EROFS
	}
	return nil, fuse.FOPEN_KEEP_CACHE, 0
}

func (n *node) Read(ctx context.Context, f gofs.FileHandle, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	m, err := n.view.ReadAt(n.entry, dest, off)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, toErrno(err)
	}
	return fuse.ReadResultData(dest[:m]), 0
}

func (n *node) Readlink(ctx context.Context) ([]byte, syscall.Errno) {
	target, err := n.view.ReadLink(n.entry)
	if err != nil {
		return nil, toErrno(err)
	}
	return []byte(target), 0
}

func (n *node) Getxattr(ctx context.Context, attr string, dest []byte) (uint32, syscall.Errno) {
	v, ok := n.entry.Xattrs()[attr]
	if !ok {
		return 0, syscall.ENODATA
	}
	if len(dest) < len(v) {
		return uint32(len(v)), syscall.ERANGE
	}
	return uint32(copy(dest, v)), 0
}

func (n *node) Listxattr(ctx context.Context, dest []byte) (uint32, syscall.Errno) {
	var names []string
	for k := range n.entry.Xattrs() {
		names = append(names, k)
	}
	slices.Sort(names)
	var buf []byte
	for _, k := range names {
		buf = append(append(buf, k...), 0)
	}
	if len(dest) < len(buf) {
		return uint32(len(buf)), syscall.ERANGE
	}
	return uint32(copy(dest, buf)), 0
}
