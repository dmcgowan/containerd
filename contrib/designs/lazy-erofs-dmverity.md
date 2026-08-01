# Lazy loading + dm-verity: design notes and open problem

Status: **unresolved**. As of this writing, dm-verity and lazy (on-demand)
loading are mutually exclusive in the block-mount path. Verity is therefore
**disabled whenever the lazy path is taken** (see "Current behavior" below).
This document records why, and the candidate designs for making them work
together, so the decision can be revisited.

## Summary of the problem

The lazy path materializes an EROFS image into a **sparse backing file** and
fills chunks on demand. On-demand fill is driven by a `fanotify`
`FAN_CLASS_PRE_CONTENT` / `FAN_PRE_ACCESS` mark: a container read that touches
an unfilled region fires a *pre-content* permission event, the supervisor
fills the needed chunk(s), then responds `FAN_ALLOW` and the read proceeds.

dm-verity sits **between** the EROFS mount and the backing file:

    container read
      → EROFS mount (/…/rootfs)
        → dm-verity target (/dev/mapper/containerd-block-XXXX)
          → loop device (/dev/loopN)
            → sparse backing file (…/blobs/<digest>/data)

Two independent facts make lazy fill fail under this stack:

### 1. The pre-content hook does not fire for reads through dm-verity

`FAN_PRE_ACCESS` fires from `fsnotify_file_area_perm()`, invoked by
`rw_verify_area()` on the **VFS read path of the marked object**.

- **Non-verity, file-backed EROFS** (works): EROFS `filp_open`s the backing
  file directly and reads it via the VFS path. A `FAN_MARK_INODE` mark on the
  backing-file inode fires. HSM self-test passes (`events_after=2`).
- **Verity** (fails): EROFS reads a **block device** (`/dev/mapper/…`).
  dm-verity submits **BIOs** to the loop device; the loop device reads the
  backing file via kernel iocb (`lo_rw_aio`), which **bypasses
  `rw_verify_area`**. The backing-inode mark never fires. HSM self-test fails
  (`events_after == events_before`).

Confirmed on kernel 7.0.12 from daemon logs:

    [lazy-viz-debug] HSM self-test: no event fired after reading a regular
    file — FMODE_FSNOTIFY_HSM may NOT be latched
    events_after=1 events_before=1   (verity path)

vs. the non-verity path on the same kernel:

    [lazy-viz-debug] HSM self-test PASSED — FMODE_FSNOTIFY_HSM is latched
    events_after=2 events_before=0

### 2. dm-verity verifies synchronously at read time

Even if an event *did* fire at the backing-file layer, dm-verity computes and
checks the block hash **as the BIO completes**. A sparse-zero (unfilled) block
fails the hash immediately — there is no window in which a userspace supervisor
could fill it before verification. dm-verity fundamentally requires its data
device to be present and correct at the moment it is read.

Net effect: with verity on the lazy path, the container's first content read of
any unfilled block returns `EIO`:

    $ ctr run -t --rm docker.io/dmcgowan/fedora:erofs fedora-test /bin/sh
    exec /bin/sh: input/output error

## Current behavior (the stopgap in code)

When the lazy path is selected, dm-verity is **not** activated: the block mount
handler ignores/omits the verity device and mounts the (fanotify-supervised)
file-backed EROFS directly. Verity annotations may still be present on the
image; they are simply not enforced on the lazy path. Eager (non-lazy) mounts
retain verity.

This is a deliberate, temporary trade to unblock lazy-loading demos. It means
**a lazily-loaded image is not integrity-verified at runtime.** Revisit before
any security claim is made about lazy + verity.

## Candidate designs (to revisit)

### A. Mount-mark + FIEMAP translation (true lazy + verity) — preferred end state

Hook at the **top** of the stack, not the bottom:

1. Mark the **EROFS mountpoint** with `FAN_MARK_MOUNT | FAN_PRE_ACCESS`
   (this is what the shim supervisor already does). The container's read of a
   regular file on the EROFS mount goes through VFS and fires the pre-content
   event **before** EROFS descends to the dm-verity block device.
2. The event reports an offset **within the EROFS file** being read, not a
   backing-file physical offset. Translate EROFS-logical → backing-physical via
   `FIEMAP`/`bmap` on the EROFS file (uncompressed EROFS maps file extents 1:1
   to image blocks).
3. Fill the resulting backing-file byte ranges (the same chunks dm-verity will
   read), then `FAN_ALLOW`.
4. EROFS proceeds; dm-verity reads the now-present, correct bytes; verification
   passes.

The blocking pre-content semantics give exactly the window dm-verity's
synchronous verification needs. This preserves chunk-granular lazy loading.

Open work / risks:
- Robust EROFS-logical → physical mapping, including **tail-packed inline
  files** (data lives in the inode metadata block, not a separate data block)
  and **directory reads**.
- Metadata reads (SB at offset 1024, inode table) go through EROFS's metabuf
  path and must be pre-filled before mount regardless (already done for the
  non-verity path). Under verity these must ALSO be verity-consistent, i.e.
  the pre-fill must cover exactly the verity data blocks the mount touches.
- Must confirm empirically what offset a `FAN_MARK_MOUNT` pre-access event
  reports for an EROFS file read, and whether the accessed object reported is
  the regular file (giving a file-logical offset) vs. something else. A
  standalone kernel probe (veritysetup + mkfs.erofs + loop + dmsetup + a
  FAN_MARK_MOUNT reader) was scaffolded but not run; do this first — the whole
  design hinges on the offset semantics.
- The daemon supervisor's `handleEvent` currently treats the event offset as a
  backing-file offset (correct only for the backing-inode mark). It needs a
  translation layer for the mount-mark case.

### B. Mount-mark + fill-whole-on-first-fault (simple, semi-lazy)

Mark the EROFS mount; on the **first** pre-access event, `EnsureAll` (fill the
entire backing region), mark all present, `FAN_ALLOW`; subsequent reads pass
through. Mount stays instant; the full layer is fetched on first container
read rather than at mount, and verity is satisfied because everything is
present before any verified read completes. No FIEMAP translation needed.
Not chunk-granular lazy, but correct and cheap. Good intermediate step.

### C. Eager at mount for verity (simplest, not lazy)

Fill `[0, hashOffset)` before mount, then `loop → dm-verity → EROFS`. No
fanotify for verity. Whole layer fetched at container start. Bulletproof;
verity forfeits lazy entirely. Note: the existing `eagerFallback:` path does
**not** currently set up dm-verity — it would need to wire loop → dm-verity →
mount to keep integrity in this mode.

### D. Make verity opt-in, lazy-by-default without verity

Product-level framing rather than a mechanism: since verity forfeits lazy under
A/B/C to varying degrees, default the converter to verity-off (fast lazy start)
and make verity an explicit opt-in for integrity-critical images that accept
the eager/first-fault cost.

## Recommendation

Pursue **A** as the end state (true lazy + verity), but land **B** first as a
correct, low-risk intermediate that restores integrity on the lazy path
without the FIEMAP work. Until either lands, the stopgap (verity disabled on
lazy) stands.

## Pointers

- Daemon block handler: `plugins/mount/block/handler_linux.go`
  (verity branch, pre-fill Step 2b, `runHSMSelfTest`, `eagerFallback:`).
- Daemon supervisor (backing-inode mark): `plugins/mount/block/supervisor_linux.go`.
- Shim supervisor (mount mark): `cmd/containerd-shim-runc-v2/internal/blockmount/supervisor_linux.go`.
- Verity open/params: `internal/dmverity/dmverity_linux.go`.
- Tree generation (no-superblock): `internal/erofsutils/dmverity.go`.
