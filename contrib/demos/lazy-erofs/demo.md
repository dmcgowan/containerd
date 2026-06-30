# Lazy EROFS demo

## One-time setup (root)

The first run must be done as root to pull `registry:2`, convert it to EROFS,
and cache the result in the shared state directory:

```
sudo containerd-testenv
```

This produces `local/registry:erofs` in the content store and fixes ownership
so the state directory is reusable by the invoking user without root.

## Every subsequent run (rootless or root)

```
containerd-testenv
```

The shell sets:
- `CONTAINERD_ADDRESS` — unix socket for the daemon
- `CONTAINERD_NAMESPACE=testenv`
- `CONTAINERD_SNAPSHOTTER=erofs`
- `REG=registry.local`

`containerd-testenv` starts the registry container automatically using the
cached EROFS image.  When running rootless the EROFS layers are mounted via
`erofsfuse` and the overlay via `fuse-overlayfs` — no `CAP_SYS_ADMIN` needed.

`registry.local` resolves to `http://127.0.0.1:5000` via the hosts
configuration written by `containerd-testenv`.

---

## Demo steps — alpine (fast, multi-layer)

Run these inside the `containerd-testenv` shell:

| # | What | Command |
|---|---|---|
| 1 | Fetch source image (no unpack) | `ctr image fetch --platform linux/amd64 docker.io/library/alpine:latest` |
| 2 | Convert to chunked EROFS (default mode: merged + verity) | `ctr image convert --erofs-keep-layers --erofs-replace --platform linux/amd64 docker.io/library/alpine:latest $REG/demo/alpine:erofs` |
| 3 | Push to registry | `ctr image push --plain-http $REG/demo/alpine:erofs` |
| 4 | Delete local copies | `ctr image rm docker.io/library/alpine:latest $REG/demo/alpine:erofs` |
| 5 | Lazy pull — chunk-index only (~2 KiB vs 3.7 MiB) | `ctr image pull --plain-http --lazy $REG/demo/alpine:erofs` |
| 6 | Run | `ctr run --rm --cgroup "" $REG/demo/alpine:erofs lazy-demo /bin/echo "Hello from lazy EROFS"` |

Step 5 transfers ~2 KiB (the chunk-index) instead of the full ~3.7 MiB layer.
Step 6 fetches all chunks in parallel before mounting, then starts the
container.

**Notes:**
- `--cgroup ""` disables cgroup path configuration, required in rootless mode.
- For alpine the full download at step 6 is fast (3.7 MiB).  For large images
  like pytorch, see the section below on what "lazy" means in practice.

---

## Demo steps — pytorch (large, single merged layer, dm-verity)

The pytorch image demonstrates the performance benefit of merging all layers
into a single EROFS image: there is only one chunk-index to fetch lazily, and
the deduplication-friendly layout improves caching.

`ctr image convert` defaults collapse all tar layers into one merged
EROFS image and append a dm-verity Merkle tree so every chunk has a
cryptographic integrity guarantee at load time.  No flags required.

| # | What | Command |
|---|---|---|
| 1 | Fetch pytorch (large — may take several minutes) | `ctr image fetch --platform linux/amd64 docker.io/pytorch/pytorch:latest` |
| 2 | Convert (defaults: merge + chunked +zstd + dm-verity) | `ctr image convert --erofs-replace --platform linux/amd64 docker.io/pytorch/pytorch:latest $REG/demo/pytorch:erofs` |
| 3 | Push to registry | `ctr image push --plain-http $REG/demo/pytorch:erofs` |
| 4 | Delete local copies | `ctr image rm docker.io/pytorch/pytorch:latest $REG/demo/pytorch:erofs` |
| 5 | Lazy pull — chunk-index + dm-verity annotations only | `ctr image pull --plain-http --lazy $REG/demo/pytorch:erofs` |
| 6 | Run | `ctr run --rm --cgroup "" $REG/demo/pytorch:erofs pytorch-demo python -c "import torch; print('torch', torch.__version__)"` |

Step 2 may require significant RAM (for dm-verity Merkle tree construction)
and disk space (temporary EROFS image under `$TMPDIR`).  Set `TMPDIR` to a
filesystem with at least 2× the uncompressed image size if the default temp
directory is too small.

The converted manifest has the following annotations on its single layer:
- `org.erofs.chunk-index.range` — byte range of the chunk-index in the blob
- `org.erofs.chunk-index.digest` — SHA-256 of the chunk-index payload
- `org.erofs.chunk-index.mediaType` — always `application/vnd.erofs.chunk-index.v1`
- `org.erofs.uncompressed-digest` — SHA-256 of the raw EROFS image (diff-id)
- `org.erofs.dmverity.hash_offset` — byte offset where the Merkle tree starts
- `org.erofs.dmverity.root_digest` — root hash of the Merkle tree

---

## What "lazy" means in this implementation

**What is lazy:**  `ctr image pull --lazy` fetches only the chunk-index
(a few KiB) instead of the full blob (gigabytes).  The image is registered in
the content store immediately.

**What is not (yet) lazy:**  `ctr run` calls `EnsureAll` which downloads every
missing chunk in a bounded-parallel worker pool before the loop device is
mounted.  The container cannot start until all data is local.  For pytorch
(600 chunks, ~2946 MiB) this means:

- Sequential (old): one chunk at a time — potentially hours
- Parallel (current, `defaultEnsureConcurrency = 2×CPU` clamped to [4,16]):
  all chunks in parallel — typically a few minutes at registry speed

True on-demand filling (container starts before data arrives, chunks fetched
only on first page access) requires a block-device abstraction that can
intercept reads — e.g. NBD, virtiofs DAX, or a custom device-mapper target.
That is the intended next step for this stack.
