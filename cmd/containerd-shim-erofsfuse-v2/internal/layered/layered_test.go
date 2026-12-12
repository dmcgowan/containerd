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

package layered

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	erofs "github.com/erofs/go-erofs"
)

type op func(w *erofs.Writer) error

func file(name, content string) op {
	return func(w *erofs.Writer) error {
		f, err := w.Create(name)
		if err != nil {
			return err
		}
		if _, err := f.Write([]byte(content)); err != nil {
			return err
		}
		return f.Close()
	}
}

func dir(name string) op {
	return func(w *erofs.Writer) error { return w.Mkdir(name, 0o755) }
}

func whiteout(name string) op {
	return func(w *erofs.Writer) error { return w.Mknod(name, 0o020000, 0) }
}

func opaque(name string) op {
	return func(w *erofs.Writer) error {
		if err := w.Mkdir(name, 0o755); err != nil {
			return err
		}
		return w.Setxattr(name, "trusted.overlay.opaque", "y")
	}
}

func symlink(target, name string) op {
	return func(w *erofs.Writer) error { return w.Symlink(target, name) }
}

func buildLayer(t *testing.T, ops ...op) *Layer {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "layer.erofs"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	w := erofs.Create(f)
	for _, o := range ops {
		if err := o(w); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	l, err := NewLayer(f)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func names(t *testing.T, v *View, p string) string {
	t.Helper()
	d, err := v.Walk(p)
	if err != nil {
		t.Fatalf("walk %s: %v", p, err)
	}
	ents, err := v.ReadDir(d)
	if err != nil {
		t.Fatal(err)
	}
	var n []string
	for _, e := range ents {
		n = append(n, e.Name)
	}
	return strings.Join(n, ",")
}

func read(t *testing.T, v *View, p string) string {
	t.Helper()
	e, err := v.Walk(p)
	if err != nil {
		t.Fatalf("walk %s: %v", p, err)
	}
	buf := make([]byte, e.Info.Size())
	if _, err := v.ReadAt(e, buf, 0); err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(buf)
}

func TestMerge(t *testing.T) {
	lower := buildLayer(t,
		dir("etc"), file("etc/a", "lower-a"), file("etc/b", "lower-b"),
		dir("opq"), file("opq/old", "old"),
		dir("gone"), file("gone/x", "x"),
		file("filedir", "was a file"),
		dir("dirfile"), file("dirfile/y", "y"),
	)
	upper := buildLayer(t,
		dir("etc"), file("etc/a", "upper-a"), whiteout("etc/b"), file("etc/c", "upper-c"),
		opaque("opq"), file("opq/new", "new"),
		whiteout("gone"),
		dir("filedir"), file("filedir/z", "z"),
		file("dirfile", "now a file"),
		symlink("etc/a", "link"),
	)
	v, err := New(upper, lower)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ dir, want string }{
		{"/", "dirfile,etc,filedir,link,opq"},
		{"/etc", "a,c"},
		{"/opq", "new"},
		{"/filedir", "z"},
	} {
		if got := names(t, v, tc.dir); got != tc.want {
			t.Errorf("readdir %s = %q, want %q", tc.dir, got, tc.want)
		}
	}
	for _, tc := range []struct{ path, want string }{
		{"/etc/a", "upper-a"},
		{"/etc/c", "upper-c"},
		{"/dirfile", "now a file"},
		{"/opq/new", "new"},
	} {
		if got := read(t, v, tc.path); got != tc.want {
			t.Errorf("read %s = %q, want %q", tc.path, got, tc.want)
		}
	}
	for _, p := range []string{"/etc/b", "/opq/old", "/gone", "/gone/x"} {
		if _, err := v.Walk(p); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("walk %s: %v, want not exist", p, err)
		}
	}
	if _, err := v.Walk("/dirfile/y"); err == nil {
		t.Error("walk through a file that replaced a directory succeeded")
	}
	link, err := v.Walk("/link")
	if err != nil {
		t.Fatal(err)
	}
	if target, err := v.ReadLink(link); err != nil || target != "etc/a" {
		t.Errorf("readlink = %q, %v", target, err)
	}
}

func TestReadAtOffsets(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789"), 1000)
	v, err := New(buildLayer(t, file("big", string(content))))
	if err != nil {
		t.Fatal(err)
	}
	e, err := v.Walk("/big")
	if err != nil {
		t.Fatal(err)
	}
	for _, off := range []int64{0, 1, 4095, 4096, 9990} {
		buf := make([]byte, 20)
		n, _ := v.ReadAt(e, buf, off)
		want := content[off:min(off+20, int64(len(content)))]
		if !bytes.Equal(buf[:n], want) {
			t.Errorf("read at %d = %q, want %q", off, buf[:n], want)
		}
	}
}
