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

package blockmount

import "testing"

const testPageSize = 4096

func TestPageBitmap_emptyInitially(t *testing.T) {
	pb := newPageBitmap(10, testPageSize)
	if pb.allPresent() {
		t.Error("fresh bitmap should not be allPresent")
	}
	for p := 0; p < 10; p++ {
		if pb.isPagePresent(p) {
			t.Errorf("page %d should be absent initially", p)
		}
	}
}

func TestPageBitmap_markAlignedRange(t *testing.T) {
	pb := newPageBitmap(10, testPageSize)
	// Mark pages 2 and 3 (aligned, exact two-page span).
	pb.markRange(2*testPageSize, 2*testPageSize)
	for p := 0; p < 10; p++ {
		want := p == 2 || p == 3
		if pb.isPagePresent(p) != want {
			t.Errorf("page %d present=%v, want %v", p, pb.isPagePresent(p), want)
		}
	}
}

func TestPageBitmap_markPartialLeadingPageExcluded(t *testing.T) {
	pb := newPageBitmap(10, testPageSize)
	// Range starts mid-page-0 and ends at end-of-page-1.  Page 0 is only
	// partially covered → NOT marked; page 1 is wholly covered → marked.
	pb.markRange(2048, 2048+testPageSize)
	if pb.isPagePresent(0) {
		t.Error("partially-covered leading page 0 must NOT be marked")
	}
	if !pb.isPagePresent(1) {
		t.Error("wholly-covered page 1 must be marked")
	}
}

func TestPageBitmap_allPagesPresent(t *testing.T) {
	pb := newPageBitmap(10, testPageSize)
	// Not present yet.
	if pb.allPagesPresent(0, 3*testPageSize) {
		t.Error("range should not be fully present before marking")
	}
	// Mark pages 0,1,2.
	pb.markRange(0, 3*testPageSize)
	if !pb.allPagesPresent(0, 3*testPageSize) {
		t.Error("range [0,3 pages) should be fully present after marking")
	}
	// A range extending into unmarked page 3 is not fully present.
	if pb.allPagesPresent(0, 4*testPageSize) {
		t.Error("range extending into unmarked page 3 should not be fully present")
	}
}

func TestPageBitmap_allPagesPresentSubPage(t *testing.T) {
	pb := newPageBitmap(10, testPageSize)
	pb.markRange(0, testPageSize)
	// A sub-page read within page 0 touches only page 0.
	if !pb.allPagesPresent(100, 200) {
		t.Error("sub-page read within present page 0 should be satisfied")
	}
}

func TestPageBitmap_allPresent(t *testing.T) {
	pb := newPageBitmap(4, testPageSize)
	pb.markRange(0, 4*testPageSize)
	if !pb.allPresent() {
		t.Error("all 4 pages marked → allPresent should be true")
	}
}

func TestPageBitmap_markRangeIdempotentPresentCount(t *testing.T) {
	pb := newPageBitmap(8, testPageSize)
	pb.markRange(0, 4*testPageSize)
	first := pb.present
	// Re-mark overlapping range; present count must not double-count.
	pb.markRange(0, 4*testPageSize)
	if pb.present != first {
		t.Errorf("present count changed on re-mark: %d → %d", first, pb.present)
	}
}

func TestPageBitmap_markRangeClampsToNumPages(t *testing.T) {
	pb := newPageBitmap(4, testPageSize)
	// Mark far beyond the bitmap; must not panic and must not over-count.
	pb.markRange(0, 100*testPageSize)
	if pb.present > pb.numPages {
		t.Errorf("present=%d exceeds numPages=%d", pb.present, pb.numPages)
	}
}

func TestPageBitmap_isPagePresentBounds(t *testing.T) {
	pb := newPageBitmap(4, testPageSize)
	if pb.isPagePresent(-1) {
		t.Error("negative page index should be absent")
	}
	if pb.isPagePresent(4) {
		t.Error("out-of-range page index should be absent")
	}
	if pb.isPagePresent(1000) {
		t.Error("far out-of-range page index should be absent")
	}
}

func TestPageBitmap_zeroLengthMarkNoop(t *testing.T) {
	pb := newPageBitmap(4, testPageSize)
	pb.markRange(0, 0)
	if pb.present != 0 {
		t.Errorf("zero-length mark set %d pages, want 0", pb.present)
	}
}

func TestPageBitmap_crossesWordBoundary(t *testing.T) {
	// 130 pages spans 3 uint64 words; mark a range crossing the 64-page
	// boundary to exercise the packed-word indexing.
	pb := newPageBitmap(130, testPageSize)
	pb.markRange(60*testPageSize, 10*testPageSize) // pages 60..69
	for p := 60; p <= 69; p++ {
		if !pb.isPagePresent(p) {
			t.Errorf("page %d should be present across word boundary", p)
		}
	}
	if pb.isPagePresent(59) || pb.isPagePresent(70) {
		t.Error("pages just outside the marked range should be absent")
	}
}
