// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"op-ai-gateway/internal/store"
	"strings"
	"testing"
)

type roundsTestMsg struct {
	ID         string `json:"id"`
	Role       string `json:"role"`
	ToolCallID string `json:"tool_call_id"`
	ToolCalls  []struct {
		ID string `json:"id"`
	} `json:"tool_calls"`
}

func roundsTestMessages(t *testing.T, content json.RawMessage) []roundsTestMsg {
	t.Helper()
	var doc struct {
		Messages []roundsTestMsg `json:"messages"`
	}
	if err := json.Unmarshal(content, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Messages
}

func roundsTestCall(id string) StoredToolCall {
	return StoredToolCall{ID: id, ServerSlug: "img", Tool: "generate_image", Arguments: json.RawMessage(`{}`)}
}

func roundsTestChat(t *testing.T, svc *Service, content string) string {
	t.Helper()
	created, err := svc.CreateChat(context.Background(), chatToken("usr_a"), CreateChatRequest{Content: json.RawMessage(content)})
	if err != nil {
		t.Fatal(err)
	}
	return created.ID
}

func TestToolCheckpointWhileCallRunsKeepsOneRound(t *testing.T) {
	ctx := context.Background()
	svc := NewService(ServiceDeps{Chats: store.NewMemoryChatStore(0)})
	owner := chatToken("usr_a")
	chatID := roundsTestChat(t, svc, `{"settings":{},"messages":[{"id":"u1","role":"user","content":"hi"}]}`)

	running := AssistantTurn{Rounds: []ToolRound{{ToolCalls: []StoredToolCall{roundsTestCall("call_a")}}}}
	for range 3 {
		if _, err := svc.CheckpointToolAssistant(ctx, owner, chatID, running); err != nil {
			t.Fatal(err)
		}
	}
	first, _ := svc.GetChat(ctx, owner, chatID)
	roundID := roundsTestMessages(t, first.Content)[1].ID

	done := AssistantTurn{
		Content: "done",
		Rounds: []ToolRound{{
			ToolCalls:   []StoredToolCall{roundsTestCall("call_a")},
			ToolResults: []StoredToolResult{{ToolCallID: "call_a", Content: json.RawMessage(`[{"type":"text","text":"ok"}]`), Outcome: "ok"}},
		}},
	}
	if err := svc.CommitAssistant(ctx, owner, chatID, done, "complete"); err != nil {
		t.Fatal(err)
	}
	got, _ := svc.GetChat(ctx, owner, chatID)
	msgs := roundsTestMessages(t, got.Content)
	var roles []string
	for _, m := range msgs {
		roles = append(roles, m.Role)
		if strings.Contains(m.ID, "_final_final") {
			t.Fatalf("id grew by checkpoint: %s", m.ID)
		}
	}
	if strings.Join(roles, ",") != "user,assistant,tool,assistant" {
		t.Fatalf("roles = %v, document %s", roles, got.Content)
	}
	if msgs[1].ID != roundID || msgs[3].ID != roundID+"_final" {
		t.Fatalf("ids = %q, %q; want %q and %q_final", msgs[1].ID, msgs[3].ID, roundID, roundID)
	}
}

func TestToolCheckpointKeepsEarlierRoundsOnce(t *testing.T) {
	ctx := context.Background()
	svc := NewService(ServiceDeps{Chats: store.NewMemoryChatStore(0)})
	owner := chatToken("usr_a")
	chatID := roundsTestChat(t, svc, `{"settings":{},"messages":[{"id":"u1","role":"user","content":"hi"}]}`)

	turn := AssistantTurn{Rounds: []ToolRound{
		{
			ToolCalls:   []StoredToolCall{roundsTestCall("call_a")},
			ToolResults: []StoredToolResult{{ToolCallID: "call_a", Content: json.RawMessage(`[{"type":"text","text":"ok"}]`), Outcome: "ok"}},
		},
		{ToolCalls: []StoredToolCall{roundsTestCall("call_b")}},
	}}
	for range 2 {
		if _, err := svc.CheckpointToolAssistant(ctx, owner, chatID, turn); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := svc.GetChat(ctx, owner, chatID)
	counts := map[string]int{}
	for _, m := range roundsTestMessages(t, got.Content) {
		for _, c := range m.ToolCalls {
			counts[c.ID]++
		}
	}
	if counts["call_a"] != 1 || counts["call_b"] != 1 {
		t.Fatalf("call counts = %v, document %s", counts, got.Content)
	}
}

func rawMsgs(items ...string) []json.RawMessage {
	out := make([]json.RawMessage, len(items))
	for i, s := range items {
		out[i] = json.RawMessage(s)
	}
	return out
}

func roundsTestAssistant(id string, calls ...string) string {
	if len(calls) == 0 {
		return `{"id":"` + id + `","role":"assistant","content":"x"}`
	}
	parts := make([]string, len(calls))
	for i, c := range calls {
		parts[i] = `{"id":"` + c + `"}`
	}
	return `{"id":"` + id + `","role":"assistant","tool_calls":[` + strings.Join(parts, ",") + `]}`
}

func TestDropStaleToolRounds(t *testing.T) {
	user := `{"id":"u","role":"user","content":"hi"}`
	tool := func(call string) string {
		return `{"id":"t_` + call + `","role":"tool","tool_call_id":"` + call + `"}`
	}
	tests := []struct {
		name string
		in   []json.RawMessage
		want []string // ids kept, in order
	}{
		{
			"nothing stale", rawMsgs(user, roundsTestAssistant("a1", "call_a"), tool("call_a"), roundsTestAssistant("a1_final")),
			[]string{"u", "a1", "t_call_a", "a1_final"},
		},
		{
			"three copies", rawMsgs(user, roundsTestAssistant("c1", "call_a"), roundsTestAssistant("c2", "call_a"), roundsTestAssistant("c3", "call_a"), tool("call_a"), roundsTestAssistant("c3_final")),
			[]string{"u", "c3", "t_call_a", "c3_final"},
		},
		{
			"copy of a subset", rawMsgs(user, roundsTestAssistant("c1", "call_a"), roundsTestAssistant("c2", "call_a", "call_b")),
			[]string{"u", "c2"},
		},
		{
			"earlier round not fully repeated", rawMsgs(user, roundsTestAssistant("r1", "call_a", "call_b"), roundsTestAssistant("r2", "call_a")),
			[]string{"u", "r1", "r2"},
		},
		{
			"multi-round copies leave orphan results",
			rawMsgs(user,
				roundsTestAssistant("r1", "call_a"), tool("call_a"), roundsTestAssistant("r2", "call_b"),
				roundsTestAssistant("r1b", "call_a"), tool("call_a"), roundsTestAssistant("r2b", "call_b"),
				roundsTestAssistant("r1c", "call_a"), tool("call_a"), roundsTestAssistant("r2c", "call_b"),
				tool("call_b"), roundsTestAssistant("r1c_final")),
			[]string{"u", "r1c", "t_call_a", "r2c", "t_call_b", "r1c_final"},
		},
		{
			"a call without an id is never a copy",
			rawMsgs(user, roundsTestAssistant("c1", ""), roundsTestAssistant("c2", "")),
			[]string{"u", "c1", "c2"},
		},
		{
			"separate turns", rawMsgs(user, roundsTestAssistant("a1", "call_a"), user, roundsTestAssistant("a2", "call_b")),
			[]string{"u", "a1", "u", "a2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := dropStaleToolRounds(tt.in)
			var ids []string
			for _, m := range roundsTestMessages(t, json.RawMessage(`{"messages":[`+joinRaw(out)+`]}`)) {
				ids = append(ids, m.ID)
			}
			if strings.Join(ids, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("kept %v, want %v", ids, tt.want)
			}
			if len(out) == len(tt.in) && &out[0] != &tt.in[0] {
				t.Fatal("unchanged input must come back as the same slice")
			}
		})
	}
}

func joinRaw(msgs []json.RawMessage) string {
	parts := make([]string, len(msgs))
	for i, m := range msgs {
		parts[i] = string(m)
	}
	return strings.Join(parts, ",")
}

func TestGetChatRepairsDamagedDocument(t *testing.T) {
	ctx := context.Background()
	svc := NewService(ServiceDeps{Chats: store.NewMemoryChatStore(0)})
	owner := chatToken("usr_a")

	damaged := `{"settings":{},"messages":[` + joinRaw(rawMsgs(
		`{"id":"u1","role":"user","content":"hi"}`,
		roundsTestAssistant("msg_35d3", "call_a"),
		roundsTestAssistant("msg_35d3_final", "call_a"),
		roundsTestAssistant("msg_35d3_final_final", "call_a"),
		`{"id":"msg_tool_call_a","role":"tool","tool_call_id":"call_a","outcome":"ok"}`,
		roundsTestAssistant("msg_35d3_final_final_final"),
	)) + `]}`
	got, err := svc.GetChat(ctx, owner, roundsTestChat(t, svc, damaged))
	if err != nil {
		t.Fatal(err)
	}
	copies := 0
	for _, m := range roundsTestMessages(t, got.Content) {
		copies += len(m.ToolCalls)
	}
	if copies != 1 {
		t.Fatalf("served %d copies of the round, want 1: %s", copies, got.Content)
	}
	var ids []string
	for _, m := range roundsTestMessages(t, got.Content) {
		ids = append(ids, m.ID)
	}
	if want := "u1,msg_35d3_final_final,msg_tool_call_a,msg_35d3_final_final_final"; strings.Join(ids, ",") != want {
		t.Fatalf("kept ids %v, want %s", ids, want)
	}

	clean := `{"settings":{"a":1},"messages":[{"id":"u1","role":"user","content":"hi"},{"id":"a1","role":"assistant","content":"yo"}]}`
	got, err = svc.GetChat(ctx, owner, roundsTestChat(t, svc, clean))
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Content) != clean {
		t.Fatalf("undamaged content changed:\n got %s\nwant %s", got.Content, clean)
	}
}

func TestApprovalContinuationCheckpointsKeepOneRound(t *testing.T) {
	ctx := context.Background()
	e := newBlobTestEnv(t, false, 0)
	chatID := e.newChat(t, `{"settings":{},"messages":[{"id":"u1","role":"user","content":"go"}]}`)

	waiting := AssistantTurn{Rounds: []ToolRound{{ToolCalls: []StoredToolCall{roundsTestCall("call_a")}, PendingApproval: []string{"call_a"}}}}
	if err := e.svc.CommitAssistant(ctx, e.owner, chatID, waiting, "awaiting_approval"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.PrepareChatApprovalRun(ctx, e.owner, chatID, ChatApprovalRequest{Decisions: []ChatApprovalDecision{{CallID: "call_a", Allow: true}}}); err != nil {
		t.Fatal(err)
	}
	running := AssistantTurn{Rounds: []ToolRound{{ToolCalls: []StoredToolCall{roundsTestCall("call_a")}}}}
	for range 3 {
		if _, err := e.svc.CheckpointToolAssistant(ctx, e.owner, chatID, running); err != nil {
			t.Fatal(err)
		}
	}
	done := AssistantTurn{Content: "done", Rounds: []ToolRound{{
		ToolCalls:   []StoredToolCall{roundsTestCall("call_a")},
		ToolResults: []StoredToolResult{{ToolCallID: "call_a", Content: json.RawMessage(`[{"type":"text","text":"ok"}]`), Outcome: "ok"}},
	}}}
	if err := e.svc.CommitAssistant(ctx, e.owner, chatID, done, "complete"); err != nil {
		t.Fatal(err)
	}
	msgs := roundsTestMessages(t, e.stored(t, chatID))
	var roles []string
	for _, m := range msgs {
		roles = append(roles, m.Role)
		if strings.Contains(m.ID, "_final_final") {
			t.Fatalf("id grew by checkpoint: %s", m.ID)
		}
	}
	if strings.Join(roles, ",") != "user,assistant,tool,assistant" || msgs[3].ID != msgs[1].ID+"_final" {
		t.Fatalf("roles = %v, ids = %+v", roles, msgs)
	}
}
