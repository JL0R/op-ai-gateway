// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"testing"
)

func fimRow(verdict, source string) routing.CapabilityRow {
	return routing.CapabilityRow{Capability: routing.CapabilityFIM, Verdict: verdict, Source: source, CheckedAt: offeringTime}
}

func insertRow(source string) routing.CapabilityRow {
	return routing.CapabilityRow{Capability: routing.CapabilityOllamaInsert, Verdict: routing.CapabilityYes, Source: source, CheckedAt: offeringTime}
}

// ModelDTO.FIM is routing.SatisfiesFIM per mapping, ANDed fail-closed per name
// and per group, inherited by an override alias.
func TestModelsResponseFIMFlag(t *testing.T) {
	ctx := context.Background()
	text := []string{routing.APIFlavorOpenAI}
	rs := routing.NewMemoryStore()
	offerSpeechModel(t, rs, routing.ProviderLlamaCPP, text, nil, "fim-yes", fimRow(routing.CapabilityYes, routing.CapabilitySourceManual))
	offerSpeechModel(t, rs, routing.ProviderLlamaCPP, text, nil, "fim-no", fimRow(routing.CapabilityNo, routing.CapabilitySourceManual))
	offerSpeechModel(t, rs, routing.ProviderLlamaCPP, text, nil, "fim-unknown")
	offerSpeechModel(t, rs, routing.ProviderOllama, text, nil, "insert-probed", insertRow(routing.CapabilitySourceOllamaAPIShow))
	offerSpeechModel(t, rs, routing.ProviderOllama, text, nil, "insert-opted-out", insertRow(routing.CapabilitySourceOllamaAPIShow), fimRow(routing.CapabilityNo, routing.CapabilitySourceManual))
	offerSpeechModel(t, rs, routing.ProviderOllama, text, nil, "insert-manual", insertRow(routing.CapabilitySourceManual))
	offerGroup(t, rs, "grp_fim", "fim-group", "fim-yes", "insert-probed")
	offerGroup(t, rs, "grp_mixed", "mixed-fim-group", "fim-yes", "fim-no")

	token := tokenWithRules(map[string]store.ModelOverrideRule{
		"alias-fim":  {To: "fim-yes", Offer: true},
		"alias-nofm": {To: "fim-no", Offer: true},
	})
	byID := modelsByID(offerSvc(rs, nil).Models(ctx, token))
	for name, want := range map[string]bool{
		"fim-yes": true, "fim-no": false, "fim-unknown": false,
		"insert-probed": true, "insert-opted-out": false, "insert-manual": false,
		"fim-group": true, "mixed-fim-group": false,
		"alias-fim": true, "alias-nofm": false,
	} {
		got, ok := byID[name]
		if !ok {
			t.Fatalf("%s missing from Models()", name)
		}
		if got.FIM != want {
			t.Errorf("%s FIM = %v, want %v", name, got.FIM, want)
		}
	}
}

// One fim:yes mapping and one without under the same name is not a fim row.
func TestModelsResponseFIMFoldsFailClosedAcrossMappings(t *testing.T) {
	ctx := context.Background()
	rs := routing.NewMemoryStore()
	add := func(id string, rows ...routing.CapabilityRow) {
		t.Helper()
		if err := rs.CreateAIServer(ctx, routing.AIServer{ID: "srv_" + id, Name: id, Domain: id + ".test", Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: offeringTime, UpdatedAt: offeringTime}); err != nil {
			t.Fatal(err)
		}
		if err := rs.CreateApplication(ctx, routing.Application{ID: "app_" + id, ServerID: "srv_" + id, Type: routing.ProviderLlamaCPP, Port: 8000, Scheme: "http", APIFlavors: []string{routing.APIFlavorOpenAI}, Status: routing.ServerStatusActive, CreatedAt: offeringTime, UpdatedAt: offeringTime}); err != nil {
			t.Fatal(err)
		}
		if err := rs.CreateMapping(ctx, routing.ModelMapping{ID: "map_" + id, ApplicationID: "app_" + id, GatewayModelName: "split", AppModelName: "split", Status: routing.ServerStatusActive, CreatedAt: offeringTime, UpdatedAt: offeringTime}); err != nil {
			t.Fatal(err)
		}
		if len(rows) > 0 {
			if err := rs.UpsertMappingCapabilities(ctx, "map_"+id, rows); err != nil {
				t.Fatal(err)
			}
		}
	}
	add("a", fimRow(routing.CapabilityYes, routing.CapabilitySourceManual))
	add("b")
	if got := modelsByID(offerSvc(rs, nil).Models(ctx, auth.Token{UserID: "usr_1"}))["split"]; got.FIM {
		t.Errorf("split FIM = true, want false")
	}
}

// An override alias inherits its target's fim flag after the vendor overlay cleared it:
// a fim:yes target that a vendor account also offers under the same name is no fim row,
// and neither is an alias onto it (the alias would reach the vendor too), while an alias
// onto a pure gateway fim target stays fim.
func TestModelsFIMOverrideAliasOfVendorSharedName(t *testing.T) {
	fx := newTokenVendorAccessFixture(t) // acc_a ("a/") serves a/gpt-4o
	setVendorAccountsEnabled(t, fx.svc, true)
	text := []string{routing.APIFlavorOpenAI}
	offerSpeechModel(t, fx.rs, routing.ProviderLlamaCPP, text, nil, "gpt-4o", fimRow(routing.CapabilityYes, routing.CapabilitySourceManual))
	offerSpeechModel(t, fx.rs, routing.ProviderLlamaCPP, text, nil, "pure-fim", fimRow(routing.CapabilityYes, routing.CapabilitySourceManual))

	token := fx.owner
	token.VendorAccess = auth.VendorAccess{Accounts: []auth.VendorAccessEntry{{AccountID: "acc_a", OverrideEnabled: true, OverridePrefix: ""}}}
	token.ModelOverrideRules = store.AuthModelOverrideRules(map[string]store.ModelOverrideRule{
		"alias-pure":   {To: "pure-fim", Offer: true},
		"alias-vendor": {To: "gpt-4o", Offer: true},
	})
	byID := modelsByID(fx.svc.Models(context.Background(), token))
	for name, want := range map[string]bool{
		"pure-fim": true, "alias-pure": true,
		"gpt-4o": false, "alias-vendor": false,
	} {
		got, ok := byID[name]
		if !ok {
			t.Fatalf("%s missing from Models()", name)
		}
		if got.FIM != want {
			t.Errorf("%s FIM = %v, want %v", name, got.FIM, want)
		}
	}
}
