// Copyright 2026 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package fuse

import (
	"errors"
	"fmt"
)

// NewServerFromDev serves a connection that was mounted and negotiated
// before, eg. by another Server that handed it over with Dev. It does not
// mount, and does not read INIT: the kernel already got its reply from
// the previous server. It calls fs.Init(server), and returns a server
// that is not serving yet: no request is read until Serve (or Start) is
// called. WaitMount returns at once. The server can be stopped, whatever
// opts.Stoppable says.
//
// The negotiation wins over opts, which only affect local behaviour
// (Logger, Debug, SingleThreaded, ...): the read buffers are sized from the
// negotiated InitOut.MaxWrite, and the capabilities are the negotiated
// ones, whatever opts say about MaxWrite or the Enable* options. It
// fails only if this package cannot serve the connection: d was not
// negotiated, its protocol version is not supported, or the negotiated
// flags contain capability bits unknown to this package.
//
// mountPoint is only used by Unmount, and may be empty. NewServerFromDev
// takes ownership of d's file descriptor, also on failure.
func NewServerFromDev(fs RawFileSystem, d *Dev, mountPoint string, opts *MountOptions) (*Server, error) {
	if d == nil {
		return nil, errors.New("fuse: nil Dev")
	}
	if d.fd < 0 {
		return nil, errors.New("fuse: Dev is closed")
	}
	defer func() {
		// No-op if ownership was transferred below.
		d.Close()
	}()
	if !d.negotiated() {
		return nil, errors.New("fuse: Dev has not been negotiated (no INIT reply); use NewServer")
	}
	// The kernel speaks the minor version of the reply: the lower of its
	// own and that of the server that answered INIT. A server built with
	// a newer protocol may have agreed on one this package does not know.
	if d.in.Major != _FUSE_KERNEL_VERSION || d.in.Minor < _MINIMUM_MINOR_VERSION ||
		d.out.Major != _FUSE_KERNEL_VERSION || d.out.Minor < _MINIMUM_MINOR_VERSION || d.out.Minor > _OUR_MINOR_VERSION {
		return nil, fmt.Errorf("fuse: Dev has unsupported protocol version %d.%d (reply %d.%d), supported is %d.%d to %d.%d",
			d.in.Major, d.in.Minor, d.out.Major, d.out.Minor,
			_FUSE_KERNEL_VERSION, _MINIMUM_MINOR_VERSION, _FUSE_KERNEL_VERSION, _OUR_MINOR_VERSION)
	}
	flags := d.out.Flags64()
	if unknown := flags &^ (CAP_REQUEST_TIMEOUT<<1 - 1); unknown != 0 {
		return nil, fmt.Errorf("fuse: Dev has negotiated capabilities unknown to this package: %#x", unknown)
	}
	if d.out.MaxWrite == 0 {
		return nil, errors.New("fuse: Dev has a negotiated MaxWrite of 0")
	}

	if mountPoint != "" {
		var err error
		if mountPoint, err = absMountPoint(mountPoint); err != nil {
			return nil, err
		}
	}

	ms := newServer(fs, opts)
	// Adopt the negotiation. The read buffers are allocated lazily, from
	// o.MaxWrite, so this must precede the first read.
	o := ms.opts
	o.MaxWrite = int(d.out.MaxWrite)
	o.EnableLocks = flags&(CAP_FLOCK_LOCKS|CAP_POSIX_LOCKS) != 0
	o.EnableWriteback = flags&CAP_WRITEBACK_CACHE != 0
	o.EnableAcl = flags&CAP_POSIX_ACL != 0
	o.EnableSymlinkCaching = flags&CAP_CACHE_SYMLINKS != 0
	o.EnableAsyncDio = flags&CAP_ASYNC_DIO != 0
	o.EnableExportSupport = flags&CAP_EXPORT_SUPPORT != 0
	o.DisabledCapabilities = 0

	ms.mountPoint = mountPoint
	ms.mountFd = d.fd
	ms.fromDev = true
	// The device is non-blocking already if the previous server could be
	// stopped, and O_NONBLOCK belongs to the open file description that
	// the two share: this server reads the same way, and can be stopped
	// in its turn.
	if err := ms.initWake(); err != nil {
		ms.mountFd = 0
		return nil, fmt.Errorf("init reader wakeup: %v", err)
	}
	d.release() // the server owns the fd now
	close(ms.ready)

	ms.kernelSettings = d.in
	ms.initOut = d.out
	if ms.kernelSettings.Minor >= 13 {
		ms.setSplice()
	}
	ms.fileSystem.Init(ms)
	return ms, nil
}
