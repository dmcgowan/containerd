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

package blockfill

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	chunk  = 4096
	chunks = 8
)

// image is a file filled one chunk at a time; chunk i holds byte i+1.
type image struct {
	t    *testing.T
	path string
	sock string
	f    *os.File

	mu     sync.Mutex
	filled [chunks]bool
	fills  int
	fail   int // fills that fail before one succeeds
	srv    *Server
}

func newImage(t *testing.T, dir string) *image {
	t.Helper()
	path := filepath.Join(dir, "data")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(chunk * chunks); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return &image{t: t, path: path, sock: SocketPath(path), f: f}
}

func (im *image) serve(t *testing.T) *Server {
	t.Helper()
	srv := NewServer(chunk*chunks, im.fill)
	im.mu.Lock()
	for i, ok := range im.filled {
		if ok {
			srv.Filled(int64(i)*chunk, chunk)
		}
	}
	im.srv = srv
	im.mu.Unlock()
	if err := srv.Serve(im.path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return srv
}

func (im *image) fill(_ context.Context, off, length int64) error {
	im.mu.Lock()
	defer im.mu.Unlock()
	if im.fail > 0 {
		im.fail--
		return errors.New("injected failure")
	}
	for i := off / chunk; i*chunk < off+length; i++ {
		if im.filled[i] {
			continue
		}
		if _, err := im.f.WriteAt(bytes.Repeat([]byte{byte(i + 1)}, chunk), i*chunk); err != nil {
			return err
		}
		im.filled[i] = true
		im.fills++
		im.srv.Filled(i*chunk, chunk)
	}
	return nil
}

func (im *image) fillCount() int {
	im.mu.Lock()
	defer im.mu.Unlock()
	return im.fills
}

func open(t *testing.T, im *image) *Source {
	t.Helper()
	src, err := Open(context.Background(), im.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { src.Close() })
	return src
}

func readAt(t *testing.T, src *Source, off int64, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := src.ReadAt(b, off); err != nil {
		t.Fatalf("ReadAt(%d, %d): %v", off, n, err)
	}
	return b
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestReadAtFillsOnlyWhatIsRead(t *testing.T) {
	im := newImage(t, t.TempDir())
	im.serve(t)
	src := open(t, im)

	if got, want := readAt(t, src, 3*chunk-4, 8), []byte{3, 3, 3, 3, 4, 4, 4, 4}; !bytes.Equal(got, want) {
		t.Fatalf("ReadAt spanning chunks 2 and 3 = %v, want %v", got, want)
	}
	if n := im.fillCount(); n != 2 {
		t.Fatalf("after reading 2 chunks, %d chunks filled, want 2", n)
	}
	readAt(t, src, 2*chunk, chunk)
	if n := im.fillCount(); n != 2 {
		t.Fatalf("reading a filled chunk filled %d more chunks, want 0", n-2)
	}
	if src.Filled(0, chunk) || !src.Filled(2*chunk, 2*chunk) {
		t.Fatal("Filled does not match the chunks read")
	}
	// A read past the end is clipped.
	b := make([]byte, 2*chunk)
	if n, err := src.ReadAt(b, (chunks-1)*chunk); n != chunk || err == nil {
		t.Fatalf("ReadAt across the end = %d, %v; want %d, EOF", n, err, chunk)
	}
}

func TestConnectSendsFilledRanges(t *testing.T) {
	im := newImage(t, t.TempDir())
	im.filled[1], im.filled[5] = true, true
	im.serve(t)
	src := open(t, im)
	waitFor(t, "initial ranges", func() bool { return src.Filled(chunk, chunk) && src.Filled(5*chunk, chunk) })
	if src.Filled(0, chunk) {
		t.Fatal("chunk 0 reported filled")
	}
}

func TestFillsReachEveryClient(t *testing.T) {
	im := newImage(t, t.TempDir())
	im.serve(t)
	a, b := open(t, im), open(t, im)
	readAt(t, a, 4*chunk, 1)
	waitFor(t, "fill by another client", func() bool { return b.Filled(4*chunk, chunk) })
}

func TestComplete(t *testing.T) {
	im := newImage(t, t.TempDir())
	srv := im.serve(t)
	src := open(t, im)
	readAt(t, src, 0, 1)
	if err := im.fill(context.Background(), 0, chunk*chunks); err != nil {
		t.Fatal(err)
	}
	if err := srv.Complete(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(im.sock); !os.IsNotExist(err) {
		t.Fatalf("socket after Complete: %v, want not exist", err)
	}
	waitFor(t, "complete", src.Complete)

	// Without a socket the file is complete from the start.
	again := open(t, im)
	if !again.Complete() {
		t.Fatal("Open without a socket is not complete")
	}
	if got := readAt(t, again, 7*chunk, 1); got[0] != 8 {
		t.Fatalf("read %v from chunk 7, want 8", got)
	}
}

func TestServerRestart(t *testing.T) {
	im := newImage(t, t.TempDir())
	srv := im.serve(t)
	src := open(t, im)
	readAt(t, src, 0, 1)

	// The socket stays while no server runs; reads wait.
	srv.Close()
	if _, err := os.Stat(im.sock); err != nil {
		t.Fatalf("socket after Close: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := src.Ensure(ctx, 6*chunk, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Ensure without a server = %v, want deadline exceeded", err)
	}

	done := make(chan []byte)
	go func() {
		b := make([]byte, 1)
		src.ReadAt(b, 6*chunk)
		done <- b
	}()
	time.Sleep(20 * time.Millisecond)
	im.serve(t)
	select {
	case b := <-done:
		if b[0] != 7 {
			t.Fatalf("read %v from chunk 6 after restart, want 7", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("read did not complete after the server restarted")
	}
}

func TestFillRetried(t *testing.T) {
	im := newImage(t, t.TempDir())
	im.fail = 1
	im.serve(t)
	src := open(t, im)
	start := time.Now()
	if got := readAt(t, src, 2*chunk, 1); got[0] != 3 {
		t.Fatalf("read %v, want 3", got)
	}
	if d := time.Since(start); d < minFillRetry {
		t.Fatalf("read returned after %s, before the retry", d)
	}
}

func TestLongSocketPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("d", 100), strings.Repeat("e", 100))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	im := newImage(t, dir)
	im.serve(t)
	src := open(t, im)
	if got := readAt(t, src, 5*chunk, 1); got[0] != 6 {
		t.Fatalf("read %v, want 6", got)
	}
}

func TestSpans(t *testing.T) {
	var s spans
	s.add(10, 20)
	s.add(30, 40)
	s.add(20, 25) // adjacent: merges
	s.add(5, 6)
	if want := (spans{{5, 6}, {10, 25}, {30, 40}}); !equalSpans(s, want) {
		t.Fatalf("spans = %v, want %v", s, want)
	}
	s.add(24, 31)
	if want := (spans{{5, 6}, {10, 40}}); !equalSpans(s, want) {
		t.Fatalf("spans = %v, want %v", s, want)
	}
	for _, c := range []struct {
		start, end int64
		want       bool
	}{{10, 40, true}, {9, 11, false}, {5, 6, true}, {6, 7, false}, {39, 41, false}, {50, 50, true}} {
		if got := s.covers(c.start, c.end); got != c.want {
			t.Errorf("covers(%d, %d) = %v, want %v", c.start, c.end, got, c.want)
		}
	}
}

func equalSpans(a, b spans) bool {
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

// BenchmarkOpen measures connecting to a server and receiving the filled
// ranges, then closing.
func BenchmarkOpen(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "data")
	if err := os.WriteFile(path, make([]byte, chunk*chunks), 0o644); err != nil {
		b.Fatal(err)
	}
	srv := NewServer(chunk*chunks, func(context.Context, int64, int64) error { return nil })
	for i := int64(0); i < chunks; i += 2 {
		srv.Filled(i*chunk, chunk)
	}
	if err := srv.Serve(path); err != nil {
		b.Fatal(err)
	}
	defer srv.Close()
	for b.Loop() {
		src, err := Open(context.Background(), path)
		if err != nil {
			b.Fatal(err)
		}
		if err := src.Ensure(context.Background(), 0, 1); err != nil {
			b.Fatal(err)
		}
		src.Close()
	}
}

// BenchmarkRequest measures one request for a range not yet filled.
func BenchmarkRequest(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "data")
	const size = 1 << 40
	f, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	f.Truncate(size)
	f.Close()
	srv := NewServer(size, func(context.Context, int64, int64) error { return nil })
	if err := srv.Serve(path); err != nil {
		b.Fatal(err)
	}
	defer srv.Close()
	src, err := Open(context.Background(), path)
	if err != nil {
		b.Fatal(err)
	}
	defer src.Close()
	var off int64
	for b.Loop() {
		if err := src.Ensure(context.Background(), off, 1); err != nil {
			b.Fatal(err)
		}
		off += 4096
	}
}
