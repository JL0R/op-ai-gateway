// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"op-ai-gateway/internal/inference"
	"slices"
	"testing"
	"time"
)

func copilotTestAccount() VendorAccount {
	return VendorAccount{
		ID: "acc_cop", OwnerUserID: vendorOwner, Vendor: VendorGitHubCopilot,
		AuthType: VendorAuthSubscription, Status: VendorAccountStatusActive,
	}
}

func TestCopilotChatTargetTable(t *testing.T) {
	messages := []string{CopilotEndpointMessages, CopilotEndpointChat}
	responses := []string{CopilotEndpointResponses}
	chatOnly := []string{CopilotEndpointChat}
	cases := []struct {
		name         string
		model        string
		endpoints    []string
		fine         string
		wantProvider string
		wantMessages EndpointMode
		wantResp     EndpointMode
		wantPrefix   string
	}{
		{"claude messages passthrough", "claude-sonnet-5.5", messages, "anthropic_messages", ProviderVendorAnthropic, EndpointModePassthrough, "", ""},
		{"claude chat translate", "claude-sonnet-5.5", messages, "openai_chat", ProviderVendorAnthropic, "", "", ""},
		{"gpt responses passthrough", "gpt-5.3-codex", responses, "openai_responses", ProviderVendorOpenAISubscription, "", EndpointModePassthrough, ""},
		{"gpt anthropic translate", "gpt-5.3-codex", responses, "anthropic_messages", ProviderVendorOpenAISubscription, "", "", ""},
		{"gemini chat only", "gemini-4-hydrogen", chatOnly, "anthropic_messages", ProviderVendorOpenAI, "", "", OpenAIPathPrefixNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := VendorAccountModel{UpstreamModel: tc.model, APIFlavor: APIFlavorAnthropic, Endpoints: tc.endpoints}
			target, ok := copilotChatTarget(copilotTestAccount(), m, tc.model, APIFlavorAnthropic, tc.fine)
			if !ok {
				t.Fatal("copilotChatTarget ok = false")
			}
			if target.Provider != tc.wantProvider {
				t.Errorf("Provider = %q, want %q", target.Provider, tc.wantProvider)
			}
			if target.MessagesMode != tc.wantMessages {
				t.Errorf("MessagesMode = %q, want %q", target.MessagesMode, tc.wantMessages)
			}
			if target.ResponsesMode != tc.wantResp {
				t.Errorf("ResponsesMode = %q, want %q", target.ResponsesMode, tc.wantResp)
			}
			if target.OpenAIPathPrefix != tc.wantPrefix {
				t.Errorf("OpenAIPathPrefix = %q, want %q", target.OpenAIPathPrefix, tc.wantPrefix)
			}
			if !target.Subscription || target.Vendor != "github_copilot" || target.APIToken != "" || target.Masquerade != "" || target.Endpoint != "" {
				t.Errorf("common fields wrong: %+v", target)
			}
			if target.ExtraHeaders["Copilot-Integration-Id"] == "" || len(target.ExtraHeaders) != 5 {
				t.Errorf("ExtraHeaders = %v, want the five static Copilot headers", target.ExtraHeaders)
			}
			if !slices.Contains(target.APIFlavors, APIFlavorAnthropic) || !slices.Contains(target.APIFlavors, APIFlavorOpenAI) {
				t.Errorf("APIFlavors = %v, want openai+anthropic", target.APIFlavors)
			}
		})
	}
}

func TestCopilotRowWithoutServableEndpointNotRouted(t *testing.T) {
	for _, eps := range [][]string{nil, {"ws:/responses"}} {
		m := VendorAccountModel{UpstreamModel: "x", Endpoints: eps}
		if _, ok := copilotChatTarget(copilotTestAccount(), m, "x", APIFlavorOpenAI, "openai_chat"); ok {
			t.Errorf("endpoints %v routed, want ok=false", eps)
		}
		if got := CopilotRowServedFlavors(m); len(got) != 0 {
			t.Errorf("CopilotRowServedFlavors(%v) = %v, want none", eps, got)
		}
	}
}

func TestOpenAIPathPrefixNone(t *testing.T) {
	if got := (Target{OpenAIPathPrefix: OpenAIPathPrefixNone}).OpenAIPathPrefixOrDefault(); got != "" {
		t.Errorf("none prefix = %q, want empty", got)
	}
	if got := (Target{}).OpenAIPathPrefixOrDefault(); got != "/v1" {
		t.Errorf("default prefix = %q, want /v1", got)
	}
}

func TestResolveCopilotAnthropicDialectToGPT(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	acc := copilotTestAccount()
	acc.CreatedAt, acc.UpdatedAt = now, now
	must(t, store.CreateVendorAccount(ctx, acc))
	must(t, store.SetVendorAccountModels(ctx, acc.ID, []VendorAccountModel{
		{AccountID: acc.ID, GatewayModel: "gpt-5.3-codex", UpstreamModel: "gpt-5.3-codex", APIFlavor: APIFlavorOpenAI, Endpoints: []string{CopilotEndpointResponses}},
		{AccountID: acc.ID, GatewayModel: "ws-only", UpstreamModel: "ws-only", APIFlavor: APIFlavorOpenAI, Endpoints: []string{"ws:/responses"}},
	}))
	resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)

	target, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: "gpt-5.3-codex", APIFlavor: "anthropic_messages"})
	if err != nil {
		t.Fatalf("Resolve = %v, want a Copilot target", err)
	}
	if target.Vendor != VendorGitHubCopilot || target.Provider != ProviderVendorOpenAISubscription || target.ResponsesMode != "" {
		t.Errorf("target = %+v, want translate Copilot responses target", target)
	}
	if _, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: "ws-only", APIFlavor: "openai_chat"}); err == nil {
		t.Error("a row without a servable endpoint resolved")
	}
}
