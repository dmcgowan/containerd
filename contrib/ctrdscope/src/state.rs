// Per-blob state derived purely from log events.
//
// We track:
//   - num_chunks (from blob_attach)
//   - per-chunk state: Empty | Warm (bg) | Downloading (fg) | Filled
//   - fanotify access ranges (no time eviction — see the comment on
//     MAX_ACCESSES below) for the access-heatmap overlay
//   - whether a supervisor is currently active
//   - simple counters: present, downloading, warming, denied_errors
//
// The state is intentionally minimal: anything richer (per-chunk
// digests, event sequence numbers, PIDs) lives in the containerd log
// file itself, which is the authoritative load-order trace consumed by
// downstream offline tooling.

use std::collections::HashMap;

use serde::Serialize;

// The fanotify-access overlay used to time-evict ranges after 60 s.
// That made the "Recent fanotify access" strip silently empty out
// every time a supervisor promoted and no new events arrived for a
// minute — so the user routinely thought the visualizer was broken.
// We now keep ranges for the blob's lifetime, capped to MAX_ACCESSES
// so a runaway workload can't grow the snapshot wire size without
// bound.  The × close button gives the user the explicit clear.
const MAX_ACCESSES: usize = 4096;

#[derive(Copy, Clone, Debug, PartialEq, Eq)]
pub enum ChunkState {
    Empty = 0,
    Warm = 1,        // background fetch in progress
    Downloading = 2, // foreground (fanotify) fetch in progress
    Filled = 3,
}

#[derive(Copy, Clone, Debug)]
pub enum Priority {
    Foreground,
    Background,
}

#[derive(Clone, Debug, Serialize)]
pub struct AccessRange {
    pub off: i64,
    pub len: i64,
}

struct BlobState {
    digest: String,
    short: String,
    num_chunks: u32,
    chunks: Vec<u8>, // ChunkState as u8
    present: u32,
    downloading: u32,
    warming: u32,
    denied: u32,
    accesses: Vec<AccessRange>,
    supervisor: bool,
    meta_off: i64,
    meta_len: i64,
    /// Number of `fanotify_fill_request` events observed for this
    /// blob.  Mirrors what landed in the live trace file; shown
    /// per-blob in the UI as a tiny badge.
    events_captured: u64,

    // Cache file links — populated only from the cache_file_ready
    // trace line, never inferred.  When data_path is empty the sparse
    // view is omitted; the chunk-state bitmap (driven by event lines
    // alone) is still rendered.
    data_path: String,
    bitmap_path: String,
    index_digest: String,
    advertised_size: i64,

    // Sparse view state, refreshed by a background polling task that
    // reads bitmap_path + data_path independently of the log stream.
    sparse_density: Vec<f32>, // 512 cells, each ∈ [0,1]
    sparse_size: i64,
}

impl BlobState {
    fn new(digest: &str, num_chunks: u32) -> Self {
        let short = shorten(digest);
        BlobState {
            digest: digest.to_string(),
            short,
            num_chunks,
            chunks: vec![ChunkState::Empty as u8; num_chunks as usize],
            present: 0,
            downloading: 0,
            warming: 0,
            denied: 0,
            accesses: Vec::new(),
            supervisor: false,
            meta_off: 0,
            meta_len: 0,
            events_captured: 0,
            data_path: String::new(),
            bitmap_path: String::new(),
            index_digest: String::new(),
            advertised_size: 0,
            sparse_density: Vec::new(),
            sparse_size: 0,
        }
    }

    fn set_chunk(&mut self, idx: u32, want: ChunkState) {
        let i = idx as usize;
        if i >= self.chunks.len() {
            return;
        }
        let prev = self.chunks[i];
        let want_b = want as u8;
        if prev == want_b {
            return;
        }
        // Adjust counters
        match prev {
            x if x == ChunkState::Filled as u8 => {
                if matches!(want, ChunkState::Empty | ChunkState::Warm | ChunkState::Downloading) {
                    self.present = self.present.saturating_sub(1);
                }
            }
            x if x == ChunkState::Downloading as u8 => {
                self.downloading = self.downloading.saturating_sub(1);
            }
            x if x == ChunkState::Warm as u8 => {
                self.warming = self.warming.saturating_sub(1);
            }
            _ => {}
        }
        match want {
            ChunkState::Filled => self.present += 1,
            ChunkState::Downloading => self.downloading += 1,
            ChunkState::Warm => self.warming += 1,
            ChunkState::Empty => {}
        }
        self.chunks[i] = want_b;
    }

    /// Cap the access-range ring so a runaway workload can't grow
    /// the snapshot wire size without bound.  Drops the oldest
    /// entries first (the orange overlay's most recent activity is
    /// what matters for "what just happened").  We no longer
    /// time-evict: the explicit × close button is the user's reset.
    fn cap_accesses(&mut self) {
        if self.accesses.len() > MAX_ACCESSES {
            let drop_n = self.accesses.len() - MAX_ACCESSES;
            self.accesses.drain(..drop_n);
        }
    }
}

fn shorten(d: &str) -> String {
    // sha256:abcdef0123… → sha256:abcdef0…1234
    if let Some(colon) = d.find(':') {
        let (algo, hex) = (&d[..colon], &d[colon + 1..]);
        if hex.len() > 12 {
            return format!("{}:{}…{}", algo, &hex[..7], &hex[hex.len() - 4..]);
        }
    }
    d.to_string()
}

// ─── Tracker ──────────────────────────────────────────────────────────

pub struct Tracker {
    blobs: HashMap<String, BlobState>,
    /// Absolute path of the live trace file, surfaced in the UI
    /// status bar so the user can see (and copy) where the trace
    /// is being written.  Empty until set_trace_path runs.
    trace_path: String,
    /// Total events written to the live trace file.  Mirrors
    /// TraceWriter::total_events; the main task refreshes this on
    /// a ticker so the SSE snapshot includes the latest count
    /// without poking the writer directly from the server task.
    trace_events: u64,
}

impl Tracker {
    pub fn new() -> Self {
        Tracker {
            blobs: HashMap::new(),
            trace_path: String::new(),
            trace_events: 0,
        }
    }

    /// Set the live trace file path.  Used by the UI status bar.
    pub fn set_trace_path(&mut self, path: &str) {
        self.trace_path = path.to_string();
    }

    /// Update the total event counter exposed in the snapshot meta.
    pub fn set_trace_events(&mut self, n: u64) {
        self.trace_events = n;
    }

    /// Remove a blob from the tracker — used by the "×" close
    /// button on the UI to clear a finished image without
    /// restarting the testenv.  No-op if the digest is unknown.
    pub fn remove(&mut self, digest: &str) -> bool {
        self.blobs.remove(digest).is_some()
    }

    pub fn ensure_blob(&mut self, digest: &str, num_chunks: u32) {
        self.blobs
            .entry(digest.to_string())
            .or_insert_with(|| BlobState::new(digest, num_chunks));
        // If the recorded chunk count differs (e.g. a re-attach with
        // different metadata), trust the latest value but preserve
        // any existing chunk states up to the new length.
        if let Some(b) = self.blobs.get_mut(digest) {
            if b.num_chunks != num_chunks {
                b.num_chunks = num_chunks;
                b.chunks.resize(num_chunks as usize, ChunkState::Empty as u8);
            }
        }
    }

    pub fn set_metadata_range(&mut self, digest: &str, off: i64, len: i64) {
        if let Some(b) = self.blobs.get_mut(digest) {
            b.meta_off = off;
            b.meta_len = len;
        }
    }

    pub fn set_supervisor(&mut self, digest: &str, active: bool) {
        if let Some(b) = self.blobs.get_mut(digest) {
            b.supervisor = active;
        }
    }

    pub fn set_fetching(&mut self, digest: &str, chunk: u32, prio: Priority) {
        if let Some(b) = self.blobs.get_mut(digest) {
            let want = match prio {
                Priority::Foreground => ChunkState::Downloading,
                Priority::Background => ChunkState::Warm,
            };
            // Don't overwrite a Filled chunk with a fetching state.
            if (chunk as usize) < b.chunks.len()
                && b.chunks[chunk as usize] != ChunkState::Filled as u8
            {
                b.set_chunk(chunk, want);
            }
        }
    }

    pub fn set_filled(&mut self, digest: &str, chunk: u32) {
        if let Some(b) = self.blobs.get_mut(digest) {
            b.set_chunk(chunk, ChunkState::Filled);
        }
    }

    pub fn record_fanotify_request(&mut self, digest: &str, off: i64, len: i64, chunks: &[u32]) {
        if let Some(b) = self.blobs.get_mut(digest) {
            b.events_captured = b.events_captured.saturating_add(1);
            b.accesses.push(AccessRange { off, len });
            b.cap_accesses();
            for &c in chunks {
                if (c as usize) < b.chunks.len()
                    && b.chunks[c as usize] != ChunkState::Filled as u8
                {
                    b.set_chunk(c, ChunkState::Downloading);
                }
            }
        }
    }

    pub fn record_fanotify_done(&mut self, digest: &str, chunks: &[u32]) {
        if let Some(b) = self.blobs.get_mut(digest) {
            for &c in chunks {
                b.set_chunk(c, ChunkState::Filled);
            }
        }
    }

    pub fn bump_denied(&mut self, digest: &str) {
        if let Some(b) = self.blobs.get_mut(digest) {
            b.denied += 1;
        }
    }

    /// Record the cache-file paths advertised by a `cache_file_ready`
    /// trace line.  The polling task (poll.rs) consults `cache_targets`
    /// to learn what to read.
    pub fn set_cache_paths(
        &mut self,
        digest: &str,
        data_path: &str,
        bitmap_path: &str,
        size: i64,
        index_digest: &str,
    ) {
        // Auto-create the blob row if we somehow got cache_file_ready
        // before blob_attach (out-of-order log ingest).  num_chunks
        // will be 0 until a real attach line lands; harmless.
        let b = self
            .blobs
            .entry(digest.to_string())
            .or_insert_with(|| BlobState::new(digest, 0));
        b.data_path = data_path.to_string();
        b.bitmap_path = bitmap_path.to_string();
        b.advertised_size = size;
        if !index_digest.is_empty() {
            b.index_digest = index_digest.to_string();
        }
    }

    /// Returns (digest, data_path, bitmap_path, num_chunks) tuples for
    /// every blob that has advertised cache file paths.  Used by the
    /// background polling task.
    pub fn cache_targets(&self) -> Vec<(String, String, String, u32)> {
        self.blobs
            .values()
            .filter(|b| !b.data_path.is_empty())
            .map(|b| (b.digest.clone(), b.data_path.clone(), b.bitmap_path.clone(), b.num_chunks))
            .collect()
    }

    /// Update the sparse-view state for one blob from freshly-sampled
    /// bitmap + extent data.  Bitmap bits flip chunk cells to Filled;
    /// the density vector mirrors the 4 KiB SEEK_DATA/SEEK_HOLE
    /// coverage of the sparse data file.  Returns true when the
    /// snapshot changed observably (caller can decide whether to ping
    /// the SSE broker).
    pub fn update_sparse(
        &mut self,
        digest: &str,
        bitmap: Option<&[u8]>,
        density: Vec<f32>,
        sparse_size: i64,
    ) -> bool {
        let Some(b) = self.blobs.get_mut(digest) else { return false };
        let mut changed = false;

        if let Some(bits) = bitmap {
            // Flip chunk cells to Filled when their bit is set; never
            // un-set, never overwrite Downloading/Warming (the log
            // stream is the source of truth for in-flight state).
            for i in 0..(b.num_chunks as usize) {
                if (i / 8) >= bits.len() {
                    break;
                }
                let bit = (bits[i / 8] >> (i % 8)) & 1;
                if bit == 1 && b.chunks[i] != ChunkState::Filled as u8 {
                    let prev = b.chunks[i];
                    if prev == ChunkState::Downloading as u8 {
                        b.downloading = b.downloading.saturating_sub(1);
                    } else if prev == ChunkState::Warm as u8 {
                        b.warming = b.warming.saturating_sub(1);
                    }
                    b.chunks[i] = ChunkState::Filled as u8;
                    b.present += 1;
                    changed = true;
                }
            }
        }

        if b.sparse_density != density {
            b.sparse_density = density;
            changed = true;
        }
        if b.sparse_size != sparse_size {
            b.sparse_size = sparse_size;
            changed = true;
        }

        changed
    }

    /// Build an immutable snapshot suitable for JSON serialization.
    pub fn snapshot(&self) -> Snapshot {
        let mut blobs: Vec<BlobOut> = self
            .blobs
            .values()
            .map(|b| {
                // No time-based filter: the trim used to age ranges
                // out after 60 s, which made the orange overlay
                // silently empty out shortly after a workload
                // finished — the user routinely thought the
                // fanotify visualizer had broken.  We keep ranges
                // for the blob's lifetime (capped at MAX_ACCESSES)
                // and rely on the × close button for explicit
                // clearing.
                let accesses: Vec<[i64; 2]> = b
                    .accesses
                    .iter()
                    .map(|a| [a.off, a.off + a.len])
                    .collect();
                let pct = if b.num_chunks > 0 {
                    (b.present as f64) * 100.0 / (b.num_chunks as f64)
                } else {
                    0.0
                };
                BlobOut {
                    digest: b.digest.clone(),
                    short: b.short.clone(),
                    num_chunks: b.num_chunks,
                    present: b.present,
                    downloading: b.downloading,
                    warming: b.warming,
                    denied_errors: b.denied,
                    pct: (pct * 10.0).round() / 10.0,
                    chunks: b.chunks.clone(),
                    access_ranges: accesses,
                    supervisor_active: b.supervisor,
                    meta_off: b.meta_off,
                    meta_len: b.meta_len,
                    data_path: b.data_path.clone(),
                    bitmap_path: b.bitmap_path.clone(),
                    index_digest: b.index_digest.clone(),
                    advertised_size: b.advertised_size,
                    sparse_density: b.sparse_density.clone(),
                    sparse_size: b.sparse_size,
                    events_captured: b.events_captured,
                }
            })
            .collect();
        // Deterministic ordering by short digest for stable rendering.
        blobs.sort_by(|a, b| a.short.cmp(&b.short));
        let meta = SnapshotMeta {
            trace_path: self.trace_path.clone(),
            trace_events: self.trace_events,
        };
        Snapshot { blobs, meta }
    }
}

// ─── wire format ──────────────────────────────────────────────────────

#[derive(Serialize)]
pub struct Snapshot {
    pub blobs: Vec<BlobOut>,
    pub meta: SnapshotMeta,
}

/// Tracker-wide metadata for the UI status bar.  Populated from
/// `set_trace_path` and `set_trace_events`; rendered as a single
/// terse line ("Trace: N events → /path/to/trace.jsonl") so the
/// user knows the live capture is running without scanning logs.
#[derive(Serialize)]
pub struct SnapshotMeta {
    #[serde(rename = "tracePath")]
    pub trace_path: String,
    #[serde(rename = "traceEvents")]
    pub trace_events: u64,
}

#[derive(Serialize)]
pub struct BlobOut {
    pub digest: String,
    pub short: String,
    #[serde(rename = "numChunks")]
    pub num_chunks: u32,
    pub present: u32,
    pub downloading: u32,
    pub warming: u32,
    #[serde(rename = "deniedErrors")]
    pub denied_errors: u32,
    pub pct: f64,
    pub chunks: Vec<u8>,
    #[serde(rename = "accessRanges")]
    pub access_ranges: Vec<[i64; 2]>,
    #[serde(rename = "supervisorActive")]
    pub supervisor_active: bool,
    #[serde(rename = "metaOff")]
    pub meta_off: i64,
    #[serde(rename = "metaLen")]
    pub meta_len: i64,

    /// Path to the sparse data file, as advertised by cache_file_ready.
    /// Empty string until the trace line arrives.
    #[serde(rename = "dataPath")]
    pub data_path: String,
    /// Path to the on-disk presence bitmap, as advertised by cache_file_ready.
    #[serde(rename = "bitmapPath")]
    pub bitmap_path: String,
    /// Content-store digest of the chunk-index payload — the stable
    /// identifier for the blob's "lazy manifest".
    #[serde(rename = "indexDigest")]
    pub index_digest: String,
    /// Size of the data file at the moment cache_file_ready was emitted.
    /// Useful as a sanity check; live size lives in `sparseSize`.
    #[serde(rename = "advertisedSize")]
    pub advertised_size: i64,

    /// 512-cell density strip; each cell ∈ [0, 1] = fraction of bytes
    /// in that slice of the data file that are allocated on disk.
    #[serde(rename = "sparseDensity")]
    pub sparse_density: Vec<f32>,
    /// Live size of the data file (from the most recent poll).
    #[serde(rename = "sparseSize")]
    pub sparse_size: i64,

    /// Total `fanotify_fill_request` events captured into the live
    /// JSONL trace for this blob.  Shown as a small badge next to
    /// the digest.
    #[serde(rename = "eventsCaptured")]
    pub events_captured: u64,
}
