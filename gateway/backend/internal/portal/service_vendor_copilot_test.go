// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/routing"
	"testing"
)

// A GitHub Copilot account is a personal subscription: subscription-only at create,
// never shared at any level, and its effective share level is always none.

func (e *vendorLifecycleEnv) copilotAccount(name string) routing.VendorAccount {
	e.t.Helper()
	return e.adminAccount(CreateVendorAccountRequest{Vendor: routing.VendorGitHubCopilot, AuthType: routing.VendorAuthSubscription, Name: name})
}

func TestCreateCopilotAccountSubscriptionOnly(t *testing.T) {
	e := newVendorLifecycleEnv(t)
	setVendorSetting(t, e.svc, vendorSubscriptionsEnabledKey, true)

	_, err := e.svc.CreateVendorAccount(e.ctx, e.admin, CreateVendorAccountRequest{Vendor: routing.VendorGitHubCopilot, AuthType: routing.VendorAuthAPIKey, Name: "cp-key"})
	if !errors.Is(err, ErrVendorAccountAuthTypeInvalid) {
		t.Fatalf("api_key create: err = %v, want ErrVendorAccountAuthTypeInvalid", err)
	}

	dto, err := e.svc.CreateVendorAccount(e.ctx, e.admin, CreateVendorAccountRequest{Vendor: routing.VendorGitHubCopilot, AuthType: routing.VendorAuthSubscription, Name: "cp-sub"})
	if err != nil {
		t.Fatalf("subscription create: %v", err)
	}
	if dto.Vendor != routing.VendorGitHubCopilot || dto.SubscriptionConnected {
		t.Errorf("dto vendor=%q connected=%v, want github_copilot / false", dto.Vendor, dto.SubscriptionConnected)
	}
	models, err := e.routes.VendorAccountModels(e.ctx, dto.ID)
	if err != nil {
		t.Fatalf("VendorAccountModels: %v", err)
	}
	if len(models) != 0 {
		t.Errorf("model rows = %d, want 0", len(models))
	}
}

func TestCopilotAccountRaiseRefused(t *testing.T) {
	e := newVendorLifecycleEnv(t)
	setVendorSharingFlags(t, e.svc, true, true)
	acc := e.copilotAccount("cp-raise")

	for _, level := range []string{routing.VendorShareLevelShared, routing.VendorShareLevelFull} {
		_, err := e.svc.RaiseVendorAccountShareLevel(e.ctx, e.admin, acc.ID, level, []string{e.ag.ID})
		if !errors.Is(err, ErrVendorAccountNotShareable) {
			t.Errorf("raise to %s: err = %v, want ErrVendorAccountNotShareable", level, err)
		}
	}
	if got := e.reload(acc.ID).ShareLevel; got != routing.VendorShareLevelNone {
		t.Errorf("stored share level = %q, want none", got)
	}
}

// seedSharedCopilot writes a Copilot account at `shared`, linked to a resource group
// that a second user is provisioned into, straight through the store (the service
// refuses the raise).
func (e *vendorLifecycleEnv) seedSharedCopilot() (acc routing.VendorAccount, other string) {
	e.t.Helper()
	acc = e.copilotAccount("cp-seeded")
	rgID := e.linkToResourceGroup(acc.ID)
	other = "usr_cp_other"
	e.createUser(other, "user")
	e.mustProvisionResourceGroup(rgID, routing.ProvisionKindUser, other)
	if err := e.routes.UpdateVendorAccountShareLevel(e.ctx, acc.ID, routing.VendorShareLevelShared); err != nil {
		e.t.Fatalf("UpdateVendorAccountShareLevel: %v", err)
	}
	return e.reload(acc.ID), other
}

func TestCopilotEffectiveShareLevelAlwaysNone(t *testing.T) {
	e := newVendorLifecycleEnv(t)
	setVendorSharingFlags(t, e.svc, true, true)
	acc, other := e.seedSharedCopilot()
	if acc.ShareLevel != routing.VendorShareLevelShared {
		t.Fatalf("seeded stored level = %q, want shared", acc.ShareLevel)
	}
	if got := e.svc.effectiveVendorAccountShareLevel(e.ctx, acc); got != routing.VendorShareLevelNone {
		t.Errorf("effective level = %q, want none", got)
	}

	ownerAccounts, err := e.svc.VendorAccountsForRouting(e.ctx, e.admin)
	if err != nil {
		t.Fatalf("VendorAccountsForRouting(owner): %v", err)
	}
	if ids := accountIDs(ownerAccounts); len(ids) != 1 || ids[0] != acc.ID {
		t.Errorf("owner routable = %v, want just the own account", ids)
	}
	otherAccounts, err := e.svc.VendorAccountsForRouting(e.ctx, token(other, "user"))
	if err != nil {
		t.Fatalf("VendorAccountsForRouting(other): %v", err)
	}
	if ids := accountIDs(otherAccounts); len(ids) != 0 {
		t.Errorf("second principal routable = %v, want none", ids)
	}
}

func TestCopilotLowerStillAllowed(t *testing.T) {
	e := newVendorLifecycleEnv(t)
	setVendorSharingFlags(t, e.svc, true, true)
	acc, _ := e.seedSharedCopilot()

	if _, err := e.svc.LowerVendorAccountShareLevel(e.ctx, e.admin, acc.ID, routing.VendorShareLevelNone); err != nil {
		t.Fatalf("lower to none: %v", err)
	}
	if got := e.reload(acc.ID).ShareLevel; got != routing.VendorShareLevelNone {
		t.Errorf("stored share level = %q, want none", got)
	}
}
