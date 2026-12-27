// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRuntimeDialTCPAndNoVMBackend(t *testing.T) {
	r := New(Options{GOOS: "linux"})
	t.Cleanup(r.Close)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan struct{})
	go func() {
		c, err := ln.Accept()
		if err == nil {
			_ = c.Close()
			close(accepted)
		}
	}()
	conn, err := r.dial(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("tcp dial: %v", err)
	}
	_ = conn.Close()
	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the listener saw no connection")
	}
	// A vsock address is never resolved or dialled over tcp: without a vm
	// backend it fails as such.
	conn, err = r.dial(context.Background(), "tcp", "vm-1.vsock:80")
	if conn != nil {
		_ = conn.Close()
	}
	if !errors.Is(err, errNoVMBackend) {
		t.Fatalf("vsock dial without a vm backend: %v, want errNoVMBackend", err)
	}
}

// recordingTransport answers every request itself and records it.
type recordingTransport struct {
	mu   sync.Mutex
	reqs []*http.Request
}

func (rt *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	rt.reqs = append(rt.reqs, req.Clone(context.Background()))
	rt.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{}, Body: io.NopCloser(strings.NewReader("via transport")), Request: req,
	}, nil
}

func TestProxyUsesRuntimeTransport(t *testing.T) {
	tr := &recordingTransport{}
	// The address only the transport can reach: a tcp dial of it fails.
	fe := &fakeEnsurer{addr: "vm-1.vsock:80", roundTrip: tr}
	srv := routerServer(t, fe)
	resp := authedGet(t, srv.URL+"/c/abc/a%2Fb/sub?x=1;y=two", nil)
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(b) != "via transport" {
		t.Fatalf("status %d body %q", resp.StatusCode, b)
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.reqs) != 1 {
		t.Fatalf("transport saw %d requests, want 1", len(tr.reqs))
	}
	got := tr.reqs[0]
	if got.URL.Host != "vm-1.vsock:80" || got.URL.EscapedPath() != "/a%2Fb/sub" || got.URL.RawQuery != "x=1;y=two" {
		t.Errorf("transport got %s %s ? %s", got.URL.Host, got.URL.EscapedPath(), got.URL.RawQuery)
	}
	if got.Header.Get("Authorization") != "" {
		t.Error("Authorization reached the transport")
	}
}

// pipeDialer dials an in-memory pipe whose far end serve handles; addrs
// records every dialled address.
type pipeDialer struct {
	mu    sync.Mutex
	addrs []string
	serve func(c net.Conn)
}

func (p *pipeDialer) dial(_ context.Context, network, addr string) (net.Conn, error) {
	p.mu.Lock()
	p.addrs = append(p.addrs, network+" "+addr)
	p.mu.Unlock()
	client, server := net.Pipe()
	go p.serve(server)
	return client, nil
}

func (p *pipeDialer) dialled() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.addrs...)
}

func TestHealthCheckUsesDialer(t *testing.T) {
	// HTTP mode: the request travels over the dialer.
	httpPeer := &pipeDialer{serve: func(c net.Conn) {
		defer c.Close()
		req, err := http.ReadRequest(bufio.NewReader(c))
		if err != nil {
			return
		}
		if req.URL.Path == "/healthz" {
			_, _ = io.WriteString(c, "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
			return
		}
		_, _ = io.WriteString(c, "HTTP/1.1 503 Service Unavailable\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
	}}
	if !healthCheckVia(context.Background(), httpPeer.dial, "vm-1.vsock:8080", "/healthz") {
		t.Fatal("a 204 over the dialer reported not ready")
	}
	if healthCheckVia(context.Background(), httpPeer.dial, "vm-1.vsock:8080", "/other") {
		t.Fatal("a 503 over the dialer reported ready")
	}
	if got := httpPeer.dialled(); len(got) != 2 || got[0] != "tcp vm-1.vsock:8080" {
		t.Fatalf("dialled %v", got)
	}

	// TCP mode: a peer that keeps the connection open is ready, after
	// holding it for tcpSettle.
	release, held := make(chan struct{}), make(chan struct{})
	holdPeer := &pipeDialer{serve: func(c net.Conn) {
		defer close(held)
		<-release
		_ = c.Close()
	}}
	start := time.Now()
	ok := healthCheckVia(context.Background(), holdPeer.dial, "vm-1.vsock:9000", "")
	elapsed := time.Since(start)
	close(release)
	if !ok {
		t.Fatal("a held connection reported not ready")
	}
	if elapsed < tcpSettle {
		t.Fatalf("tcp readiness answered after %v, want at least %v", elapsed, tcpSettle)
	}
	// A peer that closes at once (Docker's port proxy with no app) is not.
	closePeer := &pipeDialer{serve: func(c net.Conn) { _ = c.Close() }}
	if healthCheckVia(context.Background(), closePeer.dial, "vm-1.vsock:9000", "") {
		t.Fatal("an accept-and-close peer reported ready")
	}
	<-held
}

func TestStopOrKillUsesAreaBackend(t *testing.T) {
	runtimeDocker, setDocker := newFakeDocker(), newFakeDocker()
	r := New(Options{Docker: runtimeDocker, GOOS: "linux"})
	t.Cleanup(r.Close)
	ia := &instanceAreas{iid: "inst-1"}
	ia.setContainer(dockerBackend{setDocker}, "d1")
	r.areas.setOpen(ia, true)
	r.closeAllAreas()
	if got := setDocker.callsWith("stop "); len(got) != 1 || got[0] != "stop d1" {
		t.Errorf("set backend stops %v, want [stop d1]", got)
	}
	if got := runtimeDocker.allCalls(); len(got) != 0 {
		t.Errorf("the runtime's Docker was called: %v", got)
	}
	if len(r.areas.openSets()) != 0 {
		t.Error("the set is still open after its final push")
	}
}

func TestRuntimeTransportWithoutVMBackend(t *testing.T) {
	r := New(Options{GOOS: "linux"})
	t.Cleanup(r.Close)
	req, err := http.NewRequest(http.MethodGet, "http://vm-1.vsock:80/", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := r.Transport().RoundTrip(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, errNoVMBackend) {
		t.Fatalf("RoundTrip to a vsock address without a vm backend: %v, want errNoVMBackend", err)
	}
}

func TestCloseClosesIdleInstanceConnections(t *testing.T) {
	closed := make(chan struct{})
	var once sync.Once
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateClosed {
			once.Do(func() { close(closed) })
		}
	}
	srv.Start()
	defer srv.Close()
	r := New(Options{GOOS: "linux"})
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := r.Transport().RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close() // the connection goes idle in the runtime's pool
	r.Close()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close left the idle instance connection open")
	}
}
