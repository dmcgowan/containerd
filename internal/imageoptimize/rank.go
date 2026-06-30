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

package imageoptimize

import "math"

// NoRank is the value returned by a RankFn for paths that should fall
// to the tail of the placement order.  It is math.MaxInt; the
// go-erofs writer treats it as "no preference, place in NID order".
const NoRank = math.MaxInt

// RankFn maps an absolute path (e.g. "/usr/lib/libpython3.so") to a
// placement rank.  Lower rank → earlier data block placement in the
// optimised image.  Paths with no preference return NoRank.
//
// This is exactly the shape the go-erofs WithDataOrder option
// accepts; the optimizer passes a RankFn straight through.
type RankFn func(absPath string) int

// BuildRank converts an ordered list of TraceEvents into a path-rank
// function.  The first time a file is touched by the trace becomes
// its rank; subsequent touches don't lower it (a file touched at
// event #1 stays ranked above one first touched at event #100).
//
// Events are processed in slice order — callers should pass them
// sorted by event_seq (ascending), which is the natural file order
// emitted by `ctrdscope export`.
//
// Returns the rank function plus a stats summary that includes the
// number of unique files ranked.
func BuildRank(layout *FileLayout, events []TraceEvent) (RankFn, RankStats) {
	ranks := make(map[string]int, len(events))
	stats := RankStats{TotalEvents: len(events)}
	next := 0

	for _, ev := range events {
		owners := layout.OwnersInRange(ev.Off, ev.Len)
		if len(owners) == 0 {
			stats.EventsUnmapped++
			continue
		}
		for _, p := range owners {
			if _, ok := ranks[p]; !ok {
				ranks[p] = next
				next++
			}
		}
	}

	stats.RankedFiles = len(ranks)
	stats.TotalFiles = len(layout.AllPaths())

	fn := RankFn(func(p string) int {
		if r, ok := ranks[p]; ok {
			return r
		}
		return NoRank
	})
	return fn, stats
}

// RankStats reports how a trace mapped to the image's file layout.
// Used to surface to the user (and refuse to optimise) when the
// trace barely covers anything.
type RankStats struct {
	// TotalEvents is the number of trace records processed.
	TotalEvents int

	// EventsUnmapped is the number of trace events whose byte
	// range overlapped no known file (typically: events that
	// touched the metadata region only, or fell in chunk-padding).
	EventsUnmapped int

	// RankedFiles is the number of unique files the trace
	// assigned a rank to.  When this is zero, the optimiser should
	// refuse — there's no signal.
	RankedFiles int

	// TotalFiles is the count of regular files the source image
	// contains; used to compute coverage = RankedFiles/TotalFiles.
	TotalFiles int
}

// Coverage returns RankedFiles / TotalFiles as a fraction in [0, 1].
// 0 when the trace ranked no files; 1 when every file in the image
// was touched.  Used as a safety threshold in the optimiser CLI.
func (s RankStats) Coverage() float64 {
	if s.TotalFiles == 0 {
		return 0
	}
	return float64(s.RankedFiles) / float64(s.TotalFiles)
}
