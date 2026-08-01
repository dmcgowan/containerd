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

// Package ublk exposes Linux's ublk driver, which lets a userspace process
// serve reads and writes for a real block device (/dev/ublkbN) without a
// kernel driver of its own. It's a pure-Go implementation driving the
// io_uring-based ublk protocol directly (raw io_uring_setup/io_uring_enter
// syscalls, no cgo, no external ublk library).
//
// # Why ublk
//
// Loopback devices (losetup) read and write their backing file directly
// from the kernel's own I/O path (see loop.c's lo_rw_aio), bypassing the
// fsnotify/fanotify permission hooks a lazy-loading daemon would otherwise
// rely on to fault in missing data on demand. ublk, by contrast, hands
// every read and write to a userspace callback (Backend) before it
// completes, making it possible to lazily fetch and dm-verity-verify data
// the first time it's touched, exactly like a network block device (NBD)
// but without a socket in the path.
//
// # Kernel requirements
//
// Requires CONFIG_BLK_DEV_UBLK and a loaded ublk_drv module (modprobe
// ublk_drv), which creates /dev/ublk-control. This package has been
// validated against the ublk UAPI as shipped in Linux 6.x/7.x kernel
// headers; struct layouts and command encodings are fixed by the kernel's
// userspace ABI and checked in ublk_linux_abi_test.go.
//
// # Attribution
//
// This implementation was written from scratch against the kernel UAPI
// header (linux/ublk_cmd.h) and general io_uring documentation. Its
// package shape (control-plane/data-plane split, Backend interface) was
// informed by reading github.com/e2b-dev/ublk-go, a small Apache-2.0
// licensed Go ublk client; no code from that project is reproduced here.
package ublk

import (
	"errors"
	"fmt"
	"io"
	"math/bits"
	"reflect"
)

// Backend is the storage a Device reads from and writes to. Its ReadAt and
// WriteAt methods must tolerate concurrent calls on disjoint byte ranges,
// matching the ordinary io.ReaderAt/io.WriterAt contract — Device will call
// into a multi-queue Backend from as many goroutines as there are hardware
// queues (see WithQueues).
type Backend interface {
	io.ReaderAt
	io.WriterAt
}

// Default configuration, chosen to match common loop/NBD defaults: a single
// queue, 128 requests deep, 512-byte logical blocks, and a 128KiB max I/O
// size (256 sectors) — comfortably above a single 4096-byte dm-verity data
// block.
const (
	defaultQueueDepth       = 128
	defaultMaxIOSectors     = 256 // 256 * 512 = 128KiB
	defaultLogicalBlockSize = 512
)

// config holds every knob New's Options can adjust, plus the runtime state
// (useIoctlEncoding) that addDev discovers rather than a caller sets.
type config struct {
	nrQueues         uint16
	queueDepth       uint16
	maxIOBufBytes    uint32
	logicalBlockSize uint32
	readOnly         bool

	useIoctlEncoding bool
}

func defaultConfig() config {
	return config{
		nrQueues:         1,
		queueDepth:       defaultQueueDepth,
		maxIOBufBytes:    defaultMaxIOSectors * sectorSize,
		logicalBlockSize: defaultLogicalBlockSize,
	}
}

// Option configures a Device at creation time. See With* functions.
type Option func(*config)

// WithQueues sets the number of hardware queues (parallel worker
// goroutines, each with its own io_uring ring) servicing the device.
// Defaults to 1. Higher values let more I/Os be in flight concurrently,
// serviced by different goroutines, at the cost of one OS thread pinned
// per queue (see the package-level note on worker.run's threading
// requirement).
func WithQueues(n uint16) Option {
	return func(c *config) { c.nrQueues = n }
}

// WithQueueDepth sets how many I/Os may be outstanding at once per queue
// (default 128). The kernel caps this at 4096 (UBLK_MAX_QUEUE_DEPTH).
func WithQueueDepth(n uint16) Option {
	return func(c *config) { c.queueDepth = n }
}

// WithMaxIOSize sets the largest single I/O, in bytes, the device will
// negotiate with the kernel (default 128KiB). Must be a positive multiple
// of 512; larger values let the block layer merge more work into each
// request, at the cost of a larger per-tag buffer allocation
// (queueDepth * nrQueues buffers of this size are allocated up front).
func WithMaxIOSize(bytes uint32) Option {
	return func(c *config) { c.maxIOBufBytes = bytes }
}

// WithLogicalBlockSize sets the device's logical (and physical) block size
// in bytes (default 512). Must be a power of two. Backends that require
// I/O aligned to a specific granularity — dm-verity's default 4096-byte
// data block, for instance — should set this to match so the block layer
// never generates a sub-block request.
func WithLogicalBlockSize(bytes uint32) Option {
	return func(c *config) { c.logicalBlockSize = bytes }
}

// WithReadOnly marks the device read-only at the block-layer level: the
// kernel will fail writes before they ever reach Backend.WriteAt.
func WithReadOnly() Option {
	return func(c *config) { c.readOnly = true }
}

func (c config) validate(size uint64) error {
	switch {
	case c.nrQueues == 0:
		return errors.New("queue count must be > 0")
	case c.queueDepth == 0 || c.queueDepth > maxQueueDepth:
		return fmt.Errorf("queue depth must be in [1, %d]", maxQueueDepth)
	case c.maxIOBufBytes == 0 || c.maxIOBufBytes%sectorSize != 0:
		return errors.New("max IO size must be a positive multiple of 512")
	case c.logicalBlockSize < sectorSize || bits.OnesCount32(c.logicalBlockSize) != 1:
		return fmt.Errorf("logical block size must be a power of two >= %d", sectorSize)
	case size == 0 || size%uint64(c.logicalBlockSize) != 0:
		return fmt.Errorf("size must be a positive multiple of the logical block size (%d)", c.logicalBlockSize)
	}
	return nil
}

// Info describes a Device's negotiated geometry: the values actually in
// effect, which may differ from what was requested (the kernel is free to
// clamp, e.g., max I/O size).
type Info struct {
	Path             string
	Size             uint64
	NrQueues         uint16
	QueueDepth       uint16
	LogicalBlockSize uint32
	MaxIOSize        uint32
	ReadOnly         bool
}

// Device is a running ublk block device. Create one with New; call Close
// to stop and remove it.
type Device struct {
	d    *device
	info Info
}

// New creates and starts a ublk block device of the given size (bytes),
// backed by backend. size must be a positive multiple of the (possibly
// Option-configured) logical block size. The returned Device's block node
// is immediately usable at Device.Path().
//
// The device is fully torn down if any step fails; callers only need to
// call Close on success.
func New(backend Backend, size uint64, opts ...Option) (*Device, error) {
	if isNilBackend(backend) {
		return nil, errors.New("ublk: backend must not be nil")
	}
	cfg := defaultConfig()
	for _, opt := range opts {
		opt(&cfg)
	}
	if err := cfg.validate(size); err != nil {
		return nil, fmt.Errorf("ublk: %w", err)
	}

	dev, err := openControlDevice(backend, cfg)
	if err != nil {
		return nil, fmt.Errorf("ublk: %w", err)
	}
	abort := func(err error) (*Device, error) {
		_ = dev.close()
		return nil, fmt.Errorf("ublk: %w", err)
	}

	if err := dev.addDev(); err != nil {
		return abort(fmt.Errorf("add device: %w", err))
	}

	bufSize := int(dev.info.MaxIOBufBytes)
	if bufSize == 0 {
		bufSize = int(cfg.maxIOBufBytes)
	}
	nrQueues := dev.info.NrHWQueues
	queueDepth := dev.info.QueueDepth

	if err := dev.openCharDev(); err != nil {
		return abort(fmt.Errorf("open char device: %w", err))
	}
	if err := dev.setParams(size); err != nil {
		return abort(fmt.Errorf("set params: %w", err))
	}

	workers := make([]*worker, nrQueues)
	for qid := uint16(0); qid < nrQueues; qid++ {
		w := newWorker(dev, qid, queueDepth, bufSize)
		if err := w.init(); err != nil {
			return abort(fmt.Errorf("init queue %d: %w", qid, err))
		}
		workers[qid] = w
	}
	dev.workers = workers

	ready := make(chan error, len(workers))
	for _, w := range workers {
		dev.wg.Add(1)
		go w.run(ready)
	}
	for range workers {
		if err := <-ready; err != nil {
			return abort(fmt.Errorf("start queue worker: %w", err))
		}
	}

	if err := dev.startDev(); err != nil {
		return abort(fmt.Errorf("start device: %w", err))
	}

	return &Device{
		d: dev,
		info: Info{
			Path:             dev.path(),
			Size:             size,
			NrQueues:         nrQueues,
			QueueDepth:       queueDepth,
			LogicalBlockSize: cfg.logicalBlockSize,
			MaxIOSize:        uint32(bufSize),
			ReadOnly:         cfg.readOnly,
		},
	}, nil
}

// Path returns the block device node (e.g. "/dev/ublkb3") callers should
// open, mount, or otherwise treat as a normal block device.
func (dev *Device) Path() string { return dev.info.Path }

// Info returns the device's negotiated geometry.
func (dev *Device) Info() Info { return dev.info }

// Close stops and removes the device, releasing all resources.
//
// The caller MUST close every fd it has open on the path returned by
// Path (and unmount any filesystem mounted from it) before calling Close:
// Close issues UBLK_CMD_DEL_DEV, which the kernel implements via
// del_gendisk, and del_gendisk blocks until the block device's open count
// drops to zero. A leaked fd or forgotten unmount makes Close hang
// forever.
//
// Close is safe to call more than once and from multiple goroutines; only
// the first call does real work, and all callers observe its result.
func (dev *Device) Close() error {
	return dev.d.close()
}

// isNilBackend reports whether backend is nil, including the common gotcha
// of a non-nil interface value wrapping a nil pointer (e.g. a (*T)(nil)
// stored in a Backend variable) — such a value would panic on first use
// rather than being caught by a plain `backend == nil` check.
func isNilBackend(backend Backend) bool {
	if backend == nil {
		return true
	}
	v := reflect.ValueOf(backend)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}
