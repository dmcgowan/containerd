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

// Package blockfill implements BlockFill, the protocol for reading a file
// that is filled lazily by another process. See docs/blockfill.md.
//
// The filling process serves a unix socket next to each incomplete file, at
// the file's path with SocketSuffix appended. A client connects to the
// socket and reads the file directly, asking for the ranges it needs. All
// messages are 16 bytes, two little-endian uint64 values: an offset and a
// length.
//
//   - On connect, the server sends every range already filled.
//   - The client sends a range it needs. It may send any number of ranges
//     without waiting.
//   - The server sends a range once it is filled: each range a client asked
//     for, and any other range filled while the client is connected.
//   - When the whole file is filled, the server removes the socket, sends
//     the range 0 to the file size and closes the connections.
//
// A missing socket means the file is complete. A socket that refuses
// connections, or a connection that ends before the file is complete, means
// the server is restarting: the client reconnects and asks again for the
// ranges it still needs. A fill that fails is retried by the server; the
// client waits.
package blockfill

import (
	"encoding/binary"
	"io"
	"slices"
)

// Option marks a mount whose source is filled lazily through BlockFill.
const Option = "X-containerd.blockfill"

// SocketSuffix is appended to the path of a lazily filled file to name its
// BlockFill socket.
const SocketSuffix = ".blockfill"

// SocketPath returns the BlockFill socket of the file at path.
func SocketPath(path string) string {
	return path + SocketSuffix
}

// Enabled reports whether mount options mark the source as filled through
// BlockFill.
func Enabled(options []string) bool {
	return slices.Contains(options, Option)
}

const frameSize = 16

func putFrame(b *[frameSize]byte, off, length int64) {
	binary.LittleEndian.PutUint64(b[:8], uint64(off))
	binary.LittleEndian.PutUint64(b[8:], uint64(length))
}

func readFrame(r io.Reader, b *[frameSize]byte) (off, length int64, err error) {
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, 0, err
	}
	return int64(binary.LittleEndian.Uint64(b[:8])), int64(binary.LittleEndian.Uint64(b[8:])), nil
}

// span is the half-open byte range [start, end).
type span struct{ start, end int64 }

// spans is a sorted set of disjoint, non-adjacent byte ranges.
type spans []span

func (s *spans) add(start, end int64) {
	if start >= end {
		return
	}
	set := *s
	// First range ending at or after start.
	i, _ := slices.BinarySearchFunc(set, start, func(r span, v int64) int {
		if r.end < v {
			return -1
		}
		return 1
	})
	j := i
	for j < len(set) && set[j].start <= end {
		start = min(start, set[j].start)
		end = max(end, set[j].end)
		j++
	}
	*s = slices.Replace(set, i, j, span{start, end})
}

func (s spans) covers(start, end int64) bool {
	if start >= end {
		return true
	}
	i, _ := slices.BinarySearchFunc(s, start, func(r span, v int64) int {
		if r.end <= v {
			return -1
		}
		return 1
	})
	return i < len(s) && s[i].start <= start && s[i].end >= end
}
