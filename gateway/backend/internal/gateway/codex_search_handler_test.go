// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"strconv"
	"strings"
	"testing"
	"time"
)

const codexSearchModel = "gpt-6.2-sol"

// codexSearchBody is the captured web.run request (design 2.3), trimmed.
const codexSearchBody = `{"id":"call_1","model":"gpt-6.2-sol","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"go release"}],"internal_chat_message_metadata_passthrough":{"k":"v"}}],` +
	`"commands":{"search_query":[{"q":"go 1.26 release","recency":7}],"open":[{"ref_id":"https://go.dev/dl/"}],"response_length":"short"},` +
	`"settings":{"allowed_callers":["direct"],"external_web_access":false},"max_output_tokens":10000}`

// codexSearchAnswer is the captured answer shape, encrypted_output included.
const codexSearchAnswer = `{"output":"Go 1.26 citeturn0search0 [wordlim: 40]","encrypted_output":"gAAAAB-opaque==","results":[{"type":"text_result","domain":"go.dev","ref_id":"turn0search0","title":"Go","url":"https://go.dev/","snippet":"s"}]}`

const codexSearchNotSetUp = "Web search is not set up for this token."

// newCodexSearchE2E is the subscription-images harness plus a Responses row for
// gpt-6.2-sol on the same account, with the token's search mode set.
func newCodexSearchE2E(t *testing.T, mode string) *copilotDispatchE2E {
	t.Helper()
	e := newOpenAISubscriptionImagesE2E(t)
	ctx := context.Background()
	if err := e.routes.SetVendorAccountModels(ctx, openAIImagesAccountID, []routing.VendorAccountModel{
		{AccountID: openAIImagesAccountID, GatewayModel: codexSearchModel, UpstreamModel: codexSearchModel, APIFlavor: routing.APIFlavorOpenAI, Endpoints: []string{routing.CopilotEndpointResponses}},
	}); err != nil {
		t.Fatal(err)
	}
	store := e.srv.Tokens.(*auth.TokenStore)
	tok, ok := store.LookupBearer("Bearer " + vaOwnerSecret)
	if !ok {
		t.Fatal("owner token not found")
	}
	tok.CodexSearchMode = mode
	store.UpdateToken(tok)
	e.up.setReply(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, codexSearchAnswer)
	})
	return e
}

func requireNotSetUp(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
	}
	var got codexSearchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	if got.Output != codexSearchNotSetUp || got.Results == nil || len(got.Results) != 0 {
		t.Fatalf("body = %s, want the not-set-up output with empty results", rec.Body.String())
	}
}

func TestCodexSearchAutoSubscriptionRelaysToVendor(t *testing.T) {
	e := newCodexSearchE2E(t, "auto")
	rec := e.post(t, "/v1/alpha/search", codexSearchBody, map[string]string{
		"x-codex-turn-metadata":        "meta",
		"x-openai-actor-authorization": "actor",
		"version":                      "0.177.4",
		"Cookie":                       "session=1",
		"originator":                   "client-forged",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s", rec.Code, rec.Body.String())
	}
	call := onlyCall(t, e)
	if call.path != "/backend-api/codex/alpha/search" {
		t.Fatalf("upstream path = %q", call.path)
	}
	if got := call.header.Get("Authorization"); got != "Bearer "+openAIImagesBearer {
		t.Fatalf("Authorization = %q, want the account's bearer", got)
	}
	if got := call.header.Get("Chatgpt-Account-Id"); got != openAIImagesChatGPTID {
		t.Fatalf("chatgpt-account-id = %q", got)
	}
	for _, name := range []string{"X-Codex-Turn-Metadata", "X-Openai-Actor-Authorization", "Cookie", "Version"} {
		if v := call.header.Values(name); len(v) != 0 {
			t.Errorf("client header %s reached the upstream: %q", name, v)
		}
	}
	if got := call.header.Get("Originator"); got != "codex_cli_rs" {
		t.Fatalf("originator = %q, want the gateway's", got)
	}
	requireJSONEqual(t, "upstream body", call.body, codexSearchBody)
	if rec.Body.String() != codexSearchAnswer {
		t.Fatalf("client body = %s, want the upstream's bytes (encrypted_output included)", rec.Body.String())
	}
}

func TestCodexSearchVendorModeRelaysToVendor(t *testing.T) {
	e := newCodexSearchE2E(t, "vendor")
	if rec := e.post(t, "/v1/alpha/search", codexSearchBody, nil); rec.Code != http.StatusOK || rec.Body.String() != codexSearchAnswer {
		t.Fatalf("status = %d body = %.300s", rec.Code, rec.Body.String())
	}
	if got := len(e.up.requests()); got != 1 {
		t.Fatalf("upstream requests = %d, want 1", got)
	}
}

// R1: every resolution failure answers from the gateway path, never an
// inference error, and never reaches the vendor.
func TestCodexSearchResolutionFailureFallsToGateway(t *testing.T) {
	for _, tc := range []struct{ name, mode, body string }{
		{"auto unknown model", "auto", `{"model":"no-such-model","commands":{"search_query":[{"q":"x"}]}}`},
		{"vendor unknown model", "vendor", `{"model":"no-such-model","commands":{"search_query":[{"q":"x"}]}}`},
		{"auto no model", "auto", `{"commands":{"search_query":[{"q":"x"}]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCodexSearchE2E(t, tc.mode)
			requireNotSetUp(t, e.post(t, "/v1/alpha/search", tc.body, nil))
			if got := len(e.up.requests()); got != 0 {
				t.Fatalf("upstream requests = %d, want 0", got)
			}
		})
	}
}

// R2: gateway never resolves and never relays, even for a subscription model.
func TestCodexSearchGatewayModeSkipsVendor(t *testing.T) {
	e := newCodexSearchE2E(t, "gateway")
	requireNotSetUp(t, e.post(t, "/v1/alpha/search", codexSearchBody, nil))
	if got := len(e.up.requests()); got != 0 {
		t.Fatalf("upstream requests = %d, want 0", got)
	}
}

func TestCodexSearchOffAnswersWithoutUpstream(t *testing.T) {
	e := newCodexSearchE2E(t, "off")
	rec := e.post(t, "/v1/alpha/search", codexSearchBody, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	requireJSONEqual(t, "off body", rec.Body.Bytes(), `{"output":"Web search is switched off for this token.","results":[]}`)
	if got := len(e.up.requests()); got != 0 {
		t.Fatalf("upstream requests = %d, want 0", got)
	}
}

func TestCodexSearchMalformedJSONIs400(t *testing.T) {
	e := newCodexSearchE2E(t, "auto")
	if rec := e.post(t, "/v1/alpha/search", `{"model":`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestCodexSearchRequiresScope(t *testing.T) {
	e := newCodexSearchE2E(t, "auto")
	store := e.srv.Tokens.(*auth.TokenStore)
	tok, _ := store.LookupBearer("Bearer " + vaOwnerSecret)
	tok.Scopes = []string{"portal:read"}
	store.UpdateToken(tok)
	if rec := e.post(t, "/v1/alpha/search", codexSearchBody, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if got := len(e.up.requests()); got != 0 {
		t.Fatalf("upstream requests = %d, want 0", got)
	}
}

func TestCodexSearchRoutesAlias(t *testing.T) {
	e := newCodexSearchE2E(t, "auto")
	if rec := e.post(t, "/openai/v1/alpha/search", codexSearchBody, nil); rec.Code != http.StatusOK || rec.Body.String() != codexSearchAnswer {
		t.Fatalf("status = %d body = %.200s", rec.Code, rec.Body.String())
	}
}

func TestCodexSearchVendorKeepsAccountSnapshotAndRowIsTokenless(t *testing.T) {
	e := newCodexSearchE2E(t, "auto")
	// A search answer that did carry a limit family must still not feed the snapshot.
	e.up.setReply(func(w http.ResponseWriter, _ *http.Request) {
		h := w.Header()
		h.Set("Content-Type", "application/json")
		h.Set("x-codex-primary-used-percent", "99")
		h.Set("x-codex-primary-window-minutes", "300")
		_, _ = io.WriteString(w, codexSearchAnswer)
	})
	ctx := context.Background()
	if err := e.routes.UpsertVendorAccountUsage(ctx, routing.VendorAccountUsage{
		AccountID: openAIImagesAccountID, FiveHourPct: 40, WeeklyPct: 20, SpendUsedPct: -1, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if rec := e.post(t, "/v1/alpha/search", codexSearchBody, nil); rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	got, found, err := e.routes.VendorAccountUsageByID(ctx, openAIImagesAccountID)
	if err != nil || !found {
		t.Fatalf("snapshot read: found=%v err=%v", found, err)
	}
	if got.FiveHourPct != 40 || got.WeeklyPct != 20 {
		t.Fatalf("snapshot = %v%% / %v%%, want 40 / 20 untouched", got.FiveHourPct, got.WeeklyPct)
	}
	ev := lastUsageEvent(t, e.srv)
	if ev.AccountID != openAIImagesAccountID || ev.Status != "success" || ev.Provider != routing.ProviderVendorOpenAISubscription {
		t.Fatalf("usage row = %+v, want a success on the vendor account", ev)
	}
	if ev.InputTokens != 0 || ev.OutputTokens != 0 || ev.TotalTokens != 0 {
		t.Fatalf("row carries tokens %d/%d/%d, want none", ev.InputTokens, ev.OutputTokens, ev.TotalTokens)
	}
	if ev.ProviderPath != "/alpha/search" || ev.ReqPath != "/v1/alpha/search" {
		t.Fatalf("paths = %q / %q", ev.ReqPath, ev.ProviderPath)
	}
	if ev.VendorWindowPct != -1 {
		t.Fatalf("row window reading = %v, want unknown (-1)", ev.VendorWindowPct)
	}
}

// limitOwner lets usr_va_a one request per hour, so the second one is refused.
func limitOwner(e *copilotDispatchE2E) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	store := newFakePrincipalStore()
	store.setConfig(Principal{Type: routing.PrincipalTypeUser, ID: "usr_va_a"}, routing.LimitConfig{RateRequests: 1, RateWindowSeconds: 3600})
	e.srv.Limiter = NewPrincipalLimiter(store, PrincipalLimiterOptions{Now: clockAt(&now)})
}

func requireLimitAnswer(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
	}
	var got codexSearchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	if !strings.HasPrefix(got.Output, codexSearchLimitText) || len(got.Results) != 0 {
		t.Fatalf("body = %s, want the usage-limit output", rec.Body.String())
	}
}

// I1: a principal at its limit cannot keep searching, on any path.
func TestCodexSearchPrincipalLimitBoundsEveryPath(t *testing.T) {
	for _, tc := range []struct {
		mode      string
		firstCall int
	}{{"gateway", 0}, {"auto", 1}} {
		t.Run(tc.mode, func(t *testing.T) {
			e := newCodexSearchE2E(t, tc.mode)
			limitOwner(e)
			if rec := e.post(t, "/v1/alpha/search", codexSearchBody, nil); rec.Code != http.StatusOK {
				t.Fatalf("first status = %d", rec.Code)
			}
			requireLimitAnswer(t, e.post(t, "/v1/alpha/search", codexSearchBody, nil))
			if got := len(e.up.requests()); got != tc.firstCall {
				t.Fatalf("upstream requests = %d, want %d (the refused one makes none)", got, tc.firstCall)
			}
		})
	}
}

// I2: the decision resolve checks only; it must not mark a dispatch to the
// local application, and a local model never reaches the vendor.
func TestCodexSearchLocalModelFallsToGatewayWithoutDispatchMark(t *testing.T) {
	for _, mode := range []string{"auto", "vendor"} {
		t.Run(mode, func(t *testing.T) {
			e := newCodexSearchE2E(t, mode)
			seedWindowsLocalModel(t, e.routes, routing.EndpointModeTranslate)
			e.srv.LoadedModels = NewLoadedModelRegistry()
			e.srv.LoadedModels.SetGatewayProbe("app-local", []string{"another-model"})
			requireNotSetUp(t, e.post(t, "/v1/alpha/search", withModel(t, codexSearchBody, windowsLocalModel), nil))
			if got := len(e.up.requests()); got != 0 {
				t.Fatalf("upstream requests = %d, want 0", got)
			}
			e.srv.LoadedModels.mu.RLock()
			marked := len(e.srv.LoadedModels.dispatchedAt)
			e.srv.LoadedModels.mu.RUnlock()
			if marked != 0 {
				t.Fatalf("a dispatch to the local application was marked by a decision-only resolve")
			}
		})
	}
}

// I3: the vendor call is not cut by the server's write deadline.
type searchDeadlineRecorder struct {
	*httptest.ResponseRecorder
	write, read []time.Time
}

func (d *searchDeadlineRecorder) SetWriteDeadline(t time.Time) error {
	d.write = append(d.write, t)
	return nil
}

func (d *searchDeadlineRecorder) SetReadDeadline(t time.Time) error {
	d.read = append(d.read, t)
	return nil
}

func TestCodexSearchLiftsDeadlines(t *testing.T) {
	e := newCodexSearchE2E(t, "auto")
	req := httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(codexSearchBody))
	req.Header.Set("Authorization", "Bearer "+vaOwnerSecret)
	w := &searchDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	e.srv.ServeHTTP(w, req)
	if len(w.write) == 0 || !w.write[0].IsZero() {
		t.Fatalf("write deadlines = %v, want the first one cleared", w.write)
	}
}

// I4: a vendor refusal or failure is never relayed; the gateway answers, and the
// failure is recorded.
func TestCodexSearchVendorFailureFallsToGateway(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusUnauthorized, http.StatusBadGateway} {
		e := newCodexSearchE2E(t, "auto")
		e.up.setReply(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":{"message":"vendor says no"}}`)
		})
		rec := e.post(t, "/v1/alpha/search", codexSearchBody, nil)
		requireNotSetUp(t, rec)
		if strings.Contains(rec.Body.String(), "vendor says no") {
			t.Fatalf("status %d: the vendor's error body reached Codex", status)
		}
		ev := lastUsageEvent(t, e.srv)
		if ev.Status != "error" || ev.HTTPStatus != status || ev.AccountID != openAIImagesAccountID {
			t.Fatalf("status %d: usage row = %+v, want an error row with that status on the vendor account", status, ev)
		}
	}
}

// I5: the body is not capped at 1 MiB (web.run can carry an image).
func TestCodexSearchBodyIsNotCapped(t *testing.T) {
	e := newCodexSearchE2E(t, "auto")
	big := strings.Replace(codexSearchBody, `"id":"call_1"`, `"id":"`+strings.Repeat("a", 2<<20)+`"`, 1)
	if rec := e.post(t, "/v1/alpha/search", big, nil); rec.Code != http.StatusOK || rec.Body.String() != codexSearchAnswer {
		t.Fatalf("status = %d body = %.200s", rec.Code, rec.Body.String())
	}
	if got := len(e.up.requests()); got != 1 {
		t.Fatalf("upstream requests = %d, want 1", got)
	}
}

// A token whose vendor access excludes the subscription account never reaches it.
func TestCodexSearchVendorAccessExcludedFallsToGateway(t *testing.T) {
	e := newCodexSearchE2E(t, "auto")
	store := e.srv.Tokens.(*auth.TokenStore)
	tok, _ := store.LookupBearer("Bearer " + vaOwnerSecret)
	tok.VendorAccess = auth.VendorAccess{}
	store.UpdateToken(tok)
	requireNotSetUp(t, e.post(t, "/v1/alpha/search", codexSearchBody, nil))
	if got := len(e.up.requests()); got != 0 {
		t.Fatalf("upstream requests = %d, want 0", got)
	}
}

// A service token whose allowlist excludes the search model never reaches it.
func TestCodexSearchAllowlistExcludedFallsToGateway(t *testing.T) {
	e := newCodexSearchE2E(t, "auto")
	store := e.srv.Tokens.(*auth.TokenStore)
	tok, _ := store.LookupBearer("Bearer " + vaOwnerSecret)
	tok.Kind, tok.ServiceID, tok.AllowedModels = "service", "svc_search", []string{"some-other-model"}
	store.UpdateToken(tok)
	requireNotSetUp(t, e.post(t, "/v1/alpha/search", codexSearchBody, nil))
	if got := len(e.up.requests()); got != 0 {
		t.Fatalf("upstream requests = %d, want 0", got)
	}
}

// A vendor 2xx whose body is cut off mid-transfer is a failed call: the gateway
// answers instead of relaying half a document.
func TestCodexSearchVendorTruncatedBodyFallsToGateway(t *testing.T) {
	e := newCodexSearchE2E(t, "auto")
	e.up.setReply(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(codexSearchAnswer)))
		_, _ = io.WriteString(w, codexSearchAnswer[:len(codexSearchAnswer)/2])
		// Returning with the declared length unmet makes the server drop the connection.
	})
	rec := e.post(t, "/v1/alpha/search", codexSearchBody, nil)
	requireNotSetUp(t, rec)
	if ev := lastUsageEvent(t, e.srv); ev.Status != "error" {
		t.Fatalf("usage row = %+v, want the cut transfer recorded as an error", ev)
	}
}

// The held vendor answer is bounded: a 2xx larger than the cap is not buffered
// without end, and falls to the gateway search.
func TestCodexSearchVendorAnswerOverCapFallsToGateway(t *testing.T) {
	e := newCodexSearchE2E(t, "auto")
	big := `{"output":"` + strings.Repeat("a", heldResponseCap+1) + `","results":[]}`
	e.up.setReply(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, big)
	})
	logs := captureLogs(t)
	requireNotSetUp(t, e.post(t, "/v1/alpha/search", codexSearchBody, nil))
	// The vendor attempt is recorded as what it was, an oversize upstream answer,
	// not as a copy error (which reads as the client going away) and not at
	// error level.
	if ev := lastUsageEvent(t, e.srv); ev.Status != "error" || ev.ErrorCode != "provider.response_too_large" {
		t.Fatalf("usage row = %+v, want an error row with provider.response_too_large", ev)
	}
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("an oversize vendor answer logged at error level: %s", logs.String())
	}
}

func TestHeldResponseWriterCap(t *testing.T) {
	h := &heldResponseWriter{h: http.Header{}, status: http.StatusOK}
	if n, err := h.Write(make([]byte, heldResponseCap)); err != nil || n != heldResponseCap || h.overflowed {
		t.Fatalf("a write up to the cap = %d, %v, overflowed %v; want it accepted", n, err, h.overflowed)
	}
	if _, err := h.Write([]byte{1}); err == nil || !h.overflowed {
		t.Fatalf("a write past the cap: err = %v, overflowed %v; want an error and the flag", err, h.overflowed)
	}
	if h.body.Len() > heldResponseCap {
		t.Fatalf("buffer holds %d bytes, want at most the cap", h.body.Len())
	}
}
