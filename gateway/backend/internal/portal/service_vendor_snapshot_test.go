// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"strconv"
	"testing"
	"time"
)

// The delete-snapshot tests run on the fixtures of service_vendor_cost_test.go
// and vendor_cost_resolver_test.go: account acc_1 (or Copilot acc_c) owned by
// u1, the override x-model, and an in-memory usage.Recorder.

// enableVendorAccountsOn switches the vendor-accounts master flag on in svc's
// existing settings store, so DeleteVendorAccount runs.
func enableVendorAccountsOn(t *testing.T, svc *Service) {
	t.Helper()
	if err := svc.settings.SetSystemSetting(context.Background(), vendorAccountsEnabledKey, strconv.FormatBool(true), time.Time{}); err != nil {
		t.Fatal(err)
	}
}

// snapshotsByID reads every recorded row's snapshot back from the recorder.
func snapshotsByID(t *testing.T, svc *Service) map[string]*usage.AccountSnapshot {
	t.Helper()
	rec, ok := svc.usage.(interface{ All() []usage.Event })
	if !ok {
		t.Fatalf("usage store is %T, want one backed by a *usage.Recorder", svc.usage)
	}
	out := map[string]*usage.AccountSnapshot{}
	for _, e := range rec.All() {
		out[e.ID] = e.AccountSnapshot
	}
	return out
}

func deleteAcc(t *testing.T, svc *Service, id string) {
	t.Helper()
	if deleted, err := svc.DeleteVendorAccount(context.Background(), vendorStatsPrincipal, id); err != nil || !deleted {
		t.Fatalf("DeleteVendorAccount(%s) = %v, %v", id, deleted, err)
	}
}

// wantSnapshotOf checks that snap froze exactly what the live row showed: the
// API-equivalent, the cost (before conversion: live cost * usdPerEUR for a
// converted USD cost), its method and factor, plus the account's name, owner
// and the delete instant.
func wantSnapshotOf(t *testing.T, id, name string, snap *usage.AccountSnapshot, live usage.Row, unit string, usdPerEUR float64, deletedAt time.Time) {
	t.Helper()
	if snap == nil {
		t.Fatalf("row %s: no snapshot", id)
	}
	if snap.Name != name || snap.OwnerUserID != "u1" || !snap.DeletedAt.Equal(deletedAt) {
		t.Fatalf("row %s: name/owner/deleted = %q %q %v, want %q u1 %v", id, snap.Name, snap.OwnerUserID, snap.DeletedAt, name, deletedAt)
	}
	if (snap.APIEquivUSD == nil) != (live.APIEquivUSD == nil) || snap.APIEquivUSD != nil && !near(*snap.APIEquivUSD, *live.APIEquivUSD) {
		t.Fatalf("row %s: APIEquivUSD = %v, live %v", id, snap.APIEquivUSD, live.APIEquivUSD)
	}
	if snap.VendorCostMethod != live.VendorCostMethod {
		t.Fatalf("row %s: method %q, live %q", id, snap.VendorCostMethod, live.VendorCostMethod)
	}
	if live.VendorCost == nil {
		if snap.VendorCost != nil || snap.VendorCostUnit != "" {
			t.Fatalf("row %s: cost %v %q, want none", id, snap.VendorCost, snap.VendorCostUnit)
		}
	} else {
		want := *live.VendorCost
		if unit == vendorCostUnitUSD && live.VendorCostUnit == vendorCostUnitEUR {
			want *= usdPerEUR
		}
		if snap.VendorCost == nil || !near(*snap.VendorCost, want) || snap.VendorCostUnit != unit {
			t.Fatalf("row %s: cost %v %q, want %v %q", id, snap.VendorCost, snap.VendorCostUnit, want, unit)
		}
	}
	if (snap.VendorCostFactor == nil) != (live.VendorCostFactor == nil) || snap.VendorCostFactor != nil && !near(*snap.VendorCostFactor, *live.VendorCostFactor) {
		t.Fatalf("row %s: factor %v, live %v", id, snap.VendorCostFactor, live.VendorCostFactor)
	}
}

// fixedDeleteClock is the clock the delete tests run on; deletedAt is its
// instant at whole seconds.
var fixedDeleteClock = time.Date(2026, 12, 20, 9, 30, 15, 700_000_000, time.UTC)

func TestDeleteSnapshotsAPIKeyRows(t *testing.T) {
	cheap := vendorStatEvent("e2", "x-model")
	cheap.InputTokens, cheap.OutputTokens = 500, 0
	svc := vendorStatsService(t, routing.VendorAuthAPIKey, 1.10,
		vendorStatEvent("e1", "x-model"), cheap, vendorStatEvent("e3", "no-such-model-xyz"))
	svc.clock = func() time.Time { return fixedDeleteClock }
	enableVendorAccountsOn(t, svc)
	live := usageRowsByID(t, svc)

	deleteAcc(t, svc, "acc_1")

	snaps := snapshotsByID(t, svc)
	deletedAt := fixedDeleteClock.Truncate(time.Second)
	for _, id := range []string{"e1", "e2", "e3"} {
		wantSnapshotOf(t, id, "acc", snaps[id], live[id], vendorCostUnitUSD, 1.10, deletedAt)
	}
	if s := snaps["e1"]; s.VendorCostMethod != "api_price" || !near(*s.VendorCost, 0.010) {
		t.Fatalf("e1 snapshot = %+v, want 0.010 USD api_price", s)
	}
	if s := snaps["e3"]; s.APIEquivUSD != nil || s.VendorCost != nil || s.VendorCostMethod != "none" {
		t.Fatalf("unpriced e3 snapshot = %+v", s)
	}
}

func TestDeleteSnapshotsSubscriptionShare(t *testing.T) {
	events := learnedWindow("a", at(2, 10, 0), resW1, weekMinutes, 2)
	events = append(events, subRow("t", at(2, 10, 30), 0.80, -1, &resW1, weekMinutes))
	svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)}, events...)
	svc.clock = func() time.Time { return fixedDeleteClock }
	enableVendorAccountsOn(t, svc)
	live := usageRowsByID(t, svc)
	wantRowCost(t, live["t"], 0.80*2/100*wantWindowPrice(100, weekMinutes), "EUR", vendorCostLearned)

	deleteAcc(t, svc, "acc_1")

	snaps := snapshotsByID(t, svc)
	deletedAt := fixedDeleteClock.Truncate(time.Second)
	for _, e := range events {
		wantSnapshotOf(t, e.ID, "acc", snaps[e.ID], live[e.ID], vendorCostUnitEUR, 1.10, deletedAt)
	}
	if s := snaps["t"]; s.VendorCostMethod != "learned" || s.VendorCostFactor == nil || !near(*s.VendorCostFactor, 2) {
		t.Fatalf("t snapshot = %+v, want learned with factor 2", s)
	}
}

func TestDeleteSnapshotsCopilotStatedCost(t *testing.T) {
	svc := copilotCostService(t, 1.10)
	rec := usage.NewRecorder()
	svc.usage = rec
	svc.clock = func() time.Time { return fixedDeleteClock }
	enableVendorAccountsOn(t, svc)
	stated, statedImage := 0.000105, 0.00594
	tok := copilotRow("x-model", &stated).Event
	tok.ID, tok.UserID = "c1", "u1"
	img := copilotRow("x-model", &statedImage).Event
	img.ID, img.UserID = "c2", "u1"
	img.InputTokens, img.OutputTokens = 0, 0
	img.BillingUnit, img.BillingQuantity = usage.BillingUnitImage, 1
	for _, e := range []usage.Event{tok, img} {
		if err := rec.Record(e); err != nil {
			t.Fatal(err)
		}
	}
	live := usageRowsByID(t, svc)

	deleteAcc(t, svc, "acc_c")

	snaps := snapshotsByID(t, svc)
	deletedAt := fixedDeleteClock.Truncate(time.Second)
	for _, id := range []string{"c1", "c2"} {
		wantSnapshotOf(t, id, "copilot", snaps[id], live[id], vendorCostUnitUSD, 1.10, deletedAt)
		if snaps[id].VendorCostMethod != "stated" {
			t.Fatalf("row %s method = %q, want stated", id, snaps[id].VendorCostMethod)
		}
	}
	if s := snaps["c1"]; !near(*s.VendorCost, stated) || s.APIEquivUSD == nil || !near(*s.APIEquivUSD, 0.010) {
		t.Fatalf("token row snapshot = %+v", s)
	}
	if s := snaps["c2"]; !near(*s.VendorCost, statedImage) || s.APIEquivUSD != nil {
		t.Fatalf("image row snapshot = %+v, want the stated cost and no API-equivalent", s)
	}
}

// failingSnapshotUsage is a usage store whose snapshot write fails.
type failingSnapshotUsage struct {
	*usage.Recorder
	err error
}

func (f failingSnapshotUsage) WriteAccountSnapshots(context.Context, []usage.RowSnapshot) error {
	return f.err
}

func TestDeleteAbortsWhenSnapshotFails(t *testing.T) {
	svc := vendorStatsService(t, routing.VendorAuthAPIKey, 1.10, vendorStatEvent("e1", "x-model"))
	enableVendorAccountsOn(t, svc)
	boom := errors.New("snapshot boom")
	svc.usage = failingSnapshotUsage{Recorder: svc.usage.(*usage.Recorder), err: boom}

	deleted, err := svc.DeleteVendorAccount(context.Background(), vendorStatsPrincipal, "acc_1")
	if !errors.Is(err, boom) || deleted {
		t.Fatalf("DeleteVendorAccount = %v, %v, want false and the snapshot error", deleted, err)
	}
	if _, err := svc.routes.VendorAccountByID(context.Background(), "acc_1"); err != nil {
		t.Fatalf("account gone after a failed snapshot: %v", err)
	}
}

func TestDeleteSweepsLateRows(t *testing.T) {
	events := learnedWindow("a", at(2, 10, 0), resW1, weekMinutes, 2)
	events = append(events, subRow("t", at(2, 10, 30), 0.80, -1, &resW1, weekMinutes))
	svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)}, events...)
	svc.clock = func() time.Time { return fixedDeleteClock }
	enableVendorAccountsOn(t, svc)
	var scheduled []func()
	var delays []time.Duration
	svc.afterFunc = func(d time.Duration, f func()) {
		delays = append(delays, d)
		scheduled = append(scheduled, f)
	}
	live := usageRowsByID(t, svc)

	deleteAcc(t, svc, "acc_1")
	if len(scheduled) != 1 || delays[0] != vendorDeleteLateSweepDelay {
		t.Fatalf("scheduled %d sweeps with delays %v, want one after %v", len(scheduled), delays, vendorDeleteLateSweepDelay)
	}
	// a request still in flight at the delete lands in the same window; the
	// account's prices are gone, so only the pricer captured before the delete
	// can still price it
	late := subRow("late", at(2, 10, 31), 0.80, -1, &resW1, weekMinutes)
	if err := svc.usage.(*usage.Recorder).Record(late); err != nil {
		t.Fatal(err)
	}
	if s := snapshotsByID(t, svc)["late"]; s != nil {
		t.Fatalf("late row snapshotted before the sweep: %+v", s)
	}
	scheduled[0]()

	s := snapshotsByID(t, svc)["late"]
	wantSnapshotOf(t, "late", "acc", s, live["t"], vendorCostUnitEUR, 1.10, fixedDeleteClock.Truncate(time.Second))
	if s.VendorCostMethod != "learned" {
		t.Fatalf("late row method = %q, want learned", s.VendorCostMethod)
	}
}

// flakyDeleteRoutes is a routing store whose first DeleteVendorAccount fails.
type flakyDeleteRoutes struct {
	routing.Store
	failures int
}

func (f *flakyDeleteRoutes) DeleteVendorAccount(ctx context.Context, id string) error {
	if f.failures > 0 {
		f.failures--
		return errors.New("route delete boom")
	}
	return f.Store.DeleteVendorAccount(ctx, id)
}

func TestRetriedDeleteOverwritesSnapshot(t *testing.T) {
	svc := vendorStatsService(t, routing.VendorAuthAPIKey, 1.10, vendorStatEvent("e1", "x-model"), vendorStatEvent("e2", "x-model"))
	enableVendorAccountsOn(t, svc)
	svc.routes = &flakyDeleteRoutes{Store: svc.routes, failures: 1}
	first, second := fixedDeleteClock, fixedDeleteClock.Add(time.Hour)
	svc.clock = func() time.Time { return first }

	if deleted, err := svc.DeleteVendorAccount(context.Background(), vendorStatsPrincipal, "acc_1"); err == nil || deleted {
		t.Fatalf("first DeleteVendorAccount = %v, %v, want the route error", deleted, err)
	}
	svc.clock = func() time.Time { return second }
	deleteAcc(t, svc, "acc_1")

	for id, s := range snapshotsByID(t, svc) {
		if s == nil || !s.DeletedAt.Equal(second.Truncate(time.Second)) {
			t.Fatalf("row %s snapshot = %+v, want DeletedAt of the second delete %v", id, s, second.Truncate(time.Second))
		}
	}
}

// failingPricesRoutes is a routing store whose price-history read fails.
type failingPricesRoutes struct {
	routing.Store
	err error
}

func (f failingPricesRoutes) VendorAccountPrices(context.Context, string) ([]routing.VendorAccountPrice, error) {
	return nil, f.err
}

// failingCalibrationUsage is a usage store whose calibration read (the
// account's events of a window) fails.
type failingCalibrationUsage struct {
	*usage.Recorder
	err error
}

func (f failingCalibrationUsage) VendorAccountEvents(context.Context, string, time.Time, time.Time) ([]usage.Event, error) {
	return nil, f.err
}

// TestDeleteAbortsWhenPricingInputsFail: a subscription row priced without
// its price history or its calibration rows would be frozen as degraded for
// good (the inputs cascade away with the account), so such a read error
// fails the delete; the live read path with the same stores still degrades
// softly.
func TestDeleteAbortsWhenPricingInputsFail(t *testing.T) {
	boom := errors.New("pricing input boom")
	for name, broken := range map[string]func(svc *Service){
		"price history": func(svc *Service) { svc.routes = failingPricesRoutes{Store: svc.routes, err: boom} },
		"calibration rows": func(svc *Service) {
			svc.usage = failingCalibrationUsage{Recorder: svc.usage.(*usage.Recorder), err: boom}
		},
	} {
		t.Run(name, func(t *testing.T) {
			events := learnedWindow("a", at(2, 10, 0), resW1, weekMinutes, 2)
			events = append(events, subRow("t", at(2, 10, 30), 0.80, -1, &resW1, weekMinutes))
			svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)}, events...)
			enableVendorAccountsOn(t, svc)
			broken(svc)

			live := usageRowsByID(t, svc)["t"]
			if live.APIEquivUSD == nil || !near(*live.APIEquivUSD, 0.80) || live.VendorCostMethod == string(vendorCostLearned) {
				t.Fatalf("live row with a failing input = equiv %v method %q, want 0.80 and a degraded method", live.APIEquivUSD, live.VendorCostMethod)
			}

			deleted, err := svc.DeleteVendorAccount(context.Background(), vendorStatsPrincipal, "acc_1")
			if !errors.Is(err, boom) || deleted {
				t.Fatalf("DeleteVendorAccount = %v, %v, want false and the read error", deleted, err)
			}
			if _, err := svc.routes.VendorAccountByID(context.Background(), "acc_1"); err != nil {
				t.Fatalf("account gone after a failed pricing read: %v", err)
			}
			for id, s := range snapshotsByID(t, svc) {
				if s != nil {
					t.Fatalf("row %s snapshotted with a failing input: %+v", id, s)
				}
			}
		})
	}
}
