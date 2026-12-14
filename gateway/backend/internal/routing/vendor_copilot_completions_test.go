// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"errors"
	"op-ai-gateway/internal/inference"
	"slices"
	"testing"
	"time"
)

// copilotCompletionModel is a Copilot ghost-text model (capabilities.type
// completion), stored with the marker endpoint.
const copilotCompletionModel = "gpt-41-copilot"

func completionRow(accountID, model string) VendorAccountModel {
	return VendorAccountModel{AccountID: accountID, GatewayModel: model, UpstreamModel: model, APIFlavor: APIFlavorOpenAI, Endpoints: []string{CopilotEndpointCompletions}}
}

// fimRequest is what POST /v1/completions resolves: the openai_completions
// flavor (folded to openai) and exactly the fim requirement.
func fimRequest(model string) inference.Request {
	return inference.Request{Model: model, APIFlavor: "openai_completions", RequiredCapabilities: []string{CapabilityFIM}}
}

// TestCopilotCompletionsTarget: a [fim] request for a Copilot completion row
// builds the completions target -- OpenAI-compatible client, no path prefix,
// the CopilotCompletions mark, the Copilot common fields -- and nothing for any
// other row; a chat, decision or images request for the completion row builds
// none either.
func TestCopilotCompletionsTarget(t *testing.T) {
	acc := copilotTestAccount()
	row := completionRow(acc.ID, copilotCompletionModel)
	target, ok := vendorAccountModelTarget(acc, row, ownerToken(), fimRequest(copilotCompletionModel), APIFlavorOpenAI)
	if !ok {
		t.Fatal("vendorAccountModelTarget ok = false, want the Copilot completions target")
	}
	if !target.CopilotCompletions || target.Provider != ProviderVendorOpenAI || target.OpenAIPathPrefix != OpenAIPathPrefixNone {
		t.Errorf("CopilotCompletions/Provider/OpenAIPathPrefix = %v/%q/%q", target.CopilotCompletions, target.Provider, target.OpenAIPathPrefix)
	}
	if !target.Subscription || target.Vendor != VendorGitHubCopilot || target.VendorAccountID != acc.ID || target.APIToken != "" || target.Endpoint != "" {
		t.Errorf("common fields wrong: %+v", target)
	}
	if target.ProviderModel != copilotCompletionModel || target.Model != copilotCompletionModel || !slices.Equal(target.APIFlavors, []string{APIFlavorOpenAI}) {
		t.Errorf("Model/ProviderModel/APIFlavors = %q/%q/%v", target.Model, target.ProviderModel, target.APIFlavors)
	}
	if len(target.ExtraHeaders) != 5 {
		t.Errorf("ExtraHeaders = %v, want the five static Copilot headers", target.ExtraHeaders)
	}
	chatRow := VendorAccountModel{AccountID: acc.ID, GatewayModel: "gpt-5.3-codex", UpstreamModel: "gpt-5.3-codex", Endpoints: []string{CopilotEndpointResponses, CopilotEndpointChat}}
	if _, ok := vendorAccountModelTarget(acc, chatRow, ownerToken(), fimRequest(chatRow.GatewayModel), APIFlavorOpenAI); ok {
		t.Error("a [fim] request for a Copilot chat row built a target")
	}
	if _, ok := vendorAccountModelTarget(acc, row, ownerToken(), inference.Request{Model: copilotCompletionModel, APIFlavor: "openai_chat_completions"}, APIFlavorOpenAI); ok {
		t.Error("a chat request for the completion row built a target")
	}
	if _, ok := vendorAccountModelTarget(acc, row, ownerToken(), decisionRequest(copilotCompletionModel, APIFlavorOpenAIDecisions), APIFlavorDecisions); ok {
		t.Error("a decision request for the completion row built a target")
	}
	if _, ok := vendorAccountModelTarget(acc, row, ownerToken(), imageRequest(copilotCompletionModel, CapabilityImage), APIFlavorOpenAIImages); ok {
		t.Error("an images request for the completion row built a target")
	}
	// The same row on any other vendor's account is no completion model.
	for _, other := range []VendorAccount{
		{ID: "acc_oai", Vendor: VendorOpenAI, AuthType: VendorAuthAPIKey, Status: VendorAccountStatusActive, APIKey: vendorKey},
		{ID: "acc_ant", Vendor: VendorAnthropic, AuthType: VendorAuthSubscription, Status: VendorAccountStatusActive},
	} {
		if IsVendorCompletionModel(other, row) {
			t.Errorf("IsVendorCompletionModel(%s) = true, want Copilot only", other.Vendor)
		}
		if _, ok := vendorAccountModelTarget(other, row, ownerToken(), fimRequest(copilotCompletionModel), APIFlavorOpenAI); ok {
			t.Errorf("a [fim] request built a target on a %s account", other.Vendor)
		}
	}
	if !IsVendorCompletionModel(acc, row) || IsVendorCompletionModel(acc, chatRow) {
		t.Error("IsVendorCompletionModel does not read the marker endpoint")
	}
}

// TestCopilotCompletionRowServesNoChatFlavor: a completion row is listed under
// no flavor and is no chat, decision or image model.
func TestCopilotCompletionRowServesNoChatFlavor(t *testing.T) {
	row := completionRow("acc_cop", copilotCompletionModel)
	if got := CopilotRowServedFlavors(row); len(got) != 0 {
		t.Fatalf("CopilotRowServedFlavors(completion row) = %v, want none", got)
	}
	if CopilotChatWire(row) != "" || IsVendorDecisionModel(copilotTestAccount(), row) || IsVendorImageModel(copilotTestAccount(), row, CapabilityImage) {
		t.Fatal("a completion row is read as a chat, decision or image model")
	}
}

// TestVendorCompletionsOnlyCopilot: a [fim] request reaches a GitHub Copilot
// completion row and never a non-Copilot vendor account, in both routing
// modes. An OpenAI api-key, an OpenAI subscription and an Anthropic account
// that serve the requested name and come first in the account order are
// passed over; a name only they serve has no route.
func TestVendorCompletionsOnlyCopilot(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	seedDecisionVendorAccount(t, store, now, "acc_a_openai", VendorOpenAI, VendorAuthAPIKey, "", copilotCompletionModel, "gpt-4.1")
	seedDecisionVendorAccount(t, store, now, "acc_b_anthropic", VendorAnthropic, VendorAuthAPIKey, "", copilotCompletionModel, "gpt-4.1")
	seedDecisionVendorAccount(t, store, now, "acc_b_oaisub", VendorOpenAI, VendorAuthSubscription, "", copilotCompletionModel, "gpt-4.1")
	acc := copilotTestAccount()
	acc.CreatedAt, acc.UpdatedAt = now, now
	must(t, store.CreateVendorAccount(ctx, acc))
	must(t, store.SetVendorAccountModels(ctx, acc.ID, []VendorAccountModel{completionRow(acc.ID, copilotCompletionModel)}))
	for _, mode := range []string{vendorRoutingModeVendorFirst, vendorRoutingModeFallbackOnly} {
		resolver := vendorResolver(store, now, true, mode)
		target, err := resolver.Resolve(ctx, ownerToken(), fimRequest(copilotCompletionModel))
		if err != nil {
			t.Fatalf("%s: Resolve = %v, want the Copilot completions target", mode, err)
		}
		if target.VendorAccountID != acc.ID || !target.CopilotCompletions {
			t.Fatalf("%s: Resolve = account %q completions %v, want only the Copilot account", mode, target.VendorAccountID, target.CopilotCompletions)
		}
		if target, err := resolver.Resolve(ctx, ownerToken(), fimRequest("gpt-4.1")); err == nil || target.VendorAccountID != "" {
			t.Fatalf("%s: Resolve(gpt-4.1) = %+v, %v; want no route (no non-Copilot account serves fim)", mode, target, err)
		}
		// A chat request naming the completion model is served by a chat row
		// of another account (here the first OpenAI account), never by the
		// completion row.
		if target, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: copilotCompletionModel, APIFlavor: "openai_chat_completions"}); err == nil && target.CopilotCompletions {
			t.Fatalf("%s: a chat request resolved to the completion row", mode)
		}
	}
}

// TestCopilotCompletionRowsNotChatEligible: with only the Copilot account, a
// chat request naming the completion model has no route.
func TestCopilotCompletionRowsNotChatEligible(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	acc := copilotTestAccount()
	acc.CreatedAt, acc.UpdatedAt = now, now
	must(t, store.CreateVendorAccount(ctx, acc))
	must(t, store.SetVendorAccountModels(ctx, acc.ID, []VendorAccountModel{completionRow(acc.ID, copilotCompletionModel)}))
	resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)
	for _, flavor := range []string{"openai_chat_completions", "openai_responses", "anthropic_messages"} {
		if target, err := resolver.Resolve(ctx, ownerToken(), inference.Request{Model: copilotCompletionModel, APIFlavor: flavor}); !errors.Is(err, ErrNoModelRoute) {
			t.Fatalf("%s: Resolve = %+v, %v; want ErrNoModelRoute", flavor, target, err)
		}
	}
}

// TestVendorCompletionsRequestShape: only exactly [fim] on the openai flavor
// opts into the vendor path.
func TestVendorCompletionsRequestShape(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	acc := copilotTestAccount()
	acc.CreatedAt, acc.UpdatedAt = now, now
	must(t, store.CreateVendorAccount(ctx, acc))
	must(t, store.SetVendorAccountModels(ctx, acc.ID, []VendorAccountModel{completionRow(acc.ID, copilotCompletionModel)}))
	resolver := vendorResolver(store, now, true, vendorRoutingModeVendorFirst)
	for name, req := range map[string]inference.Request{
		"fim plus vision":  {Model: copilotCompletionModel, APIFlavor: "openai_completions", RequiredCapabilities: []string{CapabilityFIM, CapabilityVision}},
		"fim on images":    {Model: copilotCompletionModel, APIFlavor: APIFlavorOpenAIImages, RequiredCapabilities: []string{CapabilityFIM}},
		"fim on anthropic": {Model: copilotCompletionModel, APIFlavor: "anthropic_messages", RequiredCapabilities: []string{CapabilityFIM}},
	} {
		if target, err := resolver.Resolve(ctx, ownerToken(), req); err == nil || target.VendorAccountID != "" {
			t.Errorf("%s: Resolve = %+v, %v; want no vendor target", name, target, err)
		}
	}
}
