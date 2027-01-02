// Copyright 2026 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package fuse

import (
	"context"
	"os"
	"testing"
	"time"
)

// waitFS has the files "wait", "post" and "other". An fstat of the first is
// answered once one of the second has come, as a lock request is answered
// once the unlock has.
type waitFS struct {
	defaultRawFileSystem
	posted chan struct{}
}

func (fs *waitFS) attr(ino uint64) Attr {
	owner := Owner{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())}
	if ino == 1 {
		return Attr{Ino: 1, Mode: S_IFDIR | 0755, Nlink: 2, Owner: owner}
	}
	return Attr{Ino: ino, Mode: S_IFREG | 0644, Nlink: 1, Owner: owner}
}

func (fs *waitFS) Lookup(cancel <-chan struct{}, h *InHeader, name string, out *EntryOut) Status {
	ino := map[string]uint64{"wait": 2, "post": 3, "other": 4}[name]
	if h.NodeId != 1 || ino == 0 {
		return ENOENT
	}
	*out = EntryOut{NodeId: ino, Attr: fs.attr(ino)}
	return OK
}

func (fs *waitFS) GetAttr(cancel <-chan struct{}, in *GetAttrIn, out *AttrOut) Status {
	switch in.NodeId {
	case 2:
		<-fs.posted
	case 3:
		fs.posted <- struct{}{}
	}
	out.Attr = fs.attr(in.NodeId)
	return OK
}

// TestNoRequestIsMissed sends two requests at once, the one of which is
// answered only after the other has been read, also to a server that was
// stopped and started again. Readers that wait each on an epoll instance of
// their own, with EPOLLEXCLUSIVE, miss the other one in half of the rounds on
// Linux 4.19.
func TestNoRequestIsMissed(t *testing.T) {
	srv, mnt, _ := mountHandoverFS(t, &waitFS{posted: make(chan struct{}, 1)}, nil)
	files := map[string]*os.File{}
	for _, name := range []string{"wait", "post", "other"} {
		f, err := os.Open(mnt + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		files[name] = f
	}
	for round, missed := 0, 0; round < 3000 && missed < 3; round++ {
		if round%1000 == 999 {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := srv.Stop(ctx)
			cancel()
			// Also after a Stop that failed: the files are to be closed.
			if errStart := srv.Start(); err == nil {
				err = errStart
			}
			if err != nil {
				t.Fatalf("round %d: stop and start: %v", round, err)
			}
		}
		start, done := make(chan struct{}), make(chan error, 2)
		for _, name := range []string{"wait", "post"} {
			go func(f *os.File) {
				<-start
				_, err := f.Stat()
				done <- err
			}(files[name])
		}
		close(start)
		for left, late, tries := 2, time.After(2*time.Second), 0; left > 0; {
			select {
			case err := <-done:
				if left--; err != nil {
					t.Fatal(err)
				}
			case <-late:
				if tries++; tries == 1 {
					missed++
					t.Errorf("round %d: a request was not read in 2 s, while readers waited for one", round)
				} else if tries > 100 {
					srv.Unmount()
					t.Fatalf("round %d: it is not read either when others come", round)
				}
				late = time.After(10 * time.Millisecond)
				go files["other"].Stat() // has the readers look
			}
		}
	}
}

// TestStopWakesEveryReader stops, starts and unmounts a server that has many
// idle readers: what ends one of them has to reach them all.
func TestStopWakesEveryReader(t *testing.T) {
	srv, mnt, served := mountHandoverFS(t, &waitFS{posted: make(chan struct{})}, nil)
	stat := func(name string) error {
		f, err := os.Open(mnt + "/" + name)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = f.Stat()
		return err
	}
	// Each request that waits for another one keeps a reader busy, and has
	// another one started. They all read again after that.
	const n = 12
	idle := func() {
		done := make(chan error, 2*n)
		for i := 0; i < 2*n; i++ {
			go func(name string) { done <- stat(name) }([]string{"wait", "post"}[i%2])
		}
		for i := 0; i < 2*n; i++ {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	for i := 0; i < 5; i++ {
		idle()
		readers := srv.DebugData()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := srv.Stop(ctx)
		cancel()
		if errStart := srv.Start(); err != nil || errStart != nil {
			t.Fatalf("%s: stop: %v, start: %v", readers, err, errStart)
		}
		if err := stat("other"); err != nil {
			t.Fatal(err)
		}
	}
	idle()
	if err := srv.Unmount(); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, served, "Serve")
}
