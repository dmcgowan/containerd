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
	"os"
	"path/filepath"
	"testing"

	apitypes "github.com/containerd/containerd/api/types"
	erofs "github.com/erofs/go-erofs"

	"github.com/containerd/containerd/v2/cmd/containerd-shim-erofsfuse-v2/internal/layered"
)

func TestParsePlan(t *testing.T) {
	block := func(d string) *apitypes.Mount {
		return &apitypes.Mount{Type: "block", Source: d, Options: []string{"ro", "X-containerd.blockfill"}}
	}
	for _, tc := range []struct {
		name   string
		mounts []*apitypes.Mount
		ok     bool
		lowers []string
		upper  string
	}{
		{
			name:   "single view",
			mounts: []*apitypes.Mount{block("a")},
			ok:     true, lowers: []string{"a"},
		},
		{
			name: "active over one layer",
			mounts: []*apitypes.Mount{block("a"), {Type: "format/mkdir/overlay", Source: "overlay", Options: []string{
				"workdir=/s/1/work", "upperdir=/s/1/fs", "lowerdir={{ mount 0 }}", "index=off",
			}}},
			ok: true, lowers: []string{"a"}, upper: "/s/1/fs",
		},
		{
			name: "overlay range",
			mounts: []*apitypes.Mount{block("a"), block("b"), {Type: "format/overlay", Source: "overlay", Options: []string{
				"lowerdir={{ overlay 0 1 }}",
			}}},
			ok: true, lowers: []string{"a", "b"},
		},
		{
			name:   "read-only bind",
			mounts: []*apitypes.Mount{block("a"), {Type: "format/bind", Source: "{{ mount 0 }}", Options: []string{"ro", "rbind"}}},
			ok:     true, lowers: []string{"a"},
		},
		{
			name:   "not an erofs chain",
			mounts: []*apitypes.Mount{{Type: "overlay", Source: "overlay", Options: []string{"lowerdir=/a:/b"}}},
		},
		{
			name:   "block without blockfill",
			mounts: []*apitypes.Mount{{Type: "block", Source: "/f", Options: []string{"blockid=x"}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, ok, err := ParsePlan(tc.mounts)
			if err != nil {
				t.Fatal(err)
			}
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if !ok {
				return
			}
			var lowers []string
			for _, l := range p.Lowers {
				lowers = append(lowers, l.Path)
			}
			if len(lowers) != len(tc.lowers) || (len(lowers) > 0 && lowers[0] != tc.lowers[0]) || p.Upper != tc.upper {
				t.Fatalf("lowers %v upper %q, want %v %q", lowers, p.Upper, tc.lowers, tc.upper)
			}
		})
	}
}

func TestCopy(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "layer.erofs"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := erofs.Create(f)
	w.Mkdir("bin", 0o755)
	sh, _ := w.Create("bin/sh")
	sh.Write([]byte("#!shell"))
	sh.Close()
	w.Chmod("bin/sh", 0o755)
	w.Symlink("sh", "bin/ash")
	w.Mknod("dev-null", 0o020666, 0x103)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	l, err := layered.NewLayer(f)
	if err != nil {
		t.Fatal(err)
	}
	v, _ := layered.New(l)
	dst := t.TempDir()
	if err := Copy(context.Background(), v, dst); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dst, "bin/sh"))
	if err != nil || string(b) != "#!shell" {
		t.Fatalf("bin/sh = %q, %v", b, err)
	}
	if fi, _ := os.Stat(filepath.Join(dst, "bin/sh")); fi.Mode().Perm() != 0o755 {
		t.Fatalf("bin/sh mode %v", fi.Mode())
	}
	if target, err := os.Readlink(filepath.Join(dst, "bin/ash")); err != nil || target != "sh" {
		t.Fatalf("bin/ash -> %q, %v", target, err)
	}
}
