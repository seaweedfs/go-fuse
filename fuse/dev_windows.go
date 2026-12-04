// Copyright 2026 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package fuse

import "fmt"

// Dev exists on Windows only so that the API compiles; there is no
// FUSE device.
type Dev struct{}

func NewDev(fd int, in *InitIn, out *InitOut) *Dev { return &Dev{} }

func (d *Dev) Fd() int { return -1 }

func (d *Dev) Close() error { return nil }

func (d *Dev) Init() (InitIn, InitOut) { return InitIn{}, InitOut{} }

func (d *Dev) MarshalBinary() ([]byte, error) { return nil, nil }

func (d *Dev) UnmarshalBinary(data []byte) error { return nil }

func (ms *Server) Dev() (*Dev, error) { return nil, fmt.Errorf("fuse: no kernel transport on windows") }

func NewServerFromDev(fs RawFileSystem, d *Dev, mountPoint string, opts *MountOptions) (*Server, error) {
	return nil, fmt.Errorf("fuse: no kernel transport on windows")
}
