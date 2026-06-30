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
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"

	"github.com/erofs/go-erofs"
)

// extent is one [start, end) byte range in the EROFS image's
// uncompressed coordinate space (the same coordinate space the
// fanotify trace records).  end is exclusive.
type extent struct {
	start int64
	end   int64
	path  string // absolute path inside the image, with a leading slash
}

// FileLayout indexes every regular file in an EROFS image by its
// uncompressed byte extent, allowing fast lookup of "what file owns
// the bytes at offset O?".  The map is built once and queried many
// times by RankFromTrace.
//
// The byte coordinates are the *file-content* offsets reported by
// go-erofs's DataRange, which run in the same coordinate space as
// the fanotify trace's `off` field (the materialised cache file is
// the raw EROFS image, byte-for-byte).
type FileLayout struct {
	// extents is sorted by start so a binary search locates the
	// owner of any offset in O(log N).
	extents []extent

	// blockSize is the image's reported block size, used to round
	// offsets when comparing against trace ranges.  Optional: the
	// resolver works at byte granularity.
	blockSize uint32
}

// BuildFileLayout opens img (a readable EROFS image) and walks every
// regular file, projecting its DataRange entries onto absolute
// uncompressed byte ranges.  Holes are skipped (they contribute
// nothing to the trace).  Files whose data is inlined into the
// metadata region are also included — their DataRange entries point
// at the inline tail's physical position inside the image.
func BuildFileLayout(img io.ReaderAt) (*FileLayout, error) {
	efs, err := erofs.Open(img)
	if err != nil {
		return nil, fmt.Errorf("imageoptimize: open EROFS: %w", err)
	}

	var bs uint32
	if b, ok := efs.(interface{ BlockSize() uint32 }); ok {
		bs = b.BlockSize()
	}

	layout := &FileLayout{blockSize: bs}
	err = fs.WalkDir(efs, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return fmt.Errorf("imageoptimize: stat %s: %w", p, err)
		}
		// DataRange is on a private erofs type returned by Sys().
		dr, ok := info.(dataRanger)
		if !ok {
			return nil
		}
		ranges := dr.DataRange()
		absPath := "/" + p
		if p == "." {
			absPath = "/"
		}
		for _, r := range ranges {
			if r.Offset < 0 || r.Size <= 0 {
				// Hole entry — no on-disk bytes.
				continue
			}
			layout.extents = append(layout.extents, extent{
				start: r.Offset,
				end:   r.Offset + r.Size,
				path:  absPath,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Slice(layout.extents, func(i, j int) bool {
		return layout.extents[i].start < layout.extents[j].start
	})
	return layout, nil
}

// dataRanger is the local view of fileInfo.DataRange — declared as
// an interface so we don't depend on the unexported fileInfo type.
type dataRanger interface {
	DataRange() []erofs.DataRange
}

// Owner returns the absolute path of the file whose data covers
// `offset`, or "" if the byte falls in a hole / unmapped region.
// Touching adjacent files (one extent ends, another starts) is
// resolved by the first extent containing the byte.
func (l *FileLayout) Owner(offset int64) string {
	// Binary search for the greatest start ≤ offset.
	i := sort.Search(len(l.extents), func(i int) bool {
		return l.extents[i].start > offset
	}) - 1
	if i < 0 {
		return ""
	}
	e := l.extents[i]
	if offset >= e.start && offset < e.end {
		return e.path
	}
	return ""
}

// OwnersInRange returns the unique set of file paths whose data
// covers any byte in [off, off+length).  The result preserves the
// ascending-byte-offset traversal order.
func (l *FileLayout) OwnersInRange(off, length int64) []string {
	if length <= 0 {
		return nil
	}
	end := off + length
	// Find the first extent that could overlap.
	i := sort.Search(len(l.extents), func(i int) bool {
		return l.extents[i].end > off
	})
	var out []string
	seen := map[string]struct{}{}
	for ; i < len(l.extents); i++ {
		e := l.extents[i]
		if e.start >= end {
			break
		}
		if _, ok := seen[e.path]; ok {
			continue
		}
		seen[e.path] = struct{}{}
		out = append(out, e.path)
	}
	return out
}

// AllPaths returns every regular file path the layout indexed.  The
// list is in extent order (which is roughly the on-disk order in
// the source image), suitable for stable tie-breaking.
func (l *FileLayout) AllPaths() []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(l.extents))
	for _, e := range l.extents {
		if _, ok := seen[e.path]; ok {
			continue
		}
		seen[e.path] = struct{}{}
		out = append(out, e.path)
	}
	return out
}

// String is for diagnostics in error messages.
func (l *FileLayout) String() string {
	if l == nil {
		return "<nil FileLayout>"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "FileLayout{extents=%d blockSize=%d}", len(l.extents), l.blockSize)
	return sb.String()
}

// Ensure filepath is imported to silence the implicit dep check.
var _ = filepath.Separator
