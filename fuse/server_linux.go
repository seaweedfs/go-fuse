//go:build !windows

// Copyright 2016 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package fuse

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const useSingleReader = false

func (ms *Server) write(req *request) Status {
	if req.outPayloadSize() == 0 {
		err := handleEINTR(func() error {
			_, err := syscall.Write(ms.mountFd, req.outputBuf)
			return err
		})
		return ToStatus(err)
	}
	if req.fdData != nil {
		if ms.canSplice {
			err := ms.trySplice(req, req.fdData)
			if err == nil {
				req.readResult.Done()
				return OK
			}
			ms.opts.Logger.Println("trySplice:", err)
		}

		req.outPayload, req.status = req.fdData.Bytes(req.outPayload)
		req.serializeHeader(len(req.outPayload))
	}

	_, err := writev(ms.mountFd, [][]byte{req.outputBuf, req.outPayload})
	if req.readResult != nil {
		req.readResult.Done()
	}
	return ToStatus(err)
}

// initWake makes the server stoppable: it makes the device non-blocking,
// and creates the eventfd that wakes readers waiting for a request, and the
// epoll instance on which they wait for either. A reader blocked in read(2)
// cannot be interrupted without a request, which Stop needs. O_NONBLOCK
// belongs to the open file description, so it is shared with every dup of
// the fd, in this or in another process.
func (ms *Server) initWake() (err error) {
	defer func() {
		if err != nil {
			ms.closeWake()
		}
	}()
	if ms.wakeFD, err = unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK); err != nil {
		return err
	}
	if ms.epollFD, err = unix.EpollCreate1(unix.EPOLL_CLOEXEC); err != nil {
		return err
	}
	if err = syscall.SetNonblock(ms.mountFd, true); err != nil {
		return err
	}
	for _, fd := range []int{ms.mountFd, ms.wakeFD} {
		if err = unix.EpollCtl(ms.epollFD, unix.EPOLL_CTL_ADD, fd, &unix.EpollEvent{Events: unix.EPOLLIN, Fd: int32(fd)}); err != nil {
			return err
		}
	}
	return nil
}

// wake makes wakeFD readable, and wakes one waiting reader. It stays
// readable, so later readers do not wait. Called with reqMu held, when the
// state becomes stopped or closed, and by each reader that exits for that or
// for a dead connection, which so wakes the next one. (Most kernels do that by
// themselves, but Linux 5.5 to 5.12 do not.)
func (ms *Server) wake() {
	if ms.wakeFD < 0 {
		return
	}
	one := uint64(1) // eventfd counters are host-endian
	syscall.Write(ms.wakeFD, (*[8]byte)(unsafe.Pointer(&one))[:])
}

// unwake undoes all wake calls. Called with reqMu held, when the state
// becomes running.
func (ms *Server) unwake() {
	if ms.wakeFD < 0 {
		return
	}
	var buf [8]byte
	syscall.Read(ms.wakeFD, buf[:])
}

// closeWake releases the eventfd and the epoll instance. No reader may be
// running. Called without reqMu, which it takes: a Shutdown can call wake at
// the same time.
func (ms *Server) closeWake() {
	ms.reqMu.Lock()
	defer ms.reqMu.Unlock()
	for _, fd := range []*int{&ms.epollFD, &ms.wakeFD} {
		if *fd >= 0 {
			syscall.Close(*fd)
			*fd = -1
		}
	}
}

// readFD reads a request from the device, which is non-blocking. If none
// is queued, the reader waits in epoll_wait(2) for the device or wakeFD, on
// the epoll instance that all readers share. It returns errStopped if
// wakeFD is readable while no request is queued.
//
// A request that is queued is still read when the server is stopping:
// the read is tried first. That is fine, the request is then handled
// inline, and Stop waits for that.
//
// The readers share one level-triggered instance, so that no request stays
// in the queue while a reader waits. Since Linux 5.7 each request wakes a
// reader that still sleeps. Before Linux 5.5, and again since 5.13, a reader
// to which epoll_wait hands the device has the kernel wake the next one,
// which looks for another request. With an instance for each reader, and
// EPOLLEXCLUSIVE, that second wakeup is saved, but a request can be missed
// before Linux 5.7: a reader stays on the wait queue of its instance until it
// runs, so the wakeup for a second request can go to the reader that the
// first one has just woken. The second request is then read only once that
// reader is done with the first, or when a third one comes. A reader that
// waits for a file lock is not done before the unlock, which can be that
// second request.
func (ms *Server) readFD(dest []byte) (int, error) {
	for {
		n, err := syscall.Read(ms.mountFd, dest)
		if err != syscall.EAGAIN || ms.wakeFD < 0 {
			// A request, an error (the caller retries EINTR), or a device
			// that blocks: its EAGAIN is not ours to wait for.
			return n, err
		}
		var evs [2]unix.EpollEvent
		k, err := unix.EpollWait(ms.epollFD, evs[:], -1)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return 0, err
		}
		for _, ev := range evs[:k] {
			if ev.Fd == int32(ms.wakeFD) {
				return 0, errStopped
			}
		}
		// Possibly EAGAIN again, if another reader got the request.
	}
}
