// Copyright 2026 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package fuse

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const handoverChildEnv = "GO_FUSE_HANDOVER_CHILD"

// lockedBuffer collects the output of the child process, which the test
// reads while the child may still be writing.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestHandoverChild is the second process of TestHandoverAcrossProcesses.
// It receives a negotiated connection on the socket it inherits as fd 3,
// serves it, and exits when the file system is unmounted.
func TestHandoverChild(t *testing.T) {
	if os.Getenv(handoverChildEnv) == "" {
		t.Skip("helper process of TestHandoverAcrossProcesses")
	}
	c, err := net.FileConn(os.NewFile(3, "handover"))
	if err != nil {
		t.Fatal(err)
	}
	conn := c.(*net.UnixConn)
	defer conn.Close()

	buf := make([]byte, 1024)
	oob := make([]byte, unix.CmsgSpace(4))
	n, oobn, _, _, err := conn.ReadMsgUnix(buf, oob)
	if err != nil {
		t.Fatal(err)
	}
	cmsgs, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil || len(cmsgs) != 1 {
		t.Fatalf("control message: %v, %d", err, len(cmsgs))
	}
	fds, err := unix.ParseUnixRights(&cmsgs[0])
	if err != nil || len(fds) != 1 {
		t.Fatalf("rights: %v, %d fds", err, len(fds))
	}
	d := NewDev(fds[0], nil, nil)
	if err := d.UnmarshalBinary(buf[:n]); err != nil {
		t.Fatal(err)
	}

	fs := &handoverFS{}
	srv, err := NewServerFromDev(fs, d, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() {
		srv.Serve()
		close(served)
	}()
	if _, err := conn.Write([]byte("ready")); err != nil {
		t.Fatal(err)
	}
	// The parent unmounts when it is done: the readers get ENODEV.
	select {
	case <-served:
	case <-time.After(60 * time.Second):
		t.Fatal("not unmounted")
	}
	if fs.reads.Load() == 0 || fs.lookups.Load() == 0 {
		t.Errorf("served %d reads, %d lookups", fs.reads.Load(), fs.lookups.Load())
	}
}

// TestHandoverAcrossProcesses hands a mounted, negotiated connection to
// another process: the fd goes over a unix socket with the negotiation.
// A file that was opened before stays usable, and nothing is unmounted.
func TestHandoverAcrossProcesses(t *testing.T) {
	fsA := &handoverFS{}
	srvA, mnt, servedA := mountHandoverFS(t, fsA, nil)

	f, err := os.Open(mnt + "/file")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	readHandoverFile(t, f)

	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	parentFile := os.NewFile(uintptr(pair[0]), "parent")
	childFile := os.NewFile(uintptr(pair[1]), "child")
	c, err := net.FileConn(parentFile)
	parentFile.Close()
	if err != nil {
		t.Fatal(err)
	}
	conn := c.(*net.UnixConn)
	defer conn.Close()

	cmd := exec.Command(os.Args[0], "-test.run=^TestHandoverChild$", "-test.v")
	cmd.Env = append(os.Environ(), handoverChildEnv+"=1")
	cmd.ExtraFiles = []*os.File{childFile}
	childOut := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = childOut, childOut
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	childFile.Close()
	childDone := make(chan error, 1)
	go func() { childDone <- cmd.Wait() }()
	t.Cleanup(func() {
		forceUnmount(srvA, mnt)
		select {
		case <-childDone:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srvA.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	d, err := srvA.Dev()
	if err != nil {
		t.Fatal(err)
	}
	negotiation, err := d.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = conn.WriteMsgUnix(negotiation, unix.UnixRights(d.Fd()), nil)
	d.Close()
	if err != nil {
		t.Fatal(err)
	}

	conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	ready := make([]byte, 5)
	if _, err := conn.Read(ready); err != nil || string(ready) != "ready" {
		t.Fatalf("child not ready: %q %v\n%s", ready, err, childOut.String())
	}

	// The first process lets go of the connection. Its file system saw
	// its last request before Stop.
	readsA, lookupsA := fsA.reads.Load(), fsA.lookups.Load()
	if err := srvA.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, servedA, "A.Serve")

	// The file opened before the handover, and new requests, are served
	// by the other process.
	readHandoverFile(t, f)
	g, err := os.Open(mnt + "/file")
	if err != nil {
		t.Fatalf("open after the handover: %v\n%s", err, childOut.String())
	}
	readHandoverFile(t, g)
	g.Close()
	if _, err := os.Stat(mnt + "/nonexistent"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stat nonexistent: %v", err)
	}
	if fsA.reads.Load() != readsA || fsA.lookups.Load() != lookupsA {
		t.Errorf("the first process served requests after Stop: reads %d -> %d, lookups %d -> %d",
			readsA, fsA.reads.Load(), lookupsA, fsA.lookups.Load())
	}

	// Unmounting ends the child, which checks that it served requests.
	f.Close()
	forceUnmount(srvA, mnt)
	select {
	case err := <-childDone:
		childDone <- err
		if err != nil {
			t.Errorf("child: %v\n%s", err, childOut.String())
		}
	case <-time.After(20 * time.Second):
		t.Errorf("child did not exit after the unmount\n%s", childOut.String())
	}
}
