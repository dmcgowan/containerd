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

// Package imageoptimize hosts the building blocks for the
// `ctr images optimize` subcommand: a JSONL trace loader, an
// offset→file resolver over a materialised EROFS image, and a
// ranking helper that converts an access-ordered list of byte ranges
// into a path-rank function suitable for go-erofs's WithDataOrder.
//
// The trace input is the JSONL format emitted by
// `ctrdscope export` — one record per fanotify_fill_request line,
// carrying blob, event_seq, uncompressed (off, len), chunk indices,
// chunk digests, and an index_digest binding the record to a
// specific chunk-index payload.  See
// contrib/ctrdscope/src/export.rs for the schema.
package imageoptimize

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// TraceEvent is one record of the JSONL trace file.
type TraceEvent struct {
	// Blob is the layer digest these ranges belong to.  Multi-blob
	// trace files are common (an image has many layers); the
	// optimizer filters to a single blob at a time.
	Blob string `json:"blob"`

	// IndexDigest, when present, is the chunk-index payload digest.
	// Carrying it on every record lets the optimizer verify the
	// trace was captured against the same chunk grid it now sees.
	IndexDigest string `json:"index_digest,omitempty"`

	// Seq is the per-supervisor monotonic event_seq.  Trace order
	// per blob is by Seq ascending; the optimizer relies on this.
	Seq uint64 `json:"seq"`

	// TSNs is the nanoseconds elapsed since the blob's first event.
	// Optional; the optimizer falls back to Seq when zero.
	TSNs int64 `json:"ts_ns,omitempty"`

	// Off, Len: uncompressed byte range the kernel demanded.
	Off int64 `json:"off"`
	Len int64 `json:"len"`

	// Pid: requesting process (informational only).
	Pid int64 `json:"pid,omitempty"`

	// Chunks / Digests: the chunk indices and their content
	// digests that intersect [Off, Off+Len).  Carried forward
	// directly from the supervisor's fanotify_fill_request log
	// line.  The optimizer does not strictly need these — it
	// re-derives chunk ownership from the new chunk grid — but
	// they're useful for diagnostics and for cross-checks.
	Chunks  []uint32 `json:"chunks,omitempty"`
	Digests []string `json:"digests,omitempty"`
}

// LoadTrace reads a JSONL trace file, optionally filtering by blob
// digest.  Records are returned in file order (== ascending Seq per
// blob, since `ctrdscope export` writes events as it sees them).
//
// `blob == ""` returns events for every blob.
func LoadTrace(path string, blob string) ([]TraceEvent, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("trace: open %s: %w", path, err)
	}
	defer f.Close()
	return loadTraceReader(f, blob)
}

func loadTraceReader(r io.Reader, blob string) ([]TraceEvent, error) {
	scan := bufio.NewScanner(r)
	// Lift the line cap — trace lines with very long chunk/digest
	// arrays can exceed the default 64 KiB.
	scan.Buffer(make([]byte, 1<<16), 4<<20)

	var out []TraceEvent
	line := 0
	for scan.Scan() {
		line++
		raw := scan.Bytes()
		if len(raw) == 0 || raw[0] != '{' {
			continue
		}
		var ev TraceEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return nil, fmt.Errorf("trace: line %d: %w", line, err)
		}
		if ev.Blob == "" {
			continue
		}
		if blob != "" && ev.Blob != blob {
			continue
		}
		out = append(out, ev)
	}
	if err := scan.Err(); err != nil {
		return nil, fmt.Errorf("trace: scan: %w", err)
	}
	return out, nil
}

// ErrEmptyTrace signals a successfully-opened but eventless trace.
// Callers should refuse to optimise blindly on an empty signal —
// without a trace we have no preference, and re-emitting the image
// would just permute it arbitrarily.
var ErrEmptyTrace = errors.New("trace: no events matched the requested blob")
