# ctrdscope

A live event inspector for containerd. Tails the daemon's text log,
parses structured `[lazy-viz]` fanotify / chunk / supervisor event lines,
and serves a browser UI that shows what is happening in (close to) real
time.

`ctrdscope` is the successor to the in-tree Go `lazy-viz` binary; it
shares the wire schema (the same log lines from `plugins/mount/block`)
but is a separate contrib written in Rust and consumes the log file
*only* — no cache-state polling, no privileged file access, no
dependency on containerd's plugin or RPC graph.

## Why a separate contrib

- It is purely a debug/observability tool. Keeping it out of the main
  containerd binary avoids dragging an HTTP server, SSE broker, and an
  embedded UI into every install.
- A separate language and crate prove that the daemon's log lines are
  the canonical observability surface — anything we can read off the
  log file is fair game for downstream tooling, including out-of-tree
  consumers.
- The same parser/UI substrate is intended to grow to cover containerd
  trace logs (OpenTelemetry / structured event surfaces beyond the
  block-mount handler), which is best done in a dedicated repo over
  time.

## Build

```
cargo build --release --manifest-path contrib/ctrdscope/Cargo.toml
```

The testenv script picks up the resulting binary at
`contrib/ctrdscope/target/release/ctrdscope` and replaces the previous
`bin/lazy-viz` launch.

## Run

```
ctrdscope --log /path/to/containerd.log [--port 7979] [--port-file PATH]
```

- `--log`     containerd log file to tail. Must be readable by the user
              running `ctrdscope`. The file may not exist yet at start;
              the tail loop waits until it appears.
- `--port`    HTTP listen port. `0` selects a free one. Default: 7979.
- `--port-file` Path to write the chosen port to (used by the testenv
              launcher so the parent shell can print the URL).

## Event surface

`ctrdscope` consumes the following structured lines (logfmt-shaped,
emitted by `plugins/mount/block/supervisor_linux.go` and
`core/content/index/local/lazy.go`):

| message                          | purpose                                          |
|----------------------------------|--------------------------------------------------|
| `[lazy-viz] blob_attach`         | new blob attached; carries `num_chunks`          |
| `[lazy-viz] chunk_fetch_start`   | foreground or background chunk fill starting     |
| `[lazy-viz] fanotify_fill_request` | kernel demanded chunks; carries digests + range |
| `[lazy-viz] fanotify_fill_done`  | demand satisfied                                 |
| `[lazy-viz] fanotify_fill_failed`| demand denied (EnsureRange error)                |
| `[lazy-viz] fanotify_supervisor_start` | supervisor installed                       |
| `[lazy-viz] fanotify_promote`    | supervisor torn down — image fully resident      |

The wire schema is documented inline in
`plugins/mount/block/supervisor_linux.go::handleEvent` — that is the
authoritative source. `ctrdscope` is permissive: unknown fields are
ignored, missing fields default to zero / empty.

## Future direction

The parser is currently keyed on `[lazy-viz]` message prefixes. A small
generalisation — drop the prefix gate, allow any structured logrus line
to flow through a typed router — would let `ctrdscope` surface arbitrary
containerd subsystem events (snapshotter, sandbox, runtime). That is
left for follow-up work.
