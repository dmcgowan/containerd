// ctrdscope — live event inspector for containerd logs.
//
// Two modes:
//
//   ctrdscope [--log FILE]                  default (live)
//       Tails the log, serves the browser UI + SSE event stream.
//
//   ctrdscope export --log FILE --out OUT [--blob DIGEST]
//       One-shot.  Reads the log to EOF, emits a JSONL "load-order
//       trace" — one record per fanotify_fill_request line — suitable
//       for consumption by `ctr images optimize` to collocate hot
//       regions in the same chunk on a rebuild.  See README for the
//       schema.
//
// All event parsing lives in src/log_parser.rs and is shared between
// the live UI's tracker and the export subcommand.

mod log_parser;
mod state;
mod server;
mod poll;
mod export;
mod trace_writer;

use std::net::{IpAddr, SocketAddr};
use std::path::PathBuf;
use std::sync::Arc;
use std::time::Duration;

use clap::{Parser, Subcommand};
use tokio::sync::Mutex;
use tracing::info;

#[derive(Parser, Debug)]
#[command(
    name = "ctrdscope",
    about = "Live event inspector for containerd logs",
    long_about = "Tails a containerd text log file and serves a browser UI \
    showing live block-mount / lazy-pull events.  An `export` subcommand \
    consumes the log once and emits a JSONL load-order trace for use by \
    image-optimization tooling."
)]
struct Cli {
    /// Path to the containerd log file to tail (live mode) or to
    /// scan once (export mode).  Required for both modes.
    #[arg(long, global = true)]
    log: Option<PathBuf>,

    /// HTTP listen port (live mode). 0 picks a free one.
    #[arg(long, default_value_t = 7979)]
    port: u16,

    /// Optional path to write the chosen listen port to (one line, integer + newline).
    #[arg(long)]
    port_file: Option<PathBuf>,

    /// Bind address (default: 0.0.0.0).
    #[arg(long, default_value = "0.0.0.0")]
    bind: IpAddr,

    /// Where to write the live JSONL load-order trace.  Defaults to
    /// "<log>.trace.jsonl" alongside the input log file — meaning a
    /// fresh ctrdscope launch always starts producing a trace
    /// without any extra setup.  Use --no-trace to disable.
    #[arg(long)]
    trace_out: Option<PathBuf>,

    /// Disable the live trace writer.  Default is on with the
    /// auto-derived path described under --trace-out.
    #[arg(long, default_value_t = false)]
    no_trace: bool,

    #[command(subcommand)]
    cmd: Option<Cmd>,
}

#[derive(Subcommand, Debug)]
enum Cmd {
    /// Consume the log once and emit a JSONL load-order trace.
    Export {
        /// Output JSONL path. Use "-" for stdout.
        #[arg(long)]
        out: PathBuf,

        /// Optional blob filter — when set, only fanotify events for
        /// this blob digest are emitted.  Accepts the full
        /// "sha256:..." form or a leading hex substring.
        #[arg(long)]
        blob: Option<String>,
    },
}

#[tokio::main]
async fn main() -> anyhow::Result<()> {
    tracing_subscriber::fmt()
        .with_env_filter(
            tracing_subscriber::EnvFilter::try_from_default_env()
                .unwrap_or_else(|_| tracing_subscriber::EnvFilter::new("info,ctrdscope=info")),
        )
        .compact()
        .init();

    let cli = Cli::parse();
    let log = cli.log.clone().ok_or_else(|| anyhow::anyhow!("--log is required"))?;

    match cli.cmd {
        Some(Cmd::Export { out, blob }) => export::run(&log, &out, blob.as_deref()).await,
        None => live(cli, log).await,
    }
}

async fn live(args: Cli, log_path: PathBuf) -> anyhow::Result<()> {
    let tracker = Arc::new(Mutex::new(state::Tracker::new()));
    let (tx, _rx) = tokio::sync::broadcast::channel::<()>(64);

    // Open the live trace writer (unless --no-trace).  Default
    // path: "<log>.trace.jsonl" — picked so a user that just runs
    // `ctrdscope --log foo.log` immediately gets a usable trace
    // file without any extra flags.
    let trace_writer: Option<Arc<trace_writer::TraceWriter>> = if args.no_trace {
        None
    } else {
        let path = args
            .trace_out
            .clone()
            .unwrap_or_else(|| default_trace_path(&log_path));
        match trace_writer::TraceWriter::open(path.clone()) {
            Ok(w) => {
                let arc = Arc::new(w);
                let total = arc.total_events();
                info!(path = %arc.path().display(), bytes_so_far = total, "trace_writer opened");
                println!("ctrdscope: writing live trace to {}", arc.path().display());
                // Publish path for the UI status bar.
                tracker.lock().await.set_trace_path(&path.to_string_lossy());
                Some(arc)
            }
            Err(e) => {
                tracing::warn!(path = %path.display(), error = %e, "trace_writer disabled");
                None
            }
        }
    };

    let tracker_for_tail = tracker.clone();
    let tx_for_tail = tx.clone();
    let log_clone = log_path.clone();
    let writer_for_tail = trace_writer.clone();
    tokio::spawn(async move {
        if let Err(e) = log_parser::tail_loop(
            log_clone,
            tracker_for_tail,
            tx_for_tail,
            writer_for_tail,
        )
        .await
        {
            tracing::error!(error = %e, "log tail loop exited");
        }
    });

    // Push a periodic refresh of the writer's total-events counter
    // into the tracker so the UI status bar updates without
    // requiring a separate API endpoint.
    if let Some(w) = trace_writer.clone() {
        let tracker_for_meta = tracker.clone();
        let tx_for_meta = tx.clone();
        tokio::spawn(async move {
            let mut last: u64 = u64::MAX;
            let mut interval = tokio::time::interval(Duration::from_millis(500));
            interval.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
            loop {
                interval.tick().await;
                let n = w.total_events();
                if n != last {
                    tracker_for_meta.lock().await.set_trace_events(n);
                    last = n;
                    let _ = tx_for_meta.send(());
                }
            }
        });
    }

    poll::spawn(tracker.clone(), tx.clone());

    let addr = SocketAddr::new(args.bind, args.port);
    let listener = tokio::net::TcpListener::bind(addr).await?;
    let bound = listener.local_addr()?;
    info!(addr = %bound, "ctrdscope listening");
    println!("ctrdscope: listening on http://{}:{}", bound.ip(), bound.port());

    if let Some(p) = &args.port_file {
        tokio::fs::write(p, format!("{}\n", bound.port())).await?;
    }

    let app = server::router(tracker.clone(), tx.clone());

    let tx_for_tick = tx.clone();
    tokio::spawn(async move {
        let mut interval = tokio::time::interval(Duration::from_secs(2));
        interval.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
        loop {
            interval.tick().await;
            let _ = tx_for_tick.send(());
        }
    });

    axum::serve(listener, app)
        .with_graceful_shutdown(shutdown_signal())
        .await?;
    Ok(())
}

/// Auto-derive the default trace output path from the input log
/// path: append ".trace.jsonl" so a user that runs
/// `ctrdscope --log /var/lib/containerd/.dev/logs/containerd.log`
/// gets `/var/lib/.../containerd.log.trace.jsonl` next to the log
/// without lifting a finger.
fn default_trace_path(log_path: &PathBuf) -> PathBuf {
    let mut p = log_path.clone();
    let new_name = match p.file_name() {
        Some(name) => {
            let mut s = name.to_os_string();
            s.push(".trace.jsonl");
            s
        }
        None => "ctrdscope.trace.jsonl".into(),
    };
    p.set_file_name(new_name);
    p
}

async fn shutdown_signal() {
    let ctrl_c = async {
        let _ = tokio::signal::ctrl_c().await;
    };
    #[cfg(unix)]
    let terminate = async {
        use tokio::signal::unix::{signal, SignalKind};
        if let Ok(mut s) = signal(SignalKind::terminate()) {
            s.recv().await;
        }
    };
    #[cfg(not(unix))]
    let terminate = std::future::pending::<()>();
    tokio::select! { _ = ctrl_c => {}, _ = terminate => {} }
    info!("ctrdscope shutting down");
}
