# Lazy EROFS Chunk Pull Flow

Three phases: **pull** (stores chunk-index metadata), **mount** (wires up the
sparse file and fanotify supervisor), and **runtime fill** (fetches chunks
on demand as the container reads files).

## Phase 1 — Lazy Pull

```mermaid
graph TD
    User(["ctr image pull --lazy"])

    subgraph CtrProcess["ctr process"]
        direction TB
        TransferRPC["Transfer RPC\n(ImageStore OnDemand=true)"]
    end

    subgraph Daemon["containerd daemon"]
        direction TB
        subgraph PullPipeline["pull.go — handler chain"]
            LazyHandler["lazyLayerHandler\n(lazyEligible → true)"]
        end

        subgraph IndexStore["indexed content store\n(core/content/index/local)"]
            WriteLazy["WriteLazy()\nparses chunk-index location\nfrom annotation range"]
            IngestPayload["ingestIndexPayload()\nwrites chunk-index bytes\nto regular content store"]
            BoltWrite["bolt DB write\nchunk digests + offsets\nprovider name"]
        end

        subgraph ContentStore["regular content store\n(io.containerd.content.v1.content)"]
            ChunkIndexBlob["blobs/sha256/\n  < chunk-index-digest >/\n  (28 KB payload)"]
        end

        subgraph BoltDB["io.containerd.metadata.v1.bolt/meta.db"]
            BoltEntry["indexed-content bucket:\n  blob digest → chunks[]\n  each chunk: offset, length,\n  SHA-256 digest"]
        end
    end

    subgraph Registry["docker.io (registry)"]
        RegBlob["3 GiB blob\nsha256:7717…"]
    end

    User -->|"--lazy flag\nOnDemand=true"| TransferRPC
    TransferRPC -->|"gRPC Transfer"| LazyHandler
    LazyHandler -->|"lazyEligible:\nhas org.erofs.chunk-index.range"| WriteLazy
    WriteLazy -->|"p.Open(desc)\nseek to loc.HeaderOffset"| RegBlob
    RegBlob -->|"HTTP Range:\nbytes=3088981162–3089010002\n(28 KB compressed chunk-index)"| WriteLazy
    WriteLazy --> IngestPayload
    IngestPayload -->|"content.Writer commit"| ChunkIndexBlob
    WriteLazy --> BoltWrite
    BoltWrite -->|"update bolt transaction"| BoltEntry

    %% Styles — containers
    style CtrProcess fill:#f0faf4,stroke:#86c5a0,color:#00084D
    style Daemon fill:#E5F2FC,stroke:#1D63ED,color:#00084D
    style PullPipeline fill:#f0f7ff,stroke:#7aaede,color:#00084D
    style IndexStore fill:#f0f7ff,stroke:#7aaede,color:#00084D
    style ContentStore fill:#f8fbff,stroke:#9fc5e8,color:#00084D
    style BoltDB fill:#f8fbff,stroke:#9fc5e8,color:#00084D
    style Registry fill:#fff7f0,stroke:#d4915e,color:#00084D

    %% Styles — nodes
    style User fill:#fff,stroke:#1D63ED,color:#00084D
    style TransferRPC fill:#e0f2e6,stroke:#6db88a,color:#384D54
    style LazyHandler fill:#fff,stroke:#0DB7ED,color:#384D54
    style WriteLazy fill:#E5F2FC,stroke:#0DB7ED,color:#384D54
    style IngestPayload fill:#E5F2FC,stroke:#0DB7ED,color:#384D54
    style BoltWrite fill:#E5F2FC,stroke:#0DB7ED,color:#384D54
    style ChunkIndexBlob fill:#f8fbff,stroke:#9fc5e8,color:#384D54
    style BoltEntry fill:#f8fbff,stroke:#9fc5e8,color:#384D54
    style RegBlob fill:#fff0e5,stroke:#d4915e,color:#384D54
```

**Disk writes in phase 1:**
- `io.containerd.content.v1.content/blobs/sha256/<chunk-index-hash>/` — the 28 KB compressed chunk-index payload
- `io.containerd.metadata.v1.bolt/meta.db` — indexed-content bucket recording chunk count, per-chunk digest+offset, provider name
- `io.containerd.snapshotter.v1.erofs/snapshots/1/layer.indexed` — written by the erofs differ during `image.Unpack`, contains `sha256:7717…`

---

## Phase 2 — Container Mount

```mermaid
graph TD
    CtrRun(["ctr run"])

    subgraph ShimProcess["containerd-shim-runc-v2 (root)"]
        direction TB
        BlockMountAll["blockmount.MountAll()\nfinds fill=sparse option"]
        Losetup["losetup --read-only\nbacking file → /dev/loopN"]
        KernelMount["mount -t erofs /dev/loopN rootfs"]
        FanotifyInit["fanotify_init(\n  FAN_CLASS_PRE_CONTENT)\nFAN_MARK_ADD on rootfs"]
        Supervisor["supervisor goroutines\n  eventLoop() — reads fanotify fd\n  recvLoop() — receives Filled msgs"]
    end

    subgraph Cache["io.containerd.cache.v1.local"]
        CacheDir["blobs/sha256:7717…/\n  data   ← sparse file (initially empty)\n  present.bm ← chunk presence bitmap"]
    end

    subgraph EROFS["kernel EROFS filesystem"]
        EROFSMount["mounted read-only over /dev/loopN\nfull inode table visible immediately\ndata blocks read on access"]
    end

    subgraph Container["container process"]
        ContainerFS["rootfs/\n(EROFS mount point)"]
    end

    CtrRun -->|"image.Unpack()\nerofs differ isLazyLayer=true\nwrites layer.indexed"| BlockMountAll
    BlockMountAll -->|"cache.Attach()\ncreates sparse file"| CacheDir
    BlockMountAll --> Losetup
    Losetup -->|"/dev/loopN → data (sparse)"| CacheDir
    Losetup --> KernelMount
    KernelMount --> EROFSMount
    KernelMount --> FanotifyInit
    FanotifyInit --> Supervisor
    EROFSMount --> ContainerFS

    %% Styles — containers
    style ShimProcess fill:#E5F2FC,stroke:#1D63ED,color:#00084D
    style Cache fill:#f8fbff,stroke:#9fc5e8,color:#00084D
    style EROFS fill:#f0f7ff,stroke:#7aaede,color:#00084D
    style Container fill:#f0faf4,stroke:#86c5a0,color:#00084D

    %% Styles — nodes
    style CtrRun fill:#fff,stroke:#1D63ED,color:#00084D
    style BlockMountAll fill:#E5F2FC,stroke:#0DB7ED,color:#384D54
    style Losetup fill:#E5F2FC,stroke:#1D63ED,color:#00084D
    style KernelMount fill:#E5F2FC,stroke:#1D63ED,color:#00084D
    style FanotifyInit fill:#E5F2FC,stroke:#1D63ED,color:#00084D
    style Supervisor fill:#E5F2FC,stroke:#0DB7ED,color:#384D54
    style CacheDir fill:#f8fbff,stroke:#9fc5e8,color:#384D54
    style EROFSMount fill:#fff,stroke:#7aaede,color:#384D54
    style ContainerFS fill:#e0f2e6,stroke:#6db88a,color:#384D54
```

**Disk writes in phase 2:**
- `io.containerd.cache.v1.local/blobs/sha256:7717…/data` — sparse file created by `cache.Attach()`, initially all holes
- `io.containerd.cache.v1.local/blobs/sha256:7717…/present.bm` — bitmap tracking which 4-KiB pages are resident

---

## Phase 3 — Runtime Chunk Fill (on-demand)

```mermaid
graph TD
    ContainerRead(["container process\nread('/lib/python3/torch.so')"])

    subgraph Kernel["Linux kernel"]
        PageFault["page fault\n(block N not in page cache)"]
        ERofs["EROFS filesystem driver\nread from loop device"]
        LoopDriver["loop device driver\nread from sparse file\n→ returns zero/error for hole"]
        FanotifyHook["FAN_PRE_ACCESS event\noffset + length of missing range\n→ kernel blocks the read"]
        FanAllow["FAN_ALLOW response\n→ kernel unblocks the read\n→ data now in loop device"]
    end

    subgraph ShimProcess["containerd-shim-runc-v2"]
        direction TB
        EvtLoop["eventLoop()\nreads fanotify fd"]
        PBCheck["page bitmap check\nallPagesPresent(off,cnt)?"]
        FillSend["stream.Send(FillRequest{\n  offset, length})"]
        WaitPages["waitForPages()\nspin on bitmap"]
        RecvLoop["recvLoop()\nstream.Recv(FillMessage{\n  Filled{ranges}})"]
        MarkRange["pb.markRange(offset, length)\nupdate page bitmap"]
    end

    subgraph DaemonBlockCache["containerd daemon\nBlockCache ttrpc service"]
        direction TB
        FillRPC["Fill() stream handler\nfor each FillRequest range"]
        EnsureRange["handle.EnsureRange(\n  ctx, offset, length)"]
        EnsureChunk["ensureChunk(chunkIdx)\nchecks inflight map\ncreates gate chan"]
        FillChunkStore["Store.FillChunk()\nfetch + verify + store"]
        FillChunkCache["fillChunk()\nread → decompress → write\nto sparse backing file"]
        BitmapUpdate["bitmap.set(chunkIdx)\npersist to present.bm"]
        FillResponse["stream.Send(FillMessage{\n  Filled{ranges}})"]
    end

    subgraph ExternalFetch["Registry Fetch (HTTP)"]
        direction TB
        ProviderFetch["provider.Fetch()\nHTTP Range request\nbytes=OnBlobStart–OnBlobEnd\n(~4.5 MiB zstd frame)"]
        ContentStoreChunk["content store write\nblobs/sha256/<chunk-digest>/\n(compressed zstd frame)"]
    end

    subgraph CacheDisk["io.containerd.cache.v1.local/blobs/sha256:7717…/"]
        DataFile["data  ← sparse file\nWRITEAT(offset=c.Offset)\nDECOMPRESSED EROFS blocks"]
        BitmapFile["present.bm\nupdated word for this chunk"]
    end

    ContainerRead --> PageFault
    PageFault --> ERofs
    ERofs --> LoopDriver
    LoopDriver -->|"hole in sparse file"| FanotifyHook
    FanotifyHook -->|"kernel blocks process"| EvtLoop

    EvtLoop --> PBCheck
    PBCheck -->|"pages missing"| FillSend
    FillSend -->|"ttrpc FillRequest"| FillRPC
    FillRPC --> EnsureRange
    EnsureRange --> EnsureChunk
    EnsureChunk --> FillChunkStore

    FillChunkStore -->|"p.Fetch(chunk)"| ProviderFetch
    ProviderFetch -->|"HTTP Range GET\ndocker.io blob"| ProviderFetch
    ProviderFetch -->|"compressed frame\nbytes written"| ContentStoreChunk
    FillChunkStore -->|"returns"| FillChunkCache

    FillChunkCache -->|"cs.ReaderAt(chunkDigest)"| ContentStoreChunk
    ContentStoreChunk -->|"read compressed bytes"| FillChunkCache
    FillChunkCache -->|"zstd decompress"| FillChunkCache
    FillChunkCache -->|"WriteAt(data, c.Offset)\n+ Sync()"| DataFile
    FillChunkCache --> BitmapUpdate
    BitmapUpdate -->|"persistWord()"| BitmapFile
    EnsureChunk -->|"gate: chunk done\nFilled ranges"| FillResponse

    FillResponse -->|"ttrpc Filled msg"| RecvLoop
    RecvLoop --> MarkRange
    MarkRange -->|"pb updated"| WaitPages
    WaitPages -->|"allPagesPresent()"| FanAllow

    FanAllow -->|"FAN_ALLOW\nkernel unblocks read"| ERofs
    ERofs -->|"data now in page cache\nread returns to process"| ContainerRead

    %% Styles — actors
    style ContainerRead fill:#fff,stroke:#1D63ED,color:#00084D

    %% Styles — containers
    style Kernel fill:#f8fbff,stroke:#9fc5e8,color:#00084D
    style ShimProcess fill:#E5F2FC,stroke:#1D63ED,color:#00084D
    style DaemonBlockCache fill:#E5F2FC,stroke:#1D63ED,color:#00084D
    style ExternalFetch fill:#fff7f0,stroke:#d4915e,color:#00084D
    style CacheDisk fill:#f8fbff,stroke:#9fc5e8,color:#00084D

    %% Styles — kernel nodes
    style PageFault fill:#f8fbff,stroke:#9fc5e8,color:#384D54
    style ERofs fill:#f8fbff,stroke:#9fc5e8,color:#384D54
    style LoopDriver fill:#f8fbff,stroke:#9fc5e8,color:#384D54
    style FanotifyHook fill:#fff,stroke:#e57373,color:#384D54
    style FanAllow fill:#fff,stroke:#9fc5e8,color:#384D54

    %% Styles — shim nodes
    style EvtLoop fill:#E5F2FC,stroke:#0DB7ED,color:#384D54
    style PBCheck fill:#E5F2FC,stroke:#0DB7ED,color:#384D54
    style FillSend fill:#E5F2FC,stroke:#0DB7ED,color:#384D54
    style WaitPages fill:#E5F2FC,stroke:#0DB7ED,color:#384D54
    style RecvLoop fill:#E5F2FC,stroke:#0DB7ED,color:#384D54
    style MarkRange fill:#E5F2FC,stroke:#0DB7ED,color:#384D54

    %% Styles — daemon nodes
    style FillRPC fill:#E5F2FC,stroke:#0DB7ED,color:#384D54
    style EnsureRange fill:#E5F2FC,stroke:#0DB7ED,color:#384D54
    style EnsureChunk fill:#E5F2FC,stroke:#0DB7ED,color:#384D54
    style FillChunkStore fill:#E5F2FC,stroke:#0DB7ED,color:#384D54
    style FillChunkCache fill:#E5F2FC,stroke:#0DB7ED,color:#384D54
    style BitmapUpdate fill:#E5F2FC,stroke:#0DB7ED,color:#384D54
    style FillResponse fill:#E5F2FC,stroke:#0DB7ED,color:#384D54

    %% Styles — external
    style ProviderFetch fill:#fff0e5,stroke:#d4915e,color:#384D54
    style ContentStoreChunk fill:#fff0e5,stroke:#d4915e,color:#384D54

    %% Styles — disk
    style DataFile fill:#f8fbff,stroke:#9fc5e8,color:#384D54
    style BitmapFile fill:#f8fbff,stroke:#9fc5e8,color:#384D54
```

**Disk writes per chunk fill:**
1. `io.containerd.content.v1.content/blobs/sha256/<chunk-digest>/` — compressed zstd frame (~4.5 MiB), written once, content-addressed
2. `io.containerd.cache.v1.local/blobs/sha256:7717…/data` — decompressed EROFS blocks written at `c.Offset` (the chunk's position in the full EROFS image)
3. `io.containerd.cache.v1.local/blobs/sha256:7717…/present.bm` — bitmap word updated to mark pages as present

---

## Summary: Complete data path

```
docker.io blob (3 GiB compressed)
    │
    │ [Phase 1 — pull --lazy, 28 KB]
    ├─ HTTP Range → chunk-index payload
    │       └─▶  content store:  blobs/sha256/<idx-hash>/
    │       └─▶  bolt DB:        indexed-content → chunks[], offsets, digests
    │       └─▶  layer.indexed:  snapshots/1/layer.indexed  ← "sha256:7717…"
    │
    │ [Phase 2 — ctr run, 0 bytes from registry]
    ├─ cache.Attach() creates sparse file
    │       └─▶  cache/blobs/sha256:7717…/data        (sparse, all holes)
    │       └─▶  cache/blobs/sha256:7717…/present.bm  (all zeros)
    ├─ losetup /dev/loopN ← data
    ├─ mount -t erofs /dev/loopN → rootfs/
    └─ fanotify_init FAN_CLASS_PRE_CONTENT + FAN_MARK on rootfs/
    
    │ [Phase 3 — runtime, per accessed chunk ~4.5 MiB]
    │  container read → page fault → FAN_PRE_ACCESS → shim blocks kernel
    │  shim → FillRequest(offset,len) → daemon BlockCache
    │  daemon → HTTP Range GET → compressed zstd frame (4.5 MiB)
    │       └─▶  content store: blobs/sha256/<chunk-hash>/  (compressed)
    │  daemon → decompress → WriteAt(decompressed, c.Offset)
    │       └─▶  cache/blobs/sha256:7717…/data  (filled at correct offset)
    │       └─▶  cache/blobs/sha256:7717…/present.bm  (chunk marked present)
    │  daemon → Filled{ranges} → shim
    │  shim → FAN_ALLOW → kernel unblocks read
    └─ container process receives data ←─ EROFS ←─ loop ←─ cache/data
```

When all chunks are filled the supervisor removes the fanotify mark
(`promote()`), and the mount behaves identically to a fully-populated
non-lazy filesystem — zero overhead from that point on.
