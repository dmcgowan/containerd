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
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"sync"
	"time"
)

// Source reads a lazily filled file. Reads of ranges not yet filled ask the
// server for them and wait.
type Source struct {
	ctx    context.Context
	cancel context.CancelFunc
	socket string
	data   *os.File
	size   int64
	done   chan struct{}

	mu       sync.Mutex
	conn     net.Conn
	filled   spans
	complete bool
	waiters  map[*waiter]struct{}

	writeMu sync.Mutex
}

type waiter struct {
	start, end int64
	ch         chan struct{}
}

// Open opens the file at path, filled through its BlockFill socket. ctx
// bounds the session and every read through ReadAt; Close ends it. Open does
// not wait for the server: a server that is down only delays reads of
// ranges not yet filled.
func Open(ctx context.Context, path string) (*Source, error) {
	socket := SocketPath(path)
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &Source{
		ctx:     ctx,
		cancel:  cancel,
		socket:  socket,
		data:    f,
		size:    fi.Size(),
		done:    make(chan struct{}),
		waiters: map[*waiter]struct{}{},
	}
	if _, err := os.Stat(socket); errors.Is(err, fs.ErrNotExist) {
		s.complete = true
		close(s.done)
		return s, nil
	}
	go s.run()
	return s, nil
}

// File returns the underlying file. Reads from it directly see zeros in
// ranges not yet filled.
func (s *Source) File() *os.File { return s.data }

// Size returns the size of the file.
func (s *Source) Size() int64 { return s.size }

// Complete reports whether the whole file is filled.
func (s *Source) Complete() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.complete
}

// Filled reports whether [off, off+length) is filled.
func (s *Source) Filled(off, length int64) bool {
	start, end := s.clip(off, length)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.complete || s.filled.covers(start, end)
}

func (s *Source) clip(off, length int64) (int64, int64) {
	start := max(off, 0)
	end := s.size
	if length >= 0 && off+length >= off {
		end = min(off+length, s.size)
	}
	return start, max(start, end)
}

// Ensure waits until [off, off+length) is filled, asking the server for it.
func (s *Source) Ensure(ctx context.Context, off, length int64) error {
	start, end := s.clip(off, length)
	s.mu.Lock()
	if s.complete || s.filled.covers(start, end) {
		s.mu.Unlock()
		return nil
	}
	w := &waiter{start: start, end: end, ch: make(chan struct{})}
	s.waiters[w] = struct{}{}
	conn := s.conn
	s.mu.Unlock()

	if conn != nil {
		// A failed write ends the connection; the reconnect asks again.
		s.send(conn, start, end-start)
	}
	select {
	case <-w.ch:
		return nil
	case <-ctx.Done():
		err := ctx.Err()
		s.drop(w)
		return err
	case <-s.ctx.Done():
		s.drop(w)
		return s.ctx.Err()
	}
}

func (s *Source) drop(w *waiter) {
	s.mu.Lock()
	delete(s.waiters, w)
	s.mu.Unlock()
}

// ReadAt reads from the file once the range read is filled.
func (s *Source) ReadAt(p []byte, off int64) (int, error) {
	if off >= s.size {
		return 0, io.EOF
	}
	n := int64(len(p))
	if off+n > s.size {
		n = s.size - off
	}
	if err := s.Ensure(s.ctx, off, n); err != nil {
		return 0, err
	}
	m, err := s.data.ReadAt(p[:n], off)
	if err == nil && m < len(p) {
		err = io.EOF
	}
	return m, err
}

// Close ends the session and closes the file.
func (s *Source) Close() error {
	s.cancel()
	s.mu.Lock()
	if s.conn != nil {
		s.conn.Close()
	}
	s.mu.Unlock()
	<-s.done
	return s.data.Close()
}

func (s *Source) send(conn net.Conn, off, length int64) error {
	var b [frameSize]byte
	putFrame(&b, off, length)
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := conn.Write(b[:])
	return err
}

const (
	minRetry = 10 * time.Millisecond
	maxRetry = time.Second
)

// run keeps a connection to the server until the file is complete or the
// session ends.
func (s *Source) run() {
	defer close(s.done)
	retry := minRetry
	for s.ctx.Err() == nil {
		if _, err := os.Stat(s.socket); errors.Is(err, fs.ErrNotExist) {
			s.markComplete()
			return
		}
		conn, err := dial(s.ctx, s.socket)
		if err != nil {
			// Refused while the server restarts, or the socket was
			// removed after the Stat above; the next pass tells which.
			select {
			case <-time.After(retry):
			case <-s.ctx.Done():
			}
			retry = min(2*retry, maxRetry)
			continue
		}
		retry = minRetry

		s.mu.Lock()
		if s.ctx.Err() != nil {
			s.mu.Unlock()
			conn.Close()
			return
		}
		s.conn = conn
		var want []span
		for w := range s.waiters {
			want = append(want, span{w.start, w.end})
		}
		s.mu.Unlock()
		for _, r := range want {
			s.send(conn, r.start, r.end-r.start)
		}

		s.receive(conn)

		s.mu.Lock()
		s.conn = nil
		complete := s.complete
		s.mu.Unlock()
		conn.Close()
		if complete {
			return
		}
	}
}

// receive records filled ranges until the connection ends.
func (s *Source) receive(conn net.Conn) {
	var b [frameSize]byte
	for {
		off, length, err := readFrame(conn, &b)
		if err != nil {
			return
		}
		if off == 0 && length >= s.size {
			s.markComplete()
			return
		}
		s.mu.Lock()
		s.filled.add(off, off+length)
		for w := range s.waiters {
			if s.filled.covers(w.start, w.end) {
				close(w.ch)
				delete(s.waiters, w)
			}
		}
		s.mu.Unlock()
	}
}

func (s *Source) markComplete() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.complete = true
	s.filled = spans{{0, s.size}}
	for w := range s.waiters {
		close(w.ch)
		delete(s.waiters, w)
	}
}
