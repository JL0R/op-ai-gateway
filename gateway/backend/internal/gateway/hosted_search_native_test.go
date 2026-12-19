// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/websearch"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// nativeHostedProxy is a scripted llama.cpp-like passthrough upstream: script
// answers round n (0-based) with an SSE body; every upstream body is recorded.
// The translate path is never expected.
type nativeHostedProxy struct {
	mu     sync.Mutex
	bodies [][]byte
	script func(n int, body []byte) string
	// status, when set, gives round n's HTTP status (200 otherwise).
	status func(n int) int
	// reader, when set, gives round n's body reader for its script's answer.
	reader func(n int, sse string) io.Reader
}

func (p *nativeHostedProxy) Complete(context.Context, routing.Target, inference.Request) (provider.Response, error) {
	return provider.Response{}, errors.New("translate path not expected")
}

func (p *nativeHostedProxy) CompleteStream(context.Context, routing.Target, inference.Request, provider.StreamEmit) error {
	return errors.New("translate path not expected")
}

func (p *nativeHostedProxy) ProxyNative(_ context.Context, _ routing.Target, _ string, body []byte, _ string) (*provider.ProxyResponse, error) {
	p.mu.Lock()
	n := len(p.bodies)
	p.bodies = append(p.bodies, append([]byte(nil), body...))
	p.mu.Unlock()
	status := http.StatusOK
	if p.status != nil {
		status = p.status(n)
	}
	if status != http.StatusOK {
		return &provider.ProxyResponse{StatusCode: status, Header: http.Header{"Content-Type": []string{jsonContentType}}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"boom"}}`))}, nil
	}
	var answer io.Reader = strings.NewReader(p.script(n, body))
	if p.reader != nil {
		answer = p.reader(n, p.script(n, body))
	}
	return &provider.ProxyResponse{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(answer),
	}, nil
}

func (p *nativeHostedProxy) requests() [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]byte(nil), p.bodies...)
}

// upRound is what a scripted upstream round says.
type upRound struct {
	reasoning, text string
	calls           []inference.ToolCall
	in, out         int
}

// responsesUpstream renders a round as llama.cpp's /v1/responses stream does.
func responsesUpstream(id string, o upRound) string {
	var b strings.Builder
	seq := 0
	ev := func(typ string, m map[string]any) {
		m["type"] = typ
		m["sequence_number"] = seq
		seq++
		data, _ := json.Marshal(m)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", typ, data)
	}
	resp := func(status string, output []any, usage any) map[string]any {
		r := map[string]any{"id": "resp_" + id, "object": "response", "status": status, "model": "upstream-model", "output": output}
		if usage != nil {
			r["usage"] = usage
		}
		return r
	}
	ev("response.created", map[string]any{"response": resp("in_progress", []any{}, nil)})
	ev("response.in_progress", map[string]any{"response": resp("in_progress", []any{}, nil)})
	var output []any
	idx := 0
	if o.reasoning != "" {
		rid := "rs_" + id
		ev(eventResponseOutputItemAdded, map[string]any{"output_index": idx, "item": map[string]any{"id": rid, "type": "reasoning", "summary": []any{}, "content": []any{}, "encrypted_content": ""}})
		ev("response.reasoning_text.delta", map[string]any{"item_id": rid, "output_index": idx, "content_index": 0, "delta": o.reasoning})
		done := map[string]any{"id": rid, "type": "reasoning", "summary": []any{}, "content": []any{map[string]any{"type": "reasoning_text", "text": o.reasoning}}, "encrypted_content": ""}
		ev(eventResponseOutputItemDone, map[string]any{"output_index": idx, "item": done})
		output = append(output, done)
		idx++
	}
	if o.text != "" {
		mid := "msg_" + id
		ev(eventResponseOutputItemAdded, map[string]any{"output_index": idx, "item": map[string]any{"id": mid, "type": "message", "status": "in_progress", "role": "assistant", "content": []any{}}})
		ev("response.content_part.added", map[string]any{"item_id": mid, "output_index": idx, "content_index": 0, "part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}})
		for _, part := range strings.SplitAfter(o.text, " ") {
			if part != "" {
				ev("response.output_text.delta", map[string]any{"item_id": mid, "output_index": idx, "content_index": 0, "delta": part})
			}
		}
		part := map[string]any{"type": "output_text", "text": o.text, "annotations": []any{}}
		ev("response.output_text.done", map[string]any{"item_id": mid, "output_index": idx, "content_index": 0, "text": o.text})
		ev("response.content_part.done", map[string]any{"item_id": mid, "output_index": idx, "content_index": 0, "part": part})
		done := map[string]any{"id": mid, "type": "message", "status": "completed", "role": "assistant", "content": []any{part}}
		ev(eventResponseOutputItemDone, map[string]any{"output_index": idx, "item": done})
		output = append(output, done)
		idx++
	}
	for _, c := range o.calls {
		item := map[string]any{"id": "fc_" + c.ID, "type": "function_call", "call_id": c.ID, "name": c.Name, "arguments": "", "status": "in_progress"}
		ev(eventResponseOutputItemAdded, map[string]any{"output_index": idx, "item": item})
		ev("response.function_call_arguments.delta", map[string]any{"item_id": "fc_" + c.ID, "output_index": idx, "delta": c.Arguments})
		ev("response.function_call_arguments.done", map[string]any{"item_id": "fc_" + c.ID, "output_index": idx, "arguments": c.Arguments})
		done := map[string]any{"id": "fc_" + c.ID, "type": "function_call", "call_id": c.ID, "name": c.Name, "arguments": c.Arguments, "status": "completed"}
		ev(eventResponseOutputItemDone, map[string]any{"output_index": idx, "item": done})
		output = append(output, done)
		idx++
	}
	ev("response.completed", map[string]any{"response": resp("completed", output, map[string]any{"input_tokens": o.in, "output_tokens": o.out, "total_tokens": o.in + o.out})})
	return b.String()
}

// messagesUpstream renders a round as llama.cpp's /v1/messages stream does.
func messagesUpstream(id string, o upRound) string {
	var b strings.Builder
	ev := func(typ string, m map[string]any) {
		m["type"] = typ
		data, _ := json.Marshal(m)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", typ, data)
	}
	ev("message_start", map[string]any{"message": map[string]any{"id": "msg_" + id, "type": "message", "role": "assistant", "model": "upstream-model", "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": map[string]any{"input_tokens": o.in, "output_tokens": 0}}})
	idx := 0
	if o.reasoning != "" {
		ev("content_block_start", map[string]any{"index": idx, "content_block": map[string]any{"type": "thinking", "thinking": ""}})
		ev("content_block_delta", map[string]any{"index": idx, "delta": map[string]any{"type": "thinking_delta", "thinking": o.reasoning}})
		ev("content_block_delta", map[string]any{"index": idx, "delta": map[string]any{"type": "signature_delta", "signature": ""}})
		ev("content_block_stop", map[string]any{"index": idx})
		idx++
	}
	if o.text != "" {
		ev("content_block_start", map[string]any{"index": idx, "content_block": map[string]any{"type": "text", "text": ""}})
		for _, part := range strings.SplitAfter(o.text, " ") {
			if part != "" {
				ev("content_block_delta", map[string]any{"index": idx, "delta": map[string]any{"type": "text_delta", "text": part}})
			}
		}
		ev("content_block_stop", map[string]any{"index": idx})
		idx++
	}
	for _, c := range o.calls {
		ev("content_block_start", map[string]any{"index": idx, "content_block": map[string]any{"type": "tool_use", "id": c.ID, "name": c.Name, "input": map[string]any{}}})
		ev("content_block_delta", map[string]any{"index": idx, "delta": map[string]any{"type": "input_json_delta", "partial_json": c.Arguments}})
		ev("content_block_stop", map[string]any{"index": idx})
		idx++
	}
	stop := "end_turn"
	if len(o.calls) > 0 {
		stop = "tool_use"
	}
	ev("message_delta", map[string]any{"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]any{"output_tokens": o.out}})
	ev("message_stop", map[string]any{})
	return b.String()
}

// nativeHostedEnv serves a gateway whose gw-model target passes both coding
// agent endpoints through to prov, with the hosted web search tokens of
// newHostedEnvOn.
func nativeHostedEnv(t *testing.T, prov *nativeHostedProxy, settings map[string]any, hits ...websearch.Hit) *hostedEnv {
	t.Helper()
	srv := newNativeModeTestServer(prov, routing.EndpointModePassthrough, routing.EndpointModePassthrough)
	return newHostedEnvOn(t, srv, nil, settings, hits...)
}

// scriptedUpstream answers round n with render(rounds[n]) and with a plain
// answer past the end.
func scriptedUpstream(render func(string, upRound) string, rounds ...upRound) func(int, []byte) string {
	return func(n int, _ []byte) string {
		if n < len(rounds) {
			return render(fmt.Sprintf("up%d", n), rounds[n])
		}
		return render(fmt.Sprintf("up%d", n), upRound{text: "done", in: 1, out: 1})
	}
}

// nativeUnknownField is a field the gateway does not know; it must reach every
// round's upstream body with its value unchanged (numbers included).
const nativeUnknownField = `"x_unknown":{"a":[1,2.50,9007199254740993]}`

// nativeResponsesBody is a Codex-like body: a client function tool, the hosted
// web search tool, an unknown field and an earlier web_search_call.
const nativeResponsesBody = `{"model":"gw-model","stream":%s,"instructions":"be brief",` + nativeUnknownField + `,"tools":[{"type":"function","name":"shell","parameters":{"type":"object"}},{"type":"web_search"}],"input":[
	{"type":"message","role":"user","content":[{"type":"input_text","text":"find x"}]},
	{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"x"}},
	{"type":"message","role":"assistant","content":[{"type":"output_text","text":"x is y"}]},
	{"type":"message","role":"user","content":[{"type":"input_text","text":"and z?"}]}]}`

func nativeResponses(stream bool) string {
	return strings.Replace(nativeResponsesBody, "%s", fmt.Sprint(stream), 1)
}

// nativeSearchRounds: round 1 reasons, says a word, searches and opens a page
// (refused by the instance's filter); round 2 answers citing a hit.
var nativeSearchRounds = []upRound{
	{reasoning: "plan", text: "Let me search.", calls: []inference.ToolCall{
		searchCall("c1", "go news"),
		{ID: "c2", Name: hostedToolOpenPage, Arguments: `{"url":"https://blocked.test/p"}`},
	}, in: 10, out: 5},
	{reasoning: "write", text: "See https://a.com/1 for details.", in: 20, out: 7},
}

// upstreamJSON decodes an upstream body.
func upstreamJSON(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("upstream body %s: %v", b, err)
	}
	return m
}

func TestNativeHostedResponsesRounds(t *testing.T) {
	prov := &nativeHostedProxy{script: scriptedUpstream(responsesUpstream, nativeSearchRounds...)}
	e := nativeHostedEnv(t, prov, map[string]any{"domains": []string{"blocked.test"}}, searchHits...)
	rec := e.post(t, hostedSecret, nativeResponses(true))
	body := rec.Body.String()
	if strings.Contains(body, "SNIPPET-A1") {
		t.Fatal("search results reached the client")
	}
	events := responsesSSEEvents(t, body)

	count := map[string]int{}
	lastIdx, lastSeq := -1, -1
	byItem := map[string][]string{}
	var actions []map[string]any
	for _, ev := range events {
		count[ev.Type]++
		seq := int(ev.Data["sequence_number"].(float64))
		if seq != lastSeq+1 {
			t.Fatalf("sequence_number %d after %d; want consecutive", seq, lastSeq)
		}
		lastSeq = seq
		item, _ := ev.Data["item"].(map[string]any)
		if ev.Type == eventResponseOutputItemAdded {
			idx := int(ev.Data["output_index"].(float64))
			if idx <= lastIdx {
				t.Fatalf("output_index %d after %d; want strictly increasing", idx, lastIdx)
			}
			lastIdx = idx
		}
		if item != nil && item["type"] == "function_call" {
			t.Fatalf("an injected call reached the client: %v", item)
		}
		id, _ := ev.Data["item_id"].(string)
		if item != nil && item["type"] == "web_search_call" {
			id, _ = item["id"].(string)
			if ev.Type == eventResponseOutputItemAdded {
				if item["status"] != "in_progress" {
					t.Fatalf("added web_search_call %v; want in_progress", item)
				}
				actions = append(actions, item["action"].(map[string]any))
			}
			if ev.Type == eventResponseOutputItemDone && item["status"] != "completed" {
				t.Fatalf("done web_search_call %v; want completed", item)
			}
		}
		if strings.HasPrefix(id, "ws_") {
			byItem[id] = append(byItem[id], ev.Type)
		}
	}
	if count["response.created"] != 1 || count["response.completed"] != 1 || count["response.in_progress"] != 1 {
		t.Fatalf("created %d, in_progress %d, completed %d; want one each", count["response.created"], count["response.in_progress"], count["response.completed"])
	}
	if len(byItem) != 2 {
		t.Fatalf("web_search_call items %v; want 2", byItem)
	}
	want := []string{eventResponseOutputItemAdded, "response.web_search_call.in_progress", "response.web_search_call.searching", "response.web_search_call.completed", eventResponseOutputItemDone}
	for id, seq := range byItem {
		if strings.Join(seq, ",") != strings.Join(want, ",") {
			t.Fatalf("item %s events %v; want %v", id, seq, want)
		}
	}
	if len(actions) != 2 || actions[0]["type"] != "search" || actions[0]["query"] != "go news" || actions[1]["type"] != "open_page" || actions[1]["url"] != "https://blocked.test/p" {
		t.Fatalf("actions %v; want the search then the open_page", actions)
	}

	// The text of both rounds streamed live; the final one cites a hit.
	var deltas strings.Builder
	var citation map[string]any
	for _, ev := range events {
		if ev.Type == "response.output_text.delta" {
			deltas.WriteString(ev.Data["delta"].(string))
		}
		if ev.Type == "response.content_part.done" {
			part := ev.Data["part"].(map[string]any)
			if anns, _ := part["annotations"].([]any); len(anns) > 0 {
				citation = anns[0].(map[string]any)
			}
		}
	}
	if deltas.String() != "Let me search.See https://a.com/1 for details." {
		t.Fatalf("streamed text %q; want both rounds' text", deltas.String())
	}
	if count["response.output_text.annotation.added"] != 1 || citation == nil || citation["type"] != "url_citation" || citation["url"] != "https://a.com/1" || citation["title"] != "A one" ||
		int(citation["start_index"].(float64)) != 4 || int(citation["end_index"].(float64)) != 19 {
		t.Fatalf("citation %v (%d announced); want url_citation for https://a.com/1 at 4..19", citation, count["response.output_text.annotation.added"])
	}

	// response.completed is round 2's with every item, round one's id and the summed usage.
	last := events[len(events)-1]
	if last.Type != "response.completed" {
		t.Fatalf("last event %s; want response.completed", last.Type)
	}
	resp := last.Data["response"].(map[string]any)
	var types []string
	for _, it := range resp["output"].([]any) {
		types = append(types, it.(map[string]any)["type"].(string))
	}
	if strings.Join(types, ",") != "reasoning,message,web_search_call,web_search_call,reasoning,message" {
		t.Fatalf("completed output types %v", types)
	}
	if resp["id"] != "resp_up0" {
		t.Fatalf("completed response id %v; want round one's", resp["id"])
	}
	if u := resp["usage"].(map[string]any); u["input_tokens"] != float64(30) || u["output_tokens"] != float64(12) || u["total_tokens"] != float64(42) {
		t.Fatalf("completed usage %v; want the sum of both rounds", u)
	}
	if e.searx.count() != 1 {
		t.Fatalf("searx queries %d; want 1 (the page is refused by the filter)", e.searx.count())
	}

	// The upstream rounds: the tools replaced, the history noted, the turn appended.
	reqs := prov.requests()
	if len(reqs) != 2 {
		t.Fatalf("upstream rounds %d; want 2", len(reqs))
	}
	for i, r := range reqs {
		if !strings.Contains(string(r), nativeUnknownField) {
			t.Fatalf("round %d body lost the unknown field: %s", i+1, r)
		}
		m := upstreamJSON(t, r)
		if m["model"] != "upstream-model" || m["stream"] != true || m["instructions"] != "be brief" {
			t.Fatalf("round %d body %s", i+1, r)
		}
		var names []string
		for _, tool := range m["tools"].([]any) {
			tm := tool.(map[string]any)
			if tm["type"] != "function" {
				t.Fatalf("round %d tool %v; want function tools only", i+1, tm)
			}
			names = append(names, tm["name"].(string))
		}
		if strings.Join(names, ",") != "shell,web_search,open_page" {
			t.Fatalf("round %d tools %v", i+1, names)
		}
		if strings.Contains(string(r), `"web_search_call"`) || !strings.Contains(string(r), `"searched for: x"`) {
			t.Fatalf("round %d body %s; want the earlier search as its note", i+1, r)
		}
	}
	second := upstreamJSON(t, reqs[1])
	input := second["input"].([]any)
	tail := input[len(input)-6:]
	var shape []string
	for _, it := range tail {
		im := it.(map[string]any)
		shape = append(shape, im["type"].(string))
	}
	if strings.Join(shape, ",") != "reasoning,message,function_call,function_call,function_call_output,function_call_output" {
		t.Fatalf("appended turn %v", shape)
	}
	out1 := tail[4].(map[string]any)
	if tail[2].(map[string]any)["call_id"] != "c1" || out1["call_id"] != "c1" || !strings.Contains(out1["output"].(string), "SNIPPET-A1") {
		t.Fatalf("appended call and result %v / %v", tail[2], out1)
	}
	if tail[1].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] != "Let me search." {
		t.Fatalf("appended message %v; want round one's text", tail[1])
	}
}

func TestNativeHostedResponsesBuffered(t *testing.T) {
	prov := &nativeHostedProxy{script: scriptedUpstream(responsesUpstream, nativeSearchRounds...)}
	e := nativeHostedEnv(t, prov, map[string]any{"domains": []string{"blocked.test"}}, searchHits...)
	rec := e.post(t, hostedSecret, nativeResponses(false))
	if ct := rec.Header().Get("Content-Type"); ct != jsonContentType {
		t.Fatalf("content type %q; want JSON", ct)
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("body %s: %v", rec.Body.String(), err)
	}
	var types []string
	for _, it := range resp["output"].([]any) {
		types = append(types, it.(map[string]any)["type"].(string))
	}
	if strings.Join(types, ",") != "reasoning,message,web_search_call,web_search_call,reasoning,message" || resp["status"] != "completed" {
		t.Fatalf("buffered response %s", rec.Body.String())
	}
	if u := resp["usage"].(map[string]any); u["total_tokens"] != float64(42) {
		t.Fatalf("usage %v; want the sum", u)
	}
	rows := e.recorder.All()
	if len(rows) != 1 || rows[0].Status != "success" || rows[0].TotalTokens != 42 || rows[0].HTTPStatus != http.StatusOK || rows[0].ContentType != jsonContentType {
		t.Fatalf("usage rows %+v; want one success row with the summed tokens", rows)
	}
	for i, r := range prov.requests() {
		if upstreamJSON(t, r)["stream"] != true {
			t.Fatalf("round %d was not sent streaming: %s", i+1, r)
		}
	}
}

func TestNativeHostedClientCallMixing(t *testing.T) {
	prov := &nativeHostedProxy{script: scriptedUpstream(responsesUpstream,
		upRound{text: "Both.", calls: []inference.ToolCall{{ID: "k1", Name: "shell", Arguments: `{"cmd":"ls"}`}, searchCall("c1", "go news")}, in: 3, out: 2},
	)}
	e := nativeHostedEnv(t, prov, nil, searchHits...)
	events := responsesSSEEvents(t, e.post(t, hostedSecret, nativeResponses(true)).Body.String())
	if n := len(prov.requests()); n != 1 {
		t.Fatalf("upstream rounds %d; want 1 (the client call ends the loop)", n)
	}
	var calls, searches int
	for _, ev := range events {
		if ev.Type != eventResponseOutputItemDone {
			continue
		}
		switch item := ev.Data["item"].(map[string]any); item["type"] {
		case "function_call":
			calls++
			if item["name"] != "shell" || item["arguments"] != `{"cmd":"ls"}` {
				t.Fatalf("client call %v", item)
			}
		case "web_search_call":
			searches++
		}
	}
	if calls != 1 || searches != 1 || e.searx.count() != 1 {
		t.Fatalf("client calls %d, searches %d, queries %d; want one each", calls, searches, e.searx.count())
	}
	resp := events[len(events)-1].Data["response"].(map[string]any)
	if len(resp["output"].([]any)) != 3 {
		t.Fatalf("completed output %v; want message, client call, search", resp["output"])
	}
}

// nativeMessagesBody is a Claude Code-like body: the hosted tool with max_uses,
// a client tool, an unknown field and an earlier search (sealed %s).
const nativeMessagesBody = `{"model":"gw-model","max_tokens":256,"stream":true,` + nativeUnknownField + `,"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":3},{"name":"shell","description":"run","input_schema":{"type":"object"}}],"messages":[
	{"role":"user","content":"first"},
	{"role":"assistant","content":[{"type":"text","text":"Let me look."},{"type":"server_tool_use","id":"srvtoolu_old","name":"web_search","input":{"query":"old"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_old","content":[{"type":"web_search_result","url":"https://o.com/","title":"Old","encrypted_content":"%s"}]},{"type":"text","text":"Here it is."}]},
	{"role":"user","content":"look it up"}]}`

func TestNativeHostedMessagesRounds(t *testing.T) {
	prov := &nativeHostedProxy{script: scriptedUpstream(messagesUpstream,
		upRound{reasoning: "plan", text: "Searching. ", calls: []inference.ToolCall{searchCall("toolu_1", "go news")}, in: 10, out: 5},
		upRound{text: "Done.", in: 20, out: 7},
	)}
	e := nativeHostedEnv(t, prov, nil, messagesHits...)
	e.srv.mcpSealer = newCipherSealer(t)
	owner := mcpgw.Principal{Token: auth.Token{ID: "tok_hosted", UserID: "usr_dev"}}
	oldHit := websearch.Hit{URL: "https://o.com/", Title: "Old", Snippet: "OLD-SNIPPET"}
	sealed, err := e.srv.sealSearchResult(owner, oldHit)
	if err != nil {
		t.Fatal(err)
	}
	rec := e.postMessages(t, hostedSecret, fmt.Sprintf(nativeMessagesBody, sealed), nil)
	body := rec.Body.String()
	if strings.Contains(body, "SNIPPET-A1") || strings.Contains(body, "OLD-SNIPPET") {
		t.Fatal("search results reached the client in clear text")
	}
	events := responsesSSEEvents(t, body)
	count := map[string]int{}
	lastIdx := -1
	var blockTypes []string
	var final map[string]any
	for _, ev := range events {
		count[ev.Type]++
		if ev.Type == "content_block_start" {
			idx := int(ev.Data["index"].(float64))
			if idx != lastIdx+1 {
				t.Fatalf("block index %d after %d; want consecutive", idx, lastIdx)
			}
			lastIdx = idx
			cb := ev.Data["content_block"].(map[string]any)
			blockTypes = append(blockTypes, cb["type"].(string))
			if cb["type"] == "tool_use" {
				t.Fatalf("an injected call reached the client: %v", cb)
			}
		}
		if ev.Type == "message_delta" {
			final = ev.Data
		}
	}
	if count["message_start"] != 1 || count["message_delta"] != 1 || count["message_stop"] != 1 {
		t.Fatalf("message_start %d, message_delta %d, message_stop %d; want one each", count["message_start"], count["message_delta"], count["message_stop"])
	}
	if strings.Join(blockTypes, ",") != "thinking,text,server_tool_use,web_search_tool_result,text" {
		t.Fatalf("blocks %v", blockTypes)
	}
	if events[len(events)-1].Type != "message_stop" {
		t.Fatalf("last event %s; want message_stop", events[len(events)-1].Type)
	}
	delta := final["delta"].(map[string]any)
	usage := final["usage"].(map[string]any)
	if delta["stop_reason"] != "end_turn" || usage["input_tokens"] != float64(30) || usage["output_tokens"] != float64(12) ||
		usage["server_tool_use"].(map[string]any)["web_search_requests"] != float64(1) {
		t.Fatalf("message_delta %v", final)
	}

	reqs := prov.requests()
	if len(reqs) != 2 {
		t.Fatalf("upstream rounds %d; want 2", len(reqs))
	}
	for i, r := range reqs {
		if !strings.Contains(string(r), nativeUnknownField) {
			t.Fatalf("round %d body lost the unknown field: %s", i+1, r)
		}
		m := upstreamJSON(t, r)
		var names []string
		for _, tool := range m["tools"].([]any) {
			tm := tool.(map[string]any)
			if tm["type"] != nil {
				t.Fatalf("round %d tool %v; want custom tools only", i+1, tm)
			}
			names = append(names, tm["name"].(string))
		}
		if strings.Join(names, ",") != "shell,web_search" {
			t.Fatalf("round %d tools %v", i+1, names)
		}
		if strings.Contains(string(r), "server_tool_use") || strings.Contains(string(r), "web_search_tool_result") {
			t.Fatalf("round %d still carries server blocks: %s", i+1, r)
		}
		// The earlier search: a web_search tool_use and its unsealed result.
		msgs := m["messages"].([]any)
		var roles []string
		for _, msg := range msgs[:5] {
			roles = append(roles, msg.(map[string]any)["role"].(string))
		}
		if strings.Join(roles, ",") != "user,assistant,user,assistant,user" {
			t.Fatalf("round %d replayed roles %v", i+1, roles)
		}
		use := msgs[1].(map[string]any)["content"].([]any)[1].(map[string]any)
		res := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
		if use["type"] != "tool_use" || use["id"] != "srvtoolu_old" || use["input"].(map[string]any)["query"] != "old" ||
			res["type"] != "tool_result" || res["tool_use_id"] != "srvtoolu_old" || res["content"] != websearch.FormatHits([]websearch.Hit{oldHit}) {
			t.Fatalf("round %d replayed search %v / %v", i+1, use, res)
		}
	}
	msgs := upstreamJSON(t, reqs[1])["messages"].([]any)
	asst := msgs[len(msgs)-2].(map[string]any)
	user := msgs[len(msgs)-1].(map[string]any)
	var asstTypes []string
	for _, blk := range asst["content"].([]any) {
		asstTypes = append(asstTypes, blk.(map[string]any)["type"].(string))
	}
	result := user["content"].([]any)[0].(map[string]any)
	if asst["role"] != "assistant" || strings.Join(asstTypes, ",") != "thinking,text,tool_use" || user["role"] != "user" ||
		result["tool_use_id"] != "toolu_1" || !strings.Contains(result["content"].(string), "SNIPPET-A1") {
		t.Fatalf("appended turn %v / %v", asst, user)
	}
}

func TestNativeHostedUsageOneRow(t *testing.T) {
	prov := &nativeHostedProxy{script: scriptedUpstream(responsesUpstream, nativeSearchRounds...)}
	e := nativeHostedEnv(t, prov, map[string]any{"domains": []string{"blocked.test"}}, searchHits...)
	e.post(t, hostedSecret, nativeResponses(true))
	events := e.srv.Usage.All()
	if len(events) != 1 {
		t.Fatalf("usage rows %d; want 1", len(events))
	}
	ev := events[0]
	if ev.InputTokens != 30 || ev.OutputTokens != 12 || ev.TotalTokens != 42 || ev.Status != "success" {
		t.Fatalf("usage row %+v; want the sum of both rounds", ev)
	}
	if calls := e.calls.all(); len(calls) != 2 || calls[0].Endpoint != mcpgw.EndpointHostedResponses {
		t.Fatalf("call records %+v; want two hosted_responses records", calls)
	}
}

func TestNativeHostedInactiveIsUntouched(t *testing.T) {
	cases := []struct {
		name, path, body, flavor string
		render                   func(string, upRound) string
	}{
		{"responses", "/v1/responses", nativeResponses(true), inference.APIFlavorOpenAIResponses, responsesUpstream},
		{"messages", "/v1/messages", fmt.Sprintf(nativeMessagesBody, "opaque"), inference.APIFlavorAnthropicMessages, messagesUpstream},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			answer := tc.render("up0", upRound{text: "plain", calls: []inference.ToolCall{searchCall("c1", "q")}, in: 1, out: 1})
			prov := &nativeHostedProxy{script: func(int, []byte) string { return answer }}
			e := nativeHostedEnv(t, prov, nil, searchHits...)
			// Today's edits of a passthrough body, without the search.
			want, _, _, _ := sanitizeSwitchHistory(rewriteModelField([]byte(tc.body), "upstream-model"), tc.flavor, switchClassLocal)
			for _, secret := range []string{plainSecret, hostedSecret} {
				if secret == hostedSecret {
					// The setting is set but not in force (grant lapsed).
					e.dir.setGranted("tok_hosted")
				}
				before := len(prov.requests())
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
				req.Header.Set("Authorization", "Bearer "+secret)
				rec := httptest.NewRecorder()
				e.srv.ServeHTTP(rec, req)
				reqs := prov.requests()[before:]
				if len(reqs) != 1 || string(reqs[0]) != string(want) {
					t.Fatalf("%s: upstream bodies %q; want exactly today's %s", secret, reqs, want)
				}
				if rec.Body.String() != answer {
					t.Fatalf("%s: client body differs from the upstream answer:\n%s", secret, rec.Body.String())
				}
			}
			if e.searx.count() != 0 || len(e.calls.all()) != 0 {
				t.Fatal("a search ran without the setting in force")
			}
		})
	}
}

func TestRewriteHostedTools(t *testing.T) {
	h := &hostedSearch{maxSearches: 2, injected: map[string]bool{hostedToolSearch: true, hostedToolOpenPage: true}}
	raw := []byte(`{"z":{"keep":[1.50,"x"]},"tools":[{"type":"function","name":"shell"},{"type":"web_search","filters":{}}],"tool_choice":{"type":"web_search"}}`)
	out, err := rewriteHostedTools(raw, inference.APIFlavorOpenAIResponses, h)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"z":{"keep":[1.50,"x"]}`) || strings.Contains(string(out), "tool_choice") ||
		!strings.Contains(string(out), `{"type":"function","name":"shell"}`) || strings.Count(string(out), `"type":"function"`) != 3 {
		t.Fatalf("rewritten %s", out)
	}
	// Idempotent, and the cap withdraws the injected tools.
	again, err := rewriteHostedTools(out, inference.APIFlavorOpenAIResponses, h)
	if err != nil || string(again) != string(out) {
		t.Fatalf("second rewrite %s (%v); want unchanged", again, err)
	}
	h.used = 2
	capped, err := rewriteHostedTools(out, inference.APIFlavorOpenAIResponses, h)
	if err != nil || strings.Contains(string(capped), hostedToolSearch) || !strings.Contains(string(capped), "shell") {
		t.Fatalf("capped %s (%v); want only the client tool", capped, err)
	}
	// Messages: the hosted tool becomes the injected custom tool, and a
	// tool_choice forcing it by name is removed.
	hm := &hostedSearch{maxSearches: 5, injected: map[string]bool{hostedToolSearch: true}}
	rawM := []byte(`{"tools":[{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"tool","name":"web_search"}}`)
	outM, err := rewriteHostedTools(rawM, inference.APIFlavorAnthropicMessages, hm)
	if err != nil || strings.Contains(string(outM), "web_search_20250305") || strings.Contains(string(outM), "tool_choice") || !strings.Contains(string(outM), `"input_schema"`) {
		t.Fatalf("messages rewrite %s (%v)", outM, err)
	}
	hm.used = 5
	outM, err = rewriteHostedTools(outM, inference.APIFlavorAnthropicMessages, hm)
	if err != nil || strings.Contains(string(outM), "tools") {
		t.Fatalf("messages at the cap %s (%v); want no tools left", outM, err)
	}
	// A collision: the client's own function tool named web_search is the
	// client's (injectTools left the name uninjected), so it stays, with a
	// tool_choice forcing it; only open_page is added.
	hc := &hostedSearch{maxSearches: 5, injected: map[string]bool{hostedToolOpenPage: true}}
	rawC := []byte(`{"tools":[{"type":"function","name":"web_search","parameters":{"type":"object","x":1}},{"type":"web_search"}],"tool_choice":{"type":"function","name":"web_search"}}`)
	outC, err := rewriteHostedTools(rawC, inference.APIFlavorOpenAIResponses, hc)
	if err != nil {
		t.Fatal(err)
	}
	var gotC struct {
		Tools []struct {
			Type, Name string
			Parameters map[string]any
		}
		ToolChoice map[string]any `json:"tool_choice"`
	}
	if err := json.Unmarshal(outC, &gotC); err != nil {
		t.Fatal(err)
	}
	if len(gotC.Tools) != 2 || gotC.Tools[0].Name != hostedToolSearch || gotC.Tools[0].Parameters["x"] != float64(1) ||
		gotC.Tools[1].Name != hostedToolOpenPage || gotC.ToolChoice["name"] != hostedToolSearch {
		t.Fatalf("collision rewrite %s; want the client's web_search kept with its tool_choice, open_page added", outC)
	}
}

func TestNativeHostedHistoryEdits(t *testing.T) {
	// Codex: with the search active the earlier search is a note; off, it is dropped as before (#466).
	resp := []byte(`{"input":[{"type":"web_search_call","action":{"type":"open_page","url":"https://a.com"}},{"type":"web_search_call","action":{}}]}`)
	off, dropped, _, _ := sanitizeSwitchHistory(resp, inference.APIFlavorOpenAIResponses, switchClassLocal)
	if dropped != 2 || string(off) != `{"input":[]}` {
		t.Fatalf("inactive %s (dropped %d)", off, dropped)
	}
	on, dropped, _, converted := sanitizeSwitchHistoryFor(resp, inference.APIFlavorOpenAIResponses, switchClassLocal, hostedHistory{active: true})
	if dropped != 1 || converted != 1 || string(on) != `{"input":[{"content":[{"text":"opened page: https://a.com","type":"output_text"}],"role":"assistant","type":"message"}]}` {
		t.Fatalf("active %s (dropped %d, converted %d)", on, dropped, converted)
	}
	// Claude Code: untouched while inactive; converted while active, a foreign result empty.
	msgs := []byte(`{"messages":[{"role":"user","content":"q"},{"role":"assistant","content":[{"type":"server_tool_use","id":"s1","name":"web_search","input":{"query":"a"}},{"type":"server_tool_use","id":"s2","name":"web_search","input":{"query":"b"}},{"type":"web_search_tool_result","tool_use_id":"s1","content":[]},{"type":"web_search_tool_result","tool_use_id":"s2","content":[]},{"type":"web_search_tool_result","tool_use_id":"zz","content":[]}]},{"role":"user","content":"next"}]}`)
	if out, _, _, _ := sanitizeSwitchHistory(msgs, inference.APIFlavorAnthropicMessages, switchClassLocal); &out[0] != &msgs[0] {
		t.Fatal("inactive Messages history was edited")
	}
	out, dropped, _, converted := sanitizeSwitchHistoryFor(msgs, inference.APIFlavorAnthropicMessages, switchClassLocal, hostedHistory{active: true, replay: map[string]string{"s1": "HITS"}})
	want := `{"messages":[{"role":"user","content":"q"},{"content":[{"id":"s1","input":{"query":"a"},"name":"web_search","type":"tool_use"},{"id":"s2","input":{"query":"b"},"name":"web_search","type":"tool_use"}],"role":"assistant"},{"content":[{"content":"HITS","tool_use_id":"s1","type":"tool_result"},{"content":"","tool_use_id":"s2","type":"tool_result"},{"text":"next","type":"text"}],"role":"user"}]}`
	if string(out) != want || dropped != 1 || converted != 2 {
		t.Fatalf("active Messages history\n got %s\nwant %s (dropped %d, converted %d)", out, want, dropped, converted)
	}
}

// TestNativeHostedStopsOneRoundAfterWithdrawal: with max_uses 1 the tool is
// withdrawn after the first search; a model that keeps calling it gets one
// more round (answered search_limit_reached), then the loop answers with the
// limit text and stops with end_turn.
func TestNativeHostedStopsOneRoundAfterWithdrawal(t *testing.T) {
	prov := &nativeHostedProxy{script: func(n int, _ []byte) string {
		return messagesUpstream(fmt.Sprintf("up%d", n), upRound{calls: []inference.ToolCall{searchCall(fmt.Sprintf("toolu_%d", n), "q")}, in: 1, out: 1})
	}}
	e := nativeHostedEnv(t, prov, nil, messagesHits...)
	body := strings.Replace(strings.Replace(messagesSimpleBody, "%s", "true", 1), "%s", "1", 1)
	body = strings.Replace(body, `"qwen-coder"`, `"gw-model"`, 1)
	events := responsesSSEEvents(t, e.postMessages(t, hostedSecret, body, nil).Body.String())
	reqs := prov.requests()
	if len(reqs) != 3 || e.searx.count() != 1 {
		t.Fatalf("%d rounds, %d searches; want 3 rounds and 1 search", len(reqs), e.searx.count())
	}
	toolNames := func(r []byte) []string {
		var names []string
		tools, _ := upstreamJSON(t, r)["tools"].([]any)
		for _, tool := range tools {
			names = append(names, tool.(map[string]any)["name"].(string))
		}
		return names
	}
	if got := toolNames(reqs[0]); strings.Join(got, ",") != "shell,web_search" {
		t.Fatalf("first round tools %v", got)
	}
	for i, r := range reqs[1:] {
		if got := toolNames(r); strings.Join(got, ",") != "shell" {
			t.Fatalf("round %d tools %v; want the injected tool withdrawn", i+2, got)
		}
	}
	if !strings.Contains(string(reqs[2]), hostedLimitReachedCode) {
		t.Fatalf("third round %s; want the second round's call answered %s", reqs[2], hostedLimitReachedCode)
	}
	var text strings.Builder
	var stop any
	for _, ev := range events {
		if ev.Type == "content_block_delta" {
			if d := ev.Data["delta"].(map[string]any); d["type"] == "text_delta" {
				text.WriteString(d["text"].(string))
			}
		}
		if ev.Type == "message_delta" {
			stop = ev.Data["delta"].(map[string]any)["stop_reason"]
		}
		if cb, _ := ev.Data["content_block"].(map[string]any); cb != nil && cb["type"] == "tool_use" {
			t.Fatalf("an injected call reached the client: %v", cb)
		}
	}
	if text.String() != hostedLimitAnswer || stop != "end_turn" {
		t.Fatalf("answer %q, stop %v; want the limit answer and end_turn", text.String(), stop)
	}
	// the second round's call past the cap is a max_uses_exceeded result
	uses, refused := 0, 0
	for _, ev := range events {
		cb, _ := ev.Data["content_block"].(map[string]any)
		switch {
		case cb == nil:
		case cb["type"] == "server_tool_use":
			uses++
		case cb["type"] == "web_search_tool_result":
			if c, _ := cb["content"].(map[string]any); c != nil && c["error_code"] == "max_uses_exceeded" {
				refused++
			}
		}
	}
	if uses != 2 || refused != 1 {
		t.Fatalf("%d server_tool_use blocks, %d max_uses_exceeded results; want 2 and 1", uses, refused)
	}
}

// TestNativeHostedWatchdogSpansRounds: the idle watchdog is held while a
// search runs and armed afresh for the next round, so a search slower than the
// idle window does not end the stream.
func TestNativeHostedWatchdogSpansRounds(t *testing.T) {
	prov := &nativeHostedProxy{script: scriptedUpstream(responsesUpstream, upRound{calls: []inference.ToolCall{searchCall("c1", "q")}, in: 1, out: 1})}
	e := nativeHostedEnv(t, prov, nil, searchHits...)
	e.srv.streamIdleTimeout = 100 * time.Millisecond
	e.searx.delay = 300 * time.Millisecond
	body := e.post(t, hostedSecret, nativeResponses(true)).Body.String()
	if !strings.Contains(body, "response.completed") || strings.Contains(body, "response.failed") {
		t.Fatalf("stream %s; want it completed", body)
	}
	if rows := e.recorder.All(); len(rows) != 1 || rows[0].Status != "success" {
		t.Fatalf("usage rows %+v; want one success row", rows)
	}
}

// TestNativeHostedLaterRoundFailure: a later round the upstream refuses ends
// the started stream with response.failed (never a second created or a
// completed), and the one usage row is an error upstream.500 with round one's
// tokens, logged as the round's refusal, not as a copy error.
func TestNativeHostedLaterRoundFailure(t *testing.T) {
	prov := &nativeHostedProxy{
		script: scriptedUpstream(responsesUpstream, upRound{text: "Searching.", calls: []inference.ToolCall{searchCall("c1", "q")}, in: 4, out: 2}),
		status: func(n int) int {
			if n == 1 {
				return http.StatusInternalServerError
			}
			return http.StatusOK
		},
	}
	e := nativeHostedEnv(t, prov, nil, searchHits...)
	logs := captureContainerLogs(t)
	events := responsesSSEEvents(t, e.post(t, hostedSecret, nativeResponses(true)).Body.String())
	count := map[string]int{}
	for _, ev := range events {
		count[ev.Type]++
	}
	if last := events[len(events)-1]; last.Type != "response.failed" || count["response.completed"] != 0 || count["response.created"] != 1 {
		t.Fatalf("events %v; want one created and a final response.failed", count)
	}
	rows := e.recorder.All()
	if len(rows) != 1 || rows[0].Status != "error" || rows[0].ErrorCode != "upstream.500" || rows[0].InputTokens != 4 {
		t.Fatalf("usage rows %+v; want one error row upstream.500 with round one's tokens", rows)
	}
	if out := logs.String(); strings.Contains(out, "copy error") || !strings.Contains(out, "hosted web search round failed") {
		t.Fatalf("logs %s; want the refused round logged as such, never as a copy error", out)
	}
}

func TestNativeHostedMessagesBuffered(t *testing.T) {
	prov := &nativeHostedProxy{script: scriptedUpstream(messagesUpstream,
		upRound{text: "Searching. ", calls: []inference.ToolCall{searchCall("toolu_1", "go news")}, in: 10, out: 5},
		upRound{text: "Done.", in: 20, out: 7},
	)}
	e := nativeHostedEnv(t, prov, nil, messagesHits...)
	body := strings.Replace(strings.Replace(messagesSimpleBody, "%s", "false", 1), "%s", "5", 1)
	body = strings.Replace(body, `"qwen-coder"`, `"gw-model"`, 1)
	rec := e.postMessages(t, hostedSecret, body, nil)
	var msg map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &msg); err != nil {
		t.Fatalf("body %s: %v", rec.Body.String(), err)
	}
	var types []string
	for _, blk := range msg["content"].([]any) {
		types = append(types, blk.(map[string]any)["type"].(string))
	}
	usage := msg["usage"].(map[string]any)
	if strings.Join(types, ",") != "text,server_tool_use,web_search_tool_result,text" || msg["stop_reason"] != "end_turn" || msg["id"] != "msg_up0" ||
		usage["input_tokens"] != float64(30) || usage["server_tool_use"].(map[string]any)["web_search_requests"] != float64(1) {
		t.Fatalf("buffered message %s", rec.Body.String())
	}
}

// nativeAgentErrorFrame is an agent-managed target's terminal error frame.
const nativeAgentErrorFrame = "data: {\"error\":{\"code\":\"runtime.model_unloaded\",\"message\":\"gone\"}}\n\n"

// TestNativeHostedAgentErrorFrame: an agent-managed target that ends a round
// with its terminal error frame -- the first round or a later one -- ends the
// client's stream with the flavor's failure (one response.created, no
// completed), and the one usage row carries the agent's runtime.* code, never
// the loop's own round failure.
func TestNativeHostedAgentErrorFrame(t *testing.T) {
	flavors := []struct {
		name, path, terminal, failure string
		render                        func(string, upRound) string
		body                          string
		hits                          []websearch.Hit
	}{
		{"responses", "/v1/responses", "event: response.completed", "response.failed", responsesUpstream, nativeResponses(true), searchHits},
		{"messages", "/v1/messages", "event: message_delta", "error", messagesUpstream, fmt.Sprintf(nativeMessagesBody, "opaque"), messagesHits},
	}
	for _, fl := range flavors {
		for _, failing := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s round %d", fl.name, failing+1), func(t *testing.T) {
				full := scriptedUpstream(fl.render,
					upRound{text: "Searching.", calls: []inference.ToolCall{searchCall("c1", "q")}, in: 4, out: 2},
					upRound{text: "Partial", in: 3, out: 1},
				)
				prov := &nativeHostedProxy{script: func(n int, body []byte) string {
					sse := full(n, body)
					if n == failing {
						// The round's events up to its terminal event, then the agent's frame.
						sse = sse[:strings.Index(sse, fl.terminal)] + nativeAgentErrorFrame
					}
					return sse
				}}
				e := nativeHostedEnv(t, prov, nil, fl.hits...)
				req := httptest.NewRequest(http.MethodPost, fl.path, strings.NewReader(fl.body))
				req.Header.Set("Authorization", "Bearer "+hostedSecret)
				rec := httptest.NewRecorder()
				e.srv.ServeHTTP(rec, req)
				events := responsesSSEEvents(t, rec.Body.String())
				count := map[string]int{}
				for _, ev := range events {
					count[ev.Type]++
				}
				last := events[len(events)-1]
				if last.Type != fl.failure || count["response.completed"] != 0 || count["message_stop"] != 0 || count["response.created"]+count["message_start"] != 1 {
					t.Fatalf("events %v, last %s; want one start and a final %s", count, last.Type, fl.failure)
				}
				if !strings.Contains(rec.Body.String(), "runtime.model_unloaded") {
					t.Fatalf("stream %s; want the agent's failure relayed", rec.Body.String())
				}
				if fl.name == "responses" {
					if id := last.Data["response"].(map[string]any)["id"]; id != "resp_up0" {
						t.Fatalf("response.failed id %v; want round one's resp_up0", id)
					}
				}
				if n := len(prov.requests()); n != failing+1 {
					t.Fatalf("upstream rounds %d; want %d", n, failing+1)
				}
				// A Responses round states its tokens only in its response.completed,
				// a Messages round its input tokens already in message_start.
				wantIn := 4 * failing
				if fl.name == "messages" {
					wantIn = 4 + 3*failing
				}
				rows := e.recorder.All()
				if len(rows) != 1 || rows[0].Status != "error" || rows[0].ErrorCode != "runtime.model_unloaded" || rows[0].InputTokens != wantIn {
					t.Fatalf("usage rows %+v; want one error row runtime.model_unloaded with the rounds' tokens", rows)
				}
			})
		}
	}
}

// upEvents builds a Responses upstream stream event by event.
type upEvents struct {
	b   strings.Builder
	seq int
}

func (u *upEvents) ev(typ string, m map[string]any) *upEvents {
	m["type"] = typ
	m["sequence_number"] = u.seq
	u.seq++
	data, _ := json.Marshal(m)
	fmt.Fprintf(&u.b, "event: %s\ndata: %s\n\n", typ, data)
	return u
}

func (u *upEvents) created(id string) *upEvents {
	resp := map[string]any{"id": id, "object": "response", "status": "in_progress", "output": []any{}}
	return u.ev("response.created", map[string]any{"response": resp})
}

func (u *upEvents) completed(id string, in, out int) *upEvents {
	resp := map[string]any{"id": id, "object": "response", "status": "completed", "output": []any{}, "usage": map[string]any{"input_tokens": in, "output_tokens": out, "total_tokens": in + out}}
	return u.ev("response.completed", map[string]any{"response": resp})
}

// injectedCall streams an injected search call at output index oi whose
// argument events name the item by item_id only, as an upstream may.
func (u *upEvents) injectedCall(oi int, id, query string) *upEvents {
	args := fmt.Sprintf(`{"query":%q}`, query)
	item := map[string]any{"id": "fc_" + id, "type": "function_call", "call_id": id, "name": hostedToolSearch, "arguments": "", "status": "in_progress"}
	u.ev(eventResponseOutputItemAdded, map[string]any{"output_index": oi, "item": item})
	u.ev("response.function_call_arguments.delta", map[string]any{"item_id": "fc_" + id, "delta": args})
	u.ev("response.function_call_arguments.done", map[string]any{"item_id": "fc_" + id, "arguments": args})
	done := map[string]any{"id": "fc_" + id, "type": "function_call", "call_id": id, "name": hostedToolSearch, "arguments": args, "status": "completed"}
	return u.ev(eventResponseOutputItemDone, map[string]any{"output_index": oi, "item": done})
}

// TestNativeHostedResponsesItemEdges: the output is assembled in output_index
// order though the upstream completes a later item first; an injected call's
// events that name it by item_id only never reach the client; a
// custom_tool_call is the client's call and ends the loop.
func TestNativeHostedResponsesItemEdges(t *testing.T) {
	msg := map[string]any{"id": "msg_1", "type": "message", "status": "in_progress", "role": "assistant", "content": []any{}}
	msgDone := map[string]any{"id": "msg_1", "type": "message", "status": "completed", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "Hi.", "annotations": []any{}}}}
	rsn := map[string]any{"id": "rs_1", "type": "reasoning", "summary": []any{}}
	custom := map[string]any{"id": "ctc_1", "type": "custom_tool_call", "call_id": "k1", "name": "apply_patch", "input": "*** Begin Patch"}
	round1 := new(upEvents).created("resp_up0").
		ev(eventResponseOutputItemAdded, map[string]any{"output_index": 0, "item": msg}).
		ev(eventResponseOutputItemAdded, map[string]any{"output_index": 1, "item": rsn}).
		ev(eventResponseOutputItemDone, map[string]any{"output_index": 1, "item": rsn}).
		ev("response.output_text.delta", map[string]any{"item_id": "msg_1", "output_index": 0, "content_index": 0, "delta": "Hi."}).
		ev(eventResponseOutputItemDone, map[string]any{"output_index": 0, "item": msgDone}).
		injectedCall(2, "c1", "go news").
		completed("resp_up0", 3, 2).b.String()
	round2 := new(upEvents).created("resp_up1").
		ev(eventResponseOutputItemAdded, map[string]any{"output_index": 0, "item": custom}).
		ev(eventResponseOutputItemDone, map[string]any{"output_index": 0, "item": custom}).
		completed("resp_up1", 5, 1).b.String()
	prov := &nativeHostedProxy{script: func(n int, _ []byte) string {
		if n == 0 {
			return round1
		}
		return round2
	}}
	e := nativeHostedEnv(t, prov, nil, searchHits...)
	body := e.post(t, hostedSecret, nativeResponses(true)).Body.String()
	if strings.Contains(body, "function_call") || strings.Contains(body, `"fc_c1"`) {
		t.Fatalf("an injected call's events reached the client:\n%s", body)
	}
	if n := len(prov.requests()); n != 2 {
		t.Fatalf("upstream rounds %d; want 2 (the custom tool call ends the loop)", n)
	}
	events := responsesSSEEvents(t, body)
	last := events[len(events)-1]
	if last.Type != "response.completed" {
		t.Fatalf("last event %s; want response.completed", last.Type)
	}
	var types []string
	for _, it := range last.Data["response"].(map[string]any)["output"].([]any) {
		types = append(types, it.(map[string]any)["type"].(string))
	}
	if strings.Join(types, ",") != "message,reasoning,web_search_call,custom_tool_call" {
		t.Fatalf("completed output %v; want output_index order with the custom tool call", types)
	}
}

// TestNativeHostedResponsesEchoesClientTools: the upstream's echo of the
// request it was sent (the injected function tools) is replaced by the
// client's own tools and tool_choice in every response object the client
// gets.
func TestNativeHostedResponsesEchoesClientTools(t *testing.T) {
	echo := func(n int, body []byte) string {
		sse := scriptedUpstream(responsesUpstream, nativeSearchRounds...)(n, body)
		var sent struct {
			Tools json.RawMessage `json:"tools"`
		}
		_ = json.Unmarshal(body, &sent)
		return strings.ReplaceAll(sse, `"object":"response"`, `"object":"response","tool_choice":"auto","tools":`+string(sent.Tools))
	}
	for _, stream := range []bool{true, false} {
		prov := &nativeHostedProxy{script: echo}
		e := nativeHostedEnv(t, prov, map[string]any{"domains": []string{"blocked.test"}}, searchHits...)
		body := strings.Replace(nativeResponses(stream), `"instructions"`, `"tool_choice":"required","instructions"`, 1)
		out := e.post(t, hostedSecret, body).Body.String()
		var resps []map[string]any
		if stream {
			for _, ev := range responsesSSEEvents(t, out) {
				if r, ok := ev.Data["response"].(map[string]any); ok {
					resps = append(resps, r)
				}
			}
		} else {
			var r map[string]any
			if err := json.Unmarshal([]byte(out), &r); err != nil {
				t.Fatalf("body %s: %v", out, err)
			}
			resps = append(resps, r)
		}
		if len(resps) == 0 {
			t.Fatalf("stream %v: no response objects in %s", stream, out)
		}
		for _, r := range resps {
			tools, _ := r["tools"].([]any)
			if len(tools) != 2 || tools[0].(map[string]any)["name"] != "shell" || tools[1].(map[string]any)["type"] != "web_search" || r["tool_choice"] != "required" {
				t.Fatalf("stream %v: response tools %v / %v; want the client's own", stream, r["tools"], r["tool_choice"])
			}
		}
	}
}

// TestNativeHostedDoneSentinel: an upstream that ends every round with
// [DONE] gives the client exactly one, after the one response.completed.
func TestNativeHostedDoneSentinel(t *testing.T) {
	prov := &nativeHostedProxy{script: func(n int, body []byte) string {
		return scriptedUpstream(responsesUpstream, nativeSearchRounds...)(n, body) + "data: [DONE]\n\n"
	}}
	e := nativeHostedEnv(t, prov, map[string]any{"domains": []string{"blocked.test"}}, searchHits...)
	body := e.post(t, hostedSecret, nativeResponses(true)).Body.String()
	if strings.Count(body, "[DONE]") != 1 || !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("stream %s; want exactly one trailing [DONE]", body)
	}
	events := responsesSSEEvents(t, strings.TrimSuffix(body, "data: [DONE]\n\n"))
	if n := len(prov.requests()); n != 2 || events[len(events)-1].Type != "response.completed" {
		t.Fatalf("%d rounds, last event %s; want 2 rounds ending with response.completed", n, events[len(events)-1].Type)
	}
}

// cancellingReader yields part of a round's stream, then cancels the client
// request and fails as a transport whose request was cancelled does.
type cancellingReader struct {
	part   io.Reader
	cancel context.CancelFunc
}

func (c *cancellingReader) Read(p []byte) (int, error) {
	n, err := c.part.Read(p)
	if err == io.EOF {
		c.cancel()
		return n, context.Canceled
	}
	return n, err
}

// TestNativeHostedClientCancel: a client that goes away during a search or
// during a later round ends the loop -- no further search, no further round
// -- and the one usage row is a client disconnect with what was used.
func TestNativeHostedClientCancel(t *testing.T) {
	post := func(e *hostedEnv, ctx context.Context) {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(nativeResponses(true))).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+hostedSecret)
		e.srv.ServeHTTP(httptest.NewRecorder(), req)
	}
	t.Run("mid search", func(t *testing.T) {
		prov := &nativeHostedProxy{script: scriptedUpstream(responsesUpstream,
			upRound{calls: []inference.ToolCall{searchCall("c1", "a"), searchCall("c2", "b"), searchCall("c3", "c")}, in: 4, out: 2})}
		e := nativeHostedEnv(t, prov, nil, searchHits...)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		e.searx.onQuery = cancel
		post(e, ctx)
		if e.searx.count() != 1 || len(e.calls.all()) != 1 || len(prov.requests()) != 1 {
			t.Fatalf("%d searches, %d records, %d rounds; want the first call only and no further round", e.searx.count(), len(e.calls.all()), len(prov.requests()))
		}
		if rows := e.recorder.All(); len(rows) != 1 || rows[0].ErrorCode != errCodeClientDisconnected || rows[0].InputTokens != 4 {
			t.Fatalf("usage rows %+v; want one client_disconnected row with round one's tokens", rows)
		}
	})
	t.Run("mid round", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		prov := &nativeHostedProxy{
			script: scriptedUpstream(responsesUpstream,
				upRound{calls: []inference.ToolCall{searchCall("c1", "a")}, in: 4, out: 2},
				upRound{text: "never finished", calls: []inference.ToolCall{searchCall("c2", "b")}, in: 6, out: 3}),
			reader: func(n int, sse string) io.Reader {
				if n != 1 {
					return strings.NewReader(sse)
				}
				return &cancellingReader{part: strings.NewReader(sse[:strings.Index(sse, "event: response.completed")]), cancel: cancel}
			},
		}
		e := nativeHostedEnv(t, prov, nil, searchHits...)
		post(e, ctx)
		if e.searx.count() != 1 || len(prov.requests()) != 2 {
			t.Fatalf("%d searches, %d rounds; want round two's call never run", e.searx.count(), len(prov.requests()))
		}
		if rows := e.recorder.All(); len(rows) != 1 || rows[0].Status != "error" || rows[0].ErrorCode != errCodeClientDisconnected || rows[0].InputTokens != 4 {
			t.Fatalf("usage rows %+v; want one client_disconnected row with round one's tokens", rows)
		}
	})
}

// TestNativeHostedReselectsFirstRound: round one sent to an instance the agent
// refuses as gone is re-selected like any passthrough, the search set up
// afresh for the instance it lands on, and every later round stays on that
// instance; the client gets one stream and the one usage row is the served
// instance's, with both rounds' tokens.
func TestNativeHostedReselectsFirstRound(t *testing.T) {
	agent := newInstanceAgentRouter(t)
	srv := newInstanceRouterServer(t, agent, true)
	publishChatInstances(srv, 2)
	gone := routing.InstanceAddress(liveInstChatUp, 2)
	agent.setRefusal(gone, http.StatusConflict, "runtime.instance_no_capacity")
	var mu sync.Mutex
	rounds := 0
	script := scriptedUpstream(responsesUpstream,
		upRound{text: "Searching.", calls: []inference.ToolCall{searchCall("c1", "go news")}, in: 4, out: 2},
		upRound{text: "Done.", in: 5, out: 1})
	agent.responsesStream = func(_ string, body []byte) string {
		mu.Lock()
		n := rounds
		rounds++
		mu.Unlock()
		return script(n, body)
	}
	e := newHostedEnvOn(t, srv, nil, nil, searchHits...)
	out := e.post(t, hostedSecret, `{"model":"chat-inst","stream":true,"tools":[{"type":"web_search"}],"input":"find x"}`).Body.String()
	if served := agent.servedModels(); !slices.Equal(served, []string{gone, liveInstChatUp, liveInstChatUp}) {
		t.Fatalf("addresses served = %v; want the gone instance once, then both rounds on instance 0", served)
	}
	events := responsesSSEEvents(t, out)
	count := map[string]int{}
	for _, ev := range events {
		count[ev.Type]++
	}
	if count["response.created"] != 1 || count["response.completed"] != 1 || events[len(events)-1].Type != "response.completed" || strings.Contains(out, "runtime.") {
		t.Fatalf("events %v; want one created and a final completed, never the agent's refusal", count)
	}
	if e.searx.count() != 1 {
		t.Fatalf("searches %d; want 1", e.searx.count())
	}
	rows := srv.Usage.All()
	if len(rows) != 1 || rows[0].Status != "success" || rows[0].RouteID != liveInstChatMap || rows[0].InputTokens != 9 {
		t.Fatalf("usage rows %+v; want one success row for %s with both rounds' tokens", rows, liveInstChatMap)
	}
}
