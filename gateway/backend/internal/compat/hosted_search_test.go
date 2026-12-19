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

func TestParseOpenAIResponsesSearchNotes(t *testing.T) {
	raw := []byte(`{"model":"m","input":[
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
	if got := roles(plain.Messages); !reflect.DeepEqual(got, []string{"user: find x", "assistant: x is y"}) {
		t.Fatalf("without notes = %v; want the web_search_call items dropped", got)
	}

	noted, err := ParseOpenAIResponsesWith(raw, ResponsesParseOptions{WebSearchNotes: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"user: find x", "assistant: searched for: x", "assistant: opened page: https://a.com/p", "assistant: x is y"}
	if got := roles(noted.Messages); !reflect.DeepEqual(got, want) {
		t.Fatalf("with notes = %v; want %v", got, want)
	}
	// Everything but the messages is the same parse.
	noted.Messages, plain.Messages = nil, nil
	if !reflect.DeepEqual(noted, plain) {
		t.Fatalf("with notes the rest of the request differs: %+v vs %+v", noted, plain)
	}
}

func roles(msgs []inference.Message) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, string(m.Role)+": "+m.Text())
	}
	return out
}
