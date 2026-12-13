// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/vendorauth"
	"slices"
	"testing"
)

// TestCopilotRoutingCopiesMatchVendorauth keeps the literal copies routing
// holds (it cannot import vendorauth) from drifting.
func TestCopilotRoutingCopiesMatchVendorauth(t *testing.T) {
	got := []string{
		routing.CopilotEndpointMessages, routing.CopilotEndpointResponses, routing.CopilotEndpointChat,
		routing.CopilotEndpointDecisions, routing.CopilotEndpointSystemOne,
		routing.CopilotEndpointImagesGenerations, routing.CopilotEndpointImagesEdits,
	}
	if !slices.Equal(got, vendorauth.CopilotServableEndpoints) {
		t.Errorf("routing endpoints %v != vendorauth %v", got, vendorauth.CopilotServableEndpoints)
	}
	want := vendorauth.CopilotHeaders{}.Static()
	have := routing.CopilotStaticHeaders()
	if len(have) != len(want) {
		t.Fatalf("static headers %v != %v", have, want)
	}
	for k, v := range want {
		if have[k] != v {
			t.Errorf("header %s = %q, want %q", k, have[k], v)
		}
	}
}

func TestCopilotListingParity(t *testing.T) {
	e := newVendorListingEnv(t)
	acc := routing.VendorAccount{
		ID: "acc_cop", OwnerUserID: grantOwner, Vendor: routing.VendorGitHubCopilot, AuthType: routing.VendorAuthSubscription,
		Name: "cop", Status: routing.VendorAccountStatusActive, OAuthTokens: "enc:oauth-cop", CreatedAt: e.now, UpdatedAt: e.now,
	}
	if err := e.routes.CreateVendorAccount(e.ctx, acc); err != nil {
		t.Fatal(err)
	}
	rows := []routing.VendorAccountModel{
		{AccountID: acc.ID, GatewayModel: "gpt-5.3-codex", UpstreamModel: "gpt-5.3-codex", APIFlavor: routing.APIFlavorOpenAI, Endpoints: []string{routing.CopilotEndpointResponses}},
		{AccountID: acc.ID, GatewayModel: "claude-x", UpstreamModel: "claude-x", APIFlavor: routing.APIFlavorAnthropic, Endpoints: []string{routing.CopilotEndpointMessages}},
		{AccountID: acc.ID, GatewayModel: "ws-only", UpstreamModel: "ws-only", APIFlavor: routing.APIFlavorOpenAI, Endpoints: []string{"ws:/responses"}},
	}
	if err := e.routes.SetVendorAccountModels(e.ctx, acc.ID, rows); err != nil {
		t.Fatal(err)
	}
	for _, m := range rows {
		got := vendorModelServedFlavors(acc, m, userPrincipal(grantOwner))
		if want := routing.CopilotRowServedFlavors(m); !slices.Equal(got, want) {
			t.Errorf("%s: flavors %v, want %v", m.GatewayModel, got, want)
		}
	}
	principal := userPrincipal(grantOwner)
	if got := e.flavorsOf(principal, "gpt-5.3-codex"); !slices.Equal(got, []string{routing.APIFlavorAnthropic, routing.APIFlavorOpenAI}) {
		t.Errorf("gpt-5.3-codex flavors = %v, want anthropic+openai", got)
	}
	if got := e.flavorsOf(principal, "ws-only"); len(got) != 0 {
		t.Errorf("ws-only flavors = %v, want none", got)
	}
	if slices.Contains(e.svc.ModelsForFlavor(e.ctx, principal, routing.APIFlavorAnthropic), "ws-only") {
		t.Error("ws-only listed under anthropic")
	}
	if !slices.Contains(e.svc.ModelsForFlavor(e.ctx, principal, routing.APIFlavorAnthropic), "gpt-5.3-codex") {
		t.Error("gpt-5.3-codex missing under anthropic")
	}
}
