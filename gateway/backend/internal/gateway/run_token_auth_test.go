// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	runAgentAddr = "203.0.113.7"
	runOtherAddr = "203.0.113.9"
)

// runTokenEnv is the agent endpoint env plus a template on the workload
// server, a session started with the owner's token (tok_agent_owner) and its
// run token. The workload server's agent connects from runAgentAddr.
type runTokenEnv struct {
	agentEndpointEnv
	svc      *portal.Service
	template portal.AgentTemplateDTO
	sess     routing.AgentSession
	token    string
}

func newRunTokenEnv(t *testing.T) *runTokenEnv {
	t.Helper()
	x := &runTokenEnv{agentEndpointEnv: newAgentEndpointEnv(t)}
	x.svc = x.srv.Portal.(*portal.Service)
	rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/agents", agentBody(nil))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create template = %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &x.template); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	x.sess = routing.AgentSession{
		ID: "ags_" + strings.Repeat("1", 32), ChatID: "chat_1", UserID: "usr_owner", TemplateID: x.template.ID,
		ParentTokenID: "tok_agent_owner", Origin: routing.AgentOriginPortal, State: routing.AgentStateReady,
		CreatedAt: now, LastActivityAt: now,
	}
	if _, err := x.srv.Routes.CreateAgentSession(context.Background(), x.sess); err != nil {
		t.Fatal(err)
	}
	tok, err := x.svc.MintRunToken(context.Background(), x.sess, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	x.token = tok
	x.srv.AgentStreams.add("srv_wl", &agentStreamConn{addr: netip.MustParseAddr(runAgentAddr)})
	return x
}

// get is a GET with the bearer, sent from remote.
func (x *runTokenEnv) req(method, path, bearer, remote, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	r.RemoteAddr = remote + ":4711"
	rec := httptest.NewRecorder()
	x.srv.ServeHTTP(rec, r)
	return rec
}

func (x *runTokenEnv) wantUnknownBearer(t *testing.T, rec *httptest.ResponseRecorder, what string) {
	t.Helper()
	if code, ec := errorCodeAndStatus(t, rec); code != http.StatusUnauthorized || ec != "auth.invalid_token" {
		t.Fatalf("%s = %d %q (%s), want 401 auth.invalid_token", what, code, ec, rec.Body.String())
	}
}

// unknown is what a bearer nobody issued gets; every refusal must equal it.
func (x *runTokenEnv) unknown() (int, string) {
	rec := x.req(http.MethodGet, "/v1/models", RunTokenUnknown, runAgentAddr, "")
	return rec.Code, rec.Body.String()
}

// RunTokenUnknown is a well-formed run token nobody minted.
var RunTokenUnknown = portal.RunTokenPrefix + strings.Repeat("A", 43)

func TestRunTokenResolvesToParent(t *testing.T) {
	x := newRunTokenEnv(t)
	if rec := x.req(http.MethodGet, "/v1/models", x.token, runAgentAddr, ""); rec.Code != http.StatusOK {
		t.Fatalf("/v1/models under the run token = %d %s", rec.Code, rec.Body.String())
	}
	// A refusal is byte-identical to an unknown bearer: same status and body.
	code, body := x.unknown()
	if code != http.StatusUnauthorized {
		t.Fatalf("unknown run-token-shaped bearer = %d", code)
	}
	if other := x.req(http.MethodGet, "/v1/models", "plainly-unknown", runAgentAddr, ""); other.Code != code || other.Body.String() != body {
		t.Fatalf("unknown bearers differ: %d %s vs %d %s", code, body, other.Code, other.Body.String())
	}
}

func TestRunTokenRefusedAfterParentDisabled(t *testing.T) {
	x := newRunTokenEnv(t)
	if rec := x.req(http.MethodGet, "/v1/models", x.token, runAgentAddr, ""); rec.Code != http.StatusOK {
		t.Fatalf("before = %d", rec.Code)
	}
	ctx := context.Background()
	rec, err := x.dir.TokenByID(ctx, "tok_agent_owner")
	if err != nil {
		t.Fatal(err)
	}
	rec.Status = store.TokenStatusDisabled
	if err := x.dir.UpdateTokenMetadata(ctx, rec); err != nil {
		t.Fatal(err)
	}
	code, body := x.unknown()
	got := x.req(http.MethodGet, "/v1/models", x.token, runAgentAddr, "")
	if got.Code != code || got.Body.String() != body {
		t.Fatalf("disabled parent = %d %s, want the unknown-bearer answer %d %s", got.Code, got.Body.String(), code, body)
	}
}

func TestRunTokenRefusedAfterRevoke(t *testing.T) {
	x := newRunTokenEnv(t)
	if err := x.svc.RevokeRunToken(context.Background(), x.sess.ID); err != nil {
		t.Fatal(err)
	}
	x.wantUnknownBearer(t, x.req(http.MethodGet, "/v1/models", x.token, runAgentAddr, ""), "revoked")
}

func TestRunTokenRefusedWhenSessionEnded(t *testing.T) {
	x := newRunTokenEnv(t)
	ended := x.sess
	ended.State, ended.EndReason = routing.AgentStateEnded, routing.AgentEndUserStopped
	if err := x.srv.Routes.UpdateAgentSession(context.Background(), ended); err != nil {
		t.Fatal(err)
	}
	x.wantUnknownBearer(t, x.req(http.MethodGet, "/v1/models", x.token, runAgentAddr, ""), "ended session")
}

func TestRunTokenRefusedWhenModuleOff(t *testing.T) {
	x := newRunTokenEnv(t)
	setAgentsSwitch(t, x.settings, false)
	x.wantUnknownBearer(t, x.req(http.MethodGet, "/v1/models", x.token, runAgentAddr, ""), "module off")
}

func TestRunTokenOnlyOnAllowedPaths(t *testing.T) {
	x := newRunTokenEnv(t)
	for _, p := range []string{"/api/portal/chats", "/api/portal/tokens"} {
		x.wantUnknownBearer(t, x.req(http.MethodGet, p, x.token, runAgentAddr, ""), p)
	}
	// The container proxy resolves its bearer through the token store alone (an
	// unknown slug answers 404 before any authentication), so the gate is
	// checked where every run token resolution passes through.
	for _, p := range []string{"/containers/x/", "/acp/x", "/api/portal/chats"} {
		r := httptest.NewRequest(http.MethodGet, p, nil)
		r.RemoteAddr = runAgentAddr + ":1"
		if _, handled, err := x.srv.resolveRunBearer(context.Background(), r, "Bearer "+x.token); !handled || err != auth.ErrBearerRefused {
			t.Fatalf("resolveRunBearer(%s) = handled %v, %v; want a refusal", p, handled, err)
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	r.RemoteAddr = runAgentAddr + ":1"
	if tok, handled, err := x.srv.resolveRunBearer(context.Background(), r, "Bearer "+x.token); !handled || err != nil || tok.ID != "tok_agent_owner" {
		t.Fatalf("resolveRunBearer(/v1/models) = %+v, %v, %v", tok, handled, err)
	}
	if rec := x.req(http.MethodGet, "/v1/models", x.token, runAgentAddr, ""); rec.Code != http.StatusOK {
		t.Fatalf("/v1/models = %d %s", rec.Code, rec.Body.String())
	}
	// The gate is a pure function of the cleaned path.
	for p, want := range map[string]bool{
		"/v1/models": true, "/v1/chat/completions": true, "/mcp": true, "/mcp/files": true, "/vault/v1/x": true,
		"/git/a/b": true, "/broker/x": true,
		"/acp": false, "/acp/x": false, "/api/portal/chats": false, "/containers/x/": false, "/mcpx": false,
		"/v1": false, "/vault/v1": false, "/": false, "": false,
		"/v1/../api/portal/chats": false, "/v1/../acp/x": false, "//api/portal/chats": false,
	} {
		if got := runTokenPathAllowed(p); got != want {
			t.Errorf("runTokenPathAllowed(%q) = %v, want %v", p, got, want)
		}
	}
}

// captureLog swaps the default logger for one writing into the returned
// buffer for the test's duration.
func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// resetForTest forgets every throttled session, so a test that asserts the
// mismatch log line is not silenced by an earlier test (or an earlier -count
// iteration) that refused the same fixture session id within the minute.
func (t *mismatchLogThrottle) resetForTest() {
	t.mu.Lock()
	defer t.mu.Unlock()
	clear(t.last)
}

func TestRunTokenAddressBinding(t *testing.T) {
	runTokenMismatchLog.resetForTest()
	x := newRunTokenEnv(t)
	logs := captureLog(t)

	if rec := x.req(http.MethodGet, "/v1/models", x.token, runAgentAddr, ""); rec.Code != http.StatusOK {
		t.Fatalf("from the agent's address = %d %s", rec.Code, rec.Body.String())
	}
	x.wantUnknownBearer(t, x.req(http.MethodGet, "/v1/models", x.token, runOtherAddr, ""), "from another address")
	if got := logs.String(); !strings.Contains(got, "run_token_address_mismatch") || strings.Contains(got, x.token) {
		t.Fatalf("log = %q, want the reason and never the token", got)
	}

	// Behind a trusted proxy the client address is the forwarded one.
	r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	r.Header.Set("Authorization", "Bearer "+x.token)
	r.RemoteAddr = "10.0.0.5:4711"
	r.Header.Set("X-Forwarded-For", runAgentAddr)
	rec := httptest.NewRecorder()
	x.srv.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("forwarded agent address = %d %s", rec.Code, rec.Body.String())
	}

	// With the template switch off the token works from anywhere.
	off := `{"bind_run_token_address":false}`
	if rec := doJSON(t, x.srv, x.owner, http.MethodPatch, "/api/portal/agents/"+x.template.ID, off); rec.Code != http.StatusOK {
		t.Fatalf("patch = %d %s", rec.Code, rec.Body.String())
	}
	if rec := x.req(http.MethodGet, "/v1/models", x.token, runOtherAddr, ""); rec.Code != http.StatusOK {
		t.Fatalf("unbound token from another address = %d %s", rec.Code, rec.Body.String())
	}
}

// TestMismatchLogThrottleOncePerSession pins the production throttle: a
// second refusal of the same session within the minute logs nothing, another
// session still logs, and only the test reset re-opens the first.
func TestMismatchLogThrottleOncePerSession(t *testing.T) {
	th := &mismatchLogThrottle{last: map[string]time.Time{}}
	logs := captureLog(t)
	count := func() int { return strings.Count(logs.String(), "run_token_address_mismatch") }

	th.log(context.Background(), "ags_a", "/v1/models")
	th.log(context.Background(), "ags_a", "/v1/models")
	if got := count(); got != 1 {
		t.Fatalf("lines after two refusals of one session = %d, want 1", got)
	}
	th.log(context.Background(), "ags_b", "/v1/models")
	if got := count(); got != 2 {
		t.Fatalf("lines after another session = %d, want 2", got)
	}
	th.resetForTest()
	th.log(context.Background(), "ags_a", "/v1/models")
	if got := count(); got != 3 {
		t.Fatalf("lines after the reset = %d, want 3", got)
	}
}

func TestRunTokenUsageAttribution(t *testing.T) {
	x := newRunTokenEnv(t)
	body := `{"model":"qwen-coder","messages":[{"role":"user","content":"hi"}]}`
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+x.token)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(sessionHeaderName, "client-chosen-session")
	r.RemoteAddr = runAgentAddr + ":4711"
	rec := httptest.NewRecorder()
	x.srv.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("chat completion = %d %s", rec.Code, rec.Body.String())
	}
	events := x.srv.Usage.All()
	if len(events) != 1 {
		t.Fatalf("usage events = %d, want 1", len(events))
	}
	e := events[0]
	if e.AgentSessionID != x.sess.ID || e.SessionID != x.sess.ID || e.SessionSource != "agent" {
		t.Fatalf("event session = agent_session_id %q session_id %q source %q, want the session %q / agent", e.AgentSessionID, e.SessionID, e.SessionSource, x.sess.ID)
	}
	if e.TokenID != "tok_agent_owner" || e.UserID != "usr_owner" {
		t.Fatalf("event principal = token %q user %q, want the parent's", e.TokenID, e.UserID)
	}

	// The parent's own request stays unattributed.
	r = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer own-secret")
	r.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	x.srv.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("parent chat completion = %d %s", rec.Code, rec.Body.String())
	}
	for _, e := range x.srv.Usage.All() {
		if e.SessionSource != "agent" && (e.AgentSessionID != "" || e.SessionID == x.sess.ID) {
			t.Fatalf("a parent request was attributed to the session: %+v", e)
		}
	}
}

func TestRunTokenSharesParentLimits(t *testing.T) {
	x := newRunTokenEnv(t)
	p := Principal{Type: routing.PrincipalTypeUser, ID: "usr_owner"}
	fake := newFakePrincipalStore()
	fake.setConfig(p, routing.LimitConfig{RequestQuota: 5, RequestQuotaPeriod: "day"})
	fake.setAggregate(p, 5, 0, 0)
	x.srv.Limiter = NewPrincipalLimiter(fake, PrincipalLimiterOptions{})

	body := `{"model":"qwen-coder","messages":[{"role":"user","content":"hi"}]}`
	if rec := x.req(http.MethodPost, "/v1/chat/completions", "own-secret", runOtherAddr, body); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("parent = %d %s, want 429", rec.Code, rec.Body.String())
	}
	if rec := x.req(http.MethodPost, "/v1/chat/completions", x.token, runAgentAddr, body); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("run token = %d %s, want 429 (the parent's quota)", rec.Code, rec.Body.String())
	}
}

// runTokenPortal answers ResolveRunToken with a fixed principal and
// delegates nothing else.
type runTokenPortal struct {
	portal.API
	tok auth.Token
	rc  portal.RunContext
}

func (p runTokenPortal) ResolveRunToken(_ context.Context, raw string) (auth.Token, portal.RunContext, error) {
	if raw != "opagt_"+strings.Repeat("B", 43) {
		return auth.Token{}, portal.RunContext{}, auth.ErrBearerRefused
	}
	return p.tok, p.rc, nil
}

func TestRunTokenMCPCallAttribution(t *testing.T) {
	calls := routing.NewMemoryStore()
	tokens := auth.NewTokenStore()
	dir := &fakeMCPDirectory{servers: map[string][]routing.McpServer{}}
	parent := auth.Token{ID: "tok_user", UserID: "usr_a", Active: true, Scopes: []string{scopeGatewayUse}, McpAccess: auth.McpAccessAll}
	dir.set("tok_user", mcpTestServer("srv_1", "one", true))
	srv := NewTestServer()
	srv.Tokens = tokens
	attributed := parent
	attributed.AgentSessionID = "ags_" + strings.Repeat("2", 32)
	srv.Portal = runTokenPortal{tok: attributed, rc: portal.RunContext{SessionID: attributed.AgentSessionID, ServerID: "srv_wl"}}
	g, err := mcpgw.New(mcpgw.Options{
		Directory: dir, Calls: calls, Builtins: map[string]mcpgw.Builtin{mcpTestKind: fakeMCPBuiltin{}},
		MaxRequestBodyBytes: srv.imageEditBodyLimit(),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.mcp, srv.mcpDirectory = g, dir
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	call := func(bearer string) int {
		body := `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"one_x","arguments":{},` + mcpRawMeta + `}}`
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", "tools/call")
		req.Header.Set("Mcp-Name", "one_x")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	// 127.0.0.1 is the test client; the fake portal applies no address binding
	// (BindAddress is false), which TestRunTokenAddressBinding covers.
	if code := call("opagt_" + strings.Repeat("B", 43)); code != http.StatusOK {
		t.Fatalf("run token tools/call = %d", code)
	}
	if code := call("opagt_" + strings.Repeat("C", 43)); code != http.StatusUnauthorized {
		t.Fatalf("unknown run token on /mcp = %d, want 401", code)
	}
	rows, err := calls.McpToolCallsByToken(context.Background(), "tok_user", 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("recorded calls = %+v, %v", rows, err)
	}
	if rows[0].AgentSessionID != attributed.AgentSessionID || rows[0].Tool != "x" {
		t.Fatalf("call record = %+v, want the session %q", rows[0], attributed.AgentSessionID)
	}
}

func TestRecentAddrsKeepsAddressesForTenMinutes(t *testing.T) {
	reg := NewAgentStreamRegistry()
	now := time.Now()
	reg.now = func() time.Time { return now }
	a, b := netip.MustParseAddr("198.51.100.1"), netip.MustParseAddr("198.51.100.2")
	ca, cb := &agentStreamConn{addr: a}, &agentStreamConn{addr: b}
	reg.add("srv", ca)
	reg.add("srv", cb)
	if got := reg.RecentAddrs("srv"); len(got) != 2 {
		t.Fatalf("both connected = %v", got)
	}
	reg.remove("srv", ca)
	now = now.Add(9 * time.Minute)
	if got := reg.RecentAddrs("srv"); len(got) != 2 {
		t.Fatalf("a was seen 9 minutes ago and b is connected: %v", got)
	}
	now = now.Add(2 * time.Minute)
	if got := reg.RecentAddrs("srv"); len(got) != 1 || got[0] != b {
		t.Fatalf("after 11 minutes only the live connection counts: %v", got)
	}
	reg.remove("srv", cb)
	now = now.Add(time.Hour)
	if got := reg.RecentAddrs("srv"); len(got) != 0 {
		t.Fatalf("everything is stale: %v", got)
	}
	if got := reg.RecentAddrs("other"); len(got) != 0 {
		t.Fatalf("unknown server = %v", got)
	}
	var nilReg *AgentStreamRegistry
	if got := nilReg.RecentAddrs("srv"); got != nil {
		t.Fatalf("nil registry = %v", got)
	}
}
