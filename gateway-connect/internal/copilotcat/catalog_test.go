// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package copilotcat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway-connect/internal/gatewayapi"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"
)

const testToken = "tok-123"

// gateway serves rows on /v1/models (whatever the query, like an older
// gateway that ignores ?flavors=all) and records the request URIs and auth
// headers it saw.
type gateway struct {
	mu    sync.Mutex
	rows  []map[string]any
	uris  []string
	auths []string
	url   string
}

func newGateway(t *testing.T, rows []map[string]any) *gateway {
	t.Helper()
	g := &gateway{rows: rows}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.uris = append(g.uris, r.URL.RequestURI())
		g.auths = append(g.auths, r.Header.Get("Authorization"))
		rows := g.rows
		g.mu.Unlock()
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": rows})
	}))
	t.Cleanup(srv.Close)
	g.url = srv.URL
	return g
}

func (g *gateway) seen() (uris, auths []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.uris), slices.Clone(g.auths)
}

func fetch(t *testing.T, g *gateway) ([]Model, []string) {
	t.Helper()
	models, warnings, err := Fetch(context.Background(), gatewayapi.New(testToken, gatewayapi.Bearer, 5*time.Second), g.url)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	return models, warnings
}

func TestFetchKeepsChatRowsAndPicksWire(t *testing.T) {
	t.Run("current gateway", func(t *testing.T) {
		g := newGateway(t, []map[string]any{
			{
				"id": "claude-x", "object": "model", "kind": "chat",
				"capabilities":   map[string]any{"vision": true, "reasoning": true, "trained_for_tool_use": true},
				"context_length": 200000, "api": []string{"messages", "chat_completions"}, "native_api": "messages",
				"reasoning": map[string]any{"levels": []string{"low", "medium", "high"}, "default": "medium"},
			},
			// No native_api (native wire not accepted): chat_completions when
			// api offers it. The reasoning flag without levels gives no levels.
			{
				"id": "gpt-x", "kind": "chat", "capabilities": map[string]any{"vision": false, "reasoning": true},
				"api": []string{"responses", "chat_completions"},
			},
			// Reasoning levels without the capability flag still count.
			{
				"id": "gh/qwen", "kind": "chat", "api": []string{"chat_completions"}, "native_api": "chat_completions",
				"reasoning": map[string]any{"levels": []string{"low", "high"}, "default": "low"},
			},
			{
				"id": "odd", "kind": "chat", "api": []string{"chat_completions"},
				"reasoning": map[string]any{"levels": []string{"low"}, "default": "high"},
			},
			{"id": "embed", "kind": "embedding", "api": []string{"chat_completions"}, "native_api": "chat_completions"},
			{"id": "voice", "kind": "speech", "api": []string{"chat_completions"}},
			{
				"id": "claude-sonnet-alias", "kind": "chat", "original_model_id": "claude-x",
				"display_name": "claude-x", "api": []string{"messages"}, "native_api": "messages",
			},
		})
		models, warnings := fetch(t, g)
		want := []Model{
			{
				ID: "claude-x", Name: "claude-x", Wire: WireMessages, ContextLength: 200000, Vision: true,
				Reasoning: true, ReasoningLevels: []string{"low", "medium", "high"}, ReasoningDefault: "medium",
			},
			{ID: "gpt-x", Name: "gpt-x", Wire: WireChatCompletions, Reasoning: true},
			{
				ID: "gh/qwen", Name: "gh/qwen", Wire: WireChatCompletions, Reasoning: true,
				ReasoningLevels: []string{"low", "high"}, ReasoningDefault: "low",
			},
			// A default outside the levels is no default.
			{ID: "odd", Name: "odd", Wire: WireChatCompletions, Reasoning: true, ReasoningLevels: []string{"low"}},
		}
		if !reflect.DeepEqual(models, want) {
			t.Fatalf("models = %+v, want %+v", models, want)
		}
		if len(warnings) != 0 {
			t.Fatalf("warnings = %q, want none", warnings)
		}
		uris, auths := g.seen()
		if !reflect.DeepEqual(uris, []string{"/v1/models?flavors=all"}) {
			t.Fatalf("requests = %q", uris)
		}
		if auths[0] != "Bearer "+testToken {
			t.Fatalf("Authorization = %q", auths[0])
		}
	})

	t.Run("gateway without protocol data", func(t *testing.T) {
		// An older gateway ignores ?flavors=all and lists its default rows
		// without kind, api or native_api.
		g := newGateway(t, []map[string]any{
			{"id": "local-a", "object": "model", "context_length": 32768},
			{"id": "local-b", "object": "model", "capabilities": map[string]any{"vision": true}},
			{"id": "alias", "object": "model", "original_model_id": "local-a"},
		})
		models, warnings := fetch(t, g)
		want := []Model{
			{ID: "local-a", Name: "local-a", Wire: WireChatCompletions, ContextLength: 32768},
			{ID: "local-b", Name: "local-b", Wire: WireChatCompletions, Vision: true},
		}
		if !reflect.DeepEqual(models, want) {
			t.Fatalf("models = %+v, want %+v", models, want)
		}
		if !reflect.DeepEqual(warnings, []string{msgNoWire}) {
			t.Fatalf("warnings = %q, want exactly one %q", warnings, msgNoWire)
		}
	})

	t.Run("unknown wires and duplicates", func(t *testing.T) {
		g := newGateway(t, []map[string]any{
			// An unknown native wire falls through to the first known api entry.
			{"id": "m1", "kind": "chat", "api": []string{"future", "responses"}, "native_api": "future"},
			{"id": "m1", "kind": "chat", "api": []string{"messages"}},
			{"id": "", "kind": "chat", "api": []string{"messages"}},
			{"kind": "chat", "api": []string{"messages"}},
		})
		models, warnings := fetch(t, g)
		want := []Model{{ID: "m1", Name: "m1", Wire: WireResponses}}
		if !reflect.DeepEqual(models, want) || len(warnings) != 0 {
			t.Fatalf("models = %+v, warnings = %q", models, warnings)
		}
	})

	t.Run("no native wire", func(t *testing.T) {
		g := newGateway(t, []map[string]any{
			// Both flavors, no native wire: the gateway translates, so
			// chat_completions even though messages is listed first.
			{"id": "both", "kind": "chat", "api": []string{"messages", "chat_completions"}},
			// Anthropic-only: the only known wire.
			{"id": "anthropic-only", "kind": "chat", "api": []string{"messages"}},
			// An unknown native wire with chat_completions on offer.
			{"id": "future", "kind": "chat", "api": []string{"responses", "chat_completions"}, "native_api": "future"},
		})
		models, warnings := fetch(t, g)
		want := []Model{
			{ID: "both", Name: "both", Wire: WireChatCompletions},
			{ID: "anthropic-only", Name: "anthropic-only", Wire: WireMessages},
			{ID: "future", Name: "future", Wire: WireChatCompletions},
		}
		if !reflect.DeepEqual(models, want) || len(warnings) != 0 {
			t.Fatalf("models = %+v, warnings = %q", models, warnings)
		}
	})
}

func TestFetchReportsGatewayErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	_, _, err := Fetch(context.Background(), gatewayapi.New(testToken, gatewayapi.Bearer, 5*time.Second), srv.URL)
	if err != gatewayapi.ErrUnauthorized {
		t.Fatalf("err = %v, want ErrUnauthorized", err)
	}
}
