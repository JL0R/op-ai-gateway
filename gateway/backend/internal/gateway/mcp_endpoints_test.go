// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	mcpTestKind = "fake"
	mcpRawMeta  = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"raw","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}`
)

// fakeMCPDirectory serves the effective set per token id and the module switch.
type fakeMCPDirectory struct {
	mu      sync.Mutex
	servers map[string][]routing.McpServer
	off     bool
	err     error
}

func (d *fakeMCPDirectory) McpEffectiveServers(_ context.Context, t auth.Token, _ bool) ([]routing.McpServer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.servers[t.ID]), nil
}

func (d *fakeMCPDirectory) McpModuleEnabled(context.Context) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.off, d.err
}

func (d *fakeMCPDirectory) set(tokenID string, servers ...routing.McpServer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.servers[tokenID] = servers
}

func (d *fakeMCPDirectory) setOff(off bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.off = off
}

type fakeMCPBuiltin struct{}

func (fakeMCPBuiltin) Tools(context.Context, mcpgw.Principal, routing.McpServer) ([]mcpgw.Tool, error) {
	schema := json.RawMessage(`{"type":"object"}`)
	return []mcpgw.Tool{{Name: "x", Description: "x", InputSchema: schema}, {Name: "slow", Description: "slow", InputSchema: schema}}, nil
}

func (fakeMCPBuiltin) Call(_ context.Context, _ mcpgw.Principal, srv routing.McpServer, tool string, _ json.RawMessage) (mcpgw.Result, error) {
	if tool == "slow" {
		time.Sleep(200 * time.Millisecond)
	}
	return mcpgw.Result{Content: []mcpgw.Content{{Type: "text", Text: srv.Slug + "/" + tool}}}, nil
}

func mcpTestServer(id, slug string, enabled bool) routing.McpServer {
	return routing.McpServer{ID: id, Slug: slug, Name: slug, Kind: mcpTestKind, Enabled: enabled}
}

type mcpEnv struct {
	srv      *Server
	ts       *httptest.Server
	tokens   *auth.TokenStore
	dir      *fakeMCPDirectory
	inflight atomic.Int64
}

// newMCPEnv serves a gateway over a fake directory. Tokens: user-secret
// (tok_user, gateway:use, mcp all), svc-secret (llm:invoke service), none-secret
// (mcp none), noscope-secret (no usable scope).
func newMCPEnv(t *testing.T, mutate func(*httptest.Server)) *mcpEnv {
	t.Helper()
	e := &mcpEnv{tokens: auth.NewTokenStore(), dir: &fakeMCPDirectory{servers: map[string][]routing.McpServer{}}}
	e.tokens.AddPlainToken(auth.Token{ID: "tok_user", UserID: "usr_a", Active: true, Scopes: []string{scopeGatewayUse}, McpAccess: auth.McpAccessAll}, "user-secret")
	e.tokens.AddPlainToken(auth.Token{ID: "tok_svc", ServiceID: "svc_a", Kind: "service", Active: true, Scopes: []string{scopeLLMInvoke}, McpAccess: auth.McpAccessAll}, "svc-secret")
	e.tokens.AddPlainToken(auth.Token{ID: "tok_none", UserID: "usr_b", Active: true, Scopes: []string{scopeGatewayUse}, McpAccess: auth.McpAccessNone}, "none-secret")
	e.tokens.AddPlainToken(auth.Token{ID: "tok_noscope", UserID: "usr_c", Active: true, Scopes: []string{"admin"}, McpAccess: auth.McpAccessAll}, "noscope-secret")
	e.dir.set("tok_user", mcpTestServer("srv_1", "one", true), mcpTestServer("srv_off", "off", false))
	e.dir.set("tok_svc", mcpTestServer("srv_1", "one", true))
	srv := NewTestServer()
	srv.Tokens = e.tokens
	g, err := mcpgw.New(mcpgw.Options{
		Directory:           e.dir,
		Calls:               routing.NewMemoryStore(),
		Builtins:            map[string]mcpgw.Builtin{mcpTestKind: fakeMCPBuiltin{}},
		MaxRequestBodyBytes: srv.imageEditBodyLimit(),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.mcp, srv.mcpDirectory = g, e.dir
	e.srv = srv
	e.ts = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/mcp") {
			e.inflight.Add(1)
			defer e.inflight.Add(-1)
		}
		srv.ServeHTTP(w, r)
	}))
	if mutate != nil {
		mutate(e.ts)
	}
	e.ts.Start()
	t.Cleanup(e.ts.Close)
	return e
}

func (e *mcpEnv) do(t *testing.T, method, path, secret string, mutate func(*http.Request)) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, e.ts.URL+path, strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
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
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, string(raw)
}

type mcpTokenTransport struct{ secret string }

func (tt mcpTokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+tt.secret)
	return http.DefaultTransport.RoundTrip(r)
}

type mcpNotified struct{ ch chan struct{} }

func (n mcpNotified) handler(context.Context, *mcp.ToolListChangedRequest) {
	select {
	case n.ch <- struct{}{}:
	default:
	}
}

// connect opens a 2026-07-28 session, which holds a subscriptions/listen
// stream open.
func (e *mcpEnv) connect(t *testing.T, secret, path string, n *mcpNotified) *mcp.ClientSession {
	t.Helper()
	if n == nil { // the client opens its listen stream only with a handler
		n = &mcpNotified{ch: make(chan struct{}, 4)}
	}
	opts := &mcp.ClientOptions{ToolListChangedHandler: n.handler}
	client := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, opts)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   e.ts.URL + path,
		HTTPClient: &http.Client{Transport: mcpTokenTransport{secret}},
		MaxRetries: -1,
	}, &mcp.ClientSessionOptions{ProtocolVersion: "2026-07-28"})
	if err != nil {
		t.Fatalf("connect %s: %v", path, err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func (e *mcpEnv) awaitInflight(t *testing.T, n int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for e.inflight.Load() != n {
		if time.Now().After(deadline) {
			t.Fatalf("%d /mcp requests in flight; want %d", e.inflight.Load(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestMCPModuleOffIs404(t *testing.T) {
	e := newMCPEnv(t, nil)
	e.dir.setOff(true)
	for _, path := range []string{"/mcp", "/mcp/x"} {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
			// Before auth: no credential at all still reads 404.
			if resp, body := e.do(t, method, path, "", nil); resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "mcp.not_found") {
				t.Errorf("%s %s = %d %s; want 404 mcp.not_found", method, path, resp.StatusCode, body)
			}
		}
	}
}

func TestMCPBearerOnly(t *testing.T) {
	e := newMCPEnv(t, nil)
	init := func(req *http.Request) {
		body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"c","version":"1"}}}`
		req.Body = io.NopCloser(strings.NewReader(body))
		req.ContentLength = int64(len(body))
	}

	resp, _ := e.do(t, http.MethodPost, "/mcp", "", nil)
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != `Bearer realm="op-ai-gateway"` {
		t.Errorf("no header = %d %q; want 401 with the realm", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	resp, _ = e.do(t, http.MethodPost, "/mcp", "", func(r *http.Request) { r.Header.Set("Cookie", "op_session=anything") })
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("cookie only = %d; want 401", resp.StatusCode)
	}
	resp, _ = e.do(t, http.MethodPost, "/mcp", "", func(r *http.Request) { r.Header.Set("x-api-key", "user-secret") })
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("x-api-key only = %d; want 401", resp.StatusCode)
	}
	resp, body := e.do(t, http.MethodPost, "/mcp", "noscope-secret", nil)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "auth.insufficient_scope") {
		t.Errorf("no gateway:use = %d %s; want 403 auth.insufficient_scope", resp.StatusCode, body)
	}
	for _, secret := range []string{"user-secret", "svc-secret"} {
		if resp, body := e.do(t, http.MethodPost, "/mcp", secret, init); resp.StatusCode != http.StatusOK {
			t.Errorf("%s = %d %s; want 200", secret, resp.StatusCode, body)
		}
	}
	resp, body = e.do(t, http.MethodPost, "/mcp", "none-secret", nil)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "mcp.access_none") {
		t.Errorf("mcp_access none = %d %s; want 403 mcp.access_none", resp.StatusCode, body)
	}
}

func TestMCPUnknownDisabledUngrantedSlugSame404(t *testing.T) {
	e := newMCPEnv(t, nil)
	e.dir.set("tok_user", mcpTestServer("srv_1", "one", true), mcpTestServer("srv_off", "off", false))
	var bodies []string
	for _, slug := range []string{"nope", "off", "granted-to-someone-else"} {
		resp, body := e.do(t, http.MethodPost, "/mcp/"+slug, "user-secret", nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s = %d %s; want 404", slug, resp.StatusCode, body)
		}
		bodies = append(bodies, body)
	}
	if bodies[0] != bodies[1] || bodies[1] != bodies[2] {
		t.Fatalf("404 bodies differ: %q", bodies)
	}
}

func TestMCPWriteDeadlineLifted(t *testing.T) {
	e := newMCPEnv(t, func(ts *httptest.Server) { ts.Config.WriteTimeout = 50 * time.Millisecond })
	n := &mcpNotified{ch: make(chan struct{}, 4)}
	cs := e.connect(t, "user-secret", "/mcp", n)
	e.awaitInflight(t, 1)
	// A response first written after the main deadline still arrives.
	slow := `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"one_slow","arguments":{},` + mcpRawMeta + `}}`
	resp, raw := e.do(t, http.MethodPost, "/mcp", "user-secret", func(r *http.Request) {
		r.Body = io.NopCloser(strings.NewReader(slow))
		r.ContentLength = int64(len(slow))
		r.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		r.Header.Set("Mcp-Method", "tools/call")
		r.Header.Set("Mcp-Name", "one_slow")
	})
	if resp.StatusCode != http.StatusOK || !strings.Contains(raw, "one/slow") {
		t.Fatalf("a call answered after the main write deadline = %d %.200s", resp.StatusCode, raw)
	}
	_ = cs
	e.awaitInflight(t, 1)
	e.srv.NotifyMcpChanged(portalMcpChangeAll())
	select {
	case <-n.ch:
	case <-time.After(5 * time.Second):
		t.Fatal("the listen stream did not outlive the main write deadline")
	}
}

func TestMCPStreamEndsOnRevocation(t *testing.T) {
	cases := map[string]func(e *mcpEnv){
		"token disabled": func(e *mcpEnv) {
			e.tokens.UpdateToken(auth.Token{ID: "tok_user", UserID: "usr_a", Active: false, Scopes: []string{scopeGatewayUse}, McpAccess: auth.McpAccessAll})
		},
		"mcp_access none": func(e *mcpEnv) {
			e.tokens.UpdateToken(auth.Token{ID: "tok_user", UserID: "usr_a", Active: true, Scopes: []string{scopeGatewayUse}, McpAccess: auth.McpAccessNone})
		},
		"grant unlinked": func(e *mcpEnv) { e.dir.set("tok_user") },
		"module off":     func(e *mcpEnv) { e.dir.setOff(true) },
		"different token id": func(e *mcpEnv) {
			e.tokens.AddPlainToken(auth.Token{ID: "tok_other", UserID: "usr_a", Active: true, Scopes: []string{scopeGatewayUse}, McpAccess: auth.McpAccessAll}, "user-secret")
		},
	}
	for name, revoke := range cases {
		t.Run(name, func(t *testing.T) {
			e := newMCPEnv(t, nil)
			e.srv.mcpRecheckInterval = 20 * time.Millisecond
			e.connect(t, "user-secret", "/mcp", nil)
			e.awaitInflight(t, 1)
			time.Sleep(60 * time.Millisecond) // the stream survives re-checks while nothing changed
			e.awaitInflight(t, 1)
			revoke(e)
			deadline := time.Now().Add(100 * time.Millisecond)
			for e.inflight.Load() != 0 {
				if time.Now().After(deadline) {
					t.Fatal("the open stream outlived the revocation by more than 100 ms")
				}
				time.Sleep(2 * time.Millisecond)
			}
		})
	}
}

func TestMCPMarkerHeaderStrippedWithoutSecret(t *testing.T) {
	e := newMCPEnv(t, nil)
	e.srv.internalAuthSecret = "hop-secret"
	var seen []string
	var mu sync.Mutex
	e.srv.mux.HandleFunc("/probe-marker", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, r.Header.Get(mcpSourceHeaderName))
	})
	for _, secret := range []string{"", "wrong", "hop-secret"} {
		req, _ := http.NewRequest(http.MethodGet, e.ts.URL+"/probe-marker", nil)
		req.Header.Set(mcpSourceHeaderName, "chat")
		if secret != "" {
			req.Header.Set(internalAuthHeaderName, secret)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(seen, []string{"", "", "chat"}) {
		t.Fatalf("marker seen by the handler = %q; want removed without the secret, kept with it", seen)
	}
}

func TestMCPRecheckEffectiveSet(t *testing.T) {
	waitEnd := func(t *testing.T, e *mcpEnv, what string) {
		t.Helper()
		deadline := time.Now().Add(500 * time.Millisecond)
		for e.inflight.Load() != 0 {
			if time.Now().After(deadline) {
				t.Fatalf("%s: the stream did not end", what)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	t.Run("single server", func(t *testing.T) {
		e := newMCPEnv(t, nil)
		e.srv.mcpRecheckInterval = 20 * time.Millisecond
		e.dir.set("tok_user", mcpTestServer("srv_1", "one", true), mcpTestServer("srv_2", "two", true))
		e.connect(t, "user-secret", "/mcp/one", nil)
		e.awaitInflight(t, 1)
		e.dir.set("tok_user", mcpTestServer("srv_2", "two", true))
		waitEnd(t, e, "/mcp/one after the slug left the set")
	})
	t.Run("aggregate", func(t *testing.T) {
		e := newMCPEnv(t, nil)
		e.srv.mcpRecheckInterval = 20 * time.Millisecond
		e.dir.set("tok_user", mcpTestServer("srv_1", "one", true))
		n := &mcpNotified{ch: make(chan struct{}, 4)}
		e.connect(t, "user-secret", "/mcp", n)
		e.awaitInflight(t, 1)
		e.dir.set("tok_user", mcpTestServer("srv_1", "one", true), mcpTestServer("srv_2", "two", true))
		select {
		case <-n.ch:
		case <-time.After(2 * time.Second):
			t.Fatal("no tools/list_changed after the effective set changed")
		}
		e.awaitInflight(t, 1) // a changed, non-empty set keeps the stream
		e.dir.set("tok_user")
		waitEnd(t, e, "/mcp after the set became empty")
	})
}

func TestMCPAcceptsImageEditSizedBody(t *testing.T) {
	e := newMCPEnv(t, nil)
	pad := strings.Repeat("a", 5<<20)
	body := `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"one_x","arguments":{"pad":"` + pad + `"},` + mcpRawMeta + `}}`
	resp, raw := e.do(t, http.MethodPost, "/mcp", "user-secret", func(r *http.Request) {
		r.Body = io.NopCloser(strings.NewReader(body))
		r.ContentLength = int64(len(body))
		r.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		r.Header.Set("Mcp-Method", "tools/call")
		r.Header.Set("Mcp-Name", "one_x")
	})
	if resp.StatusCode != http.StatusOK || !strings.Contains(raw, "one/x") {
		t.Fatalf("5 MiB tools/call = %d %.200s; want 200 with the tool's answer", resp.StatusCode, raw)
	}
}

func portalMcpChangeAll() portal.McpChange { return portal.McpChange{All: true} }
