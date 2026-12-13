// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"sync/atomic"
	"testing"
	"time"
)

// TestCopilotTargetGetsNoBearerBeforeHostSubstitution: until the dispatch layer
// substitutes the account's API host, a Copilot target must never carry the
// Copilot bearer, so it cannot reach a default vendor host with it. Even a
// target pointed at a live server (as a misrouted one would be) sends nothing
// credentialed, and the empty-endpoint target the router builds is refused.
func TestCopilotTargetGetsNoBearerBeforeHostSubstitution(t *testing.T) {
	ts := staleCopilotTokens()
	ts.ExpiresAt = time.Now().Add(20 * time.Minute) // fresh: resolveSubscriptionBearer would serve it
	s, _ := newCopilotRefreshServer(t, ts, newCopilotExchangeEndpoint(t, http.StatusInternalServerError, `{}`).endpoints())

	var requests, bearers int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		if r.Header.Get("Authorization") != "" {
			atomic.AddInt32(&bearers, 1)
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer up.Close()

	target := routing.Target{
		Provider: routing.ProviderVendorOpenAI, Model: "m", Subscription: true, Vendor: routing.VendorGitHubCopilot,
		VendorAccountID: "acc_cp", OpenAIPathPrefix: routing.OpenAIPathPrefixNone, Timeout: 5 * time.Second,
		ExtraHeaders: routing.CopilotStaticHeaders(),
	}
	ctx := s.upstreamAuthCtx(context.Background(), target)
	if auth, ok := provider.UpstreamAuthFrom(ctx); ok && auth.Token != "" {
		t.Fatalf("a Copilot target carries a bearer on the context: %+v", auth)
	}
	req := inference.Request{Model: "m", Messages: []inference.Message{{Role: inference.RoleUser, Content: []inference.ContentPart{{Type: inference.ContentText, Text: "hi"}}}}}
	client := provider.NewOpenAICompatibleClient(up.Client())

	// The router's own target (empty endpoint): refused, nothing sent anywhere.
	if _, err := client.Complete(ctx, target, req); err == nil {
		t.Fatal("a Copilot target with no host was served")
	}
	// A target aimed at a real server still gets no bearer.
	target.Endpoint = up.URL
	_, _ = client.Complete(s.upstreamAuthCtx(context.Background(), target), target, req)
	if n := atomic.LoadInt32(&bearers); n != 0 {
		t.Fatalf("upstream saw %d request(s) with an Authorization header", n)
	}
}
