// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
	"time"
)

// copilotUsageSpikeCodex is the shape of the copilot_usage object Copilot sent
// for gpt-5.3-codex in the 2026-12-13 spike: 12 input tokens at 175 AIU per
// million and 6 output tokens at 1400 AIU per million, 10 500 000 nano-AIU in
// all (USD 0.000105). Values are the spike's; nothing here is a credential.
const copilotUsageSpikeCodex = `{"token_details":[` +
	`{"model":"gpt-5.3-codex","token_type":"input","token_count":12,"batch_size":1000000,"cost_per_batch":175},` +
	`{"model":"gpt-5.3-codex","token_type":"output","token_count":6,"batch_size":1000000,"cost_per_batch":1400}` +
	`],"total_nano_aiu":10500000}`

func TestParseCopilotUsage(t *testing.T) {
	got, ok := ParseCopilotUsage(json.RawMessage(copilotUsageSpikeCodex))
	if !ok {
		t.Fatal("ParseCopilotUsage: not ok for the spike sample")
	}
	want := CopilotUsage{InputTokens: 12, OutputTokens: 6, CostUSD: 0.000105}
	if got != want {
		t.Fatalf("ParseCopilotUsage = %+v, want %+v", got, want)
	}

	// Cache reads and writes are mapped too, and several entries of one type sum.
	cached, ok := ParseCopilotUsage(json.RawMessage(`{"token_details":[` +
		`{"token_type":"input","token_count":3},{"token_type":"input","token_count":4},` +
		`{"token_type":"cache_read","token_count":100},{"token_type":"cache_write","token_count":20},` +
		`{"token_type":"output","token_count":9},{"token_type":"something_new","token_count":77}` +
		`],"total_nano_aiu":0}`))
	if !ok || cached != (CopilotUsage{InputTokens: 7, OutputTokens: 9, CacheReadTokens: 100, CacheWriteTokens: 20}) {
		t.Fatalf("ParseCopilotUsage(cache) = %+v, %v", cached, ok)
	}

	// No stated cost is no usage: a missing, null or negative total_nano_aiu, a
	// non-object, or garbage.
	for _, raw := range []string{
		`{"token_details":[{"token_type":"input","token_count":1}]}`,
		`{"total_nano_aiu":null}`,
		`{"total_nano_aiu":-1}`,
		`{"total_nano_aiu":"10"}`,
		`[]`, `null`, `"x"`, `{`, ``,
	} {
		if u, ok := ParseCopilotUsage(json.RawMessage(raw)); ok {
			t.Errorf("ParseCopilotUsage(%q) = %+v, ok; want not ok", raw, u)
		}
	}
}

// TestCopilotUsageApplyTo: the stated cost always lands on the usage; the
// tokens fill in only where the wire's own usage has none.
func TestCopilotUsageApplyTo(t *testing.T) {
	cu := CopilotUsage{InputTokens: 7, OutputTokens: 9, CacheReadTokens: 100, CacheWriteTokens: 20, CostUSD: 0.5}

	var empty inference.Usage
	cu.ApplyTo(&empty)
	if empty.VendorCostUSD == nil || *empty.VendorCostUSD != 0.5 {
		t.Fatalf("VendorCostUSD = %v, want 0.5", empty.VendorCostUSD)
	}
	// OpenAI-canonical: InputTokens includes both cache buckets.
	if empty.InputTokens != 127 || empty.OutputTokens != 9 || empty.CachedTokens != 100 || empty.CacheWriteTokens != 20 || empty.TotalTokens != 136 {
		t.Fatalf("filled usage = %+v", empty)
	}

	wire := inference.Usage{InputTokens: 200, OutputTokens: 5, TotalTokens: 205}
	cu.ApplyTo(&wire)
	if wire.InputTokens != 200 || wire.OutputTokens != 5 || wire.TotalTokens != 205 {
		t.Fatalf("wire tokens overwritten: %+v", wire)
	}
	if wire.CachedTokens != 100 || wire.CacheWriteTokens != 20 {
		t.Fatalf("cache counts not added where the wire lacks them: %+v", wire)
	}

	// A wire that reports its own cache counts keeps them; a cache total larger
	// than the wire's input is not added (it would break input >= cached).
	own := inference.Usage{InputTokens: 50, OutputTokens: 5, TotalTokens: 55, CachedTokens: 10}
	cu.ApplyTo(&own)
	if own.CachedTokens != 10 || own.CacheWriteTokens != 0 {
		t.Fatalf("wire cache counts replaced: %+v", own)
	}
	small := inference.Usage{InputTokens: 50, OutputTokens: 5, TotalTokens: 55}
	cu.ApplyTo(&small)
	if small.CachedTokens != 0 || small.CacheWriteTokens != 0 {
		t.Fatalf("cache counts above the wire's input were added: %+v", small)
	}
}

// copilotTail is the bytes a stub writes after the protocol's terminal event:
// Copilot's extra usage event.
const copilotTail = "data: {\"copilot_usage\":" + copilotUsageSpikeCodex + "}\n\n"

// terminalStreams are the three translate wires' minimal streams up to and
// including their terminal event.
var terminalStreams = map[string]struct {
	provider string
	head     string
	// after is what Copilot sends after copilotTail (Messages: [DONE]).
	after string
}{
	"anthropic": {
		provider: routing.ProviderVendorAnthropic,
		head: "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":12,\"output_tokens\":1}}}\n\n" +
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":6}}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		after: "data: [DONE]\n\n",
	},
	"responses": {
		provider: routing.ProviderVendorOpenAISubscription,
		head: "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n" +
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":12,\"output_tokens\":6,\"total_tokens\":18}}}\n\n",
	},
	"chat": {
		provider: routing.ProviderVendorOpenAI,
		head: "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":6,\"total_tokens\":18}}\n\n" +
			"data: [DONE]\n\n",
	},
}

// streamFor drives one translate stream through the wire's own client and
// answers the Completed event's usage.
func streamFor(t *testing.T, wire string, target routing.Target) *inference.Usage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := inference.Request{Model: "m", Stream: true, Messages: []inference.Message{anthropicTextMsg(inference.RoleUser, "hi")}}
	var completed *inference.Usage
	sawCompleted := false
	emit := func(ev inference.StreamEvent) error {
		if ev.Type == inference.StreamEventCompleted {
			sawCompleted = true
			completed = ev.Usage
		}
		return nil
	}
	var err error
	switch wire {
	case "anthropic":
		err = NewAnthropicClient(http.DefaultClient).CompleteStream(ctx, target, req, emit)
	case "responses":
		err = NewOpenAIResponsesClient(http.DefaultClient).CompleteStream(ctx, target, req, emit)
	case "chat":
		err = NewOpenAICompatibleClient(http.DefaultClient).CompleteStream(ctx, target, req, emit)
	}
	if err != nil {
		t.Fatalf("%s CompleteStream: %v", wire, err)
	}
	if !sawCompleted {
		t.Fatalf("%s: no Completed event", wire)
	}
	return completed
}

// TestCopilotTranslateReadsUsageAfterTerminal: for a Copilot target each of the
// three translate clients keeps reading past the terminal event to the end of
// the body and carries Copilot's stated cost on the Completed usage. A
// non-Copilot target still stops at the terminal event: its stub holds the
// connection open after it, and the client returns anyway, without the cost.
func TestCopilotTranslateReadsUsageAfterTerminal(t *testing.T) {
	for wire, s := range terminalStreams {
		t.Run(wire+"/copilot", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, s.head+copilotTail+s.after)
			}))
			defer srv.Close()
			target := routing.Target{Provider: s.provider, Endpoint: srv.URL, Model: "m", Vendor: routing.VendorGitHubCopilot, OpenAIPathPrefix: routing.OpenAIPathPrefixNone}
			u := streamFor(t, wire, target)
			if u == nil || u.VendorCostUSD == nil || *u.VendorCostUSD != 0.000105 {
				t.Fatalf("Completed usage = %+v, want VendorCostUSD 0.000105", u)
			}
			if u.InputTokens != 12 || u.OutputTokens != 6 {
				t.Fatalf("Completed usage tokens = %+v, want the wire's 12/6", u)
			}
		})
		t.Run(wire+"/not-copilot", func(t *testing.T) {
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, s.head)
				w.(http.Flusher).Flush()
				// Held open: a client that reads past the terminal event blocks here
				// until the test's own deadline.
				select {
				case <-release:
				case <-r.Context().Done():
				}
				_, _ = io.WriteString(w, copilotTail+s.after)
			}))
			defer srv.Close()
			defer close(release)
			target := routing.Target{Provider: s.provider, Endpoint: srv.URL, Model: "m"}
			u := streamFor(t, wire, target)
			if u != nil && u.VendorCostUSD != nil {
				t.Fatalf("non-Copilot target got a vendor cost %v", *u.VendorCostUSD)
			}
		})
	}
}

// TestCopilotTranslateNonStreamReadsTopLevelUsage: the two clients that parse
// a non-stream body read the top-level copilot_usage for a Copilot target, and
// ignore it for any other.
func TestCopilotTranslateNonStreamReadsTopLevelUsage(t *testing.T) {
	bodies := map[string]string{
		routing.ProviderVendorAnthropic: `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":12,"output_tokens":6},"copilot_usage":` + copilotUsageSpikeCodex + `}`,
		routing.ProviderVendorOpenAI:    `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":6,"total_tokens":18},"copilot_usage":` + copilotUsageSpikeCodex + `}`,
	}
	for prov, body := range bodies {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		}))
		for _, copilot := range []bool{true, false} {
			target := routing.Target{Provider: prov, Endpoint: srv.URL, Model: "m", OpenAIPathPrefix: routing.OpenAIPathPrefixNone}
			if copilot {
				target.Vendor = routing.VendorGitHubCopilot
			}
			req := inference.Request{Model: "m", Messages: []inference.Message{anthropicTextMsg(inference.RoleUser, "hi")}}
			var resp Response
			var err error
			if prov == routing.ProviderVendorAnthropic {
				resp, err = NewAnthropicClient(http.DefaultClient).Complete(context.Background(), target, req)
			} else {
				resp, err = NewOpenAICompatibleClient(http.DefaultClient).Complete(context.Background(), target, req)
			}
			if err != nil {
				t.Fatalf("%s Complete: %v", prov, err)
			}
			switch {
			case copilot && (resp.Usage.VendorCostUSD == nil || *resp.Usage.VendorCostUSD != 0.000105):
				t.Fatalf("%s copilot: VendorCostUSD = %v, want 0.000105", prov, resp.Usage.VendorCostUSD)
			case !copilot && resp.Usage.VendorCostUSD != nil:
				t.Fatalf("%s non-copilot: VendorCostUSD = %v, want nil", prov, *resp.Usage.VendorCostUSD)
			}
			if resp.Usage.OutputTokens != 6 || !strings.Contains(resp.Text, "ok") {
				t.Fatalf("%s: response = %+v", prov, resp)
			}
		}
		srv.Close()
	}
}
