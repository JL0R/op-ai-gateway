// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/compat"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/websearch"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
)

const messagesSimpleBody = `{"model":"qwen-coder","max_tokens":256,"stream":%s,"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":%s},{"name":"shell","description":"run","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"look it up"}]}`

func messagesBody(stream bool, maxUses string) string {
	s := "false"
	if stream {
		s = "true"
	}
	return strings.Replace(strings.Replace(messagesSimpleBody, "%s", s, 1), "%s", maxUses, 1)
}

func (e *hostedEnv) postMessages(t *testing.T, secret, body string, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	e.srv.mcpSealer = newCipherSealer(t)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	return rec
}

// twoSearches: round 1 searches twice, round 2 answers.
func twoSearches() *hostedStub {
	return &hostedStub{script: scripted(
		provider.Response{Reasoning: "plan", Text: "Searching. ", ToolCalls: []inference.ToolCall{searchCall("c1", "go news"), searchCall("c2", "rust news")}, Usage: usageOf(2)},
		provider.Response{Reasoning: "write", Text: "Done.", Usage: usageOf(3)},
	)}
}

var messagesHits = []websearch.Hit{
	{URL: "https://a.com/1", Title: "A one", Snippet: "SNIPPET-A1", PageAge: "2 days ago"},
	{URL: "https://b.com/2", Title: "B two", Snippet: "SNIPPET-B2"},
}

func TestMessagesStreamServerToolBlocks(t *testing.T) {
	e := newHostedEnv(t, twoSearches(), nil, messagesHits...)
	rec := e.postMessages(t, hostedSecret, messagesBody(true, "9"), nil)
	body := rec.Body.String()
	if strings.Contains(body, "SNIPPET-") {
		t.Fatal("a snippet reached the client unsealed")
	}
	events := responsesSSEEvents(t, body)

	var kinds []string
	lastIdx, searches := -1, 0
	var results []map[string]any
	stopped := map[int]bool{}
	for _, ev := range events {
		switch ev.Type {
		case "content_block_start":
			idx := int(ev.Data["index"].(float64))
			if idx != lastIdx+1 {
				t.Fatalf("block index %d after %d; want contiguous and strictly increasing", idx, lastIdx)
			}
			lastIdx = idx
			blk := ev.Data["content_block"].(map[string]any)
			kinds = append(kinds, blk["type"].(string))
			switch blk["type"] {
			case "server_tool_use":
				searches++
				if !strings.HasPrefix(blk["id"].(string), "srvtoolu_") || blk["name"] != "web_search" {
					t.Fatalf("server_tool_use %v", blk)
				}
				if q := blk["input"].(map[string]any)["query"]; q != []string{"go news", "rust news"}[searches-1] {
					t.Fatalf("query %v", q)
				}
			case "web_search_tool_result":
				if blk["tool_use_id"] == "" {
					t.Fatalf("result without tool_use_id: %v", blk)
				}
				results = append(results, blk)
			}
		case "content_block_stop":
			idx := int(ev.Data["index"].(float64))
			if stopped[idx] {
				t.Fatalf("block %d stopped twice", idx)
			}
			stopped[idx] = true
		}
	}
	if len(stopped) != lastIdx+1 {
		t.Fatalf("%d blocks started, %d stopped", lastIdx+1, len(stopped))
	}
	want := "thinking,text,server_tool_use,web_search_tool_result,server_tool_use,web_search_tool_result,thinking,text"
	if strings.Join(kinds, ",") != want {
		t.Fatalf("blocks %v; want %s", kinds, want)
	}
	if len(results) != 2 {
		t.Fatalf("results %v", results)
	}
	srv := e.srv
	p := mcpgw.Principal{Token: auth.Token{ID: "tok_hosted", UserID: "usr_dev"}}
	entries := results[0]["content"].([]any)
	if len(entries) != 2 {
		t.Fatalf("result entries %v", entries)
	}
	first := entries[0].(map[string]any)
	if first["type"] != "web_search_result" || first["url"] != "https://a.com/1" || first["title"] != "A one" || first["page_age"] != "2 days ago" {
		t.Fatalf("entry %v", first)
	}
	if _, has := entries[1].(map[string]any)["page_age"]; has {
		t.Fatal("page_age on a result without one")
	}
	for _, en := range entries {
		hit, ok := srv.openSearchResult(p, en.(map[string]any)["encrypted_content"].(string))
		if !ok || hit.URL != en.(map[string]any)["url"] || hit.Snippet == "" {
			t.Fatalf("encrypted_content does not open to its result: %v", en)
		}
	}
	last := events[len(events)-2]
	if last.Type != "message_delta" {
		t.Fatalf("event before message_stop = %s", last.Type)
	}
	u := last.Data["usage"].(map[string]any)
	if n := u["server_tool_use"].(map[string]any)["web_search_requests"]; n != float64(2) {
		t.Fatalf("web_search_requests = %v; want 2", n)
	}
	if u["input_tokens"] != float64(5) {
		t.Fatalf("input_tokens = %v; want the rounds' sum 5", u["input_tokens"])
	}
	if last.Data["delta"].(map[string]any)["stop_reason"] != "end_turn" {
		t.Fatalf("delta %v", last.Data["delta"])
	}
	// Only web_search is injected: the client's tools stay, open_page is absent.
	for _, rq := range e.stub.requests() {
		if !hasTool(rq, hostedToolSearch) && len(rq.Messages) < 3 || hasTool(rq, hostedToolOpenPage) || !hasTool(rq, "shell") {
			t.Fatalf("upstream tools %+v", rq.Tools)
		}
	}
	// The second round saw the first one's calls and results.
	second := e.stub.requests()[1]
	if got := toolResults(second.Messages); len(got) != 2 || !strings.Contains(got[0], "SNIPPET-A1") {
		t.Fatalf("second-round tool results %v", got)
	}
	// Call records: endpoint hosted_messages, client from the User-Agent or session source.
	rows := e.calls.all()
	if len(rows) != 2 || rows[0].Endpoint != mcpgw.EndpointHostedMessages {
		t.Fatalf("records %+v; want 2 on hosted_messages", rows)
	}
}

func TestMessagesNonStreamServerToolBlocks(t *testing.T) {
	e := newHostedEnv(t, twoSearches(), nil, messagesHits...)
	rec := e.postMessages(t, hostedSecret, messagesBody(false, "9"), http.Header{"User-Agent": {"claude-cli/2.1.0 (external, cli)"}})
	var out struct {
		Content []map[string]any `json:"content"`
		Usage   struct {
			ServerToolUse struct {
				N int `json:"web_search_requests"`
			} `json:"server_tool_use"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, c := range out.Content {
		kinds = append(kinds, c["type"].(string))
	}
	if got := strings.Join(kinds, ","); got != "thinking,text,server_tool_use,web_search_tool_result,server_tool_use,web_search_tool_result,thinking,text" {
		t.Fatalf("content %s", got)
	}
	if out.Usage.ServerToolUse.N != 2 || strings.Contains(rec.Body.String(), "SNIPPET-") {
		t.Fatalf("body %s", rec.Body.String())
	}
	rows := e.calls.all()
	if len(rows) != 2 || rows[0].ClientName != "claude-cli" || rows[0].ClientVersion != "2.1.0" || rows[0].Endpoint != mcpgw.EndpointHostedMessages {
		t.Fatalf("records %+v", rows)
	}
}

func TestMessagesSearchFailureIsAToolResultError(t *testing.T) {
	stub := &hostedStub{script: scripted(provider.Response{ToolCalls: []inference.ToolCall{{ID: "c1", Name: hostedToolSearch, Arguments: `{}`}}, Usage: usageOf(1)})}
	e := newHostedEnv(t, stub, nil, messagesHits...)
	rec := e.postMessages(t, hostedSecret, messagesBody(false, "9"), nil)
	if !strings.Contains(rec.Body.String(), `"web_search_tool_result_error"`) || !strings.Contains(rec.Body.String(), `"invalid_tool_input"`) {
		t.Fatalf("body %s; want a web_search_tool_result_error", rec.Body.String())
	}
}

func TestAnthropicCompatAlwaysDropsHostedTool(t *testing.T) {
	raw := []byte(messagesBody(false, "3"))
	req, err := compat.ParseAnthropicMessages(raw)
	if err != nil {
		t.Fatal(err)
	}
	if hasTool(req, "web_search") || len(req.Tools) != 1 || req.Tools[0].Name != "shell" {
		t.Fatalf("compat tools %+v; want only shell", req.Tools)
	}
	spec := compat.AnthropicHostedWebSearch(raw)
	if !spec.Present || spec.MaxUses != 3 {
		t.Fatalf("spec %+v", spec)
	}
	// Active: the upstream request carries exactly one injected web_search.
	e := newHostedEnv(t, &hostedStub{script: scripted()}, nil)
	e.postMessages(t, hostedSecret, messagesBody(false, "3"), nil)
	up := e.stub.requests()[0]
	n := 0
	for _, tl := range up.Tools {
		if tl.Name == "web_search" {
			n++
			if len(tl.Parameters) == 0 {
				t.Fatal("injected web_search has no schema")
			}
		}
	}
	if n != 1 || !hasTool(up, "shell") {
		t.Fatalf("upstream tools %+v; want shell and one web_search", up.Tools)
	}
}

func TestAnthropicHostedToolDroppedWhenInactive(t *testing.T) {
	e := newHostedEnv(t, &hostedStub{script: scripted()}, nil)
	e.postMessages(t, plainSecret, messagesBody(false, "3"), nil)
	e.postMessages(t, plainSecret, messagesBody(true, "3"), nil)
	for _, rq := range e.stub.requests() {
		if hasTool(rq, "web_search") || !hasTool(rq, "shell") || len(rq.Tools) != 1 {
			t.Fatalf("upstream tools %+v; want the client's shell only", rq.Tools)
		}
	}
	if len(e.calls.all()) != 0 {
		t.Fatal("a search ran with the setting off")
	}
}

func TestAnthropicMaxUsesLowersNeverRaises(t *testing.T) {
	e := newHostedEnv(t, &hostedStub{script: scripted()}, nil)
	for max, want := range map[string]int{"2": 2, "9": hostedMaxSearches, "0": hostedMaxSearches} {
		spec := compat.AnthropicHostedWebSearch([]byte(messagesBody(false, max)))
		hs, ok := e.srv.hostedSearchFor(context.Background(), hostedToken(), localTarget, inference.APIFlavorAnthropicMessages, spec)
		if !ok || hs.maxSearches != want {
			t.Fatalf("max_uses %s: cap %v, %v; want %d", max, hs, ok, want)
		}
	}
	// End to end: max_uses 2 stops the loop at two searches.
	e = newHostedEnv(t, &hostedStub{script: alwaysSearch}, nil, messagesHits...)
	e.postMessages(t, hostedSecret, messagesBody(false, "2"), nil)
	if n := len(e.calls.all()); n != 2 {
		t.Fatalf("%d searches ran; want 2", n)
	}
}

func TestMessagesReplayUnsealsEarlierSearches(t *testing.T) {
	e := newHostedEnv(t, &hostedStub{script: scripted()}, nil)
	e.srv.mcpSealer = newCipherSealer(t)
	owner := mcpgw.Principal{Token: auth.Token{ID: "tok_hosted", UserID: "usr_dev"}}
	other := principalOf("usr_other")
	h1, h2 := websearch.Hit{Title: "One", URL: "https://a.com/1", Snippet: "S1"}, websearch.Hit{Title: "Two", URL: "https://b.com/2", Snippet: "S2"}
	seal := func(p mcpgw.Principal, h websearch.Hit) string {
		s, err := e.srv.sealSearchResult(p, h)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	result := func(id string, enc ...string) string {
		var es []string
		for _, x := range enc {
			es = append(es, `{"type":"web_search_result","url":"u","title":"t","encrypted_content":"`+x+`"}`)
		}
		return `{"type":"web_search_tool_result","tool_use_id":"` + id + `","content":[` + strings.Join(es, ",") + `]}`
	}
	body := func(blocks ...string) string {
		return `{"model":"qwen-coder","max_tokens":64,"tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[
		{"role":"user","content":"first"},
		{"role":"assistant","content":[{"type":"text","text":"Let me look."},` + strings.Join(blocks, ",") + `,{"type":"text","text":"Here it is."}]},
		{"role":"user","content":"and then?"}]}`
	}
	use := func(id, q string) string {
		return `{"type":"server_tool_use","id":"` + id + `","name":"web_search","input":{"query":"` + q + `"}}`
	}

	// Own results unseal into a function call and its result.
	e.postMessages(t, hostedSecret, body(use("srvtoolu_1", "go"), result("srvtoolu_1", seal(owner, h1), seal(owner, h2))), nil)
	msgs := e.stub.requests()[0].Messages
	var call *inference.ToolCall
	var resText string
	for i, m := range msgs {
		if len(m.ToolCalls) == 1 && m.ToolCalls[0].Name == "web_search" {
			call = &m.ToolCalls[0]
			if m.Role != inference.RoleAssistant || msgs[i+1].Role != inference.RoleTool || msgs[i+1].ToolCallID != call.ID {
				t.Fatalf("messages %+v; want the call then its result", msgs)
			}
			resText = msgs[i+1].Content[0].Text
			if after := msgs[i+2]; after.Role != inference.RoleAssistant || after.Content[0].Text != "Here it is." {
				t.Fatalf("message after the result %+v", after)
			}
		}
	}
	if call == nil || call.Arguments != `{"query":"go"}` || call.ID != "srvtoolu_1" {
		t.Fatalf("messages %+v; want a web_search call", msgs)
	}
	if want := websearch.FormatHits([]websearch.Hit{h1, h2}); resText != want {
		t.Fatalf("result text %q; want %q", resText, want)
	}

	// Foreign, tampered and malformed results are an empty result, never an error.
	e.stub.reset()
	e.postMessages(t, hostedSecret, body(use("srvtoolu_2", "x"), result("srvtoolu_2", seal(other, h1), "bogus", "")), nil)
	foundCall := false
	for i, m := range e.stub.requests()[0].Messages {
		if len(m.ToolCalls) == 1 {
			foundCall = true
			if r := e.stub.requests()[0].Messages[i+1]; r.Role != inference.RoleTool || r.ToolCallID != "srvtoolu_2" || strings.TrimSpace(r.Content[0].Text) != "" {
				t.Fatalf("result %+v; want empty", r)
			}
		}
	}
	if !foundCall {
		t.Fatal("the replayed call is missing from the model's messages")
	}
	// A search whose result block is missing still gets an answer.
	e.stub.reset()
	e.postMessages(t, hostedSecret, body(use("srvtoolu_3", "y")), nil)
	found := false
	for _, m := range e.stub.requests()[0].Messages {
		found = found || m.Role == inference.RoleTool && m.ToolCallID == "srvtoolu_3"
	}
	if !found {
		t.Fatal("a replayed call without a result block has no tool result")
	}
	// With the setting off the old blocks are dropped as before.
	e.stub.reset()
	e.postMessages(t, plainSecret, body(use("srvtoolu_4", "z"), result("srvtoolu_4", seal(owner, h1))), nil)
	for _, m := range e.stub.requests()[0].Messages {
		if len(m.ToolCalls) > 0 || m.Role == inference.RoleTool {
			t.Fatalf("message %+v; want the server blocks dropped with the setting off", m)
		}
	}
}

func TestAnthropicHostedBlocksRead(t *testing.T) {
	raw := []byte(`{"tools":[{"name":"x","input_schema":{}},{"type":"web_search_20250305","name":"web_search","allowed_domains":[" a.com ",""],"blocked_domains":["b.com"],"max_uses":4}],
	"messages":[{"role":"assistant","content":[{"type":"server_tool_use","id":"s1","name":"web_search","input":{"query":"q1"}},{"type":"web_search_tool_result","tool_use_id":"s1","content":[{"encrypted_content":"e1"},{"encrypted_content":"e2"}]},{"type":"server_tool_use","id":"s2","name":"web_search","input":{"query":"q2"}},{"type":"web_search_tool_result","tool_use_id":"s2","content":{"type":"web_search_tool_result_error","error_code":"unavailable"}}]},{"role":"user","content":"plain"}]}`)
	spec := compat.AnthropicHostedWebSearch(raw)
	if !spec.Present || spec.MaxUses != 4 || len(spec.AllowedDomains) != 1 || spec.AllowedDomains[0] != "a.com" || len(spec.BlockedDomains) != 1 {
		t.Fatalf("spec %+v", spec)
	}
	rs := compat.AnthropicReplayedSearches(raw)
	if len(rs) != 2 || rs[0].ToolUseID != "s1" || rs[0].Query != "q1" || len(rs[0].Sealed) != 2 || rs[0].Sealed[1] != "e2" || rs[1].Query != "q2" || len(rs[1].Sealed) != 0 {
		t.Fatalf("replays %+v", rs)
	}
	if compat.AnthropicHostedWebSearch([]byte(`not json`)).Present || compat.AnthropicReplayedSearches([]byte(`not json`)) != nil {
		t.Fatal("garbage must read as nothing")
	}
}

func TestMessagesHostedNativeVendorUntouched(t *testing.T) {
	e := newHostedEnv(t, &hostedStub{script: scripted()}, nil)
	spec := compat.AnthropicHostedWebSearch([]byte(messagesBody(false, "3")))
	if _, ok := e.srv.hostedSearchFor(context.Background(), hostedToken(), routing.Target{Provider: routing.ProviderVendorAnthropic}, inference.APIFlavorAnthropicMessages, spec); ok {
		t.Fatal("active on the Anthropic vendor")
	}
}

// countingSealer counts the opens, to see when replayed results are unsealed.
type countingSealer struct {
	cipherSealer
	opens *int
}

func (c countingSealer) OpenMcpBlob(v int, b []byte) ([]byte, error) {
	*c.opens++
	return c.cipherSealer.OpenMcpBlob(v, b)
}

func TestMessagesReplayUnsealsOnlyWhenActive(t *testing.T) {
	e := newHostedEnv(t, &hostedStub{script: scripted()}, nil)
	n := 0
	cs := countingSealer{newCipherSealer(t), &n}
	owner := mcpgw.Principal{Token: auth.Token{ID: "tok_hosted", UserID: "usr_dev"}}
	e.srv.mcpSealer = cs
	enc, _ := e.srv.sealSearchResult(owner, websearch.Hit{URL: "https://a.com", Title: "t"})
	body := `{"model":"qwen-coder","max_tokens":64,"tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":"a"},{"role":"assistant","content":[{"type":"server_tool_use","id":"s1","name":"web_search","input":{"query":"q"}},{"type":"web_search_tool_result","tool_use_id":"s1","content":[{"encrypted_content":"` + enc + `"}]}]},{"role":"user","content":"b"}]}`
	post := func(secret string) {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+secret)
		rec := httptest.NewRecorder()
		e.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d %s", rec.Code, rec.Body.String())
		}
	}
	// Setting off, then a request on the Anthropic vendor path is not tested here:
	// the off case never opens anything.
	post(plainSecret)
	if n != 0 {
		t.Fatalf("%d opens with the setting off; want 0", n)
	}
	post(hostedSecret)
	if n == 0 {
		t.Fatal("an active search did not unseal the history")
	}
}

func TestAnthropicForcedHostedToolChoiceDropped(t *testing.T) {
	forced := `{"model":"qwen-coder","max_tokens":64,"tools":[{"type":"web_search_20250305","name":"web_search"},{"name":"shell","description":"run","input_schema":{"type":"object"}}],"tool_choice":{"type":"tool","name":"web_search"},"messages":[{"role":"user","content":"x"}]}`
	req, err := compat.ParseAnthropicMessages([]byte(forced))
	if err != nil || req.ToolChoice != nil {
		t.Fatalf("tool_choice %v, %v; want it dropped with the hosted tool", req.ToolChoice, err)
	}
	// A forced client tool stays.
	keep := strings.Replace(forced, `"name":"web_search"},"messages"`, `"name":"shell"},"messages"`, 1)
	if req, _ = compat.ParseAnthropicMessages([]byte(keep)); req.ToolChoice == nil {
		t.Fatal("a forced client tool was dropped")
	}
	// End to end, setting off and on: no upstream forced choice of web_search.
	for _, secret := range []string{plainSecret, hostedSecret} {
		e := newHostedEnv(t, &hostedStub{script: scripted()}, nil)
		e.postMessages(t, secret, forced, nil)
		if tc := e.stub.requests()[0].ToolChoice; tc != nil {
			t.Fatalf("upstream tool_choice %v; want none", tc)
		}
	}
}

// TestMessagesStopReasonAfterWithdrawal: a loop that ends on calls of the
// withdrawn tool alone answers end_turn, not tool_use (no tool_use block is
// left), streamed and buffered, as the native path does.
func TestMessagesStopReasonAfterWithdrawal(t *testing.T) {
	stubborn := func(n int, _ inference.Request) provider.Response {
		return provider.Response{ToolCalls: []inference.ToolCall{searchCall("c"+string(rune('a'+n)), "q")}, FinishReason: "tool_calls", Usage: usageOf(1)}
	}
	for _, stream := range []bool{false, true} {
		e := newHostedEnv(t, &hostedStub{script: stubborn}, nil, messagesHits...)
		body := e.postMessages(t, hostedSecret, messagesBody(stream, "1"), nil).Body.String()
		if len(e.stub.requests()) != 3 {
			t.Fatalf("stream=%v: %d rounds; want 3", stream, len(e.stub.requests()))
		}
		if !strings.Contains(body, `"stop_reason":"end_turn"`) || strings.Contains(body, `"stop_reason":"tool_use"`) {
			t.Fatalf("stream=%v: body %s; want stop_reason end_turn", stream, body)
		}
	}
}

// TestMessagesSearchErrorCodes: a failed search carries the Anthropic error
// code of its cause, and a call past the cap is a max_uses_exceeded result
// (as the vendor answers it) without running, streamed and buffered.
func TestMessagesSearchErrorCodes(t *testing.T) {
	long := `{"query":"` + strings.Repeat("x", 401) + `"}`
	for _, c := range []struct {
		name, args string
		status     int
		want       string
	}{
		{"invalid input", `{"query":""}`, 0, "invalid_tool_input"},
		{"query too long", long, 0, "query_too_long"},
		{"provider rate limit", `{"query":"q"}`, http.StatusTooManyRequests, "too_many_requests"},
		{"provider failure", `{"query":"q"}`, http.StatusInternalServerError, "unavailable"},
	} {
		for _, stream := range []bool{false, true} {
			stub := &hostedStub{script: scripted(
				provider.Response{ToolCalls: []inference.ToolCall{{ID: "c1", Name: hostedToolSearch, Arguments: c.args}}, Usage: usageOf(1)},
				provider.Response{Text: "ok", Usage: usageOf(1)},
			)}
			e := newHostedEnv(t, stub, nil, messagesHits...)
			e.searx.status = c.status
			body := e.postMessages(t, hostedSecret, messagesBody(stream, "9"), nil).Body.String()
			if !strings.Contains(body, `"error_code":"`+c.want+`"`) {
				t.Errorf("%s stream=%v: body %s; want error_code %s", c.name, stream, body, c.want)
			}
		}
	}
	for _, stream := range []bool{false, true} {
		stub := &hostedStub{script: scripted(
			provider.Response{ToolCalls: []inference.ToolCall{searchCall("c1", "first"), searchCall("c2", "second")}, Usage: usageOf(1)},
			provider.Response{Text: "ok", Usage: usageOf(1)},
		)}
		e := newHostedEnv(t, stub, nil, messagesHits...)
		body := e.postMessages(t, hostedSecret, messagesBody(stream, "1"), nil).Body.String()
		if e.searx.count() != 1 {
			t.Fatalf("stream=%v: %d searches ran; want 1", stream, e.searx.count())
		}
		if strings.Count(body, `"type":"server_tool_use"`) != 2 || !strings.Contains(body, `"query":"second"`) ||
			!strings.Contains(body, `"error_code":"max_uses_exceeded"`) {
			t.Errorf("stream=%v: body %s; want the second call as a max_uses_exceeded result", stream, body)
		}
		if !strings.Contains(body, `"web_search_requests":1`) {
			t.Errorf("stream=%v: body %s; want one counted search", stream, body)
		}
	}
}
