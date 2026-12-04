// Copyright 2026 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package fuse

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/seaweedfs/go-fuse/v2/internal/testutil"
)

const handoverContent = "hello, handover\n"

// handoverFS is a tiny file system with a fixed inode numbering, so
// that a second instance can take over without any state transfer:
// inode 1 is the root, inode 2 is "file".
type handoverFS struct {
	defaultRawFileSystem

	inits     atomic.Int32 // Init calls
	unmounts  atomic.Int32 // OnUnmount calls
	lookups   atomic.Int32
	reads     atomic.Int32
	written   atomic.Int64  // bytes in Write requests
	maxWrite  atomic.Int64  // largest Write request
	blockOnce chan struct{} // if non-nil, Lookup waits for it to close
	entered   chan struct{} // receives when a Lookup starts blocking
}

func (fs *handoverFS) Init(*Server) { fs.inits.Add(1) }

func (fs *handoverFS) OnUnmount() { fs.unmounts.Add(1) }

func (fs *handoverFS) Lookup(cancel <-chan struct{}, h *InHeader, name string, out *EntryOut) Status {
	fs.lookups.Add(1)
	if fs.blockOnce != nil {
		select {
		case fs.entered <- struct{}{}:
		default:
		}
		<-fs.blockOnce
	}
	if h.NodeId != 1 || name != "file" {
		return ENOENT
	}
	*out = EntryOut{NodeId: 2, Attr: fs.attr(2)}
	return OK
}

func (fs *handoverFS) attr(ino uint64) Attr {
	if ino == 1 {
		return Attr{Ino: 1, Mode: S_IFDIR | 0755, Nlink: 2,
			Owner: Owner{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())}}
	}
	return Attr{Ino: 2, Mode: S_IFREG | 0644, Nlink: 1, Size: uint64(len(handoverContent)),
		Owner: Owner{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())}}
}

func (fs *handoverFS) GetAttr(cancel <-chan struct{}, in *GetAttrIn, out *AttrOut) Status {
	if in.NodeId != 1 && in.NodeId != 2 {
		return ENOENT
	}
	out.Attr = fs.attr(in.NodeId)
	return OK
}

func (fs *handoverFS) Write(cancel <-chan struct{}, in *WriteIn, data []byte) (uint32, Status) {
	fs.written.Add(int64(len(data)))
	for {
		m := fs.maxWrite.Load()
		if int64(len(data)) <= m || fs.maxWrite.CompareAndSwap(m, int64(len(data))) {
			break
		}
	}
	return uint32(len(data)), OK
}

func (fs *handoverFS) Open(cancel <-chan struct{}, in *OpenIn, out *OpenOut) Status {
	if in.NodeId != 2 {
		return ENOENT
	}
	// Direct IO: every read is a request, nothing comes from the page cache.
	out.OpenFlags = FOPEN_DIRECT_IO
	return OK
}

func (fs *handoverFS) Read(cancel <-chan struct{}, in *ReadIn, buf []byte) (ReadResult, Status) {
	fs.reads.Add(1)
	if in.NodeId != 2 {
		return nil, ENOENT
	}
	if int(in.Offset) >= len(handoverContent) {
		return ReadResultData(nil), OK
	}
	return ReadResultData([]byte(handoverContent[in.Offset:])), OK
}

// latencyOps records the names of the operations the kernel sent.
type latencyOps struct {
	mu  sync.Mutex
	ops map[string]int
}

func (l *latencyOps) Add(name string, dt time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ops == nil {
		l.ops = map[string]int{}
	}
	l.ops[name]++
}

func (l *latencyOps) count(name string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ops[name]
}

// mountHandoverFS mounts fs on a new directory, serves it, and
// unmounts it on cleanup.
func mountHandoverFS(t *testing.T, fs RawFileSystem, opts *MountOptions) (*Server, string, chan struct{}) {
	t.Helper()
	mnt := t.TempDir()
	if opts == nil {
		opts = &MountOptions{}
	}
	opts.Debug = testutil.VerboseTest()
	opts.Stoppable = true
	// As root, mount without fusermount, which a minimal container lacks.
	opts.DirectMount = os.Geteuid() == 0
	srv, err := NewServer(fs, mnt, opts)
	if err != nil {
		t.Skipf("cannot mount (no /dev/fuse or fusermount?): %v", err)
	}
	t.Cleanup(func() { forceUnmount(srv, mnt) })
	served := make(chan struct{})
	go func() {
		srv.Serve()
		close(served)
	}()
	if err := srv.WaitMount(); err != nil {
		t.Fatal(err)
	}
	return srv, mnt, served
}

// forceUnmount makes sure nothing stays mounted, whatever state the
// test left the server in.
func forceUnmount(srv *Server, mnt string) {
	srv.Unmount()
	if b, err := fusermountBinary(); err == nil {
		exec.Command(b, "-u", "-z", mnt).Run()
	}
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not finish", what)
	}
}

func readHandoverFile(t *testing.T, f *os.File) {
	t.Helper()
	buf := make([]byte, 100)
	n, err := f.ReadAt(buf, 0)
	if err != nil && n == 0 {
		t.Fatalf("read: %v", err)
	}
	if string(buf[:n]) != handoverContent {
		t.Fatalf("read %q, want %q", buf[:n], handoverContent)
	}
}

func TestHandover(t *testing.T) {
	fsA := &handoverFS{}
	srvA, mnt, servedA := mountHandoverFS(t, fsA, nil)
	if fsA.inits.Load() != 1 {
		t.Fatalf("A: %d Init calls", fsA.inits.Load())
	}

	// Open the file, and keep it open across the handover.
	f, err := os.Open(mnt + "/file")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	readHandoverFile(t, f)

	// A background load that stats and reads without pause, so that
	// requests arrive while the server is stopped.
	var iterations, failures atomic.Int64
	var firstErr atomic.Value
	stopLoad := make(chan struct{})
	loadDone := make(chan struct{})
	go func() {
		defer close(loadDone)
		buf := make([]byte, 100)
		for {
			select {
			case <-stopLoad:
				return
			default:
			}
			_, err := os.Stat(mnt + "/file")
			if err == nil {
				var n int
				n, err = f.ReadAt(buf, 0)
				if err != nil && n == len(handoverContent) {
					err = nil // EOF with full data
				}
			}
			if err != nil {
				failures.Add(1)
				firstErr.CompareAndSwap(nil, err)
			}
			iterations.Add(1)
		}
	}()
	stopLoadFn := func() {
		select {
		case <-stopLoad:
		default:
			close(stopLoad)
		}
		<-loadDone
	}
	defer stopLoadFn()
	for iterations.Load() < 20 {
		time.Sleep(time.Millisecond)
	}

	// Hand over.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srvA.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-servedA:
		t.Fatal("A: Serve returned although the server is only stopped")
	case <-time.After(100 * time.Millisecond):
	}
	// The load keeps sending requests; they queue up in the kernel.
	itStopped := iterations.Load()
	time.Sleep(100 * time.Millisecond)
	if d := iterations.Load() - itStopped; d > 2 {
		t.Errorf("%d requests were answered while stopped", d)
	}

	d, err := srvA.Dev()
	if err != nil {
		t.Fatal(err)
	}
	if in, out := d.Init(); in.Major == 0 || out.Major == 0 || out.MaxWrite == 0 {
		t.Fatalf("Dev without negotiation: %+v %+v", in, out)
	}

	fsB := &handoverFS{}
	opsB := &latencyOps{}
	srvB, err := NewServerFromDev(fsB, d, mnt, &MountOptions{Debug: testutil.VerboseTest()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { forceUnmount(srvB, mnt) })
	srvB.RecordLatencies(opsB)
	if fsB.inits.Load() != 1 {
		t.Errorf("B: %d Init calls, want 1", fsB.inits.Load())
	}
	servedB := make(chan struct{})
	go func() {
		srvB.Serve()
		close(servedB)
	}()
	if err := srvB.WaitMount(); err != nil {
		t.Fatal(err)
	}
	if got, want := srvB.KernelSettings().Minor, srvA.KernelSettings().Minor; got != want {
		t.Errorf("B kernel minor %d, A %d", got, want)
	}

	// A finishes without unmounting.
	if err := srvA.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, servedA, "A.Serve")
	if fsA.unmounts.Load() != 1 {
		t.Errorf("A: %d OnUnmount calls", fsA.unmounts.Load())
	}
	if err := srvA.Start(); err == nil {
		t.Error("A.Start after Shutdown succeeded")
	}
	if _, err := srvA.Dev(); err == nil {
		t.Error("A.Dev after Shutdown succeeded")
	}

	// The load continues through B.
	itB := iterations.Load()
	for iterations.Load() < itB+20 {
		time.Sleep(time.Millisecond)
	}
	stopLoadFn()
	if n := failures.Load(); n > 0 {
		t.Errorf("%d failures during the handover, first: %v", n, firstErr.Load())
	}

	// The old fd still reads, and new lookups, opens and reads work, all via B.
	readHandoverFile(t, f)
	lookupsB := fsB.lookups.Load()
	g, err := os.Open(mnt + "/file")
	if err != nil {
		t.Fatal(err)
	}
	readHandoverFile(t, g)
	g.Close()
	if _, err := os.Stat(mnt + "/nonexistent"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stat nonexistent: %v", err)
	}
	if fsB.lookups.Load() <= lookupsB || fsB.reads.Load() == 0 {
		t.Errorf("B served lookups=%d (was %d) reads=%d", fsB.lookups.Load(), lookupsB, fsB.reads.Load())
	}
	if n := opsB.count("INIT"); n != 0 {
		t.Errorf("B received %d INIT requests", n)
	}
	if fsA.unmounts.Load() != 1 {
		t.Error("A was unmounted")
	}

	// Unmount via B.
	f.Close()
	if err := srvB.Unmount(); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, servedB, "B.Serve")
	if fsB.unmounts.Load() != 1 {
		t.Errorf("B: %d OnUnmount calls", fsB.unmounts.Load())
	}
}

func TestStopTimeoutAndStart(t *testing.T) {
	fs := &handoverFS{blockOnce: make(chan struct{}), entered: make(chan struct{}, 1)}
	srv, mnt, served := mountHandoverFS(t, fs, nil)
	unblock := sync.OnceFunc(func() { close(fs.blockOnce) })
	// Registered after the unmount of mountHandoverFS, so it runs first:
	// a failed test must not leave a handler that blocks the unmount.
	t.Cleanup(unblock)

	// Start on a running server does nothing.
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}

	// A handler that does not return.
	statErr := make(chan error, 2)
	go func() {
		_, err := os.Stat(mnt + "/file")
		statErr <- err
	}()
	select {
	case <-fs.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("handler not entered")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := srv.Stop(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop: %v, want deadline exceeded", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("Stop took %v", time.Since(start))
	}

	// The server is stopped: a second request is not answered. It
	// stays in the kernel's queue.
	go func() {
		_, err := os.Stat(mnt + "/file")
		statErr <- err
	}()
	select {
	case err := <-statErr:
		t.Fatalf("stat completed while stopped and blocked: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if n := fs.lookups.Load(); n != 1 {
		t.Errorf("%d lookups while stopped, want 1", n)
	}
	select {
	case <-served:
		t.Fatal("Serve returned on a stopped server")
	default:
	}

	// Unblock the handler; now Stop completes. The first stat still
	// needs a GETATTR after its LOOKUP, and the second is not read yet:
	// both wait for Start.
	unblock()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if err := srv.Stop(ctx2); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-statErr:
		t.Fatalf("stat completed while stopped: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	// Stop is idempotent.
	if err := srv.Stop(ctx2); err != nil {
		t.Fatal(err)
	}

	// Resume: the queued requests are answered, new ones too.
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		select {
		case err := <-statErr:
			if err != nil {
				t.Errorf("queued stat: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("queued stat not answered after Start")
		}
	}
	f, err := os.Open(mnt + "/file")
	if err != nil {
		t.Fatal(err)
	}
	readHandoverFile(t, f)
	f.Close()

	// Stop and Start repeatedly, with load.
	for i := 0; i < 20; i++ {
		if err := srv.Stop(ctx2); err != nil {
			t.Fatal(err)
		}
		if err := srv.Start(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(mnt + "/file"); err != nil {
			t.Fatal(err)
		}
	}

	// Stopped, then unmounted: Serve returns, Start fails.
	if err := srv.Stop(ctx2); err != nil {
		t.Fatal(err)
	}
	if err := srv.Unmount(); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, served, "Serve after Unmount of a stopped server")
	if err := srv.Start(); err == nil {
		t.Error("Start after Unmount succeeded")
	}
	if err := srv.Stop(ctx2); err == nil {
		t.Error("Stop after Unmount succeeded")
	}
	if fs.unmounts.Load() != 1 {
		t.Errorf("%d OnUnmount calls", fs.unmounts.Load())
	}
}

func fdClosed(fd int) bool {
	_, err := fcntlGetFd(fd)
	return err == syscall.EBADF
}

func fcntlGetFd(fd int) (int, error) {
	r, _, e := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
	if e != 0 {
		return -1, e
	}
	return int(r), nil
}

func TestNewServerFromDevRefusals(t *testing.T) {
	// Not negotiated.
	fd, err := syscall.Open("/dev/null", syscall.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewServerFromDev(&handoverFS{}, NewDev(fd, nil, nil), t.TempDir(), nil); err == nil {
		t.Error("non-negotiated Dev accepted")
	} else if !strings.Contains(err.Error(), "negotiated") {
		t.Errorf("unclear error: %v", err)
	}
	if !fdClosed(fd) {
		t.Error("fd of a refused Dev stays open")
	}
	if _, err := NewServerFromDev(&handoverFS{}, nil, t.TempDir(), nil); err == nil {
		t.Error("nil Dev accepted")
	}

	// A real connection.
	fs := &handoverFS{}
	srv, _, _ := mountHandoverFS(t, fs, &MountOptions{EnableLocks: true})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Stop(ctx); err != nil {
		t.Fatal(err)
	}

	// Unsupported protocol version.
	d, err := srv.Dev()
	if err != nil {
		t.Fatal(err)
	}
	in, out := d.Init()
	dfd := d.Fd()
	old := in
	old.Minor = 2
	oldOut := out
	oldOut.Minor = 2
	_, err = NewServerFromDev(&handoverFS{}, NewDev(d.release(), &old, &oldOut), "", nil)
	if err == nil || !strings.Contains(err.Error(), "protocol version") {
		t.Errorf("old protocol: %v", err)
	}
	if !fdClosed(dfd) {
		t.Error("fd of a refused Dev stays open")
	}

	// A protocol version newer than this package: a server built with a
	// newer go-fuse negotiated it.
	d, err = srv.Dev()
	if err != nil {
		t.Fatal(err)
	}
	in, out = d.Init()
	dfd = d.Fd()
	out.Minor = _OUR_MINOR_VERSION + 1
	_, err = NewServerFromDev(&handoverFS{}, NewDev(d.release(), &in, &out), "", nil)
	if err == nil || !strings.Contains(err.Error(), "protocol version") {
		t.Errorf("newer protocol: %v", err)
	}
	if !fdClosed(dfd) {
		t.Error("fd of a refused Dev stays open")
	}

	// Unknown capability bits.
	d, err = srv.Dev()
	if err != nil {
		t.Fatal(err)
	}
	in, out = d.Init()
	dfd = d.Fd()
	out.Flags2 |= 1 << 31 // bit 63
	_, err = NewServerFromDev(&handoverFS{}, NewDev(d.release(), &in, &out), "", nil)
	if err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Errorf("unknown capabilities: %v", err)
	}
	if !fdClosed(dfd) {
		t.Error("fd of a refused Dev stays open")
	}

	// A server created from a Dev works, and the original server can
	// resume: a failed handover is rolled back with Start.
	d, err = srv.Dev()
	if err != nil {
		t.Fatal(err)
	}
	fsB := &handoverFS{}
	srvB, err := NewServerFromDev(fsB, d, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// B never serves; closing its device only drops its fd.
	if err := srvB.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if fsB.unmounts.Load() != 1 {
		t.Error("B.OnUnmount not called by Shutdown")
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
}

// TestHandoverAdoptsNegotiation: a server created with options that
// differ from the negotiation serves the connection as negotiated.
func TestHandoverAdoptsNegotiation(t *testing.T) {
	fsA := &handoverFS{}
	srvA, mnt, servedA := mountHandoverFS(t, fsA, &MountOptions{MaxWrite: 1 << 20, EnableLocks: true})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srvA.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	d, err := srvA.Dev()
	if err != nil {
		t.Fatal(err)
	}
	_, out := d.Init()
	if out.MaxWrite <= 64*1024 {
		t.Skipf("kernel negotiated only MaxWrite %d", out.MaxWrite)
	}

	// B asks for a much smaller MaxWrite and no locks.
	fsB := &handoverFS{}
	srvB, err := NewServerFromDev(fsB, d, mnt, &MountOptions{MaxWrite: 64 * 1024, Debug: testutil.VerboseTest()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { forceUnmount(srvB, mnt) })
	if srvB.opts.MaxWrite != int(out.MaxWrite) || !srvB.opts.EnableLocks {
		t.Errorf("B did not adopt the negotiation: MaxWrite %d, EnableLocks %v", srvB.opts.MaxWrite, srvB.opts.EnableLocks)
	}
	servedB := make(chan struct{})
	go func() {
		srvB.Serve()
		close(servedB)
	}()
	if err := srvA.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, servedA, "A.Serve")

	// A write of several MiB arrives in requests as large as negotiated.
	f, err := os.OpenFile(mnt+"/file", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4<<20+4096)
	n, err := f.Write(buf)
	f.Close()
	if err != nil || n != len(buf) {
		t.Fatalf("write: %d, %v", n, err)
	}
	if got := fsB.written.Load(); got != int64(len(buf)) {
		t.Errorf("B received %d bytes, want %d", got, len(buf))
	}
	if got := fsB.maxWrite.Load(); got <= 64*1024 || got > int64(out.MaxWrite) {
		t.Errorf("largest write request %d, negotiated MaxWrite %d", got, out.MaxWrite)
	}
	if err := srvB.Unmount(); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, servedB, "B.Serve")
}

// TestStopNeedsStoppable: a server whose readers block in read(2) refuses to
// stop, and keeps serving.
func TestStopNeedsStoppable(t *testing.T) {
	mnt := t.TempDir()
	srv, err := NewServer(&handoverFS{}, mnt, &MountOptions{Debug: testutil.VerboseTest(), DirectMount: os.Geteuid() == 0})
	if err != nil {
		t.Skipf("cannot mount: %v", err)
	}
	t.Cleanup(func() { forceUnmount(srv, mnt) })
	go srv.Serve()
	if err := srv.WaitMount(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Stop(ctx); err != errNotStoppable {
		t.Fatalf("Stop: %v, want %v", err, errNotStoppable)
	}
	if err := srv.Shutdown(ctx); err != errNotStoppable {
		t.Fatalf("Shutdown: %v, want %v", err, errNotStoppable)
	}
	if _, err := os.Stat(mnt + "/file"); err != nil {
		t.Fatalf("the server stopped serving: %v", err)
	}
	// Its connection can still be described, though nothing can take it over
	// while this server reads.
	d, err := srv.Dev()
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
}

func TestDevMarshalBinary(t *testing.T) {
	in := InitIn{Major: 7, Minor: 45, MaxReadAhead: 1 << 20, Flags: 0x1234, Flags2: 0x56}
	in.Unique = 2
	out := InitOut{Major: 7, Minor: 28, MaxWrite: 1 << 20, MaxPages: 256, Flags: 0x34, Flags2: 0x2, MaxStackDepth: 1}
	b, err := NewDev(-1, &in, &out).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	d := NewDev(-1, nil, nil)
	if err := d.UnmarshalBinary(b); err != nil {
		t.Fatal(err)
	}
	if gotIn, gotOut := d.Init(); gotIn != in || gotOut != out {
		t.Fatalf("round trip: %+v %+v", gotIn, gotOut)
	}
	if _, err := NewDev(-1, nil, nil).MarshalBinary(); err == nil {
		t.Error("a Dev without negotiation was marshalled")
	}

	// An image from a version with a shorter InitOut: the tail is zero.
	inLen := int(unsafe.Sizeof(in))
	short := append([]byte{}, b[:4+inLen]...)
	short = binary.LittleEndian.AppendUint32(short, 24)
	short = append(short, b[4+inLen+4:4+inLen+4+24]...)
	d = NewDev(-1, nil, nil)
	if err := d.UnmarshalBinary(short); err != nil {
		t.Fatal(err)
	}
	if _, gotOut := d.Init(); gotOut.Minor != 28 || gotOut.MaxWrite != 1<<20 || gotOut.MaxPages != 0 || gotOut.Flags2 != 0 {
		t.Errorf("short image: %+v", gotOut)
	}
	// And from one with a longer InitOut: the excess is ignored.
	long := append([]byte{}, b[:4+inLen]...)
	long = binary.LittleEndian.AppendUint32(long, uint32(unsafe.Sizeof(out))+8)
	long = append(long, b[4+inLen+4:]...)
	long = append(long, 1, 2, 3, 4, 5, 6, 7, 8)
	d = NewDev(-1, nil, nil)
	if err := d.UnmarshalBinary(long); err != nil {
		t.Fatal(err)
	}
	if _, gotOut := d.Init(); gotOut != out {
		t.Errorf("long image: %+v", gotOut)
	}

	for _, bad := range [][]byte{nil, b[:3], b[:10], b[:len(b)-1], append(append([]byte{}, b...), 0)} {
		if err := NewDev(-1, nil, nil).UnmarshalBinary(bad); err == nil {
			t.Errorf("an image of %d bytes was accepted", len(bad))
		}
	}
}
