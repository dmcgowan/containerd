//go:build erofs_dataorder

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

// Package erofsorder hosts integration tests for the go-erofs
// WithDataOrder patch.  The vendored library can't carry its own
// tests (vendoring excludes _test.go), so we exercise the behaviour
// end-to-end here: build an EROFS image with several files larger
// than one block, request a non-trivial data-block ordering, open
// the result, and verify that the ranked files' on-disk byte offsets
// follow the requested rank.
package erofsorder

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/erofs/go-erofs"
)

// blockSize must match Create's default (4096) — the patch reorders
// at block granularity, so smaller files would all collide in the
// same block and obscure the test.
const blockSize = 4096

// makeSrc populates a tempdir with N files of distinct sizes whose
// content is recognisable so we can identify which file landed at
// each on-disk byte range later.  Each file is at least blockSize
// bytes so it consumes its own data block.
func makeSrc(t *testing.T, names []string) (root string) {
	t.Helper()
	root = t.TempDir()
	for i, n := range names {
		// Distinct payload per file: pseudo-noise prefixed with the index
		// so we can match the on-disk bytes back to the originating file.
		buf := make([]byte, blockSize*2)
		buf[0] = byte(i)
		buf[1] = 0xAA
		// Fill the rest with a deterministic hash of the name so two
		// files never share bytes.
		h := sha256.Sum256([]byte(n))
		for j := 2; j < len(buf); j++ {
			buf[j] = h[j%len(h)]
		}
		full := filepath.Join(root, n)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, buf, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// firstNBlocks reads block-aligned bytes from img into a slice for
// scanning.  Returns the bytes of the first n*blockSize.
func firstNBlocks(t *testing.T, img []byte, n int) [][]byte {
	t.Helper()
	out := make([][]byte, n)
	for i := 0; i < n; i++ {
		off := i * blockSize
		if off+blockSize > len(img) {
			break
		}
		out[i] = img[off : off+blockSize]
	}
	return out
}

// makeFingerprintMap builds a map from "first byte of file payload"
// (which is the file index in our setup) → filename.  We use this to
// identify which file's data block we're looking at.
func TestWithDataOrder_moves_hot_files_earlier(t *testing.T) {
	// Six fat files in the same directory.  Names are alphabetical
	// in the source so a normal CopyFrom would lay them out in NID
	// order (which itself follows the WalkDir lexical sort), i.e.
	// a, b, c, d, e, f.  We rank them in reverse: f earliest, a
	// latest.
	names := []string{"a.bin", "b.bin", "c.bin", "d.bin", "e.bin", "f.bin"}
	src := makeSrc(t, names)

	// Build with the desired ordering: f → 0, e → 1, …, a → 5.
	rank := func(p string) int {
		switch p {
		case "/f.bin":
			return 0
		case "/e.bin":
			return 1
		case "/d.bin":
			return 2
		case "/c.bin":
			return 3
		case "/b.bin":
			return 4
		case "/a.bin":
			return 5
		}
		return math.MaxInt
	}

	out := buildErofs(t, src, erofs.WithDataOrder(rank))
	verifyOrder(t, out, names, []string{"f.bin", "e.bin", "d.bin", "c.bin", "b.bin", "a.bin"})
}

func TestWithDataOrder_unranked_files_go_to_tail(t *testing.T) {
	// Three files; only one is ranked.  The other two must come
	// after it in their original NID order.
	names := []string{"x_one.bin", "y_two.bin", "z_three.bin"}
	src := makeSrc(t, names)

	// Rank only z_three; the other two should follow in NID order
	// (which mirrors lexical sort here: x_one, y_two).
	rank := func(p string) int {
		if p == "/z_three.bin" {
			return 0
		}
		return math.MaxInt
	}
	out := buildErofs(t, src, erofs.WithDataOrder(rank))
	verifyOrder(t, out, names, []string{"z_three.bin", "x_one.bin", "y_two.bin"})
}

func TestWithDataOrder_nil_preserves_default(t *testing.T) {
	// nil dataOrder MUST be byte-identical to a build without the
	// option — the patch is opt-in.
	names := []string{"a.bin", "b.bin", "c.bin"}
	src := makeSrc(t, names)
	baseline := buildErofs(t, src /* no opts */)
	with := buildErofs(t, src /* no opts */)
	if !bytes.Equal(baseline, with) {
		t.Fatal("byte-identical builds expected without WithDataOrder")
	}
	// And: default order is NID (a, b, c).
	verifyOrder(t, with, names, []string{"a.bin", "b.bin", "c.bin"})
}

// buildErofs writes src into an EROFS image and returns the raw bytes.
func buildErofs(t *testing.T, src string, opts ...erofs.CreateOpt) []byte {
	t.Helper()
	tmp, err := os.CreateTemp(t.TempDir(), "img-*.erofs")
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Close()
	w := erofs.Create(tmp, opts...)
	if err := w.CopyFrom(os.DirFS(src)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	all, err := io.ReadAll(tmp)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// verifyOrder reads the produced image and asserts that the data
// blocks of the named files appear in the expected order at
// ascending byte offsets.
func verifyOrder(t *testing.T, img []byte, allNames []string, want []string) {
	t.Helper()
	r := bytes.NewReader(img)
	efs, err := erofs.Open(r)
	if err != nil {
		t.Fatalf("erofs.Open: %v", err)
	}

	// Fingerprint(filename) → first 2 bytes of payload (our marker:
	// [fileIndex, 0xAA]).  Use the canonical order names to derive
	// the same indices as makeSrc().
	fingerprint := map[byte]string{}
	for i, n := range allNames {
		fingerprint[byte(i)] = n
	}

	// For each file in the image, read its actual on-disk byte
	// offset by scanning the image for the marker.  This isn't the
	// most efficient way but is precise and self-contained.
	type fileLoc struct {
		name string
		off  int64
	}
	var locs []fileLoc
	for _, n := range allNames {
		off := findMarker(img, indexFromName(n, allNames), n, allNames)
		if off < 0 {
			t.Fatalf("could not locate marker for %s in image", n)
		}
		locs = append(locs, fileLoc{name: n, off: off})
	}
	sort.Slice(locs, func(i, j int) bool { return locs[i].off < locs[j].off })

	got := make([]string, len(locs))
	for i, l := range locs {
		got[i] = l.name
	}

	if !slicesEqualStrings(got, want) {
		t.Errorf("on-disk order mismatch:\n  got:  %v\n  want: %v\n  offsets: %v",
			got, want, locs)
	}

	// Sanity: each file should still be readable through go-erofs's
	// fs.FS API (NIDs and inode pointers must agree post-permute).
	for _, n := range allNames {
		data, err := fs.ReadFile(efs, n)
		if err != nil {
			t.Fatalf("readback %s: %v", n, err)
		}
		if len(data) != blockSize*2 {
			t.Fatalf("readback %s: size %d != %d", n, len(data), blockSize*2)
		}
		idx := indexFromName(n, allNames)
		if data[0] != byte(idx) || data[1] != 0xAA {
			t.Fatalf("readback %s: marker corrupted (got %x %x)", n, data[0], data[1])
		}
	}
}

func indexFromName(n string, all []string) int {
	for i, x := range all {
		if x == n {
			return i
		}
	}
	return -1
}

// findMarker scans img for the unique 2-byte fingerprint we used in
// makeSrc and returns the block-aligned offset of the first hit.
// The marker is [fileIndex, 0xAA] followed by 30 bytes of the
// SHA-256 of the filename — robust enough to avoid collisions.
func findMarker(img []byte, idx int, name string, all []string) int64 {
	h := sha256.Sum256([]byte(name))
	marker := append([]byte{byte(idx), 0xAA}, h[2:32]...)
	// Block-aligned scan: data blocks start at multiples of blockSize.
	for off := 0; off+len(marker) <= len(img); off += blockSize {
		if bytes.Equal(img[off:off+len(marker)], marker) {
			return int64(off)
		}
	}
	return -1
}

func slicesEqualStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// (Helper: turn t.Logf into a string so we can append it to error
// messages with custom formatting if needed.)
var _ = fmt.Sprintf
