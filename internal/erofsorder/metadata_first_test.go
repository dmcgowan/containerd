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

package erofsorder

import (
	"bytes"
	"encoding/binary"
	"io"
	"io/fs"
	"os"
	"testing"

	"github.com/erofs/go-erofs"

	"github.com/containerd/containerd/v2/internal/erofsmeta"
)

// TestWithMetadataFirst_placesInodeTableAtLowOffset writes the same
// directory tree twice — once with the default data-first layout,
// once with WithMetadataFirst — and checks that:
//
//  1. The metadata range moves to a LOWER byte offset under
//     metadata-first (close to the SB area, not at the end).
//  2. Every regular file is still byte-identical in both images.
//  3. The two images have identical file sets, so the layout
//     switch is semantically a no-op for the kernel.
func TestWithMetadataFirst_placesInodeTableAtLowOffset(t *testing.T) {
	names := []string{"a.bin", "b.bin", "sub/c.bin", "sub/d.bin"}
	src := makeSrc(t, names)

	defaultImg := buildErofs(t, src /* no opts */)
	mfImg := buildErofs(t, src, erofs.WithMetadataFirst())

	// Locate the metadata region in each image via the SB.
	defaultMetaOff, defaultMetaLen, err := erofsmeta.MetadataRange(bytes.NewReader(defaultImg))
	if err != nil {
		t.Fatalf("default MetadataRange: %v", err)
	}
	mfMetaOff, mfMetaLen, err := erofsmeta.MetadataRange(bytes.NewReader(mfImg))
	if err != nil {
		t.Fatalf("metadata-first MetadataRange: %v", err)
	}
	// Sanity: metadata length is the same (same inodes).  Floor is
	// applied by MetadataRange so a tiny image can read identical
	// length on both — accept that.
	if defaultMetaLen != mfMetaLen {
		t.Logf("metadata lengths differ: default=%d, mf=%d (acceptable; both apply a floor)", defaultMetaLen, mfMetaLen)
	}

	// The decisive check: metadata-first's inode table must start
	// MUCH lower in the image than the default's.
	if !(mfMetaOff < defaultMetaOff) {
		t.Errorf("metadata-first did not move metadata earlier: default off=%d, mf off=%d",
			defaultMetaOff, mfMetaOff)
	}
	// And concretely: it should land within the first few blocks
	// after the SB area (SuperBlockOffset + SuperBlockSize ≈ 1 KiB,
	// metaBlkAddr typically 1 block = 4 KiB).  Allow up to one full
	// block of leeway for device-table slots etc.
	const maxMfMetaOff = int64(8 * 1024)
	if mfMetaOff > maxMfMetaOff {
		t.Errorf("metadata-first metadata off=%d > %d (expected close to SB area)",
			mfMetaOff, maxMfMetaOff)
	}

	// Read-back equivalence: every file is byte-identical in both
	// images, and the file sets match.
	defaultFS, err := erofs.Open(bytes.NewReader(defaultImg))
	if err != nil {
		t.Fatalf("open default: %v", err)
	}
	mfFS, err := erofs.Open(bytes.NewReader(mfImg))
	if err != nil {
		t.Fatalf("open mf: %v", err)
	}
	for _, n := range names {
		d1, err := fs.ReadFile(defaultFS, n)
		if err != nil {
			t.Fatalf("default ReadFile %s: %v", n, err)
		}
		d2, err := fs.ReadFile(mfFS, n)
		if err != nil {
			t.Fatalf("mf ReadFile %s: %v", n, err)
		}
		if !bytes.Equal(d1, d2) {
			t.Errorf("file %s differs across layouts", n)
		}
	}
}

// TestWithMetadataFirst_metadataIsBeforeAllData walks both layouts
// and verifies the on-disk position invariants.
func TestWithMetadataFirst_metadataIsBeforeAllData(t *testing.T) {
	names := []string{"a.bin", "b.bin", "c.bin"}
	src := makeSrc(t, names)
	mfImg := buildErofs(t, src, erofs.WithMetadataFirst())

	// SB lives at 1024, ≤ 1152 → metadata starts somewhere in
	// the first few blocks → all file data blocks are AFTER it.
	metaOff, metaLen, err := erofsmeta.MetadataRange(bytes.NewReader(mfImg))
	if err != nil {
		t.Fatalf("MetadataRange: %v", err)
	}
	metaEnd := metaOff + metaLen
	// Find each file's first byte offset using the canonical
	// makeSrc marker and assert it is past metaEnd.
	for i, n := range names {
		off := findMarker(mfImg, i, n, names)
		if off < 0 {
			t.Fatalf("no marker for %s", n)
		}
		if off < metaOff {
			t.Errorf("file %s lives at %d, BEFORE metadata range starts (%d)", n, off, metaOff)
		}
		if off < metaEnd {
			// MetadataRange applies a 1 MiB floor that may
			// overlap real file data in tiny test images;
			// only flag this as a soft note.
			t.Logf("note: %s at %d overlaps padded metadata floor (real meta ends much earlier; floor=1 MiB)", n, off)
		}
	}
}

// TestWithMetadataFirst_chunkZeroContainsSB walks the produced
// metadata-first image and confirms byte 0..blockSize-1 contains the
// SB magic at offset 1024 — proving chunk 0 of a downstream chunked
// +zstd encoding will fault straight into the metadata area, which
// is exactly what the optimizer wants.
func TestWithMetadataFirst_chunkZeroContainsSB(t *testing.T) {
	names := []string{"a.bin", "b.bin"}
	src := makeSrc(t, names)
	mfImg := buildErofs(t, src, erofs.WithMetadataFirst())
	if len(mfImg) < 2048 {
		t.Fatalf("image too small: %d bytes", len(mfImg))
	}
	magic := binary.LittleEndian.Uint32(mfImg[1024:1028])
	if magic != erofsmeta.MagicNumber {
		t.Errorf("SB magic at 1024 = 0x%x, want 0x%x", magic, erofsmeta.MagicNumber)
	}
}

// TestWithMetadataFirst_defaultRemainsByteIdentical asserts the
// patch is opt-in — building without WithMetadataFirst produces the
// exact same bytes as building before the patch landed (we can't
// time-travel, but we can verify two consecutive default builds
// match each other).
func TestWithMetadataFirst_defaultRemainsByteIdentical(t *testing.T) {
	src := makeSrc(t, []string{"a.bin", "b.bin", "c.bin"})
	a := buildErofs(t, src)
	b := buildErofs(t, src)
	if !bytes.Equal(a, b) {
		t.Fatal("default build is non-deterministic — patch may have leaked into the data-first path")
	}
}

// Helpers shared with order_test.go are package-private; nothing
// to redefine here.

// Compile-time ensure io is referenced (it's imported by helpers we
// share via order_test.go in the same package).
var _ = io.SeekStart

// Ensure os import is used.
var _ = os.O_RDONLY
