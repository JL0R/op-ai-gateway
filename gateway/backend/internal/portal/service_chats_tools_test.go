// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

type toolsDoc struct {
	Messages []map[string]json.RawMessage `json:"messages"`
}

func readToolsDoc(t *testing.T, raw json.RawMessage) toolsDoc {
	t.Helper()
	var d toolsDoc
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("stored document: %v", err)
	}
	return d
}

func strField(m map[string]json.RawMessage, k string) string {
	var s string
	_ = json.Unmarshal(m[k], &s)
	return s
}

func textResult(id, text string) StoredToolResult {
	return StoredToolResult{ToolCallID: id, Content: json.RawMessage(fmt.Sprintf(`[{"type":"text","text":%q}]`, text)), Outcome: "ok"}
}

func TestWriteAssistantWritesToolMessages(t *testing.T) {
	ctx := context.Background()
	e := newBlobTestEnv(t, false, 0)
	chatID := e.emptyChat(t)
	if _, err := e.send(chatID, json.RawMessage(`"search it"`)); err != nil {
		t.Fatal(err)
	}
	turn := AssistantTurn{
		Content:         "calling",
		ToolCalls:       []StoredToolCall{{ID: "c1", ServerSlug: "web", Tool: "search", Arguments: json.RawMessage(`{"q":"x"}`)}, {ID: "c2", ServerSlug: "web", Tool: "fetch"}},
		ToolResults:     []StoredToolResult{textResult("c1", "first")},
		PendingApproval: []string{"c2"},
	}
	for range 2 { // a checkpoint, then the commit: the block is replaced, not duplicated
		if err := e.svc.CommitAssistant(ctx, e.owner, chatID, turn, "awaiting_approval"); err != nil {
			t.Fatalf("CommitAssistant: %v", err)
		}
	}
	d := readToolsDoc(t, e.stored(t, chatID))
	if len(d.Messages) != 3 {
		t.Fatalf("messages = %d, want user + assistant + 1 tool", len(d.Messages))
	}
	a, tm := d.Messages[1], d.Messages[2]
	if strField(a, "role") != "assistant" || strField(tm, "role") != "tool" {
		t.Fatalf("roles = %s, %s", a["role"], tm["role"])
	}
	if got := string(a["pending_approval"]); got != `["c2"]` {
		t.Fatalf("pending_approval = %s", got)
	}
	var calls []StoredToolCall
	if err := json.Unmarshal(a["tool_calls"], &calls); err != nil || len(calls) != 2 || calls[0].Tool != "search" || string(calls[1].Arguments) != "{}" {
		t.Fatalf("tool_calls = %s (%v)", a["tool_calls"], err)
	}
	if strField(tm, "tool_call_id") != "c1" || strField(tm, "outcome") != "ok" || !strings.Contains(string(tm["content"]), "first") {
		t.Fatalf("tool message = %v", tm)
	}
	// order is preserved across several results
	turn.ToolResults = []StoredToolResult{textResult("c2", "second"), textResult("c1", "first")}
	turn.PendingApproval = nil
	if err := e.svc.CommitAssistant(ctx, e.owner, chatID, turn, "complete"); err != nil {
		t.Fatal(err)
	}
	d = readToolsDoc(t, e.stored(t, chatID))
	if len(d.Messages) != 4 || strField(d.Messages[2], "tool_call_id") != "c2" || strField(d.Messages[3], "tool_call_id") != "c1" {
		t.Fatalf("order not preserved: %d messages", len(d.Messages))
	}
	if _, has := d.Messages[1]["pending_approval"]; has {
		t.Fatal("pending_approval written for an empty list")
	}
}

func TestBuildAPIHistoryReplaysToolCalls(t *testing.T) {
	msgs := []json.RawMessage{
		json.RawMessage(`{"id":"u","role":"user","content":"hi"}`),
		json.RawMessage(`{"id":"a","role":"assistant","content":"","tool_calls":[{"id":"c1","server_slug":"web","tool":"search","arguments":{"q":"x"}},{"id":"c2","server_slug":"web","tool":"lost","arguments":{}}]}`),
		json.RawMessage(`{"id":"t","role":"tool","tool_call_id":"c1","outcome":"ok","content":[{"type":"text","text":"found"}]}`),
		json.RawMessage(`{"id":"o","role":"tool","tool_call_id":"zz","content":"orphan"}`),
	}
	h := buildAPIHistory("", msgs)
	if len(h) != 3 {
		t.Fatalf("history = %d messages, want 3 (orphan dropped)", len(h))
	}
	if len(h[1].ToolCalls) != 1 {
		t.Fatalf("unanswered call replayed: %+v", h[1].ToolCalls)
	}
	call := h[1].ToolCalls[0]
	if call.ID != "c1" || call.Type != "function" || call.Function.Name != "web_search" || call.Function.Arguments != `{"q":"x"}` {
		t.Fatalf("call = %+v", call)
	}
	if h[2].Role != "tool" || h[2].ToolCallID != "c1" || string(h[2].Content) != `"found"` {
		t.Fatalf("tool message = %+v", h[2])
	}
	raw, _ := json.Marshal(h[1])
	if !strings.Contains(string(raw), `"name":"web_search"`) || !strings.Contains(string(raw), `"arguments":"{\"q\":\"x\"}"`) || strings.Contains(string(raw), `"Name"`) {
		t.Fatalf("wire shape = %s", raw)
	}
	raw, _ = json.Marshal(h[2])
	if !strings.Contains(string(raw), `"tool_call_id":"c1"`) {
		t.Fatalf("wire shape = %s", raw)
	}
}

func TestStoredResultCut(t *testing.T) {
	ctx := context.Background()
	e := newBlobTestEnv(t, false, 0)
	chatID := e.emptyChat(t)
	if _, err := e.send(chatID, json.RawMessage(`"go"`)); err != nil {
		t.Fatal(err)
	}
	turn := AssistantTurn{
		Content:     "done",
		ToolCalls:   []StoredToolCall{{ID: "c1", ServerSlug: "s", Tool: "t"}},
		ToolResults: []StoredToolResult{textResult("c1", strings.Repeat("ä", 30_000))},
	}
	if err := e.svc.CommitAssistant(ctx, e.owner, chatID, turn, "complete"); err != nil {
		t.Fatal(err)
	}
	tm := readToolsDoc(t, e.stored(t, chatID)).Messages[2]
	var parts []struct{ Text string }
	if err := json.Unmarshal(tm["content"], &parts); err != nil || len(parts) != 1 {
		t.Fatalf("content = %.100s (%v)", tm["content"], err)
	}
	if !strings.HasSuffix(parts[0].Text, "[truncated: 10000 characters omitted]") || utf8.RuneCountInString(parts[0].Text) != 20_000+len("\n[truncated: 10000 characters omitted]") {
		t.Fatalf("stored text has %d chars", utf8.RuneCountInString(parts[0].Text))
	}
	// the live view of the same text is far longer than the stored one
	live := ToolResultForModel(textResult("c1", strings.Repeat("a", 150_000)), true)
	var s string
	_ = json.Unmarshal(live, &s)
	if !strings.HasSuffix(s, "[truncated: 50000 characters omitted]") {
		t.Fatalf("live cut: %d chars", len(s))
	}
}

func TestCutToolTextIsIdempotent(t *testing.T) {
	once := CutToolText(strings.Repeat("x", 5000), 2000)
	if CutToolText(once, 2000) != once {
		t.Fatal("cutting twice changed the text")
	}
	if got := CutToolText(once, 1000); !strings.HasSuffix(got, "[truncated: 4000 characters omitted]") {
		t.Fatalf("recut = ...%s", got[len(got)-40:])
	}
	if CutToolText("short", 10) != "short" {
		t.Fatal("short text changed")
	}
}

func TestCompactionKeepsAnswer(t *testing.T) {
	ctx := context.Background()
	e := newBlobTestEnv(t, false, 0)
	chatID := e.emptyChat(t)
	if _, err := e.send(chatID, json.RawMessage(`"go"`)); err != nil {
		t.Fatal(err)
	}
	// Each round stores five 20 000 character results; 40 rounds reach ~4 MB, past
	// the 80 % line, and the document would break the 4 MiB cap without compaction.
	for round := range 40 {
		var calls []StoredToolCall
		var results []StoredToolResult
		for i := range 5 {
			id := fmt.Sprintf("r%dc%d", round, i)
			calls = append(calls, StoredToolCall{ID: id, ServerSlug: "s", Tool: "t"})
			results = append(results, textResult(id, strings.Repeat("y", 30_000)))
		}
		if err := e.svc.CommitAssistant(ctx, e.owner, chatID, AssistantTurn{Content: "round", ToolCalls: calls, ToolResults: results}, "complete"); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		// the next user turn keeps the earlier answers in the document
		if _, err := e.send(chatID, json.RawMessage(`"more"`)); err != nil {
			t.Fatalf("send %d: %v", round, err)
		}
	}
	raw := e.stored(t, chatID)
	if float64(len(raw)) > ToolResultCompactAt*MaxChatContentBytes+200_000 {
		t.Fatalf("document is %d bytes, compaction did not hold it near 80 %%", len(raw))
	}
	d := readToolsDoc(t, raw)
	first, last := "", ""
	for _, m := range d.Messages {
		if strField(m, "role") == "tool" {
			if first == "" {
				first = string(m["content"])
			}
			last = string(m["content"])
		}
	}
	if !strings.Contains(first, "characters omitted") || len(first) > 2_500 {
		t.Fatalf("oldest result not compacted to 2000: %d bytes", len(first))
	}
	if len(last) < 20_000 {
		t.Fatalf("newest result compacted needlessly: %d bytes", len(last))
	}
}

func TestToolImagesStoredAsBlobs(t *testing.T) {
	ctx := context.Background()
	e := newBlobTestEnv(t, true, 0)
	chatID := e.emptyChat(t)
	if _, err := e.send(chatID, json.RawMessage(`"draw"`)); err != nil {
		t.Fatal(err)
	}
	raw := blobTestBytes(2<<10, 5)
	content := fmt.Sprintf(`[{"type":"text","text":"made"},{"type":"image","data":%q,"mimeType":"image/png"}]`,
		strings.TrimPrefix(dataURL("image/png", raw), "data:image/png;base64,"))
	turn := AssistantTurn{
		Content:     "here",
		ToolCalls:   []StoredToolCall{{ID: "c1", ServerSlug: "images", Tool: "generate_image"}},
		ToolResults: []StoredToolResult{{ToolCallID: "c1", Content: json.RawMessage(content), Outcome: "ok"}},
	}
	if err := e.svc.CommitAssistant(ctx, e.owner, chatID, turn, "complete"); err != nil {
		t.Fatal(err)
	}
	doc := e.stored(t, chatID)
	if strings.Contains(string(doc), "base64") {
		t.Fatalf("inline image in the document: %.300s", doc)
	}
	urls := storedImageURLs(t, doc)
	if len(urls) != 1 || !strings.HasPrefix(urls[0], gatewayBlobPrefix) {
		t.Fatalf("urls = %v", urls)
	}
	row, err := e.mem.ChatBlobByID(ctx, strings.TrimPrefix(urls[0], gatewayBlobPrefix))
	if err != nil || row.ChatID != chatID || row.ContentType != "image/png" {
		t.Fatalf("blob row = %+v (%v)", row, err)
	}
}

func TestToolResultForModel(t *testing.T) {
	res := StoredToolResult{Content: json.RawMessage(`[{"type":"text","text":"a"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}},{"type":"resource","resource":{"uri":"u","text":"doc"}}]`)}
	got := string(ToolResultForModel(res, false))
	if got != `"a\n[image omitted: model has no image input]\ndoc"` {
		t.Fatalf("no vision = %s", got)
	}
	var parts []map[string]any
	if err := json.Unmarshal(ToolResultForModel(res, true), &parts); err != nil || len(parts) != 3 || parts[1]["type"] != "image_url" || parts[2]["text"] != "doc" {
		t.Fatalf("vision = %s (%v)", ToolResultForModel(res, true), err)
	}
	if got := string(ToolResultForModel(StoredToolResult{Content: json.RawMessage(`"plain"`)}, false)); got != `"plain"` {
		t.Fatalf("string content = %s", got)
	}
}

// A document with no tool calls is written exactly as before: the earlier
// messages byte for byte, the assistant message with the keys it always had.
func TestToolFreeDocumentStaysByteIdentical(t *testing.T) {
	ctx := context.Background()
	e := newBlobTestEnv(t, false, 0)
	user := `{"id":"msg_u1","role":"user","content":"hi"}`
	old := `{"id":"msg_a0","role":"assistant","status":"complete","content":"earlier","tps":12.5}`
	chatID := e.newChat(t, `{"settings":{"system_prompt":"p"},"messages":[`+user+`,`+old+`]}`)

	if err := e.svc.CommitAssistant(ctx, e.owner, chatID, AssistantTurn{Content: "answer"}, "complete"); err != nil {
		t.Fatal(err)
	}
	// the trailing assistant message was replaced as it always was
	got := string(e.stored(t, chatID))
	want := `{"settings":{"system_prompt":"p"},"messages":[` + user + `,{"content":"answer","id":"msg_a0","role":"assistant","status":"complete"}]}`
	if got != want {
		t.Fatalf("document changed shape:\n got %s\nwant %s", got, want)
	}
	for _, key := range []string{"tool_calls", "pending_approval", "tool_call_id"} {
		if strings.Contains(got, key) {
			t.Fatalf("%s written into a tool-free document", key)
		}
	}
	msgs := []json.RawMessage{json.RawMessage(user), json.RawMessage(old)}
	if out := compactOldToolResults(msgs, 1); string(out[0]) != user || string(out[1]) != old {
		t.Fatal("compaction touched a document without tool messages")
	}
	h, _ := json.Marshal(buildAPIHistory("", msgs))
	if string(h) != `[{"role":"user","content":"hi"},{"role":"assistant","content":"earlier"}]` {
		t.Fatalf("history = %s", h)
	}
}
