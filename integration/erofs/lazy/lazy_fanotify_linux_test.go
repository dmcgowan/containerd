//go:build linux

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

// lazy_fanotify_linux_test.go is the keystone end-to-end test for the
// on-demand lazy-load mechanism: it mounts a SPARSE EROFS image (only the
// superblock + metadata pre-filled, data chunks left as holes), reads a file
// whose data lives in an unfilled chunk, and asserts the fanotify supervisor
// fired FAN_PRE_ACCESS and filled the chunk on demand — i.e. the read
// succeeds with correct bytes that were NOT present at mount time.
//
// This is the only test that exercises the REAL kernel fanotify pre-content
// path (FAN_CLASS_PRE_CONTENT / FAN_PRE_ACCESS) through a real EROFS mount.
// It requires root, an EROFS-capable kernel, and Linux ≥ 6.13.

package lazy

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	contentindex "github.com/containerd/containerd/v2/core/content/index"
	icache "github.com/containerd/containerd/v2/core/content/index/cache"
	"github.com/containerd/containerd/v2/core/content/index/provider"
	indexregistry "github.com/containerd/containerd/v2/core/content/index/registry"
	blockpkg "github.com/containerd/containerd/v2/plugins/mount/block"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
)

// TestLazyFanotifyOnDemandFill is the real-kernel on-demand fill test.
func TestLazyFanotifyOnDemandFill(t *testing.T) {
	skipIfNeedsRootForMount(t)
	if !blockpkg.FanotifyPreContentSupported() {
		t.Skip("kernel lacks FAN_CLASS_PRE_CONTENT (need Linux ≥ 6.13)")
	}

	ctx := lazyCtx(t)
	store, cs := newLazyStore(t)

	// Build an EROFS image with a file large enough to span several data
	// chunks beyond chunk 0 (which holds the superblock + inline metadata).
	// Use a small 64 KiB chunk size so the metadata chunk and the file's
	// data chunks are distinct, guaranteeing at least one data chunk stays
	// a sparse hole until the container reads it.
	const chunkSize = 64 * 1024
	// 512 KiB of highly-patterned but non-trivial content, verifiable byte-exact.
	bigContent := make([]byte, 512*1024)
	for i := range bigContent {
		bigContent[i] = byte((i*31 + 7) % 251)
	}
	erofsBlob, err := buildErofsWithFilesChunked(t, chunkSize, map[string][]byte{
		"big.bin":   bigContent,
		"small.txt": []byte("hi\n"),
	})
	if err != nil {
		t.Fatalf("buildErofsWithFilesChunked: %v", err)
	}
	if len(erofsBlob.chunks) < 3 {
		t.Fatalf("need ≥3 chunks to guarantee a sparse data chunk, got %d", len(erofsBlob.chunks))
	}
	t.Logf("built EROFS: %d bytes, %d chunks of %d KiB",
		len(erofsBlob.data), len(erofsBlob.chunks), chunkSize/1024)

	// Push to the in-process registry and build a real registry provider.
	reg := newLocalReg(t)
	const repo = "erofs/fanotify"
	blobDesc := reg.pushBlob(t, ctx, repo, erofsBlob.data, contentindex.MediaTypeEROFS)
	blobDesc.Annotations = erofsBlob.desc.Annotations
	_, ref := reg.pushManifest(t, ctx, repo, "v1", []ocispec.Descriptor{blobDesc})
	fetcher := reg.fetcher(t, ctx, ref)

	provName := fmt.Sprintf("registry:%s", blobDesc.Digest)
	regProvider := indexregistry.New(fetcher, provName, indexregistry.Config{})
	provider.Global.Register(regProvider)
	t.Cleanup(func() { provider.Global.Unregister(provName) })

	// Lazy-ingest: chunk index only, NO chunk data.  Every data chunk is a
	// sparse hole at this point.
	if err := store.WriteLazy(ctx, ref, blobDesc, regProvider); err != nil {
		t.Fatalf("WriteLazy: %v", err)
	}
	missingBefore, err := store.MissingChunks(ctx, blobDesc.Digest)
	if err != nil {
		t.Fatalf("MissingChunks: %v", err)
	}
	if len(missingBefore) == 0 {
		t.Fatal("expected all chunks missing after WriteLazy")
	}
	t.Logf("after WriteLazy: %d/%d chunks missing (all sparse)",
		len(missingBefore), len(erofsBlob.chunks))

	// Mount via the real block handler.  Because !handle.AllPresent(), the
	// handler takes the LAZY branch: it pre-fills chunk 0 + metadata, installs
	// the fanotify supervisor on the backing-file inode, then mounts.
	//
	// CRITICAL: the fanotify FAN_CLASS_PRE_CONTENT mark can only be installed
	// on the backing file's inode when that file lives on a filesystem that
	// sets SB_I_ALLOW_HSM (ext4/XFS/btrfs).  It fails with EOPNOTSUPP on
	// tmpfs — and the default TMPDIR (t.TempDir()) is frequently tmpfs.  Place
	// the cache root on an HSM-capable filesystem next to the test binary's
	// working tree (this repo checkout is on btrfs/ext4 in practice).
	cacheParent := hsmCapableDir(t)
	cacheRoot := filepath.Join(cacheParent, "block-cache")
	c := icache.New(cacheRoot, store, cs)
	handler := blockpkg.NewHandler(store, c)

	backingFile := icache.BackingFilePath(cacheRoot, blobDesc.Digest)
	m := blockpkg.NewBlockMount(backingFile,
		"blockid="+blobDesc.Digest.String(), "fill=sparse")
	mp := t.TempDir()

	active, err := handler.Mount(ctx, m, mp, nil)
	if err != nil {
		t.Fatalf("Handler.Mount: %v", err)
	}
	defer func() {
		if err := handler.Unmount(ctx, mp); err != nil {
			t.Errorf("Unmount: %v", err)
		}
	}()

	mode := active.MountData["block.mode"]
	t.Logf("mounted at %s mode=%s fill=%s", mp, mode, active.MountData["block.fill"])
	if mode != "file-backed" {
		// The handler fell back to the eager (fully-filled) path.  On a
		// correctly-configured host this only happens if the fanotify mark
		// couldn't be installed — most commonly because the cache backing
		// file's filesystem lacks SB_I_ALLOW_HSM (e.g. tmpfs).  Fail loudly
		// rather than silently skipping, so a mis-set TMPDIR doesn't hide a
		// real regression in the lazy path.
		t.Fatalf("mount did not take the lazy file-backed path (mode=%q); "+
			"the fanotify supervisor failed to install — check that %s is on an "+
			"HSM-capable filesystem (ext4/XFS/btrfs, not tmpfs)", mode, cacheRoot)
	}

	blockID := blobDesc.Digest.String()
	statsBefore := handler.SupervisorStats(blockID)
	if !statsBefore.Present {
		t.Fatal("no fanotify supervisor installed on the lazy mount")
	}

	// Read the large file in full.  Its data lives in chunks that are still
	// sparse holes; each unfilled page fires FAN_PRE_ACCESS, which the
	// supervisor fills on demand before the read returns.
	got, err := os.ReadFile(filepath.Join(mp, "big.bin"))
	if err != nil {
		t.Fatalf("read big.bin from lazy mount: %v", err)
	}
	if !bytes.Equal(got, bigContent) {
		t.Fatalf("big.bin content mismatch: got %d bytes, want %d (on-demand fill "+
			"served wrong/zero data)", len(got), len(bigContent))
	}
	t.Logf("read big.bin: %d bytes, byte-exact ✓", len(got))

	// Assert the fanotify supervisor actually fired and filled on demand.
	statsAfter := handler.SupervisorStats(blockID)
	t.Logf("supervisor stats: events=%d fills=%d denied=%d",
		statsAfter.EventsReceived, statsAfter.FillsSent, statsAfter.DeniedErrors)

	if statsAfter.EventsReceived == 0 {
		t.Error("no FAN_PRE_ACCESS events received — on-demand fill did not engage " +
			"(the read was served without faulting through fanotify)")
	}
	if statsAfter.FillsSent == 0 {
		t.Error("supervisor sent no fills — unfilled chunks were not fetched on demand")
	}
	if statsAfter.DeniedErrors != 0 {
		t.Errorf("supervisor denied %d reads (fill errors)", statsAfter.DeniedErrors)
	}

	// The previously-sparse data chunks must now be present.
	missingAfter, err := store.MissingChunks(ctx, blobDesc.Digest)
	if err != nil {
		t.Fatalf("MissingChunks (after): %v", err)
	}
	if len(missingAfter) >= len(missingBefore) {
		t.Errorf("no chunks filled on demand: missing before=%d after=%d",
			len(missingBefore), len(missingAfter))
	}
	t.Logf("chunks missing: before=%d after=%d (filled %d on demand)",
		len(missingBefore), len(missingAfter), len(missingBefore)-len(missingAfter))
}

// hsmCapableDir returns a fresh temp directory on a filesystem that supports
// FAN_CLASS_PRE_CONTENT marks (SB_I_ALLOW_HSM: ext4/XFS/btrfs).  The default
// t.TempDir() is often tmpfs, which does NOT support HSM marks, so the lazy
// fanotify path can only be exercised with the cache on a real disk
// filesystem.  We use a directory under the current working directory (the
// repo checkout, in practice ext4/btrfs) and probe it by opening a fanotify
// group and attempting a FAN_PRE_ACCESS mark on a scratch file.  The test is
// skipped if no HSM-capable directory can be found.
func hsmCapableDir(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Skipf("cannot determine working directory: %v", err)
	}
	dir, err := os.MkdirTemp(wd, "lazy-fanotify-cache-")
	if err != nil {
		t.Skipf("cannot create cache dir under %s: %v", wd, err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })

	if !supportsHSMMark(t, dir) {
		t.Skipf("cache dir %s is on a filesystem without SB_I_ALLOW_HSM "+
			"(need ext4/XFS/btrfs); cannot exercise the lazy fanotify path", dir)
	}
	return dir
}

// supportsHSMMark probes whether FAN_CLASS_PRE_CONTENT + FAN_PRE_ACCESS marks
// can be installed on a regular file in dir.  Mirrors what the daemon
// supervisor does, so a positive probe means the real path will work.
func supportsHSMMark(t *testing.T, dir string) bool {
	t.Helper()
	probe := filepath.Join(dir, ".hsm-probe")
	if err := os.WriteFile(probe, []byte("x"), 0644); err != nil {
		return false
	}
	defer os.Remove(probe)

	fd, err := unix.FanotifyInit(unix.FAN_CLASS_PRE_CONTENT|unix.FAN_CLOEXEC,
		unix.O_RDONLY|unix.O_LARGEFILE)
	if err != nil {
		return false
	}
	defer unix.Close(fd)

	pf, err := unix.Open(probe, unix.O_RDONLY|unix.O_LARGEFILE, 0)
	if err != nil {
		return false
	}
	defer unix.Close(pf)

	err = unix.FanotifyMark(fd, unix.FAN_MARK_ADD|unix.FAN_MARK_INODE,
		unix.FAN_PRE_ACCESS, pf, "")
	return err == nil
}
