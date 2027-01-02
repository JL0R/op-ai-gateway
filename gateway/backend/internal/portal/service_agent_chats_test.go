// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"testing"
)

// dividerChat seeds chat "chat_a" of usr_a with one message, binds it to
// session 1, then to session 2 (which appends the divider), and returns the
// messages of the document.
func dividerChat(t *testing.T, e *areaEnv) []json.RawMessage {
	t.Helper()
	e.chat("chat_a", "usr_a")
	row, err := e.chats.ChatByID(e.ctx, "chat_a")
	if err != nil {
		t.Fatal(err)
	}
	upd, err := e.svc.sealedChatUpdate(row, row.Title, json.RawMessage(`{"messages":[{"id":"msg_1","role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.chats.UpdateChat(e.ctx, upd); err != nil {
		t.Fatal(err)
	}
	owner := auth.Token{UserID: "usr_a"}
	for _, id := range []string{"ags_00000000000000000000000000000001", "ags_00000000000000000000000000000002"} {
		if err := e.svc.BindAgentChat(e.ctx, owner, "chat_a", ChatRunSettings{AgentTemplateID: "agt_1", AgentSessionID: id}); err != nil {
			t.Fatal(err)
		}
	}
	return chatMessages(t, e, "chat_a")
}

func chatMessages(t *testing.T, e *areaEnv, chat string) []json.RawMessage {
	t.Helper()
	row, err := e.chats.ChatByID(e.ctx, chat)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := e.svc.agentChatDoc(row)
	if err != nil {
		t.Fatal(err)
	}
	return doc.Messages
}

func TestMarkAgentResumeSetsDivider(t *testing.T) {
	e := newAreaEnv(t)
	before := dividerChat(t, e)
	if len(before) != 2 {
		t.Fatalf("messages = %d, want the user message and the divider", len(before))
	}
	var orig map[string]json.RawMessage
	if err := json.Unmarshal(before[1], &orig); err != nil {
		t.Fatal(err)
	}
	sid := "ags_00000000000000000000000000000002"
	if err := e.svc.MarkAgentResume(e.ctx, auth.Token{UserID: "usr_a"}, "chat_a", sid, routing.AgentResumeState); err != nil {
		t.Fatal(err)
	}
	after := chatMessages(t, e, "chat_a")
	if len(after) != 2 || string(after[0]) != string(before[0]) {
		t.Fatalf("messages changed beyond the divider: %s", after)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(after[1], &got); err != nil {
		t.Fatal(err)
	}
	if string(got["agent_resume"]) != `"state"` {
		t.Fatalf("agent_resume = %s", got["agent_resume"])
	}
	for k, v := range orig {
		if string(got[k]) != string(v) {
			t.Fatalf("field %s = %s, want %s", k, got[k], v)
		}
	}
	if len(got) != len(orig)+1 {
		t.Fatalf("fields = %d, want %d", len(got), len(orig)+1)
	}
}

// TestMarkAgentResumeModes: none is written like state and transcript; any
// other mode (load_failed, empty, unknown) is refused and leaves the divider.
func TestMarkAgentResumeModes(t *testing.T) {
	e := newAreaEnv(t)
	dividerChat(t, e)
	owner := auth.Token{UserID: "usr_a"}
	sid := "ags_00000000000000000000000000000002"
	for _, mode := range []string{routing.AgentResumeLoadFailed, "", "memory"} {
		before := chatMessages(t, e, "chat_a")
		if err := e.svc.MarkAgentResume(e.ctx, owner, "chat_a", sid, mode); !errors.Is(err, ErrAgentResumeModeInvalid) {
			t.Fatalf("mode %q: err = %v, want ErrAgentResumeModeInvalid", mode, err)
		}
		after := chatMessages(t, e, "chat_a")
		for i := range before {
			if string(after[i]) != string(before[i]) {
				t.Fatalf("mode %q changed message %d: %s", mode, i, after[i])
			}
		}
	}
	if err := e.svc.MarkAgentResume(e.ctx, owner, "chat_a", sid, routing.AgentResumeNone); err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(chatMessages(t, e, "chat_a")[1], &got); err != nil {
		t.Fatal(err)
	}
	if string(got["agent_resume"]) != `"none"` {
		t.Fatalf("agent_resume = %s, want none", got["agent_resume"])
	}
}

func TestMarkAgentResumeWithoutDividerNoop(t *testing.T) {
	e := newAreaEnv(t)
	before := dividerChat(t, e)
	owner := auth.Token{UserID: "usr_a"}
	if err := e.svc.MarkAgentResume(e.ctx, owner, "chat_a", "ags_00000000000000000000000000000009", routing.AgentResumeTranscript); err != nil {
		t.Fatal(err)
	}
	after := chatMessages(t, e, "chat_a")
	if len(after) != len(before) {
		t.Fatalf("messages = %d, want %d", len(after), len(before))
	}
	for i := range before {
		if string(after[i]) != string(before[i]) {
			t.Fatalf("message %d changed: %s", i, after[i])
		}
	}
	if err := e.svc.MarkAgentResume(e.ctx, auth.Token{UserID: "usr_b"}, "chat_a", "ags_00000000000000000000000000000002", routing.AgentResumeState); err == nil {
		t.Fatal("a stranger marked the divider")
	}
	if err := e.svc.MarkAgentResume(e.ctx, owner, "chat_missing", "ags_1", routing.AgentResumeState); err == nil {
		t.Fatal("missing chat must fail")
	}
}

func TestAgentSessionDTOCarriesResume(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	e.chat("chat_a", "usr_a")
	s1 := e.stateSession(t, tpl.ID, "ags_00000000000000000000000000000001", "chat_a", routing.AgentStateEnded, nil)
	s2 := e.stateSession(t, tpl.ID, "ags_00000000000000000000000000000002", "chat_a", routing.AgentStateEnded, func(s *routing.AgentSession) {
		s.ResumedFrom, s.ResumeMode = s1.ID, routing.AgentResumeTranscript
	})
	n := e.svc.newAgentSessionNames()
	n.tokens[""] = "" // the test service has no token store
	d := n.dto(e.ctx, s2, true)
	if d.ResumedFrom != s1.ID || d.ResumeMode != routing.AgentResumeTranscript {
		t.Fatalf("dto = %+v", d)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["resumed_from"] != s1.ID || m["resume_mode"] != "transcript" {
		t.Fatalf("json = %s", raw)
	}
	raw, _ = json.Marshal(n.dto(e.ctx, s1, true))
	m = nil
	if json.Unmarshal(raw, &m) != nil || m["resumed_from"] != nil || m["resume_mode"] != nil {
		t.Fatalf("fresh session json = %s", raw)
	}
}
