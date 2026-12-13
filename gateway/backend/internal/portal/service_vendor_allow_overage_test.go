// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/routing"
	"testing"
)

// TestSetVendorAccountAllowOverage: the owner-only switch (default off) that keeps
// a GitHub Copilot account routable past its included credits. The owner rule is
// decision emulation's; only a Copilot account accepts it.
func TestSetVendorAccountAllowOverage(t *testing.T) {
	e := newVendorMemberEnv(t)
	owner := token(vendorAuthzOwnerID)
	acc := e.newAccountOf(routing.VendorShareLevelNone, CreateVendorAccountRequest{
		Vendor: routing.VendorGitHubCopilot, AuthType: routing.VendorAuthSubscription, Name: "cp",
	})
	// stored reads the account afresh from the store (not the DTO the call returned).
	stored := func(id string) bool { return e.reload(id).AllowOverage }

	if stored(acc.ID) {
		t.Fatal("allow overage defaults to on")
	}
	dto, err := e.svc.SetVendorAccountAllowOverage(e.ctx, owner, acc.ID, SetVendorAccountAllowOverageRequest{Enabled: boolPtr(true)})
	if err != nil {
		t.Fatalf("owner on: %v", err)
	}
	if !dto.AllowOverage || !stored(acc.ID) {
		t.Errorf("owner on: dto %+v, stored %v", dto, stored(acc.ID))
	}
	dto, err = e.svc.SetVendorAccountAllowOverage(e.ctx, owner, acc.ID, SetVendorAccountAllowOverageRequest{Enabled: boolPtr(false)})
	if err != nil || dto.AllowOverage || stored(acc.ID) {
		t.Errorf("owner off: dto %+v err %v stored %v", dto, err, stored(acc.ID))
	}
	if _, err := e.svc.SetVendorAccountAllowOverage(e.ctx, owner, acc.ID, SetVendorAccountAllowOverageRequest{}); !errors.Is(err, ErrVendorAccountAllowOverageEnabledRequired) {
		t.Errorf("missing enabled err = %v", err)
	}

	// A second user: a stranger is not-found, an admin who may operate it is forbidden;
	// neither writes.
	if _, err := e.svc.SetVendorAccountAllowOverage(e.ctx, owner, acc.ID, SetVendorAccountAllowOverageRequest{Enabled: boolPtr(true)}); err != nil {
		t.Fatalf("owner on: %v", err)
	}
	if _, err := e.svc.SetVendorAccountAllowOverage(e.ctx, token("usr_stranger"), acc.ID, SetVendorAccountAllowOverageRequest{Enabled: boolPtr(false)}); !errors.Is(err, ErrVendorAccountNotFound) {
		t.Errorf("stranger err = %v, want not found", err)
	}
	if !stored(acc.ID) {
		t.Error("a refused call wrote the switch")
	}

	// A non-Copilot account is unsupported and unwritten.
	other := e.newAccountOf(routing.VendorShareLevelNone, CreateVendorAccountRequest{Vendor: routing.VendorOpenAI, AuthType: routing.VendorAuthSubscription, Name: "plus"})
	if _, err := e.svc.SetVendorAccountAllowOverage(e.ctx, owner, other.ID, SetVendorAccountAllowOverageRequest{Enabled: boolPtr(true)}); !errors.Is(err, ErrVendorAccountAllowOverageUnsupported) {
		t.Errorf("openai err = %v, want unsupported", err)
	}
	if stored(other.ID) {
		t.Error("unsupported account was written")
	}
}
