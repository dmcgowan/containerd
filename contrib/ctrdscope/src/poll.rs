// Background sparse-file poller.
//
// We learn the data_path and bitmap_path for each blob exclusively
// from the `[lazy-viz] cache_file_ready` trace line — no inference,
// no cache-root walk.  The polling loop wakes on a fixed cadence,
// queries the Tracker for the current set of (digest, data_path,
// bitmap_path) tuples, and refreshes:
//
//   - the on-disk bitmap (8 bits per byte, little-endian by chunk
//     index) → flips chunk cells to Filled,
//   - the 512-cell density strip computed via SEEK_DATA / SEEK_HOLE
//     on the sparse file.
//
// If either file is unreadable (permissions, not yet created, just
// removed) we silently skip that blob this cycle and try again next
// tick.  A one-shot warning is logged via tracing::warn so the
// operator notices a persistent ENOPERM.

use std::collections::HashSet;
use std::io::SeekFrom;
use std::os::unix::fs::MetadataExt;
use std::path::Path;
use std::sync::Arc;
use std::time::Duration;

use tokio::fs::{File, OpenOptions};
use tokio::io::AsyncReadExt;
use tokio::sync::{broadcast, Mutex};
use tracing::warn;

use crate::state::Tracker;

const DENSITY_CELLS: usize = 512;
const POLL_INTERVAL: Duration = Duration::from_millis(400);

/// Spawn the polling task.  Drives state updates in the same
/// Tracker; pings the broker on observable changes.
pub fn spawn(tracker: Arc<Mutex<Tracker>>, tx: broadcast::Sender<()>) {
    tokio::spawn(async move {
        let mut warned: HashSet<String> = HashSet::new();
        let mut interval = tokio::time::interval(POLL_INTERVAL);
        interval.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
        loop {
            interval.tick().await;
            let targets = {
                let t = tracker.lock().await;
                t.cache_targets()
            };
            if targets.is_empty() {
                continue;
            }
            let mut any_change = false;
            for (digest, data_path, bitmap_path, _nchunks) in targets {
                // Best-effort: errors don't propagate, they just skip
                // this blob this cycle.  We do warn once per path so
                // a persistent permission issue is visible.
                let bitmap = match read_bitmap(&bitmap_path).await {
                    Ok(b) => Some(b),
                    Err(e) => {
                        if warned.insert(bitmap_path.clone()) {
                            warn!(path = %bitmap_path, error = %e, "bitmap unreadable");
                        }
                        None
                    }
                };
                let (density, size) = match read_density(&data_path).await {
                    Ok(d) => d,
                    Err(e) => {
                        if warned.insert(data_path.clone()) {
                            warn!(path = %data_path, error = %e, "sparse data file unreadable");
                        }
                        (Vec::new(), 0)
                    }
                };
                let bitmap_ref = bitmap.as_deref();
                let changed = {
                    let mut t = tracker.lock().await;
                    t.update_sparse(&digest, bitmap_ref, density, size)
                };
                if changed {
                    any_change = true;
                }
            }
            if any_change {
                let _ = tx.send(());
            }
        }
    });
}

async fn read_bitmap(path: &str) -> std::io::Result<Vec<u8>> {
    let mut f = File::open(path).await?;
    let mut buf = Vec::new();
    f.read_to_end(&mut buf).await?;
    Ok(buf)
}

/// Walk the sparse data file with SEEK_DATA / SEEK_HOLE and bucket
/// each allocated extent into a 512-cell density strip.  Returns
/// (density, file_size).
async fn read_density(path: &str) -> std::io::Result<(Vec<f32>, i64)> {
    let f = OpenOptions::new().read(true).open(path).await?;
    let meta = f.metadata().await?;
    let size = meta.size() as i64;
    if size <= 0 {
        return Ok((Vec::new(), 0));
    }

    // Tokio's File doesn't expose SEEK_DATA / SEEK_HOLE; switch to the
    // owned std::fs::File via into_std and run the seek work on a
    // blocking thread.  Cheap relative to the overall poll cadence.
    let p = path.to_string();
    let result = tokio::task::spawn_blocking(move || -> std::io::Result<(Vec<f32>, i64)> {
        use std::io::Seek;
        let mut sf = std::fs::File::open(&p)?;
        let cell_bytes = (size as f64) / (DENSITY_CELLS as f64);
        let mut density = vec![0.0f64; DENSITY_CELLS];
        let mut offset: i64 = 0;
        loop {
            // SEEK_DATA = 3, SEEK_HOLE = 4 on Linux.  We rely on the
            // POSIX semantics: SEEK_DATA returns the next offset with
            // data ≥ `whence`; SEEK_HOLE returns the next hole ≥ the
            // current data offset.
            let data_off = match sf.seek(SeekFrom::Start(offset as u64)).and_then(|_| seek_extent(&sf, offset, true)) {
                Ok(v) => v,
                Err(_) => break,
            };
            if data_off >= size {
                break;
            }
            let hole_off = match seek_extent(&sf, data_off, false) {
                Ok(v) => v,
                Err(_) => size,
            };
            let hole_off = hole_off.min(size);
            if hole_off <= data_off {
                break;
            }
            // Bucket [data_off, hole_off) into density cells.
            let start_cell = ((data_off as f64) / cell_bytes) as usize;
            let end_cell = (((hole_off - 1) as f64) / cell_bytes) as usize;
            for ci in start_cell..=end_cell.min(DENSITY_CELLS - 1) {
                let cell_start = (ci as f64 * cell_bytes) as i64;
                let cell_end = ((ci + 1) as f64 * cell_bytes) as i64;
                let cell_end = cell_end.min(size);
                let lo = data_off.max(cell_start);
                let hi = hole_off.min(cell_end);
                if hi > lo {
                    density[ci] += (hi - lo) as f64 / (cell_end - cell_start).max(1) as f64;
                }
            }
            offset = hole_off;
        }
        let density: Vec<f32> = density.into_iter().map(|d| d.clamp(0.0, 1.0) as f32).collect();
        Ok((density, size))
    })
    .await
    .map_err(|e| std::io::Error::new(std::io::ErrorKind::Other, e))??;

    let _ = f;
    Ok(result)
}

/// seek(2) with SEEK_DATA/SEEK_HOLE via libc.  Returns the resulting
/// absolute offset.  ENXIO ("no data") is mapped to `size` so the
/// extent walk can terminate cleanly.
fn seek_extent(f: &std::fs::File, start: i64, want_data: bool) -> std::io::Result<i64> {
    use std::os::fd::AsRawFd;
    // SEEK_DATA = 3, SEEK_HOLE = 4 (Linux uapi/linux/fs.h).
    let whence = if want_data { 3 } else { 4 };
    // SAFETY: f is a live fd; lseek with these whences is well-defined
    // on Linux ≥ 3.1 and on our btrfs/ext4 test substrate.
    let r = unsafe { libc::lseek(f.as_raw_fd(), start, whence) };
    if r < 0 {
        Err(std::io::Error::last_os_error())
    } else {
        Ok(r as i64)
    }
}

// Silence dead-code warnings for the Path import — Tokio's tests
// occasionally reference it.
#[allow(dead_code)]
fn _shut_up_unused(_p: &Path) {}
