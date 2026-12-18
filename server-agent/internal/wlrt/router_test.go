// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type fakeEnsurer struct {
	addr     string
	err      error
	released atomic.Int32
	opened   atomic.Int32
	openRel  atomic.Int32
	gotID    atomic.Value
	block    chan struct{} // when set, Ensure waits for it to close
}

func (f *fakeEnsurer) Ensure(_ context.Context, id string) (string, func(), error) {
	f.gotID.Store(id)
	if f.block != nil {
		<-f.block
	}
	if f.err != nil {
		return "", noop, f.err
	}
	return f.addr, func() { f.released.Add(1) }, nil
}

func (f *fakeEnsurer) Open(string) func() {
	f.opened.Add(1)
	return func() { f.openRel.Add(1) }
}

const testToken = "s3cret-token"

// routerServer starts the real http.Server built by StartRouter with the
// router handler over fe.
func routerServer(t *testing.T, fe *fakeEnsurer) *httptest.Server {
	t.Helper()
	srv, _ := routerRuntime(t, fe)
	return srv
}

func routerRuntime(t *testing.T, fe *fakeEnsurer) (*httptest.Server, *Runtime) {
	t.Helper()
	rt := New(Options{GOOS: "linux"})
	t.Cleanup(rt.Close)
	rt.Apply(Document{RouterToken: testToken})
	rt.routerHandler = newRouter(fe, rt.routerToken, rt.upgraded.track)
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	if err := rt.StartRouter("127.0.0.1", port, nil); err != nil {
		t.Fatal(err)
	}
	return &httptest.Server{URL: "http://" + rt.routerAddr()}, rt
}

func hostOf(s *httptest.Server) string { return strings.TrimPrefix(s.URL, "http://") }

func authedGet(t *testing.T, url string, hdr map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestRouterRejectsWrongToken(t *testing.T) {
	fe := &fakeEnsurer{addr: "127.0.0.1:1"}
	srv := routerServer(t, fe)
	for _, auth := range []string{"", "Bearer wrong", "Bearer " + testToken + "x", testToken, "Basic " + testToken} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/c/abc/x", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&body)
		_ = resp.Body.Close()
		if resp.StatusCode != 401 || body["code"] != "router.unauthorized" {
			t.Errorf("auth %q: status %d body %v", auth, resp.StatusCode, body)
		}
	}
	if fe.gotID.Load() != nil {
		t.Error("Ensure ran for an unauthorized request")
	}
}

func TestRouterProxiesAndStripsAuthorization(t *testing.T) {
	var got *http.Request
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		_, _ = io.WriteString(w, "hello")
	}))
	defer up.Close()
	fe := &fakeEnsurer{addr: hostOf(up)}
	srv := routerServer(t, fe)
	resp := authedGet(t, srv.URL+"/c/abc/a%2Fb/sub?x=1;y=two", map[string]string{
		"X-Forwarded-For": "203.0.113.9", "X-Forwarded-Prefix": "/containers/app", "X-Forwarded-Proto": "https",
		"X-Forwarded-Host": "gw.example",
	})
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(b) != "hello" {
		t.Fatalf("status %d body %q", resp.StatusCode, b)
	}
	if got.Header.Get("Authorization") != "" {
		t.Error("Authorization reached the container")
	}
	if got.URL.EscapedPath() != "/a%2Fb/sub" || got.URL.RawQuery != "x=1;y=two" {
		t.Errorf("target %s ? %s", got.URL.EscapedPath(), got.URL.RawQuery)
	}
	if got.Header.Get("X-Forwarded-For") != "203.0.113.9" || got.Header.Get("X-Forwarded-Prefix") != "/containers/app" ||
		got.Header.Get("X-Forwarded-Proto") != "https" || got.Header.Get("X-Forwarded-Host") != "gw.example" {
		t.Errorf("forwarded headers changed: %v", got.Header)
	}
	if fe.gotID.Load() != "abc" {
		t.Errorf("id %v", fe.gotID.Load())
	}
	waitFor(t, func() bool { return fe.released.Load() == 1 }, "release")
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !cond() {
		t.Errorf("timed out waiting for %s", what)
	}
}

func TestRouterForwardsExactRemainder(t *testing.T) {
	var uri string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uri = r.RequestURI
	}))
	defer up.Close()
	srv := routerServer(t, &fakeEnsurer{addr: hostOf(up)})
	for _, rest := range []string{"//foo/bar", "/a%2Fb", "/x?a=1;b=2", "/", "/p%20q?q=%zz"} {
		authedGet(t, srv.URL+"/c/abc"+rest, nil)
		if uri != rest {
			t.Errorf("container saw %q, want %q", uri, rest)
		}
	}
	conn, err := net.Dial("tcp", hostOf(srv))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "GET /c/abc/bad%zz HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer "+testToken+"\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil || resp.StatusCode != 400 {
		t.Errorf("bad escape: %v %v", resp, err)
	}
}

func TestRouterNeverHealthyGives503StartTimeout(t *testing.T) {
	fe := &fakeEnsurer{err: ErrStartTimeout, block: make(chan struct{})}
	srv := routerServer(t, fe)
	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "GET /c/abc/ HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer "+testToken+"\r\n\r\n")
	_ = conn.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
	if n, _ := conn.Read(make([]byte, 1)); n != 0 {
		t.Fatal("bytes arrived before the container answered")
	}
	close(fe.block)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	var body map[string]string
	if err := json.Unmarshal(b, &body); err != nil {
		t.Fatalf("body %q: %v", b, err)
	}
	if resp.StatusCode != 503 || body["code"] != "container.unavailable" || body["reason"] != "start_timeout" {
		t.Fatalf("status %d body %s", resp.StatusCode, b)
	}
	fe.block = nil
	for _, c := range []struct {
		err    error
		status int
		reason string
	}{
		{ErrNotFound, 404, ""},
		{ErrUnavailable{Reason: "force_stopped"}, 503, "force_stopped"},
		{ErrUnavailable{Reason: "docker_not_usable"}, 503, "docker_not_usable"},
	} {
		fe.err = c.err
		r := authedGet(t, srv.URL+"/c/abc/", nil)
		var m map[string]string
		_ = json.NewDecoder(r.Body).Decode(&m)
		if r.StatusCode != c.status || m["reason"] != c.reason {
			t.Errorf("%v: status %d body %v", c.err, r.StatusCode, m)
		}
	}
}

func TestRouterUpstreamUnreachable(t *testing.T) {
	up := httptest.NewServer(http.NotFoundHandler())
	addr := hostOf(up)
	up.Close()
	srv := routerServer(t, &fakeEnsurer{addr: addr})
	resp := authedGet(t, srv.URL+"/c/abc/", nil)
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 503 || !strings.Contains(string(b), `"reason":"upstream_unreachable"`) || strings.Contains(string(b), addr) {
		t.Fatalf("status %d body %s", resp.StatusCode, b)
	}
}

func TestRouterPassesContainerStatusAndHeaders(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Mcp-Session-Id", "sess-1")
		w.WriteHeader(http.StatusAccepted)
	}))
	defer up.Close()
	srv := routerServer(t, &fakeEnsurer{addr: hostOf(up)})
	resp := authedGet(t, srv.URL+"/c/abc/mcp", nil)
	if resp.StatusCode != 202 || resp.Header.Get("Mcp-Session-Id") != "sess-1" {
		t.Fatalf("status %d headers %v", resp.StatusCode, resp.Header)
	}
}

func TestRouterSSEQuietStreamStaysOpen(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "data: two\n\n")
	}))
	defer up.Close()
	srv := routerServer(t, &fakeEnsurer{addr: hostOf(up)})
	resp := authedGet(t, srv.URL+"/c/abc/events", nil)
	buf := make([]byte, 64)
	n, err := resp.Body.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "one") {
		t.Fatalf("first event: %q %v", buf[:n], err)
	}
	// Silent for longer than a (shortened) gateway-side idle threshold.
	time.Sleep(400 * time.Millisecond)
	close(release)
	rest, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(rest), "two") {
		t.Fatalf("stream cut: %q", rest)
	}
}

func TestRouterWebSocketEcho(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			typ, b, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if c.Write(r.Context(), typ, b) != nil {
				return
			}
		}
	}))
	defer up.Close()
	fe := &fakeEnsurer{addr: hostOf(up)}
	srv := routerServer(t, fe)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/c/abc/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + testToken}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Write(ctx, websocket.MessageText, []byte("ping")); err != nil {
		t.Fatal(err)
	}
	_, b, err := c.Read(ctx)
	if err != nil || string(b) != "ping" {
		t.Fatalf("echo %q %v", b, err)
	}
	if fe.opened.Load() != 1 || fe.openRel.Load() != 0 || fe.released.Load() != 0 {
		t.Errorf("while open: opened %d openRel %d released %d", fe.opened.Load(), fe.openRel.Load(), fe.released.Load())
	}
	_ = c.Close(websocket.StatusNormalClosure, "")
	waitFor(t, func() bool { return fe.openRel.Load() == 1 && fe.released.Load() == 1 }, "pin release")
}

func TestRouterTokenRotationClosesUpgradedConnections(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		_, _, _ = c.Read(r.Context())
	}))
	defer up.Close()
	srv, rt := routerRuntime(t, &fakeEnsurer{addr: hostOf(up)})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/c/abc/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + testToken}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	rt.Apply(Document{RouterToken: "rotated"})
	if _, _, err := c.Read(ctx); err == nil {
		t.Fatal("read succeeded; the connection should have been closed")
	} else if ctx.Err() != nil {
		t.Fatal("connection stayed open after the token rotated")
	}
}

// TestRouterMarksItsOwnAnswers: every answer the router writes itself carries
// RouterErrorHeader; a container's own answer never does.
func TestRouterMarksItsOwnAnswers(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer up.Close()
	fe := &fakeEnsurer{addr: hostOf(up)}
	srv := routerServer(t, fe)

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/c/abc/x", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 401 || resp.Header.Get(RouterErrorHeader) != "1" {
		t.Fatalf("unauthorized: %d %v", resp.StatusCode, resp.Header)
	}
	if r := authedGet(t, srv.URL+"/c/abc/x", nil); r.StatusCode != 503 || r.Header.Get(RouterErrorHeader) != "" {
		t.Fatalf("container 503: %d %v", r.StatusCode, r.Header)
	}
	fe.err = ErrNotFound
	if r := authedGet(t, srv.URL+"/c/abc/x", nil); r.StatusCode != 404 || r.Header.Get(RouterErrorHeader) != "1" {
		t.Fatalf("not found: %d %v", r.StatusCode, r.Header)
	}
	fe.err = ErrStartTimeout
	if r := authedGet(t, srv.URL+"/c/abc/x", nil); r.StatusCode != 503 || r.Header.Get(RouterErrorHeader) != "1" {
		t.Fatalf("start timeout: %d %v", r.StatusCode, r.Header)
	}
	up.Close()
	fe.err = nil
	if r := authedGet(t, srv.URL+"/c/abc/x", nil); r.StatusCode != 503 || r.Header.Get(RouterErrorHeader) != "1" {
		t.Fatalf("upstream unreachable: %d %v", r.StatusCode, r.Header)
	}
}

// TestRouterStripsContainerOPHeaders: a container cannot forge the marker or
// any other X-OP-* response header.
func TestRouterStripsContainerOPHeaders(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-OP-Router-Error", "1")
		w.Header()["x-op-lower"] = []string{"y"}
		w.Header().Set("X-Op-Served-Instance", "forged")
		w.Header().Set("X-App", "kept")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer up.Close()
	srv := routerServer(t, &fakeEnsurer{addr: hostOf(up)})
	resp := authedGet(t, srv.URL+"/c/abc/x", nil)
	if resp.StatusCode != 404 || resp.Header.Get("X-App") != "kept" {
		t.Fatalf("status %d headers %v", resp.StatusCode, resp.Header)
	}
	for name := range resp.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-op-") {
			t.Fatalf("%s reached the gateway", name)
		}
	}
}
