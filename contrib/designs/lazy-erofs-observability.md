# Design: Lazy-EROFS Chunk Activity Observability

## Goal

Provide real-time visibility into which chunks of a lazy EROFS blob are
resident, which are being fetched, and which were just filled — both as a
live terminal visualisation (bitmap) and as a structured event stream that
tooling can consume.

---

## Proposed surface

### 1. `ctr lazy-status <image>` — bitmap snapshot

Prints a two-line compact block-map of the current sparse file, then exits.
Each character covers N chunks (auto-scaled to terminal width).

```
$ ctr lazy-status docker.io/dmcgowan/pytorch:erofs

docker.io/dmcgowan/pytorch:erofs  sha256:7717…  600 chunks  2946 MiB
  present:  ██░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░  42 / 600  7%

  ██ = present (chunk data in sparse file)
  ░░ = missing (hole in sparse file)
```

### 2. `ctr lazy-watch <image>` — live bitmap + event stream

Combines a continuously-updated bitmap with a rolling log of fill events.
Refreshes every 500 ms using ANSI in-place updates.

```
$ ctr lazy-watch docker.io/dmcgowan/pytorch:erofs

sha256:7717…  600 chunks  2946 MiB  (14.7% resident)
[▓▓▓▒░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░░]

 ▓ present   ▒ in-flight   ░ missing

 TIME         EVENT     CHUNK  OFFSET       SIZE    SOURCE
 14:23:01.412 requested  41   3.08 GiB    4.7 MiB  fanotify:offset=1073741824
 14:23:01.412 fetching   41   3.08 GiB    4.7 MiB  registry range request
 14:23:02.891 filled     41   3.08 GiB    4.7 MiB  written to cache+bitmap
 14:23:02.891 requested  42   3.13 GiB    4.7 MiB  fanotify:offset=1090519040
 ...
```

### 3. `--trace-lazy <file>` daemon flag — structured event log

Writes newline-delimited JSON events to a file (or `-` for stderr).
Intended for programmatic consumption and dashboards.

```json
{"time":"2026-06-21T14:23:01.412Z","event":"requested","blob":"sha256:7717…","chunk":41,"offset":3088916480,"uncompressed_offset":1073741824,"length":4975580,"trigger":"fanotify"}
{"time":"2026-06-21T14:23:01.414Z","event":"fetching","blob":"sha256:7717…","chunk":41,"http_range_start":3083005900,"http_range_end":3088000000}
{"time":"2026-06-21T14:23:02.891Z","event":"filled","blob":"sha256:7717…","chunk":41,"duration_ms":1477,"bytes_compressed":4975580,"bytes_decompressed":14680064}
{"time":"2026-06-21T14:23:02.891Z","event":"bitmap","blob":"sha256:7717…","present":42,"total":600,"pct":7.0}
```

---

## Implementation plan

### Step 1: Event bus in the indexed store (`core/content/index/local`)

Add a lightweight `ChunkEventFunc` callback to `Store`:

```go
// ChunkEvent describes a chunk lifecycle change.
type ChunkEvent struct {
    Time         time.Time
    Blob         digest.Digest
    ChunkIdx     int
    BlobOffset   int64  // compressed offset in blob
    UncompOffset int64  // uncompressed offset in EROFS image
    Length       int64  // compressed length
    Event        string // "requested" | "fetching" | "filled" | "error"
    DurationMs   int64  // non-zero for "filled" and "error"
    Trigger      string // "fanotify" | "ensureall" | "ensurerange" | "warm"
    Err          string // non-empty for "error"
}

type ChunkEventFunc func(ChunkEvent)
```

`Store` gets an optional `ChunkEventFunc` (set via `WithChunkEventFunc` option
or `store.SetChunkEventFunc`). Three emit points in `FillChunk`:

```go
// emit "requested" when gate is acquired (caller starts work)
// emit "fetching" before p.Fetch()
// emit "filled" / "error" after write + bitmap update
```

**Files to change:**
- `core/content/index/local/store.go` — add `ChunkEventFunc` field + setter
- `core/content/index/local/lazy.go` — emit at the three points in `FillChunk`

### Step 2: In-flight tracking in `cache/handle.go`

The cache handle already tracks `inflight map[int]chan error` (goroutines
currently filling a chunk).  Expose it as a count/set via a new
`Handle` method:

```go
// InFlightChunks returns the set of chunk indices currently being filled.
InFlightChunks() []int
```

Used by `ctr lazy-watch` to render the `▒` (in-flight) characters.

**Files to change:**
- `core/content/index/cache/cache.go` — add method to `Handle` interface
- `core/content/index/cache/handle.go` — implement `InFlightChunks()`

### Step 3: `BlockCacheStatus` ttrpc / gRPC method

Add a `Status(req)` unary RPC to the existing `BlockCache` service.
Returns the current bitmap snapshot as a packed bitfield, plus in-flight
chunk indices and aggregate counters.

```protobuf
message BlockCacheStatusRequest {
    string block_id = 1;  // sha256:…
}
message BlockCacheStatusResponse {
    int64  total_chunks   = 1;
    int64  present_chunks = 2;
    bytes  bitmap         = 3;  // packed: bit i = chunk i present
    repeated int64 inflight = 4;
    int64  bytes_fetched  = 5;
    int64  bytes_written  = 6;
}
```

**Files to change:**
- `api/services/blockcache/v1/blockcache.proto` — add `Status` RPC + messages
- `plugins/services/blockcache/service.go` — implement `Status()`

### Step 4: `--trace-lazy` daemon flag

Add a `--trace-lazy <path>` global flag to `bin/containerd`.  When set,
the transfer plugin and indexed store are initialised with an event writer
that appends newline-delimited JSON to the file (`-` = stderr).

The event writer implements `ChunkEventFunc` and also subscribes to the
blockcache service's in-memory event ring so it can record bitmap snapshots
after each fill.

**Files to change:**
- `cmd/containerd/main.go` — parse `--trace-lazy`
- `plugins/transfer/plugin.go` — pass event func through to indexed store
- `plugins/services/blockcache/service.go` — write events

### Step 5: `ctr lazy-status` and `ctr lazy-watch` commands

New subcommands under `ctr`:

```
ctr lazy-status <image-ref>            # snapshot, exits
ctr lazy-watch  <image-ref>            # live, Ctrl-C to stop
ctr lazy-watch  --json <image-ref>     # JSON stream to stdout
```

Both use the `BlockCacheStatus` ttrpc call added in step 3.
`lazy-watch` polls every 500 ms and renders in-place with ANSI escapes.
`--json` mode emits one JSON object per poll interval (suitable for piping
to `jq`, `grafana-agent`, etc.).

**Files to add:**
- `cmd/ctr/commands/lazy/status.go`
- `cmd/ctr/commands/lazy/watch.go`

**Files to change:**
- `cmd/ctr/commands/images/images.go` — register `lazy` subcommand group

### Step 6: Read `present.bm` directly for offline inspection

Because `present.bm` is a simple bit-packed file on disk
(`io.containerd.cache.v1.local/blobs/sha256:…/present.bm`), the status
command can also read it directly without a running daemon — useful for
post-mortem inspection.

```go
// ReadBitmapFile reads the on-disk bitmap for a lazy blob and returns
// a slice of booleans indexed by chunk number.
func ReadBitmapFile(path string, numChunks int) ([]bool, error)
```

Add to `core/content/index/cache/bitmap.go`.

---

## File change summary

| File | Change |
|---|---|
| `core/content/index/local/store.go` | `ChunkEventFunc` field + `SetChunkEventFunc` |
| `core/content/index/local/lazy.go` | emit at 3 points in `FillChunk` |
| `core/content/index/cache/cache.go` | `InFlightChunks() []int` in `Handle` interface |
| `core/content/index/cache/handle.go` | implement `InFlightChunks()` |
| `core/content/index/cache/bitmap.go` | `ReadBitmapFile()` for offline reads |
| `api/services/blockcache/v1/blockcache.proto` | `Status` RPC |
| `plugins/services/blockcache/service.go` | implement `Status()` + emit events |
| `cmd/containerd/main.go` | `--trace-lazy <file>` flag |
| `plugins/transfer/plugin.go` | wire event func |
| `cmd/ctr/commands/lazy/status.go` | new `ctr lazy-status` |
| `cmd/ctr/commands/lazy/watch.go` | new `ctr lazy-watch` |
| `cmd/ctr/main.go` | register `lazy` command group |

---

## Quick prototype: read bitmap directly from disk

While the full plan is implemented, the bitmap can be inspected RIGHT NOW
with a one-liner since `present.bm` is just a packed bitfield:

```bash
# Show which chunks are present for a given blob digest
python3 - sha256:7717... 600 <<'EOF'
import sys, os, math
dgst, n = sys.argv[1], int(sys.argv[2])
path = f".dev/root/io.containerd.cache.v1.local/blobs/{dgst.split(':')[1]}/present.bm"
try:
    data = open(path,'rb').read()
except FileNotFoundError:
    print("not attached yet"); sys.exit()
present = [bool((data[i//8] >> (i%8)) & 1) if i//8 < len(data) else False for i in range(n)]
cols = min(100, n)
scale = n / cols
print(f"{dgst[:16]}…  {n} chunks  {sum(present)}/{n} present ({100*sum(present)//n}%)")
print(''.join('█' if any(present[int(i*scale):int((i+1)*scale+1)]) else '░' for i in range(cols)))
EOF
```
