//go:build !linux && !windows

// Copyright 2026 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package fuse

import (
	"context"
	"errors"
	"syscall"
)

// Only Linux can stop a server: see server_stop_linux.go.

var errServerClosed = errors.New("fuse: server closed")

func (ms *Server) Start() error { return syscall.ENOSYS }

func (ms *Server) Stop(ctx context.Context) error { return syscall.ENOSYS }

func (ms *Server) Shutdown(ctx context.Context) error { return syscall.ENOSYS }
