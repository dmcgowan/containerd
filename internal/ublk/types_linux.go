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

import "unsafe"

// This file mirrors the subset of the kernel's ublk userspace ABI
// (<linux/ublk_cmd.h>) that this package needs: the control-plane command
// struct, the device-info struct exchanged with ADD_DEV/START_DEV, the
// per-I/O descriptor and command structs used on the data plane, and the
// device parameter structs used by SET_PARAMS. Field layouts, sizes and
// opcode numbers are dictated entirely by the kernel UAPI and must match it
// exactly; everything here has been checked field-by-field against
// /usr/include/linux/ublk_cmd.h.

// ioctl direction/encoding constants, matching the kernel's generic
// <asm-generic/ioctl.h> _IOC()/_IOR()/_IOWR() macros. ublk's UBLK_U_CMD_*
// and UBLK_U_IO_* opcodes are standard ioctl-encoded numbers even though
// they are issued through io_uring's IORING_OP_URING_CMD rather than a
// plain ioctl(2) syscall.
const (
	iocNRBits   = 8
	iocTypeBits = 8
	iocSizeBits = 14

	iocNRShift   = 0
	iocTypeShift = iocNRShift + iocNRBits
	iocSizeShift = iocTypeShift + iocTypeBits
	iocDirShift  = iocSizeShift + iocSizeBits

	iocRead  = 2
	iocWrite = 1

	ublkIOCType = 'u'
)

func iocEncode(dir, nr, size uintptr) uint32 {
	return uint32(dir<<iocDirShift | ublkIOCType<<iocTypeShift | nr<<iocNRShift | size<<iocSizeShift)
}

// ublk control-plane command numbers (the `nr` field of the ioctl encoding).
const (
	cmdGetQueueAffinity = 0x01
	cmdGetDevInfo       = 0x02
	cmdAddDev           = 0x04
	cmdDelDev           = 0x05
	cmdStartDev         = 0x06
	cmdStopDev          = 0x07
	cmdSetParams        = 0x08
	cmdGetParams        = 0x09
)

// ctrlCmd mirrors struct ublksrv_ctrl_cmd: the fixed-size envelope for every
// command sent to /dev/ublk-control. Command-specific payloads (devInfo,
// ublkParams, ...) are pointed to by addr/len; data[0] carries small
// inline arguments (e.g. a queue index) that don't need a separate buffer.
type ctrlCmd struct {
	DevID      uint32
	QueueID    uint16
	Len        uint16
	Addr       uint64
	Data       [1]uint64
	DevPathLen uint16
	Pad        uint16
	Reserved   uint32
}

const sizeofCtrlCmd = unsafe.Sizeof(ctrlCmd{})

// Fully ioctl-encoded control command numbers, equivalent to the kernel's
// UBLK_U_CMD_* macros. Computed rather than hard-coded so the encoding is
// self-checking against sizeofCtrlCmd.
var (
	uCmdGetQueueAffinity = iocEncode(iocRead, cmdGetQueueAffinity, sizeofCtrlCmd)
	uCmdGetDevInfo       = iocEncode(iocRead, cmdGetDevInfo, sizeofCtrlCmd)
	uCmdAddDev           = iocEncode(iocRead|iocWrite, cmdAddDev, sizeofCtrlCmd)
	uCmdDelDev           = iocEncode(iocRead|iocWrite, cmdDelDev, sizeofCtrlCmd)
	uCmdStartDev         = iocEncode(iocRead|iocWrite, cmdStartDev, sizeofCtrlCmd)
	uCmdStopDev          = iocEncode(iocRead|iocWrite, cmdStopDev, sizeofCtrlCmd)
	uCmdSetParams        = iocEncode(iocRead|iocWrite, cmdSetParams, sizeofCtrlCmd)
	uCmdGetParams        = iocEncode(iocRead, cmdGetParams, sizeofCtrlCmd)
)

// devInfo mirrors struct ublksrv_ctrl_dev_info, exchanged with ADD_DEV and
// GET_DEV_INFO. It describes the device's queue topology and carries the
// feature-flag negotiation between userspace and the driver.
type devInfo struct {
	NrHWQueues    uint16
	QueueDepth    uint16
	State         uint16
	Pad0          uint16
	MaxIOBufBytes uint32
	DevID         uint32
	UblksrvPID    int32
	Pad1          uint32
	Flags         uint64
	UblksrvFlags  uint64
	OwnerUID      uint32
	OwnerGID      uint32
	Reserved1     uint64
	Reserved2     uint64
}

const sizeofDevInfo = unsafe.Sizeof(devInfo{})

// devInfo.State values.
const (
	devStateDead = 0
	devStateLive = 1
)

// Feature flags negotiated at ADD_DEV time (devInfo.Flags), matching the
// kernel's UBLK_F_* bits. Only the subset this package relies on is named;
// unused/unsupported feature bits are intentionally left unnamed.
const (
	featURingCmdCompInTask = 1 << 1
	featNeedGetData        = 1 << 2
	featUnprivilegedDev    = 1 << 5
	featCmdIoctlEncode     = 1 << 6
)

// I/O opcodes carried in ioDesc.OpFlags's low 8 bits, matching
// UBLK_IO_OP_*.
const (
	ioOpRead  = 0
	ioOpWrite = 1
	ioOpFlush = 2
)

// ioDesc mirrors struct ublksrv_io_desc: one entry per in-flight tag,
// mmap'd read-only from the ublk character device and populated by the
// kernel to describe the block-layer request the daemon must service.
type ioDesc struct {
	OpFlags     uint32
	NrSectors   uint32
	StartSector uint64
	Addr        uint64
}

const sizeofIODesc = unsafe.Sizeof(ioDesc{})

func (d *ioDesc) op() uint8       { return uint8(d.OpFlags & 0xff) }
func (d *ioDesc) opFlags() uint32 { return d.OpFlags >> 8 }

// ublk data-plane command numbers (the `nr` field of the ioctl encoding),
// issued against the per-queue character device (/dev/ublkcN) rather than
// /dev/ublk-control.
const (
	ioCmdFetchReq          = 0x20
	ioCmdCommitAndFetchReq = 0x21
	ioCmdNeedGetData       = 0x22
)

// ioCmd mirrors struct ublksrv_io_cmd: the fixed 16-byte payload of every
// FETCH_REQ / COMMIT_AND_FETCH_REQ passthrough command.
type ioCmd struct {
	QID    uint16
	Tag    uint16
	Result int32
	Addr   uint64
}

const sizeofIOCmd = unsafe.Sizeof(ioCmd{})

var (
	uIOFetchReq          = iocEncode(iocRead|iocWrite, ioCmdFetchReq, sizeofIOCmd)
	uIOCommitAndFetchReq = iocEncode(iocRead|iocWrite, ioCmdCommitAndFetchReq, sizeofIOCmd)
)

// Device parameter type bits (ublkParams.Types), matching UBLK_PARAM_TYPE_*.
const (
	paramTypeBasic = 1 << 0
)

// ublkParams mirrors struct ublk_params passed to SET_PARAMS. Only the
// "basic" geometry parameter is populated by this package; the union of
// less common parameter kinds (discard, devt, zoned, ...) is carried as raw
// padding so the struct's total size still matches the kernel's, in case a
// future caller needs to extend it.
type ublkParams struct {
	Len   uint32
	Types uint32
	Basic paramBasic

	// Padding matching the remaining members of the kernel's union-free
	// struct ublk_params (discard/devt/zoned/dma_align/segment/
	// integrity: 20+16+32+8+16+16 = 108 bytes, plus 4 bytes of trailing
	// struct alignment padding), sized so unsafe.Sizeof(ublkParams{})
	// matches the kernel's sizeof(struct ublk_params) == 152 even though
	// we never populate these parameter kinds.
	_ [112]byte
}

// paramBasic mirrors struct ublk_param_basic: logical/physical block size
// and I/O size limits advertised to the block layer.
type paramBasic struct {
	Attrs            uint32
	LogicalBSShift   uint8
	PhysicalBSShift  uint8
	IOOptShift       uint8
	IOMinShift       uint8
	MaxSectors       uint32
	ChunkSectors     uint32
	DevSectors       uint64
	VirtBoundaryMask uint64
}

const sizeofParamBasic = unsafe.Sizeof(paramBasic{})

// paramBasic.Attrs bits, matching UBLK_ATTR_*.
const (
	attrReadOnly = 1 << 0
)

// sectorSize is the fixed 512-byte unit all ublk sector/offset fields are
// expressed in, independent of the device's advertised logical block size.
const sectorSize = 512

// maxQueueDepth is the kernel's UBLK_MAX_QUEUE_DEPTH: each queue's I/O
// descriptor table is mmap'd at a fixed offset of qid*maxQueueDepth*
// sizeofIODesc within the character device, regardless of the depth
// actually negotiated for that queue, since a 16-bit tag space is reserved
// per queue independent of how much of it is used.
const maxQueueDepth = 4096

// Sentinel values for ctrlCmd fields that don't apply to a given command:
// devIDAuto requests kernel-assigned device numbering (ADD_DEV), and
// queueIDNone marks a control command as not addressed to a specific
// queue.
const (
	devIDAuto   = ^uint32(0)
	queueIDNone = ^uint16(0)
)

const sizeofUblkParams = unsafe.Sizeof(ublkParams{})
