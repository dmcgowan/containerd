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

package erofsfuse

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	erofs "github.com/erofs/go-erofs"
	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/containerd/containerd/v2/cmd/containerd-shim-erofsfuse-v2/internal/layered"
)

// TestRequests drives the FUSE request handlers directly, without a kernel
// mount, so it runs where /dev/fuse is unavailable.
func TestRequests(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "layer.erofs"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := erofs.Create(f)
	if err := w.Mkdir("etc", 0o755); err != nil {
		t.Fatal(err)
	}
	hf, err := w.Create("etc/hostname")
	if err != nil {
		t.Fatal(err)
	}
	hf.Write([]byte("lazy\n"))
	hf.Close()
	if err := w.Chown("etc/hostname", 10, 20); err != nil {
		t.Fatal(err)
	}
	if err := w.Symlink("hostname", "etc/link"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	l, err := layered.NewLayer(f)
	if err != nil {
		t.Fatal(err)
	}
	v, err := layered.New(l)
	if err != nil {
		t.Fatal(err)
	}
	root, err := v.Root()
	if err != nil {
		t.Fatal(err)
	}
	raw := gofs.NewNodeFS(&node{view: v, entry: root}, &gofs.Options{})
	cancel := make(chan struct{})

	lookup := func(parent uint64, name string) *fuse.EntryOut {
		t.Helper()
		var out fuse.EntryOut
		if st := raw.Lookup(cancel, &fuse.InHeader{NodeId: parent}, name, &out); st != fuse.OK {
			t.Fatalf("lookup %s: %v", name, st)
		}
		return &out
	}
	etc := lookup(1, "etc")
	if etc.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		t.Fatalf("etc mode %o", etc.Mode)
	}
	host := lookup(etc.NodeId, "hostname")
	if host.Size != 5 || host.Uid != 10 || host.Gid != 20 || host.Mode&0o777 != 0o644 {
		t.Fatalf("hostname attr: size %d uid %d gid %d mode %o", host.Size, host.Uid, host.Gid, host.Mode)
	}
	var missing fuse.EntryOut
	if st := raw.Lookup(cancel, &fuse.InHeader{NodeId: etc.NodeId}, "nope", &missing); st != fuse.ENOENT {
		t.Fatalf("lookup of a missing name: %v", st)
	}

	var open fuse.OpenOut
	if st := raw.Open(cancel, &fuse.OpenIn{InHeader: fuse.InHeader{NodeId: host.NodeId}, Flags: syscall.O_RDONLY}, &open); st != fuse.OK {
		t.Fatalf("open: %v", st)
	}
	if st := raw.Open(cancel, &fuse.OpenIn{InHeader: fuse.InHeader{NodeId: host.NodeId}, Flags: syscall.O_WRONLY}, &fuse.OpenOut{}); st != fuse.Status(syscall.EROFS) {
		t.Fatalf("open for writing: %v", st)
	}
	buf := make([]byte, 16)
	res, st := raw.Read(cancel, &fuse.ReadIn{InHeader: fuse.InHeader{NodeId: host.NodeId}, Fh: open.Fh, Offset: 1, Size: 16}, buf)
	if st != fuse.OK {
		t.Fatalf("read: %v", st)
	}
	data, _ := res.Bytes(buf)
	if string(data) != "azy\n" {
		t.Fatalf("read %q", data)
	}

	link := lookup(etc.NodeId, "link")
	target, st := raw.Readlink(cancel, &fuse.InHeader{NodeId: link.NodeId})
	if st != fuse.OK || string(target) != "hostname" {
		t.Fatalf("readlink %q: %v", target, st)
	}
}
