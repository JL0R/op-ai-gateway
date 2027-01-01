// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package usage

import (
	"context"
	"sort"
	"testing"
	"time"
)

func TestRecorderVendorTokenSums(t *testing.T) {
	r := NewRecorder()
	now := time.Now()
	for _, e := range []Event{
		{ID: "v1", UserID: "u1", AccountID: "acc-1", Model: "gpt", ProviderModel: "gpt-5", InputTokens: 100, OutputTokens: 10, CachedTokens: 5, CreatedAt: now},
		{ID: "v2", UserID: "u1", AccountID: "acc-1", Model: "gpt", ProviderModel: "gpt-5", InputTokens: 200, OutputTokens: 20, CacheWriteTokens: 7, CreatedAt: now},
		{ID: "v3", UserID: "u1", AccountID: "acc-2", Model: "claude", ProviderModel: "claude-x", InputTokens: 50, OutputTokens: 5, CreatedAt: now},
		{ID: "v4", UserID: "u1", AccountID: "acc-1", Model: "gpt", ProviderModel: "gpt-5", InputTokens: 250000, OutputTokens: 1, CreatedAt: now},
		{ID: "s1", UserID: "u1", Model: "local", InputTokens: 999, CreatedAt: now},
		{ID: "n1", UserID: "u1", AccountID: "acc-1", Model: "img", BillingUnit: BillingUnitImage, BillingQuantity: 1, CreatedAt: now},
		{ID: "o1", UserID: "u2", AccountID: "acc-1", Model: "gpt", ProviderModel: "gpt-5", InputTokens: 1, CreatedAt: now},
	} {
		_ = r.Record(e)
	}
	ctx := context.Background()
	got, err := r.VendorTokenSums(ctx, Query{UserID: "u1"}, "")
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(got, func(i, j int) bool {
		a, b := got[i], got[j]
		if a.AccountID != b.AccountID {
			return a.AccountID < b.AccountID
		}
		return !a.LongContext && b.LongContext
	})
	if len(got) != 3 {
		t.Fatalf("buckets = %+v, want 3", got)
	}
	b := got[0]
	if b.AccountID != "acc-1" || b.ProviderModel != "gpt-5" || b.LongContext || b.Requests != 2 ||
		b.InputTokens != 300 || b.OutputTokens != 30 || b.CachedTokens != 5 || b.CacheWriteTokens != 7 || b.WindowResetAt != nil {
		t.Fatalf("short bucket = %+v", b)
	}
	if l := got[1]; !l.LongContext || l.Requests != 1 || l.InputTokens != 250000 {
		t.Fatalf("long bucket = %+v", l)
	}
	byModel, err := r.VendorTokenSums(ctx, Query{UserID: "u1"}, "model")
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]int{}
	for _, b := range byModel {
		keys[b.Key] += b.Requests
	}
	if keys["gpt"] != 3 || keys["claude"] != 1 || len(keys) != 2 {
		t.Fatalf("group keys = %v", keys)
	}
	acc, err := r.VendorTokenSums(ctx, Query{ScopeAll: true, AccountID: "acc-2"}, "")
	if err != nil || len(acc) != 1 || acc[0].AccountID != "acc-2" {
		t.Fatalf("account filter = %+v, %v", acc, err)
	}
	st, _ := r.Stats(Query{ScopeAll: true, AccountID: "acc-2"})
	if st.Totals.TotalRequests != 1 {
		t.Fatalf("Stats account filter = %d", st.Totals.TotalRequests)
	}
	own, err := r.VendorTokenSums(ctx, Query{UserID: "u2"}, "")
	if err != nil || len(own) != 1 || own[0].InputTokens != 1 {
		t.Fatalf("scoped = %+v, %v", own, err)
	}
	if _, err := r.VendorTokenSums(ctx, Query{ScopeAll: true}, "bogus"); err == nil {
		t.Fatal("invalid group_by must error")
	}
}

// TestRecorderVendorTokenSumsByLocalDay mirrors the store's conformance test
// TestConformanceVendorTokenSumsByLocalDay: groupBy "day" keys by the local
// day at Query.TZOffsetMinutes. Want maps day -> input tokens.
func TestRecorderVendorTokenSumsByLocalDay(t *testing.T) {
	r := NewRecorder()
	for _, e := range []Event{
		{ID: "d1", UserID: "u1", AccountID: "acc-1", Model: "m", InputTokens: 1, CreatedAt: time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC)},
		{ID: "d2", UserID: "u1", AccountID: "acc-1", Model: "m", InputTokens: 2, CreatedAt: time.Date(2026, 12, 5, 23, 30, 0, 0, time.UTC)},
		{ID: "d3", UserID: "u2", AccountID: "acc-1", Model: "m", InputTokens: 4, CreatedAt: time.Date(2026, 12, 6, 0, 30, 0, 0, time.UTC)},
		{ID: "x1", UserID: "u1", AccountID: "acc-2", Model: "m", InputTokens: 8, CreatedAt: time.Date(2026, 12, 6, 0, 30, 0, 0, time.UTC)},
	} {
		_ = r.Record(e)
	}
	for offset, want := range map[int]map[string]int64{
		0:    {"2026-12-05": 3, "2026-12-06": 4},
		60:   {"2026-12-05": 1, "2026-12-06": 6},
		-120: {"2026-12-04": 1, "2026-12-05": 6},
		-90:  {"2026-12-04": 1, "2026-12-05": 6},
		330:  {"2026-12-05": 1, "2026-12-06": 6},
	} {
		got, err := r.VendorTokenSums(context.Background(), Query{ScopeAll: true, AccountID: "acc-1", TZOffsetMinutes: offset}, "day")
		if err != nil {
			t.Fatalf("offset %d: %v", offset, err)
		}
		days := map[string]int64{}
		for _, b := range got {
			days[b.Key] += b.InputTokens
		}
		if len(days) != len(want) {
			t.Errorf("offset %d: days = %v, want %v", offset, days, want)
			continue
		}
		for k, v := range want {
			if days[k] != v {
				t.Errorf("offset %d: days = %v, want %v", offset, days, want)
				break
			}
		}
	}
}

// TestRecorderVendorTokenSumsStatedCost mirrors the store's conformance test
// TestVendorTokenSumsStatedCost.
func TestRecorderVendorTokenSumsStatedCost(t *testing.T) {
	r := NewRecorder()
	now := time.Now().UTC()
	cost := func(v float64) *float64 { return &v }
	for _, e := range []Event{
		{ID: "sc1", UserID: "u1", AccountID: "acc-c", Model: "m", ProviderModel: "gpt-5", InputTokens: 100, OutputTokens: 10, CreatedAt: now, VendorCostUSD: cost(0.01)},
		{ID: "sc2", UserID: "u1", AccountID: "acc-c", Model: "m", ProviderModel: "gpt-5", InputTokens: 200, OutputTokens: 20, CreatedAt: now, VendorCostUSD: cost(0.02)},
		{ID: "sc3", UserID: "u1", AccountID: "acc-c", Model: "m", ProviderModel: "gpt-5", InputTokens: 400, OutputTokens: 40, CreatedAt: now},
	} {
		if err := r.Record(e); err != nil {
			t.Fatal(err)
		}
	}
	got, err := r.VendorTokenSums(context.Background(), Query{ScopeAll: true, AccountID: "acc-c"}, "")
	if err != nil || len(got) != 2 {
		t.Fatalf("buckets = %+v, %v, want a stated and an unstated one", got, err)
	}
	st, un := got[0], got[1]
	if st.StatedCostRows == 0 {
		st, un = un, st
	}
	if st.StatedCostRows != 2 || st.Requests != 2 || st.InputTokens != 300 || st.OutputTokens != 30 || st.StatedCostUSD < 0.0299999 || st.StatedCostUSD > 0.0300001 {
		t.Fatalf("stated bucket = %+v", st)
	}
	if un.StatedCostRows != 0 || un.StatedCostUSD != 0 || un.Requests != 1 || un.InputTokens != 400 {
		t.Fatalf("unstated bucket = %+v", un)
	}
}

// TestRecorderVendorTokenSumsCountsStatedNonTokenRows mirrors the store's
// TestVendorTokenSumsCountsStatedNonTokenRows: a stated non-token row is a
// stated row with zero tokens, an unstated one stays out.
func TestRecorderVendorTokenSumsCountsStatedNonTokenRows(t *testing.T) {
	r := NewRecorder()
	now := time.Now()
	cost := func(v float64) *float64 { return &v }
	for _, e := range []Event{
		{ID: "t1", UserID: "u1", AccountID: "acc-c", Model: "gpt-5", ProviderModel: "gpt-5", InputTokens: 100, OutputTokens: 10, CreatedAt: now, VendorCostUSD: cost(0.01)},
		{ID: "t2", UserID: "u1", AccountID: "acc-c", Model: "gpt-5", ProviderModel: "gpt-5", InputTokens: 400, OutputTokens: 40, CreatedAt: now},
		{ID: "i1", UserID: "u1", AccountID: "acc-c", Model: "gpt-image-2.5-flare", ProviderModel: "gpt-image-2.5-flare", BillingUnit: BillingUnitImage, BillingQuantity: 1, CreatedAt: now, VendorCostUSD: cost(0.00594)},
		{ID: "i2", UserID: "u1", AccountID: "acc-c", Model: "gpt-5", ProviderModel: "gpt-5", BillingUnit: BillingUnitImage, BillingQuantity: 2, CreatedAt: now, VendorCostUSD: cost(0.5)},
		{ID: "i3", UserID: "u1", AccountID: "acc-c", Model: "gpt-image-2.5-flare", ProviderModel: "gpt-image-2.5-flare", BillingUnit: BillingUnitImage, BillingQuantity: 1, CreatedAt: now},
	} {
		_ = r.Record(e)
	}
	got, err := r.VendorTokenSums(context.Background(), Query{ScopeAll: true, AccountID: "acc-c"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("buckets = %+v, want stated gpt-5, unstated gpt-5 and stated gpt-image", got)
	}
	var total float64
	requests := map[string]int{}
	for _, b := range got {
		total += b.StatedCostUSD
		key := b.ProviderModel
		if b.StatedCostRows > 0 {
			key += "/stated"
			if b.StatedCostRows != int64(b.Requests) {
				t.Fatalf("bucket %+v mixes stated and unstated rows", b)
			}
		}
		requests[key] += b.Requests
		if b.ProviderModel == "gpt-image-2.5-flare" && (b.InputTokens != 0 || b.OutputTokens != 0) {
			t.Fatalf("image bucket carries tokens: %+v", b)
		}
		if key == "gpt-5/stated" && (b.InputTokens != 100 || b.OutputTokens != 10) {
			t.Fatalf("stated gpt-5 bucket tokens = %+v, want the token row's only", b)
		}
	}
	if want := map[string]int{"gpt-5/stated": 2, "gpt-5": 1, "gpt-image-2.5-flare/stated": 1}; len(requests) != len(want) || requests["gpt-5/stated"] != 2 || requests["gpt-5"] != 1 || requests["gpt-image-2.5-flare/stated"] != 1 {
		t.Fatalf("requests per bucket = %v, want %v", requests, want)
	}
	if total < 0.51594-1e-12 || total > 0.51594+1e-12 {
		t.Fatalf("stated total = %v, want 0.51594 (each stated row once)", total)
	}
}

func TestRecorderVendorTokenSumsSnapshot(t *testing.T) {
	r := NewRecorder()
	now := time.Now()
	for _, id := range []string{"s1", "s2", "s3", "s4", "s5"} {
		_ = r.Record(Event{ID: id, UserID: "u1", AccountID: "va_a", Model: "m", ProviderModel: "gpt-5", InputTokens: 10, CreatedAt: now})
	}
	f := func(v float64) *float64 { return &v }
	snap := func(id string, equiv, cost *float64, unit, method string) RowSnapshot {
		return RowSnapshot{EventID: id, Snapshot: AccountSnapshot{
			Name: "Acme", OwnerUserID: "u1", DeletedAt: now, APIEquivUSD: equiv, VendorCost: cost, VendorCostUnit: unit, VendorCostMethod: method,
		}}
	}
	ctx := context.Background()
	if err := r.WriteAccountSnapshots(ctx, []RowSnapshot{
		snap("s1", f(1.5), f(1.5), "USD", "api_price"),
		snap("s2", f(2.5), f(2.5), "USD", "api_price"),
		snap("s3", nil, nil, "", "none"),
		snap("s4", f(3), f(2), "EUR", "learned"),
	}); err != nil {
		t.Fatal(err)
	}
	for _, groupBy := range []string{"", VendorGroupDay} {
		got, err := r.VendorTokenSums(ctx, Query{UserID: "u1"}, groupBy)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 4 {
			t.Fatalf("groupBy %q: buckets = %+v, want 4", groupBy, got)
		}
		var equiv float64
		var unpricedRows int64
		for _, b := range got {
			if b.Snapshotted {
				equiv += b.SnapAPIEquivUSD
				unpricedRows += b.SnapUnpricedRows
			}
			switch {
			case !b.Snapshotted:
				if b.Requests != 1 || b.SnapCostUnit != "" || b.SnapEstimated || b.SnapAPIEquivUSD != 0 || b.SnapUnpricedRows != 0 || b.SnapCost != 0 || b.SnapCostRows != 0 {
					t.Errorf("groupBy %q: live bucket = %+v", groupBy, b)
				}
			case b.SnapEstimated:
				if b.Requests != 1 || b.SnapCostUnit != "EUR" || b.SnapCost != 2 || b.SnapCostRows != 1 || b.SnapAPIEquivUSD != 3 || b.SnapUnpricedRows != 0 {
					t.Errorf("groupBy %q: eur bucket = %+v", groupBy, b)
				}
			case b.SnapCostUnit == "":
				if b.Requests != 1 || b.SnapUnpricedRows != 1 || b.SnapCostRows != 0 || b.SnapAPIEquivUSD != 0 || b.SnapCost != 0 {
					t.Errorf("groupBy %q: unpriced bucket = %+v", groupBy, b)
				}
			default:
				if b.Requests != 2 || b.SnapCostUnit != "USD" || b.SnapCost != 4 || b.SnapCostRows != 2 || b.SnapAPIEquivUSD != 4 || b.SnapUnpricedRows != 0 {
					t.Errorf("groupBy %q: usd bucket = %+v", groupBy, b)
				}
			}
		}
		// s4 (EUR, learned) is snapshotted too: 4 + 3 list-price equivalent, 1 unpriced row.
		if equiv != 7 || unpricedRows != 1 {
			t.Errorf("groupBy %q: snapshotted sums = %v / %d, want 7 / 1", groupBy, equiv, unpricedRows)
		}
	}
}
