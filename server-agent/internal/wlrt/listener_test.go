// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"strconv"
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

// fastRouterRetry shortens the router's bind retry for a test.
func fastRouterRetry(rt *Runtime) {
	rt.routerMu.Lock()
	rt.routerRetryMin, rt.routerRetryMax = 10*time.Millisecond, 20*time.Millisecond
	rt.routerMu.Unlock()
}

func TestStartRouterRetriesAFailedBindWithoutANewDocument(t *testing.T) {
	rt := New(Options{GOOS: "linux"})
	defer rt.Close()
	fastRouterRetry(rt)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := busy.Addr().(*net.TCPAddr).Port
	if err := rt.StartRouter("127.0.0.1", port, nil); err == nil {
		t.Fatal("bind on a busy port succeeded")
	}
	if rt.routerAddr() != "" {
		t.Fatal("listening after a failed bind")
	}
	time.Sleep(50 * time.Millisecond) // a few retries against the busy port
	if rt.routerAddr() != "" {
		t.Fatal("listening while the port is still busy")
	}
	_ = busy.Close()
	waitFor(t, func() bool { return rt.routerAddr() != "" }, "the retried bind")
	// Port 0 ends the wish: no retry rebinds after it.
	if err := rt.StartRouter("127.0.0.1", 0, nil); err != nil || rt.routerAddr() != "" {
		t.Fatalf("port 0 must stop: %v", err)
	}
}

func TestStartRouterRetryStopsWhenThePortIsWithdrawn(t *testing.T) {
	rt := New(Options{GOOS: "linux"})
	defer rt.Close()
	fastRouterRetry(rt)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := busy.Addr().(*net.TCPAddr).Port
	_ = rt.StartRouter("127.0.0.1", port, nil)
	if err := rt.StartRouter("127.0.0.1", 0, nil); err != nil {
		t.Fatal(err)
	}
	_ = busy.Close()
	time.Sleep(60 * time.Millisecond)
	if rt.routerAddr() != "" {
		t.Fatal("a withdrawn port was bound by a stale retry")
	}
}

func TestDeadRouterServeIsClearedAndRebound(t *testing.T) {
	rt := New(Options{GOOS: "linux"})
	defer rt.Close()
	fastRouterRetry(rt)
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	if err := rt.StartRouter("127.0.0.1", port, nil); err != nil {
		t.Fatal(err)
	}
	rt.routerMu.Lock()
	dead := rt.router
	rt.routerMu.Unlock()
	_ = dead.ln.Close() // Serve returns an error other than ErrServerClosed
	waitFor(t, func() bool {
		rt.routerMu.Lock()
		defer rt.routerMu.Unlock()
		return rt.router != nil && rt.router != dead
	}, "the rebind after Serve died")
	// The same document again keeps the new listener (idempotent).
	rt.routerMu.Lock()
	cur := rt.router
	rt.routerMu.Unlock()
	if err := rt.StartRouter("127.0.0.1", port, nil); err != nil {
		t.Fatal(err)
	}
	rt.routerMu.Lock()
	same := rt.router == cur
	rt.routerMu.Unlock()
	if !same {
		t.Fatal("same host and port must keep the running listener")
	}
	if c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second); err != nil {
		t.Fatalf("rebound router not reachable: %v", err)
	} else {
		_ = c.Close()
	}
}
