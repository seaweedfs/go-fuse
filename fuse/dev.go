//go:build !windows

// Copyright 2026 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package fuse

import (
	"encoding/binary"
	"errors"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Dev is an open /dev/fuse file descriptor, and the connection
// negotiated on it, if any. It is used to hand a live connection from
// one Server to another, possibly in another process.
type Dev struct {
	fd int

	// The INIT negotiation; zero if it has not happened yet.
	in  InitIn
	out InitOut
}

// negotiated returns whether INIT was negotiated on the connection.
func (d *Dev) negotiated() bool {
	return d.out.Major != 0
}

// Fd returns the file descriptor, eg. for syscall.UnixRights. It
// remains owned by d.
func (d *Dev) Fd() int {
	return d.fd
}

// Close closes the file descriptor. If it is the last one for the
// mount, the kernel aborts the connection.
func (d *Dev) Close() error {
	if d.fd < 0 {
		return nil
	}
	fd := d.fd
	d.fd = -1
	return syscall.Close(fd)
}

// release transfers ownership of the fd to the caller.
func (d *Dev) release() int {
	fd := d.fd
	d.fd = -1
	return fd
}

// Init returns the INIT negotiation of the connection. It is zero if
// the connection has not been negotiated yet.
func (d *Dev) Init() (InitIn, InitOut) {
	return d.in, d.out
}

// MarshalBinary returns the INIT negotiation of d, eg. to send it to
// another process along with the file descriptor (see Fd), which is not
// part of it. UnmarshalBinary reads it back.
func (d *Dev) MarshalBinary() ([]byte, error) {
	if !d.negotiated() {
		return nil, errors.New("fuse: Dev has not been negotiated")
	}
	in := unsafe.Slice((*byte)(unsafe.Pointer(&d.in)), unsafe.Sizeof(d.in))
	out := unsafe.Slice((*byte)(unsafe.Pointer(&d.out)), unsafe.Sizeof(d.out))
	b := make([]byte, 0, 8+len(in)+len(out))
	b = binary.LittleEndian.AppendUint32(b, uint32(len(in)))
	b = append(b, in...)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(out)))
	return append(b, out...), nil
}

// UnmarshalBinary sets the INIT negotiation of d, typically one made by
// NewDev(fd, nil, nil), from the result of MarshalBinary.
//
// The two parts are images of InitIn and InitOut, which mirror the
// kernel's fuse_init_in and fuse_init_out. Those only grow into their
// reserved tail, so an image from another version of this package that
// is shorter is filled up with zeroes, and a longer one is cut.
func (d *Dev) UnmarshalBinary(data []byte) error {
	var in InitIn
	var out InitOut
	rest, err := unmarshalImage(data, unsafe.Slice((*byte)(unsafe.Pointer(&in)), unsafe.Sizeof(in)))
	if err == nil {
		rest, err = unmarshalImage(rest, unsafe.Slice((*byte)(unsafe.Pointer(&out)), unsafe.Sizeof(out)))
	}
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return errors.New("fuse: trailing bytes after the INIT negotiation")
	}
	d.in, d.out = in, out
	return nil
}

// unmarshalImage copies a length-prefixed image from data into dst, and
// returns what follows it.
func unmarshalImage(data, dst []byte) (rest []byte, err error) {
	if len(data) < 4 {
		return nil, errors.New("fuse: short INIT negotiation")
	}
	n := int(binary.LittleEndian.Uint32(data))
	data = data[4:]
	if n > len(data) {
		return nil, errors.New("fuse: short INIT negotiation")
	}
	copy(dst, data[:n])
	return data[n:], nil
}

// NewDev returns a device for the FUSE file descriptor fd, and takes
// ownership of it. in and out are the INIT negotiation from Init,
// eg. received from another process along with fd. If they are nil,
// the connection has not been negotiated yet.
func NewDev(fd int, in *InitIn, out *InitOut) *Dev {
	d := &Dev{fd: fd}
	if in != nil {
		d.in = *in
	}
	if out != nil {
		d.out = *out
	}
	return d
}

// Dev returns a device for the connection of ms, holding a duplicate
// (close-on-exec) of its file descriptor, eg. to pass to another
// process. NewServerFromDev with this device serves the connection
// without negotiating it again. Typically, the server is stopped
// first. The caller must close the device, unless it is passed to
// NewServerFromDev.
func (ms *Server) Dev() (*Dev, error) {
	// Holding reqMu keeps the server from closing mountFd.
	ms.reqMu.Lock()
	defer ms.reqMu.Unlock()
	if ms.state == stateClosed {
		return nil, errServerClosed
	}
	if ms.initOut.Major == 0 {
		return nil, errors.New("fuse: connection is not negotiated")
	}
	nfd, err := unix.FcntlInt(uintptr(ms.mountFd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return &Dev{fd: nfd, in: ms.kernelSettings, out: ms.initOut}, nil
}
