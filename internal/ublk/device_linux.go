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
	"os"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const controlDevPath = "/dev/ublk-control"

// device owns the control-plane state for one ublk block device: the
// /dev/ublk-control file descriptor, the io_uring ring used to issue
// control commands over it, the negotiated device-wide parameters, and the
// per-queue workers driving the data plane.
//
// A device progresses through ADD_DEV -> (open char device) -> SET_PARAMS
// -> (start workers) -> START_DEV, and is torn down in the reverse order by
// close. See close for the fd-ordering constraints that make teardown safe.
type device struct {
	ctrlFD   int
	ctrlRing *ring

	id     int32 // -1 until addDev succeeds
	charFD int
	info   devInfo
	cfg    config

	backend Backend
	workers []*worker
	wg      sync.WaitGroup

	closeOnce sync.Once
	closeErr  error
}

func openControlDevice(backend Backend, cfg config) (*device, error) {
	fd, err := unix.Open(controlDevPath, unix.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", controlDevPath, err)
	}

	// A small, fixed-depth ring is plenty: control commands (add/set-
	// params/start/stop/del) are issued one at a time, serially, never
	// from more than one goroutine.
	cr, err := newControlRing(4)
	if err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("create control ring: %w", err)
	}

	return &device{
		ctrlFD:   fd,
		ctrlRing: cr,
		id:       -1,
		charFD:   -1,
		backend:  backend,
		cfg:      cfg,
	}, nil
}

// addDev issues UBLK_CMD_ADD_DEV, requesting kernel-assigned device
// numbering. On success d.id and d.info are populated with what the kernel
// actually granted (which may differ from the request, e.g. a clamped
// max_io_buf_bytes).
//
// Newer kernels require the ioctl-encoded command number
// (UBLK_U_CMD_ADD_DEV, gated behind the UBLK_F_CMD_IOCTL_ENCODE feature
// flag) rather than the bare legacy command number; we try the modern
// encoding first and fall back automatically so this package works across
// the kernel versions that support ublk at all.
func (d *device) addDev() error {
	info := devInfo{
		NrHWQueues:    d.cfg.nrQueues,
		QueueDepth:    d.cfg.queueDepth,
		MaxIOBufBytes: d.cfg.maxIOBufBytes,
		DevID:         devIDAuto,
		Flags:         featCmdIoctlEncode,
	}

	// The kernel dereferences cmd.Addr (pointing at info) at some point
	// between our Submit and the CQE arriving; from the Go runtime's
	// perspective that pointer is invisible (it travels as a uint64, not
	// a real *T), so GC could otherwise move or free info out from under
	// an in-flight command. Pinning keeps it anchored for that window.
	var pin runtime.Pinner
	pin.Pin(&info)
	defer pin.Unpin()

	cmd := ctrlCmd{
		DevID:   devIDAuto,
		QueueID: queueIDNone,
		Addr:    uint64(uintptr(unsafe.Pointer(&info))),
		Len:     uint16(sizeofDevInfo),
	}

	ublkErr := d.ctrlCommand(uCmdAddDev, &cmd)
	if ublkErr == nil {
		d.cfg.useIoctlEncoding = true
		d.info = info
		d.id = int32(info.DevID)
		return nil
	}

	info.Flags = 0
	cmd.Addr = uint64(uintptr(unsafe.Pointer(&info)))
	if legacyErr := d.ctrlCommand(cmdAddDev, &cmd); legacyErr != nil {
		return fmt.Errorf("ADD_DEV: ioctl-encoded cmd failed (%w), legacy cmd also failed (%w)", ublkErr, legacyErr)
	}
	d.cfg.useIoctlEncoding = false
	d.info = info
	d.id = int32(info.DevID)
	return nil
}

// openCharDev opens the per-device control character node
// (/dev/ublkc<id>) that carries data-plane commands (FETCH_REQ /
// COMMIT_AND_FETCH_REQ). The kernel creates this node asynchronously after
// ADD_DEV returns, so we poll briefly for it to appear.
func (d *device) openCharDev() error {
	path := fmt.Sprintf("/dev/ublkc%d", d.id)
	const (
		attempts = 100
		interval = 10 * time.Millisecond
	)
	var lastErr error
	for i := 0; i < attempts; i++ {
		fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, 0)
		if err == nil {
			d.charFD = fd
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("open %s: %w", path, err)
		}
		lastErr = err
		time.Sleep(interval)
	}
	return fmt.Errorf("%s did not appear after %d attempts: %w", path, attempts, lastErr)
}

// setParams issues UBLK_CMD_SET_PARAMS, declaring the device's block-layer
// geometry (logical/physical block size, max IO size, total size, and
// read-only attribute) to the kernel. Must be called after openCharDev and
// before any worker's FETCH_REQ, and in turn before startDev.
func (d *device) setParams(sizeBytes uint64) error {
	var attrs uint32
	if d.cfg.readOnly {
		attrs |= attrReadOnly
	}

	shift := uint8(bitLen(uint64(d.cfg.logicalBlockSize)) - 1)
	params := ublkParams{
		Len:   uint32(sizeofUblkParams),
		Types: paramTypeBasic,
		Basic: paramBasic{
			Attrs:           attrs,
			LogicalBSShift:  shift,
			PhysicalBSShift: shift,
			IOOptShift:      shift,
			IOMinShift:      shift,
			MaxSectors:      d.cfg.maxIOBufBytes / sectorSize,
			DevSectors:      sizeBytes / sectorSize,
		},
	}

	var pin runtime.Pinner
	pin.Pin(&params)
	defer pin.Unpin()

	cmd := ctrlCmd{
		DevID:   uint32(d.id),
		QueueID: queueIDNone,
		Addr:    uint64(uintptr(unsafe.Pointer(&params))),
		Len:     uint16(sizeofUblkParams),
	}
	return d.ctrlCommand(d.encodedCmd(uCmdSetParams, cmdSetParams), &cmd)
}

// startDev issues UBLK_CMD_START_DEV, handing the kernel our PID (which it
// records as the process responsible for servicing this device) and
// publishing /dev/ublkb<id> for real I/O. Every queue's worker must already
// be blocked in its FETCH_REQ wait before this is called; see worker.run.
func (d *device) startDev() error {
	cmd := ctrlCmd{DevID: uint32(d.id), QueueID: queueIDNone}
	cmd.Data[0] = uint64(os.Getpid())
	return d.ctrlCommand(d.encodedCmd(uCmdStartDev, cmdStartDev), &cmd)
}

// stopDev issues UBLK_CMD_STOP_DEV, part of teardown; see device.close.
func (d *device) stopDev() error {
	cmd := ctrlCmd{DevID: uint32(d.id), QueueID: queueIDNone}
	return d.ctrlCommand(d.encodedCmd(uCmdStopDev, cmdStopDev), &cmd)
}

// delDev issues UBLK_CMD_DEL_DEV. This is backed by the kernel's
// del_gendisk and therefore blocks until every open fd on /dev/ublkb<id>
// has been released — see the ordering requirements documented on
// Device.Close.
func (d *device) delDev() error {
	cmd := ctrlCmd{DevID: uint32(d.id), QueueID: queueIDNone}
	return d.ctrlCommand(d.encodedCmd(uCmdDelDev, cmdDelDev), &cmd)
}

// encodedCmd picks between the ioctl-encoded and legacy control command
// numbers based on which one addDev found the kernel accepts.
func (d *device) encodedCmd(ioctlEncoded, legacy uint32) uint32 {
	if d.cfg.useIoctlEncoding {
		return ioctlEncoded
	}
	return legacy
}

// ctrlCommand issues one control-plane command and blocks for its
// completion. The ublk driver expects the ctrlCmd payload embedded
// directly in the SQE's trailing command area (sqe->cmd), not referenced
// via sqe->addr — a quirk of how IORING_OP_URING_CMD passthrough works, as
// opposed to ordinary read/write SQEs.
func (d *device) ctrlCommand(cmdOp uint32, cmd *ctrlCmd) error {
	sqe := d.ctrlRing.getSQE128()
	if sqe == nil {
		return errors.New("ublk: control ring has no free submission slot")
	}
	sqe.Opcode = ioURingOpUringCmd
	sqe.Fd = int32(d.ctrlFD)
	sqe.Off = uint64(cmdOp) // low 32 bits alias sqe->cmd_op

	raw := (*[sizeofCtrlCmd]byte)(unsafe.Pointer(cmd))
	copy(sqe.Cmd[:], raw[:])

	if _, err := d.ctrlRing.submit(); err != nil {
		return err
	}
	c, err := d.ctrlRing.waitCQE()
	if err != nil {
		return err
	}
	res := c.Res
	d.ctrlRing.advanceCQE()

	if res < 0 {
		return fmt.Errorf("ublk control command 0x%08x: %w", cmdOp, unix.Errno(-res))
	}
	return nil
}

// path returns the block device node (e.g. /dev/ublkb3), valid only after
// addDev has succeeded.
func (d *device) path() string {
	if d.id < 0 {
		return ""
	}
	return fmt.Sprintf("/dev/ublkb%d", d.id)
}

// close tears the device down exactly once, no matter how many times it is
// called; every caller observes the same result. See teardown for the
// actual shutdown sequence.
func (d *device) close() error {
	d.closeOnce.Do(func() {
		d.closeErr = d.teardown()
	})
	return d.closeErr
}

// teardown performs the shutdown sequence, in the order required for it to
// be safe:
//
//  1. Cancel every worker's data-plane ring so a goroutine blocked in
//     waitCQE wakes up and returns from run.
//  2. wg.Wait for all worker goroutines to actually exit — this also
//     establishes happens-before, so step 3 can touch worker state without
//     racing the (now-exited) goroutines that used to own it.
//  3. Release each worker's mmap'd descriptor table and io_uring ring.
//  4. Close the character device fd. This triggers the kernel's
//     ublk_ch_release, which aborts any I/O the driver still considers
//     in-flight — without this, delDev (step 6) could block waiting for
//     I/O that will now never complete.
//  5. STOP_DEV, best-effort (a device that never started successfully may
//     legitimately fail this).
//  6. DEL_DEV, backed by del_gendisk: this blocks until every fd anyone
//     else has open on the block device (the path returned by
//     Device.Path) is released. Callers MUST unmount/close their own
//     consumers of that path before calling Close, or this hangs
//     indefinitely.
//  7. Release the control ring and close the control fd.
func (d *device) teardown() error {
	for _, w := range d.workers {
		w.ioRing.cancel()
	}
	d.wg.Wait()
	for _, w := range d.workers {
		w.release()
	}

	if d.charFD >= 0 {
		_ = unix.Close(d.charFD)
		d.charFD = -1
	}

	_ = d.stopDev()

	var delErr error
	if d.id >= 0 {
		delErr = d.delDev()
	}

	if d.ctrlRing != nil {
		_ = d.ctrlRing.close()
		d.ctrlRing = nil
	}
	if d.ctrlFD >= 0 {
		_ = unix.Close(d.ctrlFD)
		d.ctrlFD = -1
	}
	return delErr
}

// bitLen returns the position (1-based) of v's highest set bit, i.e. the
// smallest n such that v <= 1<<(n-1). Used to turn a power-of-two size
// (e.g. 512 or 4096) into the *Shift form the kernel's basic parameters
// want.
func bitLen(v uint64) int {
	n := 0
	for v > 0 {
		n++
		v >>= 1
	}
	return n
}
