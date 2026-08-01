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
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	blockcachev1 "github.com/containerd/containerd/api/services/blockcache/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scriptedFillStream is a TTRPCBlockCache_FillClient test double richer
// than fakeFillStream (supervisor_linux_test.go): its Recv() blocks on a
// channel the test feeds, so tests can script exactly which Filled/
// FillError messages arrive and when — needed because ublkBackend.
// ensureRange calls Recv() inline (unlike the fanotify supervisor's
// separate recvLoop goroutine).
type scriptedFillStream struct {
	mu      sync.Mutex
	sent    []*blockcachev1.FillRequest
	sendErr error

	recvCh  chan *blockcachev1.FillMessage
	recvErr error
}

func newScriptedFillStream() *scriptedFillStream {
	return &scriptedFillStream{recvCh: make(chan *blockcachev1.FillMessage, 16)}
}

func (s *scriptedFillStream) Send(m *blockcachev1.FillMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sendErr != nil {
		return s.sendErr
	}
	if fill := m.GetFill(); fill != nil {
		s.sent = append(s.sent, fill)
	}
	return nil
}

func (s *scriptedFillStream) Recv() (*blockcachev1.FillMessage, error) {
	msg, ok := <-s.recvCh
	if !ok {
		s.mu.Lock()
		err := s.recvErr
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return nil, io.EOF
	}
	return msg, nil
}

func (s *scriptedFillStream) CloseSend() error            { return nil }
func (s *scriptedFillStream) SendMsg(m interface{}) error { return nil }
func (s *scriptedFillStream) RecvMsg(m interface{}) error { return nil }
func (s *scriptedFillStream) pushFilled(off, length int64) {
	s.recvCh <- &blockcachev1.FillMessage{Msg: &blockcachev1.FillMessage_Filled{Filled: &blockcachev1.Filled{
		Ranges: []*blockcachev1.ByteRange{{Offset: off, Length: length}},
	}}}
}
func (s *scriptedFillStream) pushError(msg string) {
	s.recvCh <- &blockcachev1.FillMessage{Msg: &blockcachev1.FillMessage_Error{Error: &blockcachev1.FillError{Message: msg}}}
}
func (s *scriptedFillStream) closeRecvWithErr(err error) {
	s.mu.Lock()
	s.recvErr = err
	s.mu.Unlock()
	close(s.recvCh)
}
func (s *scriptedFillStream) sentRequests() []*blockcachev1.FillRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*blockcachev1.FillRequest(nil), s.sent...)
}

// newTestUblkBackend creates a ublkBackend over a real temp file (so
// ReadAt/WriteAt exercise real file I/O), with the given content already
// written and a fresh (all-absent) page bitmap unless preMarkAll is true.
func newTestUblkBackend(t *testing.T, content []byte, stream *scriptedFillStream, preMarkAll bool) *ublkBackend {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "ublk-backend-*.data")
	require.NoError(t, err)
	_, err = f.Write(content)
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })

	pageSize := int64(os.Getpagesize())
	numPages := (int64(len(content)) + pageSize - 1) / pageSize
	pb := newPageBitmap(int(numPages), pageSize)
	if preMarkAll {
		pb.markRange(0, int64(len(content)))
	}

	return &ublkBackend{
		ctx:     context.Background(),
		blockID: "sha256:test",
		stream:  stream,
		file:    f,
		pb:      pb,
	}
}

func TestUblkBackend_ReadAt_FastPathAlreadyPresent(t *testing.T) {
	content := make([]byte, 8192)
	for i := range content {
		content[i] = byte(i)
	}
	stream := newScriptedFillStream()
	b := newTestUblkBackend(t, content, stream, true /* preMarkAll */)

	got := make([]byte, 4096)
	n, err := b.ReadAt(got, 0)
	require.NoError(t, err)
	assert.Equal(t, 4096, n)
	assert.Equal(t, content[:4096], got)

	assert.Empty(t, stream.sentRequests(), "fast path must not send a Fill request")
	assert.EqualValues(t, 0, b.fillsSent.Load())
	assert.EqualValues(t, 1, b.reads.Load())
}

func TestUblkBackend_ReadAt_MissTriggersFill(t *testing.T) {
	content := make([]byte, 8192)
	for i := range content {
		content[i] = byte(255 - i)
	}
	stream := newScriptedFillStream()
	b := newTestUblkBackend(t, content, stream, false)

	// The daemon's response is already queued — ensureRange's Recv loop
	// will pick it up as soon as it calls Recv, no extra goroutine timing
	// needed since scriptedFillStream's channel is buffered.
	stream.pushFilled(0, 4096)

	got := make([]byte, 4096)
	n, err := b.ReadAt(got, 0)
	require.NoError(t, err)
	assert.Equal(t, 4096, n)
	assert.Equal(t, content[:4096], got)

	sent := stream.sentRequests()
	require.Len(t, sent, 1)
	assert.EqualValues(t, 0, sent[0].GetOffset())
	assert.EqualValues(t, 4096, sent[0].GetLength())
	assert.EqualValues(t, 1, b.fillsSent.Load())
	assert.EqualValues(t, 0, b.deniedErrors.Load())
}

func TestUblkBackend_ReadAt_MultiplePartialFillsBeforeSatisfied(t *testing.T) {
	content := make([]byte, 16384)
	stream := newScriptedFillStream()
	b := newTestUblkBackend(t, content, stream, false)

	// Simulate the daemon reporting the requested range in two pieces —
	// ensureRange's loop must keep draining until the whole range is
	// covered, exactly like the fanotify supervisor's recvLoop does.
	stream.pushFilled(0, 4096)
	stream.pushFilled(4096, 4096)

	got := make([]byte, 8192)
	_, err := b.ReadAt(got, 0)
	require.NoError(t, err)

	require.Len(t, stream.sentRequests(), 1)
	assert.True(t, b.pb.allPagesPresent(0, 8192))
}

func TestUblkBackend_ReadAt_SendErrorDenies(t *testing.T) {
	content := make([]byte, 4096)
	stream := newScriptedFillStream()
	stream.sendErr = errors.New("stream closed")
	b := newTestUblkBackend(t, content, stream, false)

	_, err := b.ReadAt(make([]byte, 4096), 0)
	require.Error(t, err)
	assert.EqualValues(t, 0, b.fillsSent.Load(), "Send failed before fillsSent would be counted")
	assert.EqualValues(t, 1, b.deniedErrors.Load())
}

func TestUblkBackend_ReadAt_RecvErrorDenies(t *testing.T) {
	content := make([]byte, 4096)
	stream := newScriptedFillStream()
	stream.closeRecvWithErr(fmt.Errorf("connection reset"))
	b := newTestUblkBackend(t, content, stream, false)

	_, err := b.ReadAt(make([]byte, 4096), 0)
	require.Error(t, err)
	assert.EqualValues(t, 1, b.fillsSent.Load(), "Send succeeded before Recv failed")
	assert.EqualValues(t, 1, b.deniedErrors.Load())
}

func TestUblkBackend_ReadAt_FillErrorMessageDenies(t *testing.T) {
	content := make([]byte, 4096)
	stream := newScriptedFillStream()
	stream.pushError("chunk hash mismatch")
	b := newTestUblkBackend(t, content, stream, false)

	_, err := b.ReadAt(make([]byte, 4096), 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "chunk hash mismatch")
	assert.EqualValues(t, 1, b.deniedErrors.Load())
}

func TestUblkBackend_WriteAt_AlwaysFails(t *testing.T) {
	content := make([]byte, 4096)
	stream := newScriptedFillStream()
	b := newTestUblkBackend(t, content, stream, true)

	_, err := b.WriteAt(make([]byte, 4096), 0)
	assert.Error(t, err)
}

func TestUblkBackend_ReadAt_ConcurrentOverlappingMissesSendOnce(t *testing.T) {
	content := make([]byte, 4096)
	for i := range content {
		content[i] = byte(i)
	}
	stream := newScriptedFillStream()
	b := newTestUblkBackend(t, content, stream, false)

	// Only one Filled response queued: if ensureRange's locking is
	// correct, only one goroutine should actually Send a Fill request
	// (the other must observe the range already satisfied under the
	// lock and skip straight to reading) — so exactly one response is
	// all that's needed to satisfy both concurrent callers.
	stream.pushFilled(0, 4096)

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got := make([]byte, 4096)
			_, err := b.ReadAt(got, 0)
			if err == nil && !bytesEqual(got, content) {
				err = fmt.Errorf("content mismatch")
			}
			errs[i] = err
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		assert.NoErrorf(t, err, "goroutine %d", i)
	}
	assert.LessOrEqualf(t, len(stream.sentRequests()), 1,
		"concurrent overlapping misses should coalesce to at most one Fill request, got %d", len(stream.sentRequests()))
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestUblkBackend_Close(t *testing.T) {
	content := make([]byte, 4096)
	stream := newScriptedFillStream()
	b := newTestUblkBackend(t, content, stream, true)
	assert.NoError(t, b.close())
	// A second close (via the already-closed *os.File) should error, not
	// panic — callers (ublkMount.close) don't currently call this twice,
	// but this documents the contract.
	assert.Error(t, b.close())
}

func TestNewUblkBackend_OpensRealFileAndSizesBitmap(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/backing.data"
	content := make([]byte, 12345) // deliberately not page-aligned
	require.NoError(t, os.WriteFile(path, content, 0644))

	stream := newScriptedFillStream()
	b, err := newUblkBackend(context.Background(), "sha256:test", path, stream)
	require.NoError(t, err)
	defer b.close()

	size, err := b.size()
	require.NoError(t, err)
	assert.EqualValues(t, len(content), size)

	pageSize := int64(os.Getpagesize())
	wantPages := (int64(len(content)) + pageSize - 1) / pageSize
	assert.False(t, b.pb.allPresent(), "fresh backend should start with nothing marked present")
	// Marking the whole range should make allPresent true, confirming the
	// bitmap was sized to cover the whole file.
	b.pb.markRange(0, int64(len(content)))
	assert.True(t, b.pb.allPresent())
	_ = wantPages
}

func TestNewUblkBackend_MissingFile(t *testing.T) {
	stream := newScriptedFillStream()
	_, err := newUblkBackend(context.Background(), "sha256:test", "/nonexistent/path", stream)
	assert.Error(t, err)
}

// ensureRange must return promptly on context cancellation even while
// genuinely blocked waiting on a Recv that never arrives (see
// recvWithContext's doc comment) — this is what lets a ublk ReadAt call
// fail fast during shutdown instead of hanging until the stream itself
// errors.
func TestUblkBackend_EnsureRange_ContextCancelDoesNotHang(t *testing.T) {
	content := make([]byte, 4096)
	stream := newScriptedFillStream() // no message ever queued: Recv blocks forever
	b := newTestUblkBackend(t, content, stream, false)

	ctx, cancel := context.WithCancel(context.Background())
	b.ctx = ctx

	done := make(chan error, 1)
	go func() {
		done <- b.ensureRange(0, 4096)
	}()

	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("ensureRange did not return promptly after context cancellation")
	}
}
