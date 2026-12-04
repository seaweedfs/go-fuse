// Copyright 2026 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package fuse

import (
	"context"
	"errors"
)

// Stopping a server, and the races with Start, reader spawning, ENODEV
// and Serve.
//
// A reader blocked in read(2) cannot be woken without a request. A server
// that is to be stopped (MountOptions.Stoppable, or one made by
// NewServerFromDev) therefore reads from a non-blocking device and waits
// for requests in epoll_wait, together with an eventfd that Stop raises:
// see readFD. Other servers read as before, and cannot be stopped.
//
// All state transitions happen under reqMu, and so does the decision to
// spawn a reader (readRequest). Hence:
//
//   - Stop sets the state to stopped and raises the eventfd while holding
//     reqMu. A reader that spawns a new reader does so under the same
//     lock after checking the state, so a reader is either counted in
//     nloops before Stop looks, or not spawned. Stop then waits for
//     nloops to reach zero; each loop exits at its next readRequest,
//     after it has answered the request it is handling.
//   - A reader that is already waiting in epoll_wait, or about to,
//     sees the eventfd readable (it is level-triggered and stays so until
//     Start), returns errStopped, and its loop exits.
//   - Start drains the eventfd and sets the state to running under
//     reqMu, and spawns a loop. A loop that wakes up with a stale
//     errStopped finds the state running again and reads on. A loop
//     that was still busy in a handler after Stop timed out simply
//     continues reading once it is done.
//   - ENODEV (unmount) sets dead. Readers exit, and when the last one is
//     gone the state becomes closed, also if Stop had stopped the server
//     meanwhile. A stopped server cannot see ENODEV, as nothing reads;
//     Unmount marks it dead directly. Start refuses a dead or closed
//     server.
//   - Serve returns when the state is closed, never when it is only
//     stopped. Closing is also what makes Serve release the device.
//   - Stop, Start and Shutdown are serialized by lifeMu, so a concurrent
//     Start cannot cancel a Stop that is waiting.

// errNotStoppable is returned by Stop and Shutdown for a server whose
// readers block in read(2).
var errNotStoppable = errors.New("fuse: server is not stoppable, see MountOptions.Stoppable")

var errServerClosed = errors.New("fuse: server closed")

// Start starts reading requests, or resumes after Stop, eg. to roll
// back a failed handover. It does nothing if the server is running, and
// fails if the server is closed. Calling it before Serve is allowed;
// Serve then waits for the server to be closed.
func (ms *Server) Start() error {
	ms.lifeMu.Lock()
	defer ms.lifeMu.Unlock()
	ms.reqMu.Lock()
	defer ms.reqMu.Unlock()
	if ms.state == stateClosed || ms.dead {
		return errServerClosed
	}
	if ms.state == stateRunning {
		return nil
	}
	ms.unwake()
	ms.state = stateRunning
	ms.nloops++
	go ms.loop()
	ms.stateCond.Broadcast()
	return nil
}

// Stop stops reading requests, and waits until every request that was
// read has been answered. It never answers or cancels a request itself:
// a handler that blocks keeps Stop waiting. The connection stays open,
// so the kernel queues new requests until Start is called, or another
// server takes over the connection (see Dev and NewServerFromDev).
// Notifications can still be written.
//
// If ctx ends first, Stop returns its error. The server stays stopped:
// no request is read any more, but handlers that were still running may
// not have finished. Call Stop again to wait some more, or Start to
// resume. Stop fails if the server is closed, or was not created
// stoppable.
func (ms *Server) Stop(ctx context.Context) error {
	ms.lifeMu.Lock()
	defer ms.lifeMu.Unlock()
	return ms.stop(ctx)
}

func (ms *Server) stop(ctx context.Context) error {
	ms.reqMu.Lock()
	defer ms.reqMu.Unlock()
	if ms.state == stateClosed {
		return errServerClosed
	}
	if ms.wakeFD < 0 {
		return errNotStoppable
	}
	if ms.state != stateStopped {
		ms.state = stateStopped
		ms.wake()
	}
	// Wake the wait below when ctx ends.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			ms.reqMu.Lock()
			ms.stateCond.Broadcast()
			ms.reqMu.Unlock()
		case <-done:
		}
	}()
	for ms.nloops > 0 && ms.state != stateClosed {
		if err := ctx.Err(); err != nil {
			return err
		}
		ms.stateCond.Wait()
	}
	if ms.state == stateClosed {
		// The connection died while stopping.
		return errServerClosed
	}
	return nil
}

// Shutdown stops the server as Stop does, and then closes it: Serve
// returns, the server's file descriptor is closed, and
// RawFileSystem.OnUnmount is called. It does not unmount the file system:
// if another server holds a duplicate of the device (see Dev), it keeps
// serving the connection; otherwise the kernel aborts it. If Stop fails,
// the server stays stopped.
func (ms *Server) Shutdown(ctx context.Context) error {
	ms.lifeMu.Lock()
	defer ms.lifeMu.Unlock()
	if err := ms.stop(ctx); err != nil && err != errServerClosed {
		return err
	}
	ms.reqMu.Lock()
	ms.state = stateClosed
	ms.wake()
	ms.stateCond.Broadcast()
	ms.reqMu.Unlock()
	ms.finish()
	return nil
}
