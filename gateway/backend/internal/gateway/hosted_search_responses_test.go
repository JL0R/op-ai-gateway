// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/mcpgw/websearch"
	"op-ai-gateway/internal/provider"
	"strings"
	"testing"
)

// searchThenAnswer: round 1 says a word, searches and opens a page (refused by
// the instance's filter, so nothing is fetched); round 2 answers citing a hit.
func searchThenAnswer() *hostedStub {
	return &hostedStub{script: scripted(
		provider.Response{Reasoning: "plan", Text: "Let me search.", ToolCalls: []inference.ToolCall{
			searchCall("c1", "go news"),
			{ID: "c2", Name: hostedToolOpenPage, Arguments: `{"url":"https://blocked.test/p"}`},
		}, Usage: usageOf(2)},
		provider.Response{Reasoning: "write", Text: "See https://a.com/1 for details.", Usage: usageOf(3)},
	)}
}

var searchHits = []websearch.Hit{{URL: "https://a.com/1", Title: "A one", Snippet: "SNIPPET-A1"}}

func TestResponsesStreamWebSearchItems(t *testing.T) {
	e := newHostedEnv(t, searchThenAnswer(), map[string]any{"domains": []string{"blocked.test"}}, searchHits...)
	rec := e.post(t, hostedSecret, simpleBody(true))
	body := rec.Body.String()
	if strings.Contains(body, "SNIPPET-A1") {
		t.Fatal("search results reached the client")
	}
	events := responsesSSEEvents(t, body)

	count := map[string]int{}
	lastIdx := -1
	byItem := map[string][]string{}
	var actions []map[string]any
	for _, ev := range events {
		count[ev.Type]++
		if ev.Type == eventResponseOutputItemAdded {
			idx := int(ev.Data["output_index"].(float64))
			if idx <= lastIdx {
				t.Fatalf("output_index %d after %d; want strictly increasing", idx, lastIdx)
			}
			lastIdx = idx
		}
		item, _ := ev.Data["item"].(map[string]any)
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
	if count["response.created"] != 1 || count["response.completed"] != 1 {
		t.Fatalf("created %d, completed %d; want one each", count["response.created"], count["response.completed"])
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

	// The final text streamed, with a url_citation for the cited hit.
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
	if !strings.Contains(deltas.String(), "See https://a.com/1 for details.") {
		t.Fatalf("streamed text %q; want the final answer", deltas.String())
	}
	if citation == nil || citation["type"] != "url_citation" || citation["url"] != "https://a.com/1" || citation["title"] != "A one" ||
		int(citation["start_index"].(float64)) != 4 || int(citation["end_index"].(float64)) != 19 {
		t.Fatalf("citation %v; want url_citation for https://a.com/1 at 4..19", citation)
	}

	// response.completed lists every item: round 1's, the searches, round 2's.
	resp := events[len(events)-1].Data["response"].(map[string]any)
	var types []string
	for _, it := range resp["output"].([]any) {
		types = append(types, it.(map[string]any)["type"].(string))
	}
	if strings.Join(types, ",") != "reasoning,message,web_search_call,web_search_call,reasoning,message" {
		t.Fatalf("completed output types %v", types)
	}
}

func TestResponsesNonStreamingContainsItems(t *testing.T) {
	e := newHostedEnv(t, searchThenAnswer(), map[string]any{"domains": []string{"blocked.test"}}, searchHits...)
	rec := e.post(t, hostedSecret, simpleBody(false))
	if strings.Contains(rec.Body.String(), "SNIPPET-A1") {
		t.Fatal("search results reached the client")
	}
	var body struct {
		Output []map[string]any `json:"output"`
		Usage  struct {
			InputTokens int `json:"input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, it := range body.Output {
		types = append(types, it["type"].(string))
	}
	// The web_search_call items come before the final message.
	if strings.Join(types, ",") != "reasoning,message,web_search_call,web_search_call,reasoning,message" {
		t.Fatalf("output types %v", types)
	}
	if a := body.Output[2]["action"].(map[string]any); a["type"] != "search" || a["query"] != "go news" || body.Output[2]["status"] != "completed" {
		t.Fatalf("first web_search_call %v", body.Output[2])
	}
	if r := body.Output[0]["content"].([]any)[0].(map[string]any); r["text"] != "plan" {
		t.Fatalf("searching round's reasoning %v; want it kept", body.Output[0])
	}
	final := body.Output[5]["content"].([]any)[0].(map[string]any)
	anns := final["annotations"].([]any)
	if len(anns) != 1 || anns[0].(map[string]any)["url"] != "https://a.com/1" {
		t.Fatalf("final message %v; want a url_citation for the cited hit", final)
	}
	if body.Usage.InputTokens != 5 {
		t.Fatalf("usage input %d; want both rounds summed (5)", body.Usage.InputTokens)
	}
}

func TestCodexHistoryNoteWhenActive(t *testing.T) {
	e := newHostedEnv(t, &hostedStub{script: goldenScript}, nil)
	body := strings.Replace(hostedGoldenBody, "%s", "false", 1)

	e.post(t, hostedSecret, body)
	first := e.stub.requests()[0]
	if got := roleTexts(first.Messages); strings.Join(got, "|") != "system: be brief|user: find x|assistant: searched for: x|assistant: x is y|user: and z?" {
		t.Fatalf("active: messages %v; want the earlier search as a note", got)
	}

	// Setting off: dropped, as before.
	e.stub.reset()
	e.post(t, plainSecret, body)
	if got := roleTexts(e.stub.requests()[0].Messages); strings.Join(got, "|") != "system: be brief|user: find x|assistant: x is y|user: and z?" {
		t.Fatalf("off: messages %v; want the web_search_call dropped", got)
	}
}

func roleTexts(msgs []inference.Message) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, string(m.Role)+": "+m.Text())
	}
	return out
}

func TestHostedAnnotations(t *testing.T) {
	hits := []websearch.Hit{{URL: "https://b.com/", Title: "B"}, {URL: "https://a.com/x", Title: "A"}, {URL: "https://a.com/x", Title: "dup"}, {URL: "https://none.com", Title: "N"}}
	got := hostedAnnotations(hits, "Über https://a.com/x und https://b.com.")
	if len(got) != 2 {
		t.Fatalf("annotations %v; want 2", got)
	}
	a, b := got[0].(map[string]any), got[1].(map[string]any)
	if a["url"] != "https://a.com/x" || a["start_index"] != 5 || a["end_index"] != 20 || b["url"] != "https://b.com/" || b["start_index"] != 25 || b["end_index"] != 38 {
		t.Fatalf("annotations %v; want a.com at 5..20 then b.com (slash trimmed) at 25..38", got)
	}
	if got := hostedAnnotations(hits, "nothing"); got == nil || len(got) != 0 {
		t.Fatalf("no citations = %#v; want an empty slice", got)
	}
}
