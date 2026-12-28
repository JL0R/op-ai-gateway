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
	"op-ai-gateway/internal/acphub"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// approvalClock drives the hub's timers: After registers a waiter, Advance fires the ones
// that are due.
type approvalClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []approvalWaiter
}

type approvalWaiter struct {
	at time.Time
	d  time.Duration
	ch chan time.Time
}

func (c *approvalClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *approvalClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.waiters = append(c.waiters, approvalWaiter{at: c.now.Add(d), d: d, ch: ch})
	return ch
}

func (c *approvalClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	kept := c.waiters[:0]
	for _, w := range c.waiters {
		if !w.at.After(c.now) {
			w.ch <- c.now
		} else {
			kept = append(kept, w)
		}
	}
	c.waiters = kept
}

func (c *approvalClock) waitFor(t *testing.T, d time.Duration) {
	t.Helper()
	waitAgent(t, "a timer of "+d.String(), func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, w := range c.waiters {
			if w.d == d {
				return true
			}
		}
		return false
	})
}

// approvalFrontend is a frontend that records the events it gets.
type approvalFrontend struct {
	id     acphub.FrontendID
	events chan acphub.Event
}

func (f *approvalFrontend) ID() acphub.FrontendID  { return f.id }
func (f *approvalFrontend) Deliver(e acphub.Event) { f.events <- e }
func (f *approvalFrontend) Dropped()               {}

func (f *approvalFrontend) next(t *testing.T, kind string) acphub.Event {
	t.Helper()
	deadline := time.After(agentTestWait)
	for {
		select {
		case e := <-f.events:
			if e.Kind == kind {
				return e
			}
		case <-deadline:
			t.Fatalf("frontend %s: no %s event", f.id, kind)
		}
	}
}

// countingMCPBuiltin counts the calls that reach a tool. A set result is what
// every call answers instead of fakeMCPBuiltin's text.
type countingMCPBuiltin struct {
	calls  atomic.Int32
	chats  chatIDLog
	result atomic.Pointer[mcpgw.Result]
}

// chatIDLog records the chat id each call ran in.
type chatIDLog struct {
	mu  sync.Mutex
	ids []string
}

func (l *chatIDLog) add(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ids = append(l.ids, id)
}

func (l *chatIDLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.ids)
}

func (b *countingMCPBuiltin) Tools(ctx context.Context, p mcpgw.Principal, srv routing.McpServer) ([]mcpgw.Tool, error) {
	return fakeMCPBuiltin{}.Tools(ctx, p, srv)
}

func (b *countingMCPBuiltin) Call(ctx context.Context, p mcpgw.Principal, srv routing.McpServer, tool string, args json.RawMessage) (mcpgw.Result, error) {
	b.calls.Add(1)
	b.chats.add(mcpgw.ChatIDFrom(ctx))
	if r := b.result.Load(); r != nil {
		return *r, nil
	}
	return fakeMCPBuiltin{}.Call(ctx, p, srv, tool, args)
}

// approvalEnv is a live agent session whose run token calls /mcp, over a server whose
// approval is required ("req") and one that is auto ("auto").
type approvalEnv struct {
	*agentChatEnv
	clock    *approvalClock
	tool     *countingMCPBuiltin
	ts       *httptest.Server
	sessID   string
	runToken string
	fe       *approvalFrontend
}

func newApprovalEnv(t *testing.T, templateEdit func(*routing.AgentTemplate), configure func(*httptest.Server)) *approvalEnv {
	t.Helper()
	x := &approvalEnv{agentChatEnv: newAgentChatEnv(t), clock: &approvalClock{now: time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)}, tool: &countingMCPBuiltin{}}
	ctx := context.Background()
	if templateEdit != nil {
		tpl, err := x.srv.Routes.AgentTemplateByID(ctx, x.template.ID)
		if err != nil {
			t.Fatal(err)
		}
		templateEdit(&tpl)
		if _, err := x.srv.Routes.UpdateAgentTemplate(ctx, tpl); err != nil {
			t.Fatal(err)
		}
	}
	// A hub on the fake clock replaces the env's own, before any session exists.
	d := x.srv.newAgentHubDeps()
	d.Relay = x.relay
	d.Now, d.After = x.clock.Now, x.clock.After
	x.srv.AgentHub = acphub.New(d)

	rec, err := x.dir.TokenByID(ctx, "tok_agent_owner")
	if err != nil {
		t.Fatal(err)
	}
	rec.McpAccess = "all"
	if err := x.dir.UpdateTokenMetadata(ctx, rec); err != nil {
		t.Fatal(err)
	}
	x.srv.AgentStreams.add("srv_wl", &agentStreamConn{addr: netip.MustParseAddr("127.0.0.1")})

	req := mcpTestServer("srv_req", "req", true)
	req.Settings = json.RawMessage(`{"approval":"required"}`)
	auto := mcpTestServer("srv_auto", "auto", true)
	auto.Settings = json.RawMessage(`{"approval":"auto"}`)
	dir := &fakeMCPDirectory{servers: map[string][]routing.McpServer{"tok_agent_owner": {req, auto}}}
	g, err := mcpgw.New(mcpgw.Options{
		Directory: dir, Calls: x.srv.Routes, Builtins: map[string]mcpgw.Builtin{mcpTestKind: x.tool},
		MaxRequestBodyBytes: x.srv.imageEditBodyLimit(), Approval: x.srv.approveAgentToolCall,
		KeepFile: x.srv.keepAgentToolFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	x.srv.mcp, x.srv.mcpDirectory = g, dir
	x.ts = httptest.NewUnstartedServer(x.srv)
	if configure != nil {
		configure(x.ts)
	}
	x.ts.Start()
	t.Cleanup(x.ts.Close)

	chatID := x.newChat(t, x.owner)
	x.startRun(t, chatID, "go", x.firstSettings())
	x.sessID = x.chatSettings(t, chatID).AgentSessionID
	x.waitTurnDone(t, chatID, "done: go")
	waitAgent(t, "ready session", func() bool { return x.session(t, x.sessID).State == routing.AgentStateReady })
	x.runToken = x.relay.env(0)[portal.EnvRunToken]
	x.fe = &approvalFrontend{id: "portal:sse:test", events: make(chan acphub.Event, 64)}
	_, detach, err := x.srv.AgentHub.Attach(x.sessID, x.fe)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(detach)
	return x
}

type mcpCallResult struct {
	status int
	body   string
	err    error
}

// call posts a tools/call for tool under bearer and delivers the outcome on the channel.
func (x *approvalEnv) call(ctx context.Context, bearer, tool string) <-chan mcpCallResult {
	return x.callWith(ctx, bearer, tool, `{"q":"hello"}`)
}

// callWith is call with the given arguments object.
func (x *approvalEnv) callWith(ctx context.Context, bearer, tool, args string) <-chan mcpCallResult {
	out := make(chan mcpCallResult, 1)
	go func() {
		body := `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `,` + mcpRawMeta + `}}`
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, x.ts.URL+"/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", "tools/call")
		req.Header.Set("Mcp-Name", tool)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			out <- mcpCallResult{err: err}
			return
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		out <- mcpCallResult{status: resp.StatusCode, body: string(raw), err: err}
	}()
	return out
}

func waitCall(t *testing.T, ch <-chan mcpCallResult) mcpCallResult {
	t.Helper()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatal(r.err)
		}
		return r
	case <-time.After(agentTestWait):
		t.Fatal("the /mcp call did not answer")
		return mcpCallResult{}
	}
}

// pendingCall waits for the card of a blocked call and returns its request id.
func (x *approvalEnv) pendingCard(t *testing.T) acphub.Event {
	t.Helper()
	return x.fe.next(t, acphub.EventPermission)
}

func (x *approvalEnv) answer(t *testing.T, ev acphub.Event, option string) {
	t.Helper()
	if err := x.srv.AgentHub.AnswerPermission(x.sessID, ev.RequestID, option, "portal:sse:test"); err != nil {
		t.Fatal(err)
	}
}

func TestRunTokenToolCallWaitsForApproval(t *testing.T) {
	x := newApprovalEnv(t, nil, nil)

	res := x.call(context.Background(), x.runToken, "req_x")
	card := x.pendingCard(t)
	for _, want := range []string{`"title":"req: x"`, `"source":"mcp"`, `"allow_always"`, `"q":"hello"`} {
		if !strings.Contains(string(card.Raw), want) {
			t.Fatalf("card %s lacks %s", card.Raw, want)
		}
	}
	select {
	case r := <-res:
		t.Fatalf("the call answered before any decision: %+v", r)
	case <-time.After(100 * time.Millisecond):
	}
	if n := x.tool.calls.Load(); n != 0 {
		t.Fatalf("tool ran %d times while waiting", n)
	}
	x.answer(t, card, "allow_once")
	if r := waitCall(t, res); r.status != http.StatusOK || !strings.Contains(r.body, "req/x") || strings.Contains(r.body, `"isError":true`) {
		t.Fatalf("allowed call = %d %s", r.status, r.body)
	}

	res = x.call(context.Background(), x.runToken, "req_x")
	x.answer(t, x.pendingCard(t), "reject_once")
	if r := waitCall(t, res); !strings.Contains(r.body, "denied_by_user") || !strings.Contains(r.body, `"isError":true`) {
		t.Fatalf("rejected call = %d %s", r.status, r.body)
	}
	if n := x.tool.calls.Load(); n != 1 {
		t.Fatalf("tool ran %d times, want 1 (the allowed call only)", n)
	}
}

func TestRunTokenSaveToWaitsForApproval(t *testing.T) {
	x := newApprovalEnv(t, nil, nil)
	// img is an images server (auto, files rules by default), area one whose
	// saves need area rights only; files is a files server whose writes need
	// approval (its default).
	img := routing.McpServer{ID: "srv_img", Slug: "img", Name: "img", Kind: mcpconf.KindImages, Enabled: true, Settings: json.RawMessage(`{}`)}
	area := routing.McpServer{ID: "srv_area", Slug: "area", Name: "area", Kind: mcpconf.KindImages, Enabled: true, Settings: json.RawMessage(`{"save_to":"area_rights"}`)}
	filesSrv := routing.McpServer{ID: "srv_files", Slug: "files", Name: "files", Kind: mcpconf.KindFiles, Enabled: true, Settings: json.RawMessage(`{}`)}
	dir := &fakeMCPDirectory{servers: map[string][]routing.McpServer{"tok_agent_owner": {img, area, filesSrv}}}
	g, err := mcpgw.New(mcpgw.Options{
		Directory: dir, Calls: x.srv.Routes, Builtins: map[string]mcpgw.Builtin{mcpconf.KindImages: x.tool},
		MaxRequestBodyBytes: x.srv.imageEditBodyLimit(), Approval: x.srv.approveAgentToolCall,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	x.srv.mcp, x.srv.mcpDirectory = g, dir
	const saving = `{"q":"hello","save_to":"/me/pic.png"}`

	res := x.callWith(context.Background(), x.runToken, "img_x", saving)
	card := x.pendingCard(t)
	if !strings.Contains(string(card.Raw), `"save_to":"/me/pic.png"`) {
		t.Fatalf("card %s lacks the save_to argument", card.Raw)
	}
	if n := x.tool.calls.Load(); n != 0 {
		t.Fatalf("tool ran %d times while waiting", n)
	}
	x.answer(t, card, "reject_once")
	if r := waitCall(t, res); !strings.Contains(r.body, "denied_by_user") {
		t.Fatalf("rejected save = %d %s", r.status, r.body)
	}

	// Without save_to, and with save_to on a server whose saves need area rights
	// only, the auto server runs without asking.
	for tool, args := range map[string]string{"img_x": `{"q":"hello"}`, "area_x": saving} {
		if r := waitCall(t, x.callWith(context.Background(), x.runToken, tool, args)); strings.Contains(r.body, `"isError":true`) {
			t.Fatalf("%s %s = %d %s; want it to run unasked", tool, args, r.status, r.body)
		}
	}
	// No files server in the effective set: the save fails closed and asks.
	dir.mu.Lock()
	dir.servers["tok_agent_owner"] = []routing.McpServer{img}
	dir.mu.Unlock()
	res = x.callWith(context.Background(), x.runToken, "img_x", saving)
	x.answer(t, x.pendingCard(t), "reject_once")
	if r := waitCall(t, res); !strings.Contains(r.body, "denied_by_user") {
		t.Fatalf("save without a files server = %d %s", r.status, r.body)
	}
	if n := x.tool.calls.Load(); n != 2 {
		t.Fatalf("tool ran %d times, want 2 (the unasked calls only)", n)
	}
}

func TestAllowAlwaysOnPlainCallStillAsksForSave(t *testing.T) {
	x := newApprovalEnv(t, nil, nil)
	// img is an images server whose approval is required; files a files server
	// whose writes need approval.
	img := routing.McpServer{ID: "srv_img", Slug: "img", Name: "img", Kind: mcpconf.KindImages, Enabled: true, Settings: json.RawMessage(`{"approval":"required"}`)}
	filesSrv := routing.McpServer{ID: "srv_files", Slug: "files", Name: "files", Kind: mcpconf.KindFiles, Enabled: true, Settings: json.RawMessage(`{}`)}
	dir := &fakeMCPDirectory{servers: map[string][]routing.McpServer{"tok_agent_owner": {img, filesSrv}}}
	g, err := mcpgw.New(mcpgw.Options{
		Directory: dir, Calls: x.srv.Routes, Builtins: map[string]mcpgw.Builtin{mcpconf.KindImages: x.tool},
		MaxRequestBodyBytes: x.srv.imageEditBodyLimit(), Approval: x.srv.approveAgentToolCall,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	x.srv.mcp, x.srv.mcpDirectory = g, dir

	res := x.call(context.Background(), x.runToken, "img_x")
	x.answer(t, x.pendingCard(t), "allow_always")
	if r := waitCall(t, res); strings.Contains(r.body, `"isError":true`) {
		t.Fatalf("plain call = %s", r.body)
	}
	// The remembered allow covers the plain calls only: a save asks, also under
	// a key that differs in case.
	for _, args := range []string{`{"q":"hello","save_to":"/me/pic.png"}`, `{"q":"hello","SAVE_TO":"/me/pic.png"}`} {
		res = x.callWith(context.Background(), x.runToken, "img_x", args)
		card := x.pendingCard(t)
		if !strings.Contains(string(card.Raw), `"title":"img: x (save_to)"`) {
			t.Fatalf("card %s is not marked as a save", card.Raw)
		}
		x.answer(t, card, "reject_once")
		if r := waitCall(t, res); !strings.Contains(r.body, "denied_by_user") {
			t.Fatalf("save %s after a plain allow_always = %s", args, r.body)
		}
	}
	if r := waitCall(t, x.call(context.Background(), x.runToken, "img_x")); strings.Contains(r.body, `"isError":true`) {
		t.Fatalf("plain call after the saves = %s", r.body)
	}
	if n := x.tool.calls.Load(); n != 2 {
		t.Fatalf("tool ran %d times, want 2 (the plain calls only)", n)
	}
}

func TestAllowAlwaysRemembersServerTool(t *testing.T) {
	x := newApprovalEnv(t, nil, nil)
	res := x.call(context.Background(), x.runToken, "req_x")
	x.answer(t, x.pendingCard(t), "allow_always")
	if r := waitCall(t, res); !strings.Contains(r.body, "req/x") {
		t.Fatalf("first call = %s", r.body)
	}
	// The same server and tool runs without a request.
	if r := waitCall(t, x.call(context.Background(), x.runToken, "req_x")); !strings.Contains(r.body, "req/x") {
		t.Fatalf("second call = %s", r.body)
	}
	// Another tool of the server still asks.
	other := x.call(context.Background(), x.runToken, "req_slow")
	x.answer(t, x.pendingCard(t), "reject_once")
	if r := waitCall(t, other); !strings.Contains(r.body, "denied_by_user") {
		t.Fatalf("other tool = %s", r.body)
	}
}

func TestAutoApprovalServerUnaffected(t *testing.T) {
	x := newApprovalEnv(t, nil, nil)
	if r := waitCall(t, x.call(context.Background(), x.runToken, "auto_x")); !strings.Contains(r.body, "auto/x") {
		t.Fatalf("auto server under a run token = %s", r.body)
	}
	select {
	case e := <-x.fe.events:
		if e.Kind == acphub.EventPermission {
			t.Fatalf("an auto server raised a card: %+v", e)
		}
	default:
	}
}

func TestNonRunTokenUnaffected(t *testing.T) {
	x := newApprovalEnv(t, nil, nil)
	// The parent's own API token calls the required server without any card.
	if r := waitCall(t, x.call(context.Background(), "own-secret", "req_x")); !strings.Contains(r.body, "req/x") {
		t.Fatalf("parent token = %d %s", r.status, r.body)
	}
	for len(x.fe.events) > 0 {
		if e := <-x.fe.events; e.Kind == acphub.EventPermission {
			t.Fatalf("a non-run token raised a card: %+v", e)
		}
	}
}

func TestAutoRejectTemplateDeniesWithoutAsking(t *testing.T) {
	x := newApprovalEnv(t, func(tpl *routing.AgentTemplate) { tpl.Approval = routing.AgentApprovalAutoReject }, nil)
	if r := waitCall(t, x.call(context.Background(), x.runToken, "req_x")); !strings.Contains(r.body, "denied_by_user") {
		t.Fatalf("auto_reject = %s", r.body)
	}
	if n := x.tool.calls.Load(); n != 0 {
		t.Fatalf("tool ran %d times", n)
	}
}

func TestSessionEndCancelsPendingApproval(t *testing.T) {
	x := newApprovalEnv(t, nil, nil)
	res := x.call(context.Background(), x.runToken, "req_x")
	x.pendingCard(t)
	if err := x.srv.AgentHub.Stop(context.Background(), x.sessID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	// The run token dies with the session; the call that was already waiting is answered.
	if r := waitCall(t, res); !strings.Contains(r.body, "canceled") || !strings.Contains(r.body, `"isError":true`) {
		t.Fatalf("pending call after the end = %d %s", r.status, r.body)
	}
	if n := x.tool.calls.Load(); n != 0 {
		t.Fatalf("tool ran %d times", n)
	}
}

func TestApprovalWaitTimesOut(t *testing.T) {
	x := newApprovalEnv(t, func(tpl *routing.AgentTemplate) { tpl.ApprovalWaitSeconds = 90 }, nil)
	second := &approvalFrontend{id: "acp-ext", events: make(chan acphub.Event, 64)}
	_, detach, err := x.srv.AgentHub.Attach(x.sessID, second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(detach)
	res := x.call(context.Background(), x.runToken, "req_x")
	card := x.pendingCard(t)
	second.next(t, acphub.EventPermission)
	x.clock.waitFor(t, 90*time.Second)
	x.clock.Advance(90 * time.Second)
	if r := waitCall(t, res); !strings.Contains(r.body, "approval_timeout") || !strings.Contains(r.body, "ask again") {
		t.Fatalf("timed out call = %d %s", r.status, r.body)
	}
	for _, fe := range []*approvalFrontend{x.fe, second} {
		if got := fe.next(t, acphub.EventPermissionResolved); got.RequestID != card.RequestID {
			t.Fatalf("resolved %+v", got)
		}
	}
	if n := x.tool.calls.Load(); n != 0 {
		t.Fatalf("tool ran %d times", n)
	}
}

func TestClientDisconnectWithdrawsApproval(t *testing.T) {
	x := newApprovalEnv(t, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	res := x.call(ctx, x.runToken, "req_x")
	card := x.pendingCard(t)
	cancel()
	if r := <-res; r.err == nil {
		t.Fatalf("the dropped request answered: %+v", r)
	}
	if got := x.fe.next(t, acphub.EventPermissionResolved); got.RequestID != card.RequestID {
		t.Fatalf("resolved %+v", got)
	}
	if n := x.tool.calls.Load(); n != 0 {
		t.Fatalf("tool ran %d times", n)
	}
}

func TestInstanceEnvWithoutMCPAccessHasNoCodexConfig(t *testing.T) {
	x := newAgentChatEnv(t)
	chatID := x.newChat(t, x.owner)
	x.startRun(t, chatID, "go", x.firstSettings())
	x.waitTurnDone(t, chatID, "done: go")
	if v, ok := x.relay.env(0)["CODEX_CONFIG"]; ok {
		t.Fatalf("CODEX_CONFIG = %q without MCP access, want none", v)
	}
}

func TestInstanceEnvCarriesGatewayToolTimeout(t *testing.T) {
	x := newApprovalEnv(t, nil, nil)
	var doc struct {
		MCPServers map[string]struct {
			URL     string `json:"url"`
			Bearer  string `json:"bearer_token_env_var"`
			Timeout int    `json:"tool_timeout_sec"`
		} `json:"mcp_servers"`
	}
	if err := json.Unmarshal([]byte(x.relay.env(0)["CODEX_CONFIG"]), &doc); err != nil {
		t.Fatalf("CODEX_CONFIG: %v", err)
	}
	g := doc.MCPServers["gateway"]
	if g.Timeout != 3600 || g.Bearer != "OP_RUN_TOKEN" || !strings.HasSuffix(g.URL, "/mcp") {
		t.Fatalf("gateway server config = %+v", g)
	}
}
