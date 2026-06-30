# Design: On-Demand EROFS Lazy Loading via FUSE

## Problem

The current lazy-pull path defers blob download from pull-time to
run-time, but the container still cannot start until every chunk is
resident.  When the block-mount handler activates a lazy layer it calls
`handle.EnsureAll` — even with the parallel worker pool added in the
previous session this means the full blob (e.g. ~3 GiB for pytorch)
must transfer before runc is invoked.  True lazy loading requires the
container to start with an empty cache and fetch chunks only as the
kernel reads blocks that are not yet present.

## Why kernel EROFS + loop device cannot work rootlessly

EROFS is a device-backed filesystem and lacks the `FS_USERNS_MOUNT`
kernel flag, so it cannot be mounted inside a user namespace regardless
of the namespaced `CAP_SYS_ADMIN` capabilities that rootlesskit grants.
The loop-device path also requires write access to `/dev/loop-control`
(owned `root:disk`), which maps to `nobody:nobody` inside the rootlesskit
user namespace.

## Proposed solution: lazy-cache FUSE block provider

Replace the current `erofsfuse`-on-fully-populated-file approach with a
two-layer FUSE stack:

```
container rootfs
     │
     ▼
 erofsfuse  (unchanged — parses EROFS metadata and serves files)
     │  reads from a virtual image file
     ▼
lazycachefuse  (new — intercepts reads, fetches missing chunks on demand)
     │  reads/writes the sparse backing file
     ▼
 sparse cache file  (.dev/root/io.containerd.cache.v1.local/blobs/…/data)
     │  fetches missing chunks from
     ▼
 registry (HTTP Range requests via contentindex.ByteProvider)
```

`lazycachefuse` exposes a single virtual file (the EROFS image) whose
reads are served through `handle.ReadAt`, which already calls
`handle.EnsureRange` — fetching only the chunks that intersect the
requested byte range and then reading from the sparse backing file.  The
`handle.ReadAt` primitive and the underlying `EnsureRange` / `FillChunk`
machinery are already fully implemented; this design only adds a thin
FUSE server that wires them to a file-serving interface.

## Interface

### FUSE server

```go
// LazyImageFUSE exposes the EROFS image through a FUSE mountpoint so that
// an erofsfuse process can open and read the image on demand.
//
// Mount path: lazycachefuse <mountpoint> --handle <handle>
// Exposes:    <mountpoint>/image  (size = handle backing-file size)
// On read:    calls handle.ReadAt(buf, off) which triggers EnsureRange
func ServeLazyImage(mountpoint string, handle cache.Handle) error
```

The FUSE server implements only `getattr` and `read` on a single virtual
file named `image`.  It uses `bazil.org/fuse` or `go-fuse/v2`; both are
pure-Go and well-maintained.

### Mount handler integration

In `plugins/mount/block/handler_linux.go`, replace the current sequence:

```
// CURRENT (eagerly fills everything):
handle.EnsureAll(ctx)        // blocks until all chunks downloaded
loop := SetupLoop(backingFile)
mount -t erofs loopdev mp

// PROPOSED (starts immediately, fills on demand):
lazyMP := mktemp()
go ServeLazyImage(lazyMP, handle)   // FUSE server in background goroutine
waitForFUSE(lazyMP)                 // poll until mount ready
erofsfuse lazyMP/image mp           // erofsfuse reads through lazycachefuse
```

The container starts as soon as `erofsfuse` mounts; chunk fetches happen
in `ServeLazyImage` as `erofsfuse` issues `read` calls against the
virtual image file.

## Why not NBD

Network Block Device would allow kernel EROFS to be used even for the
on-demand path: an NBD server intercepts block reads and fetches chunks.
However:

- `/dev/nbd*` devices require `CAP_SYS_ADMIN` in the init namespace.
- The `nbd` kernel module is not universally loaded.
- Loading it requires root, complicating rootless deployments.

FUSE avoids all of these: `/dev/fuse` is world-accessible (mode 0666
on all tested distributions) and `bazil.org/fuse` / `go-fuse` work
without any kernel module loading.

## Performance characteristics

| Phase | Current | Proposed |
|---|---|---|
| `ctr image pull --lazy` | ~KiB (chunk-index only) | unchanged |
| Container start latency | full blob download (minutes) | near-instant |
| First read of page | already present | EnsureRange: 1–N HTTP Range GETs |
| Steady-state (all chunks warm) | loop device, kernel speed | erofsfuse overhead (~10–20% vs loop) |
| Re-run (all chunks cached) | instant | instant (bitmap check, no fetch) |

For the pytorch demo the critical improvement is in the second row:
the container starts in <1 s instead of waiting minutes for `EnsureAll`.

## Privilege model

| Operation | Current (`--root`) | Proposed (rootless) |
|---|---|---|
| Loop device setup | root (CAP_SYS_ADMIN) | not needed |
| Kernel EROFS mount | root (`FS_USERNS_MOUNT` absent) | not needed |
| `lazycachefuse` FUSE server | `/dev/fuse` (world-r/w) | same |
| `erofsfuse` | `/dev/fuse` (world-r/w) | same |
| HTTP range requests | provider semaphore, 8 concurrent | same |

The proposed design removes the last root requirement from the container
start path, making the `--root` / `erofsfuse` distinction purely a
performance choice rather than a correctness one.

## Implementation plan

1. **`lazycachefuse` package** (`plugins/mount/block/lazyfuse_linux.go`)
   - FUSE server using `bazil.org/fuse` or `go-fuse/v2`
   - Implement `getattr` (returns image size) and `read` (calls
     `handle.ReadAt`)
   - `ServeAsync(ctx, mountpoint, handle) error` starts the server and
     returns when the mount is ready (poll for FUSE supermagic on
     `mountpoint`)
   - `Unmount(mountpoint) error` calls `fuse.Unmount`

2. **Handler integration** (`plugins/mount/block/handler_linux.go`)
   - Add `mountLazyImage(ctx, backingFile, mp, handle)` helper that:
     a. Creates a temp dir for the FUSE mount
     b. Calls `ServeAsync`
     c. Invokes `mountErofsFuse(lazyTmpDir+"/image", mp)`
   - Replace `EnsureAll` + loop/fuse block with:
     ```go
     if handle.AllPresent() {
         // warm path: all chunks present, use existing erofsfuse directly
         mountErofsFuse(backingFile, mp)
     } else {
         // lazy path: serve through lazycachefuse
         mountLazyImage(ctx, backingFile, mp, handle)
     }
     ```

3. **Cleanup** (`handler_linux.go` `Unmount`)
   - Track both the lazycachefuse FUSE mount and the erofsfuse mount in
     `activeBlock`; unmount in reverse order (erofsfuse first, then FUSE).

4. **Warm-on-background** (optional optimisation)
   - Once the container starts, kick off a background `WarmAll` so
     subsequent accesses hit the local sparse file without network
     round-trips.  This is already wired in the pull-time
     `lazyLayerHandler`; the block handler should do the same.

5. **Tests**
   - Unit test for `ServeAsync`/read using a pre-populated sparse file.
   - Integration test: `ctr run` a lazy-pulled image; verify the
     container starts before all chunks are resident.

## Dependencies to add

- `bazil.org/fuse` or `github.com/hanwen/go-fuse/v2`  — pure-Go FUSE
  client; no CGO, no kernel module requirement.
- Both are already used in the Go ecosystem for similar use cases
  (overlayfs-fuse, sshfs-go, etc.).

## Non-goals

- Kernel EROFS mount in rootless mode (blocked by `FS_USERNS_MOUNT`).
- NBD-based on-demand loading (requires root for `/dev/nbd*`).
- Replacing `erofsfuse` entirely with a Go EROFS parser (significant
  scope increase; erofsfuse is already well-tested for the filesystem
  layer).
