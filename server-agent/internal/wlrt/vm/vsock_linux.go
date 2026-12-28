// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package vm

import (
	"context"
	"fmt"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// vsockAddr is a vsock endpoint as a net.Addr.
type vsockAddr struct{ cid, port uint32 }

func (vsockAddr) Network() string  { return "vsock" }
func (a vsockAddr) String() string { return fmt.Sprintf("%d:%d", a.cid, a.port) }

// vsockConn is a stream connection over an AF_VSOCK socket. net.FileConn
// rejects AF_VSOCK (it only knows inet and unix sockets), so the pollable
// os.File carries the deadlines itself.
type vsockConn struct {
	*os.File
	local, remote vsockAddr
}

func (c *vsockConn) LocalAddr() net.Addr  { return c.local }
func (c *vsockConn) RemoteAddr() net.Addr { return c.remote }

// CloseWrite half-closes the stream: the guest's tcp bridge passes the EOF
// on and keeps sending the response (httputil.ReverseProxy half-closes an
// upgraded backend connection when the client's side ends).
func (c *vsockConn) CloseWrite() error {
	rc, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	if err := rc.Control(func(fd uintptr) { serr = unix.Shutdown(int(fd), unix.SHUT_WR) }); err != nil {
		return err
	}
	return serr
}

// DialVsock connects to cid:port over AF_VSOCK, honouring ctx.
func DialVsock(ctx context.Context, cid, port uint32) (net.Conn, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("vsock socket: %w", err)
	}
	f := os.NewFile(uintptr(fd), "vsock")
	if f == nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("vsock: invalid fd")
	}
	err = unix.Connect(fd, &unix.SockaddrVM{CID: cid, Port: port})
	switch err {
	case nil:
	case unix.EINPROGRESS:
		err = waitConnected(ctx, f, fd)
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("vsock connect %d:%d: %w", cid, port, err)
	}
	return &vsockConn{File: f, remote: vsockAddr{cid, port}}, nil
}

// waitConnected waits for the pending connect to finish and reads SO_ERROR.
func waitConnected(ctx context.Context, f *os.File, fd int) error {
	if dl, ok := ctx.Deadline(); ok {
		_ = f.SetWriteDeadline(dl)
	}
	disarm := armCancel(ctx, f.SetWriteDeadline)
	defer disarm()
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var soErr error
	werr := rc.Write(func(uintptr) bool {
		v, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
		switch {
		case err != nil:
			soErr = err
		case v != 0:
			soErr = unix.Errno(v)
		default:
			// SO_ERROR is 0 while the connect is still pending too.
			if _, perr := unix.Getpeername(fd); perr == unix.ENOTCONN {
				return false
			}
		}
		return true
	})
	// A cancel that raced the finished connect counts as cancelled: the
	// callback may have left a past write deadline on the socket, and
	// disarm waits for it, so the file is never returned half-poisoned.
	if disarm() {
		return ctx.Err()
	}
	if werr != nil {
		return werr
	}
	_ = f.SetWriteDeadline(time.Time{})
	return soErr
}
