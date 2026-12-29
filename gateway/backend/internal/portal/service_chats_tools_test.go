// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"fmt"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"strings"
	"sync/atomic"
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

func roundOf(content string, calls []StoredToolCall, results []StoredToolResult, pending ...string) ToolRound {
	return ToolRound{Content: content, ToolCalls: calls, ToolResults: results, PendingApproval: pending}
}

func TestWriteAssistantWritesToolRoundsInOrder(t *testing.T) {
	ctx := context.Background()
	e := newBlobTestEnv(t, false, 0)
	chatID := e.emptyChat(t)
	if _, err := e.send(chatID, json.RawMessage(`"search it"`)); err != nil {
		t.Fatal(err)
	}
	call := func(id, tool string) []StoredToolCall {
		return []StoredToolCall{{ID: id, ServerSlug: "web", Tool: tool, Arguments: json.RawMessage(`{"q":"x"}`)}}
	}
	turn := AssistantTurn{
		Content: "the answer",
		Rounds: []ToolRound{
			roundOf("looking", call("c1", "search"), []StoredToolResult{textResult("c1", "first")}),
			roundOf("more", []StoredToolCall{{ID: "c2", ServerSlug: "web", Tool: "fetch"}, {ID: "c3", ServerSlug: "web", Tool: "fetch"}},
				[]StoredToolResult{textResult("c2", "second"), textResult("c3", "third")}),
		},
	}
	for range 2 { // a checkpoint, then the commit: the block is replaced, not duplicated
		if err := e.svc.CommitAssistant(ctx, e.owner, chatID, turn, "complete"); err != nil {
			t.Fatalf("CommitAssistant: %v", err)
		}
	}
	d := readToolsDoc(t, e.stored(t, chatID))
	want := []string{"user", "assistant", "tool", "assistant", "tool", "tool", "assistant"}
	if len(d.Messages) != len(want) {
		t.Fatalf("messages = %d, want %d", len(d.Messages), len(want))
	}
	for i, role := range want {
		if strField(d.Messages[i], "role") != role {
			t.Fatalf("message %d role = %s, want %s", i, d.Messages[i]["role"], role)
		}
	}
	var calls []StoredToolCall
	if err := json.Unmarshal(d.Messages[3]["tool_calls"], &calls); err != nil || len(calls) != 2 || string(calls[1].Arguments) != "{}" {
		t.Fatalf("round 2 tool_calls = %s (%v)", d.Messages[3]["tool_calls"], err)
	}
	for i, id := range map[int]string{2: "c1", 4: "c2", 5: "c3"} {
		if strField(d.Messages[i], "tool_call_id") != id || strField(d.Messages[i], "outcome") != "ok" {
			t.Fatalf("tool message %d = %v", i, d.Messages[i])
		}
	}
	if strField(d.Messages[6], "content") != "the answer" || strField(d.Messages[1], "content") != "looking" {
		t.Fatalf("assistant texts: %s / %s", d.Messages[1]["content"], d.Messages[6]["content"])
	}
	// the ids stay stable across rewrites
	id1 := strField(d.Messages[1], "id")
	if err := e.svc.CommitAssistant(ctx, e.owner, chatID, turn, "complete"); err != nil {
		t.Fatal(err)
	}
	if got := strField(readToolsDoc(t, e.stored(t, chatID)).Messages[1], "id"); got != id1 {
		t.Fatalf("id changed %s -> %s", id1, got)
	}
}

func TestWriteAssistantAwaitingApprovalEndsOnTheRound(t *testing.T) {
	ctx := context.Background()
	e := newBlobTestEnv(t, false, 0)
	chatID := e.emptyChat(t)
	if _, err := e.send(chatID, json.RawMessage(`"go"`)); err != nil {
		t.Fatal(err)
	}
	turn := AssistantTurn{Rounds: []ToolRound{roundOf("",
		[]StoredToolCall{{ID: "c1", ServerSlug: "s", Tool: "t"}, {ID: "c2", ServerSlug: "s", Tool: "u"}},
		[]StoredToolResult{textResult("c1", "done")}, "c2")}}
	if err := e.svc.CommitAssistant(ctx, e.owner, chatID, turn, "awaiting_approval"); err != nil {
		t.Fatal(err)
	}
	d := readToolsDoc(t, e.stored(t, chatID))
	if len(d.Messages) != 3 || strField(d.Messages[1], "status") != "awaiting_approval" || string(d.Messages[1]["pending_approval"]) != `["c2"]` {
		t.Fatalf("doc = %d messages, %v", len(d.Messages), d.Messages[1])
	}
	// the continuation rewrites the whole block, adding the final answer
	turn.Rounds[0].ToolResults = append(turn.Rounds[0].ToolResults, textResult("c2", "ok"))
	turn.Rounds[0].PendingApproval = nil
	turn.Content = "finished"
	if err := e.svc.CommitAssistant(ctx, e.owner, chatID, turn, "complete"); err != nil {
		t.Fatal(err)
	}
	d = readToolsDoc(t, e.stored(t, chatID))
	if len(d.Messages) != 5 || strField(d.Messages[4], "content") != "finished" {
		t.Fatalf("after continuation: %d messages", len(d.Messages))
	}
	if _, has := d.Messages[1]["pending_approval"]; has {
		t.Fatal("pending_approval kept for an empty list")
	}
}

func TestBuildAPIHistoryReplaysToolCalls(t *testing.T) {
	msgs := []json.RawMessage{
		json.RawMessage(`{"id":"u","role":"user","content":"hi"}`),
		json.RawMessage(`{"id":"a","role":"assistant","content":"","tool_calls":[{"id":"c1","server_slug":"web","tool":"search","arguments":{"q":"x"}},{"id":"c2","server_slug":"web","tool":"lost","arguments":{}}]}`),
		json.RawMessage(`{"id":"t","role":"tool","tool_call_id":"c1","outcome":"ok","content":[{"type":"text","text":"found"}]}`),
		json.RawMessage(`{"id":"o","role":"tool","tool_call_id":"zz","content":"orphan"}`),
	}
	h := buildAPIHistory("", msgs, false)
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
	turn := AssistantTurn{Content: "done", Rounds: []ToolRound{roundOf("", []StoredToolCall{{ID: "c1", ServerSlug: "s", Tool: "t"}},
		[]StoredToolResult{textResult("c1", strings.Repeat("ä", 30_000))})}}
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
		if err := e.svc.CommitAssistant(ctx, e.owner, chatID, AssistantTurn{Content: "round", Rounds: []ToolRound{roundOf("", calls, results)}}, "complete"); err != nil {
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
	turn := AssistantTurn{Content: "here", Rounds: []ToolRound{roundOf("", []StoredToolCall{{ID: "c1", ServerSlug: "images", Tool: "generate_image"}},
		[]StoredToolResult{{ToolCallID: "c1", Content: json.RawMessage(content), Outcome: "ok"}})}}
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
	if got := string(ToolResultForModel(res, false)); got != `"a\n[image omitted: model has no image input]\ndoc"` {
		t.Fatalf("no vision = %s", got)
	}
	// a tool message is text only; the images ride in a synthetic user message
	if got := string(ToolResultForModel(res, true)); got != `"a\ndoc"` {
		t.Fatalf("vision = %s", got)
	}
	onlyImage := StoredToolResult{Content: json.RawMessage(`[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]`)}
	if got := string(ToolResultForModel(onlyImage, true)); got != `"[image returned: see the next message]"` {
		t.Fatalf("image-only vision = %s", got)
	}
	// A stored image also gets its reference, so a tool can take it (edit_image,
	// files write source); a vision model still gets the picture.
	stored := StoredToolResult{Content: json.RawMessage(`[{"type":"text","text":"shot"},{"type":"image_url","image_url":{"url":"/api/portal/chat-blobs/blob_ab12"}}]`)}
	if got := string(ToolResultForModel(stored, true)); got != `"shot\n[image blob_ab12]"` {
		t.Fatalf("stored image, vision = %s", got)
	}
	if got := string(ToolResultForModel(stored, false)); got != `"shot\n[image blob_ab12]\n[image omitted: model has no image input]"` {
		t.Fatalf("stored image, no vision = %s", got)
	}
	storedOnly := StoredToolResult{Content: json.RawMessage(`[{"type":"image_url","image_url":{"url":"/api/portal/chat-blobs/blob_ab12"}}]`)}
	if got := string(ToolResultForModel(storedOnly, true)); got != `"[image blob_ab12]\n[image returned: see the next message]"` {
		t.Fatalf("stored image only, vision = %s", got)
	}
	if len(ToolImageParts("x", storedOnly)) != 2 {
		t.Fatal("a stored image no longer reaches a vision model")
	}
	if got := ImageRefLine("blob_ab12"); got != "[image blob_ab12]" {
		t.Fatalf("ImageRefLine = %q", got)
	}
	parts := ToolImageParts("images_generate_image", onlyImage)
	if len(parts) != 2 || !strings.Contains(string(parts[0]), "[images returned by images_generate_image]") || !strings.Contains(string(parts[1]), "image_url") {
		t.Fatalf("image parts = %s", parts)
	}
	if ToolImageParts("x", res)[0] == nil || ToolImageParts("x", StoredToolResult{Content: json.RawMessage(`"t"`)}) != nil {
		t.Fatal("ToolImageParts presence wrong")
	}
	if got := string(ToolResultForModel(StoredToolResult{Content: json.RawMessage(`"plain"`)}, false)); got != `"plain"` {
		t.Fatalf("string content = %s", got)
	}
}

const replayedImageDoc = `[
 {"id":"u","role":"user","content":"draw"},
 {"id":"a","role":"assistant","content":"","tool_calls":[{"id":"c1","server_slug":"images","tool":"generate_image","arguments":{}},{"id":"c2","server_slug":"web","tool":"search","arguments":{}}]},
 {"id":"t1","role":"tool","tool_call_id":"c1","content":[{"type":"image_url","image_url":{"url":"/api/portal/chat-blobs/blob_x"}}]},
 {"id":"t2","role":"tool","tool_call_id":"c2","content":[{"type":"text","text":"hits"}]},
 {"id":"f","role":"assistant","content":"done"}]`

func replayedImageMessages(t *testing.T) []json.RawMessage {
	t.Helper()
	var msgs []json.RawMessage
	if err := json.Unmarshal([]byte(replayedImageDoc), &msgs); err != nil {
		t.Fatal(err)
	}
	return msgs
}

// A file part outside a tool message (a client may post one in a user turn)
// is stored like any file, but never replayed to the provider: its url is a
// gateway path no upstream can fetch. It reads as a note; a tool message's
// file keeps its reference line.
func TestBuildAPIHistoryKeepsFilePartsOutOfNonToolMessages(t *testing.T) {
	var msgs []json.RawMessage
	if err := json.Unmarshal([]byte(`[
 {"id":"u","role":"user","content":[{"type":"text","text":"see"},{"type":"file","file":{"url":"/api/portal/chat-blobs/blob_u","name":"a.pdf","mime_type":"application/pdf","size":4}}]},
 {"id":"a","role":"assistant","content":[{"type":"FILE","FILE":{"url":"/api/portal/chat-blobs/blob_a"}}],"tool_calls":[{"id":"c1","server_slug":"ws","tool":"fetch","arguments":{}}]},
 {"id":"t1","role":"tool","tool_call_id":"c1","content":[{"type":"file","file":{"url":"/api/portal/chat-blobs/blob_t","name":"r.pdf","mime_type":"application/pdf","size":5}}]}]`), &msgs); err != nil {
		t.Fatal(err)
	}
	h := buildAPIHistory("", msgs, true)
	all, _ := json.Marshal(h)
	if strings.Contains(string(all), "chat-blobs") || strings.Contains(strings.ToLower(string(all)), `"type":"file"`) {
		t.Fatalf("history carries a file part: %s", all)
	}
	if len(h) != 3 || string(h[0].Content) != `[{"type":"text","text":"see"},{"text":"[file omitted]","type":"text"}]` {
		t.Fatalf("user message = %s", h[0].Content)
	}
	if string(h[1].Content) != `[{"text":"[file omitted]","type":"text"}]` {
		t.Fatalf("assistant message = %s", h[1].Content)
	}
	if want := `"[file blob_t \"r.pdf\" application/pdf 5 bytes]"`; string(h[2].Content) != want {
		t.Fatalf("tool message = %s, want %s", h[2].Content, want)
	}
}

func TestBuildAPIHistoryReplaysToolImagesPerModelVision(t *testing.T) {
	noVision, _ := json.Marshal(buildAPIHistory("", replayedImageMessages(t), false))
	if strings.Contains(string(noVision), "chat-blobs") || strings.Contains(string(noVision), "image_url") ||
		!strings.Contains(string(noVision), "[image omitted: model has no image input]") {
		t.Fatalf("non-vision history carries an image: %s", noVision)
	}
	h := buildAPIHistory("", replayedImageMessages(t), true)
	roles := make([]string, len(h))
	for i, m := range h {
		roles[i] = m.Role
	}
	// the tool messages stay together, the images follow in ONE user message
	if got := strings.Join(roles, ","); got != "user,assistant,tool,tool,user,assistant" {
		t.Fatalf("roles = %s", got)
	}
	if strings.Contains(string(h[2].Content), "image_url") || string(h[2].Content) != `"[image blob_x]\n[image returned: see the next message]"` {
		t.Fatalf("tool content = %s", h[2].Content)
	}
	synthetic := string(h[4].Content)
	if !strings.Contains(synthetic, "[images returned by images_generate_image]") || !strings.Contains(synthetic, "/api/portal/chat-blobs/blob_x") {
		t.Fatalf("synthetic user message = %s", synthetic)
	}
}

func TestPrepareChatRunReplaysToolImagesAsNotesForAnUnlistedModel(t *testing.T) {
	e := newBlobTestEnv(t, false, 0)
	chatID := e.newChat(t, `{"settings":{},"messages":`+replayedImageDoc+`}`)
	h, err := e.send(chatID, json.RawMessage(`"again"`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(h)
	if strings.Contains(string(raw), "image_url") || !strings.Contains(string(raw), "model has no image input") {
		t.Fatalf("history for a model without vision: %s", raw)
	}
}

func TestEditedHistoryWithUiToolKeysStaysReplayable(t *testing.T) {
	ctx := context.Background()
	e := newBlobTestEnv(t, false, 0)
	chatID := e.emptyChat(t)
	edited := []json.RawMessage{
		json.RawMessage(`{"id":"u","role":"user","content":"hi"}`),
		json.RawMessage(`{"id":"a","role":"assistant","content":"","toolCalls":[{"id":"c1","serverSlug":"web","tool":"search","arguments":{"q":"x"}}],"pendingApproval":["c9"]}`),
		json.RawMessage(`{"id":"t","role":"tool","toolCallId":"c1","content":[{"type":"text","text":"found"}],"outcome":"ok"}`),
		json.RawMessage(`{"id":"f","role":"assistant","content":"done"}`),
		json.RawMessage(`{"id":"u2","role":"user","content":"more"}`),
	}
	h, _, err := e.svc.PrepareChatRun(ctx, e.owner, chatID, PrepareRunRequest{EditedHistory: edited, Settings: ChatRunSettings{Model: "m"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != 5 || len(h[1].ToolCalls) != 1 || h[1].ToolCalls[0].Function.Name != "web_search" || h[2].ToolCallID != "c1" {
		t.Fatalf("history lost the tool calls: %+v", h)
	}
	doc := string(e.stored(t, chatID))
	for _, bad := range []string{"toolCalls", "serverSlug", "toolCallId", "pendingApproval"} {
		if strings.Contains(doc, bad) {
			t.Fatalf("stored document keeps %s: %s", bad, doc)
		}
	}
	// The UI key is read as pending_approval, and the new message answers the
	// waiting call as denied (ADR-172), so the key itself is gone.
	if !strings.Contains(doc, `"server_slug":"web"`) || strings.Contains(doc, `"pending_approval"`) ||
		!strings.Contains(doc, `"tool_call_id":"c9"`) || !strings.Contains(doc, ToolDeniedByUser) {
		t.Fatalf("stored document: %s", doc)
	}
}

func TestUnstorableToolImagesBecomeNotes(t *testing.T) {
	ctx := context.Background()
	e := newBlobTestEnv(t, false, 1024) // blobs over 1 KiB are refused
	chatID := e.emptyChat(t)
	if _, err := e.send(chatID, json.RawMessage(`"go"`)); err != nil {
		t.Fatal(err)
	}
	png := strings.TrimPrefix(dataURL("image/png", blobTestBytes(100, 1)), "data:image/png;base64,")
	big := strings.TrimPrefix(dataURL("image/png", blobTestBytes(4096, 1)), "data:image/png;base64,")
	content := fmt.Sprintf(`[{"type":"image","data":%q,"mimeType":"image/svg+xml"},{"type":"image","data":%q,"mimeType":""},`+
		`{"type":"image","data":"AAA","mimeType":"image/png"},{"type":"image","data":%q,"mimeType":"image/png"},`+
		`{"type":"image_url","image_url":{"url":"https://example.com/x.png"}},{"type":"image_url","image_url":{"url":"/api/portal/chat-blobs/blob_foreign"}},`+
		`{"type":"audio_url","audio_url":{"url":"data:audio/wav;base64,AAAA"}},{"type":"image","data":%q,"mimeType":"image/png"}]`,
		png, png, big, png)
	turn := AssistantTurn{Content: "answer", Rounds: []ToolRound{roundOf("", []StoredToolCall{{ID: "c1", ServerSlug: "s", Tool: "t"}},
		[]StoredToolResult{{ToolCallID: "c1", Content: json.RawMessage(content), Outcome: "ok"}})}}
	if err := e.svc.CommitAssistant(ctx, e.owner, chatID, turn, "complete"); err != nil {
		t.Fatalf("a refused tool image failed the commit: %v", err)
	}
	d := readToolsDoc(t, e.stored(t, chatID))
	if strField(d.Messages[len(d.Messages)-1], "content") != "answer" {
		t.Fatal("the answer was not stored")
	}
	stored := string(d.Messages[2]["content"])
	for _, want := range []string{"unsupported image type", "too large", "unsupported image location", "unavailable"} {
		if !strings.Contains(stored, want) {
			t.Fatalf("stored content lacks %q: %s", want, stored)
		}
	}
	if strings.Contains(stored, "audio_url") || strings.Count(stored, `"type":"image_url"`) != 1 {
		t.Fatalf("only the one valid image should remain: %s", stored)
	}
	if urls := storedImageURLs(t, e.stored(t, chatID)); len(urls) != 1 || !strings.HasPrefix(urls[0], gatewayBlobPrefix) {
		t.Fatalf("urls = %v", urls)
	}
}

func TestCompactionFallsBackToTheMarkerAlone(t *testing.T) {
	text := strings.Repeat("z", 20_000)
	mk := func(id string) json.RawMessage {
		b, _ := json.Marshal(map[string]any{"role": "tool", "tool_call_id": id, "content": []map[string]string{{"type": "text", "text": text}}})
		return b
	}
	msgs := []json.RawMessage{mk("a"), mk("b"), mk("c")}
	out := compactOldToolResults(msgs, 3_500)
	var sizes []int
	for _, m := range out {
		sizes = append(sizes, len(m))
	}
	if sizes[0] > 400 || sizes[1] > 400 {
		t.Fatalf("sizes after the fallback = %v", sizes)
	}
	if !strings.Contains(string(out[0]), "[truncated: 20000 characters omitted]") {
		t.Fatalf("oldest = %s", out[0])
	}
	if len(msgs[0]) < 20_000 {
		t.Fatal("input was modified")
	}
}

func TestMultipleTextPartsAfterTheCutAreDropped(t *testing.T) {
	parts, changed := cutTextParts([]toolContentPart{{Text: strings.Repeat("a", 30)}, {Text: "b"}, {ImageURL: "u"}, {Text: "c"}}, 10)
	if !changed || len(parts) != 2 || parts[1].ImageURL != "u" || !strings.Contains(parts[0].Text, "[truncated: 20 characters omitted]") {
		t.Fatalf("parts = %+v", parts)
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
	h, _ := json.Marshal(buildAPIHistory("", msgs, false))
	if string(h) != `[{"role":"user","content":"hi"},{"role":"assistant","content":"earlier"}]` {
		t.Fatalf("history = %s", h)
	}
}

// capCountingRoutes counts the model listings (each reads the capabilities of
// the listed mappings once).
type capCountingRoutes struct {
	*routing.MemoryStore
	listings atomic.Int32
}

func (r *capCountingRoutes) MappingCapabilitiesForMappings(ctx context.Context, ids []string) (map[string][]routing.CapabilityRow, error) {
	r.listings.Add(1)
	return r.MemoryStore.MappingCapabilitiesForMappings(ctx, ids)
}

// A send reads the model listing for the vision flag only when the history
// holds a tool result (the only place the flag matters): a plain chat sends
// without one.
func TestPrepareChatRunListsModelsOnlyForToolHistory(t *testing.T) {
	routes := &capCountingRoutes{MemoryStore: routing.NewMemoryStore()}
	svc := NewService(ServiceDeps{Chats: store.NewMemoryChatStore(0), Routes: routes})
	owner := chatToken("usr_a")
	ctx := context.Background()
	send := func(content string) int32 {
		t.Helper()
		created, err := svc.CreateChat(ctx, owner, CreateChatRequest{Content: json.RawMessage(content)})
		if err != nil {
			t.Fatal(err)
		}
		before := routes.listings.Load()
		if _, _, err := svc.PrepareChatRun(ctx, owner, created.ID, PrepareRunRequest{
			UserMessage: json.RawMessage(`"next"`), Settings: ChatRunSettings{Model: "m"},
		}); err != nil {
			t.Fatalf("PrepareChatRun: %v", err)
		}
		return routes.listings.Load() - before
	}
	if n := send(`{"settings":{},"messages":[{"id":"u1","role":"user","content":"hi"},{"id":"a1","role":"assistant","content":"hello"}]}`); n != 0 {
		t.Fatalf("plain chat: %d model listings, want 0", n)
	}
	withTool := `{"settings":{},"messages":[{"id":"u1","role":"user","content":"hi"},` +
		`{"id":"a1","role":"assistant","content":"","tool_calls":[{"id":"c1","server_slug":"ws","tool":"web_search","arguments":"{}"}]},` +
		`{"id":"t1","role":"tool","tool_call_id":"c1","content":[{"type":"text","text":"r"}],"outcome":"ok"},` +
		`{"id":"a2","role":"assistant","content":"done"}]}`
	if n := send(withTool); n == 0 {
		t.Fatal("chat with a tool result: no model listing, want the vision flag read")
	}
}

func TestToolResultForModelFileLine(t *testing.T) {
	res := StoredToolResult{Content: json.RawMessage(`[{"type":"text","text":"made"},{"type":"file","file":{"url":"/api/portal/chat-blobs/blob_ab12","name":"r.pdf","mime_type":"application/pdf","size":5}}]`)}
	want := `"made\n[file blob_ab12 \"r.pdf\" application/pdf 5 bytes]"`
	for _, vision := range []bool{false, true} {
		if got := string(ToolResultForModel(res, vision)); got != want {
			t.Fatalf("vision=%v: %s, want %s", vision, got, want)
		}
		if ToolImageParts("x", res) != nil {
			t.Fatal("a file is never an image part")
		}
	}
	if got := FileRefLine("blob_1", "a\\b\xffc", "text/plain", 3); got != "[file blob_1 \"a\\b_c\" text/plain 3 bytes]" {
		t.Fatalf("backslash/invalid utf-8: %s", got)
	}
	if got := FileRefLine("blob_1", "a\"b\nc", "text/plain", 3); got != `[file blob_1 "a_b_c" text/plain 3 bytes]` {
		t.Fatalf("name not cleaned: %s", got)
	}
}

func TestToolFilePartsStoredAsBlobs(t *testing.T) {
	ctx := context.Background()
	e := newBlobTestEnv(t, false, 1024)
	chatID := e.emptyChat(t)
	if _, err := e.send(chatID, json.RawMessage(`"go"`)); err != nil {
		t.Fatal(err)
	}
	small := dataURL("application/pdf", blobTestBytes(100, 2))
	big := dataURL("application/pdf", blobTestBytes(4096, 2))
	content := fmt.Sprintf(`[{"type":"file","file":{"url":%q,"name":"a.pdf","mime_type":"application/pdf","size":100}},`+
		`{"type":"file","file":{"url":%q,"name":"b.pdf","mime_type":"application/pdf","size":4096}}]`, small, big)
	turn := AssistantTurn{Content: "answer", Rounds: []ToolRound{roundOf("", []StoredToolCall{{ID: "c1", ServerSlug: "s", Tool: "t"}},
		[]StoredToolResult{{ToolCallID: "c1", Content: json.RawMessage(content), Outcome: "ok"}})}}
	if err := e.svc.CommitAssistant(ctx, e.owner, chatID, turn, "complete"); err != nil {
		t.Fatalf("an oversized tool file failed the commit: %v", err)
	}
	d := readToolsDoc(t, e.stored(t, chatID))
	stored := string(d.Messages[2]["content"])
	if !strings.Contains(stored, ToolFileTooLargeNote) || strings.Contains(stored, "base64") ||
		!strings.Contains(stored, `"name":"a.pdf"`) || !strings.Contains(stored, gatewayBlobPrefix+"blob_") {
		t.Fatalf("stored = %s", stored)
	}
	if strings.Count(stored, `"type":"file"`) != 1 {
		t.Fatalf("only the small file should remain: %s", stored)
	}
}

func TestOversizedToolFileBecomesNote(t *testing.T) {
	ctx := context.Background()
	e := newBlobTestEnv(t, false, 1024)
	chatID := e.emptyChat(t)
	if _, err := e.send(chatID, json.RawMessage(`"go"`)); err != nil {
		t.Fatal(err)
	}
	big := dataURL("application/pdf", blobTestBytes(4096, 2))
	content := fmt.Sprintf(`[{"type":"file","file":{"url":%q,"name":"b.pdf","mime_type":"application/pdf","size":4096}}]`, big)
	turn := AssistantTurn{Content: "answer", Rounds: []ToolRound{roundOf("", []StoredToolCall{{ID: "c1", ServerSlug: "s", Tool: "t"}},
		[]StoredToolResult{{ToolCallID: "c1", Content: json.RawMessage(content), Outcome: "ok"}})}}
	if err := e.svc.CommitAssistant(ctx, e.owner, chatID, turn, "complete"); err != nil {
		t.Fatal(err)
	}
	d := readToolsDoc(t, e.stored(t, chatID))
	if got := string(d.Messages[2]["content"]); !strings.Contains(got, `"[file omitted: too large]"`) && !strings.Contains(got, "[file omitted: too large]") {
		t.Fatalf("stored = %s", got)
	}
	for _, saved := range e.rec.saves {
		if len(saved) != 0 {
			t.Fatalf("a blob row was written for an oversized file: %d", len(saved))
		}
	}
	// the live rounds read the same way
	hist, err := e.svc.ToolRoundsHistory(ctx, chatID, turn.Rounds, false)
	if err != nil || !strings.Contains(string(hist[1].Content), "[file omitted: too large]") {
		t.Fatalf("history = %+v (%v)", hist, err)
	}
}

// A transcript written before binary results became files carries the old
// notes as plain text; they replay unchanged.
func TestOldBinaryPlaceholdersStillReplay(t *testing.T) {
	res := StoredToolResult{Content: json.RawMessage(`[{"type":"text","text":"[binary resource omitted]"},{"type":"text","text":"[audio omitted]"}]`)}
	if got := string(ToolResultForModel(res, true)); got != `"[binary resource omitted]\n[audio omitted]"` {
		t.Fatalf("replay = %s", got)
	}
}

func TestRawBinaryResourceWithoutTextIsNoted(t *testing.T) {
	res := StoredToolResult{Content: json.RawMessage(`[{"type":"resource","resource":{"uri":"u"}}]`)}
	if got := string(ToolResultForModel(res, false)); got != `"[empty file omitted]"` {
		t.Fatalf("got %s", got)
	}
}
