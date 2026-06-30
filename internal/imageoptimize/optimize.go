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
	"context"
	"fmt"
	"io"
	"os"

	"github.com/erofs/go-erofs"

	"github.com/containerd/containerd/v2/internal/erofsutils"
)

// RebuildOptions controls a single-layer EROFS rebuild driven by a
// trace-derived RankFn.  The rebuild streams the source image (the
// materialised cache file) through go-erofs's CopyFrom, applying
// WithDataOrder to permute physical data-block placement.  After
// the rebuild, callers can optionally append a fresh dm-verity
// merkle tree and re-emit the chunk-index.
type RebuildOptions struct {
	// Rank: required.  Path → placement rank.  See package doc.
	Rank RankFn

	// BlockSize: optional EROFS block size for the new image.
	// When 0 the source's block size is preserved (recommended).
	BlockSize int

	// BuildTime: optional override for the new image's build
	// timestamp.  When 0 the source's build time is preserved.
	BuildTime uint64

	// TempDir: optional dir for go-erofs's spool file.
	TempDir string

	// MetadataFirst, when true, flips the rebuild's on-disk layout
	// so the inode table sits immediately after the SB area
	// instead of at the END of the image.  Combined with
	// trace-driven Rank, this puts the SB + bulk of the metadata
	// in chunk 0 of the chunked+zstd encoding, and hot file data
	// in the immediately-following chunks — minimising the number
	// of chunks faulted during a typical container start.  See
	// erofs.WithMetadataFirst for the writer-side semantics.
	MetadataFirst bool
}

// RebuildLayer reads an EROFS image from `src` (typically the
// materialised lazy-cache backing file) and writes a re-ordered
// rebuild to `out`.  Returns the size of bytes written.
//
// The rebuild preserves the logical filesystem byte-for-byte from
// the kernel's perspective: same files at same paths with same
// content, mode, UID/GID, xattrs, mtimes.  Only the physical
// placement of file data blocks is permuted, controlled by
// opts.Rank.  Inode NIDs change (they're a function of placement),
// but no externally-visible identifier does.
//
// Note: this does NOT append dm-verity or build a chunk index;
// those are the optimizer's responsibility — see the caller
// (cmd/ctr/commands/images/optimize.go) for the full pipeline.
func RebuildLayer(ctx context.Context, src io.ReaderAt, out io.WriteSeeker, opts RebuildOptions) (int64, error) {
	if opts.Rank == nil {
		return 0, fmt.Errorf("imageoptimize: RebuildOptions.Rank is required")
	}
	srcImg, err := erofs.Open(src)
	if err != nil {
		return 0, fmt.Errorf("imageoptimize: open source EROFS: %w", err)
	}

	createOpts, err := layoutOpts(opts)
	if err != nil {
		return 0, err
	}
	if opts.BlockSize > 0 {
		createOpts = append(createOpts, erofs.WithBlockSize(opts.BlockSize))
	}
	if opts.BuildTime > 0 {
		createOpts = append(createOpts, erofs.WithBuildTime(opts.BuildTime, 0))
	}
	if opts.TempDir != "" {
		createOpts = append(createOpts, erofs.WithTempDir(opts.TempDir))
	}

	w := erofs.Create(out, createOpts...)
	if err := w.CopyFrom(srcImg); err != nil {
		return 0, fmt.Errorf("imageoptimize: CopyFrom: %w", err)
	}
	if err := w.Close(); err != nil {
		return 0, fmt.Errorf("imageoptimize: writer close: %w", err)
	}

	// Report the resulting size.
	cur, err := out.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, fmt.Errorf("imageoptimize: tell: %w", err)
	}
	return cur, nil
}

// AppendDmVerity wraps erofsutils.AppendDmVerity for the in-memory
// path used by the optimiser: read the (small/medium) reordered
// EROFS image into a byte slice, append a fresh dm-verity merkle
// tree, return (combined bytes, hash_offset, root_digest, block_size).
//
// Kept here as a thin convenience so optimize.go callers don't need
// to import erofsutils directly.
func AppendDmVerity(ctx context.Context, erofsBytes []byte, blockSize uint32) ([]byte, int64, string, uint32, error) {
	combined, res, err := erofsutils.AppendDmVerity(ctx, erofsBytes, blockSize)
	if err != nil {
		return nil, 0, "", 0, err
	}
	if res == nil {
		return combined, 0, "", 0, nil
	}
	return combined, res.HashOffset, res.RootDigest, res.BlockSize, nil
}

// ReadAll is a tiny helper to materialise an io.ReaderAt → []byte for
// in-memory pipelines (chunk-index Build wants both a ReaderAt and a
// known size; the optimiser already has the size from Stat).
func ReadAll(r io.ReaderAt, size int64) ([]byte, error) {
	buf := make([]byte, size)
	if _, err := r.ReadAt(buf, 0); err != nil && err != io.EOF {
		return nil, err
	}
	return buf, nil
}

// ReadFile is a convenience for the common case of "open this file
// path and slurp it" used by the optimiser CLI when given the
// materialised cache file path.
func ReadFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}
