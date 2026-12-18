// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

type pipeConn struct {
	net.Conn
	local, remote net.Addr
}

func (c *pipeConn) LocalAddr() net.Addr  { return c.local }
func (c *pipeConn) RemoteAddr() net.Addr { return c.remote }

type chanListener struct{ ch chan net.Conn }

func (l *chanListener) Accept() (net.Conn, error) {
	c, ok := <-l.ch
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}
func (l *chanListener) Close() error   { return nil }
func (l *chanListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4zero} }

func tcpAddr(ip string) net.Addr { return &net.TCPAddr{IP: net.ParseIP(ip), Port: 8790} }

func TestListenerPlaintextOnlyFromMeshOrLoopback(t *testing.T) {
	cases := []struct {
		local, remote string
		served        bool
	}{
		{"192.168.1.10", "192.168.1.5", false},
		{"127.0.0.1", "127.0.0.1", true},
		{"100.64.0.1", "100.64.1.2", true},
		{"100.127.255.254", "100.100.1.1", true},
		{"::1", "::1", true},
		{"::ffff:100.64.0.1", "::ffff:100.64.1.2", true},
		{"100.64.0.1", "127.0.0.1", false},
		{"127.0.0.1", "192.168.1.5", false},
		{"100.64.0.1", "192.168.1.5", false},
		{"100.128.0.1", "100.128.0.2", false},
		{"0.0.0.0", "10.0.0.1", false},
	}
	for _, c := range cases {
		inner := &chanListener{ch: make(chan net.Conn, 2)}
		l := meshOrLoopbackOnly(inner, func() *tls.Config { return nil })
		mine, _ := net.Pipe()
		inner.ch <- &pipeConn{Conn: mine, local: tcpAddr(c.local), remote: tcpAddr(c.remote)}
		sentinel, _ := net.Pipe()
		inner.ch <- &pipeConn{Conn: sentinel, local: tcpAddr("127.0.0.1"), remote: tcpAddr("127.0.0.1")}
		got, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		if served := got.(*pipeConn).Conn == mine; served != c.served {
			t.Errorf("%s <- %s: served=%v, want %v", c.local, c.remote, served, c.served)
		}
	}
}

func TestStartRouterIdempotentRebindAndStop(t *testing.T) {
	rt := New(Options{GOOS: "linux"})
	defer rt.Close()
	rt.Apply(Document{RouterToken: "tok"})
	if err := rt.StartRouter("127.0.0.1", 0, nil); err != nil || rt.routerAddr() != "" {
		t.Fatalf("port 0 must not listen: %v %q", err, rt.routerAddr())
	}
	free := func() int {
		l, _ := net.Listen("tcp", "127.0.0.1:0")
		defer l.Close()
		return l.Addr().(*net.TCPAddr).Port
	}
	p1, p2 := free(), free()
	if err := rt.StartRouter("127.0.0.1", p1, nil); err != nil {
		t.Fatal(err)
	}
	a1 := rt.routerAddr()
	if err := rt.StartRouter("127.0.0.1", p1, nil); err != nil || rt.routerAddr() != a1 {
		t.Fatalf("same port must keep the listener: %v", err)
	}
	if err := rt.StartRouter("127.0.0.1", p2, nil); err != nil || rt.routerAddr() == a1 {
		t.Fatalf("port change must rebind: %v", err)
	}
	if _, err := net.DialTimeout("tcp", a1, 200*time.Millisecond); err == nil {
		t.Error("old port still listening")
	}
	// Plaintext loopback request: wrong token is 401, right token reaches Ensure (unknown id -> 404).
	for tok, want := range map[string]int{"bad": 401, "tok": 404} {
		req, _ := http.NewRequest(http.MethodGet, "http://"+rt.routerAddr()+"/c/nope/x", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("token %q: %d, want %d", tok, resp.StatusCode, want)
		}
	}
	if err := rt.StartRouter("127.0.0.1", 0, nil); err != nil || rt.routerAddr() != "" {
		t.Fatalf("port 0 must stop: %v", err)
	}
}
