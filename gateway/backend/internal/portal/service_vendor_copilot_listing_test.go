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
	if routing.CopilotEndpointCompletions != vendorauth.CopilotEndpointCompletions {
		t.Errorf("routing completions marker %q != vendorauth %q", routing.CopilotEndpointCompletions, vendorauth.CopilotEndpointCompletions)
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

// TestCopilotImageListing: the Copilot image row is listed under openai_images
// only (the shared per-row rule) with image and image_edit set from its two
// endpoints, a generations-only row with image alone, and neither flag on a
// chat row or on an OpenAI api-key account's row (only Copilot serves images on
// the vendor path). The image row is a redirect candidate for the capability
// its endpoints serve.
func TestCopilotImageListing(t *testing.T) {
	e := newVendorListingEnv(t)
	acc := routing.VendorAccount{
		ID: "acc_cop", OwnerUserID: grantOwner, Vendor: routing.VendorGitHubCopilot, AuthType: routing.VendorAuthSubscription,
		Name: "cop", Status: routing.VendorAccountStatusActive, OAuthTokens: "enc:oauth-cop", CreatedAt: e.now, UpdatedAt: e.now,
	}
	oai := routing.VendorAccount{
		ID: "acc_a_oai", OwnerUserID: grantOwner, Vendor: routing.VendorOpenAI, AuthType: routing.VendorAuthAPIKey,
		Name: "oai", Status: routing.VendorAccountStatusActive, APIKey: "enc:key", CreatedAt: e.now, UpdatedAt: e.now,
	}
	for _, a := range []routing.VendorAccount{acc, oai} {
		if err := e.routes.CreateVendorAccount(e.ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	rows := []routing.VendorAccountModel{
		{AccountID: acc.ID, GatewayModel: "gpt-image-2.5-flare", UpstreamModel: "gpt-image-2.5-flare", APIFlavor: routing.APIFlavorOpenAI, Endpoints: []string{routing.CopilotEndpointImagesGenerations, routing.CopilotEndpointImagesEdits}},
		{AccountID: acc.ID, GatewayModel: "gen-only", UpstreamModel: "gen-only", APIFlavor: routing.APIFlavorOpenAI, Endpoints: []string{routing.CopilotEndpointImagesGenerations}},
		{AccountID: acc.ID, GatewayModel: "gpt-5.3-codex", UpstreamModel: "gpt-5.3-codex", APIFlavor: routing.APIFlavorOpenAI, Endpoints: []string{routing.CopilotEndpointResponses}},
	}
	if err := e.routes.SetVendorAccountModels(e.ctx, acc.ID, rows); err != nil {
		t.Fatal(err)
	}
	if err := e.routes.SetVendorAccountModels(e.ctx, oai.ID, []routing.VendorAccountModel{
		{AccountID: oai.ID, GatewayModel: "gpt-image-1", UpstreamModel: "gpt-image-1", APIFlavor: routing.APIFlavorOpenAI},
	}); err != nil {
		t.Fatal(err)
	}
	principal := userPrincipal(grantOwner)
	for _, name := range []string{"gpt-image-2.5-flare", "gen-only"} {
		if got := e.flavorsOf(principal, name); !slices.Equal(got, []string{routing.APIFlavorOpenAIImages}) {
			t.Errorf("%s flavors = %v, want [openai_images]", name, got)
		}
		if !slices.Contains(e.svc.ModelsForFlavor(e.ctx, principal, routing.APIFlavorOpenAIImages), name) {
			t.Errorf("%s missing under openai_images", name)
		}
	}
	if slices.Contains(e.svc.ModelsForFlavor(e.ctx, principal, routing.APIFlavorOpenAIImages), "gpt-image-1") {
		t.Error("the OpenAI api-key account's row is listed under openai_images")
	}
	want := map[string][2]bool{
		"gpt-image-2.5-flare": {true, true},
		"gen-only":            {true, false},
		"gpt-5.3-codex":       {false, false},
		"gpt-image-1":         {false, false},
	}
	for _, m := range e.svc.Models(e.ctx, principal).Data {
		flags, ok := want[m.ID]
		if !ok {
			continue
		}
		delete(want, m.ID)
		if m.Image != flags[0] || m.ImageEdit != flags[1] {
			t.Errorf("%s image/image_edit = %v/%v, want %v/%v", m.ID, m.Image, m.ImageEdit, flags[0], flags[1])
		}
	}
	if len(want) != 0 {
		t.Fatalf("Models() misses %v", want)
	}
	gen := e.svc.ModelOfferingFor(e.ctx, principal, routing.APIFlavorOpenAIImages, []string{routing.CapabilityImage})
	edit := e.svc.ModelOfferingFor(e.ctx, principal, routing.APIFlavorOpenAIImages, []string{routing.CapabilityImageEdit})
	for name, wantCapable := range map[string][2]bool{"gpt-image-2.5-flare": {true, true}, "gen-only": {true, false}} {
		if _, ok := gen.Capable[name]; ok != wantCapable[0] {
			t.Errorf("generation candidate %s = %v, want %v", name, ok, wantCapable[0])
		}
		if _, ok := edit.Capable[name]; ok != wantCapable[1] {
			t.Errorf("edit candidate %s = %v, want %v", name, ok, wantCapable[1])
		}
	}
	for _, off := range []ModelOffering{gen, edit} {
		if _, ok := off.Capable["gpt-5.3-codex"]; ok {
			t.Error("the chat row is an image redirect candidate")
		}
		if _, ok := off.Callable["gpt-image-1"]; ok {
			t.Error("the OpenAI api-key account's row is callable for images")
		}
	}
}

// TestVendorCompletionRows: a Copilot completion row becomes a completion row
// (no flavor, fim, CompletionOnly) of ModelsResponse.Completions only, never a
// flavor of the listing; a completion name the listing already carries (a
// chat row of the same name) stays that chat row only.
func TestVendorCompletionRows(t *testing.T) {
	acc := routing.VendorAccount{ID: "acc_cop", Vendor: routing.VendorGitHubCopilot, AuthType: routing.VendorAuthSubscription, Status: routing.VendorAccountStatusActive}
	l := vendorListing{flavors: map[string]map[string]struct{}{}, decisionOpenAI: map[string]bool{}, image: map[string]bool{}, imageEdit: map[string]bool{}, wires: map[string][]string{}, completion: map[string]bool{}}
	for _, m := range []routing.VendorAccountModel{
		{GatewayModel: "gpt-41-copilot", UpstreamModel: "gpt-41-copilot", Endpoints: []string{routing.CopilotEndpointCompletions}},
		{GatewayModel: "shared", UpstreamModel: "shared", Endpoints: []string{routing.CopilotEndpointCompletions}},
		{GatewayModel: "chat", UpstreamModel: "chat", Endpoints: []string{routing.CopilotEndpointChat}},
	} {
		l.addModel(acc, m, userPrincipal(grantOwner))
	}
	if _, listed := l.flavors["gpt-41-copilot"]; listed || len(l.wires["gpt-41-copilot"]) != 0 {
		t.Fatal("a completion row was listed under a flavor")
	}
	flavors := map[string]map[string]struct{}{"chat": {routing.APIFlavorOpenAI: {}}, "shared": {routing.APIFlavorOpenAI: {}}}
	rows := vendorCompletionRows(l, flavors)
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want only gpt-41-copilot", rows)
	}
	r := rows[0]
	if r.ID != "gpt-41-copilot" || !r.FIM || !r.CompletionOnly || len(r.Flavors) != 0 || r.Flavors == nil || r.Visibility != "shown" {
		t.Fatalf("row = %+v", r)
	}
	other := routing.VendorAccount{ID: "acc_oai", Vendor: routing.VendorOpenAI, AuthType: routing.VendorAuthAPIKey, Status: routing.VendorAccountStatusActive}
	l2 := vendorListing{flavors: map[string]map[string]struct{}{}, decisionOpenAI: map[string]bool{}, image: map[string]bool{}, imageEdit: map[string]bool{}, wires: map[string][]string{}, completion: map[string]bool{}}
	l2.addModel(other, routing.VendorAccountModel{GatewayModel: "x", UpstreamModel: "x", Endpoints: []string{routing.CopilotEndpointCompletions}}, userPrincipal(grantOwner))
	if len(l2.completion) != 0 {
		t.Fatal("a non-Copilot row became a completion row")
	}
}
