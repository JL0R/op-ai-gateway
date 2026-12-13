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

// TestCopilotDecisionListing: the two Copilot decision rows are listed under
// the decisions flavor only (the shared per-row rule), both carry the
// decision flag (each has a System One route: passthrough on the /v1/systemone
// row, translate on the /v1/decisions row), and decision_openai -- the native
// /v1/decisions verdict -- is set on the /v1/decisions row only. Both are
// redirect candidates for either decision endpoint, as the resolver serves
// each on both.
func TestCopilotDecisionListing(t *testing.T) {
	e := newVendorListingEnv(t)
	acc := routing.VendorAccount{
		ID: "acc_cop", OwnerUserID: grantOwner, Vendor: routing.VendorGitHubCopilot, AuthType: routing.VendorAuthSubscription,
		Name: "cop", Status: routing.VendorAccountStatusActive, OAuthTokens: "enc:oauth-cop", CreatedAt: e.now, UpdatedAt: e.now,
	}
	if err := e.routes.CreateVendorAccount(e.ctx, acc); err != nil {
		t.Fatal(err)
	}
	rows := []routing.VendorAccountModel{
		{AccountID: acc.ID, GatewayModel: "gpt-6-luna-decisions", UpstreamModel: "gpt-6-luna-decisions", APIFlavor: routing.APIFlavorOpenAI, Endpoints: []string{routing.CopilotEndpointDecisions}},
		{AccountID: acc.ID, GatewayModel: "microsoft-decision-1-1", UpstreamModel: "microsoft-decision-1-1", APIFlavor: routing.APIFlavorOpenAI, Endpoints: []string{routing.CopilotEndpointSystemOne}},
		{AccountID: acc.ID, GatewayModel: "gpt-5.3-codex", UpstreamModel: "gpt-5.3-codex", APIFlavor: routing.APIFlavorOpenAI, Endpoints: []string{routing.CopilotEndpointResponses}},
	}
	if err := e.routes.SetVendorAccountModels(e.ctx, acc.ID, rows); err != nil {
		t.Fatal(err)
	}
	principal := userPrincipal(grantOwner)
	for _, m := range rows[:2] {
		if got := e.flavorsOf(principal, m.GatewayModel); !slices.Equal(got, []string{routing.APIFlavorDecisions}) {
			t.Errorf("%s flavors = %v, want [decisions]", m.GatewayModel, got)
		}
	}
	want := map[string][2]bool{
		"gpt-6-luna-decisions":   {true, true},
		"microsoft-decision-1-1": {true, false},
		"gpt-5.3-codex":          {false, false},
	}
	for _, m := range e.svc.Models(e.ctx, principal).Data {
		flags, ok := want[m.ID]
		if !ok {
			continue
		}
		delete(want, m.ID)
		if m.Decision != flags[0] || m.DecisionOpenAI != flags[1] {
			t.Errorf("%s decision/decision_openai = %v/%v, want %v/%v", m.ID, m.Decision, m.DecisionOpenAI, flags[0], flags[1])
		}
	}
	if len(want) != 0 {
		t.Fatalf("Models() misses %v", want)
	}
	for _, flavor := range []string{routing.APIFlavorOpenAIDecisions, routing.APIFlavorDecisions} {
		offering := e.svc.ModelOfferingFor(e.ctx, principal, flavor, []string{routing.CapabilityAnyDecision})
		for _, name := range []string{"gpt-6-luna-decisions", "microsoft-decision-1-1"} {
			if _, ok := offering.Capable[name]; !ok {
				t.Errorf("%s: %s not a redirect candidate", flavor, name)
			}
		}
		if _, ok := offering.Capable["gpt-5.3-codex"]; ok {
			t.Errorf("%s: the chat row is a decision redirect candidate", flavor)
		}
	}
}
