// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package compat

import (
	"op-ai-gateway/internal/inference"
	"reflect"
	"testing"
)

func TestResponsesHostedWebSearch(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want HostedWebSearch
	}{
		{"no tools", `{"model":"m","input":"hi"}`, HostedWebSearch{}},
		{"function tools only", `{"tools":[{"type":"function","name":"shell"}]}`, HostedWebSearch{}},
		{"web_search", `{"tools":[{"type":"function","name":"shell"},{"type":"web_search","external_web_access":true}]}`, HostedWebSearch{Present: true}},
		{"web_search_preview", `{"tools":[{"type":"web_search_preview"}]}`, HostedWebSearch{Present: true}},
		{"allowed domains", `{"tools":[{"type":"web_search","filters":{"allowed_domains":["a.com"," b.org "]}}]}`, HostedWebSearch{Present: true, AllowedDomains: []string{"a.com", "b.org"}}},
		{"null filters", `{"tools":[{"type":"web_search","filters":null}]}`, HostedWebSearch{Present: true}},
		{"odd tool entries", `{"tools":[1,"x",{"type":7},{"type":"web_search"}]}`, HostedWebSearch{Present: true}},
		{"tools not an array", `{"tools":{"type":"web_search"}}`, HostedWebSearch{}},
		{"malformed body", `{"tools":[`, HostedWebSearch{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResponsesHostedWebSearch([]byte(tc.raw)); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ResponsesHostedWebSearch = %+v; want %+v", got, tc.want)
			}
		})
	}
}

func TestParseOpenAIResponsesHosted(t *testing.T) {
	raw := []byte(`{"model":"m","instructions":"sys","tools":[{"type":"function","name":"shell"},{"type":"web_search","filters":{"allowed_domains":["a.com"]}}],"input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"find x"}]},
		{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"x"}},
		{"type":"web_search_call","id":"ws_2","status":"completed","action":{"type":"open_page","url":"https://a.com/p"}},
		{"type":"web_search_call","id":"ws_3","status":"completed"},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"x is y"}]}
	]}`)

	plain, err := ParseOpenAIResponses(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := roles(plain.Messages); !reflect.DeepEqual(got, []string{"system: sys", "user: find x", "assistant: x is y"}) {
		t.Fatalf("plain parse = %v; want the web_search_call items dropped", got)
	}

	hosted, err := ParseOpenAIResponsesHosted(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(hosted.Request, plain) {
		t.Fatalf("hosted parse request %+v differs from the plain parse %+v", hosted.Request, plain)
	}
	if !reflect.DeepEqual(hosted.Search, HostedWebSearch{Present: true, AllowedDomains: []string{"a.com"}}) {
		t.Fatalf("hosted search = %+v", hosted.Search)
	}
	want := []string{"system: sys", "user: find x", "assistant: searched for: x", "assistant: opened page: https://a.com/p", "assistant: x is y"}
	if got := roles(hosted.NotedMessages); !reflect.DeepEqual(got, want) {
		t.Fatalf("noted messages = %v; want %v", got, want)
	}

	// No hosted tool: no notes; an odd filters value never fails the parse.
	for _, body := range []string{
		`{"model":"m","input":[{"type":"web_search_call","action":{"query":"x"}},{"type":"message","role":"user","content":"hi"}]}`,
		`{"model":"m","tools":[{"type":"function","name":"f","filters":7}],"input":"hi"}`,
	} {
		h, err := ParseOpenAIResponsesHosted([]byte(body))
		if err != nil || h.Search.Present || h.NotedMessages != nil {
			t.Fatalf("%s: %+v, %v; want no hosted tool and no notes", body, h, err)
		}
		if _, err := ParseOpenAIResponses([]byte(body)); err != nil {
			t.Fatalf("%s: plain parse failed: %v", body, err)
		}
	}
	if _, err := ParseOpenAIResponsesHosted([]byte(`{"model":"m"}`)); err == nil {
		t.Fatal("a body without input parsed; want the plain parse's error")
	}
}

func roles(msgs []inference.Message) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, string(m.Role)+": "+m.Text())
	}
	return out
}
