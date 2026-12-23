// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// The prompt-suggestion endpoint (POST /api/portal/chat-suggest) is driven through the
// real mux over the completions tests' world: one llama.cpp application at a recording
// upstream with the mapping coder -> qwen-coder-upstream, fim:yes for the FIM leg and no
// capability rows for the chat leg. What the endpoint adds in front of the two cores --
// the portal session, the CSRF header, run-as, the eligibility gate and the loaded-only
// resolve -- is added here, plus the chat store spy that counts writes.

const (
	chatSuggestPath          = "/api/portal/chat-suggest"
	chatSuggestUser          = "usr_suggest"
	chatSuggestServiceBearer = "suggest-service-secret"
	chatSuggestDraftPrefix   = "Please write a function that adds"
)

// infillSuggestAnswer is llama.cpp's /infill answer for the FIM leg; the second line is
// what cleaning cuts.
const infillSuggestAnswer = `{"content":" two numbers\nand more","stop_type":"eos","stopped_eos":true,"tokens_evaluated":12,"tokens_predicted":4}`

// chatSuggestAnswer is an OpenAI chat completion that restates the draft before it
// continues it, as chat models do; cleaning drops the restated start.
const chatSuggestAnswer = `{"id":"chatcmpl-up","object":"chat.completion","created":1,"model":"qwen-coder-upstream","choices":[{"index":0,"message":{"role":"assistant","content":"Please write a function that adds two numbers"},"finish_reason":"stop"}],"usage":{"prompt_tokens":30,"completion_tokens":8,"total_tokens":38}}`

type chatSuggestWorld struct {
	srv          *Server
	dir          *portal.MemoryDirectory
	chats        *voiceSynthChatSpy
	chatSvc      *portal.Service
	calls        *completionsUpstream
	cookieHeader string
}

// newChatSuggestWorld seeds the completions fixture f at an upstream answering status and
// answer, a logged-in session user, a service token, the chat store spy and enabled
// vendor accounts. loaded reports qwen-coder-upstream loaded on the fixture's server.
func newChatSuggestWorld(t *testing.T, status int, answer string, f completionsFixture, loaded bool) *chatSuggestWorld {
	t.Helper()
	up, calls := newCompletionsUpstream(t, status, answer)
	srv, dir := newCompletionsTestServerWithDirectory(t, up.URL, f)
	srv.users = dir
	cipher, err := capture.New(testCaptureKey)
	if err != nil {
		t.Fatalf("capture.New: %v", err)
	}
	settings := portal.NewMemorySystemSettings()
	if err := settings.SetSystemSetting(context.Background(), "vendor_accounts_enabled", "true", time.Time{}); err != nil {
		t.Fatalf("SetSystemSetting: %v", err)
	}
	chats := &voiceSynthChatSpy{MemoryChatStore: store.NewMemoryChatStore(0)}
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	svc := portal.NewService(portal.ServiceDeps{
		Users: dir, Tokens: dir, Usage: srv.Usage, Routes: srv.Routes,
		Clock: func() time.Time { return now }, ModelLister: provider.NewMock(),
		Chats: chats, Cipher: cipher, SystemSettings: settings,
	})
	srv.Portal = svc
	tokens, ok := srv.Tokens.(*auth.TokenStore)
	if !ok {
		t.Fatalf("the completions fixture's token store is %T, want *auth.TokenStore", srv.Tokens)
	}
	tokens.AddPlainToken(auth.Token{ID: "tok_suggest_svc", Kind: "service", ServiceID: "svc_suggest", ServiceName: "Suggest", Active: true, Scopes: []string{"gateway:use"}}, chatSuggestServiceBearer)
	if loaded {
		srv.LoadedModels.SetAgentReport("srv-fim", []string{"qwen-coder-upstream"})
	}
	withLiveTicketSessions(srv, dir)
	seedLoginUser(t, dir, chatSuggestUser, "suggest@example.test", "password-1", "user")
	cookie := loginCookie(t, srv, "suggest@example.test", "password-1")
	return &chatSuggestWorld{srv: srv, dir: dir, chats: chats, chatSvc: svc, calls: calls, cookieHeader: cookie.Name + "=" + cookie.Value}
}

func newFIMSuggestWorld(t *testing.T) *chatSuggestWorld {
	t.Helper()
	return newChatSuggestWorld(t, http.StatusOK, infillSuggestAnswer, completionsFixture{appType: routing.ProviderLlamaCPP, caps: fimYes()}, true)
}

func newChatLegSuggestWorld(t *testing.T) *chatSuggestWorld {
	t.Helper()
	return newChatSuggestWorld(t, http.StatusOK, chatSuggestAnswer, completionsFixture{appType: routing.ProviderLlamaCPP}, true)
}

// chatSuggestBody is a request body with the given draft and history.
func chatSuggestBody(model, prefix, suffix string, history ...chatSuggestTurn) string {
	body := map[string]any{"model": model, "prefix": prefix, "suffix": suffix}
	if history != nil {
		body["history"] = history
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

func (w *chatSuggestWorld) post(body string, hdr map[string]string) *httptest.ResponseRecorder {
	return w.postTo(chatSuggestPath, body, hdr)
}

// postTo posts body to path through the real mux.
func (w *chatSuggestWorld) postTo(path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	w.srv.ServeHTTP(rec, req)
	return rec
}

// postSession posts body as the logged-in session user, with the CSRF header a browser sends.
func (w *chatSuggestWorld) postSession(body string) *httptest.ResponseRecorder {
	return w.post(body, map[string]string{"Cookie": w.cookieHeader, csrfHeaderName: "1"})
}

// requireSuggestion fails unless rec is a 200 {"suggestion": want}.
func requireSuggestion(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("answer %s does not parse: %v", rec.Body.String(), err)
	}
	if !reflect.DeepEqual(got, map[string]any{"suggestion": want}) {
		t.Fatalf("answer = %s, want {\"suggestion\":%q}", rec.Body.String(), want)
	}
}

// requireNoUpstreamCall fails if the upstream was asked anything.
func (w *chatSuggestWorld) requireNoUpstreamCall(t *testing.T) {
	t.Helper()
	if n := w.calls.calls(); n != 0 {
		t.Fatalf("upstream calls = %d, want none", n)
	}
}

// requireNoUsage fails if any usage row was written.
func (w *chatSuggestWorld) requireNoUsage(t *testing.T) {
	t.Helper()
	if rows := w.srv.Usage.All(); len(rows) != 0 {
		t.Fatalf("usage rows = %+v, want none", rows)
	}
}

// A fim:yes model is asked over the completions core: the upstream gets the FIM body
// (history and a "User: " label ahead of the draft as the prompt, the text after the
// cursor as the suffix, 48 tokens, one line), and the answer comes back cleaned.
func TestChatSuggestFIMLeg(t *testing.T) {
	w := newFIMSuggestWorld(t)

	rec := w.postSession(chatSuggestBody("coder", chatSuggestDraftPrefix, "", chatSuggestTurn{Role: "user", Text: "hi"}, chatSuggestTurn{Role: "assistant", Text: "hello"}))

	requireSuggestion(t, rec, " two numbers")
	path, body, _ := w.calls.last(t)
	if path != "POST /infill" {
		t.Fatalf("upstream call = %s, want POST /infill", path)
	}
	want := map[string]any{
		"input_prefix": "User: hi\n\nAssistant: hello\n\nUser: " + chatSuggestDraftPrefix,
		"input_suffix": "",
		"n_predict":    float64(chatSuggestFIMMaxTokens),
		"temperature":  0.2,
		"stop":         []any{"\n"},
		"stream":       false,
		"model":        "qwen-coder-upstream",
	}
	if !reflect.DeepEqual(body, want) {
		t.Fatalf("upstream body = %v\nwant            %v", body, want)
	}
}

// A chat-only model is asked over the chat core: the upstream gets a non-streaming chat
// request with the fixed system prompt and the draft marked by <|CURSOR|> in one user
// message, and the restated draft start is cleaned off the answer.
func TestChatSuggestChatLeg(t *testing.T) {
	w := newChatLegSuggestWorld(t)

	rec := w.postSession(chatSuggestBody("coder", chatSuggestDraftPrefix, "", chatSuggestTurn{Role: "assistant", Text: "Earlier answer."}))

	requireSuggestion(t, rec, " two numbers")
	path, body, raw := w.calls.last(t)
	if path != "POST /v1/chat/completions" {
		t.Fatalf("upstream call = %s, want POST /v1/chat/completions", path)
	}
	msgs, ok := body["messages"].([]any)
	if !ok || len(msgs) != 2 {
		t.Fatalf("upstream messages = %v, want a system and one user message", body["messages"])
	}
	sys, _ := msgs[0].(map[string]any)
	user, _ := msgs[1].(map[string]any)
	if sys["role"] != "system" || sys["content"] != chatSuggestSystemPrompt {
		t.Fatalf("system message = %v, want the fixed suggestion prompt", sys)
	}
	content, _ := user["content"].(string)
	if user["role"] != "user" || !strings.Contains(content, chatSuggestDraftPrefix+"<|CURSOR|>") || !strings.Contains(content, "Assistant: Earlier answer.") {
		t.Fatalf("user message = %v, want the history and the draft marked at the cursor", user)
	}
	if body["stream"] != false || body["max_tokens"] != float64(chatSuggestChatMaxTokens) || body["temperature"] != 0.2 {
		t.Fatalf("upstream body %s, want a one-shot request of %d tokens at temperature 0.2", raw, chatSuggestChatMaxTokens)
	}
	if _, ok := body["reasoning_effort"]; ok {
		t.Fatalf("upstream body %s names a reasoning effort for a model that offers none", raw)
	}
	if body["model"] != "qwen-coder-upstream" {
		t.Fatalf("upstream model = %v, want the mapping's qwen-coder-upstream", body["model"])
	}
}

// A model loaded nowhere is refused 409 portal.chat_suggest_not_ready on both legs, the
// upstream is never asked and no demand is signalled: a suggestion never loads a model.
// The core records its routing refusal as one error row with no tokens and no cost.
func TestChatSuggestNotLoaded(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer string
		caps   []routing.CapabilityRow
	}{
		{"fim leg", infillSuggestAnswer, fimYes()},
		{"chat leg", chatSuggestAnswer, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newChatSuggestWorld(t, http.StatusOK, tc.answer, completionsFixture{appType: routing.ProviderLlamaCPP, caps: tc.caps}, false)
			sink := &recordingDemandSink{}
			w.srv.Resolver.SetDemandSink(sink)

			rec := w.postSession(chatSuggestBody("coder", chatSuggestDraftPrefix, ""))

			if rec.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409; body = %s", rec.Code, rec.Body.String())
			}
			requireErrorCode(t, rec.Body.String(), "portal.chat_suggest_not_ready")
			w.requireNoUpstreamCall(t)
			if got := sink.signals(); len(got) != 0 {
				t.Fatalf("demand signals = %+v, want none", got)
			}
			rows := w.srv.Usage.All()
			if len(rows) != 1 {
				t.Fatalf("usage rows = %d, want the core's one refusal row: %+v", len(rows), rows)
			}
			row := rows[0]
			if row.Status != "error" || row.HTTPStatus != http.StatusConflict || row.ErrorCode != routing.ErrNoLoadedInstance.Error() || row.UserID != chatSuggestUser || row.Model != "coder" {
				t.Fatalf("row = %+v, want an error row of 409 %s for %s on coder", row, routing.ErrNoLoadedInstance, chatSuggestUser)
			}
			if row.TotalTokens != 0 || row.EnergyWh != 0 || row.CostEUR != 0 || row.VendorCostUSD != nil {
				t.Fatalf("row tokens/energy/cost = %d/%v/%v/%v, want nothing billed", row.TotalTokens, row.EnergyWh, row.CostEUR, row.VendorCostUSD)
			}
		})
	}
}

// addSuggestVendorAccount gives the session user an active vendor account that serves
// the vendor's upstream model; the session lists it as prefix + upstream.
func (w *chatSuggestWorld) addSuggestVendorAccount(t *testing.T, id, prefix, upstream string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	if err := w.srv.Routes.CreateVendorAccount(ctx, routing.VendorAccount{
		ID: id, OwnerUserID: chatSuggestUser, Vendor: routing.VendorOpenAI, AuthType: routing.VendorAuthAPIKey,
		Name: id, Status: routing.VendorAccountStatusActive, ModelPrefix: prefix, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateVendorAccount: %v", err)
	}
	if err := w.srv.Routes.SetVendorAccountModels(ctx, id, []routing.VendorAccountModel{
		{GatewayModel: prefix + upstream, UpstreamModel: upstream, APIFlavor: routing.APIFlavorOpenAI},
	}); err != nil {
		t.Fatalf("SetVendorAccountModels: %v", err)
	}
}

// requireSuggestUnavailable fails unless rec is the gate's 400 and nothing was spent.
func (w *chatSuggestWorld) requireSuggestUnavailable(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), "portal.chat_suggest_unavailable")
	w.requireNoUpstreamCall(t)
	w.requireNoUsage(t)
}

// A model a vendor account serves is no suggestion model: neither a vendor-only one nor a
// gateway model a vendor model shares the name with.
func TestChatSuggestVendorModelUnavailable(t *testing.T) {
	w := newFIMSuggestWorld(t)
	w.addSuggestVendorAccount(t, "acc_v", "v/", "gpt-4o")

	w.requireSuggestUnavailable(t, w.postSession(chatSuggestBody("v/gpt-4o", chatSuggestDraftPrefix, "")))

	shared := newFIMSuggestWorld(t)
	shared.addSuggestVendorAccount(t, "acc_shared", "", "coder")
	shared.requireSuggestUnavailable(t, shared.postSession(chatSuggestBody("coder", chatSuggestDraftPrefix, "")))
}

// A model group is no suggestion model, even when every member is one.
func TestChatSuggestGroupUnavailable(t *testing.T) {
	w := newFIMSuggestWorld(t)
	ctx := context.Background()
	now := time.Now().UTC()
	if err := w.srv.Routes.CreateModelGroup(ctx, routing.ModelGroup{ID: "grp-coder", GatewayModelName: "coder-group", DisplayName: "coder-group", Status: routing.ServerStatusActive, FailoverMode: "sticky", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateModelGroup: %v", err)
	}
	if err := w.srv.Routes.SetGroupMembers(ctx, "grp-coder", []routing.GroupMember{{MemberGatewayName: "coder"}}); err != nil {
		t.Fatalf("SetGroupMembers: %v", err)
	}

	w.requireSuggestUnavailable(t, w.postSession(chatSuggestBody("coder-group", chatSuggestDraftPrefix, "")))
}

// A speech model is neither a chat model nor fim-capable; a model not in the caller's
// listing at all is refused the same way.
func TestChatSuggestSpeechModelUnavailable(t *testing.T) {
	w := newFIMSuggestWorld(t)
	ctx := context.Background()
	now := time.Now().UTC()
	if err := w.srv.Routes.CreateMapping(ctx, routing.ModelMapping{ID: "route-tts", ApplicationID: "app-fim", GatewayModelName: "tts-model", AppModelName: "tts-upstream", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	if err := w.srv.Routes.UpsertMappingCapabilities(ctx, "route-tts", []routing.CapabilityRow{{Capability: routing.CapabilitySpeech, Verdict: routing.CapabilityYes, Source: "manual", CheckedAt: now}}); err != nil {
		t.Fatalf("UpsertMappingCapabilities: %v", err)
	}

	w.requireSuggestUnavailable(t, w.postSession(chatSuggestBody("tts-model", chatSuggestDraftPrefix, "")))
	w.requireSuggestUnavailable(t, w.postSession(chatSuggestBody("no-such-model", chatSuggestDraftPrefix, "")))
}

// The body is checked before anything is resolved: a blank model and a missing or
// non-string prefix have their own codes, a wrong-typed field is invalid JSON, and a body
// past 64 KiB is 413. An empty prefix is a valid draft.
func TestChatSuggestValidation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       string
		wantStatus int
		wantCode   string
	}{
		{"no model", `{"prefix":"x"}`, http.StatusBadRequest, "suggest.model_required"},
		{"a blank model", `{"model":"  ","prefix":"x"}`, http.StatusBadRequest, "suggest.model_required"},
		{"no prefix", `{"model":"coder"}`, http.StatusBadRequest, "suggest.prefix_required"},
		{"a null prefix", `{"model":"coder","prefix":null}`, http.StatusBadRequest, "suggest.prefix_required"},
		{"a non-string prefix", `{"model":"coder","prefix":5}`, http.StatusBadRequest, "suggest.prefix_required"},
		{"a history that is not an array", `{"model":"coder","prefix":"x","history":"nope"}`, http.StatusBadRequest, codeRequestInvalidJSON},
		{"a non-string suffix", `{"model":"coder","prefix":"x","suffix":5}`, http.StatusBadRequest, codeRequestInvalidJSON},
		{"not JSON", `{"model":`, http.StatusBadRequest, codeRequestInvalidJSON},
		{"a body past 64 KiB", chatSuggestBody("coder", strings.Repeat("a", int(chatSuggestMaxBytes)), ""), http.StatusRequestEntityTooLarge, codeRequestBodyTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newFIMSuggestWorld(t)

			rec := w.postSession(tc.body)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			requireErrorCode(t, rec.Body.String(), tc.wantCode)
			w.requireNoUpstreamCall(t)
			w.requireNoUsage(t)
		})
	}

	w := newFIMSuggestWorld(t)
	requireSuggestion(t, w.postSession(`{"model":"coder","prefix":"","suffix":"rest"}`), " two numbers")
}

// A draft with no text on either side of the cursor gets an empty suggestion with no
// upstream call and nothing admitted or billed -- but only past the validation and the
// gate, so a model that is no suggestion model is still refused.
func TestChatSuggestBlankDraftAsksNothing(t *testing.T) {
	w := newFIMSuggestWorld(t)

	requireSuggestion(t, w.postSession(`{"model":"coder","prefix":""}`), "")
	requireSuggestion(t, w.postSession(chatSuggestBody("coder", "  \n ", "\t")), "")
	w.requireNoUpstreamCall(t)
	w.requireNoUsage(t)

	w.requireSuggestUnavailable(t, w.postSession(chatSuggestBody("no-such-model", "", "")))
}

// Auth is the portal's: a session cookie needs the CSRF header, a service token is refused
// whatever it carries, a bearer with gateway:use is let in, and only POST is served.
func TestChatSuggestAuth(t *testing.T) {
	w := newFIMSuggestWorld(t)
	body := chatSuggestBody("coder", chatSuggestDraftPrefix, "")

	rec := w.post(body, map[string]string{"Cookie": w.cookieHeader})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("no CSRF: status = %d, want 403; body = %s", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), "auth.csrf_required")

	rec = w.post(body, map[string]string{"Authorization": "Bearer " + chatSuggestServiceBearer})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("service token: status = %d, want 401; body = %s", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), "auth.invalid_token")

	req := httptest.NewRequest(http.MethodGet, chatSuggestPath, nil)
	req.Header.Set("Cookie", w.cookieHeader)
	get := httptest.NewRecorder()
	w.srv.ServeHTTP(get, req)
	if get.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: status = %d, want 405", get.Code)
	}
	w.requireNoUpstreamCall(t)

	requireSuggestion(t, w.post(body, map[string]string{"Authorization": "Bearer dev-secret"}), " two numbers")
	if got := lastUsageEvent(t, w.srv).TokenID; got != "tok_dev" {
		t.Fatalf("bearer: row token = %q, want tok_dev", got)
	}
}

// A session naming one of its own tokens in X-OP-Run-As-Token runs the suggestion as that
// token (the row is attributed to it); another user's token is refused before anything is
// resolved.
func TestChatSuggestRunAs(t *testing.T) {
	w := newFIMSuggestWorld(t)
	now := time.Now().UTC()
	if err := w.dir.CreatePlainToken(context.Background(), store.TokenRecord{ID: "tok_suggest_ra", UserID: chatSuggestUser, Name: "ra", Status: store.TokenStatusActive, Scopes: `["gateway:use"]`, CreatedAt: now, UpdatedAt: now}, "suggest-ra-secret"); err != nil {
		t.Fatalf("CreatePlainToken: %v", err)
	}
	body := chatSuggestBody("coder", chatSuggestDraftPrefix, "")

	rec := w.post(body, map[string]string{"Cookie": w.cookieHeader, csrfHeaderName: "1", runAsHeaderName: "tok_dev"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign run-as: status = %d, want 403; body = %s", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), "portal.token_forbidden")
	w.requireNoUpstreamCall(t)
	w.requireNoUsage(t)

	requireSuggestion(t, w.post(body, map[string]string{"Cookie": w.cookieHeader, csrfHeaderName: "1", runAsHeaderName: "tok_suggest_ra"}), " two numbers")
	if got := lastUsageEvent(t, w.srv); got.TokenID != "tok_suggest_ra" || got.UserID != chatSuggestUser {
		t.Fatalf("row token/user = %q/%q, want tok_suggest_ra/%s", got.TokenID, got.UserID, chatSuggestUser)
	}
}

// A suggestion touches no chat: the request names none, and the chat store sees no write.
func TestChatSuggestNonCommitting(t *testing.T) {
	w := newFIMSuggestWorld(t)
	owner := auth.Token{UserID: chatSuggestUser}
	created, err := w.chatSvc.CreateChat(context.Background(), owner, portal.CreateChatRequest{
		Title:   "A thread",
		Content: json.RawMessage(`{"messages":[{"role":"user","content":"hi"}]}`),
	})
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	writesBefore := w.chats.writeLog()
	if !slices.Contains(writesBefore, "CreateChat") {
		t.Fatalf("chat store writes after the seed = %v, want the seed's CreateChat", writesBefore)
	}

	requireSuggestion(t, w.postSession(`{"model":"coder","prefix":"`+chatSuggestDraftPrefix+`","chat_id":"`+created.ID+`"}`), " two numbers")

	if writesAfter := w.chats.writeLog(); !reflect.DeepEqual(writesAfter, writesBefore) {
		t.Fatalf("chat store writes = %v, want none after the seed's %v", writesAfter, writesBefore)
	}
}

// Billing is the cores': one usage row per suggestion for the principal, on both legs.
func TestChatSuggestRecordsUsage(t *testing.T) {
	for _, tc := range []struct {
		name string
		w    func(*testing.T) *chatSuggestWorld
	}{
		{"fim leg", newFIMSuggestWorld},
		{"chat leg", newChatLegSuggestWorld},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := tc.w(t)

			requireSuggestion(t, w.postSession(chatSuggestBody("coder", chatSuggestDraftPrefix, "")), " two numbers")

			rows := w.srv.Usage.All()
			if len(rows) != 1 {
				t.Fatalf("usage rows = %d, want exactly one: %+v", len(rows), rows)
			}
			row := rows[0]
			if row.UserID != chatSuggestUser || row.Status != "success" || row.HTTPStatus != http.StatusOK || row.Model != "coder" || row.ReqPath != chatSuggestPath {
				t.Fatalf("row = %+v, want a success row of %s for %s on coder", row, chatSuggestPath, chatSuggestUser)
			}
			if row.TotalTokens == 0 {
				t.Fatalf("row tokens = %d, want the upstream's count", row.TotalTokens)
			}
		})
	}
}

// An upstream failure reaches the browser with the status and code the core answers the
// same failure with on its own /v1 endpoint.
func TestChatSuggestUpstreamFailurePassesThrough(t *testing.T) {
	const upstreamError = `{"error":{"code":500,"message":"boom","type":"server_error"}}`
	for _, tc := range []struct {
		name   string
		caps   []routing.CapabilityRow
		v1Path string
		v1Body string
	}{
		{"fim leg", fimYes(), "/v1/completions", completionsRequestBody},
		{"chat leg", nil, "/v1/chat/completions", `{"model":"coder","messages":[{"role":"user","content":"hi"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newChatSuggestWorld(t, http.StatusInternalServerError, upstreamError, completionsFixture{appType: routing.ProviderLlamaCPP, caps: tc.caps}, true)
			core := w.postTo(tc.v1Path, tc.v1Body, map[string]string{"Authorization": "Bearer dev-secret"})
			if core.Code < 400 || errorBodyOf(t, core) == "request.not_found" {
				t.Fatalf("the core answered %d for an upstream 500; body = %s", core.Code, core.Body.String())
			}

			rec := w.postSession(chatSuggestBody("coder", chatSuggestDraftPrefix, ""))

			if rec.Code != core.Code {
				t.Fatalf("status = %d, want the core's %d; body = %s", rec.Code, core.Code, rec.Body.String())
			}
			requireErrorCode(t, rec.Body.String(), errorBodyOf(t, core))
			if ct := rec.Header().Get("Content-Type"); ct != core.Header().Get("Content-Type") {
				t.Fatalf("Content-Type = %q, want the core's %q", ct, core.Header().Get("Content-Type"))
			}
		})
	}
}

// The chat leg asks for the cheapest reasoning effort the listing row offers, and for
// none when it offers none.
func TestSuggestEffortOf(t *testing.T) {
	for _, tc := range []struct {
		row  portal.ModelDTO
		want string
	}{
		{portal.ModelDTO{}, ""},
		{portal.ModelDTO{Reasoning: &portal.ModelReasoningDTO{Levels: []string{"high", "low", "medium"}}}, "low"},
		{portal.ModelDTO{Reasoning: &portal.ModelReasoningDTO{Levels: []string{"on"}}}, ""},
	} {
		if got := suggestEffortOf(tc.row); got != tc.want {
			t.Fatalf("suggestEffortOf(%+v) = %q, want %q", tc.row.Reasoning, got, tc.want)
		}
	}
}

// A run-as token whose model override would move the suggestion to another model is
// refused as the gate refuses: the leg and the window were chosen from the named model's
// row, so the request never reaches a core in the other model's name.
func TestChatSuggestRefusesAModelTheOverrideMoves(t *testing.T) {
	w := newFIMSuggestWorld(t)
	ctx := context.Background()
	now := time.Now().UTC()
	if err := w.srv.Routes.CreateMapping(ctx, routing.ModelMapping{ID: "route-coder-two", ApplicationID: "app-fim", GatewayModelName: "coder-two", AppModelName: "qwen-coder-upstream", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	if err := w.dir.CreatePlainToken(ctx, store.TokenRecord{ID: "tok_suggest_override", UserID: chatSuggestUser, Name: "override", Status: store.TokenStatusActive, Scopes: `["gateway:use"]`, ModelOverride: "coder-two", CreatedAt: now, UpdatedAt: now}, "suggest-override-secret"); err != nil {
		t.Fatalf("CreatePlainToken: %v", err)
	}
	hdr := map[string]string{"Cookie": w.cookieHeader, csrfHeaderName: "1", runAsHeaderName: "tok_suggest_override"}

	w.requireSuggestUnavailable(t, w.post(chatSuggestBody("coder", chatSuggestDraftPrefix, ""), hdr))
}

// Any 2xx of the core is a suggestion, not only a 200.
func TestChatSuggestTakesAny2xx(t *testing.T) {
	w := newChatSuggestWorld(t, http.StatusCreated, infillSuggestAnswer, completionsFixture{appType: routing.ProviderLlamaCPP, caps: fimYes()}, true)

	requireSuggestion(t, w.postSession(chatSuggestBody("coder", chatSuggestDraftPrefix, "")), " two numbers")
}

// A core that set no status never reaches WriteHeader(0): with nothing written it is 502
// provider.unavailable, with a body 502 carrying that body. A status the core did set is
// kept.
func TestWriteSuggestRefusal(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		wantStatus int
		wantCode   string
	}{
		{"nothing written", 0, "", http.StatusBadGateway, "provider.unavailable"},
		{"a body without a status", 0, `{"error":{"code":"x.y","message":"m"}}`, http.StatusBadGateway, "x.y"},
		{"the core's status", http.StatusTooManyRequests, `{"error":{"code":"limit.rate_limited","message":"m"}}`, http.StatusTooManyRequests, "limit.rate_limited"},
		{"the loaded-only refusal", http.StatusConflict, `{"error":{"code":"routing.no_loaded_instance","message":"m"}}`, http.StatusConflict, codeChatSuggestNotReady},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := &suggestBuffer{header: http.Header{}, status: tc.status}
			buf.body.WriteString(tc.body)
			rec := httptest.NewRecorder()

			writeSuggestRefusal(rec, buf)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			requireErrorCode(t, rec.Body.String(), tc.wantCode)
		})
	}
	for status, want := range map[int]bool{0: false, 199: false, 200: true, 201: true, 299: true, 300: false, 409: false} {
		if got := (&suggestBuffer{status: status}).succeeded(); got != want {
			t.Fatalf("succeeded() at %d = %v, want %v", status, got, want)
		}
	}
}

// A suggestion writes no last-used-model marker on either leg, for a bearer and for a
// run-as token alike: the marker is the unknown-model redirect's first target, and a
// suggestion model must not take the place of the model the token's clients last used.
// The same world's own /v1 endpoint writes the marker, so the writer is wired.
func TestChatSuggestLeavesLastUsedModel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		w      func(*testing.T) *chatSuggestWorld
		v1Path string
		v1Body string
	}{
		{"fim leg", newFIMSuggestWorld, "/v1/completions", completionsRequestBody},
		{"chat leg", newChatLegSuggestWorld, "/v1/chat/completions", `{"model":"coder","messages":[{"role":"user","content":"hi"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := tc.w(t)
			now := time.Now().UTC()
			if err := w.dir.CreatePlainToken(context.Background(), store.TokenRecord{ID: "tok_suggest_ra", UserID: chatSuggestUser, Name: "ra", Status: store.TokenStatusActive, Scopes: `["gateway:use"]`, CreatedAt: now, UpdatedAt: now}, "suggest-ra-secret"); err != nil {
				t.Fatalf("CreatePlainToken: %v", err)
			}
			var writes []string
			w.srv.LastUsedModelWriter = func(_ context.Context, tokenID, model string) error {
				writes = append(writes, tokenID+"="+model)
				return nil
			}
			body := chatSuggestBody("coder", chatSuggestDraftPrefix, "")

			requireSuggestion(t, w.post(body, map[string]string{"Authorization": "Bearer dev-secret"}), " two numbers")
			requireSuggestion(t, w.post(body, map[string]string{"Cookie": w.cookieHeader, csrfHeaderName: "1", runAsHeaderName: "tok_suggest_ra"}), " two numbers")
			if len(writes) != 0 {
				t.Fatalf("last-used-model writes = %v, want none for a suggestion", writes)
			}

			if rec := w.postTo(tc.v1Path, tc.v1Body, map[string]string{"Authorization": "Bearer dev-secret"}); rec.Code != http.StatusOK {
				t.Fatalf("%s: status = %d, want 200; body = %s", tc.v1Path, rec.Code, rec.Body.String())
			}
			if !slices.Equal(writes, []string{"tok_dev=coder"}) {
				t.Fatalf("last-used-model writes after the /v1 call = %v, want [tok_dev=coder]", writes)
			}
		})
	}
}

// On an application only the gateway's own poll reports for (no agent), a chat request
// for another model may have swapped the polled suggestion model out, so a suggestion
// right after it is refused 409 until a newer poll is stored: chat model and suggestion
// model on one llama-swap application, poll {suggestion model}, chat send, suggestion.
// (The tools verdict makes the llama-swap model a chat model; the type alone does not.)
func TestChatSuggestNotReadyAfterADispatchOutsideThePoll(t *testing.T) {
	now := time.Now().UTC()
	tools := []routing.CapabilityRow{{Capability: routing.CapabilityTools, Verdict: routing.CapabilityYes, Source: routing.CapabilitySourceManual, CheckedAt: now}}
	w := newChatSuggestWorld(t, http.StatusOK, chatSuggestAnswer, completionsFixture{appType: routing.ProviderLlamaSwap, caps: tools}, false)
	ctx := context.Background()
	if err := w.srv.Routes.CreateMapping(ctx, routing.ModelMapping{ID: "route-big", ApplicationID: "app-fim", GatewayModelName: "big-chat", AppModelName: "big-upstream", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	clock := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	w.srv.LoadedModels.now = func() time.Time { return clock }
	w.srv.LoadedModels.SetGatewayProbe("app-fim", []string{"qwen-coder-upstream"})
	body := chatSuggestBody("coder", chatSuggestDraftPrefix, "")
	requireSuggestion(t, w.postSession(body), " two numbers")

	clock = clock.Add(time.Second)
	send := w.postTo("/v1/chat/completions", `{"model":"big-chat","messages":[{"role":"user","content":"hi"}]}`, map[string]string{"Authorization": "Bearer dev-secret"})
	if send.Code != http.StatusOK {
		t.Fatalf("chat send: status = %d, want 200; body = %s", send.Code, send.Body.String())
	}
	if _, _, raw := w.calls.last(t); !strings.Contains(raw, `"big-upstream"`) {
		t.Fatalf("chat send went upstream as %s, want big-upstream", raw)
	}
	upstreamCalls := w.calls.calls()

	rec := w.postSession(body)
	if rec.Code != http.StatusConflict {
		t.Fatalf("suggestion after the send: status = %d, want 409; body = %s", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), "portal.chat_suggest_not_ready")
	if n := w.calls.calls(); n != upstreamCalls {
		t.Fatalf("upstream calls = %d after the refused suggestion, want %d", n, upstreamCalls)
	}

	clock = clock.Add(time.Second)
	w.srv.LoadedModels.SetGatewayProbe("app-fim", []string{"qwen-coder-upstream"})
	requireSuggestion(t, w.postSession(body), " two numbers")
}
