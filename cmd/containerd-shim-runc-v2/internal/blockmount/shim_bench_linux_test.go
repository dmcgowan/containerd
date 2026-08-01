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

// shim_bench_linux_test.go measures the shim's two lazy-loading substrates
// (fanotify and ublk) against each other through the REAL Handler, the REAL
// ttrpc BlockCache Fill stream, and a REAL kernel mount — reusing the exact
// harness shim_lazy_linux_test.go uses for correctness, but for throughput
// instead of pass/fail.
//
// Three questions are covered, matching what actually matters for a
// fanotify → ublk migration decision:
//
//  1. Cold fill: mount a fresh sparse image and read it sequentially for
//     the first time, driving every chunk through the Fill RPC. This is
//     the case both substrates were designed for.
//  2. Warm re-read: once every chunk is resident (fanotify: the mark has
//     been removed and the mount is a plain fully-populated mount with
//     zero shim overhead; ublk: the bitmap fast path skips the RPC but
//     every read still round-trips through io_uring to this process),
//     how much steady-state overhead does staying on the ublk substrate
//     cost after there is no more filling left to do?
//  3. Page cache impact: does routing reads through a ublk device (which
//     necessarily performs its own buffered pread against the shared
//     backing file to answer each block request) result in the same data
//     being resident in the kernel page cache twice — once for the
//     backing regular file, once for the ublk-mounted filesystem — where
//     the fanotify path's direct file-backed EROFS mount (no intervening
//     device at all) does not?
package blockmount

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
	"unsafe"

	apitypes "github.com/containerd/containerd/api/types"
	icache "github.com/containerd/containerd/v2/core/content/index/cache"
	"github.com/containerd/containerd/v2/internal/dmverity"
	"github.com/containerd/containerd/v2/internal/erofstest"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/testutil"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// benchFileSize and benchChunkSize control the synthetic image size used by
// every benchmark in this file. 32MiB / 256KiB (128 chunks) is large enough
// that per-request/per-syscall fixed overhead doesn't dominate the
// measurement, small enough that building the EROFS image and running the
// full suite stays fast.
const (
	benchFileSize  = 32 << 20
	benchChunkSize = 256 << 10
)

// benchMount is a mounted block device (either substrate) plus everything
// needed to drive it and tear it down, shared by every benchmark below.
type benchMount struct {
	h       *Handler
	rootfs  string
	backing string // path to the shared sparse backing file
	server  *realBlockCacheServer
}

// benchBackingDir returns a directory on the same real filesystem
// shimHSMCapableDir uses (btrfs on an NVMe SSD in this environment), but
// without the FAN_CLASS_PRE_CONTENT probe/skip that helper does for
// fanotify's sake — ublk and eager-path benchmarks don't need HSM support,
// but still need to land on the same real storage as the fanotify
// benchmarks for a fair comparison. Every substrate's backing file (see
// benchMount.backing) should be created under a directory returned by
// this function or shimHSMCapableDir, never t.TempDir()/b.TempDir(),
// which resolve to tmpfs (RAM) on this and many other systems — measuring
// "cost" against a RAM-backed file for one substrate and a disk-backed
// file for another silently compares storage backends, not substrates.
func benchBackingDir(t testing.TB) string {
	t.Helper()
	return benchBackingDirRoot(t, "shim-bench-")
}

// dropPageCache forces the next read of anything not already resident to
// actually reach the backing filesystem/storage device, rather than being
// served from a warm page cache left over from writing it moments earlier
// (as would otherwise happen every time: the fill path's own writes leave
// the exact pages a "cold" read-back would need already resident). sync(2)
// first, so drop_caches — which only reclaims clean pages — doesn't skip
// pages the fill just wrote that haven't been written back yet. Requires
// root (tests using this are already root-gated) and is process/system
// wide: it also drops any other cache resident in this OS instance's page
// cache, which is fine for a benchmark run but would be inappropriate to
// do on a shared/production host.
func dropPageCache(t testing.TB) {
	t.Helper()
	unix.Sync()
	f, err := os.OpenFile("/proc/sys/vm/drop_caches", os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString("3\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

// startBenchMount builds a fresh blob under workDir and mounts it via the
// real Handler with the given fill option, exactly like mountAndVerifyInner
// but without the correctness assertions or automatic teardown — callers
// benchmark against the returned mount and call unmount() themselves.
func startBenchMount(t testing.TB, workDir, fillOpt string, blob *erofstest.Blob) *benchMount {
	t.Helper()
	return startBenchMountOpts(t, workDir, fillOpt, blob)
}

// startBenchMountOpts is startBenchMount plus arbitrary extra mount options
// — used by the verity benchmarks below to add "dmverity-roothash=" et al.
func startBenchMountOpts(t testing.TB, workDir, fillOpt string, blob *erofstest.Blob, extraOpts ...string) *benchMount {
	t.Helper()
	ctx := namespaces.WithNamespace(context.Background(), "blockmount-shim-test")

	srvRoot := filepath.Join(workDir, "srv-"+fillOpt)
	server := startRealBlockCacheServer(t, srvRoot, blob)
	backingFile := icache.BackingFilePath(filepath.Join(srvRoot, "block-cache"), blob.Desc.Digest)

	h := NewHandler(server.ttrpcAddr)
	rootfs := filepath.Join(workDir, "mnt-"+fillOpt)
	require.NoError(t, os.MkdirAll(rootfs, 0755))

	opts := append([]string{"blockid=" + blob.Desc.Digest.String(), fillOpt}, extraOpts...)
	mounts := []*apitypes.Mount{{
		Type:    "block",
		Source:  backingFile,
		Options: opts,
	}}
	remaining, err := h.MountAll(ctx, mounts, rootfs, "")
	require.NoError(t, err)
	require.Empty(t, remaining)

	return &benchMount{h: h, rootfs: rootfs, backing: backingFile, server: server}
}

func (m *benchMount) unmount(t testing.TB) {
	t.Helper()
	ctx := namespaces.WithNamespace(context.Background(), "blockmount-shim-test")
	require.NoError(t, m.h.Unmount(ctx, m.rootfs))
}

// waitFullyResident polls the in-process page bitmap for the mount's
// substrate until every chunk is marked present, i.e. the state a
// production mount reaches once a container has read the whole file at
// least once. For fanotify this is also the point at which promote() has
// (or is about to) remove the mark, reducing the mount to a plain,
// fully-populated filesystem with no supervisor goroutines left running.
func waitFullyResident(t testing.TB, bm *benchMount, timeout time.Duration) {
	t.Helper()
	h := bm.h
	h.mu.Lock()
	am := h.mounts[bm.rootfs]
	h.mu.Unlock()
	require.NotNil(t, am)

	deadline := time.Now().Add(timeout)
	for {
		var done bool
		if am.ublk != nil {
			done = am.ublk.be.pb.allPresent()
		} else if am.supervisor != nil {
			done = am.supervisor.pb.allPresent()
		} else {
			done = true // full-fill fallback path: already fully resident by the time Mount returned
		}
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("mount did not reach fully-resident state within %v", timeout)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// buildBenchBlob builds the shared synthetic image used by every benchmark.
func buildBenchBlob(t testing.TB, workDir string) (*erofstest.Blob, []byte) {
	t.Helper()
	content := patternedTestContent(benchFileSize)
	blob, err := erofstest.BuildWithFilesChunked(workDir, benchChunkSize, map[string][]byte{
		"big.bin":   content,
		"small.txt": []byte("hi\n"),
	})
	require.NoError(t, err)
	return blob, content
}

// buildBenchBlobVerity is buildBenchBlob plus an appended dm-verity merkle
// tree (see erofstest.BuildWithFilesChunkedVerity), for the ublk+dm-verity
// benchmark scenarios below.
func buildBenchBlobVerity(t testing.TB, workDir string) (*erofstest.Blob, []byte) {
	t.Helper()
	content := patternedTestContent(benchFileSize)
	blob, err := erofstest.BuildWithFilesChunkedVerity(context.Background(), workDir, benchChunkSize, 4096, map[string][]byte{
		"big.bin":   content,
		"small.txt": []byte("hi\n"),
	})
	require.NoError(t, err)
	require.NotNil(t, blob.Verity)
	return blob, content
}

// verityMountOpts returns the "dmverity-*" mount options for blob, which
// must have been built via buildBenchBlobVerity.
func verityMountOpts(blob *erofstest.Blob) []string {
	return []string{
		"dmverity-roothash=" + blob.Verity.RootDigest,
		"dmverity-hashoffset=" + strconv.FormatInt(blob.Verity.HashOffset, 10),
		"dmverity-blocksize=" + strconv.FormatUint(uint64(blob.Verity.BlockSize), 10),
	}
}

// ── 1. Cold fill: fresh mount, first full sequential read ─────────────────

// TestShimColdFillBenchmark times mount() + a single first-pass sequential
// read of the whole file for each substrate, starting from a completely
// sparse backing file — the scenario both substrates exist to serve. Run
// with -v to see the results; this is a benchmark disguised as a Test
// (rather than a testing.B) because the "operation" being measured
// (mount+cold-fill) is inherently one-shot per fresh sparse file, not a
// tight loop testing.B's b.N model fits well.
func TestShimColdFillBenchmark(t *testing.T) {
	testutil.RequiresRoot(t)
	requiresErofsKernel(t)

	const trials = 3
	type scenario struct {
		name    string
		fillOpt string
		setup   func(t testing.TB) string // returns workDir
	}
	scenarios := []scenario{
		{
			name:    "Ublk",
			fillOpt: "fill=sparse-ublk",
			setup:   func(t testing.TB) string { requireUblkDrv(t); return benchBackingDir(t) },
		},
		{
			name:    "Fanotify",
			fillOpt: "fill=sparse",
			setup: func(t testing.TB) string {
				if !isFanotifyPreContentSupported() {
					t.Skip("kernel lacks FAN_CLASS_PRE_CONTENT (need Linux >= 6.13)")
				}
				return shimHSMCapableDir(t)
			},
		},
	}

	type result struct {
		name    string
		elapsed time.Duration
		mib     float64
	}
	var results []result

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			var total time.Duration
			for i := 0; i < trials; i++ {
				workDir := sc.setup(t)
				blob, content := buildBenchBlob(t, workDir)

				// Drop the page cache before each trial. Note what this
				// does and doesn't achieve: every byte in this trial's
				// backing file is being written for the very first time
				// (a fresh workDir per trial, per sc.setup), and the
				// read-back that immediately follows the write is
				// necessarily served from the page cache the write itself
				// just populated — there is no way to force that specific
				// read onto real storage without either an artificial
				// delay or intrusive changes to the fill path, and doing
				// so wouldn't reflect anything a real cold container
				// start does either. What this drop actually buys is
				// hygiene: without it, a prior trial's (or an unrelated
				// process's) resident pages, dentries, and btrfs metadata
				// stay warm and could make writeback/allocation timing
				// unrealistically fast in a way that has nothing to do
				// with the substrate being measured. The genuinely
				// storage-bound "does this actually reach disk" case is
				// benchColdCacheRandomReadSized below, which re-reads data
				// already resident from an earlier pass and explicitly
				// evicts both the mounted file's and the backing file's
				// page cache before each read.
				dropPageCache(t)

				start := time.Now()
				bm := startBenchMount(t, workDir, sc.fillOpt, blob)
				got, err := os.ReadFile(filepath.Join(bm.rootfs, "big.bin"))
				elapsed := time.Since(start)
				require.NoError(t, err)
				require.True(t, bytes.Equal(got, content))
				bm.unmount(t)

				total += elapsed
				t.Logf("%s trial %d: cold mount+sequential-read of %d MiB took %v (%.1f MiB/s)",
					sc.name, i, benchFileSize>>20, elapsed, float64(benchFileSize>>20)/elapsed.Seconds())
			}
			avg := total / trials
			mib := float64(benchFileSize>>20) / avg.Seconds()
			t.Logf("%s: average over %d trials: %v (%.1f MiB/s)", sc.name, trials, avg, mib)
			results = append(results, result{sc.name, avg, mib})
		})
	}

	for _, r := range results {
		t.Logf("SUMMARY cold-fill %-9s avg=%-12v throughput=%.1f MiB/s", r.name, r.elapsed, r.mib)
	}
}

// ── 2. Warm re-read: steady-state throughput once nothing is left to fill ──

func setupWarmMount(b *testing.B, fillOpt string) (*benchMount, []byte) {
	b.Helper()
	testutil.RequiresRoot(b)
	requiresErofsKernel(b)
	if fillOpt == "fill=sparse-ublk" {
		requireUblkDrv(b)
	} else if !isFanotifyPreContentSupported() {
		b.Skip("kernel lacks FAN_CLASS_PRE_CONTENT (need Linux >= 6.13)")
	}

	var workDir string
	if fillOpt == "fill=sparse-ublk" {
		workDir = benchBackingDir(b)
	} else {
		workDir = shimHSMCapableDir(b)
	}
	blob, content := buildBenchBlob(b, workDir)
	bm := startBenchMount(b, workDir, fillOpt, blob)

	// Drive one full sequential read to fill every chunk, then wait for
	// the substrate to reach its steady "nothing left to fill" state
	// (fanotify: mark removed / promoted; ublk: bitmap fully set) before
	// starting the timed loop.
	got, err := os.ReadFile(filepath.Join(bm.rootfs, "big.bin"))
	require.NoError(b, err)
	require.True(b, bytes.Equal(got, content))
	waitFullyResident(b, bm, 10*time.Second)

	b.Cleanup(func() { bm.unmount(b) })
	return bm, content
}

func benchSequentialRead(b *testing.B, path string, fileSize int64) {
	f, err := os.Open(path)
	require.NoError(b, err)
	defer f.Close()

	buf := make([]byte, benchChunkSize)
	b.SetBytes(benchChunkSize)
	b.ResetTimer()
	var off int64
	for i := 0; i < b.N; i++ {
		n, err := f.ReadAt(buf, off)
		if err != nil && err != io.EOF {
			b.Fatalf("ReadAt(off=%d): %v", off, err)
		}
		off += int64(n)
		if off+benchChunkSize > fileSize {
			off = 0
		}
	}
}

func benchRandomRead(b *testing.B, path string, fileSize int64) {
	benchRandomReadSized(b, path, fileSize, benchChunkSize)
}

// benchRandomReadSized is like benchRandomRead but with a caller-supplied
// read size. Small (page-granularity) reads isolate per-request round-trip
// overhead — the fixed cost of a page fault / fanotify event or a ublk
// io_uring submit+complete cycle — from raw memory-copy throughput, which
// dominates and masks that overhead once read sizes reach hundreds of KiB
// (see BenchmarkWarm*Read_* results, which converge to within a few percent
// of each other at 256KiB reads).
func benchRandomReadSized(b *testing.B, path string, fileSize int64, size int) {
	f, err := os.Open(path)
	require.NoError(b, err)
	defer f.Close()

	buf := make([]byte, size)
	r := rand.New(rand.NewSource(1))
	maxOff := fileSize - int64(size)
	b.SetBytes(int64(size))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		off := r.Int63n(maxOff)
		off -= off % 4096
		if _, err := f.ReadAt(buf, off); err != nil && err != io.EOF {
			b.Fatalf("ReadAt(off=%d): %v", off, err)
		}
	}
}

func BenchmarkWarmSequentialRead_FanotifyPromoted(b *testing.B) {
	bm, content := setupWarmMount(b, "fill=sparse")
	benchSequentialRead(b, filepath.Join(bm.rootfs, "big.bin"), int64(len(content)))
}

func BenchmarkWarmSequentialRead_UblkFilled(b *testing.B) {
	bm, content := setupWarmMount(b, "fill=sparse-ublk")
	benchSequentialRead(b, filepath.Join(bm.rootfs, "big.bin"), int64(len(content)))
}

func BenchmarkWarmRandomRead_FanotifyPromoted(b *testing.B) {
	bm, content := setupWarmMount(b, "fill=sparse")
	benchRandomRead(b, filepath.Join(bm.rootfs, "big.bin"), int64(len(content)))
}

func BenchmarkWarmRandomRead_UblkFilled(b *testing.B) {
	bm, content := setupWarmMount(b, "fill=sparse-ublk")
	benchRandomRead(b, filepath.Join(bm.rootfs, "big.bin"), int64(len(content)))
}

// 4KiB (single page) random reads: isolates per-request round-trip
// overhead from memory-copy throughput. See benchRandomReadSized's doc.
func BenchmarkWarmRandomRead4K_FanotifyPromoted(b *testing.B) {
	bm, content := setupWarmMount(b, "fill=sparse")
	benchRandomReadSized(b, filepath.Join(bm.rootfs, "big.bin"), int64(len(content)), 4096)
}

func BenchmarkWarmRandomRead4K_UblkFilled(b *testing.B) {
	bm, content := setupWarmMount(b, "fill=sparse-ublk")
	benchRandomReadSized(b, filepath.Join(bm.rootfs, "big.bin"), int64(len(content)), 4096)
}

// BenchmarkColdCacheRandomRead4K_* forces every read to actually reach the
// substrate's serving path (fanotify-promoted: the plain file-backed EROFS
// mount reading the backing file directly; ublk: the block layer routing
// through ublk_drv into our backend's ReadAt) by evicting the mounted
// file's own EROFS-level page cache before each measured read, while
// deliberately leaving the shared backing file's own page cache warm — so
// the underlying bytes are still a RAM-speed copy away either way, and the
// only thing being measured is each substrate's software path to get them
// back into the mount's cache.
func BenchmarkColdCacheRandomRead4K_FanotifyPromoted(b *testing.B) {
	bm, content := setupWarmMount(b, "fill=sparse")
	benchColdCacheRandomReadSized(b, bm, int64(len(content)), 4096)
}

func BenchmarkColdCacheRandomRead4K_UblkFilled(b *testing.B) {
	bm, content := setupWarmMount(b, "fill=sparse-ublk")
	benchColdCacheRandomReadSized(b, bm, int64(len(content)), 4096)
}

func benchColdCacheRandomReadSized(b *testing.B, bm *benchMount, fileSize int64, size int) {
	path := filepath.Join(bm.rootfs, "big.bin")
	f, err := os.Open(path)
	require.NoError(b, err)
	defer f.Close()

	// Also evict the shared backing file's own page cache, not just the
	// mounted file's: TestShimPageCacheResidency established that EROFS
	// keeps its own per-inode cache for a mounted file that is entirely
	// separate from the backing regular file's own page cache, even for
	// the fanotify substrate's file-backed (no loop, no ublk) mount — so
	// evicting only the mounted file leaves the backing file's cache
	// warm underneath, and a "cold" re-read would still be satisfied
	// from RAM one layer down instead of reaching real storage. With
	// benchBackingDir putting every substrate's backing file on the same
	// real (non-tmpfs) filesystem, evicting both makes this benchmark's
	// re-reads actually reach the storage device.
	bf, err := os.Open(bm.backing)
	require.NoError(b, err)
	defer bf.Close()

	buf := make([]byte, size)
	r := rand.New(rand.NewSource(1))
	maxOff := fileSize - int64(size)
	b.SetBytes(int64(size))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		require.NoError(b, unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED))
		require.NoError(b, unix.Fadvise(int(bf.Fd()), 0, 0, unix.FADV_DONTNEED))
		off := r.Int63n(maxOff)
		off -= off % 4096
		b.StartTimer()
		if _, err := f.ReadAt(buf, off); err != nil && err != io.EOF {
			b.Fatalf("ReadAt(off=%d): %v", off, err)
		}
	}
}

// ── 3. Page cache impact: is the same data resident in RAM twice? ─────────

// mincoreResidency mmaps the whole file at path and reports how many bytes
// of it are currently resident in the page cache (i.e. would not require a
// disk/backend read), using mincore(2). It does not fault any pages in
// itself — mmap with MAP_SHARED does not populate the mapping — so this is
// a read-only observation of whatever's already cached for that specific
// file (or block device node), independent of any other process's view of
// the same data through a different cache.
func mincoreResidency(path string) (residentBytes, totalBytes int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return 0, 0, err
	}
	size := st.Size()
	if size == 0 {
		return 0, 0, nil
	}

	data, err := unix.Mmap(int(f.Fd()), 0, int(size), unix.PROT_READ, unix.MAP_SHARED)
	if err != nil {
		return 0, 0, fmt.Errorf("mmap %s: %w", path, err)
	}
	defer unix.Munmap(data)

	pageSize := int64(os.Getpagesize())
	numPages := (size + pageSize - 1) / pageSize
	vec := make([]byte, numPages)
	if err := mincore(data, vec); err != nil {
		return 0, 0, fmt.Errorf("mincore %s: %w", path, err)
	}
	var resident int64
	for _, b := range vec {
		if b&1 == 1 {
			resident++
		}
	}
	return resident * pageSize, size, nil
}

// mincore wraps the mincore(2) syscall, absent from the vendored
// golang.org/x/sys/unix as a typed helper (only SYS_MINCORE, the raw
// syscall number, is exported) — call it directly via unix.Syscall.
func mincore(addr []byte, vec []byte) error {
	_, _, errno := unix.Syscall(unix.SYS_MINCORE,
		uintptr(unsafe.Pointer(&addr[0])),
		uintptr(len(addr)),
		uintptr(unsafe.Pointer(&vec[0])),
	)
	if errno != 0 {
		return errno
	}
	return nil
}

// mincoreResidencyBlockDev is like mincoreResidency but for a block device
// node (e.g. /dev/ublkb3): it needs the device's logical size from
// BLKGETSIZE64 since Stat().Size() on a block special file is 0.
func mincoreResidencyBlockDev(path string) (residentBytes, totalBytes int64, err error) {
	fd, err := unix.Open(path, unix.O_RDONLY, 0)
	if err != nil {
		return 0, 0, err
	}
	defer unix.Close(fd)

	size, err := unix.IoctlGetInt(fd, unix.BLKGETSIZE64)
	if err != nil {
		return 0, 0, fmt.Errorf("BLKGETSIZE64 %s: %w", path, err)
	}
	if size == 0 {
		return 0, 0, nil
	}

	data, err := unix.Mmap(fd, 0, size, unix.PROT_READ, unix.MAP_SHARED)
	if err != nil {
		return 0, 0, fmt.Errorf("mmap %s: %w", path, err)
	}
	defer unix.Munmap(data)

	pageSize := int64(os.Getpagesize())
	numPages := (int64(size) + pageSize - 1) / pageSize
	vec := make([]byte, numPages)
	if err := mincore(data, vec); err != nil {
		return 0, 0, fmt.Errorf("mincore %s: %w", path, err)
	}
	var resident int64
	for _, b := range vec {
		if b&1 == 1 {
			resident++
		}
	}
	return resident * pageSize, int64(size), nil
}

// TestShimPageCacheResidency answers the "does ublk double-cache?" question
// directly: after a warm sequential read through each substrate's mount, it
// measures page-cache residency independently for (a) the file as seen
// through the mount and (b) the shared backing regular file underneath,
// and, for ublk, (c) the ublk block device node itself. If ublk's userspace
// backend answers block reads via a second buffered pread against the
// backing file (see ublkBackend.ReadAt — it does not use O_DIRECT), the
// same bytes end up resident in two independent page-cache instances: the
// backing file's own inode mapping AND whatever mapping the container's
// reads through the mounted filesystem populate. The fanotify path mounts
// EROFS directly against the backing file with no intervening device, so
// there is only one file involved in the first place.
func TestShimPageCacheResidency(t *testing.T) {
	testutil.RequiresRoot(t)
	requiresErofsKernel(t)

	report := func(t *testing.T, label string, bm *benchMount) {
		mountedResident, mountedTotal, err := mincoreResidency(filepath.Join(bm.rootfs, "big.bin"))
		require.NoError(t, err)
		backingResident, backingTotal, err := mincoreResidency(bm.backing)
		require.NoError(t, err)

		t.Logf("%s: mounted file big.bin resident=%d/%d bytes (%.1f%%)",
			label, mountedResident, mountedTotal, 100*float64(mountedResident)/float64(mountedTotal))
		t.Logf("%s: backing file on disk   resident=%d/%d bytes (%.1f%%)",
			label, backingResident, backingTotal, 100*float64(backingResident)/float64(backingTotal))

		h := bm.h
		h.mu.Lock()
		am := h.mounts[bm.rootfs]
		h.mu.Unlock()
		if am != nil && am.ublk != nil {
			devResident, devTotal, err := mincoreResidencyBlockDev(am.ublk.path())
			require.NoError(t, err)
			t.Logf("%s: ublk block device      resident=%d/%d bytes (%.1f%%)",
				label, devResident, devTotal, 100*float64(devResident)/float64(devTotal))
		}

		combined := mountedResident + backingResident
		t.Logf("%s: mounted+backing combined resident bytes = %d (%.1fx the file's own size of %d bytes)",
			label, combined, float64(combined)/float64(mountedTotal), mountedTotal)
	}

	t.Run("Fanotify", func(t *testing.T) {
		if !isFanotifyPreContentSupported() {
			t.Skip("kernel lacks FAN_CLASS_PRE_CONTENT (need Linux >= 6.13)")
		}
		workDir := shimHSMCapableDir(t)
		blob, content := buildBenchBlob(t, workDir)
		bm := startBenchMount(t, workDir, "fill=sparse", blob)
		defer bm.unmount(t)

		got, err := os.ReadFile(filepath.Join(bm.rootfs, "big.bin"))
		require.NoError(t, err)
		require.True(t, bytes.Equal(got, content))
		waitFullyResident(t, bm, 10*time.Second)

		report(t, "Fanotify(promoted)", bm)
	})

	t.Run("Ublk", func(t *testing.T) {
		requireUblkDrv(t)
		workDir := benchBackingDir(t)
		blob, content := buildBenchBlob(t, workDir)
		bm := startBenchMount(t, workDir, "fill=sparse-ublk", blob)
		defer bm.unmount(t)

		got, err := os.ReadFile(filepath.Join(bm.rootfs, "big.bin"))
		require.NoError(t, err)
		require.True(t, bytes.Equal(got, content))
		waitFullyResident(t, bm, 10*time.Second)

		report(t, "Ublk(filled)", bm)
	})
}

// ── 4. The real question: what does dm-verity cost, concretely? ───────────
//
// dm-verity is only wired up for the ublk substrate (see handler_linux.go:
// fanotify's asynchronous, off-the-read-path
// fill races dm-verity's synchronous per-block verification; ublk's
// backend blocks synchronously on every miss, so it doesn't). This means
// there is no way to benchmark "the same substrate with and without
// verity" for fanotify. The benchmarks below instead compare the two
// configurations that are actually choosable in production today:
// fanotify with no integrity verification at read time at all (relying
// solely on the fill-time chunk digest check against the signed chunk
// index) vs ublk with full synchronous dm-verity enforcement. This is NOT
// an apples-to-apples substrate comparison — it deliberately conflates
// "fanotify vs ublk" with "no read-time verification vs dm-verity" — but
// it answers the question that actually matters for a deployment decision:
// what does turning dm-verity on, the only way it's currently available
// at all for a lazy mount, cost in practice?

func setupWarmMountUblkVerity(b *testing.B) (*benchMount, []byte) {
	b.Helper()
	testutil.RequiresRoot(b)
	requiresErofsKernel(b)
	requireUblkDrv(b)
	if supported, _ := dmverity.IsSupported(); !supported {
		b.Skip("dm_verity kernel module unavailable")
	}

	workDir := benchBackingDir(b)
	blob, content := buildBenchBlobVerity(b, workDir)
	bm := startBenchMountOpts(b, workDir, "fill=sparse-ublk", blob, verityMountOpts(blob)...)

	got, err := os.ReadFile(filepath.Join(bm.rootfs, "big.bin"))
	require.NoError(b, err)
	require.True(b, bytes.Equal(got, content))
	waitFullyResident(b, bm, 10*time.Second)

	b.Cleanup(func() { bm.unmount(b) })
	return bm, content
}

// TestShimColdFillBenchmark_VerityCost times mount()+first-sequential-read
// for fanotify (no verity — its normal, only-available configuration) vs
// ublk with dm-verity (its only currently-available lazy+verity
// configuration), starting from a completely sparse backing file.
func TestShimColdFillBenchmark_VerityCost(t *testing.T) {
	testutil.RequiresRoot(t)
	requiresErofsKernel(t)

	const trials = 3
	type scenario struct {
		name  string
		setup func(t testing.TB) string
		run   func(t testing.TB, workDir string) (rootfs string, teardown func())
	}
	scenarios := []scenario{
		{
			name: "Fanotify_NoVerity",
			setup: func(t testing.TB) string {
				if !isFanotifyPreContentSupported() {
					t.Skip("kernel lacks FAN_CLASS_PRE_CONTENT (need Linux >= 6.13)")
				}
				return shimHSMCapableDir(t)
			},
			run: func(t testing.TB, workDir string) (string, func()) {
				blob, _ := buildBenchBlob(t, workDir)
				bm := startBenchMount(t, workDir, "fill=sparse", blob)
				return bm.rootfs, func() { bm.unmount(t) }
			},
		},
		{
			name: "Ublk_Verity",
			setup: func(t testing.TB) string {
				requireUblkDrv(t)
				if supported, _ := dmverity.IsSupported(); !supported {
					t.Skip("dm_verity kernel module unavailable")
				}
				return benchBackingDir(t)
			},
			run: func(t testing.TB, workDir string) (string, func()) {
				blob, _ := buildBenchBlobVerity(t, workDir)
				bm := startBenchMountOpts(t, workDir, "fill=sparse-ublk", blob, verityMountOpts(blob)...)
				return bm.rootfs, func() { bm.unmount(t) }
			},
		},
	}

	type result struct {
		name    string
		elapsed time.Duration
		mib     float64
	}
	var results []result

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			var total time.Duration
			for i := 0; i < trials; i++ {
				workDir := sc.setup(t)

				// See the identical call in TestShimColdFillBenchmark for
				// what this does and doesn't achieve here.
				dropPageCache(t)

				start := time.Now()
				rootfs, teardown := sc.run(t, workDir)
				got, err := os.ReadFile(filepath.Join(rootfs, "big.bin"))
				elapsed := time.Since(start)
				require.NoError(t, err)
				require.Len(t, got, benchFileSize)
				teardown()

				total += elapsed
				t.Logf("%s trial %d: cold mount+sequential-read of %d MiB took %v (%.1f MiB/s)",
					sc.name, i, benchFileSize>>20, elapsed, float64(benchFileSize>>20)/elapsed.Seconds())
			}
			avg := total / trials
			mib := float64(benchFileSize>>20) / avg.Seconds()
			t.Logf("%s: average over %d trials: %v (%.1f MiB/s)", sc.name, trials, avg, mib)
			results = append(results, result{sc.name, avg, mib})
		})
	}

	for _, r := range results {
		t.Logf("SUMMARY cold-fill %-20s avg=%-12v throughput=%.1f MiB/s", r.name, r.elapsed, r.mib)
	}
}

func BenchmarkWarmSequentialRead_UblkVerity(b *testing.B) {
	bm, content := setupWarmMountUblkVerity(b)
	benchSequentialRead(b, filepath.Join(bm.rootfs, "big.bin"), int64(len(content)))
}

func BenchmarkWarmRandomRead4K_UblkVerity(b *testing.B) {
	bm, content := setupWarmMountUblkVerity(b)
	benchRandomReadSized(b, filepath.Join(bm.rootfs, "big.bin"), int64(len(content)), 4096)
}

// BenchmarkColdCacheRandomRead4K_UblkVerity is the verity counterpart to
// BenchmarkColdCacheRandomRead4K_UblkFilled/FanotifyPromoted: it isolates
// dm-verity's own per-request hashing/verification overhead on top of
// ublk's already-measured round-trip cost, by evicting the mounted file's
// FS-level page cache before each read (see benchColdCacheRandomReadSized's
// doc) while the backing file's own cache — and the merkle tree bytes
// dm-verity needs to re-check on every re-fault — stays warm.
func BenchmarkColdCacheRandomRead4K_UblkVerity(b *testing.B) {
	bm, content := setupWarmMountUblkVerity(b)
	benchColdCacheRandomReadSized(b, bm, int64(len(content)), 4096)
}

// ── 5. dm-verity with no ublk at all: eager (loop device) baseline ────────
//
// The ublk+verity benchmarks above conflate two costs: ublk's own
// round-trip overhead (already measured separately in section 2/4 above)
// and dm-verity's own hashing/verification overhead. This section isolates
// dm-verity's cost in complete isolation from ublk, by benchmarking the
// existing eager (non-lazy) path: a plain loop device + dm-verity + EROFS
// stack, with NO ublk device, NO fanotify supervisor, and NO userspace
// round trip of any kind on the read path — exactly what a real
// already-fully-pulled (non-lazy) image with dm-verity enabled uses today.
//
// This requires the shared backing file to be completely non-sparse before
// mounting (the eager path has no on-demand fill mechanism at all — by
// design, it assumes the content pipeline already fully materialized the
// blob before ever handing the mount descriptor to the shim). See
// fullyMaterializeBackingFile.

// fullyMaterializeBackingFile drives the ENTIRE shared backing file (image
// bytes AND any trailing dm-verity merkle tree) to full residency through
// the real Fill RPC / cache pipeline, then discards the mount used to do
// it. A throwaway ublk mount is used as the vehicle only because it's the
// simplest way to reach every byte via the real content pipeline: reading
// the raw block device node directly (not through the EROFS filesystem)
// covers the whole backing file, including the merkle tree region past
// whatever the EROFS files' own extents are — a plain file read through
// the mount wouldn't necessarily reach that trailing region at all.
func fullyMaterializeBackingFile(t testing.TB, server *realBlockCacheServer, backingFile, blockID string, size int64) {
	t.Helper()
	ctx := namespaces.WithNamespace(context.Background(), "blockmount-shim-test")

	h := NewHandler(server.ttrpcAddr)
	rootfs := t.TempDir()
	mounts := []*apitypes.Mount{{
		Type:    "block",
		Source:  backingFile,
		Options: []string{"blockid=" + blockID, "fill=sparse-ublk"},
	}}
	remaining, err := h.MountAll(ctx, mounts, rootfs, "")
	require.NoError(t, err)
	require.Empty(t, remaining)
	// defer, not a plain call at the end: any require.* failure below
	// calls t.FailNow(), which unwinds the current goroutine via
	// runtime.Goexit() — that still runs deferred functions, but would
	// skip a plain trailing statement entirely, leaking this mount and
	// its ublk device. Discovered the hard way: a wrong size argument
	// below once made this happen for real, leaving a live mount and
	// ublk device on the host after the test process exited.
	defer func() {
		require.NoError(t, h.Unmount(ctx, rootfs))
	}()

	h.mu.Lock()
	am := h.mounts[rootfs]
	h.mu.Unlock()
	require.NotNil(t, am)
	require.NotNil(t, am.ublk)

	f, err := os.Open(am.ublk.path())
	require.NoError(t, err)
	defer f.Close()

	buf := make([]byte, 4<<20)
	var off int64
	for off < size {
		want := int64(len(buf))
		if remaining := size - off; remaining < want {
			want = remaining
		}
		n, rerr := f.ReadAt(buf[:want], off)
		off += int64(n)
		if rerr != nil {
			require.ErrorIs(t, rerr, io.EOF)
			break
		}
	}
	require.Equal(t, size, off, "did not fully materialize the backing file")
}

// setupEagerVerityMount builds a verity blob, fully materializes its
// backing file (see fullyMaterializeBackingFile), then mounts it via the
// eager path — no "fill=" option at all, so handler_linux.go's mount()
// takes the fillSparse=false branch: a loop device, dm-verity interposed
// on top, and no ublk/fanotify substrate whatsoever.
func setupEagerVerityMount(b *testing.B) (*benchMount, []byte) {
	b.Helper()
	testutil.RequiresRoot(b)
	requiresErofsKernel(b)
	requireUblkDrv(b) // only used transiently, for fullyMaterializeBackingFile
	if supported, _ := dmverity.IsSupported(); !supported {
		b.Skip("dm_verity kernel module unavailable")
	}

	workDir := benchBackingDir(b)
	blob, content := buildBenchBlobVerity(b, workDir)

	ctx := namespaces.WithNamespace(context.Background(), "blockmount-shim-test")
	srvRoot := filepath.Join(workDir, "srv-eager-verity")
	server := startRealBlockCacheServer(b, srvRoot, blob)
	backingFile := icache.BackingFilePath(filepath.Join(srvRoot, "block-cache"), blob.Desc.Digest)

	// ImageSize (EROFS image + merkle tree), NOT Desc.Size: the shared
	// sparse backing/cache file is truncated to info.UncompressedSize
	// (core/content/index/cache/handle.go's blobState.init), which the
	// chunk-index header records as the image size — it excludes the
	// trailing chunk-index section that's part of the blob descriptor's
	// Size but never written to the backing file at all. Using Desc.Size
	// here would read past the device end, fail an assertion and skip
	// h.Unmount below, leaking the mount and ublk device.
	fullyMaterializeBackingFile(b, server, backingFile, blob.Desc.Digest.String(), blob.ImageSize)

	h := NewHandler(server.ttrpcAddr)
	rootfs := filepath.Join(workDir, "mnt-eager-verity")
	require.NoError(b, os.MkdirAll(rootfs, 0755))
	opts := append([]string{"blockid=" + blob.Desc.Digest.String()}, verityMountOpts(blob)...)
	mounts := []*apitypes.Mount{{
		Type:    "block",
		Source:  backingFile,
		Options: opts, // deliberately no "fill=" option: eager path
	}}
	remaining, err := h.MountAll(ctx, mounts, rootfs, "")
	require.NoError(b, err)
	require.Empty(b, remaining)

	bm := &benchMount{h: h, rootfs: rootfs, backing: backingFile, server: server}
	b.Cleanup(func() { bm.unmount(b) })

	got, err := os.ReadFile(filepath.Join(bm.rootfs, "big.bin"))
	require.NoError(b, err)
	require.True(b, bytes.Equal(got, content))

	return bm, content
}

func BenchmarkWarmSequentialRead_EagerVerity(b *testing.B) {
	bm, content := setupEagerVerityMount(b)
	benchSequentialRead(b, filepath.Join(bm.rootfs, "big.bin"), int64(len(content)))
}

func BenchmarkWarmRandomRead4K_EagerVerity(b *testing.B) {
	bm, content := setupEagerVerityMount(b)
	benchRandomReadSized(b, filepath.Join(bm.rootfs, "big.bin"), int64(len(content)), 4096)
}

// BenchmarkColdCacheRandomRead4K_EagerVerity is the key isolation
// benchmark: with the mounted file's FS-level page cache evicted (see
// benchColdCacheRandomReadSized's doc) but the backing file's own cache
// (and, on this path, the loop device's) still warm, every read must
// re-traverse loop → dm-verity → EROFS with NO userspace round trip
// anywhere — dm-verity's own per-block hash check is the ONLY extra cost
// versus the equivalent no-verity fanotify-promoted benchmark, with ublk
// entirely out of the picture. Comparing this against
// BenchmarkColdCacheRandomRead4K_UblkVerity isolates ublk's own overhead
// from dm-verity's.
func BenchmarkColdCacheRandomRead4K_EagerVerity(b *testing.B) {
	bm, content := setupEagerVerityMount(b)
	benchColdCacheRandomReadSized(b, bm, int64(len(content)), 4096)
}
