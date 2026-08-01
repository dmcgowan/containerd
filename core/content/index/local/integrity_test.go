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

// integrity_test.go pins the lazy path's content-integrity guarantee: every
// chunk fetched from a ByteProvider is verified against its expected per-chunk
// SHA-256 (from the chunk index) BEFORE being written into the sparse backing
// store.  A tampered byte from the source must be rejected and the chunk left
// unfilled.  This is the userspace integrity mechanism the lazy path relies on
// in lieu of dm-verity (which cannot coexist with on-demand fill — see
// contrib/designs/lazy-erofs-dmverity.md).

package local

import (
	"bytes"
	"context"
	"io"
	"testing"

	contentindex "github.com/containerd/containerd/v2/core/content/index"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	localcs "github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/errdefs"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// tamperProvider serves the real blob for Open (used by WriteLazy to read the
// authentic chunk index) but corrupts a single byte in every Fetch response,
// simulating a malicious/faulty source feeding bad chunk data.
type tamperProvider struct {
	blob      []byte
	tamperAt  int64 // absolute offset in blob to flip (must fall in a fetched range)
	fetchOnly bool  // when true, only Fetch is corrupted; Open stays clean
}

func (p *tamperProvider) Name() string { return "tamper" }

func (p *tamperProvider) Open(_ context.Context, _ ocispec.Descriptor) (content.ReaderAt, error) {
	// Open serves clean bytes so WriteLazy ingests a valid chunk index.
	return &memReaderAt{data: p.blob}, nil
}

func (p *tamperProvider) Fetch(_ context.Context, _ ocispec.Descriptor, off, length int64, _ contentindex.Priority) (io.ReadCloser, error) {
	end := off + length
	if end > int64(len(p.blob)) {
		end = int64(len(p.blob))
	}
	out := make([]byte, end-off)
	copy(out, p.blob[off:end])
	// Corrupt one byte if the tamper offset falls within this range.
	if p.tamperAt >= off && p.tamperAt < end {
		out[p.tamperAt-off] ^= 0xFF
	}
	return io.NopCloser(bytes.NewReader(out)), nil
}

// TestFillBatch_rejectsTamperedChunk verifies FillBatch fails with
// ErrFailedPrecondition when a fetched chunk's bytes don't match the expected
// per-chunk digest, and that the chunk is NOT written (stays missing).
func TestFillBatch_rejectsTamperedChunk(t *testing.T) {
	ctx := namespaces.WithNamespace(context.Background(), "test")
	cs, err := localcs.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore(t, cs)

	blob, desc := buildZstdChunkedBlob(t, []int{4 * 1024, 16 * 1024, 64 * 1024})

	// WriteLazy with a CLEAN provider so the chunk index is authentic.
	clean := &memProvider{name: "clean", blob: blob}
	if err := store.WriteLazy(ctx, "lazy-"+desc.Digest.String(), desc, clean); err != nil {
		t.Fatalf("WriteLazy: %v", err)
	}

	all, err := store.AllChunks(ctx, desc.Digest)
	if err != nil {
		t.Fatalf("AllChunks: %v", err)
	}
	if len(all) < 2 {
		t.Fatalf("need ≥2 chunks, got %d", len(all))
	}

	// Tamper inside the SECOND chunk's on-blob range so chunk 0 could fill
	// but chunk 1 must fail verification.
	tamperOff := all[1].OnBlobStart + 1
	tp := &tamperProvider{blob: blob, tamperAt: tamperOff}

	idxs := make([]int, len(all))
	for i := range all {
		idxs[i] = i
	}
	err = store.FillBatch(ctx, desc.Digest, idxs, tp, contentindex.PriorityForeground)
	if err == nil {
		t.Fatal("FillBatch accepted a tampered chunk — integrity check missing!")
	}
	if !errdefs.IsFailedPrecondition(err) {
		t.Errorf("FillBatch error = %v, want ErrFailedPrecondition", err)
	}

	// The tampered chunk must remain missing (not written to the store).
	missing, err := store.MissingChunks(ctx, desc.Digest)
	if err != nil {
		t.Fatalf("MissingChunks: %v", err)
	}
	var chunk1StillMissing bool
	for _, m := range missing {
		if m.Digest == all[1].Digest {
			chunk1StillMissing = true
		}
	}
	if !chunk1StillMissing {
		t.Error("tampered chunk 1 was written despite hash mismatch")
	}
}

// TestFillChunk_rejectsTamperedChunk verifies the single-chunk fill path
// (FillChunk) applies the same per-chunk digest verification.
func TestFillChunk_rejectsTamperedChunk(t *testing.T) {
	ctx := namespaces.WithNamespace(context.Background(), "test")
	cs, err := localcs.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore(t, cs)

	blob, desc := buildZstdChunkedBlob(t, []int{8 * 1024, 8 * 1024})
	clean := &memProvider{name: "clean", blob: blob}
	if err := store.WriteLazy(ctx, "lazy-"+desc.Digest.String(), desc, clean); err != nil {
		t.Fatalf("WriteLazy: %v", err)
	}

	all, err := store.AllChunks(ctx, desc.Digest)
	if err != nil {
		t.Fatalf("AllChunks: %v", err)
	}

	// Tamper inside chunk 0.
	tp := &tamperProvider{blob: blob, tamperAt: all[0].OnBlobStart + 2}
	err = store.FillChunk(ctx, desc.Digest, 0, tp, contentindex.PriorityForeground)
	if err == nil {
		t.Fatal("FillChunk accepted a tampered chunk — integrity check missing!")
	}
	if !errdefs.IsFailedPrecondition(err) {
		t.Errorf("FillChunk error = %v, want ErrFailedPrecondition", err)
	}
}

// TestFillBatch_acceptsCleanChunks is the positive control: the SAME flow
// with an untampered provider fills every chunk successfully.  Guards against
// the verification being trivially satisfiable (e.g. always-error).
func TestFillBatch_acceptsCleanChunks(t *testing.T) {
	ctx := namespaces.WithNamespace(context.Background(), "test")
	cs, err := localcs.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore(t, cs)

	blob, desc := buildZstdChunkedBlob(t, []int{4 * 1024, 16 * 1024, 64 * 1024})
	clean := &memProvider{name: "clean", blob: blob}
	if err := store.WriteLazy(ctx, "lazy-"+desc.Digest.String(), desc, clean); err != nil {
		t.Fatalf("WriteLazy: %v", err)
	}
	all, _ := store.AllChunks(ctx, desc.Digest)
	idxs := make([]int, len(all))
	for i := range all {
		idxs[i] = i
	}
	if err := store.FillBatch(ctx, desc.Digest, idxs, clean, contentindex.PriorityForeground); err != nil {
		t.Fatalf("FillBatch(clean) failed: %v", err)
	}
	missing, _ := store.MissingChunks(ctx, desc.Digest)
	if len(missing) != 0 {
		t.Errorf("after clean FillBatch: %d chunks still missing, want 0", len(missing))
	}
}
