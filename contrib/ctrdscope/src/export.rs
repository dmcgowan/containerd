// One-shot trace export: read a containerd log file to EOF and emit a
// JSONL "load-order trace" — one record per `[lazy-viz]
// fanotify_fill_request` line.  This is the canonical input for
// downstream image-optimization tooling (e.g. `ctr images optimize`),
// which collocates hot byte ranges into the same chunk on rebuild.
//
// Schema (one JSON object per line):
//
//   {
//     "blob":        "sha256:..."   // image layer digest (= block_id)
//     "index_digest":"sha256:..."   // chunk-index payload digest (if known)
//     "seq":         42             // monotonic event_seq per supervisor
//     "ts_ns":       1234567890,    // first-event-relative ns; 0 for the
//                                   // first event of each blob
//     "off":         12345678,      // uncompressed byte offset
//     "len":         4096,          // uncompressed byte length
//     "pid":         12345,         // requesting process pid (if known)
//     "chunks":      [3,4],         // chunk indices in this event
//     "digests":     ["sha256:..."],// chunk content digests, parallel
//   }
//
// One blob's events are emitted in event_seq order.  Across blobs the
// emission order is insertion (= first-seen) order, which is what the
// optimizer wants when handling a multi-layer image.
//
// `cache_file_ready` lines are folded into the per-blob index_digest
// memo so every emitted event carries the index_digest if the daemon
// logged one — even when the event line itself doesn't include it.

use std::collections::HashMap;
use std::path::Path;

use serde::Serialize;
use tokio::fs::File;
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

use crate::log_parser::parse_logfmt;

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

/// Run the export.  `out_path` may be "-" for stdout.  When `blob`
/// is Some, only events for that blob are emitted; the filter accepts
/// either the full digest ("sha256:abc...") or a leading hex prefix.
pub async fn run(log_path: &Path, out_path: &Path, blob_filter: Option<&str>) -> anyhow::Result<()> {
    let f = File::open(log_path).await?;
    let mut reader = BufReader::new(f);

    let mut out: Box<dyn tokio::io::AsyncWrite + Unpin + Send> = if out_path.as_os_str() == "-" {
        Box::new(tokio::io::stdout())
    } else {
        Box::new(File::create(out_path).await?)
    };

    // Per-blob index_digest memo + first-event timestamp for relative
    // ts_ns conversion.  We accept event_seq as the monotonic key —
    // ts_ns is supplemental.  The containerd log carries a `time=...`
    // RFC3339 timestamp on every line; we parse it best-effort to
    // produce `ts_ns` relative to each blob's first event.
    let mut index_digest_by_blob: HashMap<String, String> = HashMap::new();
    let mut first_ts_ns_by_blob: HashMap<String, i64> = HashMap::new();

    let mut buf = String::new();
    let mut count: u64 = 0;
    loop {
        buf.clear();
        let n = reader.read_line(&mut buf).await?;
        if n == 0 {
            break;
        }
        let line = buf.trim_end_matches(['\r', '\n']);
        if !line.contains("[lazy-viz]") {
            continue;
        }
        let fields = parse_logfmt(line);
        let msg = fields.get("msg").map(|s| s.as_str()).unwrap_or("");
        let blob = fields.get("blob").cloned().unwrap_or_default();
        if blob.is_empty() {
            continue;
        }
        if let Some(filter) = blob_filter {
            if !matches_filter(&blob, filter) {
                continue;
            }
        }

        // cache_file_ready memoises the index_digest for the blob;
        // we attach it to every subsequent event from that blob.
        if msg.contains("cache_file_ready") {
            if let Some(idx) = fields.get("index_digest") {
                if !idx.is_empty() {
                    index_digest_by_blob.insert(blob.clone(), idx.clone());
                }
            }
            continue;
        }

        if !msg.contains("fanotify_fill_request") {
            continue;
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
        let abs_ts_ns = fields
            .get("time")
            .and_then(|s| parse_rfc3339_ns(s))
            .unwrap_or(0);
        let ts_ns = if abs_ts_ns == 0 {
            0
        } else {
            let entry = first_ts_ns_by_blob.entry(blob.clone()).or_insert(abs_ts_ns);
            abs_ts_ns - *entry
        };

        let idx = index_digest_by_blob.get(&blob).cloned().unwrap_or_default();
        let rec = TraceRecord {
            blob: &blob,
            index_digest: &idx,
            seq,
            ts_ns,
            off,
            len,
            pid,
            chunks,
            digests,
        };
        let mut line = serde_json::to_string(&rec)?;
        line.push('\n');
        out.write_all(line.as_bytes()).await?;
        count += 1;
    }
    out.flush().await?;
    tracing::info!(events = count, "trace export complete");
    Ok(())
}

fn matches_filter(blob: &str, filter: &str) -> bool {
    if filter == blob {
        return true;
    }
    // Allow a leading hex substring of the digest body.
    let body = blob.split_once(':').map(|(_, b)| b).unwrap_or(blob);
    let filter_body = filter.split_once(':').map(|(_, b)| b).unwrap_or(filter);
    body.starts_with(filter_body)
}

/// Lightweight RFC3339 → unix-ns parser.  We only need monotonic
/// relative ordering, so we skip timezone offsets beyond what
/// chrono-free arithmetic gives us cleanly.  Returns 0 on parse error
/// so the caller falls back to a zero-anchored ts_ns.
fn parse_rfc3339_ns(s: &str) -> Option<i64> {
    // Expected shape: 2026-06-22T17:00:00.123456789-07:00 (containerd
    // logrus default).  We parse Y, M, D, h, m, s, frac, tz offset.
    // No allocations on the hot path.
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
    // Timezone offset.
    let mut tz_minutes: i64 = 0;
    if i < b.len() {
        match b[i] {
            b'Z' => { /* zero offset */ }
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
    // Convert to days-since-epoch via a 1970-anchored civil-from-ymd
    // routine (Howard Hinnant's algorithm).
    let secs = ymdhms_to_unix_seconds(year, month, day, hour, minute, second)?
        - tz_minutes * 60;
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

// Days from civil (proleptic Gregorian) — Howard Hinnant's days_from_civil.
fn days_from_civil(y: i64, m: i64, d: i64) -> i64 {
    let y = if m <= 2 { y - 1 } else { y };
    let era = if y >= 0 { y } else { y - 399 } / 400;
    let yoe = (y - era * 400) as i64; // [0, 399]
    let doy = (153 * (if m > 2 { m - 3 } else { m + 9 }) + 2) / 5 + d - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146097 + doe - 719468
}

fn ymdhms_to_unix_seconds(y: i64, mo: i64, d: i64, h: i64, mi: i64, s: i64) -> Option<i64> {
    if mo < 1 || mo > 12 || d < 1 || d > 31 || h > 23 || mi > 59 || s > 60 {
        return None;
    }
    Some(days_from_civil(y, mo, d) * 86400 + h * 3600 + mi * 60 + s)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn rfc3339_parses_with_tz() {
        // 2026-06-22T17:00:00-07:00 == 2026-06-23T00:00:00Z
        // unix_seconds(2026-06-23T00:00:00Z) = 1_782_172_800.
        let ts = parse_rfc3339_ns("2026-06-22T17:00:00-07:00").unwrap();
        assert_eq!(ts, 1_782_172_800_000_000_000);
        // Z form must equal the same instant when expressed as UTC.
        let z = parse_rfc3339_ns("2026-06-23T00:00:00Z").unwrap();
        assert_eq!(z, ts);
        // 1970 epoch + Z must be exactly zero.
        let e = parse_rfc3339_ns("1970-01-01T00:00:00Z").unwrap();
        assert_eq!(e, 0);
    }

    #[test]
    fn rfc3339_parses_with_frac() {
        let ts = parse_rfc3339_ns("1970-01-01T00:00:00.123456789Z").unwrap();
        assert_eq!(ts, 123_456_789);
    }

    #[test]
    fn rfc3339_rejects_garbage() {
        assert!(parse_rfc3339_ns("hello").is_none());
        assert!(parse_rfc3339_ns("").is_none());
        assert!(parse_rfc3339_ns("2026/06/22").is_none());
    }

    #[test]
    fn filter_matches_full_and_prefix() {
        assert!(matches_filter("sha256:abc123", "sha256:abc123"));
        assert!(matches_filter("sha256:abc123def", "abc1"));
        assert!(matches_filter("sha256:abc123def", "sha256:abc1"));
        assert!(!matches_filter("sha256:abc123", "xyz"));
    }
}
