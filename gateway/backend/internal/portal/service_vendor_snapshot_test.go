// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"fmt"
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

// costView is everything a client sees of a deleted account's money: the
// Activity rows' cost fields, the stats tiles and the groups.
type costView struct {
	rows   map[string]usage.Row
	totals usage.StatTotals
	groups map[string]UsageGroupDTO
	spend  map[string]float64
	days   map[string]VendorCostFigures
}

func viewCosts(t *testing.T, svc *Service) costView {
	t.Helper()
	stats, err := svc.UsageStats(vendorStatsPrincipal, usage.Query{})
	if err != nil {
		t.Fatal(err)
	}
	v := costView{rows: usageRowsByID(t, svc), totals: stats.Totals, groups: map[string]UsageGroupDTO{}, spend: map[string]float64{}}
	for _, dim := range []string{"model", "user"} {
		groups, err := svc.UsageGroups(vendorStatsPrincipal, usage.Query{}, dim)
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range groups {
			v.groups[dim+"/"+g.Key] = g
		}
	}
	totals, err := svc.vendorCostTotals(svc.newVendorPricer(context.Background()), usage.Query{ScopeAll: true}, usage.VendorGroupDay)
	if err != nil {
		t.Fatal(err)
	}
	v.days = map[string]VendorCostFigures{}
	for day, tot := range totals {
		v.days[day] = tot.figures()
	}
	for _, cur := range []string{vendorCostUnitEUR, vendorCostUnitUSD} {
		sp, _ := svc.loadVendorSpend(context.Background(), usage.Query{UserID: "u1"}, cur)
		if sp.failed {
			t.Fatalf("vendor spend in %s failed", cur)
		}
		v.spend[cur] = sp.amount
	}
	return v
}

func sameFloat(a, b *float64) bool {
	return (a == nil) == (b == nil) && (a == nil || near(*a, *b))
}

// wantSameCosts checks that the JSON-visible cost fields are equal (floats
// within 1e-9), estimated flags and unpriced counters included.
func wantSameCosts(t *testing.T, before, after costView) {
	t.Helper()
	if len(before.rows) != len(after.rows) {
		t.Fatalf("row count %d -> %d", len(before.rows), len(after.rows))
	}
	for id, b := range before.rows {
		a := after.rows[id]
		if !sameFloat(a.APIEquivUSD, b.APIEquivUSD) || !sameFloat(a.VendorCost, b.VendorCost) ||
			a.VendorCostUnit != b.VendorCostUnit || a.VendorCostMethod != b.VendorCostMethod ||
			!sameFloat(a.VendorCostFactor, b.VendorCostFactor) {
			t.Fatalf("row %s: before %s, after %s", id, describeRow(b), describeRow(a))
		}
	}
	bt, at := before.totals, after.totals
	if !near(bt.TotalAPIEquivUSD, at.TotalAPIEquivUSD) || !near(bt.TotalVendorCostEUR, at.TotalVendorCostEUR) ||
		!near(bt.TotalVendorCostUSD, at.TotalVendorCostUSD) || bt.VendorUnpricedRequests != at.VendorUnpricedRequests ||
		bt.TotalVendorCostEstimated != at.TotalVendorCostEstimated {
		t.Fatalf("totals: before %+v, after %+v", bt, at)
	}
	if len(before.groups) != len(after.groups) {
		t.Fatalf("groups %v -> %v", before.groups, after.groups)
	}
	for k, b := range before.groups {
		a, ok := after.groups[k]
		if !ok || !near(a.APIEquivUSD, b.APIEquivUSD) || !near(a.VendorCostEUR, b.VendorCostEUR) || !near(a.VendorCostUSD, b.VendorCostUSD) ||
			a.VendorUnpricedRequests != b.VendorUnpricedRequests || a.VendorCostEstimated != b.VendorCostEstimated {
			t.Fatalf("group %s: before %+v, after %+v", k, b, a)
		}
	}
	if len(before.days) == 0 || len(before.days) != len(after.days) {
		t.Fatalf("days %v -> %v", before.days, after.days)
	}
	for day, b := range before.days {
		a := after.days[day]
		if a.Requests != b.Requests || !near(a.APIEquivUSD, b.APIEquivUSD) || !near(a.Cost, b.Cost) || a.CostUnit != b.CostUnit ||
			!near(a.CostUSDExtra, b.CostUSDExtra) || a.Estimated != b.Estimated || a.UnpricedRequests != b.UnpricedRequests {
			t.Fatalf("day %s: before %+v, after %+v", day, b, a)
		}
	}
	for cur, b := range before.spend {
		if !near(b, after.spend[cur]) {
			t.Fatalf("spend in %s: before %v, after %v", cur, b, after.spend[cur])
		}
	}
}

func describeRow(r usage.Row) string {
	f := func(p *float64) any {
		if p == nil {
			return nil
		}
		return *p
	}
	return fmt.Sprintf("equiv=%v cost=%v %q method=%q factor=%v", f(r.APIEquivUSD), f(r.VendorCost), r.VendorCostUnit, r.VendorCostMethod, f(r.VendorCostFactor))
}

func TestDeletedAccountRowsKeepCost(t *testing.T) {
	cases := map[string]struct {
		build func(t *testing.T) (*Service, string)
		want  func(t *testing.T, v costView)
	}{
		"api key": {
			build: func(t *testing.T) (*Service, string) {
				return vendorStatsService(t, routing.VendorAuthAPIKey, 1.10, vendorStatEvent("e1", "x-model"), vendorStatEvent("e3", "no-such-model-xyz")), "acc_1"
			},
			want: func(t *testing.T, v costView) {
				wantRowCost(t, v.rows["e1"], 0.010/1.10, "EUR", vendorCostAPIPrice)
				if v.totals.VendorUnpricedRequests != 1 {
					t.Fatalf("totals = %+v", v.totals)
				}
			},
		},
		"subscription learned": {
			build: func(t *testing.T) (*Service, string) {
				events := learnedWindow("a", at(2, 10, 0), resW1, weekMinutes, 2)
				events = append(events, subRow("t", at(2, 10, 30), 0.80, -1, &resW1, weekMinutes))
				return subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)}, events...), "acc_1"
			},
			want: func(t *testing.T, v costView) {
				wantRowCost(t, v.rows["t"], 0.80*2/100*wantWindowPrice(100, weekMinutes), "EUR", vendorCostLearned)
				if !v.totals.TotalVendorCostEstimated || v.rows["t"].VendorCostFactor == nil {
					t.Fatalf("estimated %v, factor %v", v.totals.TotalVendorCostEstimated, v.rows["t"].VendorCostFactor)
				}
			},
		},
		"copilot stated": {
			build: func(t *testing.T) (*Service, string) {
				svc := copilotCostService(t, 1.10)
				rec := usage.NewRecorder()
				svc.usage = rec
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
				return svc, "acc_c"
			},
			want: func(t *testing.T, v costView) {
				wantRowCost(t, v.rows["c1"], 0.000105/1.10, "EUR", vendorCostStated)
			},
		},
		"unpriced": {
			build: func(t *testing.T) (*Service, string) {
				return vendorStatsService(t, routing.VendorAuthAPIKey, 1.10, vendorStatEvent("e1", "no-such-model-xyz"), vendorStatEvent("e2", "no-such-model-xyz")), "acc_1"
			},
			want: func(t *testing.T, v costView) {
				if v.totals.VendorUnpricedRequests != 2 || v.rows["e1"].VendorCost != nil || v.rows["e1"].VendorCostMethod != "none" {
					t.Fatalf("totals %+v, row %s", v.totals, describeRow(v.rows["e1"]))
				}
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			svc, acc := tc.build(t)
			enableVendorAccountsOn(t, svc)
			before := viewCosts(t, svc)
			tc.want(t, before)

			deleteAcc(t, svc, acc)

			after := viewCosts(t, svc)
			wantSameCosts(t, before, after)
			tc.want(t, after)
		})
	}
}

func TestDeletedAccountBudgetSpendUnchanged(t *testing.T) {
	svc := vendorStatsService(t, routing.VendorAuthAPIKey, 1.10, vendorStatEvent("e1", "x-model"), vendorStatEvent("e2", "x-model"))
	enableVendorAccountsOn(t, svc)
	q := usage.Query{UserID: "u1"}
	before, _ := svc.loadVendorSpend(context.Background(), q, vendorCostUnitEUR)
	if before.failed || !near(before.amount, 0.020/1.10) {
		t.Fatalf("spend before = %+v, want %v", before, 0.020/1.10)
	}

	deleteAcc(t, svc, "acc_1")

	after, _ := svc.loadVendorSpend(context.Background(), q, vendorCostUnitEUR)
	if after.failed || !near(after.amount, before.amount) {
		t.Fatalf("spend after delete = %+v, want %v", after, before.amount)
	}
}

func TestSnapshotIgnoredWhileAccountExists(t *testing.T) {
	svc := vendorStatsService(t, routing.VendorAuthAPIKey, 1.10, vendorStatEvent("e1", "x-model"))
	bogus, bogusCost := 99.0, 77.0
	err := svc.usage.(*usage.Recorder).WriteAccountSnapshots(context.Background(), []usage.RowSnapshot{{EventID: "e1", Snapshot: usage.AccountSnapshot{
		Name: "old", OwnerUserID: "u1", DeletedAt: fixedDeleteClock, APIEquivUSD: &bogus,
		VendorCost: &bogusCost, VendorCostUnit: vendorCostUnitUSD, VendorCostMethod: string(vendorCostManual),
	}}})
	if err != nil {
		t.Fatal(err)
	}

	v := viewCosts(t, svc)

	wantRowCost(t, v.rows["e1"], 0.010/1.10, "EUR", vendorCostAPIPrice)
	if !near(*v.rows["e1"].APIEquivUSD, 0.010) || !near(v.totals.TotalAPIEquivUSD, 0.010) ||
		!near(v.totals.TotalVendorCostEUR, 0.010/1.10) || v.totals.TotalVendorCostEstimated {
		t.Fatalf("row %s, totals %+v, want the live 0.010", describeRow(v.rows["e1"]), v.totals)
	}
}

func TestAccountDeletedBeforeFeatureKeepsFallback(t *testing.T) {
	ev := vendorStatEvent("e1", "x-model")
	ev.AccountID = "acc_gone"
	svc := vendorStatsService(t, routing.VendorAuthAPIKey, 1.10, ev)

	v := viewCosts(t, svc)

	r := v.rows["e1"]
	if r.VendorCostMethod != "none" || r.VendorCost != nil || r.APIEquivUSD == nil || !near(*r.APIEquivUSD, 0.010) {
		t.Fatalf("row = %s, want the API-equivalent only and method none", describeRow(r))
	}
	if !near(v.totals.TotalAPIEquivUSD, 0.010) || v.totals.TotalVendorCostEUR != 0 || v.totals.TotalVendorCostUSD != 0 {
		t.Fatalf("totals = %+v", v.totals)
	}
}

// TestSplitIgnoresSnapshotOfLiveAccount: rows of a live account that carry a
// snapshot (a delete that failed after writing it) come back in buckets of
// their own (here x and y, which straddle the price change, and z and w); the price-change split must still price them like the rest.
func TestSplitIgnoresSnapshotOfLiveAccount(t *testing.T) {
	prices := []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, floatPtr(1.5)), eurPrice("p2", at(5, 0, 0), 200, floatPtr(1.5))}
	events := []usage.Event{subRow("x", at(3, 10, 0), 0.80, -1, nil, 0), subRow("y", at(7, 10, 0), 1.60, -1, nil, 0), subRow("z", at(8, 10, 0), 0.40, -1, nil, 0), subRow("w", at(4, 10, 0), 0.20, -1, nil, 0)}
	plain := subscriptionService(t, 1.10, prices, events...)
	want, err := plain.UsageStats(vendorStatsPrincipal, usage.Query{})
	if err != nil {
		t.Fatal(err)
	}

	svc := subscriptionService(t, 1.10, prices, events...)
	bogus, bogusCost := 99.0, 77.0
	snap := usage.AccountSnapshot{
		Name: "old", OwnerUserID: "u1", DeletedAt: fixedDeleteClock, APIEquivUSD: &bogus,
		VendorCost: &bogusCost, VendorCostUnit: vendorCostUnitEUR, VendorCostMethod: string(vendorCostManual),
	}
	err = svc.usage.(*usage.Recorder).WriteAccountSnapshots(context.Background(), []usage.RowSnapshot{{EventID: "x", Snapshot: snap}, {EventID: "y", Snapshot: snap}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := svc.UsageStats(vendorStatsPrincipal, usage.Query{})
	if err != nil {
		t.Fatal(err)
	}

	w, g := want.Totals, got.Totals
	if !near(g.TotalAPIEquivUSD, w.TotalAPIEquivUSD) || !near(g.TotalVendorCostEUR, w.TotalVendorCostEUR) ||
		!near(g.TotalVendorCostUSD, w.TotalVendorCostUSD) || g.VendorUnpricedRequests != w.VendorUnpricedRequests ||
		g.TotalVendorCostEstimated != w.TotalVendorCostEstimated {
		t.Fatalf("totals with snapshot %+v, without %+v", g, w)
	}
}
