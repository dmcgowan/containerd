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

package ublk

import (
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// worker drives the data plane for exactly one hardware queue: it owns that
// queue's io_uring ring, its mmap'd (kernel-populated, read-only) I/O
// descriptor table, and the per-tag I/O buffers the kernel reads from /
// writes into.
//
// Devices configured with more than one queue (see WithQueues) run one
// worker per queue, each on its own locked OS thread; every queue is
// otherwise independent, so this design lets multiple in-flight requests
// be serviced concurrently without any locking between workers. The shared
// Backend is trusted to handle concurrent ReadAt/WriteAt on disjoint
// ranges, per the io.ReaderAt/io.WriterAt contracts.
type worker struct {
	dev     *device
	qid     uint16
	depth   uint16
	bufSize int

	ioRing  *ring
	descs   []byte // mmap'd, read-only, kernel-populated ioDesc array
	bufPool []byte // one bufSize-aligned slab, sliced into per-tag buffers
	bufs    [][]byte
}

func newWorker(dev *device, qid, depth uint16, bufSize int) *worker {
	return &worker{dev: dev, qid: qid, depth: depth, bufSize: bufSize}
}

// init prepares the queue for service: opens its data-plane ring, maps its
// descriptor table, allocates its I/O buffers, and queues (but does not yet
// submit) one FETCH_REQ per tag. Call run afterward to submit and enter the
// service loop.
func (w *worker) init() (err error) {
	w.ioRing, err = newDataRing(uint32(w.depth))
	if err != nil {
		return err
	}
	if err = w.mapDescriptors(); err != nil {
		w.release()
		return err
	}
	w.allocateBuffers()
	for tag := uint16(0); tag < w.depth; tag++ {
		w.queueFetch(tag)
	}
	return nil
}

// run submits this queue's initial FETCH_REQ batch and then services I/O
// until the ring is cancelled (see device.close) or a fatal ring error
// occurs. ready receives a single value: nil once the worker is
// provably blocked waiting for kernel completions, or a non-nil error if
// setup failed.
//
// Two protocol requirements shape this function's structure:
//
//  1. The ublk kernel driver processes a queued FETCH_REQ as io_uring task
//     work, which only runs while this thread is inside the
//     io_uring_enter(2) wait — so submission and waiting must happen from
//     the same goroutine, and that goroutine must be pinned to its OS
//     thread (an idle Go scheduler could otherwise migrate the
//     io_uring_enter call to a different kernel thread mid-wait).
//  2. The device-wide START_DEV control command must not be issued until
//     every queue's FETCH_REQ batch has actually reached the kernel;
//     otherwise the first real I/O can arrive before there's anywhere to
//     dispatch it. We therefore signal readiness only after
//     submitAndWait's io_uring_enter call has returned, and — per point 1
//     — we do that signalling from a second goroutine so this one can
//     re-enter waitCQE without delay.
func (w *worker) run(ready chan<- error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer w.dev.wg.Done()

	if _, err := w.ioRing.submitAndWait(); err != nil {
		ready <- err
		return
	}
	go func() { ready <- nil }()

	for {
		c, err := w.ioRing.waitCQE()
		if err != nil {
			return
		}

		// Drain every completion already available before re-entering
		// the kernel: each one both frees a submission slot and needs
		// its own COMMIT_AND_FETCH_REQ queued in response.
		for {
			tag := uint16(c.UserData)
			res := c.Res
			w.ioRing.advanceCQE()

			if res < 0 {
				// A negative FETCH/COMMIT completion means the
				// kernel is tearing this queue down (e.g. the
				// device is being deleted); nothing productive
				// remains for this worker to do.
				return
			}

			result := w.service(tag)
			w.queueCommitAndFetch(tag, result)

			c = w.ioRing.peekCQE()
			if c == nil {
				break
			}
		}

		if _, err := w.ioRing.submit(); err != nil {
			return
		}
	}
}

// mapDescriptors mmaps this queue's slice of the kernel-maintained I/O
// descriptor table. The table is shared memory the kernel writes and we
// only read: each FETCH_REQ completion tells us which tag was assigned an
// I/O, and the corresponding descriptor entry (populated before the
// completion posts) describes that I/O's operation, sector range, and
// target buffer address.
func (w *worker) mapDescriptors() error {
	size := int(w.depth) * int(sizeofIODesc)
	// Every queue's descriptor region is reserved at a fixed stride of
	// maxQueueDepth (the kernel's tag-space width), regardless of the
	// depth actually negotiated for that queue.
	off := int64(w.qid) * int64(maxQueueDepth) * int64(sizeofIODesc)

	data, err := unix.Mmap(w.dev.charFD, off, size,
		unix.PROT_READ, unix.MAP_SHARED|unix.MAP_POPULATE)
	if err != nil {
		return err
	}
	w.descs = data
	return nil
}

// allocateBuffers carves w.depth buffers of bufSize bytes each out of one
// page-aligned allocation. Page alignment matters for O_DIRECT-capable
// backends and keeps each tag's buffer from sharing a cache line with its
// neighbors.
func (w *worker) allocateBuffers() {
	const pageSize = 4096
	total := int(w.depth) * w.bufSize
	w.bufPool = alignedBuffer(total, pageSize)
	w.bufs = make([][]byte, w.depth)
	for i := range w.bufs {
		start := i * w.bufSize
		w.bufs[i] = w.bufPool[start : start+w.bufSize]
	}
}

// service performs the actual read or write for tag against the backend,
// returning the ublk result code to report back to the kernel (bytes
// transferred, or a negative errno).
func (w *worker) service(tag uint16) int32 {
	d := w.descriptor(tag)
	length := int(d.NrSectors) * sectorSize
	if length > w.bufSize {
		return -int32(unix.EIO)
	}
	if length == 0 {
		return 0
	}
	offset := int64(d.StartSector) * sectorSize
	buf := w.bufs[tag][:length]

	var n int
	var err error
	switch d.op() {
	case ioOpRead:
		n, err = w.dev.backend.ReadAt(buf, offset)
	case ioOpWrite:
		n, err = w.dev.backend.WriteAt(buf, offset)
	default:
		return -int32(unix.EOPNOTSUPP)
	}
	if err != nil || n != length {
		return -int32(unix.EIO)
	}
	return int32(n)
}

// queueFetch stages a FETCH_REQ for tag: a request to be handed the next
// I/O the kernel assigns to this (queue, tag) pair, delivered into that
// tag's dedicated buffer. Staged commands are not visible to the kernel
// until the ring is submitted.
func (w *worker) queueFetch(tag uint16) {
	w.stageIOCmd(tag, uIOFetchReq, ioCmd{
		QID:  w.qid,
		Tag:  tag,
		Addr: bufferAddr(w.bufs[tag]),
	})
}

// queueCommitAndFetch stages a COMMIT_AND_FETCH_REQ for tag: it reports
// result for the I/O we just serviced and, in the same command, re-arms
// tag to receive whatever I/O the kernel assigns to it next.
func (w *worker) queueCommitAndFetch(tag uint16, result int32) {
	w.stageIOCmd(tag, uIOCommitAndFetchReq, ioCmd{
		QID:    w.qid,
		Tag:    tag,
		Result: result,
		Addr:   bufferAddr(w.bufs[tag]),
	})
}

func (w *worker) stageIOCmd(tag uint16, cmdOp uint32, cmd ioCmd) {
	sqe := w.ioRing.getSQE64()
	if sqe == nil {
		// The ring was sized to depth entries and we never have more
		// than depth tags outstanding, so this would indicate an
		// accounting bug rather than a recoverable condition; drop
		// the command rather than crash, the tag will simply not be
		// re-armed (surfacing as reduced throughput, not corruption).
		return
	}
	sqe.Opcode = ioURingOpUringCmd
	sqe.Fd = int32(w.dev.charFD)
	sqe.Off = uint64(cmdOp)
	sqe.UserData = uint64(tag)

	raw := (*[sizeofIOCmd]byte)(unsafe.Pointer(&cmd))
	copy(sqe.Cmd[:], raw[:])
}

func (w *worker) descriptor(tag uint16) *ioDesc {
	off := uintptr(tag) * sizeofIODesc
	return (*ioDesc)(unsafe.Pointer(&w.descs[off]))
}

// release frees resources this worker owns. Must only be called before
// run has been started, or after it has returned (device.close guarantees
// the latter via wg.Wait before calling release) — concurrent use of descs/
// ioRing from a still-running worker goroutine would race.
func (w *worker) release() {
	if w.descs != nil {
		_ = unix.Munmap(w.descs)
		w.descs = nil
	}
	if w.ioRing != nil {
		_ = w.ioRing.close()
		w.ioRing = nil
	}
}

// bufferAddr returns buf's base address as the raw integer the kernel
// expects in ioCmd.Addr. Buffers are allocated once in allocateBuffers and
// held live for the worker's entire lifetime (referenced by w.bufs), so
// there is no pinning concern here as there is for the short-lived control
// command payloads in device.go: the GC will not move or collect memory
// still reachable from a live slice.
func bufferAddr(buf []byte) uint64 {
	return uint64(uintptr(unsafe.Pointer(&buf[0])))
}

// alignedBuffer returns a size-byte slice whose first byte lands on an
// align-byte boundary, carved out of a slightly larger backing allocation.
func alignedBuffer(size, align int) []byte {
	raw := make([]byte, size+align)
	addr := uintptr(unsafe.Pointer(&raw[0]))
	pad := (uintptr(align) - addr%uintptr(align)) % uintptr(align)
	return raw[pad : pad+uintptr(size)]
}
