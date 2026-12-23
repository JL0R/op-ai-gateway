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

// ModelDTO.Local is true for a name every offering of which is a gateway
// mapping.
func TestModelsLocalTrueForGatewayMappings(t *testing.T) {
	text := []string{routing.APIFlavorOpenAI}
	rs := routing.NewMemoryStore()
	offerSpeechModel(t, rs, routing.ProviderLlamaCPP, text, nil, "local-one")
	byID := modelsByID(offerSvc(rs, nil).Models(context.Background(), auth.Token{UserID: "usr_1"}))
	got, ok := byID["local-one"]
	if !ok {
		t.Fatal("local-one missing from Models()")
	}
	if !got.Local {
		t.Error("local-one Local = false, want true (every offering is a gateway mapping)")
	}
}

// A vendor-account model of the same name makes the row not local: a send
// under that name could route to the vendor account.
func TestModelsLocalFalseWhenVendorSharesName(t *testing.T) {
	fx := newTokenVendorAccessFixture(t) // acc_a ("a/") serves a/gpt-4o
	setVendorAccountsEnabled(t, fx.svc, true)
	offerSpeechModel(t, fx.rs, routing.ProviderLlamaCPP, []string{routing.APIFlavorOpenAI}, nil, "gpt-4o")
	offerSpeechModel(t, fx.rs, routing.ProviderLlamaCPP, []string{routing.APIFlavorOpenAI}, nil, "only-local")

	// Empty override prefix: the vendor account's model is also named "gpt-4o".
	token := fx.owner
	token.VendorAccess = auth.VendorAccess{Accounts: []auth.VendorAccessEntry{{AccountID: "acc_a", OverrideEnabled: true, OverridePrefix: ""}}}
	byID := modelsByID(fx.svc.Models(context.Background(), token))
	if byID["gpt-4o"].Local {
		t.Error("gpt-4o Local = true, want false (a vendor model shares the name)")
	}
	if !byID["only-local"].Local {
		t.Error("only-local Local = false, want true (no vendor model of that name)")
	}
}

// A model offered only by a vendor account has no gateway mapping at all.
func TestModelsLocalFalseForVendorOnlyModel(t *testing.T) {
	fx := newTokenVendorAccessFixture(t)
	setVendorAccountsEnabled(t, fx.svc, true)
	token := fx.owner
	token.VendorAccess = auth.VendorAccess{Accounts: []auth.VendorAccessEntry{{AccountID: "acc_a"}}}
	byID := modelsByID(fx.svc.Models(context.Background(), token))
	row, ok := byID["a/gpt-4o"]
	if !ok {
		t.Fatalf("vendor-only row a/gpt-4o missing from Models(); got %v", byID)
	}
	if row.Local {
		t.Error("a/gpt-4o Local = true, want false (vendor-only)")
	}
}

// A group is not a single gateway mapping, so it is never local even when
// every member is.
func TestModelsLocalFalseForGroups(t *testing.T) {
	text := []string{routing.APIFlavorOpenAI}
	rs := routing.NewMemoryStore()
	offerSpeechModel(t, rs, routing.ProviderLlamaCPP, text, nil, "member-a")
	offerSpeechModel(t, rs, routing.ProviderLlamaCPP, text, nil, "member-b")
	offerGroup(t, rs, "grp_local", "local-group", "member-a", "member-b")
	byID := modelsByID(offerSvc(rs, nil).Models(context.Background(), auth.Token{UserID: "usr_1"}))
	if !byID["member-a"].Local {
		t.Error("member-a Local = false, want true")
	}
	g, ok := byID["local-group"]
	if !ok {
		t.Fatal("local-group missing from Models()")
	}
	if g.Local {
		t.Error("local-group Local = true, want false (groups are never local)")
	}
}

// An override alias inherits its target's local flag: true for a pure gateway
// target, false for a group, and false for a target a vendor account also
// offers under the same name (the alias would reach the vendor too).
func TestModelsLocalOverrideAliasInheritsTarget(t *testing.T) {
	fx := newTokenVendorAccessFixture(t) // acc_a ("a/") serves a/gpt-4o
	setVendorAccountsEnabled(t, fx.svc, true)
	text := []string{routing.APIFlavorOpenAI}
	offerSpeechModel(t, fx.rs, routing.ProviderLlamaCPP, text, nil, "gpt-4o")
	offerSpeechModel(t, fx.rs, routing.ProviderLlamaCPP, text, nil, "pure-local")
	offerSpeechModel(t, fx.rs, routing.ProviderLlamaCPP, text, nil, "member-a")
	offerGroup(t, fx.rs, "grp_alias", "alias-group", "member-a")

	token := fx.owner
	token.VendorAccess = auth.VendorAccess{Accounts: []auth.VendorAccessEntry{{AccountID: "acc_a", OverrideEnabled: true, OverridePrefix: ""}}}
	token.ModelOverrideRules = store.AuthModelOverrideRules(map[string]store.ModelOverrideRule{
		"alias-pure":     {To: "pure-local", Offer: true},
		"alias-vendor":   {To: "gpt-4o", Offer: true},
		"alias-to-group": {To: "alias-group", Offer: true},
	})
	byID := modelsByID(fx.svc.Models(context.Background(), token))
	for name, want := range map[string]bool{
		"pure-local": true, "alias-pure": true,
		"gpt-4o": false, "alias-vendor": false,
		"alias-group": false, "alias-to-group": false,
	} {
		got, ok := byID[name]
		if !ok {
			t.Fatalf("%s missing from Models()", name)
		}
		if got.Local != want {
			t.Errorf("%s Local = %v, want %v", name, got.Local, want)
		}
	}
}
