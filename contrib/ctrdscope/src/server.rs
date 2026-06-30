// HTTP server: index page (embedded HTML), JSON status snapshot, SSE
// event stream.  All endpoints read from the shared Tracker under a
// tokio Mutex; the broker channel pings clients whenever the log
// parser observed a state change.

use std::convert::Infallible;
use std::sync::Arc;
use std::time::Duration;

use axum::{
    extract::{Path, State},
    http::{header, StatusCode},
    response::{sse::Event, sse::KeepAlive, IntoResponse, Sse},
    routing::{delete, get},
    Json, Router,
};
use futures_util::stream::{self, Stream, StreamExt};
use tokio::sync::{broadcast, Mutex};
use tokio_stream::wrappers::BroadcastStream;

use crate::state::{Snapshot, Tracker};

/// HTML/CSS/JS shipped as a single embedded file.  Lives in the same
/// directory as this source so `include_str!` finds it at build time.
const INDEX_HTML: &str = include_str!("ui.html");

#[derive(Clone)]
struct AppState {
    tracker: Arc<Mutex<Tracker>>,
    tx: broadcast::Sender<()>,
}

pub fn router(tracker: Arc<Mutex<Tracker>>, tx: broadcast::Sender<()>) -> Router {
    let state = AppState { tracker, tx };
    Router::new()
        .route("/", get(index))
        .route("/api/status", get(status))
        // DELETE /api/blobs/:digest is the back-end of the UI's
        // "×" close button.  Removing a blob from the tracker
        // erases it from the live snapshot; the bitmap/data files
        // on disk are untouched (the snapshotter still owns them).
        // Re-attaching the blob (e.g. on a new `ctr run`) re-adds
        // the row.  The digest in the URL is the full
        // "sha256:..." form (URL-encoded slashes are not used by
        // the digest grammar so no decoding is required).
        .route("/api/blobs/:digest", delete(remove_blob))
        .route("/events", get(events))
        .with_state(state)
        .layer(tower_http::cors::CorsLayer::permissive())
}

async fn index() -> impl IntoResponse {
    (
        StatusCode::OK,
        [(header::CONTENT_TYPE, "text/html; charset=utf-8")],
        INDEX_HTML,
    )
}

async fn status(State(s): State<AppState>) -> Json<Snapshot> {
    let snap = s.tracker.lock().await.snapshot();
    Json(snap)
}

async fn remove_blob(
    State(s): State<AppState>,
    Path(digest): Path<String>,
) -> impl IntoResponse {
    let existed = {
        let mut t = s.tracker.lock().await;
        t.remove(&digest)
    };
    if existed {
        let _ = s.tx.send(()); // ping connected clients
        StatusCode::NO_CONTENT
    } else {
        StatusCode::NOT_FOUND
    }
}

async fn events(
    State(s): State<AppState>,
) -> Sse<impl Stream<Item = Result<Event, Infallible>>> {
    // Initial snapshot: emit immediately so the UI doesn't wait for
    // the first log event after subscribe.
    let initial = {
        let snap = s.tracker.lock().await.snapshot();
        serde_json::to_string(&snap).unwrap_or_else(|_| "[]".to_string())
    };

    // Subsequent updates: a broadcast pulse → fresh snapshot.  We
    // tolerate Lagged errors (slow client; just drop the stale token
    // and emit the next one).
    let tracker_for_updates = s.tracker.clone();
    let rx = s.tx.subscribe();
    let updates = BroadcastStream::new(rx).then(move |_pulse_or_err| {
        let tracker = tracker_for_updates.clone();
        async move {
            let snap = tracker.lock().await.snapshot();
            let body = serde_json::to_string(&snap).unwrap_or_else(|_| "[]".to_string());
            Ok::<_, Infallible>(Event::default().data(body))
        }
    });

    let head = stream::iter(vec![Ok::<_, Infallible>(Event::default().data(initial))]);
    let combined = head.chain(updates);

    Sse::new(combined).keep_alive(
        KeepAlive::new()
            .interval(Duration::from_secs(15))
            .text("keep-alive"),
    )
}
