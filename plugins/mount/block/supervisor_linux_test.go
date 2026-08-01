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

package block

import (
	"context"
	"encoding/binary"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/containerd/containerd/v2/core/content/index/cache"
	"github.com/opencontainers/go-digest"
	"golang.org/x/sys/unix"
)

// ── synthetic fanotify buffer builder ──────────────────────────────────────

// buildFanEvent encodes one fanotify event: metadata (+ optional range info
// record) exactly as the kernel would deliver it, so parseFanotifyEvents can
// be exercised without a real fanotify fd.
func buildFanEvent(mask uint64, fd, pid int32, withRange bool, off, count uint64) []byte {
	const metaSz = int(unsafe.Sizeof(unix.FanotifyEventMetadata{}))
	rangeSz := 0
	if withRange {
		rangeSz = int(unsafe.Sizeof(fanInfoRange{}))
	}
	evLen := metaSz + rangeSz

	buf := make([]byte, evLen)
	meta := (*unix.FanotifyEventMetadata)(unsafe.Pointer(&buf[0]))
	meta.Event_len = uint32(evLen)
	meta.Vers = unix.FANOTIFY_METADATA_VERSION
	meta.Metadata_len = uint16(metaSz)
	meta.Mask = mask
	meta.Fd = fd
	meta.Pid = pid

	if withRange {
		ir := (*fanInfoRange)(unsafe.Pointer(&buf[metaSz]))
		ir.Hdr.InfoType = unix.FAN_EVENT_INFO_TYPE_RANGE
		ir.Hdr.Len = uint16(rangeSz)
		ir.Offset = off
		ir.Count = count
	}
	return buf
}

func TestParseFanotifyEvents_singleWithRange(t *testing.T) {
	buf := buildFanEvent(unix.FAN_PRE_ACCESS, 7, 4242, true, 8192, 4096)
	evs, trunc := parseFanotifyEvents(buf)
	if trunc {
		t.Fatal("unexpected truncation")
	}
	if len(evs) != 1 {
		t.Fatalf("got %d events, want 1", len(evs))
	}
	e := evs[0]
	if e.Mask&unix.FAN_PRE_ACCESS == 0 {
		t.Errorf("mask missing FAN_PRE_ACCESS: 0x%x", e.Mask)
	}
	if e.Fd != 7 || e.Pid != 4242 {
		t.Errorf("fd/pid = %d/%d, want 7/4242", e.Fd, e.Pid)
	}
	if !e.RangeFound {
		t.Fatal("range not found")
	}
	if e.Offset != 8192 || e.Count != 4096 {
		t.Errorf("range off/count = %d/%d, want 8192/4096", e.Offset, e.Count)
	}
}

func TestParseFanotifyEvents_multiple(t *testing.T) {
	var buf []byte
	buf = append(buf, buildFanEvent(unix.FAN_PRE_ACCESS, 3, 1, true, 0, 4096)...)
	buf = append(buf, buildFanEvent(unix.FAN_PRE_ACCESS, 4, 2, true, 4096, 8192)...)
	buf = append(buf, buildFanEvent(unix.FAN_PRE_ACCESS, 5, 3, true, 16384, 4096)...)

	evs, trunc := parseFanotifyEvents(buf)
	if trunc {
		t.Fatal("unexpected truncation")
	}
	if len(evs) != 3 {
		t.Fatalf("got %d events, want 3", len(evs))
	}
	wantOff := []uint64{0, 4096, 16384}
	for i, e := range evs {
		if e.Offset != wantOff[i] {
			t.Errorf("event %d offset = %d, want %d", i, e.Offset, wantOff[i])
		}
	}
}

func TestParseFanotifyEvents_noRange(t *testing.T) {
	buf := buildFanEvent(unix.FAN_PRE_ACCESS, 9, 1, false, 0, 0)
	evs, _ := parseFanotifyEvents(buf)
	if len(evs) != 1 {
		t.Fatalf("got %d events, want 1", len(evs))
	}
	if evs[0].RangeFound {
		t.Error("RangeFound should be false when no range record present")
	}
}

func TestParseFanotifyEvents_truncated(t *testing.T) {
	full := buildFanEvent(unix.FAN_PRE_ACCESS, 1, 1, true, 0, 4096)
	// Chop the buffer mid-event: keep a valid first event, then append a
	// second event whose declared length overruns the buffer.
	second := buildFanEvent(unix.FAN_PRE_ACCESS, 2, 2, true, 4096, 4096)
	buf := append(append([]byte{}, full...), second[:len(second)-8]...)

	evs, trunc := parseFanotifyEvents(buf)
	if !trunc {
		t.Error("expected truncation flag")
	}
	if len(evs) != 1 {
		t.Fatalf("got %d events, want 1 (the intact leading event)", len(evs))
	}
}

func TestParseFanotifyEvents_garbageEventLen(t *testing.T) {
	buf := buildFanEvent(unix.FAN_PRE_ACCESS, 1, 1, true, 0, 4096)
	// Corrupt event_len to an absurdly small value (< metadata size).
	binary.NativeEndian.PutUint32(buf[0:4], 1)
	evs, trunc := parseFanotifyEvents(buf)
	if !trunc {
		t.Error("expected truncation on sub-metadata event_len")
	}
	if len(evs) != 0 {
		t.Errorf("got %d events, want 0", len(evs))
	}
}

func TestParseFanotifyEvents_empty(t *testing.T) {
	evs, trunc := parseFanotifyEvents(nil)
	if trunc || len(evs) != 0 {
		t.Errorf("empty buffer: got %d events trunc=%v, want 0/false", len(evs), trunc)
	}
}

// ── handleEvent fill wiring ─────────────────────────────────────────────────

// fakeHandle is a minimal cache.Handle for exercising the daemon supervisor's
// handleEvent logic without a real cache/backing file.
type fakeHandle struct {
	chunks       []cache.ChunkInfo
	ensureErr    error
	ensureCalls  atomic.Int32
	prefetchOK   bool
	allPresent   bool
	lastOff      atomic.Int64
	lastLen      atomic.Int64
}

func (f *fakeHandle) ReadAt(p []byte, off int64) (int, error) { return 0, nil }
func (f *fakeHandle) BackingFile() string                     { return "/dev/null" }
func (f *fakeHandle) EnsureAll(ctx context.Context) error     { return nil }
func (f *fakeHandle) EnsureRange(ctx context.Context, off, length int64) error {
	f.ensureCalls.Add(1)
	f.lastOff.Store(off)
	f.lastLen.Store(length)
	return f.ensureErr
}
func (f *fakeHandle) Prefetch(ctx context.Context, off, length int64) error { return nil }
func (f *fakeHandle) WarmAll(ctx context.Context) error                     { return nil }
func (f *fakeHandle) AllPresent() bool                                      { return f.allPresent }
func (f *fakeHandle) ResidentRanges() []cache.ByteRange                     { return nil }
func (f *fakeHandle) ChunksInRange(off, length int64) []cache.ChunkInfo     { return f.chunks }
func (f *fakeHandle) Release() error                                        { return nil }

// newTestSupervisor builds a daemonSupervisor whose fanotify fd is the write
// end of a pipe, so respond()'s unix.Write succeeds without a real fanotify
// group.  The read end is drained/closed by the caller via cleanup.
func newTestSupervisor(t *testing.T, h cache.Handle) *daemonSupervisor {
	t.Helper()
	var fds [2]int
	if err := unix.Pipe(fds[:]); err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() {
		unix.Close(fds[0])
		unix.Close(fds[1])
	})
	// Drain the read end so respond()'s writes never block the pipe buffer.
	go func() {
		b := make([]byte, 64)
		for {
			if _, err := unix.Read(fds[0], b); err != nil {
				return
			}
		}
	}()
	return &daemonSupervisor{
		blockID: "sha256:test",
		handle:  h,
		fd:      fds[1],
		ctx:     context.Background(),
		fillCtx: context.Background(),
	}
}

// eventFdPair returns a throwaway fd usable as the per-event fd (respond()
// closes it).  We use a pipe read end; closing it is harmless.
func newEventFd(t *testing.T) int32 {
	t.Helper()
	var fds [2]int
	if err := unix.Pipe(fds[:]); err != nil {
		t.Fatalf("pipe: %v", err)
	}
	// respond() closes fds[0]; close fds[1] at cleanup.
	t.Cleanup(func() { unix.Close(fds[1]) })
	return int32(fds[0])
}

func TestHandleEvent_fillsRangeAndAllows(t *testing.T) {
	h := &fakeHandle{
		chunks: []cache.ChunkInfo{
			{Index: 2, Digest: digest.FromString("c2"), Offset: 8192, Length: 4096, Present: false},
		},
	}
	s := newTestSupervisor(t, h)
	s.handleEvent(1, 1234, newEventFd(t), 8192, 4096)

	if got := h.ensureCalls.Load(); got != 1 {
		t.Errorf("EnsureRange calls = %d, want 1", got)
	}
	if h.lastOff.Load() != 8192 || h.lastLen.Load() != 4096 {
		t.Errorf("EnsureRange(off=%d,len=%d), want (8192,4096)", h.lastOff.Load(), h.lastLen.Load())
	}
	if got := s.fillsSent.Load(); got != 1 {
		t.Errorf("fillsSent = %d, want 1", got)
	}
	if got := s.deniedErrors.Load(); got != 0 {
		t.Errorf("deniedErrors = %d, want 0", got)
	}
}

func TestHandleEvent_fillErrorDenies(t *testing.T) {
	h := &fakeHandle{
		chunks:    []cache.ChunkInfo{{Index: 0, Digest: digest.FromString("c0"), Offset: 0, Length: 4096}},
		ensureErr: context.DeadlineExceeded,
	}
	s := newTestSupervisor(t, h)
	s.handleEvent(1, 1, newEventFd(t), 0, 4096)

	if got := h.ensureCalls.Load(); got != 1 {
		t.Errorf("EnsureRange calls = %d, want 1", got)
	}
	if got := s.deniedErrors.Load(); got != 1 {
		t.Errorf("deniedErrors = %d, want 1 (fill failed → FAN_DENY)", got)
	}
}

func TestHandleEvent_promotesWhenAllPresent(t *testing.T) {
	// AllPresent true after fill should not panic; promote() path exercised.
	h := &fakeHandle{
		chunks:     []cache.ChunkInfo{{Index: 0, Digest: digest.FromString("c0"), Offset: 0, Length: 4096}},
		allPresent: true,
	}
	s := newTestSupervisor(t, h)
	// promote() closes s.fd via closeFd.Once and cancels warmCtx; give it a
	// cancel + warmCancel so it doesn't nil-panic.
	_, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	_, warmCancel := context.WithCancel(context.Background())
	s.warmCancel = warmCancel

	s.handleEvent(1, 1, newEventFd(t), 0, 4096)
	if got := s.fillsSent.Load(); got != 1 {
		t.Errorf("fillsSent = %d, want 1", got)
	}
}

// ── kernel-capability probe ─────────────────────────────────────────────────

func TestIsFanotifyPreContentSupported_noPanic(t *testing.T) {
	// We can't assert a fixed value (depends on kernel + privileges), but the
	// probe must never panic and must return a bool deterministically.
	_ = isFanotifyPreContentSupported()
}
