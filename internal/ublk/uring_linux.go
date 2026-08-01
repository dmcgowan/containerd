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
	"errors"
	"fmt"
	"math/bits"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/unix"
)

// This file implements just enough of io_uring to drive the ublk control
// and data planes: ring setup via io_uring_setup(2), SQE/CQE access via the
// mmap'd shared rings, and submission/completion via io_uring_enter(2).  It
// deliberately does not implement the wider io_uring feature surface (fixed
// buffers, IOPOLL, SQPOLL, etc.) — ublk only needs IORING_OP_URING_CMD
// passthrough plus basic submit/wait.

// ioURingOpUringCmd is IORING_OP_URING_CMD, the opcode used for both the
// ublk control plane (/dev/ublk-control) and the per-queue data plane
// (/dev/ublkcN): the ublk driver defines its entire protocol as io_uring
// "passthrough" commands rather than ordinary read/write SQEs.
const ioURingOpUringCmd = 46

// io_uring_setup(2) flags and mmap offsets (see <linux/io_uring.h>).
const (
	ioURingSetupSQE128    = 1 << 10
	ioURingEnterGetEvents = 1 << 0

	ioURingOffSQRing = 0x00000000
	ioURingOffCQRing = 0x08000000
	ioURingOffSQEs   = 0x10000000
)

// sqe128 is a 128-byte io_uring submission queue entry.  ublk's control and
// FETCH/COMMIT commands need the 128-byte form because the ublk-specific
// command payload (cmd) is larger than the 16 bytes available in a standard
// 64-byte SQE.
type sqe128 struct {
	Opcode      uint8
	Flags       uint8
	Ioprio      uint16
	Fd          int32
	Off         uint64
	Addr        uint64
	Len         uint32
	OpFlags     uint32
	UserData    uint64
	BufIndex    uint16
	Personality uint16
	SpliceFdIn  int32
	Cmd         [80]byte
}

// sqe64 is a standard 64-byte submission queue entry, sufficient for the
// per-IO FETCH_REQ/COMMIT_AND_FETCH_REQ commands (their ublksrv_io_cmd
// payload is only 16 bytes).
type sqe64 struct {
	Opcode      uint8
	Flags       uint8
	Ioprio      uint16
	Fd          int32
	Off         uint64
	Addr        uint64
	Len         uint32
	OpFlags     uint32
	UserData    uint64
	BufIndex    uint16
	Personality uint16
	SpliceFdIn  int32
	Cmd         [16]byte
}

// cqe is a completion queue entry.
type cqe struct {
	UserData uint64
	Res      int32
	Flags    uint32
}

// uringParams mirrors struct io_uring_params passed to io_uring_setup(2).
type uringParams struct {
	SQEntries    uint32
	CQEntries    uint32
	Flags        uint32
	SQThreadCPU  uint32
	SQThreadIdle uint32
	Features     uint32
	WQFd         uint32
	Resv         [3]uint32
	SQOff        sqRingOffsets
	CQOff        cqRingOffsets
}

// sqRingOffsets / cqRingOffsets mirror struct io_sqring_offsets /
// io_cqring_offsets: byte offsets (from the start of each mmap'd region) of
// the ring's control words.
type sqRingOffsets struct {
	Head, Tail, RingMask, RingEntries, Flags, Dropped, Array uint32
	resv1                                                    uint32
	resv2                                                    uint64
}

type cqRingOffsets struct {
	Head, Tail, RingMask, RingEntries, Overflow, CQEs, Flags uint32
	resv1                                                    uint32
	resv2                                                    uint64
}

var (
	sizeofSQE128 = unsafe.Sizeof(sqe128{})
	sizeofSQE64  = unsafe.Sizeof(sqe64{})
	sizeofCQE    = unsafe.Sizeof(cqe{})
)

// errRingCancelled is returned by waitCQE after cancel has been called.
var errRingCancelled = errors.New("ublk: io_uring ring cancelled")

// ring is one io_uring instance: either the shared control-plane ring
// (128-byte SQEs, used for ublk-control commands) or a per-queue data-plane
// ring (64-byte SQEs, used for FETCH_REQ/COMMIT_AND_FETCH_REQ).
//
// ring is not safe for concurrent submission from multiple goroutines; each
// device/queue owns exactly one ring and drives it from a single goroutine
// (the ublk data-plane protocol additionally requires that goroutine to be
// locked to its OS thread — see worker.run).
type ring struct {
	fd int

	// cancelFD/epollFD implement cancellation of a goroutine blocked in
	// waitCQE: closing a ring while a FETCH_REQ is outstanding must wake
	// the blocked io_uring_enter(GETEVENTS) wait so shutdown doesn't hang.
	cancelFD  int
	epollFD   int
	cancelled atomic.Bool

	sqeSize   uintptr
	sqEntries uint32
	cqEntries uint32

	// Pointers into the mmap'd SQ/CQ regions.  These alias mmapSQ/mmapCQ;
	// they must not outlive the mmap (see close).
	sqHead, sqTail, sqMask   *uint32
	sqArray                  unsafe.Pointer
	sqeBase                  unsafe.Pointer
	sqLocalHead, sqLocalTail uint32

	cqHead, cqTail, cqMask *uint32
	cqeBase                unsafe.Pointer

	mmapSQ, mmapCQ, mmapSQEs []byte
}

// newControlRing creates a ring with 128-byte SQEs, sized for the small,
// low-concurrency command stream ublk-control sees (add/set-params/start/
// stop/del).
func newControlRing(entries uint32) (*ring, error) {
	return setupRing(roundUpPow2(entries), ioURingSetupSQE128, sizeofSQE128)
}

// newDataRing creates a ring with standard 64-byte SQEs, sized to the
// queue's I/O depth (each in-flight tag needs a FETCH or COMMIT SQE).
func newDataRing(entries uint32) (*ring, error) {
	return setupRing(roundUpPow2(entries), 0, sizeofSQE64)
}

func setupRing(entries, flags uint32, sqeSize uintptr) (*ring, error) {
	var p uringParams
	p.Flags = flags

	fd, _, errno := unix.Syscall(
		unix.SYS_IO_URING_SETUP,
		uintptr(entries),
		uintptr(unsafe.Pointer(&p)),
		0,
	)
	if errno != 0 {
		return nil, fmt.Errorf("io_uring_setup: %w", errno)
	}

	r := &ring{
		fd:        int(fd),
		cancelFD:  -1,
		epollFD:   -1,
		sqeSize:   sqeSize,
		sqEntries: p.SQEntries,
		cqEntries: p.CQEntries,
	}

	if err := r.mmapRings(&p); err != nil {
		_ = r.close()
		return nil, err
	}
	if err := r.setupCancelFD(); err != nil {
		_ = r.close()
		return nil, err
	}
	return r, nil
}

func (r *ring) mmapRings(p *uringParams) error {
	sqRingSize := int(p.SQOff.Array) + int(r.sqEntries)*4
	cqRingSize := int(p.CQOff.CQEs) + int(r.cqEntries)*int(sizeofCQE)
	sqesSize := int(r.sqEntries) * int(r.sqeSize)

	var err error
	r.mmapSQ, err = unix.Mmap(r.fd, ioURingOffSQRing, sqRingSize,
		unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED|unix.MAP_POPULATE)
	if err != nil {
		return fmt.Errorf("mmap SQ ring: %w", err)
	}
	r.mmapCQ, err = unix.Mmap(r.fd, ioURingOffCQRing, cqRingSize,
		unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED|unix.MAP_POPULATE)
	if err != nil {
		return fmt.Errorf("mmap CQ ring: %w", err)
	}
	r.mmapSQEs, err = unix.Mmap(r.fd, ioURingOffSQEs, sqesSize,
		unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED|unix.MAP_POPULATE)
	if err != nil {
		return fmt.Errorf("mmap SQEs: %w", err)
	}

	sqBase := unsafe.Pointer(&r.mmapSQ[0])
	r.sqHead = (*uint32)(unsafe.Add(sqBase, p.SQOff.Head))
	r.sqTail = (*uint32)(unsafe.Add(sqBase, p.SQOff.Tail))
	r.sqMask = (*uint32)(unsafe.Add(sqBase, p.SQOff.RingMask))
	r.sqArray = unsafe.Add(sqBase, p.SQOff.Array)

	cqBase := unsafe.Pointer(&r.mmapCQ[0])
	r.cqHead = (*uint32)(unsafe.Add(cqBase, p.CQOff.Head))
	r.cqTail = (*uint32)(unsafe.Add(cqBase, p.CQOff.Tail))
	r.cqMask = (*uint32)(unsafe.Add(cqBase, p.CQOff.RingMask))
	r.cqeBase = unsafe.Add(cqBase, p.CQOff.CQEs)

	r.sqeBase = unsafe.Pointer(&r.mmapSQEs[0])
	return nil
}

// setupCancelFD wires an eventfd into an epoll set alongside the ring's own
// fd, so cancel() can wake a goroutine blocked in waitCQE without needing
// the kernel to deliver a real completion.
func (r *ring) setupCancelFD() error {
	efd, err := unix.Eventfd(0, unix.EFD_CLOEXEC)
	if err != nil {
		return fmt.Errorf("eventfd: %w", err)
	}
	r.cancelFD = efd

	epfd, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if err != nil {
		return fmt.Errorf("epoll_create1: %w", err)
	}
	r.epollFD = epfd

	for _, fd := range [2]int{r.fd, r.cancelFD} {
		ev := unix.EpollEvent{Events: unix.EPOLLIN, Fd: int32(fd)}
		if err := unix.EpollCtl(r.epollFD, unix.EPOLL_CTL_ADD, fd, &ev); err != nil {
			return fmt.Errorf("epoll_ctl: %w", err)
		}
	}
	return nil
}

// cancel makes every subsequent (and any currently-blocked) call to waitCQE
// return errRingCancelled.  Safe to call concurrently with waitCQE; safe to
// call more than once.
func (r *ring) cancel() {
	r.cancelled.Store(true)
	if r.cancelFD >= 0 {
		var one uint64 = 1
		_, _ = unix.Write(r.cancelFD, (*[8]byte)(unsafe.Pointer(&one))[:])
	}
}

// close releases all ring resources: mmap regions, the eventfd/epoll pair,
// and the io_uring fd itself.
func (r *ring) close() error {
	var errs []error
	for _, m := range [3][]byte{r.mmapSQ, r.mmapCQ, r.mmapSQEs} {
		if m != nil {
			if err := unix.Munmap(m); err != nil {
				errs = append(errs, err)
			}
		}
	}
	for _, fd := range [3]*int{&r.epollFD, &r.cancelFD, &r.fd} {
		if *fd >= 0 {
			if err := unix.Close(*fd); err != nil {
				errs = append(errs, err)
			}
			*fd = -1
		}
	}
	return errors.Join(errs...)
}

// nextSQEPtr claims the next free submission-queue slot and returns a
// pointer to it (unpopulated), or nil if the local pending-submission
// window is full.  It refreshes its view of the kernel-owned head if the
// cached one appears stale.
func (r *ring) nextSQEPtr() unsafe.Pointer {
	head := r.sqLocalHead
	tail := r.sqLocalTail
	if tail-head >= r.sqEntries {
		head = atomic.LoadUint32(r.sqHead)
		r.sqLocalHead = head
		if tail-head >= r.sqEntries {
			return nil
		}
	}
	idx := tail & atomic.LoadUint32(r.sqMask)
	r.sqLocalTail++
	return unsafe.Add(r.sqeBase, uintptr(idx)*r.sqeSize)
}

// getSQE128 returns a zeroed 128-byte SQE to populate, or nil if the ring's
// pending-submission window is full.
func (r *ring) getSQE128() *sqe128 {
	p := r.nextSQEPtr()
	if p == nil {
		return nil
	}
	e := (*sqe128)(p)
	*e = sqe128{}
	return e
}

// getSQE64 returns a zeroed 64-byte SQE to populate, or nil if full.
func (r *ring) getSQE64() *sqe64 {
	p := r.nextSQEPtr()
	if p == nil {
		return nil
	}
	e := (*sqe64)(p)
	*e = sqe64{}
	return e
}

// publishSQEs makes every SQE obtained via getSQE{64,128} since the last
// call visible to the kernel by writing their indices into the SQ array and
// bumping the shared tail.  Returns the number of entries published.
func (r *ring) publishSQEs() uint32 {
	head := r.sqLocalHead
	tail := r.sqLocalTail
	count := tail - head
	if count == 0 {
		return 0
	}
	mask := atomic.LoadUint32(r.sqMask)
	for i := range count {
		idx := (head + i) & mask
		*(*uint32)(unsafe.Add(r.sqArray, uintptr(idx)*4)) = idx
	}
	atomic.StoreUint32(r.sqTail, tail)
	r.sqLocalHead = tail
	return count
}

// submit publishes pending SQEs to the kernel without waiting for
// completions.
func (r *ring) submit() (int, error) {
	n := r.publishSQEs()
	if n == 0 {
		return 0, nil
	}
	ret, _, errno := unix.Syscall6(unix.SYS_IO_URING_ENTER,
		uintptr(r.fd), uintptr(n), 0, 0, 0, 0)
	if errno != 0 {
		return 0, fmt.Errorf("io_uring_enter(submit): %w", errno)
	}
	return int(ret), nil
}

// submitAndWait publishes pending SQEs and asks the kernel to process at
// least one completion's worth of task work before returning.  ublk's
// FETCH_REQ SQEs are processed as task work, so the very first submission
// on a queue's ring must use this (not submit) — otherwise the kernel may
// not have registered the FETCH before ublk_ctrl START_DEV races ahead.
func (r *ring) submitAndWait() (int, error) {
	n := r.publishSQEs()
	ret, _, errno := unix.Syscall6(unix.SYS_IO_URING_ENTER,
		uintptr(r.fd), uintptr(n), 0, ioURingEnterGetEvents, 0, 0)
	if errno != 0 {
		return 0, fmt.Errorf("io_uring_enter(submit+wait): %w", errno)
	}
	return int(ret), nil
}

// waitCQE blocks until a completion is available or the ring is cancelled.
//
// The cancelled flag is checked at the very top of the loop — not only
// inside the epoll_wait branch — because a queue under continuous load
// never observes head==tail (the kernel always has another completion
// ready), so a check gated behind epoll_wait alone could starve
// cancellation indefinitely.
func (r *ring) waitCQE() (*cqe, error) {
	var events [2]unix.EpollEvent
	for {
		if r.cancelled.Load() {
			return nil, errRingCancelled
		}
		head := atomic.LoadUint32(r.cqHead)
		tail := atomic.LoadUint32(r.cqTail)
		if head != tail {
			idx := head & atomic.LoadUint32(r.cqMask)
			return (*cqe)(unsafe.Add(r.cqeBase, uintptr(idx)*sizeofCQE)), nil
		}
		n, err := unix.EpollWait(r.epollFD, events[:], -1)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return nil, fmt.Errorf("epoll_wait: %w", err)
		}
		for i := range n {
			//nolint:gosec // G602: n is EpollWait's return count, always <= len(events) ([2]unix.EpollEvent)
			if events[i].Fd == int32(r.cancelFD) {
				return nil, errRingCancelled
			}
		}
	}
}

// peekCQE returns the next completion without blocking, or nil if none is
// available.  Used to drain a burst of completions delivered by a single
// io_uring_enter wakeup before re-entering the kernel.
func (r *ring) peekCQE() *cqe {
	head := atomic.LoadUint32(r.cqHead)
	tail := atomic.LoadUint32(r.cqTail)
	if head == tail {
		return nil
	}
	idx := head & atomic.LoadUint32(r.cqMask)
	return (*cqe)(unsafe.Add(r.cqeBase, uintptr(idx)*sizeofCQE))
}

// advanceCQE marks the completion returned by the most recent
// waitCQE/peekCQE as consumed.
func (r *ring) advanceCQE() {
	atomic.AddUint32(r.cqHead, 1)
}

// roundUpPow2 rounds v up to the next power of two (minimum 1); io_uring
// requires ring sizes to be a power of two.
func roundUpPow2(v uint32) uint32 {
	if v <= 1 {
		return 1
	}
	return 1 << bits.Len32(v-1)
}
