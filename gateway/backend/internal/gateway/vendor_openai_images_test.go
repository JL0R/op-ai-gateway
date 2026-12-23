// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"op-ai-gateway/internal/vendorauth"
	"strings"
	"testing"
	"time"
)

const (
	openAIImagesAccountID = "acc_oai_images"
	openAIImagesBearer    = "oai-images-access-DO-NOT-ECHO"
	openAIImagesChatGPTID = "acct-oai-images"
)

// openAIImagesB64 stands in for the (truncated) image of the captured generation.
var openAIImagesB64 = strings.Repeat("iVBORw0KGgoAAAANSUhEUgAA", 400)

// openAIImagesAnswer is the captured generation shape (design 2.3): data first,
// usage last, one data item carrying generation_id and encrypted_edit_state.
var openAIImagesAnswer = `{"created":1798018654,"background":"opaque","data":[{"b64_json":"` + openAIImagesB64 +
	`","generation_id":"8059e415-793b-4e66-8749-c63b3f3d7cb9","encrypted_edit_state":"gAAAAB-opaque_state=="}],` +
	`"model":"gpt-image-2-codex","output_format":"png","quality":"low","safety_identifier":null,"size":"1254x1254",` +
	`"usage":{"input_tokens":41,"input_tokens_details":{"image_tokens":0,"text_tokens":41},"output_tokens":515,"output_tokens_details":{"image_tokens":515,"text_tokens":0},"total_tokens":556}}`

// openAIImagesCodexBody is Codex's generation request.
const openAIImagesCodexBody = `{"prompt":"a lighthouse at dusk","background":"opaque","model":"gpt-image-2","quality":"auto","size":"auto"}`

// newOpenAISubscriptionImagesE2E is a real *Server whose resolver finds the
// owner's OpenAI subscription account with its gpt-image-2 row, and whose
// provider clients reach the ChatGPT-backend stand-in through the redirecting
// transport. The owner's token opts in to usage limits (send_usage_limits).
func newOpenAISubscriptionImagesE2E(t *testing.T) *copilotDispatchE2E {
	t.Helper()
	up := newCopilotUpstream(t)
	stubURL, err := url.Parse(up.srv.URL)
	if err != nil {
		t.Fatalf("parse stub URL: %v", err)
	}
	client := &http.Client{Transport: dialRecordingTransport{stub: stubURL}}
	srv, routes, _ := newVendorAccountSettingsTestServer(t, true)
	cipher := newDispatchCipher(t)
	srv.Cipher = cipher
	srv.Provider = provider.NewMultiplexer(map[string]provider.Client{
		routing.ProviderVendorOpenAISubscription: provider.NewOpenAIResponsesClient(client),
		routing.ProviderVendorOpenAI:             provider.NewOpenAICompatibleClient(client),
	}, provider.NewMock())

	sealed, err := vendorauth.SealTokenSet(cipher, false, vendorauth.TokenSet{
		AccessToken: openAIImagesBearer, RefreshToken: "oai-refresh", ExpiresAt: time.Now().Add(time.Hour),
		AccountID: openAIImagesChatGPTID, PlanType: "business",
	})
	if err != nil {
		t.Fatalf("SealTokenSet: %v", err)
	}
	now := time.Now().UTC()
	ctx := context.Background()
	if err := routes.CreateVendorAccount(ctx, routing.VendorAccount{
		ID: openAIImagesAccountID, OwnerUserID: "usr_va_a", Vendor: routing.VendorOpenAI, AuthType: routing.VendorAuthSubscription,
		Name: "ChatGPT", Status: routing.VendorAccountStatusActive, OAuthTokens: sealed, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateVendorAccount: %v", err)
	}
	if err := routes.SetVendorAccountModels(ctx, openAIImagesAccountID, []routing.VendorAccountModel{{
		AccountID: openAIImagesAccountID, GatewayModel: routing.OpenAISubscriptionImageModel, UpstreamModel: routing.OpenAISubscriptionImageModel,
		APIFlavor: routing.APIFlavorOpenAI, Endpoints: []string{routing.CopilotEndpointImagesGenerations, routing.CopilotEndpointImagesEdits},
	}}); err != nil {
		t.Fatalf("SetVendorAccountModels: %v", err)
	}
	enableVendorAccountsFlag(t, srv)
	store := srv.Tokens.(*auth.TokenStore)
	tok, ok := store.LookupBearer("Bearer " + vaOwnerSecret)
	if !ok {
		t.Fatal("owner token not found")
	}
	tok.SendUsageLimits = true
	store.UpdateToken(tok)
	return &copilotDispatchE2E{srv: srv, routes: routes, up: up}
}

// openAIImagesReply answers like the ChatGPT backend's generation endpoint,
// with the Codex limit family a real answer carries.
func openAIImagesReply(w http.ResponseWriter, _ *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("x-codex-active-limit", "imagegen_premium")
	h.Set("x-codex-plan-type", "business")
	h.Set("x-codex-primary-used-percent", "7")
	h.Set("x-codex-primary-window-minutes", "300")
	h.Set("x-codex-secondary-used-percent", "3")
	h.Set("x-codex-secondary-window-minutes", "10080")
	h.Set("x-codex-imagegen-request-id", "bb58b647-a025-48fe-b864-5586689eba19")
	_, _ = io.WriteString(w, openAIImagesAnswer)
}

func TestOpenAISubscriptionImageGenerationRelay(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	e.up.setReply(openAIImagesReply)
	rec := e.post(t, "/v1/images/generations", openAIImagesCodexBody, map[string]string{
		"x-codex-image-turn-id":         "turn-1",
		"x-codex-turn-metadata":         "meta",
		"x-openai-actor-authorization":  "actor",
		"version":                       "0.177.4",
		"originator":                    "client-forged",
		"Cookie":                        "session=1",
		"x-codex-beta-features":         "x",
		"Openai-Beta":                   "client-beta",
		"Chatgpt-Account-Id":            "client-forged",
		"X-Codex-Installation-Id":       "inst",
		"x-client-request-id":           "req",
		"x-codex-parent-thread-id":      "p",
		"x-openai-subagent":             "s",
		"x-codex-window-id":             "w",
		"x-openai-memgen-request":       "m",
		"x-responsesapi-include-timing": "t",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
	}
	call := onlyCall(t, e)
	if call.path != "/backend-api/codex/images/generations" {
		t.Fatalf("upstream path = %q, want /backend-api/codex/images/generations", call.path)
	}
	if got := call.header.Get("Authorization"); got != "Bearer "+openAIImagesBearer {
		t.Fatalf("Authorization = %q, want the account's bearer", got)
	}
	if got := call.header.Get("Chatgpt-Account-Id"); got != openAIImagesChatGPTID {
		t.Fatalf("chatgpt-account-id = %q, want %q", got, openAIImagesChatGPTID)
	}
	if got := call.header.Get("Originator"); got != "codex_cli_rs" {
		t.Fatalf("originator = %q, want codex_cli_rs", got)
	}
	for _, name := range []string{"X-Codex-Image-Turn-Id", "X-Codex-Turn-Metadata", "X-Openai-Actor-Authorization", "Cookie", "Version"} {
		if v := call.header.Values(name); len(v) != 0 {
			t.Errorf("client header %s reached the upstream: %q", name, v)
		}
	}
	// The gateway's own Openai-Beta wins over the client's.
	if got := call.header.Get("Openai-Beta"); got != "responses=experimental" {
		t.Fatalf("Openai-Beta = %q, want the gateway's responses=experimental", got)
	}
	requireJSONEqual(t, "upstream body", call.body, openAIImagesCodexBody)
	if rec.Body.String() != openAIImagesAnswer {
		t.Fatal("client body is not the upstream's bytes (data[0].b64_json, generation_id, encrypted_edit_state must pass through)")
	}
}

// TestOpenAISubscriptionImageUsageRow: one image, attributed to the vendor
// account, and no token column (ADR-041(b): the backend's usage tokens are not
// recorded on an image row, exactly like Copilot's).
func TestOpenAISubscriptionImageUsageRow(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	e := newOpenAISubscriptionImagesE2E(t)
	e.up.setReply(openAIImagesReply)
	if rec := e.post(t, "/v1/images/generations", openAIImagesCodexBody, nil); rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s", rec.Code, rec.Body.String())
	}
	ev := lastUsageEvent(t, e.srv)
	if ev.AccountID != openAIImagesAccountID || ev.Status != "success" || ev.Provider != routing.ProviderVendorOpenAISubscription {
		t.Fatalf("usage row = %+v, want a success on the vendor account", ev)
	}
	if ev.BillingUnit != usage.BillingUnitImage || ev.BillingQuantity != 1 {
		t.Fatalf("billing = %q x %v, want image x 1", ev.BillingUnit, ev.BillingQuantity)
	}
	if ev.InputTokens != 0 || ev.OutputTokens != 0 || ev.TotalTokens != 0 {
		t.Fatalf("image row carries tokens %d/%d/%d, want none", ev.InputTokens, ev.OutputTokens, ev.TotalTokens)
	}
	if err := usage.ValidateBillingXOR(ev); err != nil {
		t.Fatalf("billing XOR: %v", err)
	}
	if strings.Contains(logs.String(), "billing contract violated") {
		t.Fatalf("a billing-contract violation was logged: %s", logs.String())
	}
}

// TestOpenAISubscriptionImageKeepsAccountSnapshot: the image answer's Codex
// limit headers describe the image family (imagegen_premium), not the account's
// Responses windows, so they must not overwrite the stored snapshot.
func TestOpenAISubscriptionImageKeepsAccountSnapshot(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	e.up.setReply(openAIImagesReply)
	ctx := context.Background()
	if err := e.routes.UpsertVendorAccountUsage(ctx, routing.VendorAccountUsage{
		AccountID: openAIImagesAccountID, FiveHourPct: 40, WeeklyPct: 20, SpendUsedPct: -1, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if rec := e.post(t, "/v1/images/generations", openAIImagesCodexBody, nil); rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s", rec.Code, rec.Body.String())
	}
	got, found, err := e.routes.VendorAccountUsageByID(ctx, openAIImagesAccountID)
	if err != nil || !found {
		t.Fatalf("snapshot read: found=%v err=%v", found, err)
	}
	if got.FiveHourPct != 40 || got.WeeklyPct != 20 {
		t.Fatalf("snapshot = %v%% / %v%%, want the stored 40 / 20 untouched", got.FiveHourPct, got.WeeklyPct)
	}
}

func TestOpenAISubscriptionImageLimitHeadersReachClient(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	e.up.setReply(openAIImagesReply)
	rec := e.post(t, "/v1/images/generations", openAIImagesCodexBody, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s", rec.Code, rec.Body.String())
	}
	h := rec.Result().Header
	if h.Get("x-codex-active-limit") != "imagegen_premium" || h.Get("x-codex-primary-used-percent") != "7" {
		t.Fatalf("client limit headers = %v, want the upstream's imagegen_premium family", h)
	}
	if h.Get("x-oai-request-id") != "" || h.Get("Set-Cookie") != "" {
		t.Fatalf("a non-limit upstream header leaked: %v", h)
	}
}

func TestOpenAISubscriptionImageUpstreamError(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	e.up.setReply(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"You have hit your image limit.","type":"usage_limit_reached","code":"rate_limit_exceeded"}}`)
	})
	rec := e.post(t, "/v1/images/generations", openAIImagesCodexBody, nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d body = %s, want 429", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"error"`) || !strings.Contains(rec.Body.String(), "image limit") {
		t.Fatalf("client body = %s, want the OpenAI-shaped error", rec.Body.String())
	}
	ev := lastUsageEvent(t, e.srv)
	if ev.AccountID != openAIImagesAccountID || ev.Status != "error" || ev.BillingUnit != usage.BillingUnitImage || ev.BillingQuantity != 0 {
		t.Fatalf("usage row = %+v, want an image error row, quantity 0", ev)
	}
}
