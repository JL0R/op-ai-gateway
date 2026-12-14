// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
	"time"
)

func TestOllamaClientCompletesNonStreamingChat(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" {
			t.Fatalf("path = %s, want /api/chat", r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("Decode returned %v", err)
		}
		if body["stream"] != false {
			t.Fatalf("stream = %#v, want false", body["stream"])
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message":           map[string]any{"role": "assistant", "content": "ollama answer"},
			"prompt_eval_count": 3,
			"eval_count":        4,
		})
	}))
	defer upstream.Close()
	client := NewOllamaClient(http.DefaultClient)

	resp, err := client.Complete(context.Background(), routing.Target{Endpoint: upstream.URL, ProviderModel: "qwen2.5-coder", Timeout: 5 * time.Second}, inference.Request{Messages: []inference.Message{{Role: inference.RoleUser, Content: []inference.ContentPart{{Type: inference.ContentText, Text: "hello"}}}}})
	if err != nil {
		t.Fatalf("Complete returned %v", err)
	}
	if resp.Text != "ollama answer" {
		t.Fatalf("Text = %q, want ollama answer", resp.Text)
	}
	if resp.Usage.InputTokens != 3 || resp.Usage.OutputTokens != 4 || resp.Usage.TotalTokens != 7 {
		t.Fatalf("Usage = %#v", resp.Usage)
	}
}

func TestOllamaClientCompletesNonStreamingChatWithSpeedMetrics(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message":              map[string]any{"role": "assistant", "content": "ollama answer"},
			"prompt_eval_count":    10,
			"prompt_eval_duration": 500000000,
			"eval_count":           20,
			"eval_duration":        1000000000,
		})
	}))
	defer upstream.Close()
	client := NewOllamaClient(http.DefaultClient)

	resp, err := client.Complete(context.Background(), routing.Target{Endpoint: upstream.URL, ProviderModel: "qwen2.5-coder", Timeout: 5 * time.Second}, inference.Request{Messages: []inference.Message{{Role: inference.RoleUser, Content: []inference.ContentPart{{Type: inference.ContentText, Text: "hello"}}}}})
	if err != nil {
		t.Fatalf("Complete returned %v", err)
	}
	if diff := resp.Usage.PromptPerSecond - 20; diff > 0.001 || diff < -0.001 {
		t.Fatalf("Usage.PromptPerSecond = %v, want ~20", resp.Usage.PromptPerSecond)
	}
	if diff := resp.Usage.TokensPerSecond - 20; diff > 0.001 || diff < -0.001 {
		t.Fatalf("Usage.TokensPerSecond = %v, want ~20", resp.Usage.TokensPerSecond)
	}
}

func TestOllamaClientListModels(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Fatalf("method = %s, want GET", r.Method)
		}
		if r.URL.Path != "/api/tags" {
			t.Fatalf("path = %s, want /api/tags", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"models": []map[string]any{{"name": "n1"}},
		})
	}))
	defer upstream.Close()
	client := NewOllamaClient(http.DefaultClient)

	models, err := client.ListModels(context.Background(), routing.Target{Endpoint: upstream.URL, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("ListModels returned %v", err)
	}
	if len(models) != 1 || models[0] != "n1" {
		t.Fatalf("models = %#v, want [n1]", models)
	}
}

// TestOllamaClientListModelsRejectsTrailingData pins that /api/tags discovery
// fails closed on bytes after the first JSON value: `{"models":[]}` followed by
// a proxy's error page must be an error, not an empty listing that reconcile
// would read as "serves nothing" and use to disable every mapping.
func TestOllamaClientListModelsRejectsTrailingData(t *testing.T) {
	for name, body := range map[string]string{
		"empty models then html page":  `{"models":[]}<html><body>502 Bad Gateway</body></html>`,
		"empty models then json value": `{"models":[]}{"models":[{"name":"n1"}]}`,
		"real models then garbage":     `{"models":[{"name":"n1"}]}garbage`,
	} {
		t.Run(name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer upstream.Close()

			_, err := NewOllamaClient(http.DefaultClient).ListModels(context.Background(), routing.Target{Endpoint: upstream.URL, Timeout: 5 * time.Second})
			if !errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("ListModels error = %v, want ErrInvalidResponse", err)
			}
		})
	}
}

func TestOllamaClientListModelsReturnsUnavailableForNon2xx(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer upstream.Close()
	client := NewOllamaClient(http.DefaultClient)

	_, err := client.ListModels(context.Background(), routing.Target{Endpoint: upstream.URL, Timeout: 5 * time.Second})

	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ListModels error = %v, want ErrUnavailable", err)
	}
}

func TestOllamaCompleteStreamParsesNDJSON(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" {
			t.Fatalf("path = %s, want /api/chat", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"message":{"content":"Hel"},"done":false}`+"\n")
		_, _ = io.WriteString(w, `{"message":{"content":"lo"},"done":false}`+"\n")
		_, _ = io.WriteString(w, `{"done":true,"prompt_eval_count":3,"eval_count":2}`+"\n")
	}))
	defer upstream.Close()
	client := NewOllamaClient(http.DefaultClient)

	var text string
	var completed *inference.StreamEvent
	err := client.CompleteStream(context.Background(),
		routing.Target{Endpoint: upstream.URL, ProviderModel: "qwen2.5-coder", Timeout: 5 * time.Second},
		inference.Request{Messages: []inference.Message{{Role: inference.RoleUser, Content: []inference.ContentPart{{Type: inference.ContentText, Text: "hello"}}}}},
		func(ev inference.StreamEvent) error {
			switch ev.Type {
			case inference.StreamEventTextDelta:
				text += ev.Text
			case inference.StreamEventCompleted:
				c := ev
				completed = &c
			}
			return nil
		})
	if err != nil {
		t.Fatalf("CompleteStream returned %v", err)
	}
	if text != "Hello" {
		t.Fatalf("text = %q, want Hello", text)
	}
	if completed == nil {
		t.Fatal("no StreamEventCompleted emitted")
	}
	if completed.Usage == nil {
		t.Fatal("completed event missing usage")
	}
	if completed.Usage.InputTokens != 3 || completed.Usage.OutputTokens != 2 || completed.Usage.TotalTokens != 5 {
		t.Fatalf("Usage = %#v, want In 3 Out 2 Total 5", completed.Usage)
	}
}

func TestOllamaCompleteStreamParsesNDJSONWithSpeedMetrics(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"message":{"content":"Hello"},"done":false}`+"\n")
		_, _ = io.WriteString(w, `{"done":true,"prompt_eval_count":10,"prompt_eval_duration":500000000,"eval_count":20,"eval_duration":1000000000}`+"\n")
	}))
	defer upstream.Close()
	client := NewOllamaClient(http.DefaultClient)

	var completed *inference.StreamEvent
	err := client.CompleteStream(context.Background(),
		routing.Target{Endpoint: upstream.URL, ProviderModel: "qwen2.5-coder", Timeout: 5 * time.Second},
		inference.Request{Messages: []inference.Message{{Role: inference.RoleUser, Content: []inference.ContentPart{{Type: inference.ContentText, Text: "hello"}}}}},
		func(ev inference.StreamEvent) error {
			if ev.Type == inference.StreamEventCompleted {
				c := ev
				completed = &c
			}
			return nil
		})
	if err != nil {
		t.Fatalf("CompleteStream returned %v", err)
	}
	if completed == nil || completed.Usage == nil {
		t.Fatal("no usage in completed event")
	}
	if diff := completed.Usage.PromptPerSecond - 20; diff > 0.001 || diff < -0.001 {
		t.Fatalf("Usage.PromptPerSecond = %v, want ~20", completed.Usage.PromptPerSecond)
	}
	if diff := completed.Usage.TokensPerSecond - 20; diff > 0.001 || diff < -0.001 {
		t.Fatalf("Usage.TokensPerSecond = %v, want ~20", completed.Usage.TokensPerSecond)
	}
}

func TestOllamaCompleteStreamRequestBody(t *testing.T) {
	bodies := make(chan map[string]any, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("Decode returned %v", err)
		}
		bodies <- body
		_, _ = io.WriteString(w, `{"done":true}`+"\n")
	}))
	defer upstream.Close()
	client := NewOllamaClient(http.DefaultClient)

	temperature := 0.5
	err := client.CompleteStream(context.Background(),
		routing.Target{Endpoint: upstream.URL, ProviderModel: "qwen2.5-coder", Timeout: 5 * time.Second},
		inference.Request{
			Temperature: &temperature,
			MaxTokens:   64,
			Messages: []inference.Message{{Role: inference.RoleUser, Content: []inference.ContentPart{
				{Type: inference.ContentText, Text: "describe"},
				{Type: inference.ContentImage, ImageURL: "data:image/png;base64,AAAA"},
			}}},
		},
		func(ev inference.StreamEvent) error { return nil })
	if err != nil {
		t.Fatalf("CompleteStream returned %v", err)
	}
	body := <-bodies
	if body["stream"] != true {
		t.Fatalf("stream = %#v, want true", body["stream"])
	}
	messages, ok := body["messages"].([]any)
	if !ok || len(messages) != 1 {
		t.Fatalf("messages = %#v, want single message", body["messages"])
	}
	msg, ok := messages[0].(map[string]any)
	if !ok {
		t.Fatalf("message = %#v, want object", messages[0])
	}
	if msg["content"] != "describe" {
		t.Fatalf("content = %#v, want describe", msg["content"])
	}
	images, ok := msg["images"].([]any)
	if !ok || len(images) != 1 || images[0] != "AAAA" {
		t.Fatalf("images = %#v, want [AAAA]", msg["images"])
	}
	options, ok := body["options"].(map[string]any)
	if !ok {
		t.Fatalf("options = %#v, want object", body["options"])
	}
	if options["temperature"] != 0.5 {
		t.Fatalf("options.temperature = %#v, want 0.5", options["temperature"])
	}
	if options["num_predict"] != float64(64) {
		t.Fatalf("options.num_predict = %#v, want 64", options["num_predict"])
	}
}

func TestOllamaCompleteStreamSurfacesErrorFrame(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"error":"boom"}`+"\n")
	}))
	defer upstream.Close()
	client := NewOllamaClient(http.DefaultClient)

	err := client.CompleteStream(context.Background(),
		routing.Target{Endpoint: upstream.URL, Timeout: 5 * time.Second},
		inference.Request{Messages: []inference.Message{{Role: inference.RoleUser, Content: []inference.ContentPart{{Type: inference.ContentText, Text: "hello"}}}}},
		func(ev inference.StreamEvent) error { return nil })

	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("CompleteStream error = %v, want ErrUnavailable", err)
	}
}

func TestOllamaCompleteStreamNon2xx(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	c := NewOllamaClient(server.Client())
	req := inference.Request{Model: "m", Messages: []inference.Message{{Role: inference.RoleUser, Content: []inference.ContentPart{{Type: inference.ContentText, Text: "hi"}}}}}
	err := c.CompleteStream(context.Background(), routing.Target{Endpoint: server.URL}, req, func(inference.StreamEvent) error { return nil })
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

func TestOllamaCompleteStreamIgnoresTotalTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, _ := w.(http.Flusher)
		for i := 0; i < 3; i++ {
			time.Sleep(30 * time.Millisecond)
			fmt.Fprintf(w, "{\"message\":{\"content\":\"x%d\"},\"done\":false}\n", i)
			f.Flush()
		}
		fmt.Fprint(w, "{\"message\":{\"content\":\"\"},\"done\":true,\"prompt_eval_count\":1,\"eval_count\":3}\n")
		f.Flush()
	}))
	defer upstream.Close()

	client := NewOllamaClient(upstream.Client())
	var deltas int
	err := client.CompleteStream(context.Background(),
		routing.Target{Endpoint: upstream.URL, ProviderModel: "qwen2.5-coder", Timeout: 10 * time.Millisecond},
		inference.Request{Messages: []inference.Message{{Role: inference.RoleUser, Content: []inference.ContentPart{{Type: inference.ContentText, Text: "hi"}}}}},
		func(ev inference.StreamEvent) error {
			if ev.Type == inference.StreamEventTextDelta && ev.Text != "" {
				deltas++
			}
			return nil
		})
	if err != nil {
		t.Fatalf("CompleteStream returned %v, want nil", err)
	}
	if deltas != 3 {
		t.Fatalf("received %d text deltas, want 3 (total-timeout must not truncate)", deltas)
	}
}

func TestOllamaCompleteOutputSchema(t *testing.T) {
	var got map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = nil
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("Decode returned %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"message": map[string]any{"role": "assistant", "content": "{}"}})
	}))
	defer upstream.Close()
	client := NewOllamaClient(http.DefaultClient)
	target := routing.Target{Endpoint: upstream.URL, ProviderModel: "m", Timeout: 5 * time.Second}
	msgs := []inference.Message{{Role: inference.RoleUser, Content: []inference.ContentPart{{Type: inference.ContentText, Text: "hi"}}}}
	schema := map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}}}

	if _, err := client.Complete(context.Background(), target, inference.Request{Messages: msgs, OutputSchema: &inference.OutputSchema{Name: "n", Schema: schema, Strict: true}}); err != nil {
		t.Fatalf("Complete returned %v", err)
	}
	gotJSON, _ := json.Marshal(got["format"])
	wantJSON, _ := json.Marshal(schema)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("format = %s, want %s", gotJSON, wantJSON)
	}
	if _, err := client.Complete(context.Background(), target, inference.Request{Messages: msgs}); err != nil {
		t.Fatalf("Complete returned %v", err)
	}
	if _, ok := got["format"]; ok {
		t.Fatalf("format present without an OutputSchema: %#v", got["format"])
	}
}

// TestOllamaClientProxyNative pins the native relay /v1/completions uses for
// an Ollama target: the body goes to the given path on the target's endpoint
// as it was built, and the upstream's answer comes back with its body open.
func TestOllamaClientProxyNative(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/generate" {
			t.Errorf("request = %s %s, want POST /api/generate", r.Method, r.URL.Path)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"model":"m","prompt":"a","suffix":"b","stream":false}` {
			t.Errorf("body = %s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte(`{"response":"x"}`))
	}))
	defer upstream.Close()

	var client NativeProxyClient = NewOllamaClient(upstream.Client())
	resp, err := client.ProxyNative(context.Background(), routing.Target{Provider: routing.ProviderOllama, Endpoint: upstream.URL}, "/api/generate", []byte(`{"model":"m","prompt":"a","suffix":"b","stream":false}`), "application/json")
	if err != nil {
		t.Fatalf("ProxyNative: %v", err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusTeapot || string(got) != `{"response":"x"}` {
		t.Fatalf("response = %d %s, want the upstream's own status and body", resp.StatusCode, got)
	}
}

// TestOllamaClientProxyNativeRelaysCodingAgentPaths pins the coding-agent
// half of the Ollama native relay: /v1/responses and /v1/messages, which
// Ollama serves itself (OpenAI Responses and Anthropic Messages compatible),
// are POSTed to the same path with the client's body and Content-Type and the
// per-app upstream credential, and the upstream's status and body come back
// unchanged.
func TestOllamaClientProxyNativeRelaysCodingAgentPaths(t *testing.T) {
	for _, path := range []string{"/v1/responses", "/v1/messages"} {
		t.Run(path, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != path {
					t.Errorf("upstream got %s %s, want POST %s", r.Method, r.URL.Path, path)
				}
				if got := r.Header.Get("Content-Type"); got != "application/json" {
					t.Errorf("Content-Type = %q, want application/json", got)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer upstream-secret" {
					t.Errorf("Authorization = %q, want the per-app upstream credential", got)
				}
				body, _ := io.ReadAll(r.Body)
				if string(body) != `{"model":"m"}` {
					t.Errorf("body = %s", body)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte("event: x\ndata: {}\n\n"))
			}))
			defer upstream.Close()

			ctx := WithUpstreamAuth(context.Background(), "", "upstream-secret")
			resp, err := NewOllamaClient(upstream.Client()).ProxyNative(ctx, routing.Target{Provider: routing.ProviderOllama, Endpoint: upstream.URL}, path, []byte(`{"model":"m"}`), "application/json")
			if err != nil {
				t.Fatalf("ProxyNative: %v", err)
			}
			defer resp.Body.Close()
			got, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusAccepted || string(got) != "event: x\ndata: {}\n\n" {
				t.Fatalf("response = %d %q, want the upstream's own status and body", resp.StatusCode, got)
			}
		})
	}
}

// TestOllamaClientProxyNativeRefusesOtherPaths pins the scope of the Ollama
// native relay: /api/generate (POST /v1/completions) and the two coding-agent
// endpoints above. Any other path -- the images, speech and decision relays
// among them, none of which Ollama serves -- is refused without a call, with
// the ErrUnavailable "native passthrough not supported" error the multiplexer
// answers for a client without a native relay.
func TestOllamaClientProxyNativeRefusesOtherPaths(t *testing.T) {
	called := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	client := NewOllamaClient(upstream.Client())
	for _, path := range []string{"/api/chat", "/infill", "", "/v1/images/generations", "/v1/audio/speech", "/v1/decisions", "/v1/messages/count_tokens", "/v1/responses/"} {
		resp, err := client.ProxyNative(context.Background(), routing.Target{Provider: routing.ProviderOllama, Endpoint: upstream.URL}, path, []byte(`{}`), "application/json")
		if resp != nil || !errors.Is(err, ErrUnavailable) {
			t.Fatalf("path %q: resp = %v, err = %v, want no response and ErrUnavailable", path, resp, err)
		}
		if want := `native passthrough not supported for provider "ollama"`; !strings.Contains(err.Error(), want) {
			t.Fatalf("path %q: err = %q, want it to contain %q", path, err, want)
		}
	}
	if called {
		t.Fatal("the upstream was called for a path the Ollama relay does not serve")
	}
}
