// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/compat"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"testing"
)

// chatAnswerBody is an OpenAI chat completion the stub upstream answers with.
const chatAnswerBody = `{"id":"chatcmpl-up","object":"chat.completion","created":1,"model":"qwen-coder-upstream","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`

// loadedOnlyToken is the fixture's principal (newCompletionsTestServer's dev token).
func loadedOnlyToken() auth.Token {
	return auth.Token{ID: "tok_dev", UserID: "usr_dev", Name: "Dev Token", Active: true, Scopes: []string{scopeGatewayUse}}
}

// loadedOnlyChat runs a buffered chat request through the preflight and the
// chat core (complete) with inference.Request.LoadedOnly set, as the portal's
// suggestion handler does.
func loadedOnlyChat(t *testing.T, srv *Server) *httptest.ResponseRecorder {
	t.Helper()
	raw := []byte(`{"model":"coder","messages":[{"role":"user","content":"hello"}]}`)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	req, err := compat.ParseOpenAIChatCompletions(raw)
	if err != nil {
		t.Fatalf("ParseOpenAIChatCompletions: %v", err)
	}
	token := loadedOnlyToken()
	pf, handled := srv.inferencePreflight(rec, r, token, raw, inferenceShape{apiFlavor: "openai_chat_completions", endpoint: endpointChat, model: req.Model})
	if handled {
		t.Fatalf("preflight answered %d: %s", rec.Code, rec.Body.String())
	}
	req = pf.mergeInto(req)
	req.LoadedOnly = true
	srv.complete(rec, r, token, req, raw, func(resp provider.Response) any {
		return compat.OpenAIChatResponse("chatcmpl_test", req.Model, resp.Text, resp.ToolCalls, resp.Usage)
	})
	return rec
}

// loadedOnlyFIM runs a completions request through the preflight and the FIM
// core (relayCompletions) with inference.Request.LoadedOnly set.
func loadedOnlyFIM(t *testing.T, srv *Server) *httptest.ResponseRecorder {
	t.Helper()
	raw := []byte(completionsRequestBody)
	r := httptest.NewRequest(http.MethodPost, "/v1/completions", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	creq, perr := compat.ParseCompletionsRequest(raw)
	if perr != nil {
		t.Fatalf("ParseCompletionsRequest: %v", perr)
	}
	token := loadedOnlyToken()
	pf, handled := srv.inferencePreflight(rec, r, token, raw, completionsInferenceShape(creq.Model))
	if handled {
		t.Fatalf("preflight answered %d: %s", rec.Code, rec.Body.String())
	}
	pf.Req.LoadedOnly = true
	srv.relayCompletions(rec, r, completionsCall{token: token, req: pf.Req, raw: raw, creq: creq})
	return rec
}

// requireNotLoadedRefusal fails unless rec is the 409 routing.no_loaded_instance
// refusal, made without an upstream call and recorded as a routing failure.
func requireNotLoadedRefusal(t *testing.T, srv *Server, rec *httptest.ResponseRecorder, calls *completionsUpstream) {
	t.Helper()
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body = %s", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), routing.ErrNoLoadedInstance.Error())
	if calls.calls() != 0 {
		t.Fatalf("upstream calls = %d, want 0", calls.calls())
	}
	got := lastUsageEvent(t, srv)
	if got.ErrorCode != routing.ErrNoLoadedInstance.Error() || got.Status != "error" || got.HTTPStatus != http.StatusConflict {
		t.Fatalf("row = %+v, want a no_loaded_instance 409 error row", got)
	}
	requireRefusalUnattributed(t, got)
}

// The chat core answers a loaded-only request for a model loaded nowhere with
// 409 routing.no_loaded_instance and serves it once the model is loaded.
func TestLoadedOnlyChatRefusesANotLoadedModel(t *testing.T) {
	up, calls := newCompletionsUpstream(t, http.StatusOK, chatAnswerBody)
	srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderLlamaCPP, caps: fimYes()})

	requireNotLoadedRefusal(t, srv, loadedOnlyChat(t, srv), calls)

	srv.LoadedModels.SetAgentReport("srv-fim", []string{"qwen-coder-upstream"})
	if rec := loadedOnlyChat(t, srv); rec.Code != http.StatusOK || calls.calls() != 1 {
		t.Fatalf("loaded: status = %d after %d upstream calls, want 200 after 1; body = %s", rec.Code, calls.calls(), rec.Body.String())
	}
}

// The FIM core answers it the same way.
func TestLoadedOnlyCompletionsRefusesANotLoadedModel(t *testing.T) {
	up, calls := newCompletionsUpstream(t, http.StatusOK, infillAnswerBody)
	srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderLlamaCPP, caps: fimYes()})

	requireNotLoadedRefusal(t, srv, loadedOnlyFIM(t, srv), calls)

	srv.LoadedModels.SetAgentReport("srv-fim", []string{"qwen-coder-upstream"})
	rec := loadedOnlyFIM(t, srv)
	requireTextCompletion(t, rec)
	if calls.calls() != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls.calls())
	}
}
