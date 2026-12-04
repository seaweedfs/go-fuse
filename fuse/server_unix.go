//go:build !linux && !windows

package fuse

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// OSX and FreeBSD has races when multiple routines read
// from the FUSE device: on unmount, sometime some reads
// do not error-out, meaning that unmount will hang.
const useSingleReader = true

func (ms *Server) write(req *request) Status {
	if req.outPayloadSize() == 0 {
		err := handleEINTR(func() error {
			_, err := unix.Write(ms.mountFd, req.outputBuf)
			return err
		})
		return ToStatus(err)
	}

	if req.fdData != nil {
		req.outPayload, req.status = req.fdData.Bytes(req.outPayload)
		req.serializeHeader(len(req.outPayload))
	}

	_, err := writev(int(ms.mountFd), [][]byte{req.outputBuf, req.outPayload})
	if req.readResult != nil {
		req.readResult.Done()
	}
	return ToStatus(err)
}

// Readers block in read(2), and cannot be woken: no Stop here.

func (ms *Server) initWake() error { return nil }

func (ms *Server) wake() {}

func (ms *Server) unwake() {}

func (ms *Server) closeWake() {}

func (ms *Server) readFD(dest []byte) (int, error) {
	return syscall.Read(ms.mountFd, dest)
}
