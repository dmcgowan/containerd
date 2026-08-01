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

// Package erofstest builds small, real EROFS images with a synthetic raw
// (uncompressed) chunk index for tests and experiments that need to
// exercise the lazy-loading path — content-index ingest, cache fill,
// fanotify/ublk substrates — without a real registry or a production
// zstd-chunked image.
//
// This is intentionally not part of internal/erofsutils, which builds
// production image formats; this package builds the minimal synthetic
// shape the lazy content-index code (core/content/index/local) needs to
// parse, nothing more.
package erofstest

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"

	contentindex "github.com/containerd/containerd/v2/core/content/index"
	"github.com/containerd/containerd/v2/internal/erofsutils"
	goerofs "github.com/erofs/go-erofs"
	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// Blob holds a real EROFS filesystem image (built via go-erofs) plus a
// synthetic raw chunk index over it — the wire format
// core/content/index/local parses for lazy ingest.
type Blob struct {
	Desc      ocispec.Descriptor
	Data      []byte   // full blob bytes: [erofs image][chunk index]
	Chunks    [][]byte // per-chunk uncompressed payloads
	ChunkRefs []contentindex.ChunkRef
	ImageSize int64 // length of the EROFS image portion (excludes chunk index)

	// Verity is non-nil when the image was built by
	// BuildWithFilesChunkedVerity: it carries the "dmverity-roothash=",
	// "dmverity-hashoffset=", and "dmverity-blocksize=" mount option
	// values for the appended merkle tree.
	Verity *erofsutils.DmVerityResult
}

// BuildWithFilesChunked builds a real EROFS image containing files, slices
// it into chunkSize-byte raw chunks, and appends a chunk-index section
// describing them, producing a Blob ready for a
// core/content/index.Store.WriteLazy call (via a ByteProvider), or for
// direct use as an NBD/ublk/loop backing store. workDir is used for a
// scratch temp file during the build (not retained afterward).
func BuildWithFilesChunked(workDir string, chunkSize int, files map[string][]byte) (*Blob, error) {
	imgData, err := buildRawImage(workDir, files)
	if err != nil {
		return nil, err
	}
	return chunkAndIndex(imgData, chunkSize, nil)
}

// BuildWithFilesChunkedVerity is BuildWithFilesChunked plus a dm-verity
// merkle tree (internal/erofsutils.AppendDmVerity, no-superblock mode)
// appended directly after the EROFS image and before chunking — so the
// tree is itself part of the lazily-fillable, chunk-indexed blob content,
// exactly like a real verity-enabled image produced by
// core/images/converter/erofs. The returned Blob's ImageSize covers
// [erofs image][merkle tree] together (both need to flow through the same
// on-demand fill path); Blob.Verity carries the "dmverity-roothash=" /
// "dmverity-hashoffset=" / "dmverity-blocksize=" mount option values for
// the appended tree.
func BuildWithFilesChunkedVerity(ctx context.Context, workDir string, chunkSize int, verityBlockSize uint32, files map[string][]byte) (*Blob, error) {
	imgData, err := buildRawImage(workDir, files)
	if err != nil {
		return nil, err
	}
	if verityBlockSize == 0 {
		verityBlockSize = 4096
	}
	if rem := len(imgData) % int(verityBlockSize); rem != 0 {
		imgData = append(imgData, make([]byte, int(verityBlockSize)-rem)...)
	}
	combined, result, err := erofsutils.AppendDmVerity(ctx, imgData, verityBlockSize)
	if err != nil {
		return nil, fmt.Errorf("append dm-verity tree: %w", err)
	}
	return chunkAndIndex(combined, chunkSize, result)
}

// buildRawImage builds a plain EROFS image containing files via go-erofs
// and returns its raw bytes, verifying the EROFS magic. workDir is used
// for a scratch temp file during the build (not retained afterward).
func buildRawImage(workDir string, files map[string][]byte) ([]byte, error) {
	imgFile, err := os.CreateTemp(workDir, "erofs-*.img")
	if err != nil {
		return nil, fmt.Errorf("create tmp: %w", err)
	}
	defer func() {
		imgFile.Close()
		os.Remove(imgFile.Name())
	}()

	w := goerofs.Create(imgFile, goerofs.WithBuildTime(0, 0))
	for name, data := range files {
		if dir := filepath.Dir(name); dir != "." {
			_ = w.Mkdir(dir, 0755) // ignore "already exists"
		}
		f, err := w.Create(name)
		if err != nil {
			return nil, fmt.Errorf("erofs Create %s: %w", name, err)
		}
		if _, err := f.Write(data); err != nil {
			f.Close()
			return nil, fmt.Errorf("erofs Write %s: %w", name, err)
		}
		if err := f.Close(); err != nil {
			return nil, fmt.Errorf("erofs Close %s: %w", name, err)
		}
		_ = w.Chmod(name, 0755)
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("erofs Close: %w", err)
	}

	imgData, err := os.ReadFile(imgFile.Name())
	if err != nil {
		return nil, fmt.Errorf("read erofs image: %w", err)
	}
	if len(imgData) == 0 {
		return nil, fmt.Errorf("erofs image is empty")
	}
	if len(imgData) >= 1028 {
		magic := imgData[1024:1028]
		want := []byte{0xE2, 0xE1, 0xF5, 0xE0}
		if !bytes.Equal(magic, want) {
			return nil, fmt.Errorf("bad EROFS magic: %x", magic)
		}
	}
	return imgData, nil
}

// chunkAndIndex slices imgData (an EROFS image, optionally with an
// appended dm-verity tree) into chunkSize-byte raw chunks and appends a
// synthetic chunk-index section describing them, producing a Blob. verity
// is nil for a plain (non-verity) image.
func chunkAndIndex(imgData []byte, chunkSize int, verity *erofsutils.DmVerityResult) (*Blob, error) {
	numChunks := (len(imgData) + chunkSize - 1) / chunkSize
	chunks := make([][]byte, numChunks)
	for i := 0; i < numChunks; i++ {
		start := i * chunkSize
		end := min(start+chunkSize, len(imgData))
		chunks[i] = make([]byte, end-start)
		copy(chunks[i], imgData[start:end])
	}

	hashes := make([]godigest.Digest, numChunks)
	for i, c := range chunks {
		hashes[i] = godigest.SHA256.FromBytes(c)
	}

	// Chunk-index header (32 bytes): Magic(4) Version(1) CompressionType=0(1)
	// Flags(2) UncompressedSize(8) NumChunks(4) HashAlgo=1(1) HashSize=32(1) Reserved(10).
	header := make([]byte, 32)
	copy(header[0:4], "\xcd\xe4\xec\x67")
	header[4] = 1
	header[5] = 0
	putU64LE(header[8:16], uint64(len(imgData)))
	putU32LE(header[16:20], uint32(numChunks))
	header[20] = 1
	header[21] = 32

	var entries []byte
	for i := 0; i < numChunks; i++ {
		e := make([]byte, 48)
		off := int64(i * chunkSize)
		putU64LE(e[0:8], uint64(off))
		putU64LE(e[8:16], uint64(off))
		decoded, err := hexDecode(hashes[i].Encoded())
		if err != nil {
			return nil, fmt.Errorf("decode digest: %w", err)
		}
		copy(e[16:48], decoded)
		entries = append(entries, e...)
	}

	chunkIndexPayload := append(header, entries...)
	blob := append(append([]byte(nil), imgData...), chunkIndexPayload...)
	blobDigest := godigest.SHA256.FromBytes(blob)
	indexStart := int64(len(imgData))

	desc := ocispec.Descriptor{
		MediaType: contentindex.MediaTypeEROFS,
		Digest:    blobDigest,
		Size:      int64(len(blob)),
		Annotations: map[string]string{
			contentindex.AnnotationChunkIndexRange: fmt.Sprintf("%d", indexStart),
		},
	}

	refs := make([]contentindex.ChunkRef, numChunks)
	for i := 0; i < numChunks; i++ {
		off := int64(i * chunkSize)
		end := off + int64(len(chunks[i]))
		refs[i] = contentindex.ChunkRef{
			Digest:      hashes[i],
			Offset:      off,
			Length:      int64(len(chunks[i])),
			OnBlobStart: off,
			OnBlobEnd:   end,
		}
	}

	return &Blob{Desc: desc, Data: blob, Chunks: chunks, ChunkRefs: refs, ImageSize: int64(len(imgData)), Verity: verity}, nil
}

func putU32LE(b []byte, v uint32) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
	b[3] = byte(v >> 24)
}

func putU64LE(b []byte, v uint64) {
	putU32LE(b[:4], uint32(v))
	putU32LE(b[4:], uint32(v>>32))
}

func hexDecode(s string) ([]byte, error) {
	if len(s)%2 != 0 {
		return nil, fmt.Errorf("odd-length hex string")
	}
	b := make([]byte, len(s)/2)
	for i := 0; i < len(s); i += 2 {
		b[i/2] = hexNibble(s[i])<<4 | hexNibble(s[i+1])
	}
	return b, nil
}

func hexNibble(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10
	}
	return 0
}
