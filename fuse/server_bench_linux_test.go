// Copyright 2026 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package fuse

import (
	"os"
	"testing"
)

// benchFS serves one file, "file", whose reads return zeroes. Nothing
// is cached by the kernel: attributes have no validity and the file is
// opened for direct IO, so every fstat and every read is a request.
type benchFS struct {
	defaultRawFileSystem
	data []byte
}

func (fs *benchFS) attr(ino uint64) Attr {
	owner := Owner{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())}
	if ino == 1 {
		return Attr{Ino: 1, Mode: S_IFDIR | 0755, Nlink: 2, Owner: owner}
	}
	return Attr{Ino: 2, Mode: S_IFREG | 0644, Nlink: 1, Size: 1 << 30, Owner: owner}
}

func (fs *benchFS) Lookup(cancel <-chan struct{}, h *InHeader, name string, out *EntryOut) Status {
	if h.NodeId != 1 || name != "file" {
		return ENOENT
	}
	*out = EntryOut{NodeId: 2, Attr: fs.attr(2)}
	return OK
}

func (fs *benchFS) GetAttr(cancel <-chan struct{}, in *GetAttrIn, out *AttrOut) Status {
	out.Attr = fs.attr(in.NodeId)
	return OK
}

func (fs *benchFS) Open(cancel <-chan struct{}, in *OpenIn, out *OpenOut) Status {
	out.OpenFlags = FOPEN_DIRECT_IO
	return OK
}

func (fs *benchFS) Read(cancel <-chan struct{}, in *ReadIn, buf []byte) (ReadResult, Status) {
	return ReadResultData(fs.data[:len(buf)]), OK
}

func mountBenchFS(b *testing.B, stoppable bool) *os.File {
	mnt := b.TempDir()
	srv, err := NewServer(&benchFS{data: make([]byte, 1<<20)}, mnt, &MountOptions{Stoppable: stoppable, DirectMount: os.Geteuid() == 0})
	if err != nil {
		b.Skipf("cannot mount: %v", err)
	}
	go srv.Serve()
	b.Cleanup(func() { srv.Unmount() })
	if err := srv.WaitMount(); err != nil {
		b.Fatal(err)
	}
	f, err := os.Open(mnt + "/file")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { f.Close() })
	return f
}

// The benchmarks run against a server that reads as servers always did, and
// against a stoppable one (MountOptions.Stoppable), whose readers wait in
// epoll_wait.

func benchModes(b *testing.B, fn func(b *testing.B, f *os.File)) {
	for _, mode := range []struct {
		name      string
		stoppable bool
	}{{"blocking", false}, {"stoppable", true}} {
		b.Run(mode.name, func(b *testing.B) {
			f := mountBenchFS(b, mode.stoppable)
			b.ResetTimer()
			fn(b, f)
		})
	}
}

// One caller: each request finds the readers idle.
func BenchmarkServerStat(b *testing.B) {
	benchModes(b, func(b *testing.B, f *os.File) {
		for i := 0; i < b.N; i++ {
			if _, err := f.Stat(); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkServerRead128k(b *testing.B) {
	benchModes(b, func(b *testing.B, f *os.File) {
		buf := make([]byte, 128<<10)
		b.SetBytes(int64(len(buf)))
		for i := 0; i < b.N; i++ {
			if _, err := f.ReadAt(buf, 0); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// Several callers: requests queue up, and readers find the next one
// without waiting.
func BenchmarkServerStatParallel(b *testing.B) {
	benchModes(b, func(b *testing.B, f *os.File) {
		b.SetParallelism(4)
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if _, err := f.Stat(); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})
}

func BenchmarkServerRead128kParallel(b *testing.B) {
	benchModes(b, func(b *testing.B, f *os.File) {
		b.SetBytes(128 << 10)
		b.SetParallelism(4)
		b.RunParallel(func(pb *testing.PB) {
			buf := make([]byte, 128<<10)
			for pb.Next() {
				if _, err := f.ReadAt(buf, 0); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})
}
