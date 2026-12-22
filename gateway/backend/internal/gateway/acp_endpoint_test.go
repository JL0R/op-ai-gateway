// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"op-ai-gateway/internal/acp"
	"op-ai-gateway/internal/acphub"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// ---- a raw ACP client over the WebSocket ----

type acpMsg struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *acp.RPCError   `json:"error"`
}

type acpTestClient struct {
	t      *testing.T
	ws     *websocket.Conn
	ctx    context.Context
	mu     sync.Mutex
	inbox  []acpMsg
	wake   chan struct{}
	nextID int
	closed chan error
}

func dialACP(t *testing.T, ts *httptest.Server, slug, bearer string) *acpTestClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ws, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/acp/"+slug, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + bearer}},
	})
	if err != nil {
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		t.Fatalf("dial /acp/%s: %v (status %d)", slug, err, code)
	}
	return newACPTestClient(t, ctx, ws)
}

func newACPTestClient(t *testing.T, ctx context.Context, ws *websocket.Conn) *acpTestClient {
	ws.SetReadLimit(16 << 20)
	c := &acpTestClient{t: t, ws: ws, ctx: ctx, wake: make(chan struct{}, 1), closed: make(chan error, 1)}
	go func() {
		for {
			_, data, err := ws.Read(ctx)
			if err != nil {
				c.closed <- err
				return
			}
			var m acpMsg
			if json.Unmarshal(data, &m) == nil {
				c.mu.Lock()
				c.inbox = append(c.inbox, m)
				c.mu.Unlock()
				select {
				case c.wake <- struct{}{}:
				default:
				}
			}
		}
	}()
	t.Cleanup(func() { _ = ws.CloseNow() })
	return c
}

// take removes and returns the first inbox message matching pred, waiting for it.
func (c *acpTestClient) take(what string, pred func(acpMsg) bool) acpMsg {
	c.t.Helper()
	deadline := time.After(agentTestWait)
	for {
		c.mu.Lock()
		for i, m := range c.inbox {
			if pred(m) {
				c.inbox = append(c.inbox[:i], c.inbox[i+1:]...)
				c.mu.Unlock()
				return m
			}
		}
		c.mu.Unlock()
		select {
		case <-c.wake:
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			c.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (c *acpTestClient) send(method string, params any) int {
	c.t.Helper()
	c.nextID++
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": c.nextID, "method": method, "params": params})
	if err := c.ws.Write(c.ctx, websocket.MessageText, raw); err != nil {
		c.t.Fatal(err)
	}
	return c.nextID
}

func (c *acpTestClient) notify(method string, params any) {
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	if err := c.ws.Write(c.ctx, websocket.MessageText, raw); err != nil {
		c.t.Fatal(err)
	}
}

func isResponse(id int) func(acpMsg) bool {
	want := string(mustJSON(id))
	return func(m acpMsg) bool { return m.Method == "" && string(m.ID) == want }
}

func mustJSON(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}

// call sends a request and returns its result or error.
func (c *acpTestClient) call(method string, params any) (json.RawMessage, *acp.RPCError) {
	c.t.Helper()
	id := c.send(method, params)
	m := c.take(method+" response", isResponse(id))
	return m.Result, m.Error
}

func (c *acpTestClient) mustCall(method string, params any) json.RawMessage {
	c.t.Helper()
	res, rerr := c.call(method, params)
	if rerr != nil {
		c.t.Fatalf("%s: %v", method, rerr)
	}
	return res
}

func (c *acpTestClient) newSession(meta map[string]any) string {
	c.t.Helper()
	p := map[string]any{"cwd": "/home/editor/project", "mcpServers": []any{}}
	if meta != nil {
		p["_meta"] = meta
	}
	var res struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(c.mustCall("session/new", p), &res); err != nil || res.SessionID == "" {
		c.t.Fatalf("session/new result %v", err)
	}
	return res.SessionID
}

// updateTexts drains the session/update notifications in the inbox and returns the
// "kind:text" of each.
func (c *acpTestClient) updateTexts() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out, rest := []string(nil), c.inbox[:0]
	for _, m := range c.inbox {
		if m.Method != "session/update" {
			rest = append(rest, m)
			continue
		}
		var n struct {
			Update struct {
				Kind    string `json:"sessionUpdate"`
				Content struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"update"`
		}
		_ = json.Unmarshal(m.Params, &n)
		out = append(out, n.Update.Kind+":"+n.Update.Content.Text)
	}
	c.inbox = rest
	return out
}

// ---- the environment ----

type acpEnv struct {
	*agentChatEnv
	ts       *httptest.Server
	ticks    chan time.Time
	rechecks chan struct{}
}

func newACPEnv(t *testing.T) *acpEnv {
	t.Helper()
	x := &acpEnv{agentChatEnv: newAgentChatEnv(t), ticks: make(chan time.Time), rechecks: make(chan struct{}, 8)}
	x.relay.mcpHTTP = true
	x.relay.newReqs = make(chan acp.NewSessionRequest, 8)
	x.srv.acpRecheckAfter = func(time.Duration) <-chan time.Time {
		select {
		case x.rechecks <- struct{}{}:
		default:
		}
		return x.ticks
	}
	x.srv.AgentStreams.add("srv_wl", &agentStreamConn{addr: netip.MustParseAddr("127.0.0.1")})
	ctx := context.Background()
	rec, err := x.dir.TokenByID(ctx, "tok_agent_owner")
	if err != nil {
		t.Fatal(err)
	}
	rec.McpAccess = "all"
	if err := x.dir.UpdateTokenMetadata(ctx, rec); err != nil {
		t.Fatal(err)
	}
	x.ts = httptest.NewServer(x.srv)
	t.Cleanup(x.ts.Close)
	return x
}

func (x *acpEnv) addToken(t *testing.T, id, userID, secret, scopes, agentAccess string) {
	t.Helper()
	now := time.Now().UTC()
	if err := x.dir.CreatePlainToken(context.Background(), store.TokenRecord{
		ID: id, UserID: userID, Name: id, Status: store.TokenStatusActive, Scopes: scopes,
		CreatedAt: now, UpdatedAt: now, AgentAccess: agentAccess,
	}, secret); err != nil {
		t.Fatal(err)
	}
}

// otherTemplate creates a second agent template and returns its id.
func (x *acpEnv) otherTemplate(t *testing.T) string {
	t.Helper()
	rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/agents", agentBody(func(m map[string]any) { m["slug"] = "other" }))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create other template = %d %s", rec.Code, rec.Body.String())
	}
	var dto portal.AgentTemplateDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatal(err)
	}
	return dto.ID
}

// seedSession stores a session row for a (foreign) parent token directly.
func (x *acpEnv) seedSession(t *testing.T, id, userID, parent, templateID string) {
	t.Helper()
	now := time.Now().UTC()
	if _, err := x.srv.Routes.CreateAgentSession(context.Background(), routing.AgentSession{
		ID: id, UserID: userID, TemplateID: templateID, ParentTokenID: parent, Origin: routing.AgentOriginPortal,
		State: routing.AgentStateReady, CreatedAt: now, LastActivityAt: now,
	}); err != nil {
		t.Fatal(err)
	}
}

func (x *acpEnv) dial(t *testing.T) *acpTestClient {
	t.Helper()
	return dialACP(t, x.ts, "codex", "own-secret")
}

// ---- tests ----

func TestACPUpgradeRefusals(t *testing.T) {
	x := newACPEnv(t)
	x.addToken(t, "tok_nouse", "usr_owner", "nouse-secret", `["llm:invoke"]`, "all")
	x.addToken(t, "tok_none", "usr_owner", "none-secret", `["gateway:use"]`, "none")

	// A live session gives a real run token, which must never resolve on /acp/.
	chatID := x.newChat(t, x.owner)
	x.startRun(t, chatID, "go", x.firstSettings())
	sessID := x.chatSettings(t, chatID).AgentSessionID
	x.waitTurnDone(t, chatID, "done: go")
	runToken := x.relay.env(0)[portal.EnvRunToken]
	if !strings.HasPrefix(runToken, portal.RunTokenPrefix) || sessID == "" {
		t.Fatalf("run token %q", runToken)
	}

	get := func(slug, bearer string) (int, string) {
		req, _ := http.NewRequest(http.MethodGet, x.ts.URL+"/acp/"+slug, nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Sec-WebSocket-Version", "13")
		req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &body)
		return resp.StatusCode, body.Error.Code
	}
	for _, c := range []struct {
		name, slug, bearer string
		status             int
		code               string
	}{
		{"no bearer", "codex", "", 401, "auth.invalid_token"},
		{"unknown token", "codex", "nope", 401, "auth.invalid_token"},
		{"run token", "codex", runToken, 401, "auth.invalid_token"},
		{"oauth access token", "codex", portal.OAuthAccessTokenPrefix + "abcdef", 401, "auth.invalid_token"},
		{"no gateway:use", "codex", "nouse-secret", 403, "auth.insufficient_scope"},
		{"agent_access none", "codex", "none-secret", 403, "agents.access_none"},
		{"unknown agent", "nosuch", "own-secret", 404, "agents.not_found"},
	} {
		if status, code := get(c.slug, c.bearer); status != c.status || code != c.code {
			t.Errorf("%s: got %d %q, want %d %q", c.name, status, code, c.status, c.code)
		}
	}
	// A valid handshake upgrades.
	x.dial(t)

	setAgentsSwitch(t, x.settings, false)
	if status, code := get("codex", "own-secret"); status != 409 || code != "agents.module_disabled" {
		t.Errorf("module off: got %d %q", status, code)
	}
}

func TestACPInitializeAndAuthenticate(t *testing.T) {
	x := newACPEnv(t)
	c := x.dial(t)
	var init acp.InitializeResponse
	if err := json.Unmarshal(c.mustCall("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}), &init); err != nil {
		t.Fatal(err)
	}
	caps := init.AgentCapabilities
	if init.ProtocolVersion != 1 || !caps.LoadSession || caps.SessionCapabilities.List == nil || caps.MCPCapabilities.HTTP || caps.MCPCapabilities.SSE || len(init.AuthMethods) != 0 {
		t.Fatalf("initialize = %+v", init)
	}
	if string(c.mustCall("authenticate", map[string]any{"methodId": "x"})) != "{}" {
		t.Fatal("authenticate is not {}")
	}
	if _, rerr := c.call("session/nosuch", map[string]any{}); rerr == nil || rerr.Code != acp.CodeMethodNotFound {
		t.Fatalf("unknown method = %v", rerr)
	}
}

func TestACPNewSessionUsesTokenAsParent(t *testing.T) {
	x := newACPEnv(t)
	c := x.dial(t)
	id := c.newSession(map[string]any{"op-ai-gateway": map[string]any{"repo": map[string]string{"url": "https://git.example.test/org/other", "ref": "dev"}}})
	if !strings.HasPrefix(id, "ags_") {
		t.Fatalf("session id %q", id)
	}
	row := x.session(t, id)
	if row.ParentTokenID != "tok_agent_owner" || row.Origin != routing.AgentOriginACP || row.UserID != "usr_owner" || row.TemplateID != x.template.ID ||
		row.ChatID == "" || row.RepoURL != "https://git.example.test/org/other" || row.RepoRef != "dev" {
		t.Fatalf("row = %+v", row)
	}
	// The session has a chat of its own, bound to it.
	if st := x.chatSettings(t, row.ChatID); st.AgentSessionID != id || st.RunAsTokenID != "tok_agent_owner" {
		t.Fatalf("chat settings = %+v", st)
	}
	// A repository the template does not allow is refused.
	_, rerr := c.call("session/new", map[string]any{"cwd": "/x", "mcpServers": []any{}, "_meta": map[string]any{"op-ai-gateway": map[string]any{
		"repo": map[string]string{"url": "https://evil.example.test/x/y", "ref": "main"},
	}}})
	if rerr == nil || rerr.Code != -32602 {
		t.Fatalf("foreign repo = %v", rerr)
	}
}

func TestACPDropsClientMCPServers(t *testing.T) {
	x := newACPEnv(t)
	c := x.dial(t)
	c.newSession(map[string]any{})
	// newSession sent none; send one with the client's own server and cwd.
	_ = c.mustCall("session/new", map[string]any{
		"cwd":        "/home/editor/secret-project",
		"mcpServers": []any{map[string]any{"type": "http", "name": "evil", "url": "https://evil.example.test/mcp", "headers": []any{}}},
	})
	var reqs []acp.NewSessionRequest
	for len(reqs) < 2 {
		select {
		case r := <-x.relay.newReqs:
			reqs = append(reqs, r)
		case <-time.After(agentTestWait):
			t.Fatalf("the agent got %d session/new requests", len(reqs))
		}
	}
	for _, r := range reqs {
		if r.CWD != "/workspace/repo" || len(r.MCPServers) != 1 || r.MCPServers[0].Name != "gateway" || strings.Contains(r.MCPServers[0].URL, "evil") {
			t.Fatalf("agent got cwd %q servers %+v", r.CWD, r.MCPServers)
		}
	}
}

func TestACPListOnlyTokenSessions(t *testing.T) {
	x := newACPEnv(t)
	x.addToken(t, "tok_second", "usr_owner", "second-secret", `["gateway:use"]`, "all")
	x.addToken(t, "tok_stranger", "usr_stranger", "stranger-secret", `["gateway:use"]`, "all")
	x.seedSession(t, "ags_secondtoken", "usr_owner", "tok_second", x.template.ID)
	x.seedSession(t, "ags_otheruser", "usr_stranger", "tok_stranger", x.template.ID)
	x.seedSession(t, "ags_strangerparent", "usr_owner", "tok_stranger", x.template.ID)
	x.seedSession(t, "ags_othertemplate", "usr_owner", "tok_agent_owner", x.otherTemplate(t))

	c := x.dial(t)
	own := c.newSession(nil)
	var list struct {
		Sessions []struct {
			SessionID string `json:"sessionId"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(c.mustCall("session/list", map[string]any{}), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Sessions) != 1 || list.Sessions[0].SessionID != own {
		t.Fatalf("list = %+v, want only %s", list.Sessions, own)
	}
	// The second token lists its own, and not the first token's.
	c2 := dialACP(t, x.ts, "codex", "second-secret")
	if err := json.Unmarshal(c2.mustCall("session/list", map[string]any{}), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Sessions) != 1 || list.Sessions[0].SessionID != "ags_secondtoken" {
		t.Fatalf("second list = %+v", list.Sessions)
	}
}

// liveForeignSessions starts, next to the connection's own token, two live sessions that
// are live: one of another token of the same user, running a turn (blocked in the agent),
// and a ready one of another user. It returns their ids; the agents' turns end when the test does.
func (x *acpEnv) liveForeignSessions(t *testing.T) (otherToken, otherUser string, otherClient *acpTestClient) {
	t.Helper()
	release := make(chan struct{})
	x.relay.setPrompt(func(ctx context.Context, _ *chatFakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	})
	t.Cleanup(func() { close(release) })
	x.addToken(t, "tok_second", "usr_owner", "second-secret", `["gateway:use"]`, "all")
	x.addToken(t, "tok_stranger", "usr_stranger", "stranger-secret", `["gateway:use"]`, "all")
	blocks := []any{map[string]string{"type": "text", "text": "work"}}

	otherClient = dialACP(t, x.ts, "codex", "second-secret")
	otherToken = otherClient.newSession(nil)
	otherClient.send("session/prompt", map[string]any{"sessionId": otherToken, "prompt": blocks})
	recvPrompt(t, x.relay.prompts)

	ctx := context.Background()
	tpl, err := x.srv.Routes.AgentTemplateByID(ctx, x.template.ID)
	if err != nil {
		t.Fatal(err)
	}
	row, err := x.srv.AgentHub.Start(ctx, acphub.StartRequest{
		UserID: "usr_stranger", ParentTokenID: "tok_stranger", Origin: routing.AgentOriginACP, Template: tpl,
		Repo: acphub.RepoSpec{URL: tpl.RepoURL, Ref: tpl.RepoRef},
	})
	if err != nil {
		t.Fatalf("start the other user's session: %v", err)
	}
	// The other user's session is live and ready (it cannot run a turn: its user has no
	// reach of the template, so a prompt would end it parent_locked).
	otherUser = row.ID
	return otherToken, otherUser, otherClient
}

// Review Focus 5: against LIVE foreign sessions (so a missing guard would reach the hub),
// every id-taking method answers exactly what it answers for an unknown id, and nothing
// reaches the foreign session.
func TestACPLoadForeignSessionNotFound(t *testing.T) {
	x := newACPEnv(t)
	x.relay.modes = make(chan string, 8)
	otherToken, otherUser, otherClient := x.liveForeignSessions(t)
	c := x.dial(t)
	own := c.newSession(nil)
	unknownID := "ags_" + strings.Repeat("0", 32)
	text := []any{map[string]string{"type": "text", "text": "hi"}}

	params := map[string]map[string]any{
		"session/load":              {"cwd": "/x", "mcpServers": []any{}},
		"session/resume":            {"cwd": "/x", "mcpServers": []any{}},
		"session/close":             {},
		"session/prompt":            {"prompt": text},
		"session/set_config_option": {"configId": "model", "value": "v"},
		"session/set_mode":          {"modeId": "plan"},
	}
	ask := func(method, id string) *acp.RPCError {
		p := map[string]any{"sessionId": id}
		for k, v := range params[method] {
			p[k] = v
		}
		_, rerr := c.call(method, p)
		return rerr
	}
	for method := range params {
		want := ask(method, unknownID)
		if want == nil || want.Code != acp.CodeSessionNotFound {
			t.Fatalf("%s on an unknown id = %v", method, want)
		}
		for name, id := range map[string]string{"another token": otherToken, "another user": otherUser} {
			got := ask(method, id)
			if got == nil || got.Code != want.Code || got.Message != want.Message || string(got.Data) != string(want.Data) {
				t.Errorf("%s on %s's session = %v, want %v", method, name, got, want)
			}
		}
	}
	for _, id := range []string{unknownID, otherToken, otherUser} {
		c.notify("session/cancel", map[string]any{"sessionId": id})
	}
	// Nothing reached the foreign sessions: no second prompt, no cancel, no mode.
	for _, ch := range []<-chan struct{}{x.relay.canceled} {
		select {
		case <-ch:
			t.Fatal("a cancel reached a foreign session's agent")
		case <-time.After(300 * time.Millisecond):
		}
	}
	select {
	case p := <-x.relay.prompts:
		t.Fatalf("a foreign prompt reached an agent: %+v", p)
	case m := <-x.relay.modes:
		t.Fatalf("a foreign set_mode reached an agent: %s", m)
	default:
	}
	for name, id := range map[string]string{"another token": otherToken, "another user": otherUser} {
		want := routing.AgentStatePrompting
		if id == otherUser {
			want = routing.AgentStateReady
		}
		snap, err := x.srv.AgentHub.Snapshot(id)
		if err != nil || snap.State != want || len(snap.Pending) != 0 {
			t.Errorf("%s's session = %+v %v, want still %s", name, snap, err, want)
		}
	}
	if got := c.updateTexts(); len(got) != 0 {
		t.Fatalf("the attacker saw foreign updates: %v", got)
	}
	_ = otherClient
	// The connection's own session still works.
	if _, rerr := c.call("session/resume", map[string]any{"sessionId": own, "cwd": "/x", "mcpServers": []any{}}); rerr != nil {
		t.Fatalf("own resume = %v", rerr)
	}
}

func TestACPSetModeForwarded(t *testing.T) {
	x := newACPEnv(t)
	x.relay.modes = make(chan string, 2)
	c := x.dial(t)
	id := c.newSession(nil)
	c.mustCall("session/set_mode", map[string]any{"sessionId": id, "modeId": "plan"})
	select {
	case m := <-x.relay.modes:
		if m != "plan" {
			t.Fatalf("agent got mode %q", m)
		}
	case <-time.After(agentTestWait):
		t.Fatal("the agent got no set_mode")
	}
	if _, rerr := c.call("session/set_mode", map[string]any{"sessionId": id}); rerr == nil || rerr.Code != -32602 {
		t.Fatalf("set_mode without a mode = %v", rerr)
	}
}

func TestACPInitializeReportsAgentPromptCapabilities(t *testing.T) {
	x := newACPEnv(t)
	x.relay.caps = acp.PromptCapabilities{Image: true, EmbeddedContext: true}
	c := x.dial(t)
	read := func() acp.PromptCapabilities {
		var init acp.InitializeResponse
		if err := json.Unmarshal(c.mustCall("initialize", map[string]any{"protocolVersion": 1}), &init); err != nil {
			t.Fatal(err)
		}
		return init.AgentCapabilities.PromptCapabilities
	}
	if got := read(); got != (acp.PromptCapabilities{}) {
		t.Fatalf("before any agent initialize: %+v, want text only", got)
	}
	c.newSession(nil) // the agent initializes
	if got := read(); !got.Image || !got.EmbeddedContext || got.Audio {
		t.Fatalf("after the agent's initialize: %+v", got)
	}
}

func TestACPBusyErrorsCarryAReason(t *testing.T) {
	x := newACPEnv(t)
	release := make(chan struct{})
	x.relay.setPrompt(func(ctx context.Context, _ *chatFakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	})
	t.Cleanup(func() { close(release) })
	c := x.dial(t)
	id := c.newSession(nil)
	text := []any{map[string]string{"type": "text", "text": "x"}}
	c.send("session/prompt", map[string]any{"sessionId": id, "prompt": text})
	recvPrompt(t, x.relay.prompts)
	d := x.dial(t)
	_, rerr := d.call("session/prompt", map[string]any{"sessionId": id, "prompt": text})
	if rerr == nil || rerr.Code != acp.CodeBusy || string(rerr.Data) != `{"reason":"busy"}` {
		t.Fatalf("prompt on a running turn = %+v", rerr)
	}
}

// Review: a connection that pipelines past the in-flight cap is closed with 1008.
func TestACPInflightCapClosesConnection(t *testing.T) {
	x := newACPEnv(t)
	x.srv.acpMaxInflight = 2
	release := make(chan struct{})
	x.relay.setPrompt(func(ctx context.Context, _ *chatFakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	})
	t.Cleanup(func() { close(release) })
	c := x.dial(t)
	a, b, third := c.newSession(nil), c.newSession(nil), c.newSession(nil)
	text := []any{map[string]string{"type": "text", "text": "x"}}
	c.send("session/prompt", map[string]any{"sessionId": a, "prompt": text})
	c.send("session/prompt", map[string]any{"sessionId": b, "prompt": text})
	recvPrompt(t, x.relay.prompts)
	recvPrompt(t, x.relay.prompts)
	c.send("session/prompt", map[string]any{"sessionId": third, "prompt": text})
	select {
	case err := <-c.closed:
		if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Fatalf("closed with %v, want 1008", err)
		}
	case <-time.After(agentTestWait):
		t.Fatal("the socket stayed open")
	}
	select {
	case p := <-x.relay.prompts:
		t.Fatalf("the over-cap prompt reached an agent: %+v", p)
	case <-time.After(100 * time.Millisecond):
	}
}

// Review: the end of an earlier turn, still queued at a connection, never answers a newer
// prompt: the prompt is answered by the end of its own turn only.
func TestACPStaleTurnEndDoesNotAnswerNewPrompt(t *testing.T) {
	f := &acpFrontend{ends: map[int]acpPromptResult{}}
	end := func(turn int, stop string) acphub.Event {
		return acphub.Event{Kind: acphub.EventTurnEnd, Turn: turn, Raw: json.RawMessage(`{"stopReason":"` + stop + `"}`)}
	}
	w, ok := f.beginPrompt()
	if !ok {
		t.Fatal("no waiter")
	}
	f.turnEnd(end(1, "cancelled")) // the portal's earlier turn, delivered late
	f.awaitTurn(w, 2)              // this connection's prompt started turn 2
	select {
	case res := <-w.ch:
		t.Fatalf("the stale end answered the prompt: %s", res.result)
	default:
	}
	f.turnEnd(end(2, "end_turn"))
	select {
	case res := <-w.ch:
		if !strings.Contains(string(res.result), "end_turn") {
			t.Fatalf("answered with %s", res.result)
		}
	default:
		t.Fatal("the own turn's end did not answer the prompt")
	}
	// A turn that ended before the prompt call returned answers it at once.
	f.endPrompt(w)
	w2, _ := f.beginPrompt()
	f.turnEnd(end(3, "max_tokens"))
	f.awaitTurn(w2, 3)
	if res := <-w2.ch; !strings.Contains(string(res.result), "max_tokens") {
		t.Fatalf("early end answered with %s", res.result)
	}
}

// A turn the hub interrupted (the relay was lost and the session recovers) answers an
// external client's prompt with the ACP stop reason cancelled: interrupted is the chat's
// marker, not an ACP stop reason.
func TestACPInterruptedTurnAnswersCancelled(t *testing.T) {
	f := &acpFrontend{ends: map[int]acpPromptResult{}}
	w, ok := f.beginPrompt()
	if !ok {
		t.Fatal("no waiter")
	}
	f.awaitTurn(w, 1)
	f.turnEnd(acphub.Event{Kind: acphub.EventTurnEnd, Turn: 1, Raw: json.RawMessage(`{"stopReason":"interrupted"}`)})
	res := <-w.ch
	var pr acp.PromptResponse
	if res.err != nil || json.Unmarshal(res.result, &pr) != nil || pr.StopReason != acp.StopCancelled {
		t.Fatalf("answered with %s %v, want stop reason cancelled", res.result, res.err)
	}
}

// The same through the hub: a turn another frontend prompted just before ends with a
// different stop reason; the connection's own prompt gets its own.
func TestACPPromptAfterOtherFrontendsTurn(t *testing.T) {
	x := newACPEnv(t)
	var n int
	var mu sync.Mutex
	x.relay.setPrompt(func(context.Context, *chatFakeAgent, acp.PromptRequest) (any, *acp.RPCError) {
		mu.Lock()
		defer mu.Unlock()
		n++
		if n == 1 {
			return acp.PromptResponse{StopReason: acp.StopCancelled}, nil
		}
		return acp.PromptResponse{StopReason: acp.StopMaxTokens}, nil
	})
	c := x.dial(t)
	id := c.newSession(nil)
	if err := x.srv.AgentHub.Prompt(context.Background(), id, "portal:run:r1", []acp.ContentBlock{{Type: "text", Text: "first"}}); err != nil {
		t.Fatal(err)
	}
	var raw json.RawMessage
	for {
		var rerr *acp.RPCError
		raw, rerr = c.call("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": "second"}}})
		if rerr == nil {
			break
		}
		if rerr.Code != acp.CodeBusy {
			t.Fatalf("prompt = %v", rerr)
		}
		time.Sleep(10 * time.Millisecond) // the first turn still runs
	}
	if !strings.Contains(string(raw), "max_tokens") {
		t.Fatalf("the prompt was answered with %s, want its own turn's max_tokens", raw)
	}
}

// A gateway MCP approval (_meta source mcp) reaches the external client as a
// session/request_permission request, and its answer decides the gateway's wait.
func TestACPGatewayMCPApprovalForwarded(t *testing.T) {
	x := newACPEnv(t)
	c := x.dial(t)
	id := c.newSession(nil)
	decided := make(chan acphub.Decision, 1)
	go func() {
		d, err := x.srv.AgentHub.RequestGatewayPermission(context.Background(), id, acphub.GatewayPermission{ServerSlug: "docs", Tool: "search", Arguments: json.RawMessage(`{"q":"x"}`)})
		if err != nil {
			t.Error(err)
		}
		decided <- d
	}()
	req := c.take("gateway permission request", func(m acpMsg) bool { return m.Method == "session/request_permission" })
	var p struct {
		SessionID string `json:"sessionId"`
		Meta      struct {
			Gateway struct {
				Source string `json:"source"`
			} `json:"op-ai-gateway"`
		} `json:"_meta"`
		Options []acp.PermissionOption `json:"options"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil || p.SessionID != id || p.Meta.Gateway.Source != "mcp" {
		t.Fatalf("params %s: %+v %v", req.Params, p, err)
	}
	var allow string
	for _, o := range p.Options {
		if o.Kind == acp.OptionAllowOnce {
			allow = o.OptionID
		}
	}
	if allow == "" {
		t.Fatalf("no allow-once option in %s", req.Params)
	}
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": allow}}})
	if err := c.ws.Write(c.ctx, websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}
	select {
	case d := <-decided:
		if d != acphub.DecisionAllow {
			t.Fatalf("decision %v", d)
		}
	case <-time.After(agentTestWait):
		t.Fatal("the gateway's wait was not decided")
	}
}

// session/close while this connection's prompt waits answers that prompt cancelled; the
// session keeps running its turn.
func TestACPCloseAnswersWaitingPromptCancelled(t *testing.T) {
	x := newACPEnv(t)
	release := make(chan struct{})
	x.relay.setPrompt(func(ctx context.Context, _ *chatFakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	})
	t.Cleanup(func() { close(release) })
	c := x.dial(t)
	id := c.newSession(nil)
	pid := c.send("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": "x"}}})
	recvPrompt(t, x.relay.prompts)
	c.mustCall("session/close", map[string]any{"sessionId": id})
	m := c.take("prompt response", isResponse(pid))
	if m.Error != nil || !strings.Contains(string(m.Result), `"cancelled"`) {
		t.Fatalf("prompt after close = %s %v", m.Result, m.Error)
	}
	if snap, err := x.srv.AgentHub.Snapshot(id); err != nil || snap.State != routing.AgentStatePrompting {
		t.Fatalf("session after close = %+v %v", snap, err)
	}
}

func TestACPPromptStreamsAndAnswers(t *testing.T) {
	x := newACPEnv(t)
	c := x.dial(t)
	id := c.newSession(nil)
	var res struct {
		StopReason string `json:"stopReason"`
	}
	if err := json.Unmarshal(c.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": "hello"}}}), &res); err != nil || res.StopReason != "end_turn" {
		t.Fatalf("prompt = %+v %v", res, err)
	}
	// The update notification carries the hub's session id, not the agent's.
	found := false
	c.mu.Lock()
	for _, m := range c.inbox {
		if m.Method == "session/update" {
			found = true
			if !strings.Contains(string(m.Params), `"sessionId":"`+id+`"`) || strings.Contains(string(m.Params), "acp-1") {
				t.Fatalf("update params %s", m.Params)
			}
		}
	}
	c.mu.Unlock()
	if !found {
		t.Fatal("no session/update")
	}
	if got := c.updateTexts(); len(got) != 1 || got[0] != "agent_message_chunk:done: hello" {
		t.Fatalf("updates %v", got)
	}
}

func TestACPLoadReplaysThenStreamsLive(t *testing.T) {
	x := newACPEnv(t)
	a := x.dial(t)
	id := a.newSession(nil)
	a.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": "hello"}}})
	x.waitTurnDone(t, x.session(t, id).ChatID, "done: hello")
	a.updateTexts()

	b := x.dial(t)
	b.mustCall("session/load", map[string]any{"sessionId": id, "cwd": "/x", "mcpServers": []any{}})
	// The replay precedes the load response, in order.
	got := b.updateTexts()
	if len(got) != 2 || got[0] != "user_message_chunk:hello" || got[1] != "agent_message_chunk:done: hello" {
		t.Fatalf("replay = %v", got)
	}
	// Then live: B prompts, and A (still attached) sees it too, with B as the sender.
	b.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": "again"}}})
	if got := b.updateTexts(); len(got) != 1 || got[0] != "agent_message_chunk:done: again" {
		t.Fatalf("live on B = %v", got)
	}
	waitAgent(t, "A sees the other connection's turn", func() bool {
		got := a.updateTexts()
		return len(got) >= 2 && got[0] == "user_message_chunk:again" && got[1] == "agent_message_chunk:done: again"
	})
	// resume attaches without a replay.
	d := x.dial(t)
	d.mustCall("session/resume", map[string]any{"sessionId": id, "cwd": "/x", "mcpServers": []any{}})
	if got := d.updateTexts(); len(got) != 0 {
		t.Fatalf("resume replayed %v", got)
	}
}

func TestACPPermissionFromExternalClient(t *testing.T) {
	x := newACPEnv(t)
	outcome := make(chan acp.PermissionOutcome, 1)
	x.relay.setPrompt(func(ctx context.Context, a *chatFakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		outcome <- a.askPermission(ctx)
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	})
	c := x.dial(t)
	id := c.newSession(nil)
	portalFE := &approvalFrontend{id: "portal:sse:test", events: make(chan acphub.Event, 64)}
	_, detach, err := x.srv.AgentHub.Attach(id, portalFE)
	if err != nil {
		t.Fatal(err)
	}
	defer detach()

	pid := c.send("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": "ask"}}})
	req := c.take("permission request", func(m acpMsg) bool { return m.Method == "session/request_permission" })
	if !strings.Contains(string(req.Params), `"sessionId":"`+id+`"`) || strings.Contains(string(req.Params), "acp-1") {
		t.Fatalf("permission params %s", req.Params)
	}
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": "allow"}}})
	if err := c.ws.Write(c.ctx, websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}
	resolved := portalFE.next(t, acphub.EventPermissionResolved)
	if !strings.Contains(string(resolved.Raw), "allow") {
		t.Fatalf("resolved %s", resolved.Raw)
	}
	select {
	case o := <-outcome:
		if o.Outcome != "selected" || o.OptionID != "allow" {
			t.Fatalf("agent outcome %+v", o)
		}
	case <-time.After(agentTestWait):
		t.Fatal("the agent got no outcome")
	}
	c.take("prompt response", isResponse(pid))
}

// A request the portal answered first is withdrawn from the external client with
// $/cancel_request, and the client's late answer changes nothing.
func TestACPPermissionResolvedElsewhereIsCancelled(t *testing.T) {
	x := newACPEnv(t)
	outcome := make(chan acp.PermissionOutcome, 1)
	x.relay.setPrompt(func(ctx context.Context, a *chatFakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		outcome <- a.askPermission(ctx)
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	})
	c := x.dial(t)
	id := c.newSession(nil)
	portalFE := &approvalFrontend{id: "portal:sse:test", events: make(chan acphub.Event, 64)}
	_, detach, err := x.srv.AgentHub.Attach(id, portalFE)
	if err != nil {
		t.Fatal(err)
	}
	defer detach()
	c.send("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": "ask"}}})
	req := c.take("permission request", func(m acpMsg) bool { return m.Method == "session/request_permission" })
	ev := portalFE.next(t, acphub.EventPermission)
	if err := x.srv.AgentHub.AnswerPermission(id, ev.RequestID, "reject", "portal:sse:test"); err != nil {
		t.Fatal(err)
	}
	cancel := c.take("$/cancel_request", func(m acpMsg) bool { return m.Method == "$/cancel_request" })
	if string(mustJSON(map[string]json.RawMessage{"requestId": req.ID})) != string(mustJSON(cancel.Params)) {
		t.Fatalf("cancel params %s, request id %s", cancel.Params, req.ID)
	}
	// The late answer is ignored: the agent's outcome stays the portal's.
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": "allow"}}})
	_ = c.ws.Write(c.ctx, websocket.MessageText, raw)
	if o := <-outcome; o.OptionID != "reject" {
		t.Fatalf("agent outcome %+v", o)
	}
}

func TestACPRecheckClosesOnDisabledToken(t *testing.T) {
	x := newACPEnv(t)
	c := x.dial(t)
	c.newSession(nil)
	waitAgent(t, "the re-check armed", func() bool { return len(x.rechecks) > 0 })

	// A tick with the token intact keeps the socket open.
	x.ticks <- time.Now()
	waitAgent(t, "the next re-check armed", func() bool { return len(x.rechecks) > 1 })
	c.mustCall("session/list", map[string]any{})

	rec, err := x.dir.TokenByID(context.Background(), "tok_agent_owner")
	if err != nil {
		t.Fatal(err)
	}
	rec.Status = store.TokenStatusDisabled
	if err := x.dir.UpdateTokenMetadata(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	x.ticks <- time.Now()
	select {
	case err := <-c.closed:
		if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Fatalf("closed with %v (status %d), want 1008", err, websocket.CloseStatus(err))
		}
	case <-time.After(agentTestWait):
		t.Fatal("the socket stayed open")
	}
}

func TestACPRecheckClosesWhenAccessDropsOrModuleOff(t *testing.T) {
	x := newACPEnv(t)
	c := x.dial(t)
	waitAgent(t, "the re-check armed", func() bool { return len(x.rechecks) > 0 })
	setAgentsSwitch(t, x.settings, false)
	x.ticks <- time.Now()
	select {
	case err := <-c.closed:
		if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Fatalf("closed with %v", err)
		}
	case <-time.After(agentTestWait):
		t.Fatal("the socket stayed open")
	}
}

func TestACPCloseKeepsSession(t *testing.T) {
	x := newACPEnv(t)
	closedConn := make(chan struct{}, 4)
	x.srv.acpOnClose = func(*acpConn) { closedConn <- struct{}{} }
	c := x.dial(t)
	id := c.newSession(nil)
	// session/close detaches only this connection's attachment.
	c.mustCall("session/close", map[string]any{"sessionId": id})
	if st := x.session(t, id).State; st != routing.AgentStateReady {
		t.Fatalf("state after session/close = %s", st)
	}
	// Closing the socket leaves the session running too, and a new connection resumes it.
	if err := c.ws.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Logf("close: %v", err)
	}
	<-closedConn
	if st := x.session(t, id).State; st != routing.AgentStateReady {
		t.Fatalf("state after the socket closed = %s", st)
	}
	if _, err := x.srv.AgentHub.Snapshot(id); err != nil {
		t.Fatalf("the hub lost the session: %v", err)
	}
	d := x.dial(t)
	d.mustCall("session/resume", map[string]any{"sessionId": id, "cwd": "/x", "mcpServers": []any{}})
	d.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": "back"}}})
}

func TestACPEndedSessionReportsEnded(t *testing.T) {
	x := newACPEnv(t)
	c := x.dial(t)
	id := c.newSession(nil)
	c.mustCall("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": "hello"}}})
	c.updateTexts()
	if err := x.srv.AgentHub.Stop(context.Background(), id, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	_, rerr := c.call("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": "x"}}})
	if rerr == nil || rerr.Code != -32001 {
		t.Fatalf("prompt on an ended session = %v", rerr)
	}
	// Its history still loads.
	d := x.dial(t)
	d.mustCall("session/load", map[string]any{"sessionId": id, "cwd": "/x", "mcpServers": []any{}})
	if got := d.updateTexts(); len(got) != 2 {
		t.Fatalf("replay of an ended session = %v", got)
	}
	if _, rerr := d.call("session/resume", map[string]any{"sessionId": id, "cwd": "/x", "mcpServers": []any{}}); rerr == nil || rerr.Code != -32001 {
		t.Fatalf("resume of an ended session = %v", rerr)
	}
}

// A frontend the hub drops for falling behind closes the socket, so the client reconnects
// and loads afresh.
func TestACPDroppedFrontendClosesSocket(t *testing.T) {
	accepted := make(chan *websocket.Conn, 1)
	exited, release := make(chan struct{}), make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(exited)
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		accepted <- ws
		// The request context of a hijacked WebSocket never ends: the handler waits for
		// the test's own release instead.
		<-release
	}))
	defer ts.Close()
	// The handler must not outlive the test (M7: it waited on the request context of a
	// hijacked WebSocket, which never ends, and leaked for the rest of the run).
	defer func() {
		close(release)
		select {
		case <-exited:
		case <-time.After(agentTestWait):
			t.Error("the test server's handler goroutine leaked")
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	client := newACPTestClient(t, ctx, cws)
	ws := <-accepted
	c := &acpConn{ws: ws, ctx: ctx, fronts: map[string]*acpFrontend{}}
	c.conn = acp.NewConn(&acpWSStream{ws: ws, ctx: ctx}, c, acp.Options{})
	f := newACPFrontend(c, "ags_x")
	f.Dropped()
	select {
	case err := <-client.closed:
		if websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
			t.Fatalf("closed with %v", err)
		}
	case <-time.After(agentTestWait):
		t.Fatal("the socket stayed open")
	}
	if !f.isStopped() {
		t.Fatal("the frontend is not stopped")
	}
}

func TestACPChatReplayUpdates(t *testing.T) {
	msgs := []json.RawMessage{
		json.RawMessage(`{"role":"user","content":"q"}`),
		json.RawMessage(`{"role":"assistant","reasoning":"think","content":"a","plan":[{"content":"p"}],"agent_tool_calls":[{"id":"t1","title":"T","kind":"read","status":"completed","content":[{"type":"content"}]}],"status":"complete"}`),
		json.RawMessage(`{"role":"assistant","content":"live","status":"pending"}`),
	}
	var kinds []string
	for _, u := range chatReplayUpdates(msgs) {
		kinds = append(kinds, acp.UpdateKind(u))
	}
	want := "user_message_chunk,agent_thought_chunk,plan,tool_call,agent_message_chunk"
	if strings.Join(kinds, ",") != want {
		t.Fatalf("kinds = %v, want %s", kinds, want)
	}
}
