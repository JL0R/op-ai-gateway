// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const (
	containerProxyRouterToken = "router-secret-value"
	containerProxySlug        = "app-one"
	containerProxyID          = "ctr_1"
)

// fakeContainerPortal is the portal side of the container proxy: the module
// switch, the grant (by token id) and the route.
type fakeContainerPortal struct {
	portal.API
	mu        sync.Mutex
	moduleOff bool
	granted   map[string]bool
	route     portal.ContainerRouterTarget
	routeErr  error
	container routing.WorkloadContainer
}

// edit changes the fake under its lock.
func (f *fakeContainerPortal) edit(change func(*fakeContainerPortal)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func (f *fakeContainerPortal) RequireWorkloadModule(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.moduleOff {
		return portal.ErrWorkloadModuleDisabled
	}
	return nil
}

func (f *fakeContainerPortal) ContainerAccess(_ context.Context, principal auth.Token, slug string) (routing.WorkloadContainer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if slug != containerProxySlug || !f.granted[principal.ID] {
		return routing.WorkloadContainer{}, portal.ErrContainerNotFound
	}
	return f.container, nil
}

func (f *fakeContainerPortal) ContainerRoute(context.Context, routing.WorkloadContainer) (portal.ContainerRouterTarget, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.routeErr != nil {
		return portal.ContainerRouterTarget{}, f.routeErr
	}
	return f.route, nil
}

func (f *fakeContainerPortal) CertificateCABundlePEM(context.Context) (string, error) {
	return "", portal.ErrCertificateNotFound
}

// seenRequest is what the fake agent router recorded of one request.
type seenRequest struct {
	header  http.Header
	path    string
	rawPath string
	query   string
	body    string
}

// fakeContainerRouter is the agent's workload router: /c/<id>/<rest>.
type fakeContainerRouter struct {
	srv  *httptest.Server
	mu   sync.Mutex
	seen []seenRequest
	// slowHeaders delays the response headers of /slow.
	slowHeaders time.Duration
	// closed receives once an /sse or /ws request ended on the router side.
	closed chan time.Time
}

func (f *fakeContainerRouter) record(r *http.Request, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, seenRequest{header: r.Header.Clone(), path: r.URL.Path, rawPath: r.URL.RawPath, query: r.URL.RawQuery, body: body})
}

func (f *fakeContainerRouter) last(t *testing.T) seenRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.seen) == 0 {
		t.Fatal("the router saw no request")
	}
	return f.seen[len(f.seen)-1]
}

func (f *fakeContainerRouter) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.seen)
}

func newFakeContainerRouter(t *testing.T, useTLS bool) *fakeContainerRouter {
	t.Helper()
	f := &fakeContainerRouter{closed: make(chan time.Time, 4)}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/c/"+containerProxyID)
		switch {
		case strings.HasPrefix(rest, "/ws"):
			f.record(r, "")
			setOriginScopedHeaders(w.Header())
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			defer func() { f.closed <- time.Now() }()
			defer conn.CloseNow()
			for {
				typ, msg, err := conn.Read(context.Background())
				if err != nil {
					return
				}
				if err := conn.Write(context.Background(), typ, msg); err != nil {
					return
				}
			}
		case strings.HasPrefix(rest, "/sse"):
			f.record(r, "")
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: hello\n\n")
			w.(http.Flusher).Flush()
			if strings.HasPrefix(rest, "/sse-ticks") {
				for range 6 {
					select {
					case <-r.Context().Done():
						f.closed <- time.Now()
						return
					case <-time.After(120 * time.Millisecond):
					}
					_, _ = io.WriteString(w, "data: tick\n\n")
					w.(http.Flusher).Flush()
				}
				_, _ = io.WriteString(w, "data: done\n\n")
				return
			}
			<-r.Context().Done()
			f.closed <- time.Now()
		case strings.HasPrefix(rest, "/slow"):
			f.record(r, "")
			select {
			case <-time.After(f.slowHeaders):
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, "warm")
		case strings.HasPrefix(rest, "/csp"):
			f.record(r, "")
			w.Header().Set("Content-Security-Policy", "default-src 'self'")
			_, _ = io.WriteString(w, "own csp")
		case strings.HasPrefix(rest, "/router/"):
			// The agent router's own answers: marked, in the agent's shape.
			f.record(r, "")
			answers := map[string]struct {
				status int
				body   string
			}{
				"unavailable":  {http.StatusServiceUnavailable, `{"code":"container.unavailable","reason":"start_timeout"}`},
				"gone":         {http.StatusNotFound, `{"code":"container.not_found"}`},
				"unauthorized": {http.StatusUnauthorized, `{"code":"router.unauthorized"}`},
				"bad-reason":   {http.StatusServiceUnavailable, `{"code":"container.unavailable","reason":"<script>"}`},
				"weird":        {http.StatusTeapot, `{"code":"router.something_new"}`},
			}
			a := answers[strings.TrimPrefix(rest, "/router/")]
			w.Header().Set("X-OP-Router-Error", "1")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(a.status)
			_, _ = io.WriteString(w, a.body)
		case strings.HasPrefix(rest, "/own503"):
			// The container's own 503, unmarked: passed through untouched.
			f.record(r, "")
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"code":"container.unavailable","reason":"start_timeout"}`)
		case strings.HasPrefix(rest, "/hostile"):
			f.record(r, "")
			setOriginScopedHeaders(w.Header())
			_, _ = io.WriteString(w, "hostile")
		default:
			body, _ := io.ReadAll(r.Body)
			f.record(r, string(body))
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "ok:"+string(body))
		}
	})
	if useTLS {
		f.srv = httptest.NewTLSServer(h)
	} else {
		f.srv = httptest.NewServer(h)
	}
	t.Cleanup(f.srv.Close)
	return f
}

// setOriginScopedHeaders sets every header a container must not send to the
// gateway origin, plus a gateway-namespace header.
func setOriginScopedHeaders(h http.Header) {
	h.Set("Set-Cookie", "op_ai_gateway_session=forged; Path=/")
	h.Set("Clear-Site-Data", `"*"`)
	h.Set("Strict-Transport-Security", "max-age=63072000")
	h.Set("Service-Worker-Allowed", "/")
	h.Set("X-OP-Served-Instance", "forged")
}

// containerServerTimeout mirrors the main listener's 30 s read and write
// timeouts (cmd/gateway newHTTPServer), scaled below every budget the tests
// wait for, so a test only passes when the proxy lifts them.
const containerServerTimeout = 150 * time.Millisecond

type containerProxyEnv struct {
	tokens   *auth.TokenStore
	srv      *Server
	ts       *httptest.Server
	portal   *fakeContainerPortal
	upstream *fakeContainerRouter
}

// newContainerProxyEnv serves the gateway in front of a fake agent router.
// Tokens: user-secret (gateway:use, granted), svc-secret (service with
// llm:invoke, granted), noscope-secret (no usable scope), stranger-secret
// (gateway:use, not granted).
func newContainerProxyEnv(t *testing.T, useTLS bool) *containerProxyEnv {
	t.Helper()
	upstream := newFakeContainerRouter(t, useTLS)
	tokens := auth.NewTokenStore()
	tokens.AddPlainToken(auth.Token{ID: "tok_user", UserID: "usr_a", Active: true, Scopes: []string{scopeGatewayUse}}, "user-secret")
	tokens.AddPlainToken(auth.Token{ID: "tok_svc", ServiceID: "svc_a", Kind: "service", Active: true, Scopes: []string{scopeLLMInvoke}}, "svc-secret")
	tokens.AddPlainToken(auth.Token{ID: "tok_noscope", UserID: "usr_b", Active: true, Scopes: []string{"admin"}}, "noscope-secret")
	tokens.AddPlainToken(auth.Token{ID: "tok_stranger", UserID: "usr_c", Active: true, Scopes: []string{scopeGatewayUse}}, "stranger-secret")
	port := 8080
	fake := &fakeContainerPortal{
		granted:   map[string]bool{"tok_user": true, "tok_svc": true, "tok_noscope": true},
		container: routing.WorkloadContainer{ID: containerProxyID, Slug: containerProxySlug, ServerID: "srv_wl", Port: &port, StartupTimeoutSeconds: 1},
		route: portal.ContainerRouterTarget{
			BaseURL: upstream.srv.URL, TLS: useTLS, Token: containerProxyRouterToken, IdleTimeout: 30 * time.Second,
		},
	}
	srv := NewTestServer()
	srv.Tokens = tokens
	srv.Portal = fake
	if useTLS {
		fake.route.ServerName = "example.com" // httptest's leaf
		ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstream.srv.Certificate().Raw}))
		srv.containerRouter = newContainerRouterClient(func(context.Context) (string, error) { return ca, nil })
	}
	ts := httptest.NewUnstartedServer(srv)
	ts.Config.ReadTimeout, ts.Config.WriteTimeout = containerServerTimeout, containerServerTimeout
	ts.Start()
	t.Cleanup(ts.Close)
	return &containerProxyEnv{tokens: tokens, srv: srv, ts: ts, portal: fake, upstream: upstream}
}

func (e *containerProxyEnv) do(t *testing.T, method, path, secret string, body io.Reader, mutate func(*http.Request)) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, e.ts.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	if mutate != nil {
		mutate(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// errorOf reads the gateway error body {"error":{"code","reason"}}.
func errorOf(t *testing.T, resp *http.Response) (code, reason string) {
	t.Helper()
	defer resp.Body.Close()
	var body struct {
		Error struct {
			Code   string `json:"code"`
			Reason string `json:"reason"`
		} `json:"error"`
	}
	raw, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("error body %q: %v", raw, err)
	}
	return body.Error.Code, body.Error.Reason
}

func TestContainerProxyAuthMatrix(t *testing.T) {
	env := newContainerProxyEnv(t, false)
	path := "/containers/" + containerProxySlug + "/echo"

	refusals := []struct {
		name     string
		secret   string
		mutate   func(*http.Request)
		path     string
		status   int
		wantCode string
	}{
		{name: "no token", status: http.StatusUnauthorized, wantCode: "auth.invalid_token"},
		{name: "session cookie only", mutate: func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "a-session"})
			r.Header.Set(csrfHeaderName, "1")
		}, status: http.StatusUnauthorized, wantCode: "auth.invalid_token"},
		{name: "unknown token", secret: "nope", status: http.StatusUnauthorized, wantCode: "auth.invalid_token"},
		{name: "token without scope", secret: "noscope-secret", status: http.StatusForbidden, wantCode: "auth.insufficient_scope"},
		{name: "ungranted principal", secret: "stranger-secret", status: http.StatusNotFound, wantCode: "container.not_found"},
		{name: "unknown slug", secret: "user-secret", path: "/containers/other-app/echo", status: http.StatusNotFound, wantCode: "container.not_found"},
		{name: "empty slug", secret: "user-secret", path: "/containers/", status: http.StatusNotFound, wantCode: "container.not_found"},
	}
	for _, tc := range refusals {
		p := path
		if tc.path != "" {
			p = tc.path
		}
		resp := env.do(t, http.MethodGet, p, tc.secret, nil, tc.mutate)
		if resp.StatusCode != tc.status {
			resp.Body.Close()
			t.Fatalf("%s: status = %d, want %d", tc.name, resp.StatusCode, tc.status)
		}
		if code, _ := errorOf(t, resp); code != tc.wantCode {
			t.Fatalf("%s: code = %q, want %q", tc.name, code, tc.wantCode)
		}
	}
	if n := env.upstream.count(); n != 0 {
		t.Fatalf("a refused request reached the router (%d)", n)
	}

	for _, secret := range []string{"user-secret", "svc-secret"} {
		resp := env.do(t, http.MethodGet, path, secret, nil, nil)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "ok:" {
			t.Fatalf("%s: status = %d body %q", secret, resp.StatusCode, body)
		}
	}
	if n := env.upstream.count(); n != 2 {
		t.Fatalf("router hits = %d, want 2", n)
	}

	env.portal.mu.Lock()
	env.portal.moduleOff = true
	env.portal.mu.Unlock()
	resp := env.do(t, http.MethodGet, path, "user-secret", nil, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("module off: status = %d", resp.StatusCode)
	}
	if code, _ := errorOf(t, resp); code != "workload.module_disabled" {
		t.Fatalf("module off: code = %q", code)
	}
}

func TestContainerProxyStripsAndSetsHeaders(t *testing.T) {
	for _, useTLS := range []bool{false, true} {
		name := "plain"
		if useTLS {
			name = "tls"
		}
		t.Run(name, func(t *testing.T) {
			env := newContainerProxyEnv(t, useTLS)
			resp := env.do(t, http.MethodPost, "/containers/"+containerProxySlug+"/a%2Fb/c?x=1;y=2&z", "user-secret", strings.NewReader("payload"), func(r *http.Request) {
				r.Host = "gw.example.test"
				r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "a-session"})
				r.Header.Set("Proxy-Authorization", "Basic abc")
				r.Header.Set("X-OP-Internal-Auth", "internal")
				r.Header.Set("X-Op-Run-As-Token", "other")
				r.Header.Set("x-op-custom", "lower")
				r.Header.Set("X-Forwarded-For", "203.0.113.9")
				r.Header.Set("X-Forwarded-Proto", "https")
				r.Header.Set("X-Forwarded-Prefix", "/spoofed")
				r.Header.Set("Forwarded", "for=198.51.100.1")
				r.Header.Set("X-App-Header", "kept")
			})
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || string(body) != "ok:payload" {
				t.Fatalf("status = %d body %q", resp.StatusCode, body)
			}
			got := env.upstream.last(t)
			if a := got.header.Get("Authorization"); a != "Bearer "+containerProxyRouterToken {
				t.Fatalf("router bearer = %q", a)
			}
			for _, h := range []string{"Cookie", "Proxy-Authorization", "Forwarded"} {
				if v := got.header.Values(h); len(v) != 0 {
					t.Fatalf("%s reached the router: %v", h, v)
				}
			}
			for k := range got.header {
				if strings.HasPrefix(strings.ToLower(k), "x-op-") {
					t.Fatalf("%s reached the router", k)
				}
			}
			want := map[string]string{
				"X-Forwarded-Prefix": "/containers/" + containerProxySlug,
				"X-Forwarded-Host":   "gw.example.test",
				"X-Forwarded-Proto":  "https",
				"X-Forwarded-For":    "203.0.113.9, 127.0.0.1",
				"X-App-Header":       "kept",
			}
			for h, v := range want {
				if g := got.header.Get(h); g != v {
					t.Fatalf("%s = %q, want %q", h, g, v)
				}
			}
			if got.path != "/c/"+containerProxyID+"/a/b/c" || got.rawPath != "/c/"+containerProxyID+"/a%2Fb/c" || got.query != "x=1;y=2&z" {
				t.Fatalf("path %q raw %q query %q", got.path, got.rawPath, got.query)
			}

			// The bare prefix forwards to the container root.
			resp = env.do(t, http.MethodGet, "/containers/"+containerProxySlug, "user-secret", nil, nil)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || env.upstream.last(t).path != "/c/"+containerProxyID+"/" {
				t.Fatalf("bare prefix: status %d path %q", resp.StatusCode, env.upstream.last(t).path)
			}
		})
	}
}

func TestContainerProxyTLSVerifiesTheAgentLeaf(t *testing.T) {
	env := newContainerProxyEnv(t, true)
	env.portal.edit(func(f *fakeContainerPortal) { f.route.ServerName = "other.example.test" })
	resp := env.do(t, http.MethodGet, "/containers/"+containerProxySlug+"/echo", "user-secret", nil, nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if code, reason := errorOf(t, resp); code != "container.unavailable" || reason != "agent_offline" {
		t.Fatalf("code %q reason %q", code, reason)
	}
	if env.upstream.count() != 0 {
		t.Fatal("a request crossed an unverified TLS connection")
	}
}

func TestContainerProxyResponseHardening(t *testing.T) {
	env := newContainerProxyEnv(t, false)
	resp := env.do(t, http.MethodGet, "/containers/"+containerProxySlug+"/echo", "user-secret", nil, nil)
	resp.Body.Close()
	if resp.Header.Get("Content-Security-Policy") != "sandbox" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("headers = %v", resp.Header)
	}
	resp = env.do(t, http.MethodGet, "/containers/"+containerProxySlug+"/csp", "user-secret", nil, nil)
	resp.Body.Close()
	if resp.Header.Values("Content-Security-Policy")[0] != "default-src 'self'" || len(resp.Header.Values("Content-Security-Policy")) != 1 ||
		resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("own csp headers = %v", resp.Header)
	}
	resp = env.do(t, http.MethodGet, "/containers/"+containerProxySlug+"/hostile", "user-secret", nil, nil)
	resp.Body.Close()
	assertNoOriginScopedHeaders(t, resp.Header)
}

// assertNoOriginScopedHeaders fails when a container's origin-scoped or
// X-OP-* header reached the caller.
func assertNoOriginScopedHeaders(t *testing.T, h http.Header) {
	t.Helper()
	for _, name := range []string{"Set-Cookie", "Clear-Site-Data", "Strict-Transport-Security", "Service-Worker-Allowed"} {
		if v := h.Values(name); len(v) != 0 {
			t.Fatalf("%s reached the caller: %v", name, v)
		}
	}
	for name := range h {
		if strings.HasPrefix(strings.ToLower(name), "x-op-") {
			t.Fatalf("%s reached the caller", name)
		}
	}
}

func TestContainerProxyUnavailableReasons(t *testing.T) {
	env := newContainerProxyEnv(t, false)
	path := "/containers/" + containerProxySlug + "/echo"
	for _, reason := range []string{"no_port", "agent_offline", "docker_not_usable", "force_stopped", "not_permitted"} {
		env.portal.mu.Lock()
		env.portal.routeErr = &portal.ContainerUnavailableError{Reason: reason}
		env.portal.mu.Unlock()
		resp := env.do(t, http.MethodGet, path, "user-secret", nil, nil)
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("%s: status = %d", reason, resp.StatusCode)
		}
		if code, got := errorOf(t, resp); code != "container.unavailable" || got != reason {
			t.Fatalf("%s: code %q reason %q", reason, code, got)
		}
	}
	env.portal.mu.Lock()
	env.portal.routeErr = errors.New("sqlite: database is locked")
	env.portal.mu.Unlock()
	resp := env.do(t, http.MethodGet, path, "user-secret", nil, nil)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError || strings.Contains(string(raw), "locked") {
		t.Fatalf("store error: %d %s", resp.StatusCode, raw)
	}
	if env.upstream.count() != 0 {
		t.Fatal("a refused request reached the router")
	}
	env.portal.mu.Lock()
	env.portal.routeErr = nil
	env.portal.mu.Unlock()

	// The agent router's own (marked) answers are rewrapped into the gateway
	// error format; the marker never reaches the caller.
	logs := captureContainerLogs(t)
	for _, tc := range []struct {
		path, code, reason string
		status             int
	}{
		{"unavailable", "container.unavailable", "start_timeout", http.StatusServiceUnavailable},
		{"gone", "container.not_found", "", http.StatusNotFound},
		{"unauthorized", "container.unavailable", "agent_offline", http.StatusServiceUnavailable},
		{"bad-reason", "container.unavailable", "", http.StatusServiceUnavailable},
		{"weird", "container.router_error", "", http.StatusBadGateway},
	} {
		resp := env.do(t, http.MethodGet, "/containers/"+containerProxySlug+"/router/"+tc.path, "user-secret", nil, nil)
		if resp.StatusCode != tc.status || resp.Header.Get("X-OP-Router-Error") != "" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			resp.Body.Close()
			t.Fatalf("%s: status %d headers %v", tc.path, resp.StatusCode, resp.Header)
		}
		if code, reason := errorOf(t, resp); code != tc.code || reason != tc.reason {
			t.Fatalf("%s: code %q reason %q", tc.path, code, reason)
		}
	}
	if !strings.Contains(logs.String(), `"server_id":"srv_wl"`) || !strings.Contains(logs.String(), "refused the gateway's router token") {
		t.Fatalf("no token mismatch warning: %s", logs.String())
	}
	// The container's own answers, unmarked, pass through untouched.
	resp = env.do(t, http.MethodGet, "/containers/"+containerProxySlug+"/own503", "user-secret", nil, nil)
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || string(raw) != `{"code":"container.unavailable","reason":"start_timeout"}` || resp.Header.Get("Retry-After") != "5" {
		t.Fatalf("container 503: %d %s %v", resp.StatusCode, raw, resp.Header)
	}

	// A router that does not answer at all is agent_offline.
	env.upstream.srv.Close()
	resp = env.do(t, http.MethodGet, path, "user-secret", nil, nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unreachable: status = %d", resp.StatusCode)
	}
	if code, reason := errorOf(t, resp); code != "container.unavailable" || reason != "agent_offline" {
		t.Fatalf("unreachable: code %q reason %q", code, reason)
	}
}

// readSSELine reads one non-empty line of an event stream, or the read error.
func readSSELine(r *bufio.Reader) (string, error) {
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return line, err
		}
		if line = strings.TrimSpace(line); line != "" {
			return line, nil
		}
	}
}

func TestContainerProxyQuietSSEOutlivesStreamWatchdog(t *testing.T) {
	env := newContainerProxyEnv(t, false)
	env.portal.edit(func(f *fakeContainerPortal) { f.route.IdleTimeout = 400 * time.Millisecond })

	resp := env.do(t, http.MethodGet, "/containers/"+containerProxySlug+"/sse", "user-secret", nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status = %d %v", resp.StatusCode, resp.Header)
	}
	reader := bufio.NewReader(resp.Body)
	if line, err := readSSELine(reader); err != nil || line != "data: hello" {
		t.Fatalf("first event %q %v", line, err)
	}
	quietSince := time.Now()
	ended := make(chan time.Time, 1)
	go func() {
		_, _ = readSSELine(reader)
		ended <- time.Now()
	}()
	select {
	case at := <-ended:
		t.Fatalf("the stream ended after %v of silence, before the container idle timeout", at.Sub(quietSince))
	case <-time.After(250 * time.Millisecond): // five model watchdogs
	}
	select {
	case at := <-ended:
		if d := at.Sub(quietSince); d < 350*time.Millisecond {
			t.Fatalf("ended after %v, want the 400 ms idle timeout", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the container idle timeout never closed the silent stream")
	}
	select {
	case <-env.upstream.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the router side was not released")
	}

	// Bytes reset the idle timer: a stream that ticks every 120 ms runs far
	// past one idle period and ends on its own.
	env.portal.edit(func(f *fakeContainerPortal) { f.route.IdleTimeout = 300 * time.Millisecond })
	resp2 := env.do(t, http.MethodGet, "/containers/"+containerProxySlug+"/sse-ticks", "user-secret", nil, nil)
	defer resp2.Body.Close()
	all, err := io.ReadAll(resp2.Body)
	if err != nil || !strings.Contains(string(all), "data: done") || strings.Count(string(all), "data: tick") != 6 {
		t.Fatalf("ticking stream = %q %v", all, err)
	}
}

func TestContainerProxySlowColdStartHeaders(t *testing.T) {
	env := newContainerProxyEnv(t, false)
	env.portal.edit(func(f *fakeContainerPortal) { f.route.IdleTimeout = 100 * time.Millisecond }) // must not apply before the headers
	// startup_timeout_seconds 3 -> 3 x 100 ms + a 300 ms grace (startup + 600 s, scaled).
	env.portal.edit(func(f *fakeContainerPortal) { f.container.StartupTimeoutSeconds = 3 })
	env.srv.containerHeaderTimeout = func(startupSeconds int) time.Duration {
		return time.Duration(startupSeconds)*100*time.Millisecond + 300*time.Millisecond
	}
	env.upstream.slowHeaders = 350 * time.Millisecond
	resp := env.do(t, http.MethodGet, "/containers/"+containerProxySlug+"/slow", "user-secret", nil, nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "warm" {
		t.Fatalf("slow cold start: %d %q", resp.StatusCode, body)
	}

	env.upstream.slowHeaders = 3 * time.Second
	start := time.Now()
	resp = env.do(t, http.MethodGet, "/containers/"+containerProxySlug+"/slow", "user-secret", nil, nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("past the header budget: status = %d", resp.StatusCode)
	}
	if code, reason := errorOf(t, resp); code != "container.unavailable" || reason != "start_timeout" {
		t.Fatalf("code %q reason %q", code, reason)
	}
	if d := time.Since(start); d < 550*time.Millisecond || d > 2500*time.Millisecond {
		t.Fatalf("answered after %v, want the 600 ms header budget", d)
	}
}

func TestContainerProxyWebSocket(t *testing.T) {
	env := newContainerProxyEnv(t, false)
	env.portal.edit(func(f *fakeContainerPortal) { f.route.IdleTimeout = 300 * time.Millisecond })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer user-secret")
	conn, resp, err := websocket.Dial(ctx, wsURL(env.ts.URL, "/containers/"+containerProxySlug+"/ws?room=1"), &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatalf("dial: %v (%v)", err, resp)
	}
	defer conn.CloseNow()
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("upgrade headers = %v", resp.Header)
	}
	assertNoOriginScopedHeaders(t, resp.Header)
	got := env.upstream.last(t)
	if got.header.Get("Authorization") != "Bearer "+containerProxyRouterToken || got.query != "room=1" {
		t.Fatalf("router saw %v %q", got.header, got.query)
	}
	// Traffic every 100 ms keeps the session open past several idle periods.
	for i := range 8 {
		if i > 0 {
			time.Sleep(100 * time.Millisecond)
		}
		msg := []byte{byte('a' + i)}
		if err := conn.Write(ctx, websocket.MessageText, msg); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
		_, echo, err := conn.Read(ctx)
		if err != nil || !bytes.Equal(echo, msg) {
			t.Fatalf("echo %d = %q %v", i, echo, err)
		}
	}
	// Silence closes it after the idle timeout.
	quietSince := time.Now()
	if _, _, err := conn.Read(ctx); err == nil {
		t.Fatal("read succeeded on a silent session")
	}
	if d := time.Since(quietSince); d < 250*time.Millisecond || d > 5*time.Second {
		t.Fatalf("closed after %v, want the 300 ms idle timeout", d)
	}
	select {
	case <-env.upstream.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the router side of the session stayed open")
	}
}

// captureContainerLogs records every slog record (Debug and up) as JSON.
func captureContainerLogs(t *testing.T) *lockedLogBuffer {
	t.Helper()
	buf := &lockedLogBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLogBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLogBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func containerAccessLines(t *testing.T, logs string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(logs), "\n") {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) == nil && rec["msg"] == "container access" {
			out = append(out, rec)
		}
	}
	return out
}

func TestContainerAccessLogHasNoQueryOrBody(t *testing.T) {
	env := newContainerProxyEnv(t, false)
	logs := captureContainerLogs(t)
	resp := env.do(t, http.MethodPost, "/containers/"+containerProxySlug+"/echo?api_key=querysecret", "svc-secret", strings.NewReader("bodysecret"), nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok:bodysecret" {
		t.Fatalf("status = %d %q", resp.StatusCode, body)
	}

	deadline := time.Now().Add(3 * time.Second)
	var lines []map[string]any
	for time.Now().Before(deadline) {
		if lines = containerAccessLines(t, logs.String()); len(lines) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(lines) != 1 {
		t.Fatalf("access lines = %d in %s", len(lines), logs.String())
	}
	rec := lines[0]
	if rec["level"] != "INFO" || rec["principal_id"] != "svc_a" || rec["principal_kind"] != "service" || rec["container_id"] != containerProxyID ||
		rec["method"] != http.MethodPost || rec["status"] != float64(200) || rec["bytes_in"] != float64(len("bodysecret")) ||
		rec["bytes_out"] != float64(len("ok:bodysecret")) {
		t.Fatalf("access line = %v", rec)
	}
	if _, ok := rec["duration_ms"]; !ok {
		t.Fatalf("no duration: %v", rec)
	}
	all := logs.String()
	for _, secret := range []string{"querysecret", "api_key", "bodysecret", containerProxyRouterToken, "svc-secret"} {
		if strings.Contains(all, secret) {
			t.Fatalf("the log carries %q: %s", secret, all)
		}
	}

	// A WebSocket session writes one line when it ends, with status 101.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer user-secret")
	conn, _, err := websocket.Dial(ctx, wsURL(env.ts.URL, "/containers/"+containerProxySlug+"/ws?token=querysecret"), &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if lines = containerAccessLines(t, logs.String()); len(lines) > 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(lines) != 2 || lines[1]["status"] != float64(http.StatusSwitchingProtocols) || lines[1]["principal_id"] != "usr_a" ||
		lines[1]["bytes_in"].(float64) <= 0 || lines[1]["bytes_out"].(float64) <= 0 {
		t.Fatalf("ws access lines = %v", lines)
	}
	if strings.Contains(logs.String(), "querysecret") {
		t.Fatal("the WebSocket query reached the log")
	}
}

// TestContainerProxyIdleTimeoutSettingEndpoint: the system settings endpoint
// refuses a container idle timeout below 60 s with a stable code and stores a
// valid one.
func TestContainerProxyIdleTimeoutSettingEndpoint(t *testing.T) {
	srv, dir := newAuthTestServer(t)
	seedLoginUser(t, dir, "usr_sysadmin", "sysadmin@example.test", "password-1", "system_admin")
	cookie := loginAs(t, srv, "sysadmin@example.test", "password-1")
	elevateSystemAdmin(t, srv, cookie, "password-1")
	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/api/system/settings", strings.NewReader(body))
		req.Header.Set(csrfHeaderName, "1")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	bad := put(`{"workload_container_idle_timeout_seconds":59}`)
	if bad.Code != http.StatusBadRequest || decodeErrorCode(t, bad.Body.Bytes()) != "system.workload_container_idle_timeout_invalid" {
		t.Fatalf("59 s = %d %s", bad.Code, bad.Body.String())
	}
	ok := put(`{"workload_container_idle_timeout_seconds":900}`)
	var view struct {
		Idle int `json:"workload_container_idle_timeout_seconds"`
	}
	if ok.Code != http.StatusOK || json.Unmarshal(ok.Body.Bytes(), &view) != nil || view.Idle != 900 {
		t.Fatalf("900 s = %d %s", ok.Code, ok.Body.String())
	}
}

func TestContainerProxyForwardsUncleanPathsVerbatim(t *testing.T) {
	env := newContainerProxyEnv(t, false)
	for _, p := range []string{"/a//b", "/a/./b", "/a/../b", "//x"} {
		resp := env.do(t, http.MethodGet, "/containers/"+containerProxySlug+p, "user-secret", nil, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d (a redirect means ServeMux cleaned it)", p, resp.StatusCode)
		}
		if got := env.upstream.last(t).path; got != "/c/"+containerProxyID+p {
			t.Fatalf("%s: router saw %q", p, got)
		}
	}
	// A dot slug never resolves, so nothing leaves /containers/<slug>.
	before := env.upstream.count()
	resp := env.do(t, http.MethodGet, "/containers/../api/portal/me", "user-secret", nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("dot slug: status %d", resp.StatusCode)
	}
	if code, _ := errorOf(t, resp); code != "container.not_found" || env.upstream.count() != before {
		t.Fatalf("dot slug: code %q", code)
	}
}

// waitContainerLog waits for a log line containing all parts.
func waitContainerLog(t *testing.T, logs *lockedLogBuffer, parts ...string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for line := range strings.SplitSeq(logs.String(), "\n") {
			all := true
			for _, p := range parts {
				all = all && strings.Contains(line, p)
			}
			if all {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no log line with %v in %s", parts, logs.String())
}

func TestContainerProxySessionRecheck(t *testing.T) {
	t.Run("grant revoked ends a stream", func(t *testing.T) {
		env := newContainerProxyEnv(t, false)
		logs := captureContainerLogs(t)
		env.srv.containerRecheckInterval = 100 * time.Millisecond
		resp := env.do(t, http.MethodGet, "/containers/"+containerProxySlug+"/sse", "user-secret", nil, nil)
		defer resp.Body.Close()
		reader := bufio.NewReader(resp.Body)
		if line, err := readSSELine(reader); err != nil || line != "data: hello" {
			t.Fatalf("first event %q %v", line, err)
		}
		time.Sleep(300 * time.Millisecond) // several re-checks pass while granted
		env.portal.edit(func(f *fakeContainerPortal) { f.granted["tok_user"] = false })
		if _, err := readSSELine(reader); err == nil {
			t.Fatal("the stream went on after the grant was revoked")
		}
		waitContainerLog(t, logs, "container session closed", `"reason":"grant_revoked"`, `"principal_id":"usr_a"`)
	})
	t.Run("module off ends a stream", func(t *testing.T) {
		env := newContainerProxyEnv(t, false)
		logs := captureContainerLogs(t)
		env.srv.containerRecheckInterval = 100 * time.Millisecond
		resp := env.do(t, http.MethodGet, "/containers/"+containerProxySlug+"/sse", "svc-secret", nil, nil)
		defer resp.Body.Close()
		reader := bufio.NewReader(resp.Body)
		if _, err := readSSELine(reader); err != nil {
			t.Fatal(err)
		}
		env.portal.edit(func(f *fakeContainerPortal) { f.moduleOff = true })
		if _, err := readSSELine(reader); err == nil {
			t.Fatal("the stream went on after the module was switched off")
		}
		waitContainerLog(t, logs, "container session closed", `"reason":"module_disabled"`)
	})
	t.Run("token revoked ends a websocket", func(t *testing.T) {
		env := newContainerProxyEnv(t, false)
		logs := captureContainerLogs(t)
		env.srv.containerRecheckInterval = 100 * time.Millisecond
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		hdr := http.Header{}
		hdr.Set("Authorization", "Bearer user-secret")
		conn, _, err := websocket.Dial(ctx, wsURL(env.ts.URL, "/containers/"+containerProxySlug+"/ws"), &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.CloseNow()
		env.tokens.RemoveToken("tok_user")
		start := time.Now()
		if _, _, err := conn.Read(ctx); err == nil {
			t.Fatal("read succeeded after the token was revoked")
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Fatalf("closed after %v", d)
		}
		waitContainerLog(t, logs, "container session closed", `"reason":"token_revoked"`)
	})
}

// recheckProbeStore is the env's token store as an auth.BearerRechecker
// whose re-check answer a test can steer, counting LookupBearer calls.
type recheckProbeStore struct {
	*auth.TokenStore
	lookups atomic.Int32

	mu       sync.Mutex
	err      error  // RecheckBearer's error when set
	swapToID string // RecheckBearer answers with this token ID when set
}

func (p *recheckProbeStore) LookupBearer(header string) (auth.Token, bool) {
	p.lookups.Add(1)
	return p.TokenStore.LookupBearer(header)
}

func (p *recheckProbeStore) RecheckBearer(ctx context.Context, header string) (auth.Token, error) {
	p.mu.Lock()
	err, swap := p.err, p.swapToID
	p.mu.Unlock()
	if err != nil {
		return auth.Token{}, err
	}
	token, err := p.TokenStore.RecheckBearer(ctx, header)
	if err == nil && swap != "" {
		token.ID = swap
	}
	return token, err
}

func (p *recheckProbeStore) set(err error, swapToID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err, p.swapToID = err, swapToID
}

// lookupOnlyStore hides the token store's BearerRechecker.
type lookupOnlyStore struct{ tokens *auth.TokenStore }

func (l lookupOnlyStore) LookupBearer(header string) (auth.Token, bool) {
	return l.tokens.LookupBearer(header)
}

// TestContainerProxyBearerRecheck pins the session re-check's credential
// half: a BearerRechecker is asked instead of LookupBearer (which may write
// the token's last use), only ErrBearerRefused and a different token are a
// revoked token, and any other store error closes as grant_check_failed.
func TestContainerProxyBearerRecheck(t *testing.T) {
	openStream := func(t *testing.T, env *containerProxyEnv) *bufio.Reader {
		t.Helper()
		env.srv.containerRecheckInterval = 100 * time.Millisecond
		resp := env.do(t, http.MethodGet, "/containers/"+containerProxySlug+"/sse", "user-secret", nil, nil)
		t.Cleanup(func() { resp.Body.Close() })
		reader := bufio.NewReader(resp.Body)
		if line, err := readSSELine(reader); err != nil || line != "data: hello" {
			t.Fatalf("first event %q %v", line, err)
		}
		return reader
	}
	cases := []struct {
		name, reason string
		err          error
		swapToID     string
	}{
		{"refused bearer", "token_revoked", auth.ErrBearerRefused, ""},
		{"a different token", "token_revoked", nil, "tok_other"},
		{"transient store error", "grant_check_failed", errors.New("database is locked"), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newContainerProxyEnv(t, false)
			probe := &recheckProbeStore{TokenStore: env.tokens}
			env.srv.Tokens = probe
			logs := captureContainerLogs(t)
			reader := openStream(t, env)
			admitted := probe.lookups.Load()
			time.Sleep(350 * time.Millisecond) // several re-checks pass
			if n := probe.lookups.Load(); n != admitted {
				t.Fatalf("the re-check called LookupBearer %d time(s); a BearerRechecker store must be re-checked side-effect free", n-admitted)
			}
			probe.set(tc.err, tc.swapToID)
			if _, err := readSSELine(reader); err == nil {
				t.Fatal("the stream went on after the re-check refused")
			}
			waitContainerLog(t, logs, "container session closed", `"reason":"`+tc.reason+`"`)
			if n := probe.lookups.Load(); n != admitted {
				t.Fatalf("LookupBearer called %d time(s) on re-check", n-admitted)
			}
		})
	}
	t.Run("a store without RecheckBearer falls back to LookupBearer", func(t *testing.T) {
		env := newContainerProxyEnv(t, false)
		env.srv.Tokens = lookupOnlyStore{tokens: env.tokens}
		logs := captureContainerLogs(t)
		reader := openStream(t, env)
		env.tokens.RemoveToken("tok_user")
		if _, err := readSSELine(reader); err == nil {
			t.Fatal("the stream went on after the token was removed")
		}
		waitContainerLog(t, logs, "container session closed", `"reason":"token_revoked"`)
	})
}

// slowBody feeds chunks with a pause before each, then ends (or stalls).
func slowBody(chunks int, every time.Duration, stall bool) (io.Reader, func()) {
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		for i := range chunks {
			select {
			case <-done:
				_ = pw.CloseWithError(io.ErrClosedPipe)
				return
			case <-time.After(every):
			}
			if _, err := pw.Write([]byte{byte('a' + i)}); err != nil {
				return
			}
		}
		if stall {
			<-done
		}
		_ = pw.Close()
	}()
	var once sync.Once
	return pr, func() { once.Do(func() { close(done) }) }
}

func TestContainerProxySlowUploadIsNotAStartTimeout(t *testing.T) {
	env := newContainerProxyEnv(t, false)
	env.portal.edit(func(f *fakeContainerPortal) { f.route.IdleTimeout = 400 * time.Millisecond })
	env.srv.containerHeaderTimeout = func(int) time.Duration { return 300 * time.Millisecond }
	// 8 chunks, 100 ms apart: the upload alone outlasts the header budget.
	body, stop := slowBody(8, 100*time.Millisecond, false)
	defer stop()
	resp := env.do(t, http.MethodPost, "/containers/"+containerProxySlug+"/echo", "user-secret", body, nil)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(raw) != "ok:abcdefgh" {
		t.Fatalf("slow upload: %d %q", resp.StatusCode, raw)
	}

	// A body that stops arriving is cut by the idle timeout, not reported as
	// a slow start.
	body, stop = slowBody(1, 10*time.Millisecond, true)
	defer stop()
	start := time.Now()
	resp = env.do(t, http.MethodPost, "/containers/"+containerProxySlug+"/echo", "user-secret", body, nil)
	stop()
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("stalled upload: status %d", resp.StatusCode)
	}
	// The unread rest of the body must never be parsed as a next request.
	if !resp.Close {
		t.Fatal("stalled upload: the connection is kept alive with an unread body")
	}
	if code, _ := errorOf(t, resp); code != "container.request_body_stalled" {
		t.Fatalf("stalled upload: code %q", code)
	}
	if d := time.Since(start); d < 350*time.Millisecond || d > 3*time.Second {
		t.Fatalf("stalled upload answered after %v, want the 400 ms idle timeout", d)
	}

	// Once the body is complete the header budget runs (and the idle watch,
	// shorter here, does not): slow headers after an upload are a slow start.
	env.srv.containerHeaderTimeout = func(int) time.Duration { return 600 * time.Millisecond }
	env.upstream.slowHeaders = 3 * time.Second
	start = time.Now()
	resp = env.do(t, http.MethodPost, "/containers/"+containerProxySlug+"/slow", "user-secret", strings.NewReader("x"), nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("slow headers after an upload: status %d", resp.StatusCode)
	}
	if code, reason := errorOf(t, resp); code != "container.unavailable" || reason != "start_timeout" {
		t.Fatalf("slow headers after an upload: code %q reason %q", code, reason)
	}
	if d := time.Since(start); d < 550*time.Millisecond || d > 2500*time.Millisecond {
		t.Fatalf("slow headers after an upload answered after %v, want the 600 ms header budget", d)
	}
}
