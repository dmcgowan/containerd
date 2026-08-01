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

package erofs

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/containerd/containerd/v2/core/content"
	contentindex "github.com/containerd/containerd/v2/core/content/index"
	"github.com/containerd/containerd/v2/core/content/index/chunked"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/images/converter"
	"github.com/containerd/containerd/v2/internal/erofsutils"
	"github.com/containerd/containerd/v2/internal/imageoptimize"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// OptimizeOptions configures LayerConvertFuncOptimize.
type OptimizeOptions struct {
	// TracePath is the JSONL trace from `ctrdscope export`.  One
	// trace file may cover multiple layers; the converter filters
	// to each layer's blob digest as it processes.  Required.
	TracePath string

	// CacheRoot is the path to the indexed-content cache directory
	// holding the lazy backing files
	// (typically <state-root>/io.containerd.cache.v1.local/blobs).
	// Layers are located at `<CacheRoot>/<hex>/data`.  Required.
	CacheRoot string

	// ChunkSize is the target *compressed* frame size in bytes for
	// the re-emitted chunked+zstd blob.  0 = chunked.TargetFrameSize.
	ChunkSize int

	// BlockSize is the EROFS block size for the rebuild.  0 =
	// preserve source.
	BlockSize int

	// CoverageMin is a safety floor: when the trace ranks fewer
	// than CoverageMin * TotalFiles of the layer, the converter
	// refuses to optimise (returns the source descriptor
	// unchanged).  Default 0.005 (0.5%).  A pyrochnic of files
	// touched by the trace is enough signal in practice for the
	// optimization to be meaningful.
	CoverageMin float64

	// AllowMissingTrace, when true, causes layers with zero trace
	// events to pass through unchanged instead of returning an
	// error.  Useful for multi-layer images where only a subset
	// has trace coverage.
	AllowMissingTrace bool

	// MetadataFirst, when true, switches the rebuild's on-disk
	// layout so the inode table sits immediately after the SB
	// area instead of at the end of the image.  Combined with
	// trace-derived rank, the resulting chunked+zstd encoding has
	// the SB+metadata in chunk 0 and the hot file payload in the
	// next few chunks — minimising chunks faulted at container
	// start.  Default: on (it's the recommended layout for
	// trace-driven optimisation; turn off to preserve the source's
	// data-first layout for byte-identical comparisons).
	MetadataFirst bool
}

func (o *OptimizeOptions) chunkSize() int {
	if o.ChunkSize <= 0 {
		return chunked.TargetFrameSize
	}
	return o.ChunkSize
}

func (o *OptimizeOptions) coverageMin() float64 {
	if o.CoverageMin <= 0 {
		return 0.005
	}
	return o.CoverageMin
}

// LayerConvertFuncOptimize returns a per-layer converter that
// rebuilds each chunked+zstd EROFS layer with data-block placement
// permuted by a fanotify access trace, then re-emits the chunked
// +zstd blob.  Non-EROFS layers and EROFS layers without a chunk
// index are passed through unchanged.
//
// Pipeline per EROFS chunked layer:
//
//  1. Resolve the materialised cache file for the layer's digest.
//     Refuse if the file does not exist (the layer must have been
//     pulled lazily and warmed by a run of the workload that
//     captured the trace).
//  2. Build a FileLayout from the cache file (offset → file path).
//  3. Load the trace, filter to this layer's blob digest, build a
//     RankFn via imageoptimize.BuildRank.
//  4. Check coverage; refuse if too low.
//  5. Rebuild the EROFS image to a temp file with WithDataOrder(rank).
//  6. If the source carried dm-verity annotations, regenerate the
//     merkle tree against the rebuilt bytes and record the new
//     hash_offset / root_digest.
//  7. Re-emit the chunked+zstd blob via chunked.Build, propagating
//     the source's media type (zstd) and dm-verity boundaries.
//  8. Return the new descriptor with annotations.
func LayerConvertFuncOptimize(opts OptimizeOptions) converter.ConvertFunc {
	return func(ctx context.Context, cs content.Store, desc ocispec.Descriptor) (*ocispec.Descriptor, error) {
		// Filter: only chunked+zstd EROFS layers are eligible.
		if !images.IsLayerType(desc.MediaType) || !erofsutils.IsErofsMediaType(desc.MediaType) {
			return nil, nil
		}
		if desc.Annotations == nil || desc.Annotations[contentindex.AnnotationChunkIndexRange] == "" {
			// Plain EROFS (no chunk index) — re-chunking it would
			// add a chunk index, which is a different mode change;
			// optimisation here is a no-op for now.
			return nil, nil
		}
		blob := desc.Digest.String()
		llog := log.G(ctx).WithField("layer", blob)

		cachePath := filepath.Join(opts.CacheRoot, digestHex(desc.Digest), "data")
		fi, err := os.Stat(cachePath)
		if err != nil {
			if opts.AllowMissingTrace {
				llog.WithError(err).Warn("optimize: cache file missing, passing layer through")
				return nil, nil
			}
			return nil, fmt.Errorf("optimize: cache file %s for layer %s: %w", cachePath, blob, err)
		}

		// Load trace, filter to this blob.
		events, err := imageoptimize.LoadTrace(opts.TracePath, blob)
		if err != nil {
			return nil, fmt.Errorf("optimize: load trace: %w", err)
		}
		if len(events) == 0 {
			if opts.AllowMissingTrace {
				llog.Info("optimize: no trace events for layer, passing through")
				return nil, nil
			}
			return nil, fmt.Errorf("optimize: no trace events for layer %s (use --allow-missing-trace to skip)", blob)
		}

		cacheBytes, err := imageoptimize.ReadFile(cachePath)
		if err != nil {
			return nil, fmt.Errorf("optimize: read cache file %s: %w", cachePath, err)
		}
		if int64(len(cacheBytes)) != fi.Size() {
			return nil, fmt.Errorf("optimize: short read of cache file %s: got %d, want %d",
				cachePath, len(cacheBytes), fi.Size())
		}

		layout, err := imageoptimize.BuildFileLayout(bytes.NewReader(cacheBytes))
		if err != nil {
			return nil, fmt.Errorf("optimize: build file layout: %w", err)
		}
		rank, stats := imageoptimize.BuildRank(layout, events)
		if stats.RankedFiles == 0 {
			return nil, fmt.Errorf("optimize: trace ranked zero files in layer %s (events_unmapped=%d/%d)",
				blob, stats.EventsUnmapped, stats.TotalEvents)
		}
		coverage := stats.Coverage()
		llog.WithField("ranked_files", stats.RankedFiles).
			WithField("total_files", stats.TotalFiles).
			WithField("coverage", coverage).
			WithField("events_total", stats.TotalEvents).
			WithField("events_unmapped", stats.EventsUnmapped).
			Info("optimize: trace-derived rank built")
		if coverage < opts.coverageMin() {
			return nil, fmt.Errorf("optimize: coverage %.3f below --coverage-min %.3f for layer %s",
				coverage, opts.coverageMin(), blob)
		}

		// ── Rebuild the EROFS image with data-block reordering. ─────────
		outTmp, err := os.CreateTemp("", "optimize-erofs-*.erofs")
		if err != nil {
			return nil, fmt.Errorf("optimize: create temp file: %w", err)
		}
		defer os.Remove(outTmp.Name())
		defer outTmp.Close()
		rebuildOpts := imageoptimize.RebuildOptions{
			Rank:          rank,
			BlockSize:     opts.BlockSize,
			MetadataFirst: opts.MetadataFirst,
		}
		if _, err := imageoptimize.RebuildLayer(ctx, bytes.NewReader(cacheBytes), outTmp, rebuildOpts); err != nil {
			return nil, fmt.Errorf("optimize: rebuild layer: %w", err)
		}
		if _, err := outTmp.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("optimize: rewind temp: %w", err)
		}
		rebuiltBytes, err := io.ReadAll(outTmp)
		if err != nil {
			return nil, fmt.Errorf("optimize: read rebuilt: %w", err)
		}

		// ── dm-verity (regenerate against the rebuilt bytes). ───────────
		// The source's annotations are advisory: if it carried
		// dmverity.hash_offset, we re-emit the merkle tree because
		// the data placement (and therefore the verity-protected
		// region) changed.  Block size is taken from the source
		// annotations when present; otherwise the helper's default.
		var combinedBytes []byte
		var verity *erofsutils.DmVerityResult
		needDmVerity := desc.Annotations[contentindex.AnnotationDmVerityRootDigest] != ""
		if needDmVerity {
			combined, vres, vErr := erofsutils.AppendDmVerity(ctx, rebuiltBytes, 0)
			if vErr != nil {
				return nil, fmt.Errorf("optimize: regenerate dm-verity: %w", vErr)
			}
			combinedBytes = combined
			verity = vres
		} else {
			combinedBytes = rebuiltBytes
		}

		// DiffID for the new layer is SHA-256 of the
		// uncompressed combined bytes (EROFS + dm-verity tree).
		diffID := digest.FromBytes(combinedBytes)

		// ── Re-emit chunked+zstd blob. ────────────────────────────────
		cw, err := cs.Writer(ctx,
			content.WithRef("optimize-chunked-blob-"+blob))
		if err != nil && !errdefs.IsAlreadyExists(err) {
			return nil, fmt.Errorf("optimize: open content writer: %w", err)
		}
		if errdefs.IsAlreadyExists(err) {
			return nil, errdefs.ErrAlreadyExists
		}
		if err := cw.Truncate(0); err != nil {
			cw.Close()
			return nil, fmt.Errorf("optimize: truncate content writer: %w", err)
		}

		var forced []int64
		if verity != nil {
			forced = []int64{verity.HashOffset}
		}

		result, berr := chunked.Build(
			bytes.NewReader(combinedBytes), int64(len(combinedBytes)),
			cw, contentindex.MediaTypeEROFSZstd, opts.chunkSize(), forced...)
		if berr != nil {
			cw.Close()
			return nil, fmt.Errorf("optimize: build chunked blob: %w", berr)
		}

		newDigest := cw.Digest()
		if cerr := cw.Commit(ctx, result.Written, newDigest); cerr != nil && !errdefs.IsAlreadyExists(cerr) {
			cw.Close()
			return nil, fmt.Errorf("optimize: commit blob: %w", cerr)
		}
		cw.Close()

		// ── Construct the output descriptor. ─────────────────────────
		newDesc := result.Descriptor
		newDesc.Digest = newDigest
		if newDesc.Annotations == nil {
			newDesc.Annotations = make(map[string]string)
		}
		newDesc.Annotations[contentindex.AnnotationUncompressedDigest] = diffID.String()
		// Propagate dm-verity annotations from the rebuild's tree.
		stampDmVerityAnnotations(newDesc.Annotations, verity)
		// Carry through the source's platform-flag annotations if any.
		for k, v := range desc.Annotations {
			if _, alreadySet := newDesc.Annotations[k]; alreadySet {
				continue
			}
			// Don't blindly carry chunk-index annotations (chunked.Build
			// already emitted fresh ones for the new chunk grid).
			switch k {
			case contentindex.AnnotationChunkIndexRange,
				contentindex.AnnotationChunkIndexDigest,
				contentindex.AnnotationChunkIndexMediaType,
				contentindex.AnnotationUncompressedDigest,
				contentindex.AnnotationDmVerityHashOffset,
				contentindex.AnnotationDmVerityRootDigest,
				contentindex.AnnotationDmVerityBlockSize:
				continue
			}
			newDesc.Annotations[k] = v
		}
		llog.WithField("new_digest", newDigest.String()).
			WithField("chunks", len(result.Chunks)).
			WithField("dm_verity", verity != nil).
			Info("optimize: layer rebuilt")
		return &newDesc, nil
	}
}

// digestHex returns the hex portion of a digest string ("sha256:abc"
// → "abc").  Used to locate cache backing files which are keyed by
// the algorithm-stripped hex.
func digestHex(d digest.Digest) string {
	s := d.String()
	if i := indexColon(s); i >= 0 {
		return s[i+1:]
	}
	return s
}

func indexColon(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] == ':' {
			return i
		}
	}
	return -1
}
