# BlockFill

BlockFill is the protocol containerd uses to let another process read a file
that containerd fills lazily, such as the EROFS image of a lazily pulled
layer. The reader opens the file directly and asks containerd, over a unix
socket next to the file, for the ranges it needs before reading them.

The protocol has one socket per file, one message format, and no handshake.
The Go implementation is `github.com/containerd/containerd/v2/pkg/blockfill`.

## Files and mounts

A lazily filled file at `<path>` has its BlockFill socket at:

```
<path>.blockfill
```

The socket exists while the file is incomplete and is removed once the whole
file is filled. A file with no socket next to it is complete.

Mounts mark a lazily filled source with the option `X-containerd.blockfill`.
The EROFS snapshotter emits it on `block` mounts of lazily pulled layers:

```
Type:    block
Source:  /var/lib/containerd/io.containerd.cache.v1.local/blobs/<hex>/data
Options: ro, target=erofs, blockid=sha256:<hex>, fill=sparse, X-containerd.blockfill
```

The socket of that mount is `.../blobs/<hex>/data.blockfill`. The option
carries no value; the socket is always derived from the mount source.
`X-containerd.*` options are never passed to `mount(2)`, so a consumer that
does not understand the option cannot mount the incomplete file by accident.

## Wire format

The socket is a unix stream socket. Every message in both directions is 16
bytes:

| Bytes | Field | Encoding |
|---|---|---|
| 0–7 | offset | uint64, little-endian |
| 8–15 | length | uint64, little-endian |

A message names the byte range `[offset, offset+length)` of the file.

| Direction | When | Meaning |
|---|---|---|
| server → client | immediately after connect | One message per range already filled. |
| client → server | any time | Fill this range. Ranges past the end of the file are clipped to it. A client may send any number of requests without waiting for replies. |
| server → client | once a requested range is filled | The requested range is filled. |
| server → client | whenever any range is filled | That range is filled, whichever client asked for it. The server fills whole chunks, so these ranges are usually larger than a request. |
| server → client | once the whole file is filled | `offset = 0`, `length = size of the file`. The server has already removed the socket; it closes the connection after this message. |

There are no request IDs, priorities, cancellations or error messages. A
client tracks the set of ranges it has been told are filled; a request is
done when that set covers it. Replies may arrive in any order, and the same
range may be reported more than once. A filled range never becomes unfilled.

A client learns the size of the file from the file itself: the file is
created at its full size, with holes where it is not yet filled.

## Connecting to long socket paths

A `sockaddr_un` holds at most 108 bytes on Linux and 104 on macOS, including
the terminating NUL. Socket paths under containerd's state directories are
often longer. Clients and servers reach such a socket through a short path
that names its directory:

- **Linux.** Open the directory with `O_PATH | O_DIRECTORY | O_CLOEXEC` and
  use `/proc/self/fd/<fd>/<name>.blockfill` as the socket address, for both
  `connect` and `bind`. Close the descriptor afterwards. This creates no
  files.

  ```go
  fd, _ := unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
  defer unix.Close(fd)
  conn, err := net.Dial("unix", fmt.Sprintf("/proc/self/fd/%d/%s", fd, name))
  ```

- **macOS and other platforms.** Create a symbolic link to the directory in a
  new temporary directory, use `<tmp>/<link>/<name>.blockfill` as the
  address, and remove the temporary directory afterwards. The kernel follows
  symbolic links in the directory part of a socket address.
- **Windows.** The Go package uses the same symbolic-link approach, which
  needs the privilege to create symbolic links.

Use the socket path directly when it fits.

## When the file is complete

A client treats the file as complete, and from then on reads it directly
without the socket, when either:

- the socket does not exist (`stat` of `<path>.blockfill` fails with
  `ENOENT`), checked before connecting and before every reconnect; or
- the server reports a range starting at 0 whose length is at least the size
  of the file.

Both signals are reliable because the server keeps these rules:

- The socket is created before any mount names the file, and stays in place
  until the file is complete.
- The socket path never disappears while the file is incomplete. A server
  replacing an old socket, for example after a restart, binds under a
  temporary name in the same directory and renames it over the old one.
- Before removing the socket, the server makes the file's contents durable
  (`fsync`), so a crash after the removal cannot leave a client reading an
  incomplete file.
- Stopping the server, as when containerd exits, leaves the socket in place.

## Failures

| What the client sees | Meaning | What the client does |
|---|---|---|
| `connect` fails with `ECONNREFUSED`, or any error other than a missing socket | The socket exists but no server is listening: containerd is stopped or restarting. | Wait and reconnect. The Go client retries after 10 ms, doubling up to 1 s. |
| The connection ends before the complete message | The server stopped. | Reconnect, then send again every range it is still waiting for. Requests are idempotent. |
| No reply for a requested range | The fill failed (for example, the registry is unreachable), or is still in progress. | Keep waiting. The server retries a failed fill (after 1 s, doubling up to 5 s) for as long as the requesting client stays connected. |

Reads of ranges already filled keep working throughout, because they go to
the file directly. Reads of unfilled ranges wait; they never return the zeros
of a hole. A client that cannot wait indefinitely bounds the wait with its
own deadline and fails the read.

A client that exits leaves nothing behind; the server forgets a connection
when it closes.

After a containerd restart, containerd serves the socket of every incomplete
file again. Fills resume once the file's registry provider is registered
again, which happens when the image is pulled.

## Permissions

Connecting requires write permission on the socket, and reading requires
read permission on the file. containerd creates the socket with the mode its
umask allows.

## Go package

```go
import "github.com/containerd/containerd/v2/pkg/blockfill"

// Mounts.
const Option = "X-containerd.blockfill"
const SocketSuffix = ".blockfill"
func Enabled(options []string) bool
func SocketPath(path string) string

// Client.
func Open(ctx context.Context, path string) (*Source, error)
func (*Source) ReadAt(p []byte, off int64) (int, error) // waits for unfilled ranges
func (*Source) Ensure(ctx context.Context, off, length int64) error
func (*Source) Filled(off, length int64) bool
func (*Source) Complete() bool
func (*Source) Size() int64
func (*Source) File() *os.File
func (*Source) Close() error

// Server.
type FillFunc func(ctx context.Context, off, length int64) error
func NewServer(size int64, fill FillFunc) *Server
func (*Server) Filled(off, length int64) // record a filled range and tell every client
func (*Server) Serve(path string) error   // serve the socket of the file at path
func (*Server) Complete() error           // remove the socket, send the complete message, close
func (*Server) Close() error              // stop serving, keep the socket
```

`Open` does not wait for the server; `ReadAt` and `Ensure` do. `ReadAt` uses
the context passed to `Open`.

## In containerd

- The sparse cache (`core/content/index/cache`) serves the socket of each
  incomplete blob, `<cache>/blobs/<hex>/data.blockfill`, and reports every
  chunk it writes to connected clients.
- The lazy pull creates the cache entry, and with it the socket, before the
  layer is unpacked.
- When containerd starts, the cache serves again the socket of each blob
  that is still incomplete.
- `background_fill` in the cache plugin's configuration (on by default)
  fills the rest of a blob in the background once a client connects:

  ```toml
  [plugins."io.containerd.cache.v1.local"]
    background_fill = true
  ```

- The spec builder reads users and groups from lazily pulled images through
  BlockFill. Shims that claim `block` mounts read the layers through it.
