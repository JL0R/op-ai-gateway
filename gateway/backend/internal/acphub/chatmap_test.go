// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"context"
	"encoding/json"
	"fmt"
	"op-ai-gateway/internal/acp"
	"op-ai-gateway/internal/routing"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// sameJSON compares two JSON documents by value.
func sameJSON(t *testing.T, got, want []byte) bool {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("got is not JSON: %v (%s)", err, got)
	}
	if err := json.Unmarshal(want, &w); err != nil {
		t.Fatalf("want is not JSON: %v (%s)", err, want)
	}
	return reflect.DeepEqual(g, w)
}

// TestMapUpdateKinds runs the golden fixtures (testdata/agent_updates.json, which the
// portal's chat renderer tests copy): one case per update kind, each the turn its updates
// map to.
func TestMapUpdateKinds(t *testing.T) {
	raw, err := os.ReadFile("testdata/agent_updates.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name    string            `json:"name"`
		Updates []json.RawMessage `json:"updates"`
		Changed []bool            `json:"changed"`
		Turn    json.RawMessage   `json:"turn"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			turn := NewAgentTurn()
			for i, u := range tc.Updates {
				kinds[acp.UpdateKind(u)] = true
				if got := MapUpdate(&turn, u); got != tc.Changed[i] {
					t.Fatalf("update %d (%s): changed = %v, want %v", i, acp.UpdateKind(u), got, tc.Changed[i])
				}
			}
			got, err := json.Marshal(turn)
			if err != nil {
				t.Fatal(err)
			}
			if !sameJSON(t, got, tc.Turn) {
				t.Fatalf("turn = %s\nwant  %s", got, tc.Turn)
			}
		})
	}
	for _, k := range []string{
		"agent_message_chunk", "agent_thought_chunk", "tool_call", "tool_call_update", "plan", "user_message_chunk",
		"available_commands_update", "current_mode_update", "config_option_update", "session_info_update", "usage_update",
	} {
		if !kinds[k] {
			t.Errorf("no golden case covers %s", k)
		}
	}
}

func TestToolCallUpdateMergesById(t *testing.T) {
	turn := NewAgentTurn()
	for _, u := range []string{
		`{"sessionUpdate":"tool_call","toolCallId":"a","title":"Run tests","kind":"execute","status":"pending"}`,
		`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"x"}}`,
		`{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"y"}}`,
		`{"sessionUpdate":"tool_call","toolCallId":"b","title":"Read","kind":"read","status":"pending"}`,
		// An update to a call in an earlier message of the turn changes it there.
		`{"sessionUpdate":"tool_call_update","toolCallId":"a","status":"completed","content":[{"type":"content","content":{"type":"text","text":"ok"}}]}`,
		// Absent fields keep their values; present ones replace.
		`{"sessionUpdate":"tool_call_update","toolCallId":"b","title":"Read go.mod"}`,
	} {
		if !MapUpdate(&turn, json.RawMessage(u)) {
			t.Fatalf("not applied: %s", u)
		}
	}
	if len(turn.Messages) != 3 {
		t.Fatalf("messages = %+v", turn.Messages)
	}
	a := turn.Messages[0].AgentToolCalls
	if len(a) != 1 || a[0].ID != "a" || a[0].Status != "completed" || a[0].Title != "Run tests" || a[0].Kind != "execute" ||
		!strings.Contains(string(a[0].Content), `"ok"`) {
		t.Fatalf("call a = %+v", a)
	}
	b := turn.Messages[2].AgentToolCalls
	if len(b) != 1 || b[0].ID != "b" || b[0].Title != "Read go.mod" || b[0].Status != "pending" || b[0].Kind != "read" {
		t.Fatalf("call b = %+v", b)
	}
	// An update for an id never seen adds the call.
	if !MapUpdate(&turn, json.RawMessage(`{"sessionUpdate":"tool_call_update","toolCallId":"c","status":"failed"}`)) {
		t.Fatal("unknown id not added")
	}
	if c := turn.Messages[2].AgentToolCalls; len(c) != 2 || c[1].ID != "c" || c[1].Status != "failed" {
		t.Fatalf("call c = %+v", c)
	}
	// An update without an id changes nothing.
	if MapUpdate(&turn, json.RawMessage(`{"sessionUpdate":"tool_call_update","status":"failed"}`)) {
		t.Fatal("update without id applied")
	}
}

func TestPlanReplaces(t *testing.T) {
	turn := NewAgentTurn()
	MapUpdate(&turn, json.RawMessage(`{"sessionUpdate":"plan","entries":[{"content":"one","priority":"high","status":"pending"}]}`))
	MapUpdate(&turn, json.RawMessage(`{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"u"}}`))
	MapUpdate(&turn, json.RawMessage(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"a"}}`))
	MapUpdate(&turn, json.RawMessage(`{"sessionUpdate":"plan","entries":[{"content":"two","priority":"low","status":"completed"}]}`))
	plans := 0
	for _, m := range turn.Messages {
		if len(m.Plan) > 0 {
			plans++
			if strings.Contains(string(m.Plan), "one") || !strings.Contains(string(m.Plan), "two") {
				t.Fatalf("plan not replaced: %s", m.Plan)
			}
		}
	}
	if plans != 1 || len(turn.Messages[0].Plan) == 0 {
		t.Fatalf("want one plan on the turn's first assistant message: %+v", turn.Messages)
	}
}

// toolDoc is a chat document with n agent tool calls of size bytes of content each,
// one call per assistant message, plus a user message carrying text.
func toolDoc(t *testing.T, n, size int) ChatDoc {
	t.Helper()
	doc := ChatDoc{Messages: []json.RawMessage{json.RawMessage(`{"id":"m_user","role":"user","content":"keep me"}`)}}
	big := strings.Repeat("x", size)
	for i := range n {
		content, _ := json.Marshal([]map[string]any{{"type": "content", "content": map[string]string{"type": "text", "text": big}}})
		msg, _ := json.Marshal(map[string]any{
			"id": fmt.Sprintf("m_%d", i), "role": "assistant", "content": fmt.Sprintf("answer %d", i), "agent": true,
			"agent_tool_calls": []map[string]any{{"id": fmt.Sprintf("c_%d", i), "title": "t", "content": json.RawMessage(content)}},
		})
		doc.Messages = append(doc.Messages, msg)
	}
	return doc
}

func toolContents(t *testing.T, doc ChatDoc) []string {
	t.Helper()
	var out []string
	for _, raw := range doc.Messages {
		var m struct {
			Calls []struct {
				Content json.RawMessage `json:"content"`
			} `json:"agent_tool_calls"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		for _, c := range m.Calls {
			out = append(out, string(c.Content))
		}
	}
	return out
}

func TestCompactKeepsLast20(t *testing.T) {
	doc := toolDoc(t, 30, 4096)
	before, _ := json.Marshal(doc)
	// Room for the last 20 calls' content, not for all 30.
	limit := len(before) - 5*4096
	if !Compact(&doc, CompactKeep, limit) {
		t.Fatal("compacted document does not fit")
	}
	contents := toolContents(t, doc)
	if len(contents) != 30 {
		t.Fatalf("%d tool calls, want 30", len(contents))
	}
	marker, _ := json.Marshal(CompactedMarker)
	for i, c := range contents {
		compacted := c == string(marker)
		if (i < 10) != compacted {
			t.Fatalf("call %d compacted = %v (content %.40s)", i, compacted, c)
		}
	}
	after, _ := json.Marshal(doc)
	if len(after) > limit {
		t.Fatalf("size %d over limit %d", len(after), limit)
	}
	// The messages themselves stay intact.
	if !strings.Contains(string(after), `"keep me"`) || !strings.Contains(string(after), `"answer 0"`) || !strings.Contains(string(after), `"answer 29"`) {
		t.Fatalf("message text lost: %.300s", after)
	}
	// A document that fits is left as it is.
	small := toolDoc(t, 30, 10)
	raw, _ := json.Marshal(small)
	if !Compact(&small, CompactKeep, len(raw)) {
		t.Fatal("fitting document reported as not fitting")
	}
	again, _ := json.Marshal(small)
	if string(again) != string(raw) {
		t.Fatal("a fitting document was changed")
	}
}

// docSink renders the turns into one chat document the way the portal sink does
// (RenderPrompt, RenderTurn, Compact) with a small size limit.
type docSink struct {
	mu    sync.Mutex
	doc   ChatDoc
	limit int
	turn  string
	n     int
}

func (d *docSink) write(m []json.RawMessage) error {
	ReplaceTurn(&d.doc, d.turn, m)
	if !Compact(&d.doc, CompactKeep, d.limit) {
		return ErrDocumentFull
	}
	return nil
}

func (d *docSink) AppendTurn(_ context.Context, _ string, m ChatMessage) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.n++
	d.turn = fmt.Sprintf("msg_%d", d.n)
	d.doc.Messages = append(d.doc.Messages, RenderPrompt(d.turn, m))
	return nil
}

func (d *docSink) Checkpoint(_ context.Context, _ string, m ChatMessage) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.write(RenderTurn(d.turn, m, true))
}

func (d *docSink) Commit(_ context.Context, _ string, m ChatMessage) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.write(RenderTurn(d.turn, m, false))
}

func TestCompactDocumentFullEndsSession(t *testing.T) {
	huge := ChatDoc{Messages: []json.RawMessage{json.RawMessage(`{"role":"assistant","content":"` + strings.Repeat("y", 2048) + `"}`)}}
	if Compact(&huge, CompactKeep, 1024) {
		t.Fatal("one message larger than the limit reported as fitting")
	}

	f := newFixture(t, nil)
	sink := &docSink{limit: 4096}
	f.hub.d.Chat = sink
	f.relay.script = func(int) agentScript {
		return agentScript{prompt: func(ctx context.Context, a *fakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
			a.update(ctx, `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"`+strings.Repeat("z", 8192)+`"}}`)
			return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
		}}
	}
	s, _ := f.start()
	if err := f.hub.Prompt(f.ctx, s.ID, "portal:x", []acp.ContentBlock{{Type: "text", Text: "go"}}); err != nil {
		t.Fatal(err)
	}
	f.waitState(s.ID, routing.AgentStateEnded)
	if row := f.row(s.ID); row.EndReason != routing.AgentEndDocumentFull {
		t.Fatalf("end reason %q, want document_full", row.EndReason)
	}
}

func TestRenderTurnStatusAndInterrupt(t *testing.T) {
	updates := []json.RawMessage{json.RawMessage(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi"}}`)}
	doc := ChatDoc{}
	doc.Messages = append(doc.Messages, RenderPrompt("msg_1", ChatMessage{Role: RoleUser, From: "acp:c1", Prompt: []acp.ContentBlock{{Type: "text", Text: "q"}}}))
	ReplaceTurn(&doc, "msg_1", RenderTurn("msg_1", ChatMessage{Role: RoleAssistant, Updates: updates, Pending: []string{"req_1"}}, true))
	if got := LastTurnID(doc); got != "msg_1" {
		t.Fatalf("last turn %q", got)
	}
	raw, _ := json.Marshal(doc)
	for _, want := range []string{`"origin":"acp"`, `"turn_id":"msg_1"`, `"status":"pending"`, `"pending_approval":["req_1"]`, `"content":"hi"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("live doc lacks %s: %s", want, raw)
		}
	}
	if !MarkInterrupted(&doc) {
		t.Fatal("live turn not marked")
	}
	raw, _ = json.Marshal(doc)
	if !strings.Contains(string(raw), `"stop_reason":"interrupted"`) || strings.Contains(string(raw), "pending_approval") {
		t.Fatalf("interrupted doc = %s", raw)
	}
	if MarkInterrupted(&doc) {
		t.Fatal("marked twice")
	}
	// A committed turn is final.
	ReplaceTurn(&doc, "msg_1", RenderTurn("msg_1", ChatMessage{Role: RoleAssistant, Updates: updates, StopReason: acp.StopEndTurn}, false))
	if MarkInterrupted(&doc) {
		t.Fatal("committed turn marked interrupted")
	}
	raw, _ = json.Marshal(doc)
	if !strings.Contains(string(raw), `"stop_reason":"end_turn"`) || !strings.Contains(string(raw), `"status":"complete"`) {
		t.Fatalf("committed doc = %s", raw)
	}
	// A prompt the agent never answered gets an interrupted answer.
	doc.Messages = append(doc.Messages, RenderPrompt("msg_2", ChatMessage{Role: RoleUser, Prompt: []acp.ContentBlock{{Type: "text", Text: "again"}}}))
	if !MarkInterrupted(&doc) {
		t.Fatal("unanswered prompt not marked")
	}
	var last map[string]any
	_ = json.Unmarshal(doc.Messages[len(doc.Messages)-1], &last)
	if last["role"] != "assistant" || last["stop_reason"] != "interrupted" || last["turn_id"] != "msg_2" {
		t.Fatalf("last = %v", last)
	}
}
