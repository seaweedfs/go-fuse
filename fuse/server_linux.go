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
// and creates the eventfd that wakes readers waiting for a request. A
// reader blocked in read(2) cannot be interrupted without a request, which
// Stop needs. O_NONBLOCK belongs to the open file description, so it is
// shared with every dup of the fd, in this or in another process.
func (ms *Server) initWake() error {
	efd, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		return err
	}
	if err := syscall.SetNonblock(ms.mountFd, true); err != nil {
		syscall.Close(efd)
		return err
	}
	ms.wakeFD = efd
	return nil
}

// wake makes wakeFD readable. It stays readable, so it wakes all current
// and future readers. Called with reqMu held, when the state becomes
// stopped or closed.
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

// closeWake releases the eventfd and the epoll instances. No reader may
// be running.
func (ms *Server) closeWake() {
	ms.wakeMu.Lock()
	defer ms.wakeMu.Unlock()
	for _, epfd := range ms.epollFDs {
		syscall.Close(epfd)
	}
	ms.epollFDs = nil
	if ms.wakeFD >= 0 {
		syscall.Close(ms.wakeFD)
		ms.wakeFD = -1
	}
}

// readFD reads a request from the device, which is non-blocking. If none
// is queued, the reader waits in epoll_wait(2), on an epoll instance of
// its own with the device and wakeFD. The device is added with
// EPOLLEXCLUSIVE, so a request wakes one reader, like a blocking read(2)
// does; an unmount (EPOLLERR) wakes all. It returns errStopped if wakeFD
// is readable while no request is queued.
//
// A request that is queued is still read when the server is stopping:
// the read is tried first. That is fine, the request is then handled
// inline, and Stop waits for that.
func (ms *Server) readFD(dest []byte) (int, error) {
	n, err := syscall.Read(ms.mountFd, dest)
	if err != syscall.EAGAIN || ms.wakeFD < 0 {
		// A request, an error, or a device that blocks: its EAGAIN is
		// not ours to wait for.
		return n, err
	}
	epfd, err := ms.getEpoll()
	if err != nil {
		return 0, err
	}
	defer ms.putEpoll(epfd)
	for {
		var evs [2]unix.EpollEvent
		k, err := unix.EpollWait(epfd, evs[:], -1)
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
		// Possibly EAGAIN again, if another reader got the request;
		// or EINTR, which the caller retries.
		n, err := syscall.Read(ms.mountFd, dest)
		if err != syscall.EAGAIN {
			return n, err
		}
	}
}

func (ms *Server) getEpoll() (int, error) {
	ms.wakeMu.Lock()
	defer ms.wakeMu.Unlock()
	if k := len(ms.epollFDs); k > 0 {
		epfd := ms.epollFDs[k-1]
		ms.epollFDs = ms.epollFDs[:k-1]
		return epfd, nil
	}
	epfd, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if err != nil {
		return -1, err
	}
	// EPOLLEXCLUSIVE (Linux 4.5) wakes one reader per request. Without it,
	// all readers wake up and race for the request: same results, more
	// wakeups.
	err = unix.EpollCtl(epfd, unix.EPOLL_CTL_ADD, ms.mountFd,
		&unix.EpollEvent{Events: unix.EPOLLIN | unix.EPOLLEXCLUSIVE, Fd: int32(ms.mountFd)})
	if err == unix.EINVAL {
		err = unix.EpollCtl(epfd, unix.EPOLL_CTL_ADD, ms.mountFd,
			&unix.EpollEvent{Events: unix.EPOLLIN, Fd: int32(ms.mountFd)})
	}
	if err == nil {
		err = unix.EpollCtl(epfd, unix.EPOLL_CTL_ADD, ms.wakeFD,
			&unix.EpollEvent{Events: unix.EPOLLIN, Fd: int32(ms.wakeFD)})
	}
	if err != nil {
		syscall.Close(epfd)
		return -1, err
	}
	return epfd, nil
}

func (ms *Server) putEpoll(epfd int) {
	ms.wakeMu.Lock()
	ms.epollFDs = append(ms.epollFDs, epfd)
	ms.wakeMu.Unlock()
}
