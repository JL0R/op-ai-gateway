// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// chatToolDir is the MCP directory of the chat tool tests: the granted set per
// user and the portal's effective-set rules (full grant, or the token's
// mcp_access with its selection).
type chatToolDir struct {
	mu        sync.Mutex
	granted   map[string][]routing.McpServer // user id -> servers
	selected  map[string][]string            // token id -> server ids
	off       bool
	effective int // McpEffectiveServers calls
}

func (d *chatToolDir) McpEffectiveServers(_ context.Context, t auth.Token, fullGrant bool) ([]routing.McpServer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.effective++
	granted := slices.Clone(d.granted[t.UserID])
	switch {
	case fullGrant || t.EffectiveMcpAccess() == auth.McpAccessAll:
		return granted, nil
	case t.EffectiveMcpAccess() == auth.McpAccessSelected:
		return slices.DeleteFunc(granted, func(s routing.McpServer) bool { return !slices.Contains(d.selected[t.ID], s.ID) }), nil
	}
	return []routing.McpServer{}, nil
}

func (d *chatToolDir) McpGrantedServers(_ context.Context, t auth.Token) ([]routing.McpServer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.granted[t.UserID]), nil
}

func (d *chatToolDir) McpModuleEnabled(context.Context) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.off, nil
}

func (d *chatToolDir) effectiveCalls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.effective
}

// chatToolCallRec is one call the built-in served.
type chatToolCallRec struct {
	slug, tool string
	args       string
	principal  mcpgw.Principal
}

// chatToolBuiltin serves "web_search" on ws and "run" on every other server.
type chatToolBuiltin struct {
	mu     sync.Mutex
	calls  []chatToolCallRec
	onCall func(ctx context.Context, slug, tool string)
}

func (b *chatToolBuiltin) Tools(_ context.Context, _ mcpgw.Principal, srv routing.McpServer) ([]mcpgw.Tool, error) {
	if srv.Slug == "ws" {
		return []mcpgw.Tool{{Name: "web_search", Description: "search the web", InputSchema: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)}}, nil
	}
	return []mcpgw.Tool{{Name: "run", Description: "run it"}}, nil
}

func (b *chatToolBuiltin) Call(ctx context.Context, p mcpgw.Principal, srv routing.McpServer, tool string, args json.RawMessage) (mcpgw.Result, error) {
	b.mu.Lock()
	b.calls = append(b.calls, chatToolCallRec{slug: srv.Slug, tool: tool, args: string(args), principal: p})
	onCall := b.onCall
	b.mu.Unlock()
	if onCall != nil {
		onCall(ctx, srv.Slug, tool)
	}
	return mcpgw.Result{Content: []mcpgw.Content{{Type: "text", Text: srv.Slug + "/" + tool + " result"}}}, nil
}

func (b *chatToolBuiltin) recorded() []chatToolCallRec {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.calls)
}

func (b *chatToolBuiltin) callsTo(slug string) int {
	n := 0
	for _, c := range b.recorded() {
		if c.slug == slug {
			n++
		}
	}
	return n
}

const chatToolKind = "chat_fake"

// chatToolEnv is a run test server with an MCP core: servers ws (approval
// auto) and box (approval required), both granted to usr_dev unless a test
// changes the grant.
type chatToolEnv struct {
	srv     *Server
	owner   auth.Token
	chatID  string
	stub    *hostedStub
	dir     *chatToolDir
	builtin *chatToolBuiltin
	calls   *hostedCalls
	ws, box routing.McpServer
}

func newChatToolEnv(t *testing.T, script func(n int, req inference.Request) provider.Response) *chatToolEnv {
	t.Helper()
	e := &chatToolEnv{stub: &hostedStub{script: script}, builtin: &chatToolBuiltin{}, calls: &hostedCalls{}}
	e.srv, e.owner, e.chatID = newRunTestServerWithProvider(t, e.stub)
	e.ws = routing.McpServer{ID: "srv_ws", Slug: "ws", Name: "ws", Kind: chatToolKind, Enabled: true}
	e.box = routing.McpServer{ID: "srv_box", Slug: "box", Name: "box", Kind: chatToolKind, Enabled: true}
	e.dir = &chatToolDir{granted: map[string][]routing.McpServer{"usr_dev": {e.box, e.ws}}, selected: map[string][]string{}}
	g, err := mcpgw.New(mcpgw.Options{
		Directory: e.dir,
		Calls:     e.calls,
		Builtins:  map[string]mcpgw.Builtin{chatToolKind: e.builtin},
		Settings: func(srv routing.McpServer) (int, string) {
			if srv.Slug == "box" {
				return 1000, mcpconf.ApprovalRequired
			}
			return 1000, mcpconf.ApprovalAuto
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.srv.mcp, e.srv.mcpDirectory = g, e.dir
	return e
}

func toolCallsOf(names ...string) []inference.ToolCall {
	out := make([]inference.ToolCall, 0, len(names))
	for _, n := range names {
		out = append(out, inference.ToolCall{Name: n, Arguments: `{"q":"go"}`})
	}
	return out
}

func toolRunPrep(ids ...string) PrepareRunResult {
	return PrepareRunResult{
		History:  []portal.ChatAPIMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		Settings: portal.ChatRunSettings{Model: "qwen-coder", McpServerIDs: ids},
	}
}

// runCollecting stores the run's settings with the chat's first message (as
// PrepareChatRun would), launches the run and returns it with the events it
// published.
func (e *chatToolEnv) runCollecting(t *testing.T, prep PrepareRunResult) (*ChatRun, []runEvent) {
	t.Helper()
	settings, err := json.Marshal(prep.Settings)
	if err != nil {
		t.Fatal(err)
	}
	content := json.RawMessage(`{"settings":` + string(settings) + `,"messages":[{"id":"u","role":"user","content":"hi"}]}`)
	if _, err := e.srv.Portal.SaveChat(context.Background(), e.owner, e.chatID, portal.UpdateChatRequest{Content: &content}); err != nil {
		t.Fatal(err)
	}
	run, ctx, err := e.srv.reserveRun(e.owner, e.chatID)
	if err != nil {
		t.Fatal(err)
	}
	_, ch, unsub := run.subscribe()
	defer unsub()
	e.srv.launchRun(ctx, e.owner, run, prep)
	var events []runEvent
	timeout := time.After(10 * time.Second)
	for {
		select {
		case ev, open := <-ch:
			if !open {
				return run, events
			}
			events = append(events, ev)
		case <-timeout:
			t.Fatal("the run did not end")
		}
	}
}

type docMsg map[string]json.RawMessage

func (m docMsg) str(k string) string {
	var s string
	_ = json.Unmarshal(m[k], &s)
	return s
}

func (e *chatToolEnv) doc(t *testing.T, chatID string) (settings map[string]json.RawMessage, msgs []docMsg) {
	t.Helper()
	dto, err := e.srv.Portal.GetChat(context.Background(), e.owner, chatID)
	if err != nil {
		t.Fatalf("GetChat: %v", err)
	}
	var d struct {
		Settings map[string]json.RawMessage `json:"settings"`
		Messages []docMsg                   `json:"messages"`
	}
	if err := json.Unmarshal(dto.Content, &d); err != nil {
		t.Fatal(err)
	}
	return d.Settings, d.Messages
}

func roles(msgs []docMsg) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.str("role"))
	}
	return out
}

func toolNames(req inference.Request) []string {
	out := []string{}
	for _, t := range req.Tools {
		out = append(out, t.Name)
	}
	return out
}

func TestChatToolLoopRunsInProcess(t *testing.T) {
	var e *chatToolEnv
	var midRun []docMsg
	e = newChatToolEnv(t, func(n int, _ inference.Request) provider.Response {
		if n == 0 {
			return provider.Response{Text: "let me look", ToolCalls: toolCallsOf("ws_web_search")}
		}
		return provider.Response{Text: "done answer"}
	})
	e.stub.beforeRound = func(n int) {
		if n == 1 {
			_, midRun = e.doc(t, e.chatID)
		}
	}
	run, events := e.runCollecting(t, toolRunPrep(e.ws.ID))
	if got := run.statusValue(); got != "completed" {
		t.Fatalf("status = %q (%q)", got, runError(t, run))
	}
	reqs := e.stub.requests()
	if len(reqs) != 2 || !slices.Equal(toolNames(reqs[0]), []string{"ws_web_search"}) || reqs[0].Tools[0].Description != "search the web" {
		t.Fatalf("requests = %d, tools = %v", len(reqs), toolNames(reqs[0]))
	}
	second := reqs[1].Messages
	var sawCall, sawResult bool
	for _, m := range second {
		if m.Role == inference.RoleAssistant && len(m.ToolCalls) == 1 && m.ToolCalls[0].Name == "ws_web_search" {
			sawCall = true
		}
		if m.Role == inference.RoleTool && strings.Contains(m.Text(), "ws/web_search result") {
			sawResult = true
		}
	}
	if !sawCall || !sawResult {
		t.Fatalf("second request lacks the round: %+v", second)
	}
	// In process: the built-in got the chat's own principal, not a bearer.
	recs := e.builtin.recorded()
	if len(recs) != 1 || recs[0].args != `{"q":"go"}` || !recs[0].principal.FullGrant || recs[0].principal.Token.UserID != "usr_dev" || recs[0].principal.Bearer != "" {
		t.Fatalf("built-in calls = %+v", recs)
	}
	rows := e.calls.all()
	if len(rows) != 1 || rows[0].Endpoint != mcpgw.EndpointChat || rows[0].Outcome != mcpgw.OutcomeOK || rows[0].ServerSlug != "ws" || rows[0].Tool != "web_search" {
		t.Fatalf("call records = %+v", rows)
	}
	// Round 1 was checkpointed before round 2 asked the model.
	if !slices.Equal(roles(midRun)[:3], []string{"user", "assistant", "tool"}) || len(midRun[1]["tool_calls"]) == 0 {
		t.Fatalf("mid-run document = %v", roles(midRun))
	}
	_, msgs := e.doc(t, e.chatID)
	if !slices.Equal(roles(msgs), []string{"user", "assistant", "tool", "assistant"}) {
		t.Fatalf("stored roles = %v", roles(msgs))
	}
	if msgs[1].str("content") != "let me look" || msgs[3].str("content") != "done answer" || msgs[3].str("status") != "complete" {
		t.Fatalf("stored = %v / %v", msgs[1], msgs[3])
	}
	// One usage row per round.
	if got := len(e.srv.Usage.(*usage.Recorder).All()); got != 2 {
		t.Fatalf("usage rows = %d, want 2", got)
	}
	// The tool events, in the shapes the frontend reads.
	var callEv, resEv []byte
	for _, ev := range events {
		switch ev.Event {
		case "tool_call":
			callEv, _ = json.Marshal(ev)
		case "tool_result":
			resEv, _ = json.Marshal(ev)
		}
	}
	var call struct {
		Type string `json:"type"`
		Call struct {
			ID         string          `json:"id"`
			ServerSlug string          `json:"server_slug"`
			Tool       string          `json:"tool"`
			Arguments  json.RawMessage `json:"arguments"`
		} `json:"call"`
	}
	if err := json.Unmarshal(callEv, &call); err != nil || call.Type != "tool_call" || call.Call.ServerSlug != "ws" || call.Call.Tool != "web_search" || string(call.Call.Arguments) != `{"q":"go"}` || call.Call.ID == "" {
		t.Fatalf("tool_call event = %s", callEv)
	}
	var keys map[string]json.RawMessage
	_ = json.Unmarshal(callEv, &keys)
	if len(keys) != 2 {
		t.Fatalf("tool_call event carries more than type and call: %s", callEv)
	}
	var res struct {
		Type    string `json:"type"`
		CallID  string `json:"call_id"`
		Outcome string `json:"outcome"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(resEv, &res); err != nil || res.Type != "tool_result" || res.CallID != call.Call.ID || res.Outcome != "ok" || res.Content != "ws/web_search result" {
		t.Fatalf("tool_result event = %s", resEv)
	}
}

func TestChatToolLimits(t *testing.T) {
	t.Run("rounds", func(t *testing.T) {
		e := newChatToolEnv(t, func(_ int, req inference.Request) provider.Response {
			if len(req.Tools) == 0 {
				return provider.Response{Text: "final"}
			}
			return provider.Response{ToolCalls: toolCallsOf("ws_web_search")}
		})
		run, _ := e.runCollecting(t, toolRunPrep(e.ws.ID))
		if run.statusValue() != "completed" {
			t.Fatalf("status = %q (%q)", run.statusValue(), runError(t, run))
		}
		reqs := e.stub.requests()
		if len(reqs) != chatMaxToolRounds+1 || len(reqs[chatMaxToolRounds-1].Tools) == 0 || len(reqs[chatMaxToolRounds].Tools) != 0 {
			t.Fatalf("requests = %d", len(reqs))
		}
		if got := e.builtin.callsTo("ws"); got != chatMaxToolRounds {
			t.Fatalf("calls = %d", got)
		}
		_, msgs := e.doc(t, e.chatID)
		if len(msgs) != 1+2*chatMaxToolRounds+1 || msgs[len(msgs)-1].str("content") != "final" {
			t.Fatalf("stored %d messages", len(msgs))
		}
	})
	t.Run("calls", func(t *testing.T) {
		e := newChatToolEnv(t, func(_ int, req inference.Request) provider.Response {
			if len(req.Tools) == 0 {
				return provider.Response{Text: "final"}
			}
			return provider.Response{ToolCalls: toolCallsOf("ws_web_search", "ws_web_search", "ws_web_search")}
		})
		run, _ := e.runCollecting(t, toolRunPrep(e.ws.ID))
		if run.statusValue() != "completed" {
			t.Fatalf("status = %q (%q)", run.statusValue(), runError(t, run))
		}
		if got := e.builtin.callsTo("ws"); got != chatMaxToolCalls {
			t.Fatalf("calls = %d, want %d", got, chatMaxToolCalls)
		}
		reqs := e.stub.requests()
		last := reqs[len(reqs)-1]
		if len(last.Tools) != 0 || len(reqs) != 18 {
			t.Fatalf("requests = %d, last with %d tools", len(reqs), len(last.Tools))
		}
		// The call over the limit was answered, not run.
		var limited int
		for _, m := range last.Messages {
			if m.Role == inference.RoleTool && strings.Contains(m.Text(), "tool_call_limit") {
				limited++
			}
		}
		if limited != 1 {
			t.Fatalf("limit answers = %d", limited)
		}
	})
}

func TestChatEffectiveSet(t *testing.T) {
	e := newChatToolEnv(t, func(int, inference.Request) provider.Response { return provider.Response{Text: "ok"} })
	e.dir.granted["usr_dev"] = []routing.McpServer{e.ws}
	run, _ := e.runCollecting(t, toolRunPrep(e.ws.ID, e.box.ID))
	if run.statusValue() != "completed" || !slices.Equal(toolNames(e.stub.requests()[0]), []string{"ws_web_search"}) {
		t.Fatalf("status %q, tools %v", run.statusValue(), toolNames(e.stub.requests()[0]))
	}

	// A run-as token with mcp_access none offers nothing.
	e.stub.reset()
	dir := e.srv.users.(*portal.MemoryDirectory)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	if err := dir.CreatePlainToken(context.Background(), store.TokenRecord{
		ID: "tok_none", UserID: "usr_dev", Name: "none", Status: store.TokenStatusActive, Scopes: `["gateway:use"]`,
		McpAccess: auth.McpAccessNone, CreatedAt: now, UpdatedAt: now,
	}, "none-secret"); err != nil {
		t.Fatal(err)
	}
	prep := toolRunPrep(e.ws.ID)
	prep.Settings.RunAsTokenID = "tok_none"
	run, _ = e.runCollecting(t, prep)
	if run.statusValue() != "completed" || len(e.stub.requests()) != 1 || len(e.stub.requests()[0].Tools) != 0 {
		t.Fatalf("run-as none: status %q (%q), requests %d", run.statusValue(), runError(t, run), len(e.stub.requests()))
	}
}

func TestChatEmptySelectionMeansNoTools(t *testing.T) {
	e := newChatToolEnv(t, func(int, inference.Request) provider.Response { return provider.Response{Text: "ok"} })
	var settings portal.ChatRunSettings
	if err := json.Unmarshal([]byte(`{"model":"qwen-coder"}`), &settings); err != nil || settings.McpServerIDs != nil {
		t.Fatalf("decoded selection = %#v, %v", settings.McpServerIDs, err)
	}
	prep := toolRunPrep()
	prep.Settings = settings
	run, _ := e.runCollecting(t, prep)
	if run.statusValue() != "completed" || len(e.stub.requests()[0].Tools) != 0 || e.dir.effectiveCalls() != 0 {
		t.Fatalf("status %q, tools %d, directory reads %d", run.statusValue(), len(e.stub.requests()[0].Tools), e.dir.effectiveCalls())
	}
	e.stub.reset()
	run, _ = e.runCollecting(t, toolRunPrep(e.box.ID))
	if run.statusValue() != "completed" || !slices.Equal(toolNames(e.stub.requests()[0]), []string{"box_run"}) {
		t.Fatalf("explicit selection: tools %v", toolNames(e.stub.requests()[0]))
	}
}

// awaitingRun runs a round that calls ws (auto) and box (required).
func awaitingRun(t *testing.T, e *chatToolEnv) *ChatRun {
	t.Helper()
	run, _ := e.runCollecting(t, toolRunPrep(e.ws.ID, e.box.ID))
	if got := run.statusValue(); got != runStatusAwaitingApproval {
		t.Fatalf("status = %q (%q), want awaiting_approval", got, runError(t, run))
	}
	return run
}

func pendingIDs(t *testing.T, msgs []docMsg) []string {
	t.Helper()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].str("role") == "assistant" {
			var ids []string
			_ = json.Unmarshal(msgs[i]["pending_approval"], &ids)
			return ids
		}
	}
	return nil
}

func TestChatApprovalEndsRun(t *testing.T) {
	e := newChatToolEnv(t, func(n int, _ inference.Request) provider.Response {
		return provider.Response{ToolCalls: toolCallsOf("ws_web_search", "box_run")}
	})
	awaitingRun(t, e)
	if e.builtin.callsTo("ws") != 1 || e.builtin.callsTo("box") != 0 || len(e.stub.requests()) != 1 {
		t.Fatalf("ws %d, box %d, requests %d", e.builtin.callsTo("ws"), e.builtin.callsTo("box"), len(e.stub.requests()))
	}
	_, msgs := e.doc(t, e.chatID)
	if !slices.Equal(roles(msgs), []string{"user", "assistant", "tool"}) || msgs[1].str("status") != "awaiting_approval" {
		t.Fatalf("stored = %v, status %q", roles(msgs), msgs[1].str("status"))
	}
	var calls []portal.StoredToolCall
	_ = json.Unmarshal(msgs[1]["tool_calls"], &calls)
	if ids := pendingIDs(t, msgs); len(calls) != 2 || !slices.Equal(ids, []string{calls[1].ID}) || calls[1].ServerSlug != "box" {
		t.Fatalf("pending = %v, calls = %+v", ids, calls)
	}
	// The slot is free: the per-user count is back and the chat is not active.
	if e.srv.ChatRuns.Get("usr_dev", e.chatID) != nil || len(e.srv.ChatRuns.ActiveForUser("usr_dev")) != 0 {
		t.Fatal("the run still holds its slot")
	}
	list, err := e.srv.Portal.ListChats(context.Background(), e.owner)
	if err != nil || len(list) != 1 || !list[0].PendingApproval {
		t.Fatalf("chat list = %+v, %v", list, err)
	}
}

// A model whose listing reports no tool support runs plain: no tools are
// offered and nothing is called, the selection stays as the chat stored it.
func TestChatModelWithoutToolsRunsPlain(t *testing.T) {
	e := newChatToolEnv(t, func(int, inference.Request) provider.Response { return provider.Response{Text: "plain"} })
	row := routing.CapabilityRow{Capability: routing.CapabilityTools, Verdict: routing.CapabilityNo, Source: routing.CapabilitySourceManual, CheckedAt: time.Now()}
	if err := e.srv.Routes.UpsertMappingCapabilities(context.Background(), "route_mock_qwen", []routing.CapabilityRow{row}); err != nil {
		t.Fatal(err)
	}
	run, events := e.runCollecting(t, toolRunPrep(e.ws.ID))
	if run.statusValue() != "completed" || len(e.stub.requests()[0].Tools) != 0 || len(e.builtin.recorded()) != 0 {
		t.Fatalf("status %q (%q), tools %d", run.statusValue(), runError(t, run), len(e.stub.requests()[0].Tools))
	}
	for _, ev := range events {
		if ev.Type != "" {
			t.Fatalf("a tool event on a plain run: %+v", ev)
		}
	}
}

func TestParseChatSSELineToolCalls(t *testing.T) {
	ev, kind := parseChatSSELine(`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_1","type":"function","function":{"name":"ws_web_search","arguments":""}}]}}]}`)
	if kind != sseDelta || len(ev.ToolCalls) != 1 || ev.ToolCalls[0] != (sseToolCallDelta{Index: 1, ID: "call_1", Name: "ws_web_search"}) {
		t.Fatalf("opening delta: %v %+v", kind, ev)
	}
	ev, kind = parseChatSSELine(`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{\"q\":1}"}}]}}]}`)
	if kind != sseDelta || ev.ToolCalls[0].Arguments != `{"q":1}` || ev.ToolCalls[0].Index != 1 {
		t.Fatalf("arguments delta: %v %+v", kind, ev)
	}
	// A plain content delta carries no calls.
	if ev, _ := parseChatSSELine(`data: {"choices":[{"delta":{"content":"hi"}}]}`); ev.ToolCalls != nil {
		t.Fatalf("content delta: %+v", ev)
	}
}
