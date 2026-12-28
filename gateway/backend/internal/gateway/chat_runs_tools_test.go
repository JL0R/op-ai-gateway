// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/files"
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
// With image set, the first call answers that image (imageMime, PNG when
// empty) next to its text.
type chatToolBuiltin struct {
	mu        sync.Mutex
	calls     []chatToolCallRec
	onCall    func(ctx context.Context, slug, tool string)
	image     []byte
	imageMime string
	files     []mcpgw.Content // extra content of the first call's answer
	// filesEvery adds files to every call's answer, not just the first.
	filesEvery bool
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
	var image []byte
	var files []mcpgw.Content
	mimeType := cmp.Or(b.imageMime, "image/png")
	if len(b.calls) == 1 {
		image, files = b.image, b.files
	}
	if b.filesEvery {
		files = b.files
	}
	b.mu.Unlock()
	if onCall != nil {
		onCall(ctx, srv.Slug, tool)
	}
	if err := ctx.Err(); err != nil {
		return mcpgw.Result{}, err // a cancelled call fails as an upstream call would
	}
	content := []mcpgw.Content{{Type: "text", Text: srv.Slug + "/" + tool + " result"}}
	if image != nil {
		content = append(content, mcpgw.Content{Type: "image", MimeType: mimeType, Data: image})
	}
	return mcpgw.Result{Content: append(content, files...)}, nil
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
	return newChatToolEnvWithChats(t, script, nil)
}

// newChatToolEnvWithChats is newChatToolEnv over the given chat store (nil:
// the ordinary in-memory one).
func newChatToolEnvWithChats(t *testing.T, script func(n int, req inference.Request) provider.Response, chats portal.ChatStore) *chatToolEnv {
	t.Helper()
	e := &chatToolEnv{stub: &hostedStub{script: script}, builtin: &chatToolBuiltin{}, calls: &hostedCalls{}}
	e.srv, e.owner, e.chatID = newRunTestServerWithChats(t, e.stub, chats)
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
	// tok_tools is the bearer the approval tests answer with: a token whose
	// mcp_access is all, so a bearer answer reaches the user's whole grant.
	e.srv.Tokens.(*auth.TokenStore).AddPlainToken(auth.Token{
		ID: "tok_tools", UserID: "usr_dev", Name: "Tools", Active: true,
		Scopes: []string{"gateway:use"}, McpAccess: auth.McpAccessAll,
	}, toolsSecret)
	return e
}

// toolsSecret is the bearer secret of tok_tools (mcp_access all).
const toolsSecret = "tools-secret"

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
	return e.runCollectingAs(t, e.owner, prep)
}

// runCollectingAs is runCollecting for the given caller (e.owner is the
// session caller; a token with an id is a bearer caller).
func (e *chatToolEnv) runCollectingAs(t *testing.T, caller auth.Token, prep PrepareRunResult) (*ChatRun, []runEvent) {
	t.Helper()
	settings, err := json.Marshal(prep.Settings)
	if err != nil {
		t.Fatal(err)
	}
	content := json.RawMessage(`{"settings":` + string(settings) + `,"messages":[{"id":"u","role":"user","content":"hi"}]}`)
	if _, err := e.srv.Portal.SaveChat(context.Background(), caller, e.chatID, portal.UpdateChatRequest{Content: &content}); err != nil {
		t.Fatal(err)
	}
	run, ctx, err := e.srv.reserveRun(caller, e.chatID)
	if err != nil {
		t.Fatal(err)
	}
	_, ch, unsub := run.subscribe()
	defer unsub()
	e.srv.launchRun(ctx, caller, run, prep)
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
	if e.srv.ChatRuns.Get(e.chatID) != nil || len(e.srv.ChatRuns.ActiveForUser("usr_dev")) != 0 {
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

// blobCountingChats counts the chat_blobs rows a chat store holds: every blob a
// save adds, less the ones it deletes.
type blobCountingChats struct {
	portal.ChatStore
	mu  sync.Mutex
	ids map[string]bool
}

func (c *blobCountingChats) SaveChatWithBlobs(ctx context.Context, chat store.Chat, blobs []store.ChatBlob, deleteBlobIDs []string) error {
	if err := c.ChatStore.SaveChatWithBlobs(ctx, chat, blobs, deleteBlobIDs); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, b := range blobs {
		c.ids[b.ID] = true
	}
	for _, id := range deleteBlobIDs {
		delete(c.ids, id)
	}
	return nil
}

func (c *blobCountingChats) blobIDs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.ids))
	for id := range c.ids {
		out = append(out, id)
	}
	return out
}

// An image a tool returned is stored once: every checkpoint after the first,
// and the terminal commit, reuse the blob instead of minting a new row.
func TestChatToolImageResultStoredOnce(t *testing.T) {
	chats := &blobCountingChats{ChatStore: store.NewMemoryChatStore(0), ids: map[string]bool{}}
	e := newChatToolEnvWithChats(t, func(n int, _ inference.Request) provider.Response {
		if n < 3 {
			return provider.Response{ToolCalls: toolCallsOf("ws_web_search")}
		}
		return provider.Response{Text: "done"}
	}, chats)
	e.builtin.image = append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...)
	run, _ := e.runCollecting(t, toolRunPrep(e.ws.ID))
	if run.statusValue() != "completed" {
		t.Fatalf("status = %q (%q)", run.statusValue(), runError(t, run))
	}
	ids := chats.blobIDs()
	if len(ids) != 1 {
		t.Fatalf("blob rows = %d (%v), want 1 across 3 round checkpoints and the commit", len(ids), ids)
	}
	_, msgs := e.doc(t, e.chatID)
	if len(msgs) < 3 || !strings.Contains(string(msgs[2]["content"]), "/api/portal/chat-blobs/"+ids[0]) {
		t.Fatalf("stored result = %s, want a reference to %s", msgs[2]["content"], ids[0])
	}
}

// A stored tool image gets its reference line in the model's tool message, so
// the model can hand it to edit_image or files write; a vision model also gets
// the picture, a model without image input the omission note.
func TestChatToolImageResultReferenced(t *testing.T) {
	for _, vision := range []bool{false, true} {
		chats := &blobCountingChats{ChatStore: store.NewMemoryChatStore(0), ids: map[string]bool{}}
		e := newChatToolEnvWithChats(t, func(n int, _ inference.Request) provider.Response {
			if n == 0 {
				return provider.Response{ToolCalls: toolCallsOf("ws_web_search")}
			}
			return provider.Response{Text: "done"}
		}, chats)
		if vision {
			markChatModelVision(t, e)
		}
		e.builtin.image = append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...)
		run, _ := e.runCollecting(t, toolRunPrep(e.ws.ID))
		if run.statusValue() != "completed" {
			t.Fatalf("vision %v: status = %q (%q)", vision, run.statusValue(), runError(t, run))
		}
		ids := chats.blobIDs()
		reqs := e.stub.requests()
		if len(ids) != 1 || len(reqs) != 2 {
			t.Fatalf("vision %v: blob rows %v, model requests %d", vision, ids, len(reqs))
		}
		live, err := json.Marshal(reqs[1].Messages)
		if err != nil {
			t.Fatal(err)
		}
		if want := "[image " + ids[0] + "]"; !strings.Contains(string(live), want) {
			t.Fatalf("vision %v: model messages = %s, want %s", vision, live, want)
		}
		if got := strings.Contains(string(live), "image_url"); got != vision {
			t.Fatalf("vision %v: picture sent = %v: %s", vision, got, live)
		}
	}
}

// A binary resource a tool returned is stored once as a chat blob of its own
// type, and the model reads a reference line for it, never the bytes.
func TestChatToolFileResultStoredOnceAndReferenced(t *testing.T) {
	chats := &blobCountingChats{ChatStore: store.NewMemoryChatStore(0), ids: map[string]bool{}}
	e := newChatToolEnvWithChats(t, func(n int, _ inference.Request) provider.Response {
		if n < 2 {
			return provider.Response{ToolCalls: toolCallsOf("ws_web_search")}
		}
		return provider.Response{Text: "done"}
	}, chats)
	e.builtin.files = []mcpgw.Content{{Type: "resource", Data: []byte("%PDF-"), MimeType: "application/pdf", URI: "https://x/r.pdf"}}
	run, _ := e.runCollecting(t, toolRunPrep(e.ws.ID))
	if run.statusValue() != "completed" {
		t.Fatalf("status = %q (%q)", run.statusValue(), runError(t, run))
	}
	ids := chats.blobIDs()
	if len(ids) != 1 {
		t.Fatalf("blob rows = %d (%v), want 1", len(ids), ids)
	}
	row, err := chats.ChatStore.ChatBlobByID(context.Background(), ids[0])
	if err != nil || row.ContentType != "application/pdf" {
		t.Fatalf("blob row = %+v (%v)", row, err)
	}
	reqs := e.stub.requests()
	if len(reqs) != 3 {
		t.Fatalf("model requests = %d, want 3", len(reqs))
	}
	live, err := json.Marshal(reqs[2].Messages)
	if err != nil {
		t.Fatal(err)
	}
	if want := `[file ` + ids[0] + ` \"r.pdf\" application/pdf 5 bytes]`; !strings.Contains(string(live), want) {
		t.Fatalf("model messages = %s, want %s", live, want)
	}
	if strings.Contains(string(live), "base64") {
		t.Fatalf("model messages carry bytes: %s", live)
	}
}

// The binary bytes of one run are bounded: once chatRunBinaryBudget is used
// up, a further binary result is the too-large note before it is ever
// encoded, and the run goes on. Each file here fits; the two together do not.
func TestChatToolBinaryBytesBoundedPerRun(t *testing.T) {
	old := chatRunBinaryBudget
	chatRunBinaryBudget = 8
	t.Cleanup(func() { chatRunBinaryBudget = old })
	chats := &blobCountingChats{ChatStore: store.NewMemoryChatStore(0), ids: map[string]bool{}}
	e := newChatToolEnvWithChats(t, func(n int, _ inference.Request) provider.Response {
		if n < 2 {
			return provider.Response{ToolCalls: toolCallsOf("ws_web_search")}
		}
		return provider.Response{Text: "done"}
	}, chats)
	e.builtin.files = []mcpgw.Content{{Type: "resource", Data: []byte("%PDF-"), MimeType: "application/pdf", URI: "https://x/r.pdf"}}
	e.builtin.filesEvery = true
	run, _ := e.runCollecting(t, toolRunPrep(e.ws.ID))
	if run.statusValue() != "completed" {
		t.Fatalf("status = %q (%q)", run.statusValue(), runError(t, run))
	}
	if ids := chats.blobIDs(); len(ids) != 1 {
		t.Fatalf("blob rows = %v; want the first file only", ids)
	}
	reqs := e.stub.requests()
	if len(reqs) != 3 {
		t.Fatalf("model requests = %d, want 3", len(reqs))
	}
	live, err := json.Marshal(reqs[2].Messages)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(live), `\"r.pdf\" application/pdf 5 bytes]`) || !strings.Contains(string(live), "[file omitted: too large]") {
		t.Fatalf("model messages = %s; want the first file's line and the second's note", live)
	}
}

// The budget counts every binary part of a result, an image's too, and a
// result past it keeps its text.
func TestStoredToolResultBudget(t *testing.T) {
	budget := int64(6)
	res := storedToolResult("c1", mcpgw.Result{Content: []mcpgw.Content{
		{Type: "text", Text: "t"},
		{Type: "image", Data: []byte("1234"), MimeType: "image/png"},
		{Type: "audio", Data: []byte("1234"), MimeType: "audio/wav"},
		{Type: "resource", Data: []byte("12"), MimeType: "application/pdf"},
		{Type: "image", Data: []byte("1"), MimeType: "image/png"},
	}}, &budget)
	got := toolResultText(res.Content)
	if want := "t\n[image]\n[file omitted: too large]\n[file file.pdf]\n[image omitted: too large]"; got != want {
		t.Fatalf("parts = %q; want %q", got, want)
	}
	if budget != 0 {
		t.Fatalf("budget left = %d; want 0", budget)
	}
}

// markChatModelVision gives qwen-coder (the run tests' model) a vision "yes",
// so ChatModelSupport reports image input for it.
func markChatModelVision(t *testing.T, e *chatToolEnv) {
	t.Helper()
	routes, ok := e.srv.Routes.(*routing.MemoryStore)
	if !ok {
		t.Fatalf("routes = %T", e.srv.Routes)
	}
	if err := routes.UpsertMappingCapabilities(context.Background(), "route_mock_qwen", []routing.CapabilityRow{{
		Capability: routing.CapabilityVision, Verdict: routing.CapabilityYes,
		Source: routing.CapabilitySourceVisionBenchmark, CheckedAt: time.Now().UTC(),
	}}); err != nil {
		t.Fatal(err)
	}
}

// An image the chat blob store refuses (here SVG) is a text note in the live
// round as well as in the stored document: a vision model never receives it
// as an image part, so the run completes instead of failing upstream.
func TestChatToolRefusedImageNotSentLive(t *testing.T) {
	e := newChatToolEnv(t, func(n int, _ inference.Request) provider.Response {
		if n == 0 {
			return provider.Response{ToolCalls: toolCallsOf("ws_web_search")}
		}
		return provider.Response{Text: "done"}
	})
	markChatModelVision(t, e)
	e.builtin.image = []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`)
	e.builtin.imageMime = "image/svg+xml"
	run, _ := e.runCollecting(t, toolRunPrep(e.ws.ID))
	if run.statusValue() != "completed" {
		t.Fatalf("status = %q (%q)", run.statusValue(), runError(t, run))
	}
	reqs := e.stub.requests()
	if len(reqs) != 2 {
		t.Fatalf("model requests = %d, want 2", len(reqs))
	}
	live, err := json.Marshal(reqs[1].Messages)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(live), "image/svg") || !strings.Contains(string(live), "[image omitted: unsupported image type]") {
		t.Fatalf("live round = %s, want the note and no SVG image", live)
	}
	_, msgs := e.doc(t, e.chatID)
	if len(msgs) < 3 || !strings.Contains(string(msgs[2]["content"]), "[image omitted: unsupported image type]") {
		t.Fatalf("stored result = %s, want the note", msgs[2]["content"])
	}
}

// A vision model gets an accepted tool image in the live round: the tool
// message points at the next message, which carries the image part.
func TestChatToolImageSentLiveToVisionModel(t *testing.T) {
	e := newChatToolEnv(t, func(n int, _ inference.Request) provider.Response {
		if n == 0 {
			return provider.Response{ToolCalls: toolCallsOf("ws_web_search")}
		}
		return provider.Response{Text: "done"}
	})
	markChatModelVision(t, e)
	e.builtin.image = append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...)
	run, _ := e.runCollecting(t, toolRunPrep(e.ws.ID))
	if run.statusValue() != "completed" {
		t.Fatalf("status = %q (%q)", run.statusValue(), runError(t, run))
	}
	reqs := e.stub.requests()
	if len(reqs) != 2 {
		t.Fatalf("model requests = %d, want 2", len(reqs))
	}
	live, err := json.Marshal(reqs[1].Messages)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(live), "data:image/png;base64,") || !strings.Contains(string(live), "[images returned by ws_web_search]") {
		t.Fatalf("live round = %s, want the PNG image part", live)
	}
}

// The full grant belongs to the interactive session caller only: a bearer
// caller is bound by its own token's MCP access, and with a run-as token by
// both sets.
func TestChatToolPrincipalSessionVsBearer(t *testing.T) {
	e := newChatToolEnv(t, func(int, inference.Request) provider.Response { return provider.Response{Text: "ok"} })
	dir := e.srv.users.(*portal.MemoryDirectory)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	if err := dir.CreatePlainToken(context.Background(), store.TokenRecord{
		ID: "tok_runas", UserID: "usr_dev", Name: "runas", Status: store.TokenStatusActive, Scopes: `["gateway:use"]`,
		McpAccess: auth.McpAccessAll, CreatedAt: now, UpdatedAt: now,
	}, "runas-secret"); err != nil {
		t.Fatal(err)
	}
	e.dir.selected["tok_wsonly"] = []string{e.ws.ID}
	bearer := func(id, access string) auth.Token {
		return auth.Token{ID: id, UserID: "usr_dev", Active: true, Scopes: []string{"gateway:use"}, McpAccess: access}
	}
	for _, tc := range []struct {
		name      string
		caller    auth.Token
		runAs     string
		tools     []string
		fullGrant bool
	}{
		{"session", e.owner, "", []string{"box_run", "ws_web_search"}, true},
		{"bearer none", bearer("tok_dev", auth.McpAccessNone), "", nil, false},
		{"bearer selected", bearer("tok_wsonly", auth.McpAccessSelected), "", []string{"ws_web_search"}, false},
		{"session with run-as", e.owner, "tok_runas", []string{"box_run", "ws_web_search"}, false},
		{"bearer selected with run-as", bearer("tok_wsonly", auth.McpAccessSelected), "tok_runas", []string{"ws_web_search"}, false},
		{"bearer none with run-as", bearer("tok_dev", auth.McpAccessNone), "tok_runas", nil, false},
	} {
		e.stub.reset()
		prep := toolRunPrep(e.ws.ID, e.box.ID)
		prep.Settings.RunAsTokenID = tc.runAs
		run, _ := e.runCollectingAs(t, tc.caller, prep)
		if run.statusValue() != "completed" {
			t.Fatalf("%s: status %q (%q)", tc.name, run.statusValue(), runError(t, run))
		}
		got := toolNames(e.stub.requests()[0])
		if !slices.Equal(got, tc.tools) && (len(got) != 0 || len(tc.tools) != 0) {
			t.Fatalf("%s: tools %v, want %v", tc.name, got, tc.tools)
		}
		if len(tc.tools) == 0 {
			continue
		}
		p, _ := e.srv.chatRunTools(context.Background(), tc.caller, prep.Settings)
		if p.FullGrant != tc.fullGrant {
			t.Fatalf("%s: full grant %v, want %v", tc.name, p.FullGrant, tc.fullGrant)
		}
	}
}

// A call the user's Stop cuts short is stored canceled, not as a failure of
// the server.
func TestChatToolCanceledCall(t *testing.T) {
	e := newChatToolEnv(t, func(int, inference.Request) provider.Response {
		return provider.Response{ToolCalls: toolCallsOf("ws_web_search", "ws_web_search")}
	})
	e.builtin.onCall = func(ctx context.Context, _, _ string) {
		e.srv.ChatRuns.Get(e.chatID).cancelContext()
		<-ctx.Done()
	}
	run, events := e.runCollecting(t, toolRunPrep(e.ws.ID))
	if run.statusValue() != "canceled" {
		t.Fatalf("status = %q (%q)", run.statusValue(), runError(t, run))
	}
	_, msgs := e.doc(t, e.chatID)
	if !slices.Equal(roles(msgs), []string{"user", "assistant", "tool", "tool", "assistant"}) || msgs[4].str("status") != "canceled" {
		t.Fatalf("stored = %v", roles(msgs))
	}
	// The call in flight and the one never reached are both answered canceled.
	for _, m := range msgs[2:4] {
		if m.str("outcome") != "canceled" || !strings.Contains(string(m["content"]), "canceled") {
			t.Fatalf("tool message = %v", m)
		}
	}
	var results int
	for _, ev := range events {
		if ev.Type == "tool_result" && ev.Outcome == "canceled" {
			results++
		}
	}
	if results != 2 || e.builtin.callsTo("ws") != 1 {
		t.Fatalf("canceled events = %d, calls = %d", results, e.builtin.callsTo("ws"))
	}
}

// Calls the loop answers itself leave the same call record /mcp would.
func TestChatToolLocalRefusalsRecorded(t *testing.T) {
	e := newChatToolEnv(t, func(n int, _ inference.Request) provider.Response {
		if n == 0 {
			return provider.Response{ToolCalls: []inference.ToolCall{
				{Name: "ws_nope", Arguments: `{}`},
				{Name: "ws_web_search", Arguments: `[1]`},
			}}
		}
		return provider.Response{Text: "done"}
	})
	run, _ := e.runCollecting(t, toolRunPrep(e.ws.ID))
	if run.statusValue() != "completed" {
		t.Fatalf("status = %q (%q)", run.statusValue(), runError(t, run))
	}
	rows := e.calls.all()
	if len(rows) != 2 || e.builtin.callsTo("ws") != 0 {
		t.Fatalf("records = %+v, calls %d", rows, e.builtin.callsTo("ws"))
	}
	if r := rows[0]; r.Endpoint != mcpgw.EndpointChat || r.Outcome != mcpgw.OutcomeRefused || r.ErrorCode != "unknown_tool" || r.Tool != "nope" {
		t.Fatalf("unknown tool record = %+v", r)
	}
	if r := rows[1]; r.Outcome != mcpgw.OutcomeToolError || r.ErrorCode != "invalid_arguments" || r.Tool != "web_search" {
		t.Fatalf("invalid arguments record = %+v", r)
	}
}

// Once the call budget is spent, a call needing approval is answered
// tool_call_limit at once: the user is never asked to approve a call that
// could only be refused.
func TestChatToolLimitBeforeApproval(t *testing.T) {
	e := newChatToolEnv(t, func(n int, req inference.Request) provider.Response {
		switch {
		case len(req.Tools) == 0:
			return provider.Response{Text: "final"}
		case n < 16:
			return provider.Response{ToolCalls: toolCallsOf("ws_web_search", "ws_web_search", "ws_web_search")}
		}
		return provider.Response{ToolCalls: toolCallsOf("ws_web_search", "ws_web_search", "box_run")}
	})
	run, _ := e.runCollecting(t, toolRunPrep(e.ws.ID, e.box.ID))
	if run.statusValue() != "completed" {
		t.Fatalf("status = %q (%q), want completed (nothing to approve)", run.statusValue(), runError(t, run))
	}
	_, msgs := e.doc(t, e.chatID)
	if ids := pendingIDs(t, msgs); len(ids) != 0 {
		t.Fatalf("pending = %v", ids)
	}
	last := msgs[len(msgs)-2]
	if last.str("role") != "tool" || !strings.Contains(string(last["content"]), "tool_call_limit") {
		t.Fatalf("the box call = %v", last)
	}
}

// A run that ends waiting announces it on its done event.
func TestChatAwaitingApprovalDoneEvent(t *testing.T) {
	e := newChatToolEnv(t, func(int, inference.Request) provider.Response {
		return provider.Response{ToolCalls: toolCallsOf("box_run")}
	})
	_, events := e.runCollecting(t, toolRunPrep(e.box.ID))
	if len(events) == 0 {
		t.Fatal("no events")
	}
	done := events[len(events)-1]
	if done.Event != "done" || done.Status != runStatusAwaitingApproval || done.Err != "" {
		t.Fatalf("last event = %+v", done)
	}
}

func TestStoredToolResultKeepsBinaryAsFile(t *testing.T) {
	pdf, wav := []byte("%PDF-"), []byte("RIFFxxxxWAVE")
	res := storedToolResult("c1", mcpgw.Result{Content: []mcpgw.Content{
		{Type: "resource", Data: pdf, MimeType: "application/pdf", URI: "https://x/r.pdf"},
		{Type: "audio", Data: wav, MimeType: "audio/wav"},
		{Type: "resource", Text: "plain"},
		{Type: "resource", Data: []byte("a,b"), MimeType: "text/csv; charset=utf-8", URI: "https://x/t.csv"},
		{Type: "resource", Data: []byte("x"), MimeType: "Application/PDF"},
		{Type: "resource", Data: []byte("x"), MimeType: "bogus"},
		{Type: "audio"},
		{Type: "resource"},
		{Type: "resource", MimeType: "text/plain"},
	}}, nil)
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
		File struct {
			URL, Name string
			MimeType  string `json:"mime_type"`
			Size      int
		} `json:"file"`
	}
	if err := json.Unmarshal(res.Content, &parts); err != nil || len(parts) != 9 {
		t.Fatalf("parts = %s (%v)", res.Content, err)
	}
	if p := parts[0]; p.Type != "file" || p.File.Name != "r.pdf" || p.File.MimeType != "application/pdf" || p.File.Size != 5 ||
		p.File.URL != "data:application/pdf;base64,"+base64.StdEncoding.EncodeToString(pdf) {
		t.Fatalf("pdf part = %+v", p)
	}
	if p := parts[1]; p.Type != "file" || p.File.Name != "file.wav" || p.File.MimeType != "audio/wav" || p.File.Size != len(wav) {
		t.Fatalf("audio part = %+v", p)
	}
	if parts[2].Type != "text" || parts[2].Text != "plain" {
		t.Fatalf("text resource = %+v", parts[2])
	}
	for i, want := range map[int]string{3: "data:text/csv;base64,", 4: "data:application/pdf;base64,", 5: "data:application/octet-stream;base64,"} {
		if u := parts[i].File.URL; !strings.HasPrefix(u, want) || parts[i].File.MimeType != strings.TrimSuffix(strings.TrimPrefix(want, "data:"), ";base64,") {
			t.Fatalf("part %d = %+v, want url prefix %s", i, parts[i], want)
		}
	}
	for _, i := range []int{6, 7} {
		if parts[i].Type != "text" || parts[i].Text != "[empty file omitted]" {
			t.Fatalf("empty part %d = %+v", i, parts[i])
		}
	}
	// An empty text resource is an empty text, not a missing file.
	if parts[8].Type != "text" || parts[8].Text != "" {
		t.Fatalf("empty text resource = %+v", parts[8])
	}
	if s := string(res.Content); strings.Contains(s, "[binary resource omitted]") || strings.Contains(s, "[audio omitted]") {
		t.Fatalf("content = %s", s)
	}
	if got := toolResultText(res.Content); !strings.Contains(got, "[file r.pdf]") || !strings.Contains(got, "[file file.wav]") {
		t.Fatalf("event text = %q", got)
	}
}

// A chat keeps a built-in's file under the name it gives (web_fetch: the
// Content-Disposition name) rather than the URI's last segment; an unclean
// name falls back to the URI.
func TestStoredToolResultPrefersTheContentName(t *testing.T) {
	res := storedToolResult("c1", mcpgw.Result{Content: []mcpgw.Content{
		{Type: "resource", Data: []byte("%PDF-"), MimeType: "application/pdf", URI: "https://x/download?id=5", Name: "report.pdf"},
		{Type: "resource", Data: []byte("%PDF-"), MimeType: "application/pdf", URI: "https://x/r.pdf", Name: "inv\u202efdp.exe"},
	}}, nil)
	var parts []struct {
		File struct{ Name string } `json:"file"`
	}
	if err := json.Unmarshal(res.Content, &parts); err != nil || len(parts) != 2 {
		t.Fatalf("parts = %s (%v)", res.Content, err)
	}
	if parts[0].File.Name != "report.pdf" || parts[1].File.Name != "r.pdf" {
		t.Fatalf("names = %q, %q; want report.pdf, r.pdf", parts[0].File.Name, parts[1].File.Name)
	}
}

// saveToChatEnv is a chat whose model calls ws_web_search once with args: ws
// is a web search server with the stored settings wsSettings, files a files
// server whose write tools need filesApproval.
func saveToChatEnv(t *testing.T, args, wsSettings, filesApproval string) *chatToolEnv {
	t.Helper()
	e := newChatToolEnv(t, func(n int, _ inference.Request) provider.Response {
		if n == 0 {
			return provider.Response{ToolCalls: []inference.ToolCall{{Name: "ws_web_search", Arguments: args}}}
		}
		return provider.Response{Text: "done"}
	})
	e.ws = routing.McpServer{ID: "srv_ws", Slug: "ws", Name: "ws", Kind: mcpconf.KindWebSearch, Enabled: true, Settings: json.RawMessage(wsSettings)}
	filesSrv := routing.McpServer{ID: "srv_files", Slug: "files", Name: "files", Kind: mcpconf.KindFiles, Enabled: true}
	e.dir.granted["usr_dev"] = []routing.McpServer{e.ws, filesSrv}
	g, err := mcpgw.New(mcpgw.Options{
		Directory: e.dir,
		Calls:     e.calls,
		Builtins: map[string]mcpgw.Builtin{
			mcpconf.KindWebSearch: e.builtin,
			mcpconf.KindFiles:     files.New(&fileService{s: e.srv, fs: &fakeAreaFS{}}, files.Options{}),
		},
		Settings: func(srv routing.McpServer) (int, string) {
			if srv.Kind == mcpconf.KindFiles {
				return 1000, filesApproval
			}
			return 1000, mcpconf.ApprovalAuto
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.srv.mcp = g
	return e
}

func TestChatToolWithSaveToWaitsForApproval(t *testing.T) {
	const saving = `{"q":"go","save_to":"/me/page.html"}`
	// Files rules (the default) and a files server whose writes need approval:
	// the save asks, though web search itself is auto.
	e := saveToChatEnv(t, saving, `{}`, mcpconf.ApprovalRequired)
	run, _ := e.runCollecting(t, toolRunPrep("srv_ws", "srv_files"))
	if got := run.statusValue(); got != runStatusAwaitingApproval {
		t.Fatalf("status = %q (%q), want awaiting_approval", got, runError(t, run))
	}
	_, msgs := e.doc(t, e.chatID)
	if ids := pendingIDs(t, msgs); len(ids) != 1 || e.builtin.callsTo("ws") != 0 {
		t.Fatalf("pending = %v, ws calls %d; want the save waiting", ids, e.builtin.callsTo("ws"))
	}

	// The same files server not selected in the chat: still asks (the files
	// rules are not known to be met, so the save fails closed).
	e = saveToChatEnv(t, saving, `{}`, mcpconf.ApprovalAuto)
	if run, _ := e.runCollecting(t, toolRunPrep("srv_ws")); run.statusValue() != runStatusAwaitingApproval {
		t.Fatalf("files server outside the selection: status = %q, want awaiting_approval", run.statusValue())
	}

	for name, c := range map[string]struct{ args, settings, approval string }{
		"without save_to":         {`{"q":"go"}`, `{}`, mcpconf.ApprovalRequired},
		"save_to empty":           {`{"q":"go","save_to":""}`, `{}`, mcpconf.ApprovalRequired},
		"files writes auto":       {saving, `{}`, mcpconf.ApprovalAuto},
		"area rights suffice":     {saving, `{"save_to":"area_rights"}`, mcpconf.ApprovalRequired},
		"explicit files rules ok": {saving, `{"save_to":"files_rules"}`, mcpconf.ApprovalAuto},
	} {
		e := saveToChatEnv(t, c.args, c.settings, c.approval)
		run, _ := e.runCollecting(t, toolRunPrep("srv_ws", "srv_files"))
		if got := run.statusValue(); got != "completed" || e.builtin.callsTo("ws") != 1 {
			t.Errorf("%s: status = %q (%q), ws calls %d; want the call to run", name, got, runError(t, run), e.builtin.callsTo("ws"))
		}
	}
}
