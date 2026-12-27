// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import (
	"errors"
	"net"
	"testing"
)

type cidTestAddr uint32

func (cidTestAddr) Network() string { return "vsock" }
func (cidTestAddr) String() string  { return "vsock" }
func (a cidTestAddr) CID() uint32   { return uint32(a) }

type peerConn struct {
	net.Conn
	remote net.Addr
	closed bool
}

func (c *peerConn) RemoteAddr() net.Addr { return c.remote }
func (c *peerConn) Close() error         { c.closed = true; return nil }

type queueListener struct {
	net.Listener
	conns []*peerConn
}

func (l *queueListener) Accept() (net.Conn, error) {
	if len(l.conns) == 0 {
		return nil, errors.New("closed")
	}
	c := l.conns[0]
	l.conns = l.conns[1:]
	return c, nil
}

// TestHostOnlyListener pins that the guest's vsock servers accept only the
// host (CID 2): a connection from any other CID, or of an address without a
// CID, is closed and never handed to the server.
func TestHostOnlyListener(t *testing.T) {
	other := &peerConn{remote: cidTestAddr(3)}
	local := &peerConn{remote: cidTestAddr(1)}
	plain := &peerConn{remote: &net.TCPAddr{}}
	host := &peerConn{remote: cidTestAddr(2)}
	l := hostOnly(&queueListener{conns: []*peerConn{other, local, plain, host}})
	c, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	if c != host {
		t.Fatalf("accepted %v, want the host connection", c.RemoteAddr())
	}
	for _, refused := range []*peerConn{other, local, plain} {
		if !refused.closed {
			t.Errorf("connection from %v not closed", refused.remote)
		}
	}
	if host.closed {
		t.Error("host connection closed")
	}
	if _, err := l.Accept(); err == nil {
		t.Error("Accept after the queue ran out succeeded")
	}
}
