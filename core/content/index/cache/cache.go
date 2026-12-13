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

// Package cache implements the sparse-file cache for lazy-loaded EROFS blobs.
//
// The cache is a pure content-addressed byte store: it holds no namespace
// metadata and no garbage-collection state of its own.  Each indexed-content
// blob that is mounted lazily gets one directory keyed by its digest:
//
//	<root>/<sha256-hex>/
//	    data         — sparse uncompressed EROFS image
//	    present.bm   — per-chunk presence bitmap
//	    data.blockfill — BlockFill socket of data, while data is incomplete
//	    namespace      — namespace the socket is served in, while data is incomplete
//
// # BlockFill
//
// While a blob is incomplete the cache serves the BlockFill socket of its
// data file (see pkg/blockfill and docs/blockfill.md), so other processes can read the data file and have the
// ranges they need filled. The socket exists from the moment the data file
// does until every chunk is resident and durable; a reader that finds no
// socket can read the data file directly. The socket outlives the daemon:
// Recover serves it again after a restart, and clients wait meanwhile.
//
// # Lifetime / garbage collection
//
// The cache does not participate in the metadata GC directly.  Lifetime is
// entirely governed by the indexed-content store: an indexed blob is kept
// alive by a forward reference (containerd.io/gc.ref.content-index) on the
// manifest that owns the layer.  When the indexed blob becomes unreferenced
// in every namespace, the index store's GC collector calls Cache.Remove with
// the blob digest, which deletes the on-disk cache directory.  Because the
// cache is keyed purely by digest, a blob shared across namespaces maps to a
// single cache directory that is removed only once the last namespace stops
// referencing it.
//
// In-memory ref-counting (blobState.refs) is an FD-lifecycle concern only and
// has nothing to do with GC.
package cache

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/containerd/containerd/v2/core/content"
	contentindex "github.com/containerd/containerd/v2/core/content/index"
	"github.com/containerd/containerd/v2/internal/netbudget"
	"github.com/containerd/containerd/v2/pkg/blockfill"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/log"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// detachContext returns a context derived from context.Background() carrying
// only the namespace from the input ctx (cancellation / deadlines dropped).
func detachContext(ctx context.Context) context.Context {
	bg := context.Background()
	if ns, ok := namespaces.Namespace(ctx); ok {
		bg = namespaces.WithNamespace(bg, ns)
	}
	return bg
}

// Cache manages sparse-file cache entries for indexed-content blobs, keyed by
// blob digest.
type Cache interface {
	Attach(ctx context.Context, desc ocispec.Descriptor, p contentindex.ByteProvider) (Handle, error)
}

// Remover deletes the on-disk cache for a blob digest.  The indexed-content
// store calls this from its GC collector when the blob becomes unreferenced.
type Remover interface {
	Remove(dgst digest.Digest) error
}

// Warmer drives speculative background population of the cache.
type Warmer interface {
	Warm(ctx context.Context, desc ocispec.Descriptor, p contentindex.ByteProvider) error
}

// Handle is a live reference to the cache file for one indexed-content blob.
type Handle interface {
	ReadAt(p []byte, off int64) (int, error)
	BackingFile() string
	EnsureAll(ctx context.Context) error
	EnsureRange(ctx context.Context, off, length int64) error
	Prefetch(ctx context.Context, off, length int64) error
	WarmAll(ctx context.Context) error
	AllPresent() bool
	// ResidentRanges returns the uncompressed byte ranges currently resident.
	ResidentRanges() []ByteRange
	// ChunksInRange returns metadata for every chunk whose uncompressed
	// byte range intersects [off, off+length).  Used by the daemon
	// fanotify supervisor to produce per-event trace lines that name the
	// exact chunk digests the kernel asked for — the raw material for an
	// image's empirical load-order profile.
	ChunksInRange(off, length int64) []ChunkInfo
	// Release decrements the refcount; on-disk files are NOT removed.
	Release() error
}

// ChunkInfo summarises one chunk that intersects a queried byte range.
// Offset/Length are uncompressed (cache-file) coordinates; OnBlobStart/
// OnBlobEnd are the byte range inside the on-blob (registry-side)
// payload; Digest is the chunk content digest from the chunk index.
type ChunkInfo struct {
	Index       int
	Digest      digest.Digest
	Offset      int64
	Length      int64
	OnBlobStart int64
	OnBlobEnd   int64
	Present     bool
}

// ByteRange is a half-open [Start, End) uncompressed-byte interval.
type ByteRange struct {
	Start int64
	End   int64
}

// New returns a Cache rooted at stateRoot.
func New(stateRoot string, store contentindex.Store, cs content.Store) *LocalCache {
	return &LocalCache{
		root:  stateRoot,
		store: store,
		cs:    cs,
		blobs: make(map[string]*blobState),
	}
}

// LocalCache is the concrete implementation of Cache.
type LocalCache struct {
	// BackgroundFill fills the rest of an incomplete blob in the
	// background once a BlockFill client connects to it.
	BackgroundFill bool

	root  string
	store contentindex.Store
	cs    content.Store

	mu    sync.Mutex
	blobs map[string]*blobState // keyed by digest string
}

// Attach opens (or creates) the cache file for the blob described by desc.
// The blob is addressed purely by its digest; ctx supplies the namespace used
// by the underlying index store lookups (Info/AllChunks/MissingChunks).
func (c *LocalCache) Attach(ctx context.Context, desc ocispec.Descriptor, p contentindex.ByteProvider) (Handle, error) {
	if _, err := namespaces.NamespaceRequired(ctx); err != nil {
		return nil, err
	}

	key := desc.Digest.String()
	dir := c.blobDir(digestKey(key))

	// 0755: BlockFill clients and observers open the data file and the
	// socket in this directory. It holds image content from the registry.
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("cache: create blob dir: %w", err)
	}

	c.mu.Lock()
	if bs, ok := c.blobs[key]; ok {
		bs.mu.Lock()
		bs.refs++
		if bs.provider == nil {
			bs.provider = p
		}
		bs.mu.Unlock()
		c.mu.Unlock()
		return &handle{bs: bs, cache: c, attachCtx: ctx}, nil
	}

	bs := &blobState{
		desc:     desc,
		provider: p,
		store:    c.store,
		cs:       c.cs,
		dir:      dir,
		refs:     1,
		inflight: make(map[int]chan error),
		budget:   netbudget.NewDefaultTracker(),
	}
	// Initialise lastForegroundChunk to -1: WarmAll's adaptive picker
	// falls back to sequential order until the first foreground event
	// lands.
	bs.lastForegroundChunk.Store(-1)
	c.blobs[key] = bs
	c.mu.Unlock()

	if err := bs.init(ctx); err != nil {
		c.mu.Lock()
		delete(c.blobs, key)
		c.mu.Unlock()
		os.RemoveAll(dir)
		return nil, fmt.Errorf("cache: init: %w", err)
	}
	if err := c.serveFill(ctx, bs); err != nil {
		h := &handle{bs: bs, cache: c, attachCtx: ctx}
		h.Release()
		return nil, fmt.Errorf("cache: %w", err)
	}

	log.G(ctx).WithFields(log.Fields{
		"blob":       desc.Digest,
		"num_chunks": bs.numChunks,
		"cache_dir":  dir,
	}).Info("[lazy-viz] blob_attach")

	return &handle{bs: bs, cache: c, attachCtx: ctx}, nil
}

// Remove deletes the on-disk cache directory for dgst and drops any in-memory
// state.  Called by the indexed-content store's GC collector when the blob is
// no longer referenced in any namespace.  It is a no-op if the cache does not
// exist.  Active handles, if any, keep their open file descriptors valid until
// released (POSIX unlink semantics); subsequent Attach re-materialises.
func (c *LocalCache) Remove(dgst digest.Digest) error {
	key := dgst.String()
	c.mu.Lock()
	bs := c.blobs[key]
	delete(c.blobs, key)
	c.mu.Unlock()
	if bs != nil {
		bs.mu.Lock()
		srv := bs.fill
		bs.fill, bs.fillRef = nil, nil
		bs.mu.Unlock()
		if srv != nil {
			srv.Close()
		}
	}
	if err := os.RemoveAll(c.blobDir(digestKey(key))); err != nil {
		return fmt.Errorf("cache: remove %s: %w", key, err)
	}
	return nil
}

// Root returns the cache state root directory.
func (c *LocalCache) Root() string { return c.root }

func (c *LocalCache) blobDir(hexDigest string) string {
	return filepath.Join(c.root, hexDigest)
}

// Warm implements Warmer.
func (c *LocalCache) Warm(ctx context.Context, desc ocispec.Descriptor, p contentindex.ByteProvider) error {
	handle, err := c.Attach(ctx, desc, p)
	if err != nil {
		return fmt.Errorf("cache: warm attach: %w", err)
	}
	if handle.AllPresent() {
		_ = handle.Release()
		return nil
	}
	bgCtx := detachContext(ctx)
	go func() {
		defer handle.Release()
		_ = handle.WarmAll(bgCtx)
	}()
	return nil
}

// Prepare creates the cache entry of a lazily ingested blob: the sparse
// data file and, while it is incomplete, its BlockFill socket. Mounts of
// the blob can be read once Prepare returns.
func (c *LocalCache) Prepare(ctx context.Context, desc ocispec.Descriptor, p contentindex.ByteProvider) error {
	h, err := c.Attach(ctx, desc, p)
	if err != nil {
		return fmt.Errorf("cache: prepare: %w", err)
	}
	return h.Release()
}

const namespaceFile = "namespace"

// serveFill serves the BlockFill socket of a newly attached blob while it
// is incomplete, and removes a socket left behind by a blob that is
// complete.
func (c *LocalCache) serveFill(ctx context.Context, bs *blobState) error {
	sock := blockfill.SocketPath(bs.dataPath())
	bs.mu.Lock()
	complete := bs.allPresentLocked()
	f := bs.dataFile
	bs.mu.Unlock()
	if complete {
		if err := os.Remove(sock); err == nil {
			log.G(ctx).WithField("blob", bs.desc.Digest).Debug("cache: removed fill socket of complete blob")
		}
		os.Remove(filepath.Join(bs.dir, namespaceFile))
		return nil
	}

	ns, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(bs.dir, namespaceFile), []byte(ns), 0o644); err != nil {
		return fmt.Errorf("record fill namespace: %w", err)
	}
	fi, err := f.Stat()
	if err != nil {
		return err
	}

	ref := &handle{bs: bs, cache: c, attachCtx: detachContext(ctx)}
	srv := blockfill.NewServer(fi.Size(), func(fctx context.Context, off, length int64) error {
		return ref.EnsureRange(namespaces.WithNamespace(fctx, ns), off, length)
	})
	for _, r := range ref.ResidentRanges() {
		srv.Filled(r.Start, r.End-r.Start)
	}
	if c.BackgroundFill {
		srv.OnConnect = func() {
			if err := ref.WarmAll(ref.attachCtx); err != nil {
				log.G(ref.attachCtx).WithError(err).WithField("blob", bs.desc.Digest).Debug("cache: background fill")
			}
		}
	}

	bs.mu.Lock()
	bs.refs++
	bs.fill, bs.fillRef = srv, ref
	bs.mu.Unlock()
	if err := srv.Serve(bs.dataPath()); err != nil {
		bs.mu.Lock()
		bs.fill, bs.fillRef = nil, nil
		bs.mu.Unlock()
		ref.Release()
		return err
	}
	log.G(ctx).WithFields(log.Fields{"blob": bs.desc.Digest, "socket": sock}).Debug("cache: serving fill socket")
	return nil
}

// Recover serves again the BlockFill sockets of blobs left incomplete by a
// previous daemon. Fills wait until the blob's provider is registered.
func (c *LocalCache) Recover(ctx context.Context) error {
	entries, err := os.ReadDir(c.root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		dir := filepath.Join(c.root, e.Name())
		if _, err := os.Lstat(blockfill.SocketPath(filepath.Join(dir, "data"))); err != nil {
			continue
		}
		dgst := digest.NewDigestFromEncoded(digest.SHA256, e.Name())
		lg := log.G(ctx).WithField("blob", dgst)
		if err := dgst.Validate(); err != nil {
			lg.WithError(err).Warn("cache: fill socket in unexpected directory")
			continue
		}
		ns, err := os.ReadFile(filepath.Join(dir, namespaceFile))
		if err != nil {
			lg.WithError(err).Warn("cache: fill socket without namespace")
			continue
		}
		nctx := namespaces.WithNamespace(ctx, string(ns))
		info, err := c.store.Info(nctx, dgst)
		if err != nil {
			lg.WithError(err).Warn("cache: recover fill socket")
			continue
		}
		h, err := c.Attach(nctx, ocispec.Descriptor{MediaType: info.MediaType, Digest: dgst, Size: info.Size}, nil)
		if err != nil {
			lg.WithError(err).Warn("cache: recover fill socket")
			continue
		}
		h.Release()
	}
	return nil
}

// digestKey strips the algorithm prefix from a digest string.
func digestKey(digestStr string) string {
	if len(digestStr) > 7 && digestStr[6] == ':' {
		return digestStr[7:]
	}
	return digestStr
}

// BackingFilePath returns the path of the sparse data file for the given
// (stateRoot, digest) without requiring an active Attach.
func BackingFilePath(stateRoot string, dgst digest.Digest) string {
	return filepath.Join(stateRoot, digestKey(dgst.String()), "data")
}

func (c *LocalCache) evict(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if bs, ok := c.blobs[key]; ok {
		bs.mu.Lock()
		refs := bs.refs
		bs.mu.Unlock()
		if refs == 0 {
			delete(c.blobs, key)
		}
	}
}

// Compile-time assertions.
var (
	_ Cache   = (*LocalCache)(nil)
	_ Remover = (*LocalCache)(nil)
	_ Warmer  = (*LocalCache)(nil)
)
