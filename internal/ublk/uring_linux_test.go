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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRoundUpPow2(t *testing.T) {
	cases := []struct{ v, want uint32 }{
		{0, 1}, {1, 1}, {2, 2}, {3, 4}, {4, 4},
		{5, 8}, {128, 128}, {129, 256}, {4096, 4096}, {4097, 8192},
	}
	for _, c := range cases {
		assert.Equalf(t, c.want, roundUpPow2(c.v), "roundUpPow2(%d)", c.v)
	}
}

// ioUringOpNop is IORING_OP_NOP: a no-op that still round-trips through the
// full submit/complete cycle, letting these tests exercise real
// io_uring_setup/io_uring_enter syscalls without any device (ublk or
// otherwise) and without root.
const ioUringOpNop = 0

func requireIOURing(t *testing.T) {
	t.Helper()
	r, err := newDataRing(4)
	if err != nil {
		t.Skipf("io_uring unavailable in this environment: %v", err)
	}
	_ = r.close()
}

func TestRingSubmitAndWaitRoundtrip(t *testing.T) {
	requireIOURing(t)

	r, err := newDataRing(4)
	require.NoError(t, err)
	defer r.close()

	sqe := r.getSQE64()
	require.NotNil(t, sqe)
	sqe.Opcode = ioUringOpNop
	sqe.UserData = 0xC0FFEE

	n, err := r.submitAndWait()
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	c, err := r.waitCQE()
	require.NoError(t, err)
	assert.EqualValues(t, 0xC0FFEE, c.UserData)
	assert.Equal(t, int32(0), c.Res)
	r.advanceCQE()

	assert.Nil(t, r.peekCQE(), "no further completions expected")
}

func TestRingMultipleSubmissionsDrainedByPeek(t *testing.T) {
	requireIOURing(t)

	r, err := newDataRing(8)
	require.NoError(t, err)
	defer r.close()

	const n = 5
	for i := uint64(0); i < n; i++ {
		sqe := r.getSQE64()
		require.NotNil(t, sqe)
		sqe.Opcode = ioUringOpNop
		sqe.UserData = i
	}

	submitted, err := r.submitAndWait()
	require.NoError(t, err)
	assert.Equal(t, n, submitted)

	seen := map[uint64]bool{}
	c, err := r.waitCQE()
	require.NoError(t, err)
	for {
		seen[c.UserData] = true
		r.advanceCQE()
		c = r.peekCQE()
		if c == nil {
			break
		}
	}
	assert.Len(t, seen, n)
	for i := uint64(0); i < n; i++ {
		assert.True(t, seen[i], "missing completion for user_data=%d", i)
	}
}

func TestRingCancelWakesBlockedWait(t *testing.T) {
	requireIOURing(t)

	r, err := newDataRing(4)
	require.NoError(t, err)
	defer r.close()

	done := make(chan error, 1)
	go func() {
		_, err := r.waitCQE()
		done <- err
	}()

	// Give the goroutine a moment to actually enter waitCQE before
	// cancelling, so this test would fail (timeout) if cancel didn't
	// wake an in-progress wait.
	time.Sleep(20 * time.Millisecond)
	r.cancel()

	select {
	case err := <-done:
		assert.True(t, errors.Is(err, errRingCancelled))
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not wake a goroutine blocked in waitCQE")
	}
}

func TestRingCancelBeforeWaitReturnsImmediately(t *testing.T) {
	requireIOURing(t)

	r, err := newDataRing(4)
	require.NoError(t, err)
	defer r.close()

	r.cancel()

	done := make(chan error, 1)
	go func() {
		_, err := r.waitCQE()
		done <- err
	}()

	select {
	case err := <-done:
		assert.True(t, errors.Is(err, errRingCancelled))
	case <-time.After(5 * time.Second):
		t.Fatal("waitCQE did not observe pre-set cancellation")
	}
}

func TestControlRingUsesSQE128(t *testing.T) {
	r, err := newControlRing(4)
	if err != nil {
		t.Skipf("io_uring unavailable in this environment: %v", err)
	}
	defer r.close()

	sqe := r.getSQE128()
	require.NotNil(t, sqe)
	assert.Equal(t, sizeofSQE128, r.sqeSize)
}
