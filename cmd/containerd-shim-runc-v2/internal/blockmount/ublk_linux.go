//go:build linux

/*
   Copyright The containerd Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package blockmount

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"

	blockcachev1 "github.com/containerd/containerd/api/services/blockcache/v1"
	"github.com/containerd/containerd/v2/internal/ublk"
)

// ublkMount is the ublk-backed alternative to the fanotify supervisor: it
// serves every block read itself as a ublk userspace block device, rather
// than relying on the kernel's FAN_PRE_ACCESS hook on a loop-mounted
// filesystem. On a miss it ensures the requested range is filled — sending
// a Fill request over the same BlockCache ttrpc stream the fanotify path
// uses, and blocking until the daemon confirms it (exactly the daemon-side
// cache.Handle.EnsureRange the fanotify path also drives, just triggered a
// different way) — then reads the bytes from its own local handle on the
// same shared backing file the daemon fills.
//
// Selected via the "fill=sparse-ublk" mount option (see handler_linux.go's
// option parsing); an explicit opt-in alongside the default "fill=sparse"
// (fanotify-preferred) path, not a replacement for it.
type ublkMount struct {
	dev *ublk.Device
	be  *ublkBackend
}

// newUblkMount opens a local read handle on backingFile, wires it into a
// ublkBackend, and starts a ublk device backed by it. Callers are
// responsible for mounting dev.Path() and, on any error after this
// returns successfully, calling close().
func newUblkMount(ctx context.Context, backingFile, blockID string, stream blockcachev1.TTRPCBlockCache_FillClient) (*ublkMount, error) {
	be, err := newUblkBackend(ctx, blockID, backingFile, stream)
	if err != nil {
		return nil, err
	}

	size, err := be.size()
	if err != nil {
		be.close()
		return nil, fmt.Errorf("stat backing file %s: %w", backingFile, err)
	}
	if size <= 0 {
		be.close()
		return nil, fmt.Errorf("backing file %s has non-positive size %d", backingFile, size)
	}

	dev, err := ublk.New(be, uint64(size),
		ublk.WithLogicalBlockSize(4096),
		ublk.WithReadOnly(),
		// 4MiB matches the block layer's max_sectors_kb/read_ahead_kb
		// relationship at the kernel default — leaving this at ublk's
		// small default (128KiB) was found to cap the block layer's own
		// readahead well below what a comparable NBD device gets,
		// causing far more (and smaller) reads to reach this backend
		// for the same sequential access pattern. See
		// contrib/designs/lazy-erofs-dmverity.md.
		ublk.WithMaxIOSize(4<<20),
	)
	if err != nil {
		be.close()
		return nil, fmt.Errorf("ublk.New: %w", err)
	}

	return &ublkMount{dev: dev, be: be}, nil
}

// path returns the ublk block device node to mount (e.g. /dev/ublkb3).
func (m *ublkMount) path() string { return m.dev.Path() }

// close tears down the ublk device and releases the backend's local file
// handle. The caller MUST have already unmounted any filesystem mounted on
// path() — ublk.Device.Close (like losetup -d) blocks until the device's
// open count drops to zero, so an unreleased mount reference makes this
// hang forever.
func (m *ublkMount) close() error {
	devErr := m.dev.Close()
	beErr := m.be.close()
	if devErr != nil {
		return devErr
	}
	return beErr
}

// ublkBackend implements ublk.Backend (io.ReaderAt + io.WriterAt) for a
// single lazily-filled block. It is read-only: WriteAt always fails, since
// the shim never originates writes to the shared backing file — only the
// daemon does, via the Fill stream.
type ublkBackend struct {
	ctx     context.Context
	blockID string
	stream  blockcachev1.TTRPCBlockCache_FillClient
	file    *os.File // shim-local, read-only handle on the shared backing file
	pb      *pageBitmap

	// fillMu serializes ensureRange's Send-then-drain-until-satisfied
	// sequence. The Fill/Filled wire protocol carries no request ID to
	// correlate an in-flight request with its eventual response, so at
	// most one such round trip may be outstanding on the shared stream
	// at a time. The fanotify supervisor gets this serialization for
	// free from its single eventLoop goroutine dispatching events one at
	// a time; ublk's Backend.ReadAt can be invoked concurrently by
	// multiple queue-worker goroutines (see internal/ublk's WithQueues),
	// so it needs this explicit lock instead.
	fillMu sync.Mutex

	reads        atomic.Uint64
	fillsSent    atomic.Uint64
	deniedErrors atomic.Uint64
}

func newUblkBackend(ctx context.Context, blockID, backingFile string, stream blockcachev1.TTRPCBlockCache_FillClient) (*ublkBackend, error) {
	f, err := os.Open(backingFile)
	if err != nil {
		return nil, fmt.Errorf("open backing file %s: %w", backingFile, err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("stat backing file %s: %w", backingFile, err)
	}
	pageSize := int64(os.Getpagesize())
	numPages := (st.Size() + pageSize - 1) / pageSize

	return &ublkBackend{
		ctx:     ctx,
		blockID: blockID,
		stream:  stream,
		file:    f,
		pb:      newPageBitmap(int(numPages), pageSize),
	}, nil
}

func (b *ublkBackend) size() (int64, error) {
	st, err := b.file.Stat()
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// ReadAt implements ublk.Backend. It is the sole entry point the kernel
// ublk driver calls to service a block read: ensure the requested range is
// resident (a no-op fast path once it already is), then read it from the
// local file handle.
func (b *ublkBackend) ReadAt(p []byte, off int64) (int, error) {
	b.reads.Add(1)
	length := int64(len(p))
	if length > 0 && !b.pb.allPagesPresent(off, length) {
		if err := b.ensureRange(off, length); err != nil {
			return 0, err
		}
	}
	return b.file.ReadAt(p, off)
}

// WriteAt always fails: this backend is mounted read-only
// (ublk.WithReadOnly), and the shim never originates writes to the shared
// backing file.
func (b *ublkBackend) WriteAt(p []byte, off int64) (int, error) {
	return 0, fmt.Errorf("block: ublk backend for %s is read-only", b.blockID)
}

// ensureRange blocks until every page in [off, off+length) is resident,
// sending a Fill request to the daemon over the shared BlockCache stream —
// the same request shape and the same daemon-side cache.Handle.EnsureRange
// the fanotify supervisor's handleEvent drives — and draining Filled/
// FillError responses until satisfied. See fillMu's doc for why this must
// run under a lock rather than concurrently across queue workers.
func (b *ublkBackend) ensureRange(off, length int64) error {
	b.fillMu.Lock()
	defer b.fillMu.Unlock()

	// Re-check under the lock: a concurrent ReadAt for an overlapping (or
	// identical) range may have completed the fill while we waited.
	if b.pb.allPagesPresent(off, length) {
		return nil
	}

	if err := b.stream.Send(&blockcachev1.FillMessage{
		Msg: &blockcachev1.FillMessage_Fill{Fill: &blockcachev1.FillRequest{Offset: off, Length: length}},
	}); err != nil {
		b.deniedErrors.Add(1)
		return fmt.Errorf("block: send Fill request for %s [%d,%d): %w", b.blockID, off, off+length, err)
	}
	b.fillsSent.Add(1)

	// Drain messages until our range is satisfied. Because fillMu
	// serializes every ensureRange call, any message we see here either
	// answers our own request or is a harmless leftover (e.g. the
	// stream's optional initial "already resident" message sent right
	// after Hello) — either way, marking whatever ranges it reports is
	// always correct, and we simply keep draining until our specific
	// range is covered.
	for !b.pb.allPagesPresent(off, length) {
		msg, err := b.recvWithContext()
		if err != nil {
			b.deniedErrors.Add(1)
			return fmt.Errorf("block: recv Filled for %s [%d,%d): %w", b.blockID, off, off+length, err)
		}
		if filled := msg.GetFilled(); filled != nil {
			for _, r := range filled.GetRanges() {
				b.pb.markRange(r.GetOffset(), r.GetLength())
			}
		}
		if errMsg := msg.GetError(); errMsg != nil {
			b.deniedErrors.Add(1)
			return fmt.Errorf("block: daemon fill error for %s [%d,%d): %s", b.blockID, off, off+length, errMsg.GetMessage())
		}
	}
	return nil
}

// recvWithContext calls stream.Recv() but returns b.ctx.Err() as soon as
// the context is cancelled, even if Recv() itself is still blocked
// waiting on the daemon. There is no way to forcibly abort an in-flight
// ttrpc Recv() call from the caller side, so the background goroutine
// keeps running until the stream itself errors or returns — a subsequent
// ensureRange call could, in principle, still consume that stale
// in-flight Recv's eventual result; this is an accepted limitation shared
// with the fanotify supervisor's own recvLoop (which has the same
// can't-truly-abort-a-blocked-Recv constraint), traded for the ability to
// return an in-flight ReadAt promptly on shutdown instead of blocking
// until the daemon connection itself notices.
func (b *ublkBackend) recvWithContext() (*blockcachev1.FillMessage, error) {
	type result struct {
		msg *blockcachev1.FillMessage
		err error
	}
	ch := make(chan result, 1)
	go func() {
		msg, err := b.stream.Recv()
		ch <- result{msg, err}
	}()
	select {
	case <-b.ctx.Done():
		return nil, b.ctx.Err()
	case r := <-ch:
		return r.msg, r.err
	}
}

func (b *ublkBackend) close() error {
	return b.file.Close()
}
