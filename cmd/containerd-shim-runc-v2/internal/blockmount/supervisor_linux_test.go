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
	"testing"
	"time"

	blockcachev1 "github.com/containerd/containerd/api/services/blockcache/v1"
	"golang.org/x/sys/unix"
)

// fakeFillStream is a minimal TTRPCBlockCache_FillClient for exercising the
// shim supervisor's handleEvent without a real ttrpc connection.  Sent Fill
// requests are recorded; Send can be made to fail to exercise the deny path.
type fakeFillStream struct {
	sent    []*blockcachev1.FillRequest
	sendErr error
}

func (f *fakeFillStream) Send(m *blockcachev1.FillMessage) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	if fill := m.GetFill(); fill != nil {
		f.sent = append(f.sent, fill)
	}
	return nil
}
func (f *fakeFillStream) Recv() (*blockcachev1.FillMessage, error) { return nil, nil }
func (f *fakeFillStream) CloseSend() error                         { return nil }
func (f *fakeFillStream) SendMsg(m interface{}) error              { return nil }
func (f *fakeFillStream) RecvMsg(m interface{}) error              { return nil }

// newTestShimSupervisor builds a supervisor whose fanotify fd is a pipe write
// end (so respond()'s unix.Write succeeds) and with the given page bitmap and
// fill stream.
func newTestShimSupervisor(t *testing.T, pb *pageBitmap, stream *fakeFillStream) *supervisor {
	t.Helper()
	var fds [2]int
	if err := unix.Pipe(fds[:]); err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() {
		unix.Close(fds[0])
		unix.Close(fds[1])
	})
	go func() {
		b := make([]byte, 64)
		for {
			if _, err := unix.Read(fds[0], b); err != nil {
				return
			}
		}
	}()
	return &supervisor{
		blockID:    "sha256:test",
		stream:     stream,
		pb:         pb,
		fanotifyFd: fds[1],
		ctx:        context.Background(),
	}
}

func newShimEventFd(t *testing.T) int32 {
	t.Helper()
	var fds [2]int
	if err := unix.Pipe(fds[:]); err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() { unix.Close(fds[1]) })
	return int32(fds[0])
}

func TestShimHandleEvent_fastPathAllPresent(t *testing.T) {
	pb := newPageBitmap(4, testPageSize)
	pb.markRange(0, 4*testPageSize) // all pages present
	stream := &fakeFillStream{}
	s := newTestShimSupervisor(t, pb, stream)

	s.handleEvent(newShimEventFd(t), 0, testPageSize)

	if len(stream.sent) != 0 {
		t.Errorf("fast path should send no Fill requests, sent %d", len(stream.sent))
	}
	if got := s.allowsSent.Load(); got != 1 {
		t.Errorf("allowsSent = %d, want 1", got)
	}
	if got := s.fillsSent.Load(); got != 0 {
		t.Errorf("fillsSent = %d, want 0 on fast path", got)
	}
}

func TestShimHandleEvent_sendsFillWhenMissing(t *testing.T) {
	pb := newPageBitmap(8, testPageSize)
	stream := &fakeFillStream{}
	s := newTestShimSupervisor(t, pb, stream)

	// Simulate the daemon's recvLoop marking pages present shortly after the
	// Fill request is sent, so waitForPages unblocks.
	go func() {
		time.Sleep(20 * time.Millisecond)
		pb.markRange(0, testPageSize)
	}()

	s.handleEvent(newShimEventFd(t), 0, testPageSize)

	if len(stream.sent) != 1 {
		t.Fatalf("expected 1 Fill request, got %d", len(stream.sent))
	}
	if stream.sent[0].GetOffset() != 0 || stream.sent[0].GetLength() != testPageSize {
		t.Errorf("Fill req off/len = %d/%d, want 0/%d",
			stream.sent[0].GetOffset(), stream.sent[0].GetLength(), testPageSize)
	}
	if got := s.fillsSent.Load(); got != 1 {
		t.Errorf("fillsSent = %d, want 1", got)
	}
	if got := s.allowsSent.Load(); got != 1 {
		t.Errorf("allowsSent = %d, want 1 (page filled → ALLOW)", got)
	}
	if got := s.deniedErrors.Load(); got != 0 {
		t.Errorf("deniedErrors = %d, want 0", got)
	}
}

func TestShimHandleEvent_sendErrorDenies(t *testing.T) {
	pb := newPageBitmap(8, testPageSize)
	stream := &fakeFillStream{sendErr: fmt.Errorf("stream closed")}
	s := newTestShimSupervisor(t, pb, stream)

	s.handleEvent(newShimEventFd(t), 0, testPageSize)

	if got := s.fillsSent.Load(); got != 1 {
		t.Errorf("fillsSent = %d, want 1 (attempted)", got)
	}
	if got := s.deniedErrors.Load(); got != 1 {
		t.Errorf("deniedErrors = %d, want 1 (send failed → FAN_DENY)", got)
	}
}

func TestWaitForPages_returnsOnContextCancel(t *testing.T) {
	pb := newPageBitmap(4, testPageSize) // never marked present
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		waitForPages(ctx, pb, 0, testPageSize)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("waitForPages did not return after context cancel")
	}
}

func TestWaitForPages_returnsWhenPresent(t *testing.T) {
	pb := newPageBitmap(4, testPageSize)
	pb.markRange(0, testPageSize)
	done := make(chan struct{})
	go func() {
		waitForPages(context.Background(), pb, 0, testPageSize)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("waitForPages did not return when pages already present")
	}
}
