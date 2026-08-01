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
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
)

// These tests pin down this package's understanding of the kernel's ublk
// and io_uring userspace ABIs. They require no root privileges and no
// kernel support (they never open a device); they exist to catch a typo in
// a struct layout or opcode encoding at build time rather than as a
// hard-to-debug EINVAL from the kernel at runtime.
//
// Expected values were independently confirmed against
// /usr/include/linux/ublk_cmd.h and /usr/include/linux/io_uring.h (see the
// package's design notes) and cross-checked against a known-good ublk
// client's hard-coded constants.

func TestStructSizesMatchKernelABI(t *testing.T) {
	cases := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"ctrlCmd", sizeofCtrlCmd, 32},
		{"devInfo", sizeofDevInfo, 64},
		{"ioCmd", sizeofIOCmd, 16},
		{"ioDesc", sizeofIODesc, 24},
		{"paramBasic", sizeofParamBasic, 32},
		{"ublkParams", sizeofUblkParams, 152},
		{"sqe128", unsafe.Sizeof(sqe128{}), 128},
		{"sqe64", unsafe.Sizeof(sqe64{}), 64},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equalf(t, c.want, c.got, "sizeof(%s)", c.name)
		})
	}
}

func TestControlOpcodeEncoding(t *testing.T) {
	// Values are the ioctl-encoded UBLK_U_CMD_*/UBLK_U_IO_* numbers as
	// defined by the kernel header; this package computes them from
	// (direction, command number, struct size) via iocEncode rather than
	// hard-coding them, so this test also guards against a regression in
	// that encoding logic.
	cases := []struct {
		name string
		got  uint32
		want uint32
	}{
		{"UBLK_U_CMD_GET_QUEUE_AFFINITY", uCmdGetQueueAffinity, 0x80207501},
		{"UBLK_U_CMD_GET_DEV_INFO", uCmdGetDevInfo, 0x80207502},
		{"UBLK_U_CMD_ADD_DEV", uCmdAddDev, 0xC0207504},
		{"UBLK_U_CMD_DEL_DEV", uCmdDelDev, 0xC0207505},
		{"UBLK_U_CMD_START_DEV", uCmdStartDev, 0xC0207506},
		{"UBLK_U_CMD_STOP_DEV", uCmdStopDev, 0xC0207507},
		{"UBLK_U_CMD_SET_PARAMS", uCmdSetParams, 0xC0207508},
		{"UBLK_U_CMD_GET_PARAMS", uCmdGetParams, 0x80207509},
		{"UBLK_U_IO_FETCH_REQ", uIOFetchReq, 0xC0107520},
		{"UBLK_U_IO_COMMIT_AND_FETCH_REQ", uIOCommitAndFetchReq, 0xC0107521},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equalf(t, c.want, c.got, "%s = 0x%08X, want 0x%08X", c.name, c.got, c.want)
		})
	}
}

func TestLegacyCommandNumbers(t *testing.T) {
	// The bare (non-ioctl-encoded) command numbers used as a fallback for
	// kernels predating UBLK_F_CMD_IOCTL_ENCODE.
	assert.EqualValues(t, 0x01, cmdGetQueueAffinity)
	assert.EqualValues(t, 0x02, cmdGetDevInfo)
	assert.EqualValues(t, 0x04, cmdAddDev)
	assert.EqualValues(t, 0x05, cmdDelDev)
	assert.EqualValues(t, 0x06, cmdStartDev)
	assert.EqualValues(t, 0x07, cmdStopDev)
	assert.EqualValues(t, 0x08, cmdSetParams)
	assert.EqualValues(t, 0x09, cmdGetParams)
}

func TestIODescBitPacking(t *testing.T) {
	d := ioDesc{OpFlags: uint32(ioOpWrite) | (0x1234 << 8)}
	assert.EqualValues(t, ioOpWrite, d.op())
	assert.EqualValues(t, 0x1234, d.opFlags())
}

func TestBitLen(t *testing.T) {
	cases := []struct {
		v    uint64
		want int
	}{
		{1, 1},
		{2, 2},
		{sectorSize, 10}, // 512 = 1<<9
		{4096, 13},       // 4096 = 1<<12
		{1 << 20, 21},
	}
	for _, c := range cases {
		assert.Equalf(t, c.want, bitLen(c.v), "bitLen(%d)", c.v)
	}
}
