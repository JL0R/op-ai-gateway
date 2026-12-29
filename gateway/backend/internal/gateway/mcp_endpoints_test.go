// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/images"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	mcpTestKind = "fake"
	mcpRawMeta  = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"raw","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}`
)

// fakeMCPDirectory serves the effective set per token id and the module switch.
type fakeMCPDirectory struct {
	mu      sync.Mutex
	servers map[string][]routing.McpServer
	granted map[string][]routing.McpServer
	off     bool
	err     error // the module switch read error
	effErr  error // the effective-set read error
}

func (d *fakeMCPDirectory) McpEffectiveServers(_ context.Context, t auth.Token, _ bool) ([]routing.McpServer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.effErr != nil {
		return nil, d.effErr
	}
	return slices.Clone(d.servers[t.ID]), nil
}

func (d *fakeMCPDirectory) McpGrantedServers(_ context.Context, t auth.Token) ([]routing.McpServer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.effErr != nil {
		return nil, d.effErr
	}
	return slices.Clone(d.granted[t.ID]), nil
}

func (d *fakeMCPDirectory) setGranted(tokenID string, servers ...routing.McpServer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.granted == nil {
		d.granted = map[string][]routing.McpServer{}
	}
	d.granted[tokenID] = servers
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

func (d *fakeMCPDirectory) setErrs(module, effective error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.err, d.effErr = module, effective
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
	srv    *Server
	ts     *httptest.Server
	tokens *auth.TokenStore
	dir    *fakeMCPDirectory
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
	e.ts = httptest.NewUnstartedServer(srv)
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

// mcpStream is one open 2026-07-28 subscriptions/listen request read as raw
// SSE: notified gets a value per tools/list_changed, ended closes when the
// response body ends (the server closed the stream).
type mcpStream struct {
	notified chan struct{}
	ended    chan struct{}
}

func (st *mcpStream) awaitEnd(t *testing.T, within time.Duration, what string) {
	t.Helper()
	select {
	case <-st.ended:
	case <-time.After(within):
		t.Fatalf("%s: the stream did not end within %v", what, within)
	}
}

func (st *mcpStream) assertOpen(t *testing.T, what string) {
	t.Helper()
	select {
	case <-st.ended:
		t.Fatalf("%s: the stream ended", what)
	default:
	}
}

// listen opens a subscriptions/listen stream on path and returns once the
// server acknowledged it.
func (e *mcpEnv) listen(t *testing.T, secret, path string) *mcpStream {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true},` + mcpRawMeta + `}}`
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "subscriptions/listen")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("listen %s = %d %s", path, resp.StatusCode, raw)
	}
	st := &mcpStream{notified: make(chan struct{}, 16), ended: make(chan struct{})}
	acked := make(chan struct{})
	go func() {
		defer resp.Body.Close()
		defer close(st.ended)
		first := true
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			if first {
				first = false
				close(acked)
			}
			if strings.Contains(line, "list_changed") {
				select {
				case st.notified <- struct{}{}:
				default:
				}
			}
		}
	}()
	select {
	case <-acked:
	case <-st.ended:
		t.Fatalf("listen %s ended before it was acknowledged", path)
	case <-time.After(5 * time.Second):
		t.Fatalf("listen %s was never acknowledged", path)
	}
	return st
}

func (st *mcpStream) awaitNotified(t *testing.T, what string) {
	t.Helper()
	select {
	case <-st.notified:
	case <-time.After(5 * time.Second):
		t.Fatalf("no tools/list_changed: %s", what)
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
	// Without a public base URL an OAuth-shaped bearer gets the same realm
	// challenge (TestMcp401CarriesResourceMetadata covers the configured form).
	resp, _ = e.do(t, http.MethodPost, "/mcp", "opmcp_at_unknown", nil)
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != `Bearer realm="op-ai-gateway"` {
		t.Errorf("OAuth bearer without a public URL = %d %q; want 401 with the realm", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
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
	// Granted to another principal only, so it exists and is enabled.
	e.dir.set("tok_svc", mcpTestServer("srv_x", "granted-to-someone-else", true))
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

func TestMCPUnreadableModuleSwitchIs500(t *testing.T) {
	e := newMCPEnv(t, nil)
	e.dir.setErrs(errors.New("store down"), nil)
	resp, body := e.do(t, http.MethodPost, "/mcp", "user-secret", nil)
	if resp.StatusCode != http.StatusInternalServerError || !strings.Contains(body, "mcp.internal_error") {
		t.Fatalf("unreadable switch = %d %s; want 500 mcp.internal_error", resp.StatusCode, body)
	}
}

// deadlineRecorder is a ResponseWriter that records the deadlines a
// ResponseController sets on it, in order.
type deadlineRecorder struct {
	*httptest.ResponseRecorder
	reads, writes []time.Time
}

func (d *deadlineRecorder) SetReadDeadline(t time.Time) error {
	d.reads = append(d.reads, t)
	return nil
}

func (d *deadlineRecorder) SetWriteDeadline(t time.Time) error {
	d.writes = append(d.writes, t)
	return nil
}

// handleMCP must lift the main listener's read and write deadlines (30 s in
// production) before it serves; a network-level test cannot isolate this, since
// net/http cancels nothing on an expired read deadline here and the idle writer
// re-arms the write deadline on the first flush, so the lift is pinned on the
// ResponseController calls themselves.
func TestMCPLiftsTheMainDeadlines(t *testing.T) {
	e := newMCPEnv(t, nil)
	rec := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer user-secret")
	e.srv.handleMCP(rec, req)
	if len(rec.reads) == 0 || !rec.reads[0].IsZero() {
		t.Fatalf("read deadlines set = %v; want the first to be zero (lifted)", rec.reads)
	}
	if len(rec.writes) == 0 || !rec.writes[0].IsZero() {
		t.Fatalf("write deadlines set = %v; want the first to be zero (lifted)", rec.writes)
	}
	// A refused request (no bearer) never reaches the lift.
	rec = &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	e.srv.handleMCP(rec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`)))
	if len(rec.reads)+len(rec.writes) != 0 {
		t.Fatalf("a 401 touched the deadlines: %v %v", rec.reads, rec.writes)
	}
}

// A listen stream outlives 50 ms read and write deadlines, written to well
// after them.
func TestMCPWriteDeadlineLifted(t *testing.T) {
	e := newMCPEnv(t, func(ts *httptest.Server) {
		ts.Config.ReadTimeout = 50 * time.Millisecond
		ts.Config.WriteTimeout = 50 * time.Millisecond
	})
	st := e.listen(t, "user-secret", "/mcp")
	time.Sleep(400 * time.Millisecond) // eight deadlines
	st.assertOpen(t, "after the main deadlines")
	e.srv.NotifyMcpChanged(portalMcpChangeAll())
	st.awaitNotified(t, "the listen stream did not outlive the main deadlines")
}

func TestMCPStreamEndsOnRevocation(t *testing.T) {
	cases := map[string]func(e *mcpEnv){
		"token disabled": func(e *mcpEnv) {
			e.tokens.UpdateToken(auth.Token{ID: "tok_user", UserID: "usr_a", Active: false, Scopes: []string{scopeGatewayUse}, McpAccess: auth.McpAccessAll})
		},
		"mcp_access none": func(e *mcpEnv) {
			e.tokens.UpdateToken(auth.Token{ID: "tok_user", UserID: "usr_a", Active: true, Scopes: []string{scopeGatewayUse}, McpAccess: auth.McpAccessNone})
		},
		"grant unlinked":    func(e *mcpEnv) { e.dir.set("tok_user") },
		"module off":        func(e *mcpEnv) { e.dir.setOff(true) },
		"module unreadable": func(e *mcpEnv) { e.dir.setErrs(errors.New("store down"), nil) },
		"grant unreadable":  func(e *mcpEnv) { e.dir.setErrs(nil, errors.New("store down")) },
		"different token id": func(e *mcpEnv) {
			e.tokens.AddPlainToken(auth.Token{ID: "tok_other", UserID: "usr_a", Active: true, Scopes: []string{scopeGatewayUse}, McpAccess: auth.McpAccessAll}, "user-secret")
		},
	}
	for name, revoke := range cases {
		t.Run(name, func(t *testing.T) {
			e := newMCPEnv(t, nil)
			e.srv.mcpRecheckInterval = 20 * time.Millisecond
			st := e.listen(t, "user-secret", "/mcp")
			time.Sleep(60 * time.Millisecond) // the stream survives re-checks while nothing changed
			st.assertOpen(t, "before the revocation")
			revoke(e)
			st.awaitEnd(t, 2*time.Second, "after the revocation")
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
	t.Run("single server", func(t *testing.T) {
		e := newMCPEnv(t, nil)
		e.srv.mcpRecheckInterval = 20 * time.Millisecond
		e.dir.set("tok_user", mcpTestServer("srv_1", "one", true), mcpTestServer("srv_2", "two", true))
		st := e.listen(t, "user-secret", "/mcp/one")
		e.dir.set("tok_user", mcpTestServer("srv_2", "two", true))
		st.awaitEnd(t, 2*time.Second, "/mcp/one after the slug left the set")
	})
	t.Run("aggregate", func(t *testing.T) {
		e := newMCPEnv(t, nil)
		e.srv.mcpRecheckInterval = 20 * time.Millisecond
		e.dir.set("tok_user", mcpTestServer("srv_1", "one", true))
		st := e.listen(t, "user-secret", "/mcp")
		e.dir.set("tok_user", mcpTestServer("srv_1", "one", true), mcpTestServer("srv_2", "two", true))
		st.awaitNotified(t, "the effective set changed")
		st.assertOpen(t, "a changed, non-empty set")
		e.dir.set("tok_user")
		st.awaitEnd(t, 2*time.Second, "/mcp after the set became empty")
	})
	// An aggregate stream admitted with an empty set (mcp_access all, no
	// grants yet) stays open and is told tools/list_changed once a server is
	// linked, instead of being closed on every re-check.
	t.Run("aggregate empty at admission", func(t *testing.T) {
		e := newMCPEnv(t, nil)
		e.srv.mcpRecheckInterval = 20 * time.Millisecond
		e.dir.set("tok_user")
		st := e.listen(t, "user-secret", "/mcp")
		time.Sleep(100 * time.Millisecond) // five re-checks
		st.assertOpen(t, "an empty set that was empty at admission")
		e.dir.set("tok_user", mcpTestServer("srv_1", "one", true))
		st.awaitNotified(t, "the first server was linked")
		st.assertOpen(t, "after the first server was linked")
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

func TestMCPBuiltinsRegisterWebSearch(t *testing.T) {
	b := newMCPBuiltins(nil, newMCPProviderClient(), []string{"127.0.0.1:8080"}, images.Options{}, nil, nil)
	if _, ok := b[mcpconf.KindWebSearch]; !ok {
		t.Fatalf("builtins = %v, want the web search kind registered", b)
	}
	tools, err := b[mcpconf.KindWebSearch].Tools(context.Background(), mcpgw.Principal{}, routing.McpServer{Kind: mcpconf.KindWebSearch})
	if err != nil || len(tools) != 2 || tools[0].Name != "web_search" || tools[1].Name != "web_fetch" {
		t.Fatalf("tools = %+v, %v", tools, err)
	}
}

// The configured listen addresses reach web_fetch's deny list: 8.8.8.8 is public,
// so only the deny list can make the fetch refuse it (without it the dial would
// be attempted).
func TestMCPBuiltinsDenyOwnListenAddrsInWebFetch(t *testing.T) {
	b := newMCPBuiltins(nil, newMCPProviderClient(), []string{"8.8.8.8:8080"}, images.Options{}, nil, nil)
	srv := routing.McpServer{Slug: "web", Kind: mcpconf.KindWebSearch, Settings: json.RawMessage(`{"provider":"searxng","searxng_url":"http://127.0.0.1:9","filter_mode":"blocklist"}`)}
	res, err := b[mcpconf.KindWebSearch].Call(context.Background(), mcpgw.Principal{}, srv, "web_fetch", json.RawMessage(`{"url":"http://8.8.8.8:8080/x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || res.ErrorCode != "address_not_public" {
		t.Errorf("result = %+v, want address_not_public", res)
	}
}

// The file sources reach web_fetch as its saver: without one a save_to is
// refused before anything is fetched; with one the call goes on to the fetch,
// which the deny list refuses (8.8.8.8 is an own listen address), so no
// network is touched either way.
func TestMCPBuiltinsWireTheSaverIntoWebFetch(t *testing.T) {
	srv := routing.McpServer{Slug: "web", Kind: mcpconf.KindWebSearch, Settings: json.RawMessage(`{"provider":"searxng","searxng_url":"http://127.0.0.1:9","filter_mode":"blocklist"}`)}
	args := json.RawMessage(`{"url":"http://8.8.8.8:8080/x.pdf","save_to":"/me/x.pdf"}`)
	for _, c := range []struct {
		name  string
		saver mcpFileSources
		code  string
	}{
		{"no saver", nil, "files.module_disabled"},
		{"the file sources", &fileSources{files: &fileService{s: &Server{}}}, "address_not_public"},
	} {
		b := newMCPBuiltins(nil, newMCPProviderClient(), []string{"8.8.8.8:8080"}, images.Options{}, nil, c.saver)
		res, err := b[mcpconf.KindWebSearch].Call(context.Background(), mcpgw.Principal{}, srv, "web_fetch", args)
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || res.ErrorCode != c.code {
			t.Errorf("%s: result = %+v, want %s", c.name, res, c.code)
		}
	}
}

// The file sources reach the files write tool as its resolver: without them a
// source is refused as files.module_disabled (every built-in's answer without
// a file backend), with them a data: URL source is decoded and written as
// the caller, and a chat reference outside a chat is the resolver's refusal.
func TestMCPBuiltinsWireTheFileSourcesIntoTheFilesTools(t *testing.T) {
	r, _, fs, _ := saveEnv()
	ctx := context.Background()
	write := func(b map[string]mcpgw.Builtin, args string) mcpgw.Result {
		t.Helper()
		res, err := b[mcpconf.KindFiles].Call(ctx, fileUser, routing.McpServer{Kind: mcpconf.KindFiles}, "write", json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	none := newMCPBuiltins(nil, newMCPProviderClient(), nil, images.Options{}, r.files, nil)
	if res := write(none, `{"path":"/me/n.bin","source":"data:application/octet-stream;base64,AAE="}`); !res.IsError || res.ErrorCode != "files.module_disabled" {
		t.Fatalf("no sources: result = %+v, want files.module_disabled", res)
	}
	b := newMCPBuiltins(nil, newMCPProviderClient(), nil, images.Options{}, r.files, r)
	if res := write(b, `{"path":"/me/n.bin","source":"data:application/octet-stream;base64,AAE="}`); res.IsError {
		t.Fatalf("data: URL source: result = %+v", res)
	}
	if got := fs.content["far_me/n.bin"]; string(got) != "\x00\x01" {
		t.Fatalf("written = %q, want the decoded bytes", got)
	}
	res := write(b, `{"path":"/me/m.bin","source":"blob_x"}`)
	if !res.IsError || res.Content[0].Text != "invalid_arguments: a chat reference only works inside its chat" {
		t.Fatalf("chat reference outside a chat: result = %+v", res)
	}
}

// imageModelsStub lets every caller use flux for images and edits.
type imageModelsStub struct{}

func (imageModelsStub) ImageModels(context.Context, auth.Token) (image, edit []string, err error) {
	return []string{"flux"}, []string{"flux"}, nil
}

// The file sources reach edit_image as its Files and its Saver: without them a
// chat reference and a save_to are refused as files.module_disabled; with them
// a save_to under the files rules needs the files grant first (none here), and
// a chat reference outside a chat is the resolver's own refusal. All are
// refused before the relay (none here) would be called.
func TestMCPBuiltinsWireTheFileSourcesIntoTheImageTools(t *testing.T) {
	srv := routing.McpServer{Slug: "img", Kind: mcpconf.KindImages, Settings: json.RawMessage(`{}`)}
	for _, c := range []struct {
		name    string
		sources mcpFileSources
		args    string
		code    string
		text    string
	}{
		{"no sources, a chat reference", nil, `{"prompt":"x","image":"blob_x"}`, "files.module_disabled", ""},
		{"no sources, a save_to", nil, `{"prompt":"x","image":"blob_x","save_to":"/me/a.png"}`, "files.module_disabled", ""},
		{
			"the file sources, a save_to", &fileSources{files: &fileService{s: &Server{}}}, `{"prompt":"x","image":"blob_x","save_to":"/me/a.png"}`,
			"files.not_granted", "files.not_granted: saving needs access to a files server",
		},
		{
			"the file sources, a chat reference", &fileSources{files: &fileService{s: &Server{}}}, `{"prompt":"x","image":"blob_x"}`,
			"invalid_arguments", "invalid_arguments: a chat reference only works inside its chat",
		},
	} {
		b := newMCPBuiltins(nil, newMCPProviderClient(), []string{"8.8.8.8:8080"}, images.Options{Models: imageModelsStub{}}, nil, c.sources)
		res, err := b[mcpconf.KindImages].Call(context.Background(), mcpgw.Principal{}, srv, "edit_image", json.RawMessage(c.args))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if !res.IsError || res.ErrorCode != c.code || (c.text != "" && res.Content[0].Text != c.text) {
			t.Errorf("%s: result = %+v, want %s", c.name, res, c.code)
		}
	}
}

// TestMCPServerInfoCarriesAVersion pins the production constructor: the server
// info of initialize (and server/discover) names the gateway with a version, as
// the spec and the MCP schema ask. A real client (the Go SDK) showed an empty
// version because newMCPGateway never set one.
func TestMCPServerInfoCarriesAVersion(t *testing.T) {
	e := newMCPEnv(t, nil)
	e.srv.mcp = newMCPGateway(mcpgw.Options{
		Directory: e.dir, Calls: routing.NewMemoryStore(), Builtins: map[string]mcpgw.Builtin{mcpTestKind: fakeMCPBuiltin{}},
		MaxRequestBodyBytes: e.srv.imageEditBodyLimit(),
	})
	if e.srv.mcp == nil {
		t.Fatal("newMCPGateway returned nil")
	}
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"raw","version":"1"}}}`
	resp, raw := e.do(t, http.MethodPost, "/mcp", "user-secret", func(r *http.Request) {
		r.Body = io.NopCloser(strings.NewReader(body))
		r.ContentLength = int64(len(body))
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initialize = %d %.300s", resp.StatusCode, raw)
	}
	data := raw
	if i := strings.Index(raw, "data: "); i >= 0 {
		data = strings.TrimSpace(strings.SplitN(raw[i+len("data: "):], "\n", 2)[0])
	}
	var msg struct {
		Result struct {
			ServerInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(data), &msg); err != nil {
		t.Fatalf("initialize answer %.300s: %v", raw, err)
	}
	if msg.Result.ServerInfo.Name != mcpgw.ServerName || msg.Result.ServerInfo.Version == "" {
		t.Fatalf("serverInfo = %+v; want name %q with a non-empty version", msg.Result.ServerInfo, mcpgw.ServerName)
	}
}
