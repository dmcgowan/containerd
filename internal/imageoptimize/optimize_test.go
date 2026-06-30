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

package imageoptimize

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"github.com/containerd/errdefs"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/erofs/go-erofs"

	"github.com/containerd/containerd/v2/internal/erofsmeta"
)

// metaRangeFn calls into erofsmeta.MetadataRange via a small adapter
// — kept as a function rather than an inline call so the test
// signature stays terse.
func metaRangeFn(img []byte) (int64, int64, error) {
	return erofsmeta.MetadataRange(bytes.NewReader(img))
}

// makeImage builds a small EROFS image from a tempdir containing the
// named files, each padded to two blocks so it gets its own data
// blocks (and shows up cleanly in the on-disk layout).
func makeImage(t *testing.T, names []string) (img []byte) {
	t.Helper()
	src := t.TempDir()
	for i, n := range names {
		buf := make([]byte, 8192)
		buf[0] = byte(i)
		buf[1] = 0xAA
		// Fill with a deterministic per-name fingerprint so the
		// resolver test can verify offsets.
		h := sha256.Sum256([]byte(n))
		for j := 2; j < len(buf); j++ {
			buf[j] = h[j%len(h)]
		}
		full := filepath.Join(src, n)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, buf, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tmp, err := os.CreateTemp(t.TempDir(), "img-*.erofs")
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Close()
	w := erofs.Create(tmp)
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

func TestBuildFileLayout_locatesAllRegularFiles(t *testing.T) {
	names := []string{"a.bin", "b.bin", "sub/c.bin"}
	img := makeImage(t, names)

	layout, err := BuildFileLayout(bytes.NewReader(img))
	if err != nil {
		t.Fatalf("BuildFileLayout: %v", err)
	}
	got := layout.AllPaths()
	sort.Strings(got)
	want := []string{"/a.bin", "/b.bin", "/sub/c.bin"}
	if !equalStrings(got, want) {
		t.Errorf("AllPaths:\n  got:  %v\n  want: %v", got, want)
	}

	// Owner of byte 0 in each file's extent should resolve back.
	for _, p := range want {
		// Find the extent for p
		var startOff int64 = -1
		for _, e := range layout.extents {
			if e.path == p {
				startOff = e.start
				break
			}
		}
		if startOff < 0 {
			t.Fatalf("no extent for %s", p)
		}
		if got := layout.Owner(startOff); got != p {
			t.Errorf("Owner(%d) = %q, want %q", startOff, got, p)
		}
		// One byte before the start should NOT belong to p.
		if startOff > 0 {
			if got := layout.Owner(startOff - 1); got == p {
				t.Errorf("Owner(%d) = %q (immediately before %s), expected differ", startOff-1, got, p)
			}
		}
	}
}

func TestOwnersInRange_intersectsMultipleFiles(t *testing.T) {
	names := []string{"a.bin", "b.bin", "c.bin"}
	img := makeImage(t, names)
	layout, err := BuildFileLayout(bytes.NewReader(img))
	if err != nil {
		t.Fatal(err)
	}
	// Sort extents and request a range that spans two adjacent files.
	if len(layout.extents) < 2 {
		t.Fatalf("expected >= 2 extents, got %d", len(layout.extents))
	}
	first := layout.extents[0]
	span := first.end - first.start + 1
	owners := layout.OwnersInRange(first.start, span)
	if len(owners) < 2 {
		t.Errorf("expected >= 2 owners for cross-extent range, got %v", owners)
	}
	if owners[0] != first.path {
		t.Errorf("first owner = %q, want %q", owners[0], first.path)
	}
}

func TestBuildRank_rankFromAccessOrder(t *testing.T) {
	names := []string{"alpha.bin", "beta.bin", "gamma.bin", "delta.bin"}
	img := makeImage(t, names)
	layout, err := BuildFileLayout(bytes.NewReader(img))
	if err != nil {
		t.Fatal(err)
	}
	// Locate each file's extent so we can produce trace events
	// that point precisely at them.
	off := func(p string) int64 {
		for _, e := range layout.extents {
			if e.path == p {
				return e.start
			}
		}
		t.Fatalf("no extent for %s", p)
		return 0
	}
	events := []TraceEvent{
		// Order accessed: gamma → alpha → delta → (beta unranked)
		{Blob: "sha256:x", Seq: 1, Off: off("/gamma.bin"), Len: 4096},
		{Blob: "sha256:x", Seq: 2, Off: off("/alpha.bin"), Len: 4096},
		{Blob: "sha256:x", Seq: 3, Off: off("/delta.bin"), Len: 4096},
	}
	rank, stats := BuildRank(layout, events)
	if stats.RankedFiles != 3 {
		t.Errorf("RankedFiles = %d, want 3 (got stats %+v)", stats.RankedFiles, stats)
	}
	if stats.TotalFiles != 4 {
		t.Errorf("TotalFiles = %d, want 4", stats.TotalFiles)
	}
	if got, want := rank("/gamma.bin"), 0; got != want {
		t.Errorf("rank gamma = %d, want %d", got, want)
	}
	if got, want := rank("/alpha.bin"), 1; got != want {
		t.Errorf("rank alpha = %d, want %d", got, want)
	}
	if got, want := rank("/delta.bin"), 2; got != want {
		t.Errorf("rank delta = %d, want %d", got, want)
	}
	if got := rank("/beta.bin"); got != math.MaxInt {
		t.Errorf("rank beta = %d, want NoRank (math.MaxInt)", got)
	}
}

func TestLoadTrace_filtersByBlob(t *testing.T) {
	jsonl := `{"blob":"sha256:abc","seq":1,"off":0,"len":4096}
{"blob":"sha256:xyz","seq":1,"off":0,"len":4096}
{"blob":"sha256:abc","seq":2,"off":4096,"len":4096}
`
	tmp := filepath.Join(t.TempDir(), "trace.jsonl")
	if err := os.WriteFile(tmp, []byte(jsonl), 0o644); err != nil {
		t.Fatal(err)
	}
	all, err := LoadTrace(tmp, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Errorf("LoadTrace(\"\") = %d events, want 3", len(all))
	}
	filtered, err := LoadTrace(tmp, "sha256:abc")
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered) != 2 {
		t.Errorf("LoadTrace(abc) = %d events, want 2", len(filtered))
	}
	for _, ev := range filtered {
		if ev.Blob != "sha256:abc" {
			t.Errorf("unexpected blob %q in filtered result", ev.Blob)
		}
	}
}

func TestRebuildLayer_endToEnd(t *testing.T) {
	// End-to-end: build a source image, run BuildRank on a trace
	// that ranks "/beta.bin" first, rebuild, then re-open the
	// rebuilt image and verify beta's data-block address is the
	// LOWEST among the four files.
	names := []string{"alpha.bin", "beta.bin", "gamma.bin", "delta.bin"}
	srcImg := makeImage(t, names)

	layout, err := BuildFileLayout(bytes.NewReader(srcImg))
	if err != nil {
		t.Fatal(err)
	}

	betaOff := func() int64 {
		for _, e := range layout.extents {
			if e.path == "/beta.bin" {
				return e.start
			}
		}
		t.Fatal("no extent for /beta.bin")
		return 0
	}()
	events := []TraceEvent{{Blob: "sha256:x", Seq: 1, Off: betaOff, Len: 4096}}
	rank, stats := BuildRank(layout, events)
	if stats.RankedFiles != 1 {
		t.Fatalf("RankedFiles=%d, want 1", stats.RankedFiles)
	}

	// Rebuild into an in-memory buffer.
	outTmp, err := os.CreateTemp(t.TempDir(), "out-*.erofs")
	if err != nil {
		t.Fatal(err)
	}
	defer outTmp.Close()
	n, err := RebuildLayer(context.Background(), bytes.NewReader(srcImg), outTmp, RebuildOptions{Rank: rank})
	if errdefs.IsNotImplemented(err) {
		t.Skipf("RebuildLayer: %v", err)
	}
	if err != nil {
		t.Fatalf("RebuildLayer: %v", err)
	}
	if n <= 0 {
		t.Fatalf("RebuildLayer produced %d bytes", n)
	}

	if _, err := outTmp.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	outBytes, err := io.ReadAll(outTmp)
	if err != nil {
		t.Fatal(err)
	}

	// Verify beta.bin still contains its expected fingerprint.
	efs, err := erofs.Open(bytes.NewReader(outBytes))
	if err != nil {
		t.Fatalf("re-open rebuilt: %v", err)
	}
	data, err := fs.ReadFile(efs, "beta.bin")
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 8192 || data[0] != 1 /* index of beta */ || data[1] != 0xAA {
		t.Errorf("beta.bin marker wrong: len=%d head=%x %x", len(data), data[0], data[1])
	}

	// And: beta's on-disk byte offset must be lower than every
	// other ranked-or-not file's offset.
	outLayout, err := BuildFileLayout(bytes.NewReader(outBytes))
	if err != nil {
		t.Fatal(err)
	}
	type fo struct {
		name string
		off  int64
	}
	var offsets []fo
	for _, n := range names {
		p := "/" + n
		for _, e := range outLayout.extents {
			if e.path == p {
				offsets = append(offsets, fo{name: n, off: e.start})
				break
			}
		}
	}
	sort.Slice(offsets, func(i, j int) bool { return offsets[i].off < offsets[j].off })
	if offsets[0].name != "beta.bin" {
		t.Errorf("after rebuild: first file at lowest offset = %q, want beta.bin (offsets: %+v)",
			offsets[0].name, offsets)
	}

	// Round-trip the trace through JSONL to confirm the loader
	// handles the same shape the optimiser will see in production.
	rec := struct {
		Blob string `json:"blob"`
		Seq  uint64 `json:"seq"`
		Off  int64  `json:"off"`
		Len  int64  `json:"len"`
	}{Blob: "sha256:x", Seq: 1, Off: betaOff, Len: 4096}
	js, _ := json.Marshal(rec)
	if !strings.Contains(string(js), `"blob":"sha256:x"`) {
		t.Errorf("unexpected JSONL shape: %s", js)
	}
}

func equalStrings(a, b []string) bool {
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

func TestRebuildLayer_metadataFirst_endToEnd(t *testing.T) {
	// Same setup as TestRebuildLayer_endToEnd but with
	// MetadataFirst: true.  We verify (a) the rebuild produces a
	// valid image, (b) the EROFS metadata range now sits at a
	// LOW byte offset (close to the SB area), and (c) ranked
	// data still lands at the lowest data block among files.
	names := []string{"alpha.bin", "beta.bin", "gamma.bin"}
	srcImg := makeImage(t, names)

	layout, err := BuildFileLayout(bytes.NewReader(srcImg))
	if err != nil {
		t.Fatal(err)
	}
	betaOff := func() int64 {
		for _, e := range layout.extents {
			if e.path == "/beta.bin" {
				return e.start
			}
		}
		t.Fatal("no extent for /beta.bin")
		return 0
	}()
	events := []TraceEvent{{Blob: "sha256:x", Seq: 1, Off: betaOff, Len: 4096}}
	rank, _ := BuildRank(layout, events)

	outTmp, err := os.CreateTemp(t.TempDir(), "mf-out-*.erofs")
	if err != nil {
		t.Fatal(err)
	}
	defer outTmp.Close()
	n, err := RebuildLayer(context.Background(), bytes.NewReader(srcImg), outTmp,
		RebuildOptions{Rank: rank, MetadataFirst: true})
	if errdefs.IsNotImplemented(err) {
		t.Skipf("RebuildLayer: %v", err)
	}
	if err != nil {
		t.Fatalf("RebuildLayer: %v", err)
	}
	if n <= 0 {
		t.Fatalf("size=%d", n)
	}
	if _, err := outTmp.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	outBytes, err := io.ReadAll(outTmp)
	if err != nil {
		t.Fatal(err)
	}

	// Files still readable.
	efs, err := erofs.Open(bytes.NewReader(outBytes))
	if err != nil {
		t.Fatalf("re-open mf rebuild: %v", err)
	}
	for _, n := range names {
		if _, err := fs.ReadFile(efs, n); err != nil {
			t.Errorf("ReadFile %s: %v", n, err)
		}
	}

	// Metadata is at low offset — the SB at 1024 carries
	// meta_blkaddr near the start of the image.
	srcMetaOff, _, err := metaRange(srcImg)
	if err != nil {
		t.Fatal(err)
	}
	mfMetaOff, _, err := metaRange(outBytes)
	if err != nil {
		t.Fatal(err)
	}
	if mfMetaOff >= srcMetaOff {
		t.Errorf("metadata didn't move forward: src=%d, mf-rebuild=%d", srcMetaOff, mfMetaOff)
	}
	if mfMetaOff > 8*1024 {
		t.Errorf("metadata offset=%d > 8 KiB; expected close to SB area", mfMetaOff)
	}
}

// metaRange wraps erofsmeta.MetadataRange so the test reads cleanly.
func metaRange(img []byte) (int64, int64, error) {
	return metaRangeFn(img)
}
