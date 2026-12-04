//go:build !linux && !windows

// Copyright 2026 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package fuse

import "syscall"

// A server here cannot be stopped (see server_stop_other.go), so there is
// no connection to take over either.
func NewServerFromDev(fs RawFileSystem, d *Dev, mountPoint string, opts *MountOptions) (*Server, error) {
	if d != nil {
		d.Close()
	}
	return nil, syscall.ENOSYS
}
