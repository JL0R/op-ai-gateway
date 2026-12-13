// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"net/http"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/vendorauth"
	"reflect"
	"sort"
	"testing"
	"time"
)

// copilotModelsFixture mirrors the vendorauth discovery fixture: seven models are
// kept (chat, decisions, image), the rest filtered out.
const copilotDiscoveryFixture = `{"data":[
 {"id":"claude-sonnet-5.5","name":"Claude Sonnet 5.5","capabilities":{"type":"chat"},"supported_endpoints":["/v1/messages","/chat/completions"]},
 {"id":"gpt-5.3-codex","name":"GPT-5.3 Codex","capabilities":{"type":"chat"},"supported_endpoints":["/responses","ws:/responses"]},
 {"id":"gemini-4-hydrogen","name":"Gemini 4 Hydrogen","capabilities":{"type":"chat"},"supported_endpoints":["/chat/completions"]},
 {"id":"gpt-6-luna-decisions","name":"GPT-6 Luna Decisions","capabilities":{"type":"decisions"},"supported_endpoints":["/v1/decisions"]},
 {"id":"microsoft-decision-1-1","name":"Microsoft Decision 1.1","capabilities":{"type":"decisions"},"supported_endpoints":["/v1/systemone"]},
 {"id":"gpt-image-2.5-flare","name":"GPT Image 2.5 Flare","capabilities":{"type":"image"},"supported_endpoints":["/v1/images/generations","/v1/images/edits"]},
 {"id":"claude-opus-5","name":"Claude Opus 5","capabilities":{"type":"chat"},"supported_endpoints":["/v1/messages"]},
 {"id":"text-embedding-3-small","name":"Embedding","capabilities":{"type":"embeddings"},"supported_endpoints":["/embeddings"]},
 {"id":"disabled-model","name":"Disabled","capabilities":{"type":"chat"},"policy":{"state":"disabled"},"supported_endpoints":["/chat/completions"]}
]}`

func connectedCopilotAccount(t *testing.T, svc *Service, routeStore *routing.MemoryStore, prefix string) VendorAccountDTO {
	t.Helper()
	acc := createTestVendorAccount(t, svc, ownerToken(), CreateVendorAccountRequest{
		Vendor: routing.VendorGitHubCopilot, AuthType: routing.VendorAuthSubscription, Name: "Copilot", ModelPrefix: prefix,
	})
	setDiscoveryTokens(t, svc, routeStore, acc.ID, vendorauth.TokenSet{
		GitHubToken: copilotTestGitHubToken, AccessToken: copilotTestBearer, APIHost: copilotTestAPIHost,
		ExpiresAt: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
	})
	return acc
}

func TestCopilotDiscoveryWritesEndpoints(t *testing.T) {
	svc, routeStore, stub := newCopilotConnectTestService(t)
	stub.mu.Lock()
	stub.modelsBody = copilotDiscoveryFixture
	stub.mu.Unlock()
	acc := connectedCopilotAccount(t, svc, routeStore, "cp/")

	_, res, err := svc.RefreshVendorAccountModels(context.Background(), ownerToken(), acc.ID)
	if err != nil || res.Status != VendorRefreshOK || res.Discovered != 7 {
		t.Fatalf("refresh = %+v, %v, want ok / 7", res, err)
	}
	rows := storedModels(t, routeStore, acc.ID)
	type want struct {
		flavor string
		eps    []string
	}
	wants := map[string]want{
		"claude-sonnet-5.5":      {"anthropic", []string{"/v1/messages", "/chat/completions"}},
		"gpt-5.3-codex":          {"openai_responses", []string{"/responses"}},
		"gemini-4-hydrogen":      {"openai", []string{"/chat/completions"}},
		"gpt-6-luna-decisions":   {"decisions", []string{"/v1/decisions"}},
		"microsoft-decision-1-1": {"decisions", []string{"/v1/systemone"}},
		"gpt-image-2.5-flare":    {"openai_images", []string{"/v1/images/generations", "/v1/images/edits"}},
		"claude-opus-5":          {"anthropic", []string{"/v1/messages"}},
	}
	if len(rows) != len(wants) {
		t.Fatalf("rows = %+v, want %d", rows, len(wants))
	}
	var got []string
	for _, r := range rows {
		w, ok := wants[r.UpstreamModel]
		if !ok {
			t.Fatalf("unexpected row %+v", r)
		}
		if r.GatewayModel != "cp/"+r.UpstreamModel || r.APIFlavor != w.flavor || !reflect.DeepEqual(r.Endpoints, w.eps) {
			t.Errorf("row %+v, want gateway cp/%s flavor %s endpoints %v", r, r.UpstreamModel, w.flavor, w.eps)
		}
		got = append(got, r.GatewayModel)
	}
	sort.Strings(got)
	if got[0] != "cp/claude-opus-5" {
		t.Errorf("gateway models = %v", got)
	}
}

func TestCopilotDiscoveryEmptyKeepsOldRows(t *testing.T) {
	svc, routeStore, stub := newCopilotConnectTestService(t)
	stub.mu.Lock()
	stub.modelsBody = copilotDiscoveryFixture
	stub.mu.Unlock()
	acc := connectedCopilotAccount(t, svc, routeStore, "cp/")
	if _, res, err := svc.RefreshVendorAccountModels(context.Background(), ownerToken(), acc.ID); err != nil || res.Status != VendorRefreshOK {
		t.Fatalf("first refresh = %+v, %v", res, err)
	}
	before := storedModels(t, routeStore, acc.ID)

	stub.mu.Lock()
	stub.modelsBody = `{"data":[]}`
	stub.mu.Unlock()
	_, res, err := svc.RefreshVendorAccountModels(context.Background(), ownerToken(), acc.ID)
	if err != nil || res.Status == VendorRefreshOK {
		t.Fatalf("empty refresh = %+v, %v, want not ok", res, err)
	}
	if after := storedModels(t, routeStore, acc.ID); !reflect.DeepEqual(before, after) {
		t.Fatalf("rows changed on an unverifiable discovery:\nbefore %+v\nafter  %+v", before, after)
	}
}

func TestCopilotUsagePullWritesSnapshot(t *testing.T) {
	svc, routeStore, _ := newCopilotConnectTestService(t)
	fake := installFakeVendorDiscoverers(svc)
	fake.okUsage(vendorauth.OpenAISubscriptionUsage{FiveHourPct: -1, WeeklyPct: -1, SpendUsedPct: -1})
	var githubToken string
	svc.vendorDiscovery.discoverers.CopilotUsage = func(_ context.Context, _ *http.Client, _ vendorauth.CopilotEndpoints, _ vendorauth.CopilotHeaders, token string) (vendorauth.OpenAISubscriptionUsage, vendorauth.DiscoveryStatus) {
		githubToken = token
		return vendorauth.OpenAISubscriptionUsage{
			FiveHourPct: -1, WeeklyPct: -1, SpendUsedPct: 5, SpendUnit: "credits", SpendLimit: "1900",
			SpendUsed: "95", SpendRemaining: "1805", Overage: "permitted", OverageUsed: "3",
		}, vendorauth.DiscoveryOK
	}
	acc := connectedCopilotAccount(t, svc, routeStore, "cp/")
	row, _ := routeStore.VendorAccountByID(context.Background(), acc.ID)
	if !hasActiveVendorUsagePull(row) {
		t.Fatal("hasActiveVendorUsagePull(copilot) = false")
	}
	fake.reset()

	_, res, err := svc.RefreshVendorAccountUsage(context.Background(), ownerToken(), acc.ID, 0)
	if err != nil || res.Status != VendorUsageRefreshOK {
		t.Fatalf("usage refresh = %+v, %v, want ok", res, err)
	}
	fake.requireNoUsageCalls(t, "for a Copilot account (the OpenAI fetcher must not run)")
	if githubToken != copilotTestGitHubToken {
		t.Fatalf("usage fetched with %q, want the GitHub token", githubToken)
	}
	snap, found, err := routeStore.VendorAccountUsageByID(context.Background(), acc.ID)
	if err != nil || !found {
		t.Fatalf("snapshot = %+v, %v, %v", snap, found, err)
	}
	if snap.SpendLimit != "1900" || snap.Overage != routing.VendorOveragePermitted || snap.OverageUsed != "3" {
		t.Fatalf("snapshot = %+v, want limit 1900, overage permitted / 3", snap)
	}
}
