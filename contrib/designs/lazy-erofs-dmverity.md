# Lazy loading + integrity (dm-verity / fs-verity): design

Status: **implemented and benchmarked in the production shim.** The naive
approaches (in-kernel loop + fanotify; fs-verity) are impossible with lazy
loading and that is confirmed at the kernel source level (below).
Kernel-enforced dm-verity IS achievable with lazy loading via a userspace
block device beneath dm-verity — first proven by the spike in
`contrib/experiments/lazy-verity/` on kernel 7.0.12 (NBD and `internal/ublk`,
this repo's pure-Go ublk client), then **implemented for real in the shim**
(`cmd/containerd-shim-runc-v2/internal/blockmount/`): the `useUblk` mount path
now wires up dm-verity directly on top of the ublk device, gated on ublk
specifically because it (unlike fanotify) can guarantee dm-verity never
observes a still-sparse block — see "Why ublk, not fanotify, can carry
verity" below. A real, root-gated, real-ttrpc, real-kernel-mount test
(`TestShimLazyMount_UblkVerity`) covers both the correctness round-trip and
tamper detection (a corrupted backing file causes the mount itself to fail
with `EIO`, proving the wiring is genuinely enforcing integrity, not just
plumbed through inertly). NBD was dropped from the shim implementation (ublk
strictly dominates it — see "Substrate benchmark" below); NBD remains only in
the earlier spike/comparison tooling. **ublk is the substrate used in
production whenever dm-verity + lazy loading is requested together; fanotify
remains the default for lazy loading without dm-verity.**

## TL;DR

| Path | Integrity mechanism | Lazy? | Status |
|------|---------------------|-------|--------|
| Lazy via fanotify (non-verity) | per-chunk SHA-256 at fill, chained to signed manifest | ✅ | shipped (default for non-verity) |
| Lazy via **ublk + dm-verity** | kernel dm-verity, continuous at read | ✅ | **shipped** (`fill=sparse-ublk` + `dmverity-*` mount options) |
| Lazy via in-kernel loop + dm-verity | — | ❌ | impossible (loop bypasses fanotify; proven) |
| Lazy via fanotify + dm-verity | — | ❌ | impossible (fanotify's async, off-read-path fill races dm-verity's synchronous per-block check; see below) |
| Lazy via fs-verity | — | ❌ | impossible (whole-file-at-enable + immutable) |
| Eager (full fill) + dm-verity | kernel dm-verity | ❌ (not lazy) | shipped |

The key mechanism realization: **dm-verity does not care what its data device
is — it only requires the read bio to return correct bytes at completion time.**
A userspace block device (NBD/ublk) delivers each read to a daemon that fetches
+ digest-verifies the chunk and returns real bytes *before* completing the bio,
so dm-verity hashes correct data. An in-kernel loop device has no such userspace
seam — a sparse hole silently reads as zeros → verity EIO.

## Validated approach: userspace block device beneath dm-verity

```
container read → EROFS → dm-verity → /dev/nbdN (or /dev/ublkbN)   ← shim-side server
   server: read cache file; present? serve : send FillRequest→daemon fills→serve
   daemon: BlockCache service fetches + digest-verifies chunk into the cache file
```

The spike (`contrib/experiments/lazy-verity/`) demonstrates all four properties
on a real EROFS+dm-verity mount, over both `/dev/nbd0` and (via
`internal/ublk`) `/dev/ublkbN`:
1. cold reads fault to the userspace server (lazy — hole filled on demand);
2. content reads back byte-exact (dm-verity passes on daemon-supplied bytes);
3. a tampered server response → **EIO** (kernel-enforced integrity);
4. a full-image control confirms the tree/root are valid.

Both substrates produce the same result via structurally different kernel
mechanisms (NBD: socket protocol; ublk: io_uring passthrough commands),
reinforcing that the deciding factor is "a userspace daemon sees the read
before it completes" — not anything specific to one substrate.

The fanotify path remains the default for non-verity lazy mounts; the shim's
ublk substrate is used **only when dm-verity is requested** (see "Why ublk,
not fanotify, can carry verity" and "Implementation" below) — this is now
implemented in the shim, not just validated in the spike.

## Why the naive kernel-verity approaches cannot be lazy

### dm-verity
1. **No file-backed dm target.** `dm_get_device()` requires a block device
   (`lookup_bdev`); feeding it a file requires interposing a loop device.
2. **BIO path bypasses fanotify.** dm-verity reads its data device via
   `submit_bio_noacct` (`drivers/md/dm-verity-target.c: verity_map`). The loop
   device services those BIOs with `lo_rw_aio` → `file->f_op->read_iter`,
   which does **not** go through `rw_verify_area()` — the only place the
   fanotify `FAN_PRE_ACCESS` pre-content hook fires. So a fill trigger on the
   backing file never fires for verity reads.
3. **No fault-in for missing blocks.** dm-verity hashes each block in the bio
   endio path; a sparse hole (zeros) whose expected digest is non-zero fails
   with `-EIO`. There is no callback to populate a block before verification.
   (`ignore_zero_blocks` only accepts holes whose *expected* hash is the
   hash-of-zeros — the opposite of what lazy needs.)
4. **Cannot mark the EROFS mount instead.** Pre-content events require the
   filesystem to set `SB_I_ALLOW_HSM`. Only **ext4/XFS/btrfs** do; **EROFS
   does not**, so `fanotify_mark(FAN_PRE_ACCESS)` on an EROFS path returns
   `-EOPNOTSUPP` (`fs/notify/fanotify/fanotify_user.c: fanotify_events_supported`).

### fs-verity (evaluated as the alternative, also ruled out)
1. **Whole file required at enable time.** `FS_IOC_ENABLE_VERITY` reads the
   *entire* file to build the Merkle tree, and verifies hole blocks — so you
   cannot enable on a sparse file and back-fill later (the tree would be built
   over zeros).
2. **Immutable after enable.** The file becomes read-only (`EPERM` on write /
   truncate). Lazy fill writes chunks *after* mount → direct conflict.
3. **No incremental enable, no ahead-of-time tree import** (both explicitly
   unsupported per `Documentation/filesystems/fsverity.rst`).
4. fs-verity is therefore *stricter* than dm-verity for this use case: it
   removes even the theoretical read-time fill window, because the content is
   frozen at enable time.

These impossibilities are specifically about the **naive stacks**: in-kernel
loop under dm-verity (no userspace fill seam), and fs-verity (whole-file at
enable + immutable). They do **not** rule out dm-verity itself — dm-verity only
needs correct bytes at bio-completion time, which a userspace block device
supplies (see "Validated approach" above). fs-verity remains genuinely
pointless for lazy (its content is frozen at enable time; implementing it buys
nothing).

### Empirical confirmation of the loop dead end

`contrib/experiments/lazy-verity/` Experiment A installs a `FAN_PRE_ACCESS`
mark on the (btrfs) backing file, attaches a loop device (buffered AND
`LO_FLAGS_DIRECT_IO`), and reads a punched hole through the loop device. In
both modes: **0 fanotify events, hole reads back as zeros.** Hard proof that
the loop driver bypasses the pre-content hook regardless of direct I/O.

### Why ublk, not fanotify, can carry verity

The shim implements two lazy substrates (`cmd/containerd-shim-runc-v2/internal/blockmount/`):
a fanotify supervisor, and a ublk device backed by `internal/ublk`. Both fill
the same shared sparse backing file via the same BlockCache Fill ttrpc
stream, but they differ in one way that matters specifically for dm-verity:

- **fanotify's fill is asynchronous and off the read path.** A
  `FAN_PRE_ACCESS` event fires, the supervisor's event-loop goroutine sends a
  `FillRequest` and waits for `Filled`, then responds `FAN_ALLOW` — this
  happens in a *different* goroutine from, and races, whatever eventually
  reads the resulting page. There is a window (however small) between the
  kernel deciding to permit a read and the actual VFS `read_iter` interacting
  with a data device sitting *underneath* the mount. dm-verity would sit
  below the loop device servicing that read, entirely bypassing the fanotify
  hook (see "Why the naive kernel-verity approaches cannot be lazy" above) —
  which is exactly why the loop+fanotify+verity combination is impossible in
  the first place, regardless of which process drives the fill.
- **ublk's fill is synchronous and *is* the read path.** `ublkBackend.ReadAt`
  (`ublk_linux.go`) is the kernel's *only* way to get bytes for a given block:
  it blocks until the requested range is resident (sending a `FillRequest`
  and draining `Filled` itself, inline, with no separate goroutine and no
  event-permission indirection) before returning any bytes at all. dm-verity
  sitting on top of the ublk device therefore can *never* observe a
  still-sparse block — every read it issues (including the merkle-tree reads
  it performs for its own hash checks) transits `ReadAt` and is guaranteed
  fully resident by the time it returns.

This is why the shim's STOPGAP (`handler_linux.go`) disables dm-verity
whenever `fill=sparse` (fanotify) is requested, but wires it up
unconditionally for `fill=sparse-ublk` instead of disabling it there too.
It is a genuine architectural difference between the two substrates, not an
arbitrary implementation choice — fanotify structurally cannot make the
guarantee dm-verity requires; ublk's backend interface makes it for free.

One consequence: **dm-verity requires no separate pre-fill step for the
merkle tree region under ublk**, unlike the eager (loop) + verity path, which
must prefill `[0, hashOffset)` before `dmverity.Open()` because that path's
mount(2) and dm-verity's own `Open()` both read synchronously before any
fill mechanism is installed. Under ublk, the very first read of *any* byte —
SB, inode table, merkle tree, or data — transits `ReadAt` and is filled
on-demand exactly like every other byte; `prefillSBAndMetadata` is still
called for ublk mounts as a (harmless, cheap) uniformity measure with the
fanotify path, not because it's required.

## The lazy-path integrity model (what we actually do)

The fill path already verifies every chunk before it is written into the
sparse backing file:

- `core/content/index/local/lazy.go` — `FillBatch` (Phase 2) and `FillChunk`
  hash each fetched chunk and reject it with `ErrFailedPrecondition` on any
  mismatch, **before** the bytes are committed to the cache.
- Per-chunk digests come from the chunk-index payload, which
  `ingestIndexPayload` verifies against the `org.erofs.chunk-index.digest`
  annotation (`core/content/index/annotations.go`).
- That annotation is on the layer descriptor → covered by the manifest digest
  → covered by the image signature (cosign/notation).

This yields an unbroken cryptographic provenance chain:

    image signature → manifest → chunk-index digest → per-chunk SHA-256 → chunk bytes

The kernel docs explicitly **endorse** userspace verification of a signed
digest over the in-kernel `CONFIG_FS_VERITY_BUILTIN_SIGNATURES` feature (fewer
kernel attack-surface, per-file trust rather than a single system-wide
keyring).

### What the userspace model gives up vs. in-kernel verity

1. **One-time at fill, not continuous at read.** dm-verity/fs-verity
   re-verify on every page-in, forever. The chunk-digest check runs once, when
   the chunk is fetched.
2. **No protection against post-fill / at-rest tampering** of the local
   backing file. If a local adversary modifies a filled chunk after it lands
   in the sparse cache (`…/blobs/<digest>/data`), reads see the tampered bytes
   with no detection.
3. **No protection against malicious storage/firmware** flipping bits at rest.

It DOES protect against a malicious/faulty **source** (registry/MITM serving
bad bytes) — a bad chunk fails the SHA-256 at fill and is rejected. That
matches the standard container-pull threat model: *trust the host, distrust the
network.* For hosts where a local attacker or malicious storage is in scope,
use the eager + dm-verity path (whole layer materialized, then verified).

## Current behavior in code

- **Convert** still emits dm-verity metadata by default (`--erofs-dmverity`
  defaults on): honored on the eager path and the ublk lazy path, ignored on
  the fanotify lazy path.
- **Shim** (`cmd/containerd-shim-runc-v2/internal/blockmount/handler_linux.go`):
  `fill=sparse-ublk` + `dmverity-roothash=`/`dmverity-hashoffset=`/
  `dmverity-blocksize=` mount options give kernel-enforced, continuous
  dm-verity together with lazy loading — see "Implementation" below.
  `fill=sparse` (fanotify) still disables dm-verity and logs that
  chunk-digest integrity remains enforced at fill only; this is a structural
  limitation of fanotify, not a stopgap pending further work — see "Why
  ublk, not fanotify, can carry verity" above.
- **Daemon** (`plugins/mount/block/handler_linux.go`) still disables
  dm-verity whenever its (fanotify-only) lazy path is taken — the daemon has
  no ublk substrate; only the shim does.
- **Eager path** retains dm-verity for integrity-critical / non-lazy use on
  both the daemon and the shim.

## Substrate benchmark: NBD vs ublk

`contrib/experiments/lazy-verity/bench/` benchmarks raw block I/O (no
dm-verity in the loop — that question is already settled above) across an
in-kernel loop device (included only as a throughput ceiling; it cannot do
lazy fill at all), NBD, and ublk. Representative run, kernel 7.0.12-arch1,
256 MiB backing file:

```
substrate       seq MiB/s    256KiB       1MiB       4MiB    QD1 p50    QD1 p99   QD32 p50   QD32 p99   cold p50   warm p50
loop/buffered      1672.9     1952.8     1818.2     2170.1   15.065µs   52.411µs   53.672µs  314.871µs        n/a        n/a
loop/direct         278.0      390.9      958.8     1814.4   94.376µs  197.823µs  268.509µs    788.7µs        n/a        n/a
nbd                 483.8      594.6      603.3      553.8   49.811µs  130.638µs  401.852µs  844.578µs    3.45ms    60.6µs
ublk               1118.3     1659.6     1250.5      915.6   19.948µs   48.283µs  170.183µs  289.652µs    3.42ms    24.7µs
```

`cold`/`warm` compare a block's first read (paying a simulated 3ms
fetch+verify delay standing in for a real chunk fetch) against its second
(no delay) — isolating each substrate's per-miss overhead from the
simulated fill cost itself.

**ublk wins decisively on every steady-state metric**: ~2× the throughput of
NBD, ~2.5× lower QD1 latency, ~2.4× lower QD32 latency, less than half NBD's
per-op overhead once warm. Cold-fill latency is dominated by the simulated
delay and comparable between the two; a real network fetch (tens of ms)
will dwarf either substrate's overhead on a miss regardless. See
`contrib/experiments/lazy-verity/README.md` for the full table and
reproduction instructions.

**Decision: use ublk**, not NBD, for the production shim-side server. NBD
remains a useful comparison point and a fallback for kernels/platforms
without `ublk_drv`.

### For context: fanotify vs NBD/ublk on the existing non-verity path

`contrib/experiments/lazy-verity/lazybench/` separately benchmarks the
**existing, shipped fanotify mechanism** (real production
`plugins/mount/block.Handler`, no dm-verity) against mounting the same
image directly over NBD/ublk (also no dm-verity) — real file reads through
a real EROFS mount, across multiple image sizes.

An earlier version of this benchmark found fanotify's cold-read throughput
roughly an order of magnitude lower than NBD/ublk's, but that gap was
**mostly a benchmark bug, not a real mechanism difference**: NBD/ublk were
initially served by a hand-rolled backend that skipped the content-store
entirely (no bolt transaction, no `fsync`), while fanotify always went
through the real `FillChunk`/`FillBatch` pipeline, whose per-chunk commit
pays a real, unconditional `fsync(2)` (`plugins/content/local/writer.go`).
Once NBD/ublk were fixed to route through the same real `cache.Handle`
(`Handle.ReadAt` already does the identical `EnsureRange`-then-read logic
the fanotify supervisor does on a miss — see `handleBackend` in
`lazybench/common.go`), cold-read throughput **converged** across all
three substrates (e.g. ~8 MiB/s at 16MiB, ~20 MiB/s at 64MiB, all within
noise of each other), confirming that per-chunk content-store `fsync` cost
— not the notification mechanism — is what actually dominates at small
(64KiB) chunk sizes. A chunk-size sweep confirmed this directly: 64KiB
chunks (257 of them, 16MiB image) → ~8 MiB/s; 1MiB chunks (16 of them) →
~28 MiB/s; 4MiB chunks (4 of them) → ~61 MiB/s — tracking chunk *count*,
not substrate.

This is informational, not a reason to revisit the existing decision that
fanotify stays the default for non-verity lazy mounts (it needs no
userspace block device to run or manage, which is a real operational
advantage independent of fill throughput) — but it is directly relevant
context for the next step: with the benchmark now fair, `lazybench` is
also a working prototype of "ublk as a shim-side alternative to
fanotify-on-mount", since its NBD/ublk paths already wrap a real
`cache.Handle` from the real fill pipeline — exactly what a production
integration would need to do, just without the shim/ttrpc plumbing. See
`contrib/experiments/lazy-verity/README.md` for the full numbers and
investigation trail (readahead tuning, the per-chunk fsync finding, and
why the original comparison was unfair).

## Shim-level benchmark: fanotify vs ublk, and the real cost of dm-verity

The benchmarks above (`contrib/experiments/lazy-verity/{bench,lazybench}/`)
measure raw block I/O and the pre-shim fill pipeline. This section measures
the actual shipped code: `cmd/containerd-shim-runc-v2/internal/blockmount`'s
real `Handler`, a real ttrpc BlockCache server, and a real kernel mount, via
`shim_bench_linux_test.go` (`go test -bench=. -run=^$`). 32MiB EROFS image,
256KiB chunks, kernel 7.0.12, Xeon D-1528 (no SHA-NI — see "Why the earlier
RAM-only measurement showed a large, CPU-bound verity cost" below).

**Methodology, and a real mistake this section corrects.** An earlier
version of this benchmark put the ublk, ublk+verity, and eager+verity
substrates' backing files under `t.TempDir()`/`b.TempDir()`, which resolve
to tmpfs (RAM) in this environment, while the fanotify substrate was forced
onto this repo checkout's real filesystem (btrfs on a LUKS-encrypted NVMe
SSD) because `FAN_CLASS_PRE_CONTENT` requires a real HSM-capable
filesystem, which tmpfs is not. That was never an apples-to-apples
comparison, and — much more importantly — the "cold cache" benchmark below
only ever evicted the *mounted* EROFS file's page cache (`FADV_DONTNEED`),
never the shared *backing* file's own page cache, so even the "cold" numbers
were really measuring a RAM-to-RAM round trip once the backing file had been
written once. **All of this is fixed here**: every substrate's backing file
now lives under the same real btrfs-on-SSD directory
(`benchBackingDir`/`shimHSMCapableDir`, both `os.MkdirTemp(os.Getwd(), ...)`
under the repo checkout), the synthetic test content
(`patternedTestContent`) was switched from a short repeating arithmetic
sequence — which compressed to under 1% of its size under this
filesystem's `compress=zstd:3` mount option, silently keeping the backing
file's real on-disk footprint tiny regardless of nominal size — to
deterministic, incompressible pseudo-random bytes, cold-fill trials now
drop the whole system's page cache (`echo 3 > /proc/sys/vm/drop_caches`,
`dropPageCache` in the test file) before each trial, and the cold-cache
re-read benchmark now evicts **both** the mounted file's and the backing
file's page cache before every read.

The result is a substantially different, and more realistic, picture than
the RAM-only measurement below it originally showed.

### Cold fill (fresh sparse image, first sequential read, cold system-wide page cache)

| Substrate | Throughput |
|---|---|
| ublk (no verity) | ~17–20 MiB/s |
| fanotify (no verity) | ~13–17 MiB/s |
| **ublk + dm-verity** | **~11–13 MiB/s** |

With every substrate on the same real storage, **ublk's cold-fill advantage
over fanotify almost entirely disappears**: ~17–20 vs ~13–17 MiB/s (roughly
1.1–1.2×), down from the ~2.5–2.9× measured when ublk's backing file lived
on tmpfs. Real NVMe write/read latency and this filesystem's own overhead
(btrfs + LUKS + zstd) now dominate cold-fill time for both substrates,
leaving little room for ublk's larger block-layer readahead window to show
an advantage the way it did purely in RAM.

**Turning dm-verity on now shows a real, if modest, net cost on top of
ublk's already-narrowed advantage**: ublk+verity (~11–13 MiB/s) is
~10–20% *slower* than fanotify-no-verity (~13–17 MiB/s), not the
near-exact parity the RAM-only measurement showed. That earlier "parity"
was ublk's (largely tmpfs-specific) readahead advantage happening to
roughly offset dm-verity's added cost; with most of that advantage gone on
real storage, dm-verity's cost is no longer offset by anything and shows
up as a real, if small, net slowdown relative to the no-verification
fanotify baseline.

### Warm, fully resident — and why "warm" is the wrong question for verity

Once a file has been read once and its filesystem-level page cache is warm,
**large sequential reads (256KiB) and small (4KiB) reads are statistically
similar across every configuration** — fanotify, ublk, ublk+verity, and
eager+verity all land within a fairly narrow band of each other (~4.4–5.8
GB/s sequential, ~1.8–2.3µs / ~1.8–2.3GB/s for 4KiB reads), unchanged by
moving the backing files onto real storage. This still is not a meaningful
comparison of substrate or verity overhead: **once EROFS's own page cache is
warm, a re-read never reaches the block device, ublk's backend, or
dm-verity's hash check at all, on any configuration, regardless of what's
underneath.** All four benchmarks are still just measuring "a RAM copy from
the same kind of cache" — the point of the cold-cache benchmark below.

### Impact of dm-verity when *everything* is actually cold (the real, more realistic cost)

Forcing a real re-fault now means evicting **both** the mounted file's page
cache *and* the shared backing file's page cache (`benchColdCacheRandomReadSized`,
`unix.Fadvise(..., FADV_DONTNEED)` on both `bm.rootfs/big.bin` and
`bm.backing` before every read) — so a "cold" read now genuinely has to
reach the NVMe device, not just hop down one layer of RAM-resident cache.
5 runs × 200 samples per configuration, median (more robust than mean
against this shared, otherwise-busy machine's I/O jitter — see the raw
sample spread below):

| Configuration | Median latency (4KiB random) | Ratio vs fanotify |
|---|---|---|
| fanotify, no verity | ~273 µs/op | 1.00× |
| ublk, no verity | ~258–299 µs/op | ~0.95–1.17× |
| eager (loop device, **no ublk at all**) + dm-verity | ~211–213 µs/op | ~0.78–0.83× |
| **ublk + dm-verity** | **~326–367 µs/op** | **~1.19–1.44×** |

**This is the central, corrected finding of this whole investigation: on
real storage, with a genuinely cold page cache, dm-verity's overhead is
within measurement noise, not the dramatic, clean ~2.4× (isolated) /
~11–17× (vs. the no-verification fanotify baseline) the RAM-only version of
this benchmark showed.** All four configurations — with and without
dm-verity, with and without ublk — land within roughly ±25% of each other,
and that band is itself comparable to or smaller than the run-to-run
variance of any single configuration (e.g. ublk+dm-verity's five per-run
means ranged from ~229µs to ~726µs on this shared, otherwise-active
machine — a wider spread than the gap between any two configurations'
medians). **The previous ~10–17× figure was an artifact of the benchmark,
not a property of dm-verity**: it measured a RAM-to-RAM round trip (backing
file cached, only the top-level mount cache evicted) and called it "cold."
Once a cold read has to actually reach the storage device, real NVMe +
filesystem latency (hundreds of microseconds) swamps both dm-verity's
SHA-256 hashing (tens of microseconds, see below) and ublk's userspace
round-trip overhead (also tens of microseconds) — differences that were
each clearly resolvable in the RAM-only measurement disappear into the
noise floor of real storage.

This does not mean dm-verity is free, or that the earlier CPU-bound finding
was wrong — it measured something real (see below) — only that it measured
a *different, narrower* scenario (backing file still warm, only the mount's
own cache evicted) than "a real cold read on a real system," and that
narrower scenario is not representative of the common case. It may still
matter for some workloads: a container restarting shortly after a fill, on
a host under just enough memory pressure to evict the mount's inode cache
but not (yet) the backing file's own page cache, would see something closer
to the earlier RAM-only numbers than to the fully-cold numbers here — the
two measurements bound a real range rather than one superseding the other,
but the fully-cold end of that range is the one that matters for the
common "container hasn't touched this data in a while, and neither has
anything else" case, and it shows dm-verity costing far less than the
RAM-only number implied.

### Why the earlier RAM-only measurement showed a large, CPU-bound verity cost

The ~2.4× (isolated, ublk-vs-ublk) / ~11–17× (vs. fanotify-no-verity)
figures from the RAM-only version of this benchmark were real, and
traceable to concrete, reproducible causes on this specific machine —
useful to understand even though they don't reflect real cold-storage
behavior:

- **This CPU has no SHA-NI.** `grep sha_ni /proc/cpuinfo` → absent (Xeon
  D-1528, Broadwell-DE, 2015). The active kernel crypto driver is
  `sha256-lib` (`/proc/crypto`), a plain software implementation.
  `openssl speed sha256` measures ~220 MB/s single-threaded on this CPU at
  the relevant (~4KiB) block size. A CPU with SHA extensions (essentially
  anything from ~2016 onward — Intel Goldmont/Ice Lake+, AMD Zen+, Apple
  Silicon, most ARM server parts) runs SHA-256 roughly an order of
  magnitude faster (2+ GB/s), which alone would cut the CPU-bound portion
  of dm-verity's per-read cost by close to 10×.
- **No dm-verity performance flags are set.** Traced through the vendored
  `github.com/containerd/go-dmverity`: `internal/dmverity.Open` always
  passes a `nil` flags slice to `verity.Open`, and the resulting dm-verity
  table has zero optional parameters — no `try_verify_in_tasklet` (verifies
  in a workqueue instead of bottom-half, even though this kernel's
  `/sys/module/dm_verity/parameters/use_bh_bytes` (`8192,8192,8192,0`)
  shows our 4KiB reads are eligible), no `check_at_most_once` (every
  re-read re-verifies from scratch — see the kernel doc's own framing:
  these two flags are its recommended mitigations "for systems that are
  memory and/or CPU constrained," i.e. exactly a software-SHA-256 machine).
- The math is exact: on this CPU, dm-verity's RAM-only overhead over
  ublk-no-verity (~77–91µs − ~32–40µs ≈ ~49µs) is almost precisely **2.6
  software SHA-256 block-hashes worth** (one 4096-byte hash ≈ 18.6µs at
  ~220 MB/s) — consistent with hashing the data block plus one or two
  merkle-tree blocks that a maximally adversarial per-read cache eviction
  (see the previous methodology note) also forced back out of cache.

None of this is wrong, but it is CPU-cost-only and assumes the backing file
never needs a real disk read — which the "impact of dm-verity when
*everything* is actually cold" measurement above shows is not the dominant
factor once real storage is actually involved. **Whether dm-verity's CPU
cost is visible in practice depends on how it compares to real storage
latency on the target hardware**: on NVMe (hundreds of microseconds per
random 4KiB read, as measured here), it is not; on a hypothetical storage
medium fast enough to approach RAM speeds (e.g. persistent memory), or on
a CPU without SHA-NI paired with very fast storage, the CPU-bound cost
found here could become visible again. Enabling `check_at_most_once` and/or
`try_verify_in_tasklet` (not currently wired up — `internal/dmverity.Open`
would need a way to pass flags through) would be the concrete next step to
investigate if the CPU-bound cost mattered on a specific target platform.

### dm-verity in complete isolation from ublk

To separate "ublk's round-trip cost" from "dm-verity's hash-verification
cost" (rather than only ever measuring them stacked together), the eager
row above benchmarks the **existing, unrelated eager/non-lazy path**: a
plain loop device with dm-verity interposed on top, mounting EROFS, with the
shared backing file already **completely non-sparse** before the mount even
happens (matching how a real eager-pulled image arrives at the shim — fully
materialized by the content pipeline, not filled on demand at all). No ublk
device, no fanotify supervisor, and no userspace process is anywhere on the
read path; every read transits kernel-only `loop → dm-verity → EROFS`.

Getting the backing file to that fully-resident state for the benchmark
still reuses the real Fill RPC / cache pipeline — `fullyMaterializeBackingFile`
(`shim_bench_linux_test.go`) drives one throwaway `fill=sparse-ublk` mount,
reads the **raw ublk block device node directly** (not through the EROFS
filesystem, which wouldn't necessarily touch the trailing merkle-tree
region) to force every byte resident, then discards that mount entirely
before the real eager-path mount — used for benchmarking — is created fresh
against the now-fully-resident shared file (now on real storage, per the
methodology note above).

With real storage and genuinely cold reads, the eager (no-ublk) + dm-verity
number (~211–213µs median) is, if anything, *faster* than fanotify's
no-verity baseline (~273µs) and clearly faster than ublk+dm-verity
(~326–367µs) — a reversal from the RAM-only measurement, where eager-verity
and ublk-verity were statistically indistinguishable. This is consistent
with removing ublk's own userspace round trip: once real storage latency
dominates every configuration's total, the plain loop-device path's total
(storage latency + dm-verity's now largely swamped CPU cost) comes out
slightly ahead of the ublk path's total (storage latency + dm-verity + the
userspace round trip), though — per the table's ratio column — all four
configurations still sit within a band no wider than the run-to-run
variance of any one of them.

### Page cache duplication is not a differentiator

A related question — does routing reads through a ublk device (which
performs its own buffered `pread` against the shared backing file to answer
each block request) double-cache the same bytes in RAM? Measured via
`mincore(2)` on the mounted file vs the backing file directly
(`TestShimPageCacheResidency`): **both fanotify and ublk show the same 2.0×
combined resident bytes** (mounted-file cache + backing-file cache) for the
same data. This is *not* a ublk-specific cost: EROFS maintains its own
per-inode page cache regardless of whether the underlying mechanism is a
loop-less file-backed mount or a ublk device — mounting file-backed EROFS
does not, as might be assumed, share a single cache instance with the
backing file. The ublk block device node itself stays ~1% resident (data
flows via `bio` directly into EROFS's own cache, not the raw device's own
cache) — so there is no *additional*, ublk-specific triple-caching; both
substrates pay the same inherent 2× RAM cost of "a filesystem mounted over a
backing regular file," independent of fanotify vs ublk.

## Implementation (userspace block device for lazy + verity)

The mechanism validated and benchmarked above is implemented in the shim:

- **Shim-side ublk device**, built on `internal/ublk` (this repo's pure-Go,
  cgo-free ublk client — see its package doc for the io_uring protocol
  details). It lives in the shim for the same reason the fanotify supervisor
  does: its lifetime equals the container's. `newUblkMount`/`ublkBackend`
  (`ublk_linux.go`) wrap a shim-local read-only file handle on the shared
  backing file, a persistent page bitmap, and the existing BlockCache Fill
  ttrpc stream.
- On a miss, `ublkBackend.ReadAt` sends the **existing** `FillRequest` on the
  **existing** BlockCache Fill stream, the daemon fills the shared cache file
  via its ordinary `cache.Handle.EnsureRange`, and the backend serves the
  now-present bytes directly from its own local read handle on that same
  file. Maximum reuse of the current protocol; the daemon's chunk fetch +
  digest verify is unchanged.
- Stack when dm-verity is requested: `EROFS → /dev/mapper/<name> → /dev/ublkbN`
  (`handler_linux.go`'s `useUblk` branch calls `dmverity.Open` with both the
  data and hash device set to the ublk device path — single-file layout,
  since the merkle tree is appended in the same backing file the ublk device
  already exposes in full). The non-verity lazy path stays on fanotify
  (default, untouched).
- `internal/dmverity.Open` originally assumed its `dataDevice`/`hashDevice`
  arguments were always regular files needing a loop device interposed
  (`mount.SetupLoop`). Loop-wrapping an already-a-block-device path (the
  ublk device) would have been redundant double indirection — this was the
  structural blocker noted in earlier revisions of this doc. `Open` now
  detects an already-a-block-device path (`isBlockDevice`, a plain
  `S_ISBLK` stat check) and uses it directly, skipping the loop entirely.
  Regular-file callers (the existing eager/loop path) are unaffected.
- Teardown order matters and is the reverse of the fanotify path's: unmount
  the filesystem first, then close the dm-verity device (which holds its own
  open reference on the ublk device), then close the ublk device (which
  blocks, like `losetup -d`, until its open count reaches zero), then close
  the Fill stream.
- Replaces the "disable verity on lazy" stopgap for `fill=sparse-ublk`
  mounts specifically; the stopgap still applies to `fill=sparse` (fanotify)
  — see "Why ublk, not fanotify, can carry verity" above for why that's a
  structural limitation of fanotify, not a remaining TODO.
- Correctness: `TestShimLazyMount_UblkVerity`
  (`cmd/containerd-shim-runc-v2/internal/blockmount/shim_lazy_linux_test.go`)
  — a real round-trip through the actual `Handler`, a real ttrpc BlockCache
  server, and a real kernel mount, plus a tamper-detection subtest that
  directly corrupts the shared backing file and confirms the (fresh) mount
  fails with `EIO` rather than silently serving bad bytes.

## Proposed upstream kernel fix (make loop viable)

The loop dead end is arguably a kernel gap.  If the loop driver routed backing-
file reads through a path that invoked the fsnotify pre-content hook (when the
backing file's superblock has `SB_I_ALLOW_HSM` and a pre-content watcher
exists), then `loop + fanotify + dm-verity` would support lazy verity **without**
a userspace block device.  Sketch and rationale are in
`contrib/experiments/lazy-verity/README.md`.  Until such a change lands, the
userspace-block-device approach is the working path.

## composefs, for reference

composefs achieves in-kernel per-file fs-verity by requiring **fully-present,
content-addressed backing objects** (not sparse, not on-demand) plus overlayfs
metacopy. Its "laziness" is dedup/skip-if-present, not page-fault fill of a
partially-materialized file. The model does not apply to on-demand chunk fill.

## Test coverage

- `plugins/mount/block/supervisor_linux_test.go` — daemon fanotify event
  parsing (`parseFanotifyEvents`) and `handleEvent` fill/allow/deny wiring
  (fakes, no kernel).
- `cmd/containerd-shim-runc-v2/internal/blockmount/{pagebitmap_test.go,
  supervisor_linux_test.go}` — shim page bitmap + supervisor (fakes).
- `core/content/index/local/integrity_test.go` — the chunk-digest guarantee:
  a tampered chunk is rejected at fill (`FillBatch`/`FillChunk`).
- `integration/erofs/lazy_fanotify_linux_test.go` — **the keystone**: real
  EROFS mount over a sparse backing file, reads a file whose data is unfilled,
  asserts the fanotify supervisor fired and filled on demand (root + kernel
  ≥ 6.13 + ext4/XFS/btrfs cache dir required).
- `contrib/experiments/lazy-verity/` — the spike that validated lazy +
  dm-verity over a userspace block device (NBD and ublk), and empirically
  confirmed the in-kernel loop dead end.  Throwaway/experimental (run as root).
- `contrib/experiments/lazy-verity/bench/` — benchmarks loop/NBD/ublk raw
  block I/O; the numbers behind the ublk-vs-NBD decision above.
- `internal/ublk/*_test.go` — ABI-conformance unit tests (no root; struct
  sizes and opcode encodings checked against the kernel's ublk UAPI header)
  and integration tests (root + `ublk_drv` gated: real device creation,
  read/write roundtrip, read-only enforcement, multi-queue concurrency,
  large I/O, and close/teardown ordering including a hang-guard).
- `cmd/containerd-shim-runc-v2/internal/blockmount/shim_lazy_linux_test.go` —
  `TestShimLazyMount_UblkVerity`: real shim `Handler` + real ttrpc BlockCache
  server + real kernel mount, `fill=sparse-ublk` + `dmverity-*` options;
  round-trip correctness plus a tamper-detection subtest (corrupts the
  shared backing file directly, confirms a fresh mount fails with `EIO`).
- `cmd/containerd-shim-runc-v2/internal/blockmount/shim_bench_linux_test.go` —
  the real, shim-level benchmarks behind "Shim-level benchmark" above:
  `TestShimColdFillBenchmark(_VerityCost)`, `BenchmarkWarm*Read_*`,
  `BenchmarkColdCacheRandomRead4K_*` (the FS-cache-eviction isolation,
  including `_EagerVerity` — dm-verity with no ublk anywhere in the
  picture), and `TestShimPageCacheResidency` (the `mincore(2)`-based
  double-caching check). `fullyMaterializeBackingFile` drives a shared
  backing file to full residency via the real Fill RPC/cache pipeline (a
  throwaway `fill=sparse-ublk` mount, read directly as a raw block device)
  for the `_EagerVerity` benchmarks, which need a completely non-sparse
  backing file before the eager path's plain loop+dm-verity mount — no
  on-demand fill mechanism exists on that path at all, matching how a real
  eager-pulled image arrives at the shim.
- `internal/erofstest.BuildWithFilesChunkedVerity` — builds a real EROFS
  image with an appended dm-verity merkle tree
  (`internal/erofsutils.AppendDmVerity`, no-superblock mode) for the above
  tests/benchmarks.

## If in-kernel continuous verification is required WITH lazy loading

Use ublk (the shipped substrate — see "Implementation" above) under
dm-verity. This gives continuous kernel-enforced dm-verity AND lazy
on-demand fetch, because the block device only completes each read bio
after the daemon has supplied real bytes. On real storage with a genuinely
cold page cache, the measured steady-state cost is modest — within
measurement noise of the no-verification fanotify baseline (see "Impact of
dm-verity when *everything* is actually cold" above); it is worth
re-measuring on the actual target hardware/storage before assuming this
generalizes, since the cost is a mix of real storage latency (which tends
to swamp the difference) and CPU-bound SHA-256 hashing (which does not, and
depends heavily on whether the target CPU has SHA-NI — see "Why the
earlier RAM-only measurement showed a large, CPU-bound verity cost").

If lazy is not required, simpler options keep verity by materializing first:
- **Eager + dm-verity**: fill `[0, hashOffset)`, then loop → dm-verity → EROFS.
- **fs-verity on a fully-materialized backing file** (whole file present,
  immutable).
- **composefs model**: fully-present, verity-sealed, content-addressed objects.

The non-lazy options materialize content before arming integrity — the price of any
Merkle-root scheme.

## Pointers

- Daemon handler / supervisor: `plugins/mount/block/{handler,supervisor}_linux.go`.
- Shim handler / supervisor: `cmd/containerd-shim-runc-v2/internal/blockmount/{handler,supervisor,ublk}_linux.go`.
- Fill-time verification: `core/content/index/local/lazy.go`.
- dm-verity wrapper (incl. block-device-direct `Open`, no loop for ublk):
  `internal/dmverity/`.
- ublk client (backs the shim's ublk substrate): `internal/ublk/`.
- Shim-level ublk+verity tests and benchmarks:
  `cmd/containerd-shim-runc-v2/internal/blockmount/shim_{lazy,bench}_linux_test.go`.
