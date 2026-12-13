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
	"net"
	"os"
	"sync"
	"time"

	"github.com/containerd/log"
)

// FillFunc fills [off, off+length) of the served file.
type FillFunc func(ctx context.Context, off, length int64) error

// Server serves the BlockFill socket of one file.
type Server struct {
	// OnConnect, when set, is called in its own goroutine for each new
	// connection.
	OnConnect func()

	size   int64
	fill   FillFunc
	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	filled   spans
	conns    map[*serverConn]struct{}
	listener net.Listener
	path     string
	closed   bool
}

type serverConn struct {
	net.Conn
	writeMu sync.Mutex
}

func (c *serverConn) send(off, length int64) error {
	var b [frameSize]byte
	putFrame(&b, off, length)
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err := c.Write(b[:])
	return err
}

// NewServer returns a server for a file of size bytes, filling ranges with
// fill. Record the ranges already filled with Filled before calling Serve.
func NewServer(size int64, fill FillFunc) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		size:   size,
		fill:   fill,
		ctx:    ctx,
		cancel: cancel,
		conns:  map[*serverConn]struct{}{},
	}
}

// Serve creates the BlockFill socket of the file at path and serves it. An
// existing socket, left by a previous server, is replaced without removing
// its path, so a client never finds it missing.
func (s *Server) Serve(path string) error {
	path = SocketPath(path)
	l, err := listen(path)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		l.Close()
		return net.ErrClosed
	}
	s.listener = l
	s.path = path
	s.mu.Unlock()
	go s.accept(l)
	return nil
}

func (s *Server) accept(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				log.L.WithError(err).WithField("socket", s.path).Warn("blockfill: accept")
			}
			return
		}
		sc := &serverConn{Conn: c}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			c.Close()
			continue
		}
		filled := append(spans(nil), s.filled...)
		s.conns[sc] = struct{}{}
		s.mu.Unlock()
		for _, r := range filled {
			sc.send(r.start, r.end-r.start)
		}
		if s.OnConnect != nil {
			go s.OnConnect()
		}
		go s.serve(sc)
	}
}

func (s *Server) serve(c *serverConn) {
	ctx, cancel := context.WithCancel(s.ctx)
	defer func() {
		cancel()
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
		c.Close()
	}()
	var b [frameSize]byte
	for {
		off, length, err := readFrame(c, &b)
		if err != nil {
			return
		}
		start := max(off, 0)
		end := s.size
		if length >= 0 && off+length >= off {
			end = min(off+length, s.size)
		}
		if start >= end {
			continue
		}
		go s.request(ctx, c, start, end-start)
	}
}

const (
	minFillRetry = time.Second
	maxFillRetry = 5 * time.Second
)

// request fills a range a client asked for and tells the client, retrying
// failed fills until the client goes away.
func (s *Server) request(ctx context.Context, c *serverConn, off, length int64) {
	retry := minFillRetry
	for {
		err := s.fill(ctx, off, length)
		if err == nil {
			c.send(off, length)
			return
		}
		if ctx.Err() != nil {
			return
		}
		log.G(ctx).WithError(err).WithField("socket", s.path).WithField("offset", off).WithField("length", length).
			Warnf("blockfill: fill failed, retrying in %s", retry)
		select {
		case <-time.After(retry):
		case <-ctx.Done():
			return
		}
		retry = min(2*retry, maxFillRetry)
	}
}

// Filled records that [off, off+length) is filled and tells every connected
// client.
func (s *Server) Filled(off, length int64) {
	s.mu.Lock()
	s.filled.add(off, off+length)
	conns := make([]*serverConn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		c.send(off, length)
	}
}

// Complete removes the socket, tells every client the file is filled and
// closes the connections. The file must be durable before Complete is
// called: a client that finds no socket reads the file directly.
func (s *Server) Complete() error {
	conns, l, path := s.shutdown()
	if l != nil {
		l.Close()
	}
	var err error
	if path != "" {
		if rerr := os.Remove(path); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			err = rerr
		}
	}
	for _, c := range conns {
		c.send(0, s.size)
		c.Close()
	}
	return err
}

// Close stops serving and leaves the socket in place. Clients wait for a
// new server on the same path.
func (s *Server) Close() error {
	conns, l, _ := s.shutdown()
	for _, c := range conns {
		c.Close()
	}
	if l != nil {
		return l.Close()
	}
	return nil
}

func (s *Server) shutdown() ([]*serverConn, net.Listener, string) {
	s.cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, nil, ""
	}
	s.closed = true
	conns := make([]*serverConn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	return conns, s.listener, s.path
}
