// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/store"
	"slices"
	"strings"
	"testing"
)

// pendingDoc is a chat whose last answer waits for an approval: round one ran
// c1 (auto) and waits for c2 (required).
const pendingDoc = `{"settings":{"model":"m","mcp_server_ids":["srv_a"]},"messages":[` +
	`{"id":"u1","role":"user","content":"search"},` +
	`{"content":"looking","id":"a1","pending_approval":["c2"],"role":"assistant","status":"awaiting_approval",` +
	`"tool_calls":[{"id":"c1","server_slug":"web","tool":"search","arguments":{"q":"x"}},{"id":"c2","server_slug":"box","tool":"run","arguments":{}}]},` +
	`{"content":[{"text":"hits","type":"text"}],"id":"msg_tool_c1","outcome":"ok","role":"tool","tool_call_id":"c1"}]}`

func chatSummary(t *testing.T, e *blobTestEnv, chatID string) ChatSummaryDTO {
	t.Helper()
	list, err := e.svc.ListChats(context.Background(), e.owner)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range list {
		if c.ID == chatID {
			return c
		}
	}
	t.Fatalf("chat %s not listed", chatID)
	return ChatSummaryDTO{}
}

func TestChatSummaryReportsPendingApproval(t *testing.T) {
	ctx := context.Background()
	e := newBlobTestEnv(t, false, 0)
	chatID := e.newChat(t, pendingDoc)
	if !chatSummary(t, e, chatID).PendingApproval {
		t.Fatal("a created chat waiting for an approval is not flagged")
	}
	other := e.emptyChat(t)
	if chatSummary(t, e, other).PendingApproval {
		t.Fatal("an empty chat is flagged")
	}
	// A save that drops the pending ids clears the flag.
	cleared := json.RawMessage(strings.Replace(pendingDoc, `"pending_approval":["c2"],`, "", 1))
	if _, err := e.svc.SaveChat(ctx, e.owner, chatID, UpdateChatRequest{Content: &cleared}); err != nil {
		t.Fatal(err)
	}
	if chatSummary(t, e, chatID).PendingApproval {
		t.Fatal("the flag survived a save without pending ids")
	}
	// A commit ending awaiting_approval sets it again.
	turn := AssistantTurn{Rounds: []ToolRound{roundOf("", []StoredToolCall{{ID: "c9", ServerSlug: "box", Tool: "run"}}, nil, "c9")}}
	if _, err := e.send(other, json.RawMessage(`"go"`)); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.CommitAssistant(ctx, e.owner, other, turn, "awaiting_approval"); err != nil {
		t.Fatal(err)
	}
	if !chatSummary(t, e, other).PendingApproval {
		t.Fatal("a commit ending awaiting_approval is not flagged")
	}
}

func TestNewMessageDeniesPending(t *testing.T) {
	e := newBlobTestEnv(t, false, 0)
	chatID := e.newChat(t, pendingDoc)
	history, err := e.send(chatID, json.RawMessage(`"never mind"`))
	if err != nil {
		t.Fatal(err)
	}
	d := readToolsDoc(t, e.stored(t, chatID))
	roles := []string{}
	for _, m := range d.Messages {
		roles = append(roles, strField(m, "role"))
	}
	if !slices.Equal(roles, []string{"user", "assistant", "tool", "tool", "user"}) {
		t.Fatalf("roles = %v", roles)
	}
	a := d.Messages[1]
	if _, has := a["pending_approval"]; has || strField(a, "status") != "complete" {
		t.Fatalf("assistant still waits: %v", a)
	}
	denied := d.Messages[3]
	if strField(denied, "tool_call_id") != "c2" || strField(denied, "outcome") != "tool_error" || !strings.Contains(string(denied["content"]), "denied_by_user") {
		t.Fatalf("denied result = %v", denied)
	}
	if chatSummary(t, e, chatID).PendingApproval {
		t.Fatal("the chat is still flagged")
	}
	// The model is told: both calls are replayed with their results.
	var replayed []string
	for _, m := range history {
		if m.Role == "tool" {
			replayed = append(replayed, m.ToolCallID+"="+string(m.Content))
		}
	}
	if len(replayed) != 2 || !strings.Contains(replayed[1], "denied_by_user") {
		t.Fatalf("replayed tool results = %v", replayed)
	}
}

func TestPrepareChatApprovalRun(t *testing.T) {
	ctx := context.Background()
	e := newBlobTestEnv(t, false, 0)
	empty := e.emptyChat(t)
	if _, err := e.svc.PrepareChatApprovalRun(ctx, e.owner, empty, ChatApprovalRequest{}); !errors.Is(err, ErrChatNoPendingApproval) {
		t.Fatalf("no pending: err = %v", err)
	}
	if _, err := e.svc.ChatPendingApproval(ctx, e.owner, empty); err != nil {
		t.Fatalf("ChatPendingApproval(empty): %v", err)
	}
	chatID := e.newChat(t, pendingDoc)
	if ids, err := e.svc.ChatPendingApproval(ctx, e.owner, chatID); err != nil || !slices.Equal(ids, []string{"c2"}) {
		t.Fatalf("ChatPendingApproval = %v, %v", ids, err)
	}
	if _, err := e.svc.PrepareChatApprovalRun(ctx, e.owner, chatID, ChatApprovalRequest{Decisions: []ChatApprovalDecision{{CallID: "c1", Allow: true}}}); !errors.Is(err, ErrChatNoPendingApproval) {
		t.Fatalf("a decision for a call that does not wait: err = %v", err)
	}
	if _, err := e.svc.PrepareChatApprovalRun(ctx, chatToken("usr_other"), chatID, ChatApprovalRequest{}); !errors.Is(err, ErrChatNotFound) {
		t.Fatalf("foreign chat: err = %v", err)
	}
	yes := true
	run, err := e.svc.PrepareChatApprovalRun(ctx, e.owner, chatID, ChatApprovalRequest{
		Decisions: []ChatApprovalDecision{{CallID: "c2", Allow: true}}, AlwaysAllowChat: &yes,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Rounds) != 1 || len(run.Rounds[0].ToolResults) != 1 || !slices.Equal(run.Rounds[0].PendingApproval, []string{"c2"}) || run.Rounds[0].Content != "looking" {
		t.Fatalf("rounds = %+v", run.Rounds)
	}
	if !run.Allowed["c2"] || !run.Settings.ToolsAlwaysAllow || !slices.Equal(run.Settings.McpServerIDs, []string{"srv_a"}) {
		t.Fatalf("allowed = %v, settings = %+v", run.Allowed, run.Settings)
	}
	if len(run.History) != 1 || run.History[0].Role != "user" {
		t.Fatalf("history = %+v, want the messages before the waiting answer", run.History)
	}
	// Claimed: the document no longer waits, the setting is stored.
	raw := e.stored(t, chatID)
	if strings.Contains(string(raw), "pending_approval") || !strings.Contains(string(raw), `"tools_always_allow":true`) {
		t.Fatalf("document after the claim = %s", raw)
	}
	if chatSummary(t, e, chatID).PendingApproval {
		t.Fatal("the chat is still flagged after the claim")
	}
	if _, err := e.svc.PrepareChatApprovalRun(ctx, e.owner, chatID, ChatApprovalRequest{Decisions: []ChatApprovalDecision{{CallID: "c2", Allow: true}}}); !errors.Is(err, ErrChatNoPendingApproval) {
		t.Fatalf("a second answer: err = %v", err)
	}
}

func TestToolRoundsHistory(t *testing.T) {
	e := newBlobTestEnv(t, false, 0)
	chatID := e.emptyChat(t)
	rounds := []ToolRound{
		roundOf("a", []StoredToolCall{{ID: "c1", ServerSlug: "web", Tool: "search", Arguments: json.RawMessage(`{"q":1}`)}, {ID: "c2", ServerSlug: "web", Tool: "x"}},
			[]StoredToolResult{textResult("c1", "r1"), {ToolCallID: "c2", Content: json.RawMessage(`[{"type":"image","data":"iVBORw0KGgo=","mimeType":"image/png"}]`), Outcome: "ok"}}),
		roundOf("", []StoredToolCall{{ID: "c3", ServerSlug: "web", Tool: "y"}}, nil), // unanswered: left out
	}
	got, err := e.svc.ToolRoundsHistory(context.Background(), chatID, rounds, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || got[0].Role != "assistant" || len(got[0].ToolCalls) != 2 || got[0].ToolCalls[0].Function.Name != "web_search" ||
		got[1].ToolCallID != "c1" || got[2].ToolCallID != "c2" || got[3].Role != "user" || !strings.Contains(string(got[3].Content), "image_url") {
		t.Fatalf("history = %+v", got)
	}
	got, err = e.svc.ToolRoundsHistory(context.Background(), chatID, rounds, false)
	if err != nil || len(got) != 3 || !strings.Contains(string(got[2].Content), "image omitted") {
		t.Fatalf("non-vision history = %+v, %v", got, err)
	}
}

func TestChatMcpServersFollowsRunAsToken(t *testing.T) {
	m := newMcpFixture(t)
	a, b := m.grantTwo(t)
	m.s.chats = store.NewMemoryChatStore(0)
	owner := token("usr_pdirect")
	newChat := func(runAs string) string {
		t.Helper()
		settings, _ := json.Marshal(map[string]any{"model": "m", "run_as_token_id": runAs})
		dto, err := m.s.CreateChat(m.ctx, owner, CreateChatRequest{Content: json.RawMessage(`{"settings":` + string(settings) + `,"messages":[]}`)})
		if err != nil {
			t.Fatal(err)
		}
		return dto.ID
	}
	servers := func(chatID string) []string {
		t.Helper()
		got, err := m.s.ChatMcpServers(m.ctx, owner, chatID)
		if err != nil {
			t.Fatal(err)
		}
		if got == nil {
			t.Fatal("nil list")
		}
		return refSlugs(got)
	}
	selected := m.newUserToken(t, CreateTokenRequest{Name: "sel", McpAccess: sp("selected"), McpServerIDs: ssp(b.ID)})
	none := m.newUserToken(t, CreateTokenRequest{Name: "none", McpAccess: sp("none")})
	if got := servers(newChat(selected.ID)); !slices.Equal(got, []string{b.Slug}) {
		t.Fatalf("run-as selected = %v, want [%s]", got, b.Slug)
	}
	if got := servers(newChat(none.ID)); len(got) != 0 {
		t.Fatalf("run-as none = %v, want []", got)
	}
	if got := servers(newChat("")); !slices.Equal(got, []string{a.Slug, b.Slug}) {
		t.Fatalf("no run-as = %v, want the full grant", got)
	}
	if _, err := m.s.ChatMcpServers(m.ctx, token("usr_pgroup"), newChat("")); !errors.Is(err, ErrChatNotFound) {
		t.Fatalf("foreign chat: err = %v", err)
	}
	setMcpModule(t, m.s, false)
	if got := servers(newChat("")); len(got) != 0 {
		t.Fatalf("module off = %v, want []", got)
	}
}

func TestVoiceTurnDeniesPending(t *testing.T) {
	e := newBlobTestEnv(t, false, 0)
	chatID := e.newChat(t, pendingDoc)
	if err := e.svc.CommitVoiceTurn(context.Background(), e.owner, chatID, "spoken", AssistantTurn{Content: "answer"}, "complete"); err != nil {
		t.Fatal(err)
	}
	d := readToolsDoc(t, e.stored(t, chatID))
	roles := []string{}
	for _, m := range d.Messages {
		roles = append(roles, strField(m, "role"))
	}
	if !slices.Equal(roles, []string{"user", "assistant", "tool", "tool", "user", "assistant"}) || !strings.Contains(string(d.Messages[3]["content"]), "denied_by_user") {
		t.Fatalf("roles = %v", roles)
	}
}
