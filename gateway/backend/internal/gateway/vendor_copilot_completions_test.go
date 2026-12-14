// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"op-ai-gateway/internal/vendorauth"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	// copilotModelCompletion is a Copilot ghost-text model (capabilities.type
	// completion), stored with the marker endpoint.
	copilotModelCompletion = "gpt-41-copilot"
	// copilotDispatchProxy is a real Copilot proxy host: the production host
	// check stays on, only the transport redirects the dial to the stub.
	copilotDispatchProxy = "https://proxy.business.githubcopilot.com"
	// copilotCompletionsPath is the proxy path of copilotModelCompletion.
	copilotCompletionsPath = "/v1/engines/" + copilotModelCompletion + "/completions"

	copilotCompletionsRequest = `{"model":"` + copilotModelCompletion + `","prompt":"func add(a, b int) int {\n\treturn","suffix":"\n}","max_tokens":64,"temperature":0.2}`
	copilotCompletionsAnswer  = `{"id":"cmpl-up","object":"text_completion","created":1,"model":"gpt-41-copilot","choices":[{"index":0,"text":" a + b","finish_reason":"stop","logprobs":null}],"usage":{"prompt_tokens":12,"completion_tokens":4,"total_tokens":16}}`
)

// copilotTokensWithProxy is freshCopilotTokens with the proxy host the
// exchange reported.
func copilotTokensWithProxy() vendorauth.TokenSet {
	ts := freshCopilotTokens()
	ts.ProxyHost = copilotDispatchProxy
	return ts
}

// newCopilotCompletionsE2E is newCopilotDispatchE2E with the completion row
// beside the chat rows.
func newCopilotCompletionsE2E(t *testing.T, ts vendorauth.TokenSet, exchange vendorauth.CopilotEndpoints) *copilotDispatchE2E {
	t.Helper()
	e := newCopilotDispatchE2E(t, ts, exchange)
	ctx := context.Background()
	rows, err := e.routes.VendorAccountModels(ctx, copilotDispatchAccountID)
	if err != nil {
		t.Fatal(err)
	}
	rows = append(rows, routing.VendorAccountModel{
		AccountID: copilotDispatchAccountID, GatewayModel: copilotModelCompletion, UpstreamModel: copilotModelCompletion,
		APIFlavor: routing.APIFlavorOpenAI, Endpoints: []string{routing.CopilotEndpointCompletions},
	})
	if err := e.routes.SetVendorAccountModels(ctx, copilotDispatchAccountID, rows); err != nil {
		t.Fatal(err)
	}
	e.up.setReply(replyByPath(map[string]string{
		copilotCompletionsPath:      copilotCompletionsAnswer,
		routing.CopilotEndpointChat: `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`,
	}))
	return e
}

// assertCopilotCompletionsWire checks the one upstream request a Copilot
// completions dispatch sent: the account's proxy host and the engines path,
// the Copilot bearer as the only credential, the static headers at the
// operator's versions with Openai-Intent copilot-ghost in place of the chat
// intent, no X-Initiator, and the completions body.
func assertCopilotCompletionsWire(t *testing.T, got copilotUpstreamRequest) {
	t.Helper()
	if got.dialed != copilotDispatchProxy {
		t.Fatalf("dialed %q, want the account's proxy host %q", got.dialed, copilotDispatchProxy)
	}
	if got.path != copilotCompletionsPath {
		t.Fatalf("upstream path = %q, want %q", got.path, copilotCompletionsPath)
	}
	want := map[string]string{
		"Authorization":          "Bearer " + copilotDispatchBearer,
		"Copilot-Integration-Id": "vscode-chat",
		"Editor-Version":         "vscode/1.107.0",
		"Editor-Plugin-Version":  "copilot-chat/0.33.0",
		"Openai-Intent":          vendorauth.CopilotGhostIntent,
	}
	for name, value := range want {
		if vals := got.header.Values(name); len(vals) != 1 || vals[0] != value {
			t.Fatalf("%s = %q, want exactly [%q]", name, vals, value)
		}
	}
	// X-Initiator is the chat path's premium-request signal; ghost text sends none.
	if vals := got.header.Values("X-Initiator"); len(vals) != 0 {
		t.Fatalf("X-Initiator = %q, want none on a completions call", vals)
	}
	for name, vals := range got.header {
		for _, v := range vals {
			if strings.Contains(v, copilotRefreshGitHubToken) || strings.Contains(v, vaOwnerSecret) {
				t.Fatalf("header %s carries the GitHub token or the client's gateway bearer", name)
			}
		}
	}
	requireJSONEqual(t, "upstream body", got.body, `{"prompt":"func add(a, b int) int {\n\treturn","suffix":"\n}","max_tokens":64,"temperature":0.2,"n":1,"stream":true,"model":"`+copilotModelCompletion+`"}`)
}

// requireCopilotTextCompletion fails unless rec is the translated 200 answer.
func requireCopilotTextCompletion(t *testing.T, body string) {
	t.Helper()
	var got struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Text string `json:"text"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("answer %s does not parse: %v", body, err)
	}
	if !strings.HasPrefix(got.ID, "cmpl-req_") || got.Object != "text_completion" || got.Model != copilotModelCompletion ||
		len(got.Choices) != 1 || got.Choices[0].Text != " a + b" {
		t.Fatalf("answer = %s, want the translated text_completion", body)
	}
}

// TestCompletionsRoutesCopilotCompletionModel: POST /v1/completions for a
// Copilot completion row reaches POST {proxy}/v1/engines/{model}/completions
// with the Copilot bearer, the static headers and Openai-Intent copilot-ghost;
// the answer is translated and the usage row is written on the account.
func TestCompletionsRoutesCopilotCompletionModel(t *testing.T) {
	e := newCopilotCompletionsE2E(t, copilotTokensWithProxy(), vendorauth.CopilotEndpoints{})
	rec := e.post(t, "/v1/completions", copilotCompletionsRequest, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s, want 200", rec.Code, rec.Body.String())
	}
	requireCopilotTextCompletion(t, rec.Body.String())
	assertCopilotCompletionsWire(t, onlyCall(t, e))
	ev := lastCopilotRow(t, e, "/v1/completions", copilotCompletionsPath)
	if ev.InputTokens != 12 || ev.OutputTokens != 4 || ev.BillingUnit != usage.BillingUnitTokens || ev.APIFlavor != apiFlavorOpenAICompletions {
		t.Fatalf("usage row = %+v, want 12/4 tokens on the openai_completions flavor", ev)
	}
}

// copilotCompletionsSSE is the proxy's streamed answer: several text deltas,
// a closing frame with the finish reason and the usage, then [DONE].
const copilotCompletionsSSE = "data: {\"id\":\"cmpl-up\",\"model\":\"gpt-41-copilot\",\"choices\":[{\"index\":0,\"text\":\" a\"}]}\n\n" +
	"data: {\"id\":\"cmpl-up\",\"model\":\"gpt-41-copilot\",\"choices\":[{\"index\":0,\"text\":\" +\"}]}\n\n" +
	"data: {\"id\":\"cmpl-up\",\"model\":\"gpt-41-copilot\",\"choices\":[{\"index\":0,\"text\":\" b\"}]}\n\n" +
	"data: {\"id\":\"cmpl-up\",\"model\":\"gpt-41-copilot\",\"choices\":[{\"index\":0,\"text\":\"\",\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":4,\"total_tokens\":16}}\n\n" +
	"data: [DONE]\n\n"

// TestCompletionsCopilotStreamedAnswerBecomesOneCompletion: the proxy only
// streams, so the gateway asks with stream:true, reads the whole SSE answer
// and hands its own (non-streaming) client one JSON text_completion with the
// deltas joined and the usage of the closing frame on the account's row.
func TestCompletionsCopilotStreamedAnswerBecomesOneCompletion(t *testing.T) {
	e := newCopilotCompletionsE2E(t, copilotTokensWithProxy(), vendorauth.CopilotEndpoints{})
	e.up.setReply(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != copilotCompletionsPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, copilotCompletionsSSE)
	})
	rec := e.post(t, "/v1/completions", copilotCompletionsRequest, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s, want 200", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want one JSON document, not a relayed stream", ct)
	}
	requireCopilotTextCompletion(t, rec.Body.String())
	assertCopilotCompletionsWire(t, onlyCall(t, e))
	ev := lastCopilotRow(t, e, "/v1/completions", copilotCompletionsPath)
	if ev.InputTokens != 12 || ev.OutputTokens != 4 || ev.BillingUnit != usage.BillingUnitTokens {
		t.Fatalf("usage row = %+v, want the closing frame's 12/4 tokens", ev)
	}
}

// TestCompletionsCopilotUpstreamErrorKeepsStatus: a proxy refusal keeps its
// status under the completions envelope, and the existing limit handling of
// the Copilot vendor sees it.
func TestCompletionsCopilotUpstreamErrorKeepsStatus(t *testing.T) {
	e := newCopilotCompletionsE2E(t, copilotTokensWithProxy(), vendorauth.CopilotEndpoints{})
	e.up.setReply(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited","type":"rate_limit"}}`))
	})
	rec := e.post(t, "/v1/completions", copilotCompletionsRequest, nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d body = %s, want the proxy's 429", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), codeCompletionsUpstreamError)
	if ev := lastUsageEvent(t, e.srv); ev.AccountID != copilotDispatchAccountID || ev.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("usage row = %+v, want the 429 on the Copilot account", ev)
	}
}

// copilotExchangeBodyWithProxy is copilotExchangeBody naming a proxy host
// ("" names none).
func copilotExchangeBodyWithProxy(bearer, api, proxy string, expiry time.Time) string {
	endpoints := `{"api":"` + api + `"}`
	if proxy != "" {
		endpoints = `{"api":"` + api + `","proxy":"` + proxy + `"}`
	}
	return `{"token":"` + bearer + `","expires_at":` + strconv.FormatInt(expiry.Unix(), 10) +
		`,"sku":"copilot_for_business_seat","endpoints":` + endpoints + `}`
}

// storedCopilotTokens opens the account's stored token set.
func storedCopilotTokens(t *testing.T, e *copilotDispatchE2E) vendorauth.TokenSet {
	t.Helper()
	acc, err := e.routes.VendorAccountByID(context.Background(), copilotDispatchAccountID)
	if err != nil {
		t.Fatal(err)
	}
	ts, err := vendorauth.OpenTokenSet(e.srv.Cipher, acc.OAuthTokens)
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

// TestCompletionsCopilotWithoutProxyHostReexchangesOnce (Review Focus 5): a
// fresh token set stored before the proxy host was kept (no proxy_host) makes
// the first completions dispatch re-exchange once; the new set names the
// proxy, is stored, and serves this request and the next without another
// exchange.
func TestCompletionsCopilotWithoutProxyHostReexchangesOnce(t *testing.T) {
	ex := newCopilotExchangeEndpoint(t, http.StatusOK, copilotExchangeBodyWithProxy(copilotDispatchBearer, copilotDispatchHost, copilotDispatchProxy, time.Now().Add(25*time.Minute)))
	e := newCopilotCompletionsE2E(t, freshCopilotTokens(), ex.endpoints())
	for i := 0; i < 2; i++ {
		rec := e.post(t, "/v1/completions", copilotCompletionsRequest, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: status = %d body = %s, want 200", i, rec.Code, rec.Body.String())
		}
	}
	if got := ex.callCount(); got != 1 {
		t.Fatalf("token exchanges = %d, want exactly 1", got)
	}
	reqs := e.up.requests()
	if len(reqs) != 2 {
		t.Fatalf("upstream requests = %d, want 2", len(reqs))
	}
	for _, r := range reqs {
		assertCopilotCompletionsWire(t, r)
	}
	if ts := storedCopilotTokens(t, e); ts.ProxyHost != copilotDispatchProxy {
		t.Fatalf("stored proxy host = %q, want %q", ts.ProxyHost, copilotDispatchProxy)
	}
}

// TestCompletionsCopilotFailsClosedWithoutProxyHost (Review Focus 5): when the
// re-exchange still names no valid proxy host (none, or a foreign one) the
// completions request is refused before anything is dialed, as a Copilot chat
// request without a host is (502 provider.unavailable); the exchange backoff
// keeps the next completions request from exchanging again; and a chat request
// on the same account still succeeds on the API host.
func TestCompletionsCopilotFailsClosedWithoutProxyHost(t *testing.T) {
	for name, proxy := range map[string]string{"no proxy": "", "foreign proxy": "https://proxy.evil.test"} {
		t.Run(name, func(t *testing.T) {
			ex := newCopilotExchangeEndpoint(t, http.StatusOK, copilotExchangeBodyWithProxy(copilotDispatchBearer, copilotDispatchHost, proxy, time.Now().Add(25*time.Minute)))
			e := newCopilotCompletionsE2E(t, freshCopilotTokens(), ex.endpoints())
			for i := 0; i < 2; i++ {
				rec := e.post(t, "/v1/completions", copilotCompletionsRequest, nil)
				if rec.Code != http.StatusBadGateway {
					t.Fatalf("request %d: status = %d body = %s, want 502", i, rec.Code, rec.Body.String())
				}
				requireErrorCode(t, rec.Body.String(), "provider.unavailable")
				if strings.Contains(rec.Body.String(), copilotDispatchBearer) {
					t.Fatal("the refusal carries the Copilot bearer")
				}
			}
			if got := ex.callCount(); got != 1 {
				t.Fatalf("token exchanges = %d, want 1 (the backoff holds the second)", got)
			}
			if reqs := e.up.requests(); len(reqs) != 0 {
				t.Fatalf("the upstream received %d request(s); want none without a validated proxy host", len(reqs))
			}
			acc, err := e.routes.VendorAccountByID(context.Background(), copilotDispatchAccountID)
			if err != nil {
				t.Fatal(err)
			}
			if acc.Status != routing.VendorAccountStatusActive {
				t.Fatalf("account status = %q, want active (its credentials are fine)", acc.Status)
			}
			rec := e.post(t, "/v1/chat/completions", withModel(t, initChatUserLast, copilotModelGemini), nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("chat status = %d body = %s, want 200", rec.Code, rec.Body.String())
			}
			assertCopilotWire(t, onlyCall(t, e), routing.CopilotEndpointChat, copilotInitiatorUser)
			if got := ex.callCount(); got != 1 {
				t.Fatalf("token exchanges after chat = %d, want still 1", got)
			}
		})
	}
}

// TestCompletionsCopilotProxyBackoffOutlastsExchangeBackoff (M6): an exchange
// that named no proxy host holds the next completions re-exchange back for
// copilotProxyBackoff (5 minutes), not for chat's 30-second
// copilotExchangeBackoff, so a typing user does not re-exchange twice a
// minute; once the proxy window ends, the next completions dispatch
// re-exchanges again.
func TestCompletionsCopilotProxyBackoffOutlastsExchangeBackoff(t *testing.T) {
	if copilotProxyBackoff <= copilotExchangeBackoff {
		t.Fatalf("copilotProxyBackoff = %v, want longer than copilotExchangeBackoff %v", copilotProxyBackoff, copilotExchangeBackoff)
	}
	ex := newCopilotExchangeEndpoint(t, http.StatusOK, copilotExchangeBodyWithProxy(copilotDispatchBearer, copilotDispatchHost, "", time.Now().Add(time.Hour)))
	e := newCopilotCompletionsE2E(t, freshCopilotTokens(), ex.endpoints())
	clock := time.Now()
	e.srv.now = func() time.Time { return clock }
	complete := func(step string, wantExchanges int) {
		t.Helper()
		rec := e.post(t, "/v1/completions", copilotCompletionsRequest, nil)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("%s: status = %d body = %s, want 502", step, rec.Code, rec.Body.String())
		}
		if got := ex.callCount(); got != wantExchanges {
			t.Fatalf("%s: token exchanges = %d, want %d", step, got, wantExchanges)
		}
	}
	complete("first dispatch", 1)
	clock = clock.Add(copilotExchangeBackoff + time.Second)
	complete("after chat's window, inside the proxy window", 1)
	clock = clock.Add(copilotProxyBackoff - copilotExchangeBackoff)
	complete("after the proxy window", 2)
}

// TestCopilotCompletionRowsNotChatEligibleE2E: a chat request naming the
// completion model is no Copilot dispatch: nothing reaches the upstream.
func TestCopilotCompletionRowsNotChatEligibleE2E(t *testing.T) {
	e := newCopilotCompletionsE2E(t, copilotTokensWithProxy(), vendorauth.CopilotEndpoints{})
	rec := e.post(t, "/v1/chat/completions", withModel(t, initChatUserLast, copilotModelCompletion), nil)
	if rec.Code == http.StatusOK {
		t.Fatalf("status = 200 body = %s, want a refusal", rec.Body.String())
	}
	if reqs := e.up.requests(); len(reqs) != 0 {
		t.Fatalf("the upstream received %d request(s); want none", len(reqs))
	}
}

// TestCopilotCompletionRowsOnlyInFlavorsAll: the completion row is listed in
// /v1/models?flavors=all with kind completion, api [completions] and
// capabilities.fim true, and is absent from the default listing; the chat
// rows keep fim false.
func TestCopilotCompletionRowsOnlyInFlavorsAll(t *testing.T) {
	e := newCopilotCompletionsE2E(t, copilotTokensWithProxy(), vendorauth.CopilotEndpoints{})
	all := openAIModelEntryByID(t, openAIModelEntries(t, e.srv, vaOwnerSecret, "/v1/models?flavors=all"))
	entry, ok := all[copilotModelCompletion]
	if !ok {
		t.Fatalf("?flavors=all lacks %s: %v", copilotModelCompletion, all)
	}
	if string(entry["kind"]) != `"completion"` || string(entry["api"]) != `["completions"]` {
		t.Fatalf("entry = %s, want kind completion and api [completions]", entry)
	}
	if _, has := entry["native_api"]; has {
		t.Fatalf("entry = %s, want no native_api", entry)
	}
	var caps map[string]json.RawMessage
	if err := json.Unmarshal(entry["capabilities"], &caps); err != nil || string(caps["fim"]) != "true" {
		t.Fatalf("capabilities = %s, want fim true", entry["capabilities"])
	}
	for _, chat := range []string{copilotModelClaude, copilotModelCodex, copilotModelGemini} {
		row, ok := all[chat]
		if !ok {
			t.Fatalf("?flavors=all lacks the chat row %s", chat)
		}
		var c map[string]json.RawMessage
		_ = json.Unmarshal(row["capabilities"], &c)
		var api []string
		_ = json.Unmarshal(row["api"], &api)
		if string(c["fim"]) != "false" || slices.Contains(api, "completions") || string(row["kind"]) != `"chat"` {
			t.Fatalf("chat row %s = %s, want a chat row without fim", chat, row)
		}
	}
	for _, path := range []string{"/v1/models", "/openai/v1/models"} {
		if _, ok := openAIModelEntryByID(t, openAIModelEntries(t, e.srv, vaOwnerSecret, path))[copilotModelCompletion]; ok {
			t.Fatalf("%s lists the completion row", path)
		}
	}
}
