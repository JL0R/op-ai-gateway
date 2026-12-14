// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// TestCopilotCLIRequestShapes replays the request bodies the GitHub Copilot CLI
// (1.0.125) sends on its second turn, the one carrying the tool definitions
// and a tool result, through the gateway's own path for each wire. Each goes to
// a streaming upstream on the matching native wire. The gateway must answer
// 200 with an event stream, and the tool definitions and the tool result must
// reach the upstream unchanged in substance.
func TestCopilotCLIRequestShapes(t *testing.T) {
	cases := []struct {
		name, fixture, path, upstreamPath, sse string
		extraHeaders                           map[string]string
		// relayedVerbatim: the native passthrough relays the upstream stream as is;
		// the chat completions path re-frames it, so it is checked by content.
		relayedVerbatim bool
		isToolResult    func(any) bool
		toolResult      func(t *testing.T, body map[string]any) any
	}{
		{
			name: "messages", fixture: "messages_request.json", path: "/v1/messages", upstreamPath: "/v1/messages",
			sse:          "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"agent-model\",\"content\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":1}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			extraHeaders: map[string]string{"anthropic-version": "2023-06-01"}, relayedVerbatim: true,
			isToolResult: func(v any) bool {
				blocks, _ := v.([]any)
				for _, b := range blocks {
					if m, _ := b.(map[string]any); m["type"] == "tool_result" {
						return true
					}
				}
				return false
			},
			toolResult: func(t *testing.T, body map[string]any) any {
				msgs := body["messages"].([]any)
				last := msgs[len(msgs)-1].(map[string]any)
				return last["content"]
			},
		},
		{
			name: "responses", fixture: "responses_request.json", path: "/v1/responses", upstreamPath: "/v1/responses",
			relayedVerbatim: true,
			isToolResult:    func(v any) bool { m, _ := v.(map[string]any); return m["type"] == "function_call_output" },
			sse:             "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"usage\":{\"input_tokens\":3,\"output_tokens\":1,\"total_tokens\":4}}}\n\n",
			toolResult: func(t *testing.T, body map[string]any) any {
				in := body["input"].([]any)
				return in[len(in)-1]
			},
		},
		{
			name: "chat_completions", fixture: "chat_completions_request.json", path: "/v1/chat/completions", upstreamPath: "/v1/chat/completions",
			isToolResult: func(v any) bool { m, _ := v.(map[string]any); return m["role"] == "tool" },
			sse:          "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1,\"total_tokens\":4}}\n\ndata: [DONE]\n\n",
			toolResult: func(t *testing.T, body map[string]any) any {
				msgs := body["messages"].([]any)
				return msgs[len(msgs)-1]
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", "copilot_cli", tc.fixture))
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}
			var sent map[string]any
			if err := json.Unmarshal(raw, &sent); err != nil {
				t.Fatalf("fixture JSON: %v", err)
			}
			if sent["stream"] != true {
				t.Fatalf("fixture stream = %v, want true", sent["stream"])
			}
			sent["model"] = "agent-model"
			body, err := json.Marshal(sent)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}

			var mu sync.Mutex
			var gotPath string
			var gotBody []byte
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				mu.Lock()
				gotPath, gotBody = r.URL.Path, b
				mu.Unlock()
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.sse)
			}))
			t.Cleanup(up.Close)
			srv := newAgentStreamTestServer(t, up.URL)

			req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer dev-secret")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("x-initiator", "agent")
			req.Header.Set("x-interaction-type", "conversation-user")
			req.Header.Set("User-Agent", "copilot-agent-runtime/1.0.125")
			for k, v := range tc.extraHeaders {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %.300s", rec.Code, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
				t.Fatalf("Content-Type = %q, want an event stream", ct)
			}
			if tc.relayedVerbatim && rec.Body.String() != tc.sse {
				t.Fatalf("client stream = %q, want the upstream stream %q", rec.Body.String(), tc.sse)
			}
			if !tc.relayedVerbatim && (!strings.Contains(rec.Body.String(), `"content":"ok"`) || !strings.HasSuffix(rec.Body.String(), "data: [DONE]\n\n")) {
				t.Fatalf("client stream = %q, want the upstream's content chunk and [DONE]", rec.Body.String())
			}

			mu.Lock()
			defer mu.Unlock()
			if gotPath != tc.upstreamPath {
				t.Fatalf("upstream path = %q, want %q", gotPath, tc.upstreamPath)
			}
			var recv map[string]any
			if err := json.Unmarshal(gotBody, &recv); err != nil {
				t.Fatalf("upstream body is not JSON: %v (%.200s)", err, gotBody)
			}
			if tools, ok := sent["tools"].([]any); !ok || len(tools) == 0 {
				t.Fatalf("fixture tools = %v, want a non-empty list", sent["tools"])
			}
			if !reflect.DeepEqual(recv["tools"], sent["tools"]) {
				t.Fatalf("tool definitions changed on the way to the upstream:\n got %.400v\nwant %.400v", recv["tools"], sent["tools"])
			}
			if !tc.isToolResult(tc.toolResult(t, sent)) {
				t.Fatalf("fixture tool result has the wrong shape: %v", tc.toolResult(t, sent))
			}
			if got, want := tc.toolResult(t, recv), tc.toolResult(t, sent); !reflect.DeepEqual(got, want) {
				t.Fatalf("tool result changed on the way to the upstream:\n got %v\nwant %v", got, want)
			}
		})
	}
}
