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

// shim_lazy_linux_test.go is the keystone end-to-end test for the shim's
// two lazy-loading substrates (fanotify and ublk): it drives the REAL
// blockmount.Handler (this package, unmodified from what the shim actually
// runs) against a REAL ttrpc BlockCache server (plugins/services/blockcache,
// the exact same server the daemon runs — only its dependencies are faked:
// an in-memory ByteProvider instead of a registry pull), over a real unix
// socket, with a real EROFS image. No shortcuts: this is the actual
// shim<->daemon wire protocol, just without a full containerd daemon
// process on the other end.
package blockmount

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	blockcachev1 "github.com/containerd/containerd/api/services/blockcache/v1"
	apitypes "github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/v2/core/content"
	contentindex "github.com/containerd/containerd/v2/core/content/index"
	icache "github.com/containerd/containerd/v2/core/content/index/cache"
	localindex "github.com/containerd/containerd/v2/core/content/index/local"
	"github.com/containerd/containerd/v2/core/content/index/provider"
	"github.com/containerd/containerd/v2/internal/dmverity"
	"github.com/containerd/containerd/v2/internal/erofstest"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/testutil"
	localcs "github.com/containerd/containerd/v2/plugins/content/local"
	blockcachesvc "github.com/containerd/containerd/v2/plugins/services/blockcache"
	"github.com/containerd/ttrpc"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	"golang.org/x/sys/unix"
)

// fakeByteProvider is a minimal contentindex.ByteProvider backed by raw
// in-memory bytes, standing in for a real registry pull — the only faked
// dependency in this test; everything downstream of it (content store,
// index store, cache, BlockCache ttrpc service, shim Handler) is real.
type fakeByteProvider struct {
	name string
	data []byte
}

func (f *fakeByteProvider) Name() string { return f.name }

func (f *fakeByteProvider) Open(_ context.Context, _ ocispec.Descriptor) (content.ReaderAt, error) {
	return &fakeByteReaderAt{data: f.data}, nil
}

func (f *fakeByteProvider) Fetch(_ context.Context, _ ocispec.Descriptor, off, length int64, _ contentindex.Priority) (io.ReadCloser, error) {
	if off < 0 || off+length > int64(len(f.data)) {
		return nil, fmt.Errorf("range [%d,%d) out of blob (size %d)", off, off+length, len(f.data))
	}
	slice := make([]byte, length)
	copy(slice, f.data[off:off+length])
	return io.NopCloser(bytes.NewReader(slice)), nil
}

type fakeByteReaderAt struct{ data []byte }

func (b *fakeByteReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(b.data)) {
		return 0, io.EOF
	}
	n := copy(p, b.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
func (b *fakeByteReaderAt) Size() int64  { return int64(len(b.data)) }
func (b *fakeByteReaderAt) Close() error { return nil }

// realBlockCacheServer is a real plugins/services/blockcache.service (the
// exact code the daemon runs) wired to a real content-index stack and
// served over a real ttrpc unix socket, for tests that need to drive the
// shim's blockmount.Handler against genuine wire-protocol behavior.
type realBlockCacheServer struct {
	ttrpcAddr string
	srv       *ttrpc.Server
	listener  net.Listener
	db        *bolt.DB
}

func startRealBlockCacheServer(t testing.TB, root string, blob *erofstest.Blob) *realBlockCacheServer {
	t.Helper()
	ctx := namespaces.WithNamespace(context.Background(), "blockmount-shim-test")

	cs, err := localcs.NewStore(filepath.Join(root, "content"))
	require.NoError(t, err)
	db, err := bolt.Open(filepath.Join(root, "meta.db"), 0600, nil)
	require.NoError(t, err)

	store, err := localindex.NewStore(localindex.Config{
		Root:    filepath.Join(root, "index"),
		DB:      db,
		Content: cs,
	})
	require.NoError(t, err)

	provName := "fake:" + blob.Desc.Digest.String()
	bp := &fakeByteProvider{name: provName, data: blob.Data}
	provider.Global.Register(bp)
	t.Cleanup(func() { provider.Global.Unregister(provName) })

	ref := "shim-test-" + blob.Desc.Digest.String()
	require.NoError(t, store.WriteLazy(ctx, ref, blob.Desc, bp))

	cacheRoot := filepath.Join(root, "block-cache")
	c := icache.New(cacheRoot, store, cs)
	svc := blockcachesvc.NewService(store, cs, c)

	// Pre-attach once, server-side, before the shim ever sees the mount:
	// this is what a real daemon does while preparing the block mount
	// spec (it must already know the backing file's path — and therefore
	// have created it via blobState.init — before it can even populate
	// the mount descriptor's Source field for the shim). Without this,
	// the shim's Handler.mount races the daemon's lazy Attach-on-Hello
	// and can try to stat/open a backing file that doesn't exist yet.
	// Held open (refcounted, like the real Fill RPC's own Attach) until
	// the test ends.
	preAttach, err := c.Attach(ctx, blob.Desc, bp)
	require.NoError(t, err)
	t.Cleanup(func() { _ = preAttach.Release() })

	srv, err := ttrpc.NewServer()
	require.NoError(t, err)
	blockcachev1.RegisterTTRPCBlockCacheService(srv, svc)

	// The socket path must stay well under sockaddr_un's ~108-byte
	// sun_path limit, so it cannot be nested under root (which may be a
	// long path, e.g. under the repo checkout for the fanotify
	// substrate's HSM requirement) — use a short, unique path under
	// os.TempDir() instead, independent of where the content/cache
	// stores themselves live.
	sockFile, err := os.CreateTemp("", "blockcache-*.sock")
	require.NoError(t, err)
	sockPath := sockFile.Name()
	require.NoError(t, sockFile.Close())
	require.NoError(t, os.Remove(sockPath))
	t.Cleanup(func() { os.Remove(sockPath) })

	listener, err := net.Listen("unix", sockPath)
	require.NoError(t, err)
	go func() { _ = srv.Serve(context.Background(), listener) }()

	s := &realBlockCacheServer{
		ttrpcAddr: "unix://" + sockPath,
		srv:       srv,
		listener:  listener,
		db:        db,
	}
	t.Cleanup(s.stop)
	return s
}

func (s *realBlockCacheServer) stop() {
	_ = s.srv.Shutdown(context.Background())
	_ = s.listener.Close()
	_ = s.db.Close()
}

// benchBackingDirRoot creates a temp directory under the repo checkout's
// own working directory — i.e. on whatever real filesystem the repo lives
// on (btrfs on an NVMe SSD in this environment), as opposed to
// t.TempDir()/b.TempDir(), which resolve to tmpfs (RAM-backed) on many
// systems including this one. Backing-file benchmarks need this: tmpfs
// hides real storage latency and can't be evicted the way page cache over
// a real block device can (see dropPageCache), so a benchmark comparing
// substrates must put every substrate's backing file on the same real
// filesystem or the "cost" measured is partly just "which one happened to
// run on RAM."
func benchBackingDirRoot(t testing.TB, prefix string) string {
	t.Helper()
	wd, err := os.Getwd()
	require.NoError(t, err)
	dir, err := os.MkdirTemp(wd, prefix)
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// shimHSMCapableDir mirrors integration/erofs's hsmCapableDir helper
// (duplicated here rather than imported — that package's helper is
// unexported test code, and cmd/containerd-shim-runc-v2/internal/blockmount
// cannot import a sibling package's _test.go file regardless): the
// fanotify substrate's FAN_CLASS_PRE_CONTENT mark requires the cache's
// backing file to live on ext4/XFS/btrfs, not tmpfs.
func shimHSMCapableDir(t testing.TB) string {
	t.Helper()
	dir := benchBackingDirRoot(t, "shim-lazy-test-")

	probe := filepath.Join(dir, ".hsm-probe")
	require.NoError(t, os.WriteFile(probe, []byte("x"), 0644))
	defer os.Remove(probe)

	fd, err := unix.FanotifyInit(unix.FAN_CLASS_PRE_CONTENT|unix.FAN_CLOEXEC, unix.O_RDONLY|unix.O_LARGEFILE)
	if err != nil {
		t.Skipf("cannot probe HSM support: %v", err)
	}
	defer unix.Close(fd)
	pf, err := unix.Open(probe, unix.O_RDONLY|unix.O_LARGEFILE, 0)
	require.NoError(t, err)
	defer unix.Close(pf)
	if err := unix.FanotifyMark(fd, unix.FAN_MARK_ADD|unix.FAN_MARK_INODE, unix.FAN_PRE_ACCESS, pf, ""); err != nil {
		t.Skipf("%s is not on an HSM-capable filesystem (need ext4/XFS/btrfs, not tmpfs): %v", dir, err)
	}
	return dir
}

func requiresErofsKernel(t testing.TB) {
	t.Helper()
	data, err := os.ReadFile("/proc/filesystems")
	if err != nil || !bytes.Contains(data, []byte("erofs\n")) {
		t.Skip("kernel does not report erofs in /proc/filesystems")
	}
}

// mountAndVerify drives the real Handler.MountAll/Unmount for one fill
// mode ("fill=sparse" or "fill=sparse-ublk") and asserts big.bin reads
// back byte-exact.
func mountAndVerify(t *testing.T, workDir string, fillOpt string, blob *erofstest.Blob, wantContent []byte) {
	t.Helper()
	// Bounded overall timeout, defense in depth: both substrates involve
	// real kernel mounts, real blocking syscalls, and (for fanotify)
	// goroutines that can only be unblocked by closing specific fds/
	// streams in the right order (see TestShimLazyMount_Fanotify's doc
	// comment for the real bugs of exactly this shape this test suite
	// already found once). Running the sequence in a goroutine means a
	// future regression of the same kind fails this test promptly
	// instead of hanging the whole test binary until -timeout fires.
	done := make(chan struct{})
	go func() {
		defer close(done)
		mountAndVerifyInner(t, workDir, fillOpt, blob, wantContent)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("mount/read/unmount for %s did not complete within 20s; leaked goroutines/mounts may remain and require manual cleanup", fillOpt)
	}
}

func mountAndVerifyInner(t *testing.T, workDir string, fillOpt string, blob *erofstest.Blob, wantContent []byte) {
	t.Helper()
	// namespaces.WithNamespace also stashes the namespace on ttrpc
	// metadata (see pkg/namespaces/context.go), which is how it actually
	// reaches the daemon over the wire — the shim's real Handler.mount
	// is always called with a namespaced context in production (derived
	// from the task request), so this matches that, not a test-only
	// workaround.
	ctx := namespaces.WithNamespace(context.Background(), "blockmount-shim-test")

	server := startRealBlockCacheServer(t, filepath.Join(workDir, "srv-"+fillOpt), blob)

	// The daemon writes the sparse cache file at a path derived from its
	// own cache root; the shim is handed that same path as the mount's
	// Source, exactly like the real containerd<->shim split.
	backingFile := icache.BackingFilePath(filepath.Join(workDir, "srv-"+fillOpt, "block-cache"), blob.Desc.Digest)

	h := NewHandler(server.ttrpcAddr)
	rootfs := filepath.Join(workDir, "mnt-"+fillOpt)
	require.NoError(t, os.MkdirAll(rootfs, 0755))

	mounts := []*apitypes.Mount{{
		Type:    "block",
		Source:  backingFile,
		Options: []string{"blockid=" + blob.Desc.Digest.String(), fillOpt},
	}}

	remaining, err := h.MountAll(ctx, mounts, rootfs, "")
	require.NoError(t, err)
	require.Empty(t, remaining, "the block mount must be fully handled, not passed through")
	defer func() {
		require.NoError(t, h.Unmount(ctx, rootfs))
	}()

	got, err := os.ReadFile(filepath.Join(rootfs, "big.bin"))
	require.NoError(t, err)
	require.True(t, bytes.Equal(got, wantContent), "big.bin content mismatch: got %d bytes want %d", len(got), len(wantContent))
}

func TestShimLazyMount_Ublk(t *testing.T) {
	testutil.RequiresRoot(t)
	requiresErofsKernel(t)
	requireUblkDrv(t)

	workDir := t.TempDir()
	content := patternedTestContent(256 * 1024)
	blob, err := erofstest.BuildWithFilesChunked(workDir, 64*1024, map[string][]byte{
		"big.bin":   content,
		"small.txt": []byte("hi\n"),
	})
	require.NoError(t, err)

	mountAndVerify(t, workDir, "fill=sparse-ublk", blob, content)
}

// TestShimLazyMount_Fanotify is the shim-side counterpart to
// TestShimLazyMount_Ublk, exercising the SAME real wire protocol
// (ttrpc BlockCache Fill stream, real content-index/cache stack) but
// through the shim's fanotify substrate instead of ublk.
//
// It covers the fanotify mark on the backing file's inode, installed
// before the mount; filled ranges rounded out to whole chunks; and the
// fanotify fd closed once every chunk is filled.
func TestShimLazyMount_Fanotify(t *testing.T) {
	testutil.RequiresRoot(t)
	requiresErofsKernel(t)
	if !isFanotifyPreContentSupported() {
		t.Skip("kernel lacks FAN_CLASS_PRE_CONTENT (need Linux >= 6.13)")
	}

	workDir := shimHSMCapableDir(t)
	content := patternedTestContent(256 * 1024)
	blob, err := erofstest.BuildWithFilesChunked(workDir, 64*1024, map[string][]byte{
		"big.bin":   content,
		"small.txt": []byte("hi\n"),
	})
	require.NoError(t, err)

	mountAndVerify(t, workDir, "fill=sparse", blob, content)
}

// patternedTestContent returns deterministic (same bytes every call, for a
// given size) but incompressible pseudo-random content. Deterministic so
// correctness tests can assert a byte-exact round-trip; incompressible so
// that on a real, non-tmpfs backing filesystem (see benchBackingDirRoot) —
// e.g. this environment's btrfs with compress=zstd:3 — the backing file
// actually occupies its full nominal size on disk instead of being
// transparently compressed down to a handful of KiB, which would make
// "cold" reads from real storage misleadingly cheap. An early version of
// this helper used a short repeating arithmetic sequence
// ((i*31+7) % 251) that compressed to under 1% of its size under zstd,
// silently keeping benchmark backing files almost entirely in a few
// compressed extents no matter how large the nominal size — defeating the
// purpose of moving benchmarks off tmpfs onto real storage.
func patternedTestContent(size int) []byte {
	b := make([]byte, size)
	rand.New(rand.NewSource(42)).Read(b)
	return b
}

func requireUblkDrv(t testing.TB) {
	t.Helper()
	fd, err := unix.Open("/dev/ublk-control", unix.O_RDWR, 0)
	if err != nil {
		t.Skipf("/dev/ublk-control unavailable (ublk_drv not loaded?): %v", err)
	}
	unix.Close(fd)
}

// TestShimLazyMount_UblkVerity exercises the ublk + dm-verity combination
// wired up in handler_linux.go (see there for why this is ublk-only, not
// fanotify): a dm-verity target interposed directly on
// top of the ublk block device (internal/dmverity.Open detects that
// um.path() is already a block device and skips the usual loop-wrap — see
// internal/dmverity's isBlockDevice), with no prior prefill of the merkle
// tree region required, since ublkBackend.ReadAt (unlike the fanotify
// supervisor) blocks synchronously on any miss, including dm-verity's own
// reads.
func TestShimLazyMount_UblkVerity(t *testing.T) {
	testutil.RequiresRoot(t)
	requiresErofsKernel(t)
	requireUblkDrv(t)
	if supported, err := dmverity.IsSupported(); !supported {
		t.Skipf("dm_verity kernel module unavailable: %v", err)
	}

	workDir := t.TempDir()
	content := patternedTestContent(256 * 1024)
	blob, err := erofstest.BuildWithFilesChunkedVerity(context.Background(), workDir, 64*1024, 4096, map[string][]byte{
		"big.bin":   content,
		"small.txt": []byte("hi\n"),
	})
	require.NoError(t, err)
	require.NotNil(t, blob.Verity)

	ctx := namespaces.WithNamespace(context.Background(), "blockmount-shim-test")
	server := startRealBlockCacheServer(t, filepath.Join(workDir, "srv"), blob)
	backingFile := icache.BackingFilePath(filepath.Join(workDir, "srv", "block-cache"), blob.Desc.Digest)

	h := NewHandler(server.ttrpcAddr)
	rootfs := filepath.Join(workDir, "mnt")
	require.NoError(t, os.MkdirAll(rootfs, 0755))

	mounts := []*apitypes.Mount{{
		Type:   "block",
		Source: backingFile,
		Options: []string{
			"blockid=" + blob.Desc.Digest.String(),
			"fill=sparse-ublk",
			"dmverity-roothash=" + blob.Verity.RootDigest,
			"dmverity-hashoffset=" + strconv.FormatInt(blob.Verity.HashOffset, 10),
			"dmverity-blocksize=" + strconv.FormatUint(uint64(blob.Verity.BlockSize), 10),
		},
	}}

	done := make(chan struct{})
	go func() {
		defer close(done)
		remaining, err := h.MountAll(ctx, mounts, rootfs, "")
		require.NoError(t, err)
		require.Empty(t, remaining)
		defer func() {
			require.NoError(t, h.Unmount(ctx, rootfs))
		}()

		got, err := os.ReadFile(filepath.Join(rootfs, "big.bin"))
		require.NoError(t, err)
		require.True(t, bytes.Equal(got, content), "big.bin content mismatch: got %d bytes want %d", len(got), len(content))
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("mount/read/unmount for ublk+dmverity did not complete within 20s")
	}

	// Tamper detection: dm-verity must actually be enforcing integrity,
	// not just be plumbed through inertly. Directly corrupt the shared
	// backing file's EROFS image region (bypassing the daemon/cache
	// entirely, like an attacker with access to the on-disk cache file
	// would), then mount again against the SAME backing file, blockid,
	// and root hash. The content-index cache already considers every one
	// of these chunks "filled" (from the read above), so the second
	// mount's on-demand fill reports them present without re-fetching
	// pristine bytes from the source — the corruption is what a fresh
	// ublk device + dm-verity target will actually read.
	f, err := os.OpenFile(backingFile, os.O_WRONLY, 0)
	require.NoError(t, err)
	junk := bytes.Repeat([]byte{0xFF}, int(blob.Verity.HashOffset))
	_, err = f.WriteAt(junk, 0)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	rootfs2 := filepath.Join(workDir, "mnt-tampered")
	require.NoError(t, os.MkdirAll(rootfs2, 0755))
	h2 := NewHandler(server.ttrpcAddr)

	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		remaining, mountErr := h2.MountAll(ctx, mounts, rootfs2, "")
		if mountErr != nil {
			// Corrupting the SB region can make EROFS's own mount-time
			// SB read fail with an I/O error via dm-verity before the
			// mount ever completes — a valid way for tamper detection
			// to manifest.
			t.Logf("tamper detection: mount itself failed as expected: %v", mountErr)
			return
		}
		require.Empty(t, remaining)
		defer func() {
			_ = h2.Unmount(ctx, rootfs2)
		}()
		_, readErr := os.ReadFile(filepath.Join(rootfs2, "big.bin"))
		require.Error(t, readErr, "expected dm-verity to reject a read of tampered data, got a clean read instead")
		t.Logf("tamper detection: read failed as expected: %v", readErr)
	}()
	select {
	case <-done2:
	case <-time.After(20 * time.Second):
		t.Fatal("tamper-detection mount/read did not complete within 20s")
	}
}
