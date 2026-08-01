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
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/containerd/containerd/v2/pkg/testutil"
)

// requiresUblk skips the test unless running as root with the ublk_drv
// kernel module loaded (i.e. /dev/ublk-control exists and is openable).
// These tests create and tear down real block devices under
// /dev/ublkbN, so they need both privileges the CI/dev environment may
// not always have.
func requiresUblk(t *testing.T) {
	t.Helper()
	testutil.RequiresRoot(t)
	fd, err := unix.Open(controlDevPath, unix.O_RDWR, 0)
	if err != nil {
		t.Skipf("%s unavailable (ublk_drv not loaded?): %v", controlDevPath, err)
	}
	_ = unix.Close(fd)
}

// memBackend is a trivial in-memory Backend used to test the ublk data
// path in isolation from any real storage: reads/writes are just slice
// accesses guarded by a mutex, so any corruption observed in a test is
// attributable to this package's kernel-facing plumbing, not the backend.
type memBackend struct {
	mu   sync.Mutex
	data []byte
}

func newMemBackend(size int) *memBackend {
	return &memBackend{data: make([]byte, size)}
}

func (b *memBackend) ReadAt(p []byte, off int64) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if off < 0 || off >= int64(len(b.data)) {
		return 0, io.EOF
	}
	n := copy(p, b.data[off:])
	return n, nil
}

func (b *memBackend) WriteAt(p []byte, off int64) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := copy(b.data[off:], p)
	return n, nil
}

// closeWithTimeout calls dev.Close in a goroutine and fails the test if it
// doesn't return promptly. A Device.Close that hangs (e.g. because a
// caller forgot to close an fd on the block device first) would otherwise
// wedge the whole test binary.
func closeWithTimeout(t *testing.T, dev *Device) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- dev.Close() }()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Device.Close did not return within 10s")
	}
}

func TestDeviceReadWriteRoundtrip(t *testing.T) {
	requiresUblk(t)

	const size = 4 << 20 // 4 MiB
	backend := newMemBackend(size)
	dev, err := New(backend, size)
	require.NoError(t, err)
	defer closeWithTimeout(t, dev)

	f, err := os.OpenFile(dev.Path(), os.O_RDWR, 0)
	require.NoError(t, err)
	defer f.Close()

	want := make([]byte, 65536)
	_, err = rand.Read(want)
	require.NoError(t, err)

	const writeOff = 128 * 1024
	_, err = f.WriteAt(want, writeOff)
	require.NoError(t, err)
	// Writes to a block device go through the page cache; Sync forces
	// writeback so the assertion below (which inspects the backend
	// directly, bypassing the device) isn't racing the kernel's
	// asynchronous flush.
	require.NoError(t, f.Sync())

	got := make([]byte, len(want))
	_, err = f.ReadAt(got, writeOff)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(want, got), "data read back does not match what was written")

	// And confirm it actually reached the backend, not just some page
	// cache layer above the block device.
	backend.mu.Lock()
	backendCopy := append([]byte(nil), backend.data[writeOff:writeOff+len(want)]...)
	backend.mu.Unlock()
	assert.True(t, bytes.Equal(want, backendCopy), "backend does not contain the written data")
}

func TestDeviceReadsZerosBeforeAnyWrite(t *testing.T) {
	requiresUblk(t)

	const size = 1 << 20
	dev, err := New(newMemBackend(size), size)
	require.NoError(t, err)
	defer closeWithTimeout(t, dev)

	f, err := os.OpenFile(dev.Path(), os.O_RDONLY, 0)
	require.NoError(t, err)
	defer f.Close()

	buf := make([]byte, 8192)
	_, err = f.ReadAt(buf, 4096)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(buf, make([]byte, len(buf))))
}

func TestDeviceReadOnly(t *testing.T) {
	requiresUblk(t)

	const size = 1 << 20
	dev, err := New(newMemBackend(size), size, WithReadOnly())
	require.NoError(t, err)
	defer closeWithTimeout(t, dev)

	assert.True(t, dev.Info().ReadOnly)

	f, err := os.OpenFile(dev.Path(), os.O_RDWR, 0)
	require.NoError(t, err)
	defer f.Close()

	_, err = f.WriteAt(make([]byte, 512), 0)
	assert.Error(t, err, "write to a read-only ublk device should fail")
}

func TestDeviceMultiQueueConcurrentIO(t *testing.T) {
	requiresUblk(t)

	const (
		size       = 16 << 20
		nrQueues   = 4
		queueDepth = 32
	)
	dev, err := New(newMemBackend(size), size, WithQueues(nrQueues), WithQueueDepth(queueDepth))
	require.NoError(t, err)
	defer closeWithTimeout(t, dev)

	assert.EqualValues(t, nrQueues, dev.Info().NrQueues)

	f, err := os.OpenFile(dev.Path(), os.O_RDWR, 0)
	require.NoError(t, err)
	defer f.Close()

	const (
		workers   = 16
		blockSize = 32 * 1024
	)
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			off := int64(i * blockSize)
			pattern := bytes.Repeat([]byte{byte(i)}, blockSize)
			if _, err := f.WriteAt(pattern, off); err != nil {
				errs <- err
				return
			}
			got := make([]byte, blockSize)
			if _, err := f.ReadAt(got, off); err != nil {
				errs <- err
				return
			}
			if !bytes.Equal(pattern, got) {
				errs <- errors.New("readback mismatch")
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestDeviceLargeIOSize(t *testing.T) {
	requiresUblk(t)

	const (
		size      = 32 << 20
		maxIOSize = 4 << 20 // 4 MiB, well above the 128KiB default
	)
	dev, err := New(newMemBackend(size), size, WithMaxIOSize(maxIOSize))
	require.NoError(t, err)
	defer closeWithTimeout(t, dev)

	f, err := os.OpenFile(dev.Path(), os.O_RDWR, 0)
	require.NoError(t, err)
	defer f.Close()

	want := make([]byte, maxIOSize)
	_, err = rand.Read(want)
	require.NoError(t, err)

	_, err = f.WriteAt(want, 0)
	require.NoError(t, err)

	got := make([]byte, len(want))
	_, err = io.ReadFull(io.NewSectionReader(f, 0, int64(len(want))), got)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(want, got))
}

func TestDeviceCloseHangGuard(t *testing.T) {
	requiresUblk(t)

	const size = 1 << 20
	dev, err := New(newMemBackend(size), size)
	require.NoError(t, err)

	f, err := os.OpenFile(dev.Path(), os.O_RDWR, 0)
	require.NoError(t, err)

	// Deliberately close the consumer fd before Device.Close, per the
	// documented contract; this is the success path for
	// closeWithTimeout (a forgotten f.Close() here would hang
	// del_gendisk and this test would time out, which is the whole
	// point of the guard).
	require.NoError(t, f.Close())
	closeWithTimeout(t, dev)
}

func TestDeviceCloseIsIdempotent(t *testing.T) {
	requiresUblk(t)

	const size = 1 << 20
	dev, err := New(newMemBackend(size), size)
	require.NoError(t, err)

	assert.NoError(t, dev.Close())
	assert.NoError(t, dev.Close())
}

func TestDeviceInfoReflectsRequestedGeometry(t *testing.T) {
	requiresUblk(t)

	const size = 8 << 20
	dev, err := New(newMemBackend(size), size, WithQueues(2), WithQueueDepth(64))
	require.NoError(t, err)
	defer closeWithTimeout(t, dev)

	info := dev.Info()
	assert.Equal(t, dev.Path(), info.Path)
	assert.Equal(t, uint64(size), info.Size)
	assert.EqualValues(t, 2, info.NrQueues)
	assert.EqualValues(t, 64, info.QueueDepth)
}
