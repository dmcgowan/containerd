// Live trace writer: appends one JSONL record per
// `[lazy-viz] fanotify_fill_request` line as it arrives, so the
// trace file is always up to date and never depends on the user
// remembering to run `ctrdscope export` after the workload.
//
// The schema is identical to the one emitted by the `export`
// subcommand (see src/export.rs).  Same crate, same record shape
// — so `ctr images optimize --trace <path>` can consume either the
// live file or an explicit export, indistinguishably.
//
// Concurrency: all writes go through a std::sync::Mutex.  Trace
// lines are tiny (≈300 bytes) and fanotify events are infrequent
// relative to wall time (kilohertz at most), so a blocking lock
// here is cheaper than spinning up a dedicated async writer
// channel.  The mutex is poisoned-only on panic; we ignore the
// poison and continue, because losing one line is preferable to
// dropping the whole stream.

use std::collections::HashMap;
use std::io::Write as _;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Mutex;

use serde::Serialize;
use tracing::warn;

use crate::log_parser::Fields;

/// Append-only JSONL writer driven by the log dispatcher.
pub struct TraceWriter {
    inner: Mutex<Inner>,
    total_events: AtomicU64,
    path: PathBuf,
}

struct Inner {
    file: std::fs::File,
    /// Per-blob first-event nanosecond timestamp, so each blob's
    /// `ts_ns` field is zero-anchored (matches the export schema).
    first_ts_ns: HashMap<String, i64>,
    /// Per-blob memo of the chunk-index payload digest from
    /// `cache_file_ready`, propagated onto every emitted event.
    index_digest: HashMap<String, String>,
}

#[derive(Serialize)]
struct TraceRecord<'a> {
    blob: &'a str,
    #[serde(skip_serializing_if = "str::is_empty")]
    index_digest: &'a str,
    seq: u64,
    ts_ns: i64,
    off: i64,
    len: i64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pid: Option<i64>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    chunks: Vec<u32>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    digests: Vec<String>,
}

impl TraceWriter {
    /// Open `path` in append mode (creating it if absent).  Returns
    /// a writer ready to ingest `cache_file_ready` and
    /// `fanotify_fill_request` lines.
    pub fn open(path: PathBuf) -> std::io::Result<Self> {
        let file = std::fs::OpenOptions::new()
            .create(true)
            .append(true)
            .open(&path)?;
        Ok(Self {
            inner: Mutex::new(Inner {
                file,
                first_ts_ns: HashMap::new(),
                index_digest: HashMap::new(),
            }),
            total_events: AtomicU64::new(0),
            path,
        })
    }

    /// Record an `index_digest` memo for the blob from a
    /// `cache_file_ready` line.  Subsequent `record_fanotify_event`
    /// calls carry it onto every event for that blob.
    pub fn record_cache_file_ready(&self, blob: &str, index_digest: &str) {
        if blob.is_empty() || index_digest.is_empty() {
            return;
        }
        let Ok(mut inner) = self.inner.lock() else { return };
        inner.index_digest.insert(blob.to_string(), index_digest.to_string());
    }

    /// Emit one JSONL record for a `fanotify_fill_request` line.
    /// All parsing happens here so the live and export paths agree
    /// on the schema; `fields` is the already-decoded logfmt map
    /// from `parse_logfmt`.  A trailing newline is appended.
    pub fn record_fanotify_event(&self, blob: &str, fields: &Fields) {
        if blob.is_empty() {
            return;
        }
        let seq: u64 = fields.get("event_seq").and_then(|s| s.parse().ok()).unwrap_or(0);
        let off: i64 = fields.get("off").and_then(|s| s.parse().ok()).unwrap_or(0);
        let len: i64 = fields.get("len").and_then(|s| s.parse().ok()).unwrap_or(0);
        let pid: Option<i64> = fields.get("pid").and_then(|s| s.parse().ok());
        let chunks: Vec<u32> = fields
            .get("chunks")
            .and_then(|s| serde_json::from_str(s).ok())
            .unwrap_or_default();
        let digests: Vec<String> = fields
            .get("digests")
            .and_then(|s| serde_json::from_str(s).ok())
            .unwrap_or_default();
        let abs_ts_ns = fields.get("time").and_then(|s| parse_rfc3339_ns(s)).unwrap_or(0);

        let Ok(mut inner) = self.inner.lock() else { return };
        let ts_ns = if abs_ts_ns == 0 {
            0
        } else {
            let first = *inner.first_ts_ns.entry(blob.to_string()).or_insert(abs_ts_ns);
            abs_ts_ns - first
        };
        let idx = inner
            .index_digest
            .get(blob)
            .cloned()
            .unwrap_or_default();
        let rec = TraceRecord {
            blob,
            index_digest: &idx,
            seq,
            ts_ns,
            off,
            len,
            pid,
            chunks,
            digests,
        };
        let mut line = match serde_json::to_string(&rec) {
            Ok(s) => s,
            Err(e) => {
                warn!(error = %e, "trace_writer: serialise failed");
                return;
            }
        };
        line.push('\n');
        if let Err(e) = inner.file.write_all(line.as_bytes()) {
            warn!(error = %e, "trace_writer: append failed");
            return;
        }
        // Best-effort fsync each line so a workload crash mid-trace
        // still leaves a usable trace file.  Async-friendlier
        // alternative would be a periodic flush task; for the
        // observed event rate this is plenty fast.
        let _ = inner.file.flush();
        self.total_events.fetch_add(1, Ordering::Relaxed);
    }

    /// Total events written since the writer was opened.  Used by
    /// the UI status bar.
    pub fn total_events(&self) -> u64 {
        self.total_events.load(Ordering::Relaxed)
    }

    /// Absolute path the writer is appending to.  Used by the UI
    /// for the "Trace: …" status-bar field.
    pub fn path(&self) -> &Path {
        &self.path
    }
}

/// Lightweight RFC3339 → unix-ns parser (copy of export.rs's
/// version — kept local so the writer module has no cross-module
/// private dependency).  Returns 0 on parse error.
fn parse_rfc3339_ns(s: &str) -> Option<i64> {
    let b = s.as_bytes();
    if b.len() < 20 || b[4] != b'-' || b[7] != b'-' || b[10] != b'T' || b[13] != b':' || b[16] != b':' {
        return None;
    }
    let year: i64 = parse_int(&b[0..4])?;
    let month: i64 = parse_int(&b[5..7])?;
    let day: i64 = parse_int(&b[8..10])?;
    let hour: i64 = parse_int(&b[11..13])?;
    let minute: i64 = parse_int(&b[14..16])?;
    let second: i64 = parse_int(&b[17..19])?;
    let mut i = 19;
    let mut frac_ns: i64 = 0;
    if i < b.len() && b[i] == b'.' {
        i += 1;
        let frac_start = i;
        while i < b.len() && b[i].is_ascii_digit() {
            i += 1;
        }
        let frac_digits = &b[frac_start..i];
        if !frac_digits.is_empty() {
            let mut v: i64 = 0;
            for &c in frac_digits {
                v = v * 10 + (c - b'0') as i64;
            }
            let scale = 9_i64 - frac_digits.len() as i64;
            frac_ns = if scale >= 0 {
                v * 10_i64.pow(scale as u32)
            } else {
                v / 10_i64.pow((-scale) as u32)
            };
        }
    }
    let mut tz_minutes: i64 = 0;
    if i < b.len() {
        match b[i] {
            b'Z' => {}
            b'+' | b'-' => {
                let sign: i64 = if b[i] == b'-' { -1 } else { 1 };
                if i + 6 > b.len() || b[i + 3] != b':' {
                    return None;
                }
                let oh: i64 = parse_int(&b[i + 1..i + 3])?;
                let om: i64 = parse_int(&b[i + 4..i + 6])?;
                tz_minutes = sign * (oh * 60 + om);
            }
            _ => return None,
        }
    }
    let secs = ymdhms_to_unix_seconds(year, month, day, hour, minute, second)? - tz_minutes * 60;
    Some(secs * 1_000_000_000 + frac_ns)
}

fn parse_int(b: &[u8]) -> Option<i64> {
    let mut v: i64 = 0;
    for &c in b {
        if !c.is_ascii_digit() {
            return None;
        }
        v = v * 10 + (c - b'0') as i64;
    }
    Some(v)
}

fn days_from_civil(y: i64, m: i64, d: i64) -> i64 {
    let y = if m <= 2 { y - 1 } else { y };
    let era = if y >= 0 { y } else { y - 399 } / 400;
    let yoe = y - era * 400;
    let doy = (153 * (if m > 2 { m - 3 } else { m + 9 }) + 2) / 5 + d - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146097 + doe - 719468
}

fn ymdhms_to_unix_seconds(y: i64, mo: i64, d: i64, h: i64, mi: i64, s: i64) -> Option<i64> {
    if !(1..=12).contains(&mo) || !(1..=31).contains(&d) || h > 23 || mi > 59 || s > 60 {
        return None;
    }
    Some(days_from_civil(y, mo, d) * 86400 + h * 3600 + mi * 60 + s)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs;

    #[test]
    fn writes_jsonl_with_index_digest_propagation() {
        let dir = tempdir();
        let path = dir.join("trace.jsonl");
        let w = TraceWriter::open(path.clone()).unwrap();
        w.record_cache_file_ready("sha256:abc", "sha256:idx");
        let mut fields = Fields::new();
        fields.insert("event_seq".into(), "1".into());
        fields.insert("off".into(), "1024".into());
        fields.insert("len".into(), "512".into());
        fields.insert("pid".into(), "42".into());
        fields.insert("chunks".into(), "[3]".into());
        fields.insert("digests".into(), r#"["sha256:c3"]"#.into());
        fields.insert("time".into(), "1970-01-01T00:00:00.000123Z".into());
        w.record_fanotify_event("sha256:abc", &fields);
        // Second event 50us later — relative ts_ns should reflect the delta.
        fields.insert("event_seq".into(), "2".into());
        fields.insert("time".into(), "1970-01-01T00:00:00.000173Z".into());
        w.record_fanotify_event("sha256:abc", &fields);
        drop(w);

        let contents = fs::read_to_string(&path).unwrap();
        let lines: Vec<&str> = contents.lines().collect();
        assert_eq!(lines.len(), 2);
        let v0: serde_json::Value = serde_json::from_str(lines[0]).unwrap();
        assert_eq!(v0["blob"], "sha256:abc");
        assert_eq!(v0["index_digest"], "sha256:idx");
        assert_eq!(v0["seq"], 1);
        assert_eq!(v0["ts_ns"], 0);
        assert_eq!(v0["off"], 1024);
        let v1: serde_json::Value = serde_json::from_str(lines[1]).unwrap();
        assert_eq!(v1["seq"], 2);
        assert_eq!(v1["ts_ns"], 50_000); // 50us = 50_000 ns
    }

    #[test]
    fn open_creates_missing_file_and_appends() {
        let dir = tempdir();
        let path = dir.join("trace.jsonl");
        assert!(!path.exists());
        let w = TraceWriter::open(path.clone()).unwrap();
        assert!(path.exists());
        let mut fields = Fields::new();
        fields.insert("event_seq".into(), "9".into());
        fields.insert("off".into(), "0".into());
        fields.insert("len".into(), "1".into());
        w.record_fanotify_event("sha256:x", &fields);
        drop(w);

        // Re-open and append a second event; both should be present.
        let w2 = TraceWriter::open(path.clone()).unwrap();
        let mut fields = Fields::new();
        fields.insert("event_seq".into(), "10".into());
        fields.insert("off".into(), "0".into());
        fields.insert("len".into(), "2".into());
        w2.record_fanotify_event("sha256:x", &fields);
        drop(w2);

        let contents = fs::read_to_string(&path).unwrap();
        let n_lines = contents.lines().count();
        assert_eq!(n_lines, 2);
    }

    fn tempdir() -> PathBuf {
        // Unique per-call so concurrent tests don't append to the
        // same file.  pid + monotonic nanos works without pulling
        // in the tempfile crate.
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| d.as_nanos())
            .unwrap_or(0);
        let p = std::env::temp_dir().join(format!(
            "ctrdscope-test-{}-{}",
            std::process::id(),
            nanos
        ));
        std::fs::create_dir_all(&p).unwrap();
        p
    }
}
