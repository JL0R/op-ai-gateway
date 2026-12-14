// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"reflect"
	"testing"
)

// The wire, kind and full-listing additions of /v1/models that the Copilot
// clients (gateway-connect targets, the VS Code extension) read.

func listingItemJSON(t *testing.T, m portal.ModelDTO) map[string]json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(openAIModelItem(m))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestModelsListingAddsWireAndKind(t *testing.T) {
	both := []string{routing.APIFlavorOpenAI, routing.APIFlavorAnthropic}
	cases := []struct {
		name      string
		m         portal.ModelDTO
		native    string // "" = key absent
		api       []string
		kind      string
		reasoning string
	}{
		{"anthropic native", portal.ModelDTO{ID: "a", Flavors: both, NativeAPI: portal.WireMessages}, "messages", []string{"messages", "chat_completions"}, "chat", "false"},
		{"responses native", portal.ModelDTO{ID: "r", Flavors: []string{routing.APIFlavorOpenAI}, NativeAPI: portal.WireResponses}, "responses", []string{"responses", "chat_completions"}, "chat", "false"},
		{"native wire not accepted", portal.ModelDTO{ID: "v", Flavors: []string{routing.APIFlavorAnthropic}, NativeAPI: portal.WireChatCompletions}, "", []string{"messages"}, "chat", "false"},
		{"responses native, no openai flavor", portal.ModelDTO{ID: "q", Flavors: []string{routing.APIFlavorAnthropic}, NativeAPI: portal.WireResponses}, "", []string{"messages"}, "chat", "false"},
		{"no native wire", portal.ModelDTO{ID: "n", Flavors: []string{routing.APIFlavorOpenAI}}, "", []string{"chat_completions"}, "chat", "false"},
		{"embedding", portal.ModelDTO{ID: "e", Flavors: []string{routing.APIFlavorOpenAI}, Embedding: true, NativeAPI: portal.WireChatCompletions}, "chat_completions", []string{"chat_completions"}, "embedding", "false"},
		{"reasoning", portal.ModelDTO{ID: "x", Flavors: []string{routing.APIFlavorAnthropic}, NativeAPI: portal.WireMessages, Reasoning: &portal.ModelReasoningDTO{Levels: []string{"low", "high"}}}, "messages", []string{"messages"}, "chat", "true"},
		// A reasoning object without levels gets no reasoning key either
		// (addReasoningMetadata), so the flag stays false.
		{"reasoning without levels", portal.ModelDTO{ID: "y", Flavors: []string{routing.APIFlavorAnthropic}, NativeAPI: portal.WireMessages, Reasoning: &portal.ModelReasoningDTO{}}, "messages", []string{"messages"}, "chat", "false"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			item := listingItemJSON(t, c.m)
			raw, has := item["native_api"]
			if c.native == "" && has {
				t.Fatalf("native_api present: %s", raw)
			}
			if c.native != "" && string(raw) != `"`+c.native+`"` {
				t.Fatalf("native_api = %s, want %q", raw, c.native)
			}
			var api []string
			if err := json.Unmarshal(item["api"], &api); err != nil || !reflect.DeepEqual(api, c.api) {
				t.Fatalf("api = %s, want %v", item["api"], c.api)
			}
			if string(item["kind"]) != `"`+c.kind+`"` {
				t.Fatalf("kind = %s, want %s", item["kind"], c.kind)
			}
			var caps map[string]json.RawMessage
			_ = json.Unmarshal(item["capabilities"], &caps)
			if string(caps["reasoning"]) != c.reasoning {
				t.Fatalf("capabilities.reasoning = %s, want %s", caps["reasoning"], c.reasoning)
			}
		})
	}
}

func TestModelKind(t *testing.T) {
	cases := map[string]portal.ModelDTO{
		"embedding":     {Embedding: true},
		"rerank":        {Rerank: true},
		"transcription": {Transcription: true},
		"speech":        {Speech: true},
		"image":         {Image: true},
		"decision":      {Decision: true},
		"completion":    {CompletionOnly: true, FIM: true},
		"chat":          {},
	}
	for want, m := range cases {
		if got := modelKind(m); got != want {
			t.Errorf("modelKind(%s) = %q", want, got)
		}
	}
}

// The exact default id list is pinned in claude_alias_listing_test.go; this
// checks the default keeps anthropic-only rows out and alias rows in.
func TestModelsListingDefaultRowSetUnchanged(t *testing.T) {
	srv := newClaudeAliasListingServer(t)
	byID := openAIModelEntryByID(t, openAIModelEntries(t, srv, claudeListingAliasSecret, "/v1/models"))
	if _, ok := byID["claude-only"]; ok {
		t.Fatal("anthropic-only row must not be in the default listing")
	}
	if _, ok := byID["chat-both"]; !ok {
		t.Fatal("chat-both missing")
	}
	aliasEntryFor(t, byID, "chat-both")
}

func TestModelsListingAllFlavors(t *testing.T) {
	srv := newClaudeAliasListingServer(t)
	for _, path := range []string{"/v1/models?flavors=all", "/openai/v1/models?flavors=all"} {
		byID := openAIModelEntryByID(t, openAIModelEntries(t, srv, claudeListingAliasSecret, path))
		entry, ok := byID["claude-only"]
		if !ok {
			t.Fatalf("%s: anthropic-only row missing", path)
		}
		if string(entry["api"]) != `["messages"]` {
			t.Fatalf("%s: api = %s", path, entry["api"])
		}
		for id, e := range byID {
			if _, isAlias := e["original_model_id"]; isAlias {
				t.Fatalf("%s: alias row %q must be excluded", path, id)
			}
		}
		if _, ok := byID["chat-both"]; !ok {
			t.Fatalf("%s: chat-both missing", path)
		}
		if _, ok := byID["images-only"]; ok {
			t.Fatalf("%s: images-only has neither chat flavor", path)
		}
	}
	def := openAIModelEntries(t, srv, claudeListingAliasSecret, "/v1/models")
	unk := openAIModelEntries(t, srv, claudeListingAliasSecret, "/v1/models?flavors=x")
	if !reflect.DeepEqual(def, unk) {
		t.Fatalf("?flavors=x differs from the default listing")
	}
}
