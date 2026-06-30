// Log line parser + file tail loop.
//
// The containerd daemon uses logrus's text formatter.  Each line is
// effectively `key=value` pairs, with quoted string values whose
// internal quotes are backslash-escaped (e.g. JSON arrays of strings
// arrive as `digests="[\"sha256:abc\",\"sha256:def\"]"`).  We unescape
// `\"`, `\\`, `\n`, `\t`, `\r` while parsing so callers can json::
// decode the inner payloads directly.
//
// Only `msg="[lazy-viz] …"` lines drive state; everything else is
// silently skipped.

use std::collections::HashMap;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::Duration;

use tokio::io::{AsyncBufReadExt, BufReader};
use tokio::sync::{broadcast, Mutex};
use tracing::debug;

use crate::state::{Priority, Tracker};
use crate::trace_writer::TraceWriter;

/// Decoded logfmt fields for one line.  Internal `\"` etc. are
/// unescaped so that callers can JSON-decode array values directly.
pub type Fields = HashMap<String, String>;

/// Parse one logrus-style text line.  Returns the field map; the
/// message body is under the `msg` key.  Unknown / malformed input
/// returns an empty map.
pub fn parse_logfmt(line: &str) -> Fields {
    let bytes = line.as_bytes();
    let mut out = Fields::new();
    let mut i = 0;
    while i < bytes.len() {
        // Skip leading spaces.
        while i < bytes.len() && bytes[i] == b' ' {
            i += 1;
        }
        if i >= bytes.len() {
            break;
        }
        // Read key up to '=' or space.
        let k_start = i;
        while i < bytes.len() && bytes[i] != b'=' && bytes[i] != b' ' {
            i += 1;
        }
        if i >= bytes.len() || bytes[i] != b'=' {
            // No '=' — bare token, skip.
            i += 1;
            continue;
        }
        let key = std::str::from_utf8(&bytes[k_start..i]).unwrap_or("").to_string();
        i += 1; // skip '='

        // Read value: quoted (with escapes) or bare token.
        let mut val = String::new();
        if i < bytes.len() && bytes[i] == b'"' {
            i += 1; // skip opening "
            while i < bytes.len() && bytes[i] != b'"' {
                if bytes[i] == b'\\' && i + 1 < bytes.len() {
                    match bytes[i + 1] {
                        b'\\' => val.push('\\'),
                        b'"' => val.push('"'),
                        b'n' => val.push('\n'),
                        b't' => val.push('\t'),
                        b'r' => val.push('\r'),
                        other => val.push(other as char),
                    }
                    i += 2;
                    continue;
                }
                val.push(bytes[i] as char);
                i += 1;
            }
            if i < bytes.len() {
                i += 1; // skip closing "
            }
        } else {
            let v_start = i;
            while i < bytes.len() && bytes[i] != b' ' {
                i += 1;
            }
            val = String::from_utf8_lossy(&bytes[v_start..i]).into_owned();
        }
        if !key.is_empty() {
            out.insert(key, val);
        }
    }
    out
}

/// dispatch_line interprets one parsed line against the tracker.  Only
/// `[lazy-viz]` messages drive state.  Returns `true` when the tracker
/// observed a state change worth broadcasting.
///
/// When `writer` is Some, each `fanotify_fill_request` line also
/// produces one JSONL trace record (and `cache_file_ready` updates
/// the writer's per-blob `index_digest` memo).  The writer is shared
/// with the live UI; the trace file is always up to date and ready
/// to be fed straight into `ctr images optimize --trace ...`.
pub fn dispatch_line(line: &str, tracker: &mut Tracker, writer: Option<&TraceWriter>) -> bool {
    if !line.contains("[lazy-viz]") {
        return false;
    }
    let fields = parse_logfmt(line);
    let msg = fields.get("msg").map(|s| s.as_str()).unwrap_or("");
    let blob = fields.get("blob").cloned().unwrap_or_default();
    if blob.is_empty() && !msg.contains("ctrdscope") {
        // Lines we care about always carry blob=...; tolerate the rest.
    }

    match msg {
        m if m.contains("blob_attach") => {
            let n: u32 = fields.get("num_chunks").and_then(|s| s.parse().ok()).unwrap_or(0);
            if !blob.is_empty() && n > 0 {
                tracker.ensure_blob(&blob, n);
                return true;
            }
        }
        // cache_file_ready is the canonical link from a blob digest to
        // the local sparse data file and on-disk bitmap.  We pick up
        // data_path / bitmap_path / size here and never infer them
        // elsewhere — that is the whole point of consuming the trace
        // log rather than walking the cache root.
        m if m.contains("cache_file_ready") => {
            let data_path = fields.get("data_path").cloned().unwrap_or_default();
            let bitmap_path = fields.get("bitmap_path").cloned().unwrap_or_default();
            let index_digest = fields.get("index_digest").cloned().unwrap_or_default();
            let size: i64 = fields.get("size").and_then(|s| s.parse().ok()).unwrap_or(0);
            let nchunks: u32 = fields.get("num_chunks").and_then(|s| s.parse().ok()).unwrap_or(0);
            if !blob.is_empty() && !data_path.is_empty() {
                if nchunks > 0 {
                    tracker.ensure_blob(&blob, nchunks);
                }
                tracker.set_cache_paths(&blob, &data_path, &bitmap_path, size, &index_digest);
                if let Some(w) = writer {
                    w.record_cache_file_ready(&blob, &index_digest);
                }
                return true;
            }
        }
        m if m.contains("block_erofs_meta_range") => {
            // Optional: record the metadata range for later UI hints.
            // Currently surfaced only as a status string.
            let off: i64 = fields.get("meta_off").and_then(|s| s.parse().ok()).unwrap_or(0);
            let len: i64 = fields.get("meta_len").and_then(|s| s.parse().ok()).unwrap_or(0);
            if !blob.is_empty() && off > 0 && len > 0 {
                tracker.set_metadata_range(&blob, off, len);
                return true;
            }
        }
        m if m.contains("fanotify_supervisor_start") => {
            if !blob.is_empty() {
                tracker.set_supervisor(&blob, true);
                return true;
            }
        }
        m if m.contains("fanotify_promote") => {
            if !blob.is_empty() {
                tracker.set_supervisor(&blob, false);
                return true;
            }
        }
        m if m.contains("chunk_fetch_start") => {
            let chunk: u32 = fields.get("chunk").and_then(|s| s.parse().ok()).unwrap_or(0);
            let prio = match fields.get("priority").map(|s| s.as_str()) {
                Some("bg") => Priority::Background,
                _ => Priority::Foreground,
            };
            if !blob.is_empty() {
                tracker.set_fetching(&blob, chunk, prio);
                return true;
            }
        }
        m if m.contains("chunk_fetch_done") => {
            let chunk: u32 = fields.get("chunk").and_then(|s| s.parse().ok()).unwrap_or(0);
            if !blob.is_empty() {
                tracker.set_filled(&blob, chunk);
                return true;
            }
        }
        m if m.contains("fanotify_fill_request") => {
            // Increment the per-blob foreground request counter and
            // mark the chunks named in `chunks=[…]` as "in foreground
            // fill".  The matching `_done` line will flip them to
            // filled.  digests=[…] / event_seq drive the trace_writer
            // (live JSONL companion to the live UI).
            let off: i64 = fields.get("off").and_then(|s| s.parse().ok()).unwrap_or(0);
            let len: i64 = fields.get("len").and_then(|s| s.parse().ok()).unwrap_or(0);
            let chunks: Vec<u32> = fields
                .get("chunks")
                .and_then(|s| serde_json::from_str(s).ok())
                .unwrap_or_default();
            if !blob.is_empty() {
                tracker.record_fanotify_request(&blob, off, len, &chunks);
                if let Some(w) = writer {
                    w.record_fanotify_event(&blob, &fields);
                }
                return true;
            }
        }
        m if m.contains("fanotify_fill_done") => {
            let chunks: Vec<u32> = fields
                .get("chunks")
                .and_then(|s| serde_json::from_str(s).ok())
                .unwrap_or_default();
            if !blob.is_empty() {
                tracker.record_fanotify_done(&blob, &chunks);
                return true;
            }
        }
        m if m.contains("fanotify_fill_failed") => {
            if !blob.is_empty() {
                tracker.bump_denied(&blob);
                return true;
            }
        }
        _ => {}
    }
    false
}

/// The main file-tail loop.  Replays the file from start (state
/// reconstructs across daemon restarts as long as the log file is
/// preserved), then follows the tail.  Robust to file truncation /
/// rotation: if read returns 0 bytes and the file has shrunk, we
/// reopen from offset 0.
pub async fn tail_loop(
    log: PathBuf,
    tracker: Arc<Mutex<Tracker>>,
    tx: broadcast::Sender<()>,
    writer: Option<Arc<TraceWriter>>,
) -> anyhow::Result<()> {
    // Wait for the file to exist before opening.  testenv launches
    // ctrdscope and containerd in parallel; the log file may not be
    // present for the first few hundred ms.
    let f = loop {
        match tokio::fs::File::open(&log).await {
            Ok(f) => break f,
            Err(_) => tokio::time::sleep(Duration::from_millis(200)).await,
        }
    };

    let mut reader = BufReader::new(f);
    let mut buf = String::new();
    let mut last_size: u64 = 0;

    loop {
        buf.clear();
        let n = reader.read_line(&mut buf).await?;
        if n == 0 {
            // Hit EOF.  Detect truncation via stat.  Sleep before retry.
            if let Ok(meta) = tokio::fs::metadata(&log).await {
                let sz = meta.len();
                if sz < last_size {
                    // File truncated/rotated.  Reopen from start.
                    debug!(prev = last_size, now = sz, "log truncated, reopening");
                    if let Ok(f) = tokio::fs::File::open(&log).await {
                        reader = BufReader::new(f);
                        last_size = 0;
                        continue;
                    }
                }
                last_size = sz;
            }
            tokio::time::sleep(Duration::from_millis(100)).await;
            continue;
        }
        last_size = last_size.saturating_add(n as u64);

        // Strip trailing newline.
        let line = buf.trim_end_matches(['\r', '\n']);
        let changed = {
            let mut t = tracker.lock().await;
            dispatch_line(line, &mut t, writer.as_deref())
        };
        if changed {
            let _ = tx.send(()); // ignore "no receivers" errors
        }
    }
}

// Tests live here so they exercise the parser without needing the
// async runtime or tracker.
#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_simple_logfmt() {
        let m = parse_logfmt(r#"time="..." level=info msg="hello world" k1=42 k2="quoted val""#);
        assert_eq!(m.get("level").unwrap(), "info");
        assert_eq!(m.get("msg").unwrap(), "hello world");
        assert_eq!(m.get("k1").unwrap(), "42");
        assert_eq!(m.get("k2").unwrap(), "quoted val");
    }

    #[test]
    fn unescapes_json_arrays() {
        let line = r#"msg="[lazy-viz] fanotify_fill_request" blob="sha256:abc" chunks="[3,4]" digests="[\"sha256:c3a1\",\"sha256:99\"]""#;
        let m = parse_logfmt(line);
        assert_eq!(m.get("chunks").unwrap(), "[3,4]");
        assert_eq!(m.get("digests").unwrap(), r#"["sha256:c3a1","sha256:99"]"#);
        // Round-trip into JSON.
        let chunks: Vec<u32> = serde_json::from_str(m.get("chunks").unwrap()).unwrap();
        assert_eq!(chunks, vec![3, 4]);
        let digests: Vec<String> = serde_json::from_str(m.get("digests").unwrap()).unwrap();
        assert_eq!(digests, vec!["sha256:c3a1".to_string(), "sha256:99".to_string()]);
    }

    #[test]
    fn handles_escaped_chars() {
        let m = parse_logfmt(r#"msg="line\nbreak\twith tabs""#);
        assert_eq!(m.get("msg").unwrap(), "line\nbreak\twith tabs");
    }

    #[test]
    fn ignores_non_lazy_viz_lines() {
        let mut t = Tracker::new();
        assert!(!dispatch_line(r#"time="x" level=info msg="some other message""#, &mut t, None));
        assert!(t.snapshot().blobs.is_empty());
    }

    #[test]
    fn ingests_blob_attach() {
        let mut t = Tracker::new();
        let line = r#"time="x" level=info msg="[lazy-viz] blob_attach" blob="sha256:abc" num_chunks=32"#;
        assert!(dispatch_line(line, &mut t, None));
        let snap = t.snapshot();
        assert_eq!(snap.blobs.len(), 1);
        assert_eq!(snap.blobs[0].num_chunks, 32);
        assert_eq!(snap.blobs[0].present, 0);
    }

    #[test]
    fn ingests_cache_file_ready() {
        let mut t = Tracker::new();
        // attach
        let _ = dispatch_line(
            r#"msg="[lazy-viz] blob_attach" blob="sha256:abc" num_chunks=4"#,
            &mut t,
            None,
        );
        // cache_file_ready
        let line = r#"msg="[lazy-viz] cache_file_ready" blob="sha256:abc" index_digest="sha256:idx" data_path="/cache/abc/data" bitmap_path="/cache/abc/present.bm" size=8192 num_chunks=4"#;
        assert!(dispatch_line(line, &mut t, None));
        let targets = t.cache_targets();
        assert_eq!(targets.len(), 1);
        let (d, dp, bp, n) = &targets[0];
        assert_eq!(d, "sha256:abc");
        assert_eq!(dp, "/cache/abc/data");
        assert_eq!(bp, "/cache/abc/present.bm");
        assert_eq!(*n, 4);

        // Snapshot exposes paths + index digest + advertised size.
        let snap = t.snapshot();
        let b = &snap.blobs[0];
        assert_eq!(b.data_path, "/cache/abc/data");
        assert_eq!(b.bitmap_path, "/cache/abc/present.bm");
        assert_eq!(b.index_digest, "sha256:idx");
        assert_eq!(b.advertised_size, 8192);
    }

    #[test]
    fn cache_file_ready_without_prior_attach_still_records_paths() {
        // Out-of-order ingest: cache_file_ready arrives before
        // blob_attach (e.g. log replay starts after attach).  We
        // should still capture the paths; num_chunks=0 until attach.
        let mut t = Tracker::new();
        let line = r#"msg="[lazy-viz] cache_file_ready" blob="sha256:xyz" index_digest="sha256:i2" data_path="/c/xyz/data" bitmap_path="/c/xyz/present.bm" size=0 num_chunks=0"#;
        assert!(dispatch_line(line, &mut t, None));
        let targets = t.cache_targets();
        assert_eq!(targets.len(), 1);
        assert_eq!(targets[0].1, "/c/xyz/data");
    }

    #[test]
    fn update_sparse_promotes_chunks_to_filled() {
        let mut t = Tracker::new();
        let _ = dispatch_line(
            r#"msg="[lazy-viz] blob_attach" blob="sha256:abc" num_chunks=16"#,
            &mut t,
            None,
        );
        let _ = dispatch_line(
            r#"msg="[lazy-viz] cache_file_ready" blob="sha256:abc" index_digest="sha256:i" data_path="/d" bitmap_path="/b" size=4096 num_chunks=16"#,
            &mut t,
            None,
        );
        // First 3 bits set (chunks 0,1,2).
        let bitmap: &[u8] = &[0b0000_0111, 0x00];
        let density: Vec<f32> = vec![0.5; 4];
        assert!(t.update_sparse("sha256:abc", Some(bitmap), density.clone(), 1024));
        let snap = t.snapshot();
        let b = &snap.blobs[0];
        assert_eq!(b.present, 3);
        assert_eq!(b.chunks[0], 3); // ChunkState::Filled
        assert_eq!(b.chunks[1], 3);
        assert_eq!(b.chunks[2], 3);
        assert_eq!(b.chunks[3], 0); // Empty
        assert_eq!(b.sparse_density.len(), 4);
        assert_eq!(b.sparse_size, 1024);
    }

    #[test]
    fn ingests_fanotify_event_pair() {
        let mut t = Tracker::new();
        // attach first
        let _ = dispatch_line(r#"msg="[lazy-viz] blob_attach" blob="sha256:abc" num_chunks=10"#, &mut t, None);
        // request for chunks 3,4
        let req = r#"msg="[lazy-viz] fanotify_fill_request" blob="sha256:abc" off=12 len=4 chunks="[3,4]" digests="[\"d3\",\"d4\"]""#;
        assert!(dispatch_line(req, &mut t, None));
        let snap = t.snapshot();
        assert_eq!(snap.blobs[0].downloading, 2);
        // done flips to filled
        let done = r#"msg="[lazy-viz] fanotify_fill_done" blob="sha256:abc" chunks="[3,4]""#;
        assert!(dispatch_line(done, &mut t, None));
        let snap = t.snapshot();
        assert_eq!(snap.blobs[0].downloading, 0);
        assert_eq!(snap.blobs[0].present, 2);
    }

}
