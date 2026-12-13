// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/usage"
	"op-ai-gateway/internal/vendorauth"
	"strings"
	"testing"
)

// Copilot's answers as the 2026-12-13 spike saw them, shortened: the protocol's
// own events plus Copilot's extras (the copilot_usage event or field, the
// Messages stream's trailing [DONE]).
const (
	copilotMessagesStream = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4.5\",\"content\":[],\"usage\":{\"input_tokens\":12,\"output_tokens\":1}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
		copilotMessagesTail
	copilotMessagesBody = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4.5","content":[{"type":"text","text":"ok"}],` +
		`"stop_reason":"end_turn","usage":{"input_tokens":12,"output_tokens":6},"copilot_usage":` + copilotUsageSample + `}`
	copilotResponsesStream = "event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\"}}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"delta\":\"ok\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"usage\":{\"input_tokens\":12,\"output_tokens\":6,\"total_tokens\":18}}}\n\n" +
		copilotTailUsage
	copilotChatStream = "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n" +
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":6,\"total_tokens\":18}}\n\n" +
		copilotTailUsage + copilotTailDone
	copilotChatBody = `{"id":"c1","object":"chat.completion","model":"gemini-2.5-pro","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":12,"completion_tokens":6,"total_tokens":18},"copilot_usage":` + copilotUsageSample + `}`
)

// copilotReply answers every request with body under contentType, plus the
// diagnostics headers Copilot sends.
func copilotReply(contentType, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("X-Copilot-Diagnostic", "fake-diag")
		w.Header().Set("X-GitHub-Request-Id", "FAKE:REQ:ID")
		_, _ = io.WriteString(w, body)
	}
}

// assertCopilotHygiene checks what the client received: no copilot_usage, no
// Copilot or GitHub diagnostics header, and (Messages streams) no [DONE].
func assertCopilotHygiene(t *testing.T, rec *httptest.ResponseRecorder, wantNoDone bool) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "copilot_usage") || strings.Contains(rec.Body.String(), "nano_aiu") {
		t.Fatalf("client body carries Copilot's usage:\n%s", rec.Body.String())
	}
	if wantNoDone && strings.Contains(rec.Body.String(), "[DONE]") {
		t.Fatalf("client Messages stream carries [DONE]:\n%s", rec.Body.String())
	}
	for name := range rec.Header() {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-copilot-") || strings.HasPrefix(lower, "x-github-") {
			t.Fatalf("client response header %s leaked", name)
		}
	}
}

func assertStatedCost(t *testing.T, ev usage.Event) {
	t.Helper()
	if ev.VendorCostUSD == nil || *ev.VendorCostUSD != copilotUsageSampleCost {
		t.Fatalf("recorded VendorCostUSD = %v, want %v", ev.VendorCostUSD, copilotUsageSampleCost)
	}
	if ev.OutputTokens != 6 || ev.Status != "success" {
		t.Fatalf("recorded row = %+v, want a success with the wire's 6 output tokens", ev)
	}
}

// TestCopilotPassthroughRecordsStatedCost: a Copilot passthrough (Messages
// stream and one-shot, Responses stream) reaches the client without Copilot's
// copilot_usage, without the Messages stream's [DONE] and without x-copilot-*
// / x-github-* headers, and the usage row records Copilot's stated cost.
func TestCopilotPassthroughRecordsStatedCost(t *testing.T) {
	for _, tc := range []struct {
		name, path, body, model string
		contentType, reply      string
		messagesStream          bool
		wantBody                string
	}{
		{"messages stream", "/v1/messages", strings.Replace(initMessagesUserText, `{"model":"m",`, `{"model":"m","stream":true,`, 1), copilotModelClaude, "text/event-stream", copilotMessagesStream, true, ""},
		{"messages one-shot", "/v1/messages", initMessagesUserText, copilotModelClaude, "application/json", copilotMessagesBody, false, ""},
		{"responses stream", "/v1/responses", strings.Replace(initResponsesStringInput, `{"model":"m",`, `{"model":"m","stream":true,`, 1), copilotModelCodex, "text/event-stream", copilotResponsesStream, false, strings.TrimSuffix(copilotResponsesStream, copilotTailUsage)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCopilotDispatchE2E(t, freshCopilotTokens(), vendorauth.CopilotEndpoints{})
			e.up.setReply(copilotReply(tc.contentType, tc.reply))
			rec := e.post(t, tc.path, withModel(t, tc.body, tc.model), nil)
			assertCopilotHygiene(t, rec, tc.messagesStream)
			if tc.messagesStream && !strings.Contains(rec.Body.String(), "event: message_stop") {
				t.Fatalf("message_stop missing:\n%s", rec.Body.String())
			}
			if tc.wantBody != "" && rec.Body.String() != tc.wantBody {
				t.Fatalf("client body =\n%q\nwant\n%q", rec.Body.String(), tc.wantBody)
			}
			assertStatedCost(t, lastUsageEvent(t, e.srv))
		})
	}
}

// TestCopilotTranslateRecordsStatedCost: a translated request (chat completions
// to a chat-wire and to a Messages-wire Copilot model, streamed and not) records
// the stated cost too, and the gateway-built answer carries none of it.
func TestCopilotTranslateRecordsStatedCost(t *testing.T) {
	stream := func(body string) string {
		return strings.Replace(body, `{"model":"m",`, `{"model":"m","stream":true,`, 1)
	}
	for _, tc := range []struct {
		name, body, model, contentType, reply string
	}{
		{"chat wire stream", stream(initChatUserLast), copilotModelGemini, "text/event-stream", copilotChatStream},
		{"chat wire one-shot", initChatUserLast, copilotModelGemini, "application/json", copilotChatBody},
		{"messages wire stream", stream(initChatUserLast), copilotModelClaude, "text/event-stream", copilotMessagesStream},
		{"messages wire one-shot", initChatUserLast, copilotModelClaude, "application/json", copilotMessagesBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCopilotDispatchE2E(t, freshCopilotTokens(), vendorauth.CopilotEndpoints{})
			e.up.setReply(copilotReply(tc.contentType, tc.reply))
			rec := e.post(t, "/v1/chat/completions", withModel(t, tc.body, tc.model), nil)
			assertCopilotHygiene(t, rec, false)
			assertStatedCost(t, lastUsageEvent(t, e.srv))
		})
	}
}

// TestCopilotAnswerWithoutUsageRecordsNilCost: an answer without copilot_usage
// records no vendor cost -- nil, never 0 -- on the passthrough and the
// translate path alike.
func TestCopilotAnswerWithoutUsageRecordsNilCost(t *testing.T) {
	for _, tc := range []struct{ path, body, model string }{
		{"/v1/messages", initMessagesUserText, copilotModelClaude},
		{"/v1/messages", strings.Replace(initMessagesUserText, `{"model":"m",`, `{"model":"m","stream":true,`, 1), copilotModelClaude},
		{"/v1/chat/completions", initChatUserLast, copilotModelGemini},
	} {
		e := newCopilotDispatchE2E(t, freshCopilotTokens(), vendorauth.CopilotEndpoints{})
		if strings.Contains(tc.body, `"stream":true`) {
			e.up.setReply(copilotReply("text/event-stream", strings.Replace(copilotMessagesStream, copilotTailUsage, "", 1)))
		}
		rec := e.post(t, tc.path, withModel(t, tc.body, tc.model), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, body = %s", tc.path, rec.Code, rec.Body.String())
		}
		if ev := lastUsageEvent(t, e.srv); ev.VendorCostUSD != nil {
			t.Fatalf("%s: VendorCostUSD = %v, want nil", tc.path, *ev.VendorCostUSD)
		}
	}
}

// TestCopilotPassthroughStripsEmbeddedUsage: Copilot's live streams carry
// copilot_usage inside message_delta / response.completed; the client sees the
// event without it and the usage row records the stated cost.
func TestCopilotPassthroughStripsEmbeddedUsage(t *testing.T) {
	cu := `"copilot_usage":` + copilotUsageSample + `,`
	messages := strings.Replace(copilotMessagesStream, copilotTailUsage, "", 1)
	messages = strings.Replace(messages, `data: {"type":"message_delta",`, `data: {`+cu+`"type":"message_delta",`, 1)
	responses := strings.Replace(copilotResponsesStream, copilotTailUsage, "", 1)
	responses = strings.Replace(responses, `data: {"type":"response.completed",`, `data: {`+cu+`"type":"response.completed",`, 1)
	for _, tc := range []struct {
		name, path, body, model, reply string
		messagesStream                 bool
	}{
		{"messages", "/v1/messages", strings.Replace(initMessagesUserText, `{"model":"m",`, `{"model":"m","stream":true,`, 1), copilotModelClaude, messages, true},
		{"responses", "/v1/responses", strings.Replace(initResponsesStringInput, `{"model":"m",`, `{"model":"m","stream":true,`, 1), copilotModelCodex, responses, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(tc.reply, `"copilot_usage"`) {
				t.Fatal("fixture lost its embedded copilot_usage")
			}
			e := newCopilotDispatchE2E(t, freshCopilotTokens(), vendorauth.CopilotEndpoints{})
			e.up.setReply(copilotReply("text/event-stream", tc.reply))
			rec := e.post(t, tc.path, withModel(t, tc.body, tc.model), nil)
			assertCopilotHygiene(t, rec, tc.messagesStream)
			want := strings.ReplaceAll(tc.reply, cu, "")
			if tc.messagesStream {
				want = strings.TrimSuffix(want, copilotTailDone)
			}
			if rec.Body.String() != want {
				t.Fatalf("client body =\n%q\nwant\n%q", rec.Body.String(), want)
			}
			ev := lastUsageEvent(t, e.srv)
			if ev.VendorCostUSD == nil || *ev.VendorCostUSD != copilotUsageSampleCost {
				t.Fatalf("recorded VendorCostUSD = %v, want %v", ev.VendorCostUSD, copilotUsageSampleCost)
			}
		})
	}
}
