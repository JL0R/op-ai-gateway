// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"testing"
	"time"
)

// copilotCostService is vendorCostService with a second account, acc_c, a
// GitHub Copilot subscription (an account's vendor is immutable); copilotRow
// uses it.
func copilotCostService(t *testing.T, usdPerEUR float64) *Service {
	t.Helper()
	svc := vendorCostService(t, routing.VendorAuthSubscription, usdPerEUR)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	if err := svc.routes.CreateVendorAccount(context.Background(), routing.VendorAccount{
		ID: "acc_c", OwnerUserID: "u1", Vendor: routing.VendorGitHubCopilot, AuthType: routing.VendorAuthSubscription,
		Name: "copilot", Status: routing.VendorAccountStatusActive, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	return svc
}

func copilotRow(model string, stated *float64) usage.Row {
	r := vendorCostRow("acc_c", model)
	r.CreatedAt = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	r.VendorCostUSD = stated
	return r
}

// TestCopilotRowCostIsStated: the stated USD cost is the row's vendor cost,
// converted like any USD cost, with no price-table involvement (the model is
// not in the table at all and the account has no plan price).
func TestCopilotRowCostIsStated(t *testing.T) {
	stated := 0.000105
	svc := copilotCostService(t, 0)
	rows := []usage.Row{copilotRow("no-such-model-xyz", &stated)}
	svc.attachVendorCost(context.Background(), vendorStatsPrincipal, rows)
	r := rows[0]
	if r.VendorCost == nil || !near(*r.VendorCost, stated) || r.VendorCostUnit != "USD" || r.VendorCostMethod != "stated" {
		t.Fatalf("cost = %v %q %q, want %v USD stated", r.VendorCost, r.VendorCostUnit, r.VendorCostMethod, stated)
	}
	if r.APIEquivUSD != nil {
		t.Fatalf("APIEquivUSD = %v, want nil for an unpriced model", *r.APIEquivUSD)
	}

	// EUR viewer: converted like every other USD cost.
	svc = copilotCostService(t, 1.10)
	rows = []usage.Row{copilotRow("x-model", &stated)}
	svc.attachVendorCost(context.Background(), vendorStatsPrincipal, rows)
	r = rows[0]
	if r.VendorCost == nil || !near(*r.VendorCost, stated/1.10) || r.VendorCostUnit != "EUR" || r.VendorCostMethod != "stated" {
		t.Fatalf("EUR cost = %v %q %q", r.VendorCost, r.VendorCostUnit, r.VendorCostMethod)
	}
	if r.APIEquivUSD == nil || !near(*r.APIEquivUSD, 0.010) {
		t.Fatalf("APIEquivUSD = %v, want 0.010 (still shown for a priced model)", r.APIEquivUSD)
	}
}

// TestCopilotRowWithoutStatedCostFallsBack: no stated cost prices the row like
// any subscription row, through the price table and the plan share.
func TestCopilotRowWithoutStatedCostFallsBack(t *testing.T) {
	svc := copilotCostService(t, 1.10)
	if err := svc.routes.AddVendorAccountPrice(context.Background(), routing.VendorAccountPrice{
		ID: "p1", AccountID: "acc_c", ValidFrom: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		MonthlyPrice: 100, Currency: "EUR", ManualFactor: floatPtr(1.5),
	}); err != nil {
		t.Fatal(err)
	}
	rows := []usage.Row{copilotRow("x-model", nil)}
	svc.attachVendorCost(context.Background(), vendorStatsPrincipal, rows)
	r := rows[0]
	want := 0.010 * 1.5 / 100 * (100 * 7 / 30.4375)
	if r.VendorCost == nil || !near(*r.VendorCost, want) || r.VendorCostUnit != "EUR" || r.VendorCostMethod != "manual" {
		t.Fatalf("cost = %v %q %q, want %v EUR manual", r.VendorCost, r.VendorCostUnit, r.VendorCostMethod, want)
	}
}

// TestOtherVendorsCostUnchanged: a stored cost on a non-Copilot row (it cannot
// occur, but must not matter) and an OpenAI subscription row price as before.
func TestOtherVendorsCostUnchanged(t *testing.T) {
	svc := vendorCostService(t, routing.VendorAuthSubscription, 1.10)
	if err := svc.routes.AddVendorAccountPrice(context.Background(), routing.VendorAccountPrice{
		ID: "p1", AccountID: "acc_1", ValidFrom: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		MonthlyPrice: 100, Currency: "EUR", ManualFactor: floatPtr(1.5),
	}); err != nil {
		t.Fatal(err)
	}
	stated := 9.0
	want := 0.010 * 1.5 / 100 * (100 * 7 / 30.4375)
	for _, v := range []*float64{nil, &stated} {
		row := copilotRow("x-model", v)
		row.AccountID = "acc_1"
		rows := []usage.Row{row}
		svc.attachVendorCost(context.Background(), vendorStatsPrincipal, rows)
		r := rows[0]
		if r.VendorCost == nil || !near(*r.VendorCost, want) || r.VendorCostMethod != "manual" {
			t.Fatalf("stated=%v: cost = %v %q, want %v manual", v, r.VendorCost, r.VendorCostMethod, want)
		}
	}
}

// TestCopilotBucketsMixStatedAndEstimated: a stated bucket adds its stated sum
// (never priced a second time), an unstated one prices through the table.
func TestCopilotBucketsMixStatedAndEstimated(t *testing.T) {
	svc := copilotCostService(t, 0)
	if err := svc.routes.AddVendorAccountPrice(context.Background(), routing.VendorAccountPrice{
		ID: "p1", AccountID: "acc_c", ValidFrom: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		MonthlyPrice: 100, Currency: "USD", ManualFactor: floatPtr(1),
	}); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	stated := usage.VendorTokenBucket{
		AccountID: "acc_c", ProviderModel: "x-model", Requests: 2, StatedCostRows: 2, StatedCostUSD: 0.03,
		InputTokens: 2000, OutputTokens: 2000, FirstAt: at, LastAt: at,
	}
	unstated := usage.VendorTokenBucket{
		AccountID: "acc_c", ProviderModel: "x-model", Requests: 1,
		InputTokens: 1000, OutputTokens: 1000, FirstAt: at, LastAt: at,
	}
	only := svc.priceVendorBuckets(context.Background(), usage.Query{}, "", []usage.VendorTokenBucket{stated})[""]
	if !near(only.CostUSD, 0.03) || only.Estimated {
		t.Fatalf("stated only = %+v, want 0.03 USD, not an estimate", only)
	}
	est := svc.priceVendorBuckets(context.Background(), usage.Query{}, "", []usage.VendorTokenBucket{unstated})[""]
	both := svc.priceVendorBuckets(context.Background(), usage.Query{}, "", []usage.VendorTokenBucket{stated, unstated})[""]
	if est.CostUSD <= 0 || !near(both.CostUSD, 0.03+est.CostUSD) || !both.Estimated {
		t.Fatalf("mixed = %+v, unstated alone = %+v", both, est)
	}
}

// TestCopilotCostLimitBlocks: a total cost limit counts the stated costs, so
// the reading VendorLimitsFor hands the gateway's vendorCostGate is blocked.
func TestCopilotCostLimitBlocks(t *testing.T) {
	e := newVendorLimitsEnv(t)
	if err := e.routes.CreateVendorAccount(e.ctx, routing.VendorAccount{
		ID: "acc_cop", OwnerUserID: vendorAuthzOwnerID, Vendor: routing.VendorGitHubCopilot, AuthType: routing.VendorAuthSubscription,
		Name: "copilot", Status: routing.VendorAccountStatusActive, CreatedAt: e.now, UpdatedAt: e.now,
	}); err != nil {
		t.Fatal(err)
	}
	e.accountLimit("acc_cop", routing.VendorCostLimitTotal, 0.02, "USD")
	for i, usd := range []float64{0.01, 0.02} {
		ev := usage.Event{
			ID: "c" + string(rune('1'+i)), UserID: vendorAuthzOwnerID, AccountID: "acc_cop", Model: "m", ProviderModel: "not-in-the-table",
			InputTokens: 10, OutputTokens: 10, CreatedAt: e.now.Add(-time.Hour), VendorWindowPct: -1, VendorCostUSD: f64(usd),
		}
		if err := e.rec.Record(ev); err != nil {
			t.Fatal(err)
		}
	}
	readings, err := e.svc.VendorLimitsFor(e.ctx, token(vendorAuthzOwnerID), "acc_cop")
	if err != nil || len(readings) != 1 {
		t.Fatalf("VendorLimitsFor = %+v, %v", readings, err)
	}
	if r := readings[0]; r.Kind != VendorLimitTotal || !near(r.Spend, 0.03) || r.Status != VendorLimitBlocked {
		t.Fatalf("reading = %+v, want total spend 0.03 blocked", r)
	}
}

// TestCopilotImageRowCostIsStated: a Copilot image row (non-token) with a
// stated cost gets that cost as its vendor cost, and no API-equivalent (it has
// no tokens to price); an image row without a stated cost stays unpriced, as
// every non-token row was.
func TestCopilotImageRowCostIsStated(t *testing.T) {
	stated := 0.00594
	svc := copilotCostService(t, 0)
	img := copilotRow("x-model", &stated)
	img.InputTokens, img.OutputTokens = 0, 0
	img.BillingUnit, img.BillingQuantity = usage.BillingUnitImage, 1
	bare := img
	bare.VendorCostUSD = nil
	rows := []usage.Row{img, bare}
	svc.attachVendorCost(context.Background(), vendorStatsPrincipal, rows)
	r := rows[0]
	if r.VendorCost == nil || !near(*r.VendorCost, stated) || r.VendorCostUnit != "USD" || r.VendorCostMethod != "stated" {
		t.Fatalf("image cost = %v %q %q, want %v USD stated", r.VendorCost, r.VendorCostUnit, r.VendorCostMethod, stated)
	}
	if r.APIEquivUSD != nil {
		t.Fatalf("image APIEquivUSD = %v, want nil (no tokens)", *r.APIEquivUSD)
	}
	if r.BillingUnit != usage.BillingUnitImage || r.BillingQuantity != 1 {
		t.Fatalf("image billing = %q x %v, want image x 1", r.BillingUnit, r.BillingQuantity)
	}
	if b := rows[1]; b.VendorCost != nil || b.APIEquivUSD != nil || b.VendorCostMethod != "" {
		t.Fatalf("unstated image row priced: cost %v equiv %v method %q", b.VendorCost, b.APIEquivUSD, b.VendorCostMethod)
	}
}

// TestCopilotImageCostLimitBlocks: an image row's stated cost counts toward the
// account's total cost limit, alone and beside a token row, once each.
func TestCopilotImageCostLimitBlocks(t *testing.T) {
	e := newVendorLimitsEnv(t)
	if err := e.routes.CreateVendorAccount(e.ctx, routing.VendorAccount{
		ID: "acc_cop", OwnerUserID: vendorAuthzOwnerID, Vendor: routing.VendorGitHubCopilot, AuthType: routing.VendorAuthSubscription,
		Name: "copilot", Status: routing.VendorAccountStatusActive, CreatedAt: e.now, UpdatedAt: e.now,
	}); err != nil {
		t.Fatal(err)
	}
	e.accountLimit("acc_cop", routing.VendorCostLimitTotal, 0.02, "USD")
	for _, ev := range []usage.Event{
		{
			ID: "i1", UserID: vendorAuthzOwnerID, AccountID: "acc_cop", Model: "gpt-image-2.5-flare", ProviderModel: "gpt-image-2.5-flare",
			BillingUnit: usage.BillingUnitImage, BillingQuantity: 1, CreatedAt: e.now.Add(-time.Hour), VendorWindowPct: -1, VendorCostUSD: f64(0.025),
		},
		{
			ID: "i2", UserID: vendorAuthzOwnerID, AccountID: "acc_cop", Model: "gpt-image-2.5-flare", ProviderModel: "gpt-image-2.5-flare",
			BillingUnit: usage.BillingUnitImage, BillingQuantity: 1, CreatedAt: e.now.Add(-time.Hour), VendorWindowPct: -1,
		},
		{
			ID: "t1", UserID: vendorAuthzOwnerID, AccountID: "acc_cop", Model: "m", ProviderModel: "not-in-the-table",
			InputTokens: 10, OutputTokens: 10, CreatedAt: e.now.Add(-time.Hour), VendorWindowPct: -1, VendorCostUSD: f64(0.01),
		},
	} {
		if err := e.rec.Record(ev); err != nil {
			t.Fatal(err)
		}
	}
	readings, err := e.svc.VendorLimitsFor(e.ctx, token(vendorAuthzOwnerID), "acc_cop")
	if err != nil || len(readings) != 1 {
		t.Fatalf("VendorLimitsFor = %+v, %v", readings, err)
	}
	if r := readings[0]; r.Kind != VendorLimitTotal || !near(r.Spend, 0.035) || r.Status != VendorLimitBlocked {
		t.Fatalf("reading = %+v, want total spend 0.035 (image 0.025 + chat 0.01) blocked", r)
	}
}
