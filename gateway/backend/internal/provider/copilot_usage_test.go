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
// tokens fill in only when the wire reported no usage at all. A wire that did
// is never touched -- in particular no cache count is added, so the fresh input
// recordUsage derives (input - cached - written) is never reduced.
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

	// An Anthropic-wire usage (canonical() already folded its cache counts into
	// InputTokens) and an OpenAI-wire usage without cache counts: tokens kept
	// exactly as the wire reported them, cost added.
	for _, wire := range []inference.Usage{
		{InputTokens: 200, OutputTokens: 5, TotalTokens: 205},
		{InputTokens: 50, OutputTokens: 5, TotalTokens: 55, CachedTokens: 10},
		{InputTokens: 0, OutputTokens: 5, TotalTokens: 5},
	} {
		got := wire
		cu.ApplyTo(&got)
		if got.VendorCostUSD == nil || *got.VendorCostUSD != 0.5 {
			t.Fatalf("VendorCostUSD = %v, want 0.5", got.VendorCostUSD)
		}
		got.VendorCostUSD = nil
		if got != wire {
			t.Fatalf("wire usage %+v changed to %+v", wire, got)
		}
	}
}

// copilotUsageEvent is Copilot's extra stream event carrying its usage.
const copilotUsageEvent = "data: {\"copilot_usage\":" + copilotUsageSpikeCodex + "}\n\n"

// translateWires are the three translate wires' minimal streams: body is
// everything up to the terminal event, terminal the terminal event itself (chat:
// the finish chunk is in body, [DONE] is the terminal).
var translateWires = map[string]struct {
	provider string
	body     string
	terminal string
}{
	"anthropic": {
		provider: routing.ProviderVendorAnthropic,
		body: "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":12,\"output_tokens\":1}}}\n\n" +
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":6}}\n\n",
		terminal: "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	},
	"responses": {
		provider: routing.ProviderVendorOpenAISubscription,
		body:     "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n",
		terminal: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":12,\"output_tokens\":6,\"total_tokens\":18}}}\n\n",
	},
	"chat": {
		provider: routing.ProviderVendorOpenAI,
		body: "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":6,\"total_tokens\":18}}\n\n",
		terminal: "data: [DONE]\n\n",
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

// holdingStub writes stream, flushes, and then -- when hold is set -- keeps the
// connection open until the client goes away or the test ends, as a Copilot
// host or a proxy that never closes the body would.
func holdingStub(t *testing.T, stream string, hold bool) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
		w.(http.Flusher).Flush()
		if !hold {
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // runs first: frees a held handler
	return srv
}

// setCopilotDrainDeadline shortens or lengthens the post-terminal drain bound
// for one test.
func setCopilotDrainDeadline(t *testing.T, d time.Duration) {
	t.Helper()
	prev := copilotDrainDeadline
	copilotDrainDeadline = d
	t.Cleanup(func() { copilotDrainDeadline = prev })
}

// TestCopilotTranslateReadsUsageAfterTerminal: for a Copilot target each of the
// three translate clients captures copilot_usage on either side of the
// terminal event, and never makes the client wait on a body Copilot (or a
// proxy) keeps open: reading stops once the terminal event and the usage have
// both been seen, and a terminal event with no usage yet is followed only up to
// copilotDrainDeadline. A non-Copilot target still stops at the terminal event.
func TestCopilotTranslateReadsUsageAfterTerminal(t *testing.T) {
	// Long enough that a case which should not wait for it fails the timing check.
	const slow = 30 * time.Second
	for wire, s := range translateWires {
		for _, tc := range []struct {
			name     string
			stream   string
			hold     bool
			copilot  bool
			deadline time.Duration
			wantCost bool
			within   time.Duration
		}{
			// Copilot closes the body: the usage after the terminal event is read.
			{"after terminal, closed", s.body + s.terminal + copilotUsageEvent, false, true, slow, true, 2 * time.Second},
			// (1) usage before the terminal event (the Messages spike order): done at
			// the terminal event, the held body is not waited on.
			{"before terminal, held", s.body + copilotUsageEvent + s.terminal, true, true, slow, true, 2 * time.Second},
			// (2) usage right after the terminal event: captured, then done.
			{"after terminal, held", s.body + s.terminal + copilotUsageEvent, true, true, slow, true, 2 * time.Second},
			// (3) no usage and a held body: done at the drain deadline, no cost.
			{"no usage, held", s.body + s.terminal, true, true, 200 * time.Millisecond, false, 2 * time.Second},
			// (4) not Copilot: stops at the terminal event, the usage after it unread.
			{"not copilot, held", s.body + s.terminal + copilotUsageEvent, true, false, slow, false, 2 * time.Second},
		} {
			t.Run(wire+"/"+tc.name, func(t *testing.T) {
				setCopilotDrainDeadline(t, tc.deadline)
				srv := holdingStub(t, tc.stream, tc.hold)
				target := routing.Target{Provider: s.provider, Endpoint: srv.URL, Model: "m", OpenAIPathPrefix: routing.OpenAIPathPrefixNone}
				if tc.copilot {
					target.Vendor = routing.VendorGitHubCopilot
				}
				began := time.Now()
				u := streamFor(t, wire, target)
				if took := time.Since(began); took > tc.within {
					t.Fatalf("Completed after %v, want within %v", took, tc.within)
				}
				if u == nil || u.InputTokens != 12 || u.OutputTokens != 6 {
					t.Fatalf("Completed usage = %+v, want the wire's 12/6", u)
				}
				switch {
				case tc.wantCost && (u.VendorCostUSD == nil || *u.VendorCostUSD != 0.000105):
					t.Fatalf("VendorCostUSD = %v, want 0.000105", u.VendorCostUSD)
				case !tc.wantCost && u.VendorCostUSD != nil:
					t.Fatalf("VendorCostUSD = %v, want nil", *u.VendorCostUSD)
				}
			})
		}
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
