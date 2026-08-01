//go:build !linux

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

// Package ublk exposes Linux's ublk driver. It is not available on this
// platform; New always returns an error wrapping errdefs.ErrNotImplemented.
package ublk

import (
	"io"

	"github.com/containerd/errdefs"
)

// Backend is the storage a Device reads from and writes to. See the linux
// build's doc comment for the full contract; kept here only so callers can
// reference ublk.Backend in platform-independent code.
type Backend interface {
	io.ReaderAt
	io.WriterAt
}

// Option configures a Device at creation time. No-op on this platform.
type Option func(*struct{})

// Info describes a Device's negotiated geometry.
type Info struct {
	Path             string
	Size             uint64
	NrQueues         uint16
	QueueDepth       uint16
	LogicalBlockSize uint32
	MaxIOSize        uint32
	ReadOnly         bool
}

// Device is a running ublk block device. Unavailable on this platform.
type Device struct{}

// New always fails on this platform: ublk is Linux-only.
func New(backend Backend, size uint64, opts ...Option) (*Device, error) {
	return nil, errdefs.ErrNotImplemented
}

// Path always returns "" on this platform.
func (dev *Device) Path() string { return "" }

// Info always returns the zero value on this platform.
func (dev *Device) Info() Info { return Info{} }

// Close always returns nil on this platform.
func (dev *Device) Close() error { return nil }
