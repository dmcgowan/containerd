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

	erofs "github.com/erofs/go-erofs"

	"github.com/containerd/containerd/v2/cmd/containerd-shim-erofsfuse-v2/internal/layered"
	"github.com/containerd/containerd/v2/pkg/blockfill"
)

// TestOpenLayerOutlivesContext checks that a lazily filled layer keeps
// filling after the context it was opened with ends: the shim opens layers
// while handling the create request, and the container reads them after
// that request returns.
func TestOpenLayerOutlivesContext(t *testing.T) {
	dir := t.TempDir()
	src, err := os.Create(filepath.Join(dir, "src.erofs"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	w := erofs.Create(src)
	w.Mkdir("bin", 0o755)
	sh, _ := w.Create("bin/sh")
	sh.Write([]byte("#!shell"))
	sh.Close()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	fi, err := src.Stat()
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "data")
	data, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	if err := data.Truncate(fi.Size()); err != nil {
		t.Fatal(err)
	}
	var srv *blockfill.Server
	srv = blockfill.NewServer(fi.Size(), func(_ context.Context, off, length int64) error {
		b := make([]byte, length)
		if _, err := src.ReadAt(b, off); err != nil {
			return err
		}
		if _, err := data.WriteAt(b, off); err != nil {
			return err
		}
		srv.Filled(off, length)
		return nil
	})
	if err := srv.Serve(path); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	a := &active{}
	defer a.close()
	l, err := openLayer(ctx, LayerSpec{Path: path, Lazy: true}, a)
	if err != nil {
		t.Fatal(err)
	}
	cancel()

	v, err := layered.New(l)
	if err != nil {
		t.Fatal(err)
	}
	e, err := v.Walk("bin/sh")
	if err != nil {
		t.Fatalf("Walk(bin/sh) after the open context ended: %v", err)
	}
	b := make([]byte, 7)
	if n, err := v.ReadAt(e, b, 0); err != nil || string(b[:n]) != "#!shell" {
		t.Fatalf("ReadAt(bin/sh) after the open context ended = %q, %v; want %q", b[:n], err, "#!shell")
	}
}
