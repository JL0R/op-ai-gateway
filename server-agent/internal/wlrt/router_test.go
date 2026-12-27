// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

	wtype    string // WorkloadType answer
	shared   bool   // an mcp container that is not per_user
	openedID atomic.Value
	instErr  error // EnsureInstance error
	instMu   sync.Mutex
	instKeys []string
	instEnvs []map[string]string // one per EnsureInstance call (nil = no header)
	instArea [][]InstanceArea    // one per EnsureInstance call

	transport string // Route's RouteInfo.Transport (the container's transport: stdio, http)

	roundTrip http.RoundTripper // what the Transport method returns (the round tripper to the instances); nil = http.DefaultTransport

	stopErr  error  // StopInstance error
	lastText string // InstanceLastStderr answer
	lastErr  error
	maskErr  error // AddInstanceMask error
	// areaStates and areaStatesErr answer InstanceAreaStates.
	areaStates    []AreaSyncState
	areaStatesErr error
	stopMu        sync.Mutex
	stopKeys      []string
}

func (f *fakeEnsurer) StopInstance(_ context.Context, id, key string) error {
	f.stopMu.Lock()
	f.stopKeys = append(f.stopKeys, id+"/"+key)
	f.stopMu.Unlock()
	return f.stopErr
}

func (f *fakeEnsurer) InstanceLastStderr(context.Context, string, string) (StderrTail, error) {
	return StderrTail{Text: f.lastText}, f.lastErr
}

func (f *fakeEnsurer) AddInstanceMask(context.Context, string, string, []MaskValue) (int, error) {
	return 0, f.maskErr
}

func (f *fakeEnsurer) InstanceAreaStates(context.Context, string, string) ([]AreaSyncState, error) {
	return f.areaStates, f.areaStatesErr
}

func (f *fakeEnsurer) OpenStdio(context.Context, string) (*stdioRelay, error) {
	return nil, ErrUnavailable{Reason: ReasonUpstreamUnreachable}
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

func (f *fakeEnsurer) Route(string) RouteInfo {
	if f.wtype == WorkloadTypeAgent {
		return RouteInfo{WorkloadType: f.wtype, Transport: TransportStdio, PerUser: true}
	}
	return RouteInfo{WorkloadType: f.wtype, Transport: f.transport, PerUser: f.wtype == "mcp" && !f.shared}
}

func (f *fakeEnsurer) EnsureInstance(_ context.Context, id, key string, env map[string]string, areas []InstanceArea) (string, func(), error) {
	f.gotID.Store(id)
	f.instMu.Lock()
	f.instKeys = append(f.instKeys, key)
	f.instEnvs = append(f.instEnvs, env)
	f.instArea = append(f.instArea, areas)
	f.instMu.Unlock()
	if f.instErr != nil {
		return "", noop, f.instErr
	}
	return f.addr, func() { f.released.Add(1) }, nil
}

func (f *fakeEnsurer) Transport() http.RoundTripper {
	if f.roundTrip != nil {
		return f.roundTrip
	}
	return http.DefaultTransport
}

func (f *fakeEnsurer) Open(id string) func() {
	f.openedID.Store(id)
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
	if r := authedGet(t, srv.URL+"/c/abc/x", nil); r.StatusCode != 404 || r.Header.Get(RouterErrorHeader) != "1" ||
		r.Header.Get("Content-Type") != "application/json" {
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
		w.Header().Set(HeaderBootID, "forged")
		w.Header().Set("X-App", "kept")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer up.Close()
	srv := routerServer(t, &fakeEnsurer{addr: hostOf(up)})
	resp := authedGet(t, srv.URL+"/c/abc/x", nil)
	if resp.StatusCode != 404 || resp.Header.Get("X-App") != "kept" {
		t.Fatalf("status %d headers %v", resp.StatusCode, resp.Header)
	}
	// The router's own boot id is the only X-OP-* header, and a container's
	// forged value never joins it.
	if got := resp.Header.Values(HeaderBootID); len(got) != 1 || got[0] != BootID() {
		t.Fatalf("%s = %v, want exactly the router's %q", HeaderBootID, got, BootID())
	}
	for name := range resp.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-op-") && !strings.EqualFold(name, HeaderBootID) {
			t.Fatalf("%s reached the gateway", name)
		}
	}
}

const testInstanceKey = "0123456789abcdef01234567"

// recordingUpstream answers 200 and keeps the last request it saw.
type recordingUpstream struct {
	*httptest.Server
	mu  sync.Mutex
	got *http.Request
}

func newRecordingUpstream(t *testing.T) *recordingUpstream {
	t.Helper()
	u := &recordingUpstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.got = r.Clone(context.Background())
		u.mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *recordingUpstream) last() *http.Request {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.got
}

func TestRouterMovesMcpAuthorizationOnlyForMcp(t *testing.T) {
	for _, tc := range []struct{ wtype, wantAuth string }{
		{"mcp", "Bearer per-server-jwt"},
		{"generic", ""},
		{"", ""},
	} {
		t.Run("type "+tc.wtype, func(t *testing.T) {
			up := newRecordingUpstream(t)
			fe := &fakeEnsurer{addr: hostOf(up.Server), wtype: tc.wtype}
			srv := routerServer(t, fe)
			resp := authedGet(t, srv.URL+"/c/abc/mcp", map[string]string{HeaderMCPAuthorization: "Bearer per-server-jwt"})
			if resp.StatusCode != 200 {
				t.Fatalf("status %d", resp.StatusCode)
			}
			got := up.last()
			if a := got.Header.Get("Authorization"); a != tc.wantAuth {
				t.Errorf("upstream Authorization = %q, want %q", a, tc.wantAuth)
			}
			if got.Header.Get(HeaderMCPAuthorization) != "" {
				t.Error("X-OP-MCP-Authorization reached the container")
			}
			if strings.Contains(got.Header.Get("Authorization"), testToken) {
				t.Error("the router token reached the container")
			}
		})
	}
}

func TestRouterMcpWithoutJwtForwardsNoAuthorization(t *testing.T) {
	up := newRecordingUpstream(t)
	srv := routerServer(t, &fakeEnsurer{addr: hostOf(up.Server), wtype: "mcp"})
	authedGet(t, srv.URL+"/c/abc/mcp", nil)
	if a := up.last().Header.Get("Authorization"); a != "" {
		t.Errorf("upstream Authorization = %q, want none (the router token must not leak)", a)
	}
}

func encodeEnv(t *testing.T, env map[string]string) string {
	t.Helper()
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func TestRouterPerUserInstancePath(t *testing.T) {
	up := newRecordingUpstream(t)
	fe := &fakeEnsurer{addr: hostOf(up.Server), wtype: "mcp"}
	srv := routerServer(t, fe)
	resp := authedGet(t, srv.URL+"/c/abc/u/"+testInstanceKey+"/mcp?x=1", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if got := up.last(); got.URL.Path != "/mcp" || got.URL.RawQuery != "x=1" {
		t.Errorf("upstream target %s ? %s", got.URL.Path, got.URL.RawQuery)
	}
	if fe.gotID.Load() != "abc" || len(fe.instKeys) != 1 || fe.instKeys[0] != testInstanceKey {
		t.Errorf("id %v keys %v", fe.gotID.Load(), fe.instKeys)
	}
	// No key part and a bare key both address the instance root.
	authedGet(t, srv.URL+"/c/abc/u/"+testInstanceKey, nil)
	if up.last().URL.Path != "/" {
		t.Errorf("bare key path %q", up.last().URL.Path)
	}

	for _, bad := range []string{"short", "0123456789ABCDEF01234567", "0123456789abcdef0123456x", testInstanceKey + "0", ""} {
		resp := authedGet(t, srv.URL+"/c/abc/u/"+bad+"/mcp", nil)
		var body map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&body)
		if resp.StatusCode != 404 || body["code"] != "container.not_found" {
			t.Errorf("key %q: status %d body %v", bad, resp.StatusCode, body)
		}
	}
	if len(fe.instKeys) != 2 {
		t.Errorf("EnsureInstance ran for a bad key: %v", fe.instKeys)
	}
}

func TestRouterUPathOfNonMcpContainerIsAnOrdinaryPath(t *testing.T) {
	up := newRecordingUpstream(t)
	fe := &fakeEnsurer{addr: hostOf(up.Server), wtype: "generic"}
	srv := routerServer(t, fe)
	authedGet(t, srv.URL+"/c/abc/u/whatever/x", nil)
	if up.last().URL.Path != "/u/whatever/x" || len(fe.instKeys) != 0 {
		t.Errorf("path %q, instance calls %v", up.last().URL.Path, fe.instKeys)
	}
}

func TestRouterInstanceEnvRequired(t *testing.T) {
	up := newRecordingUpstream(t)
	fe := &fakeEnsurer{addr: hostOf(up.Server), wtype: "mcp", instErr: ErrInstanceEnvRequired}
	srv := routerServer(t, fe)
	resp := authedGet(t, srv.URL+"/c/abc/u/"+testInstanceKey+"/mcp", nil)
	var body map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if resp.StatusCode != 409 || body["code"] != "instance_env_required" || resp.Header.Get(RouterErrorHeader) != "1" {
		t.Fatalf("status %d body %v header %q", resp.StatusCode, body, resp.Header.Get(RouterErrorHeader))
	}
	if up.last() != nil {
		t.Error("the request reached the container")
	}

	// With the header the instance is created: the router hands the decoded
	// environment to EnsureInstance and never forwards or logs the header.
	const secret = "hunter2-very-secret"
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	fe.instErr = nil
	hdr := encodeEnv(t, map[string]string{"OP_USER_ID": "u1", "API_KEY": secret})
	resp = authedGet(t, srv.URL+"/c/abc/u/"+testInstanceKey+"/mcp", map[string]string{HeaderInstanceEnv: hdr})
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	got := up.last()
	for name, vs := range got.Header {
		for _, v := range vs {
			if strings.Contains(v, secret) || strings.Contains(v, hdr) {
				t.Errorf("header %s forwarded the environment", name)
			}
		}
	}
	if got.Header.Get(HeaderInstanceEnv) != "" {
		t.Error("X-OP-Instance-Env reached the container")
	}
	if env := fe.instEnvs[len(fe.instEnvs)-1]; env["API_KEY"] != secret || env["OP_USER_ID"] != "u1" {
		t.Errorf("environment handed on: %v", env)
	}
	if strings.Contains(logs.String(), secret) || strings.Contains(logs.String(), hdr) {
		t.Errorf("the environment was logged: %s", logs.String())
	}
}

func TestRouterRejectsMalformedInstanceEnv(t *testing.T) {
	// The runtime finds the instance missing, so the header is needed.
	fe := &fakeEnsurer{addr: "127.0.0.1:1", wtype: "mcp", instErr: ErrInstanceEnvRequired}
	srv := routerServer(t, fe)
	for name, hdr := range map[string]string{
		"NUL in value":     encodeEnv(t, map[string]string{"A": "a\x00b"}),
		"control in value": encodeEnv(t, map[string]string{"A": "a\x1bb"}),
		"not base64":       "%%%",
		"not json":         base64.StdEncoding.EncodeToString([]byte("nope")),
		"not strings":      base64.StdEncoding.EncodeToString([]byte(`{"A":1}`)),
		"bad name":         encodeEnv(t, map[string]string{"A=B": "x"}),
		"empty name":       encodeEnv(t, map[string]string{"": "x"}),
		"digit start":      encodeEnv(t, map[string]string{"1A": "x"}),
	} {
		resp := authedGet(t, srv.URL+"/c/abc/u/"+testInstanceKey+"/mcp", map[string]string{HeaderInstanceEnv: hdr})
		if resp.StatusCode != 400 {
			t.Errorf("%s: status %d", name, resp.StatusCode)
		}
	}
	// An existing instance ignores the header, malformed or not.
	fe.instErr = nil
	up := newRecordingUpstream(t)
	fe.addr = hostOf(up.Server)
	resp := authedGet(t, srv.URL+"/c/abc/u/"+testInstanceKey+"/mcp", map[string]string{HeaderInstanceEnv: "%%%"})
	if resp.StatusCode != 200 {
		t.Errorf("existing instance with a malformed header: status %d", resp.StatusCode)
	}
	// Tab, newline and carriage return stay legal in a value.
	if _, ok := parseInstanceEnv(encodeEnv(t, map[string]string{"KEY": "-----BEGIN-----\r\n\tx\n"})); !ok {
		t.Error("a multi-line value was refused")
	}
}

func TestRouterUPathOfSharedMcpContainerIsAnOrdinaryPath(t *testing.T) {
	up := newRecordingUpstream(t)
	fe := &fakeEnsurer{addr: hostOf(up.Server), wtype: "mcp", shared: true}
	srv := routerServer(t, fe)
	authedGet(t, srv.URL+"/c/abc/u/"+testInstanceKey+"/x", nil)
	if up.last().URL.Path != "/u/"+testInstanceKey+"/x" || len(fe.instKeys) != 0 {
		t.Errorf("path %q, instance calls %v", up.last().URL.Path, fe.instKeys)
	}
}

func TestRouterStripsInstanceEnvHeaderOnEveryRequest(t *testing.T) {
	for _, wtype := range []string{"generic", "mcp"} {
		up := newRecordingUpstream(t)
		fe := &fakeEnsurer{addr: hostOf(up.Server), wtype: wtype}
		srv := routerServer(t, fe)
		hdr := encodeEnv(t, map[string]string{"API_KEY": "plain-secret"})
		authedGet(t, srv.URL+"/c/abc/mcp", map[string]string{HeaderInstanceEnv: hdr})
		if got := up.last().Header.Get(HeaderInstanceEnv); got != "" {
			t.Errorf("%s: X-OP-Instance-Env reached the container on a non-instance request", wtype)
		}
		if len(fe.instKeys) != 0 {
			t.Errorf("%s: a non-instance request created an instance", wtype)
		}
	}
}

func TestRouterUpgradeOnInstancePathPinsTheInstance(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		_, _, _ = c.Read(r.Context())
	}))
	defer up.Close()
	fe := &fakeEnsurer{addr: hostOf(up), wtype: "mcp"}
	srv := routerServer(t, fe)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/c/abc/u/"+testInstanceKey+"/stdio", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + testToken}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if fe.opened.Load() != 1 || fe.openedID.Load() != InstanceID("abc", testInstanceKey) {
		t.Errorf("opened %d id %v, want the instance id", fe.opened.Load(), fe.openedID.Load())
	}
	_ = c.Close(websocket.StatusNormalClosure, "")
	waitFor(t, func() bool { return fe.openRel.Load() == 1 }, "pin release")
}

func TestRouterInstanceLimitAnswers503(t *testing.T) {
	fe := &fakeEnsurer{addr: "127.0.0.1:1", wtype: "mcp", instErr: ErrUnavailable{Reason: ReasonInstanceLimit}}
	srv := routerServer(t, fe)
	resp := authedGet(t, srv.URL+"/c/abc/u/"+testInstanceKey+"/mcp", nil)
	var body map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if resp.StatusCode != 503 || body["code"] != "container.unavailable" || body["reason"] != "instance_limit" {
		t.Errorf("status %d body %v", resp.StatusCode, body)
	}
}

func TestParseInstanceEnvBounds(t *testing.T) {
	big := base64.StdEncoding.EncodeToString([]byte(`{"A":"` + strings.Repeat("x", maxInstanceEnvBytes) + `"}`))
	if _, ok := parseInstanceEnv(big); ok {
		t.Error("an environment over the cap was accepted")
	}
	if env, ok := parseInstanceEnv(""); !ok || env != nil {
		t.Errorf("absent header = %v, %v; want nil, true", env, ok)
	}
	if env, ok := parseInstanceEnv(base64.StdEncoding.EncodeToString([]byte("{}"))); !ok || env == nil || len(env) != 0 {
		t.Errorf("empty object = %v, %v; want empty non-nil, true", env, ok)
	}
	if env, ok := parseInstanceEnv(base64.StdEncoding.EncodeToString([]byte("null"))); !ok || env == nil {
		t.Errorf("null = %v, %v; want empty non-nil, true (a header was sent)", env, ok)
	}
}

func authedDelete(t *testing.T, url, token string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodDelete, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestRouterDeleteInstanceStopsAndRemoves(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(agentSpec("ag", 0)))
	host := stdioRouter(t, h)
	key := ikey(1)
	env := map[string]string{HeaderInstanceEnv: encodeEnv(t, map[string]string{"OP_SESSION_ID": "s1"})}
	c := mustRelay(t, host, "/c/ag/u/"+key+"/stdio", env)
	c.roundTrip(t, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`)

	resp := authedDelete(t, "http://"+host+"/c/ag/u/"+key, testToken)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
	c.ended(t)
	if h.has(InstanceID("ag", key)) {
		t.Fatal("instance still present after the 204")
	}
	if len(fd.callsWith("stop ")) == 0 || len(fd.callsWith("remove ")) == 0 {
		t.Fatalf("docker calls: %v", fd.allCalls())
	}

	resp = authedDelete(t, "http://"+host+"/c/ag/u/"+key, testToken)
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusNotFound || resp.Header.Get(RouterErrorHeader) == "" ||
		!strings.Contains(string(body), "instance_not_found") {
		t.Fatalf("second delete: %d %s", resp.StatusCode, body)
	}
}

func TestRouterDeleteInstanceNeedsRouterToken(t *testing.T) {
	fe := &fakeEnsurer{wtype: WorkloadTypeAgent}
	srv := routerServer(t, fe)
	for _, tok := range []string{"", "wrong"} {
		resp := authedDelete(t, srv.URL+"/c/ag/u/"+ikey(1), tok)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("token %q: %d", tok, resp.StatusCode)
		}
	}
	if len(fe.stopKeys) != 0 {
		t.Fatalf("an unauthorized delete reached the runtime: %v", fe.stopKeys)
	}
}

func TestRouterInstancePathOtherMethodsAre405(t *testing.T) {
	fe := &fakeEnsurer{wtype: WorkloadTypeAgent}
	srv := routerServer(t, fe)
	resp := authedGet(t, srv.URL+"/c/ag/u/"+ikey(1), nil)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d", resp.StatusCode)
	}
	if len(fe.stopKeys) != 0 {
		t.Fatalf("GET stopped an instance: %v", fe.stopKeys)
	}
	fe.stopErr = ErrNotFound
	resp = authedDelete(t, srv.URL+"/c/ag/u/"+ikey(1), testToken)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown instance: %d", resp.StatusCode)
	}
	resp = authedDelete(t, srv.URL+"/c/ag/u/not-a-key", testToken)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bad key: %d", resp.StatusCode)
	}
}
