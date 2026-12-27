// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package vm

import (
	"context"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestVsockDialerCompiles(t *testing.T) {
	var d VsockDialer = DialVsock
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if c, err := d(ctx, 1, 1); err == nil {
		_ = c.Close()
		t.Fatal("dialing CID 1 must fail")
	}
}

func TestVsockConnCloseWriteHalfCloses(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	var c net.Conn = &vsockConn{File: os.NewFile(uintptr(fds[0]), "a")}
	peer := os.NewFile(uintptr(fds[1]), "b")
	defer func() { _ = c.Close(); _ = peer.Close() }()
	cw, ok := c.(interface{ CloseWrite() error })
	if !ok {
		t.Fatal("vsockConn has no CloseWrite: a proxy cannot half-close it")
	}
	if _, err := c.Write([]byte("req")); err != nil {
		t.Fatal(err)
	}
	if err := cw.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(peer)
	if err != nil || string(got) != "req" {
		t.Fatalf("peer read %q, %v; want req then EOF", got, err)
	}
	if _, err := peer.Write([]byte("resp")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "resp" {
		t.Fatalf("read after CloseWrite = %q, %v", buf, err)
	}
}
