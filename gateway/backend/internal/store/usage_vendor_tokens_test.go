// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"math"
	"op-ai-gateway/internal/usage"
	"sort"
	"testing"
	"time"
)

func vendorTokenEvents(now time.Time) []usage.Event {
	return []usage.Event{
		{ID: "v1", UserID: "u1", AccountID: "acc-1", Model: "gpt", ProviderModel: "gpt-5", InputTokens: 100, OutputTokens: 10, CachedTokens: 5, CreatedAt: now},
		{ID: "v2", UserID: "u1", AccountID: "acc-1", Model: "gpt", ProviderModel: "gpt-5", InputTokens: 200, OutputTokens: 20, CacheWriteTokens: 7, CreatedAt: now},
		{ID: "v3", UserID: "u1", AccountID: "acc-2", Model: "claude", ProviderModel: "claude-x", InputTokens: 50, OutputTokens: 5, CreatedAt: now},
		{ID: "v4", UserID: "u1", AccountID: "acc-1", Model: "gpt", ProviderModel: "gpt-5", InputTokens: 250000, OutputTokens: 1, CreatedAt: now},
		// Self-hosted (no account) and non-token vendor rows never count.
		{ID: "s1", UserID: "u1", Model: "local", InputTokens: 999, CreatedAt: now},
		{ID: "n1", UserID: "u1", AccountID: "acc-1", Model: "img", BillingUnit: usage.BillingUnitImage, BillingQuantity: 1, CreatedAt: now},
		{ID: "o1", UserID: "u2", AccountID: "acc-1", Model: "gpt", ProviderModel: "gpt-5", InputTokens: 1, CreatedAt: now},
	}
}

func TestConformanceVendorTokenSums(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		for _, e := range vendorTokenEvents(now) {
			s.Record(e)
			if err := s.LastUsageError(); err != nil {
				t.Fatalf("record %s: %v", e.ID, err)
			}
		}
		got, err := s.VendorTokenSums(ctx, usage.Query{UserID: "u1"}, "")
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
		b := got[0] // acc-1 short
		if b.AccountID != "acc-1" || b.ProviderModel != "gpt-5" || b.LongContext || b.Requests != 2 ||
			b.InputTokens != 300 || b.OutputTokens != 30 || b.CachedTokens != 5 || b.CacheWriteTokens != 7 || b.WindowResetAt != nil {
			t.Fatalf("short bucket = %+v", b)
		}
		if l := got[1]; !l.LongContext || l.Requests != 1 || l.InputTokens != 250000 {
			t.Fatalf("long bucket = %+v", l)
		}
		if c := got[2]; c.AccountID != "acc-2" || c.Requests != 1 {
			t.Fatalf("acc-2 bucket = %+v", c)
		}

		byModel, err := s.VendorTokenSums(ctx, usage.Query{UserID: "u1"}, "model")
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

		// AccountID exact filter.
		acc, err := s.VendorTokenSums(ctx, usage.Query{ScopeAll: true, AccountID: "acc-2"}, "")
		if err != nil || len(acc) != 1 || acc[0].AccountID != "acc-2" {
			t.Fatalf("account filter = %+v, %v", acc, err)
		}
		page, err := s.Query(usage.Query{ScopeAll: true, AccountID: "acc-2", Limit: 50, Page: 1})
		if err != nil || len(page.Data) != 1 || page.Data[0].ID != "v3" {
			t.Fatalf("Query account filter = %+v, %v", page.Data, err)
		}
		st, err := s.Stats(usage.Query{ScopeAll: true, AccountID: "acc-2"})
		if err != nil || st.Totals.TotalRequests != 1 {
			t.Fatalf("Stats account filter = %+v, %v", st.Totals, err)
		}

		// A non-admin scope sees only their own rows.
		own, err := s.VendorTokenSums(ctx, usage.Query{UserID: "u2"}, "")
		if err != nil || len(own) != 1 || own[0].Requests != 1 || own[0].InputTokens != 1 {
			t.Fatalf("scoped = %+v, %v", own, err)
		}
		if _, err := s.VendorTokenSums(ctx, usage.Query{ScopeAll: true}, "bogus"); err == nil {
			t.Fatal("invalid group_by must error")
		}
	})
}

// vendorDayEvents are three rows of acc-1 around midnight UTC and one row of
// another account (never counted under the acc-1 filter).
func vendorDayEvents() []usage.Event {
	return []usage.Event{
		{ID: "d1", UserID: "u1", AccountID: "acc-1", Model: "m", InputTokens: 1, CreatedAt: time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC)},
		{ID: "d2", UserID: "u1", AccountID: "acc-1", Model: "m", InputTokens: 2, CreatedAt: time.Date(2026, 12, 5, 23, 30, 0, 0, time.UTC)},
		{ID: "d3", UserID: "u2", AccountID: "acc-1", Model: "m", InputTokens: 4, CreatedAt: time.Date(2026, 12, 6, 0, 30, 0, 0, time.UTC)},
		{ID: "x1", UserID: "u1", AccountID: "acc-2", Model: "m", InputTokens: 8, CreatedAt: time.Date(2026, 12, 6, 0, 30, 0, 0, time.UTC)},
	}
}

// TestConformanceVendorTokenSumsByLocalDay: groupBy "day" keys each bucket by
// the local calendar day (YYYY-MM-DD) of created_at at Query.TZOffsetMinutes
// (minutes east of UTC), so a cost report's day rows follow the viewer's
// midnight. Want maps day -> input tokens (each row's are distinct powers of 2).
func TestConformanceVendorTokenSumsByLocalDay(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		for _, e := range vendorDayEvents() {
			if err := s.Record(e); err != nil {
				t.Fatalf("record %s: %v", e.ID, err)
			}
		}
		for offset, want := range map[int]map[string]int64{
			0:    {"2026-12-05": 3, "2026-12-06": 4},
			60:   {"2026-12-05": 1, "2026-12-06": 6},
			-120: {"2026-12-04": 1, "2026-12-05": 6},
			-90:  {"2026-12-04": 1, "2026-12-05": 6},
			330:  {"2026-12-05": 1, "2026-12-06": 6},
		} {
			got, err := s.VendorTokenSums(context.Background(), usage.Query{ScopeAll: true, AccountID: "acc-1", TZOffsetMinutes: offset}, "day")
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
	})
}

// TestVendorTokenSumsStatedCost: rows with a vendor-stated cost sum it per
// bucket and count the rows that carry one. Stated and unstated rows land in
// separate buckets (so the portal prices only the unstated tokens), and a nil
// cost never counts as 0. The token sums are unchanged.
func TestVendorTokenSumsStatedCost(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		now := time.Now().UTC().Truncate(time.Second)
		cost := func(v float64) *float64 { return &v }
		for _, e := range []usage.Event{
			{ID: "sc1", UserID: "u1", AccountID: "acc-c", Model: "m", ProviderModel: "gpt-5", InputTokens: 100, OutputTokens: 10, CreatedAt: now, VendorCostUSD: cost(0.01)},
			{ID: "sc2", UserID: "u1", AccountID: "acc-c", Model: "m", ProviderModel: "gpt-5", InputTokens: 200, OutputTokens: 20, CreatedAt: now, VendorCostUSD: cost(0.02)},
			{ID: "sc3", UserID: "u1", AccountID: "acc-c", Model: "m", ProviderModel: "gpt-5", InputTokens: 400, OutputTokens: 40, CreatedAt: now},
		} {
			s.Record(e)
			if err := s.LastUsageError(); err != nil {
				t.Fatalf("record %s: %v", e.ID, err)
			}
		}
		page, err := s.Query(usage.Query{ScopeAll: true, AccountID: "acc-c", Limit: 50, Page: 1})
		if err != nil {
			t.Fatal(err)
		}
		stored := map[string]*float64{}
		for _, r := range page.Data {
			stored[r.ID] = r.VendorCostUSD
		}
		if stored["sc1"] == nil || *stored["sc1"] != 0.01 || stored["sc3"] != nil {
			t.Fatalf("stored costs = %v", stored)
		}
		got, err := s.VendorTokenSums(context.Background(), usage.Query{ScopeAll: true, AccountID: "acc-c"}, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 {
			t.Fatalf("buckets = %+v, want a stated and an unstated one", got)
		}
		sort.Slice(got, func(i, j int) bool { return got[i].StatedCostRows > got[j].StatedCostRows })
		st, un := got[0], got[1]
		if st.StatedCostRows != 2 || st.Requests != 2 || st.InputTokens != 300 || st.OutputTokens != 30 || math.Abs(st.StatedCostUSD-0.03) > 1e-12 {
			t.Fatalf("stated bucket = %+v", st)
		}
		if un.StatedCostRows != 0 || un.StatedCostUSD != 0 || un.Requests != 1 || un.InputTokens != 400 || un.OutputTokens != 40 {
			t.Fatalf("unstated bucket = %+v", un)
		}
	})
}

// statedNonTokenEvents are acc-c's rows for the stated non-token case: a stated
// and an unstated token row of gpt-5, a stated image row of the image model, a
// stated image row of gpt-5 (it joins the stated gpt-5 bucket), and an
// unstated image row (never counted).
func statedNonTokenEvents(now time.Time) []usage.Event {
	cost := func(v float64) *float64 { return &v }
	return []usage.Event{
		{ID: "t1", UserID: "u1", AccountID: "acc-c", Model: "gpt-5", ProviderModel: "gpt-5", InputTokens: 100, OutputTokens: 10, CreatedAt: now, VendorCostUSD: cost(0.01)},
		{ID: "t2", UserID: "u1", AccountID: "acc-c", Model: "gpt-5", ProviderModel: "gpt-5", InputTokens: 400, OutputTokens: 40, CreatedAt: now},
		{ID: "i1", UserID: "u1", AccountID: "acc-c", Model: "gpt-image-2.5-flare", ProviderModel: "gpt-image-2.5-flare", BillingUnit: usage.BillingUnitImage, BillingQuantity: 1, CreatedAt: now, VendorCostUSD: cost(0.00594)},
		{ID: "i2", UserID: "u1", AccountID: "acc-c", Model: "gpt-5", ProviderModel: "gpt-5", BillingUnit: usage.BillingUnitImage, BillingQuantity: 2, CreatedAt: now, VendorCostUSD: cost(0.5)},
		{ID: "i3", UserID: "u1", AccountID: "acc-c", Model: "gpt-image-2.5-flare", ProviderModel: "gpt-image-2.5-flare", BillingUnit: usage.BillingUnitImage, BillingQuantity: 1, CreatedAt: now},
	}
}

// TestVendorTokenSumsCountsStatedNonTokenRows: a non-token vendor row (an
// image) that carries a vendor-stated cost is summed as a stated row with zero
// tokens -- its cost counted exactly once, in a stated bucket (all stated or
// none) -- while a non-token row without one stays out, and the token sums are
// unchanged. The row's own billing quantity is untouched.
func TestVendorTokenSumsCountsStatedNonTokenRows(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		now := time.Now().UTC().Truncate(time.Second)
		for _, e := range statedNonTokenEvents(now) {
			s.Record(e)
			if err := s.LastUsageError(); err != nil {
				t.Fatalf("record %s: %v", e.ID, err)
			}
		}
		got, err := s.VendorTokenSums(context.Background(), usage.Query{ScopeAll: true, AccountID: "acc-c"}, "")
		if err != nil {
			t.Fatal(err)
		}
		requireStatedNonTokenBuckets(t, got)
		byModel, err := s.VendorTokenSums(context.Background(), usage.Query{ScopeAll: true, AccountID: "acc-c"}, "model")
		if err != nil {
			t.Fatal(err)
		}
		img := 0
		for _, b := range byModel {
			if b.Key == "gpt-image-2.5-flare" {
				img += b.Requests
			}
		}
		if img != 1 {
			t.Fatalf("gpt-image-2.5-flare requests by model = %d, want 1 (the stated row only)", img)
		}
		page, err := s.Query(usage.Query{ScopeAll: true, AccountID: "acc-c", Limit: 50, Page: 1})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range page.Data {
			if r.ID == "i2" && (r.BillingUnit != usage.BillingUnitImage || r.BillingQuantity != 2) {
				t.Fatalf("i2 stored as %q x %v, want image x 2", r.BillingUnit, r.BillingQuantity)
			}
		}
	})
}

// requireStatedNonTokenBuckets checks the buckets of statedNonTokenEvents.
func requireStatedNonTokenBuckets(t *testing.T, got []usage.VendorTokenBucket) {
	t.Helper()
	if len(got) != 3 {
		t.Fatalf("buckets = %+v, want stated gpt-5, unstated gpt-5 and stated gpt-image", got)
	}
	var total float64
	var statedGPT, unstatedGPT, image *usage.VendorTokenBucket
	for i := range got {
		b := &got[i]
		total += b.StatedCostUSD
		switch {
		case b.ProviderModel == "gpt-5" && b.StatedCostRows > 0:
			statedGPT = b
		case b.ProviderModel == "gpt-5":
			unstatedGPT = b
		case b.ProviderModel == "gpt-image-2.5-flare":
			image = b
		}
	}
	if statedGPT == nil || statedGPT.Requests != 2 || statedGPT.StatedCostRows != 2 || statedGPT.InputTokens != 100 || statedGPT.OutputTokens != 10 || math.Abs(statedGPT.StatedCostUSD-0.51) > 1e-12 {
		t.Fatalf("stated gpt-5 bucket = %+v, want the token row and the image row, tokens of the token row only", statedGPT)
	}
	if unstatedGPT == nil || unstatedGPT.Requests != 1 || unstatedGPT.StatedCostRows != 0 || unstatedGPT.InputTokens != 400 {
		t.Fatalf("unstated gpt-5 bucket = %+v", unstatedGPT)
	}
	if image == nil || image.Requests != 1 || image.StatedCostRows != 1 || image.InputTokens != 0 || image.OutputTokens != 0 || math.Abs(image.StatedCostUSD-0.00594) > 1e-12 {
		t.Fatalf("image bucket = %+v, want the stated image row alone with zero tokens", image)
	}
	if math.Abs(total-0.51594) > 1e-12 {
		t.Fatalf("stated total = %v, want 0.51594 (each stated row once)", total)
	}
}

// TestConformanceVendorTokenSumsSnapshot: rows that carry a delete snapshot
// bucket apart from unsnapshotted ones (and by snapshot cost unit and
// estimated flag) and add their snapshot sums; unsnapshotted buckets keep
// zero snapshot sums.
func TestConformanceVendorTokenSumsSnapshot(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		for _, e := range []usage.Event{
			{ID: "s1", UserID: "u1", AccountID: "va_a", Model: "m", ProviderModel: "gpt-5", InputTokens: 10, CreatedAt: now},
			{ID: "s2", UserID: "u1", AccountID: "va_a", Model: "m", ProviderModel: "gpt-5", InputTokens: 20, CreatedAt: now},
			{ID: "s3", UserID: "u1", AccountID: "va_a", Model: "m", ProviderModel: "gpt-5", InputTokens: 30, CreatedAt: now},
			{ID: "s4", UserID: "u1", AccountID: "va_a", Model: "m", ProviderModel: "gpt-5", InputTokens: 40, CreatedAt: now},
			{ID: "s5", UserID: "u1", AccountID: "va_a", Model: "m", ProviderModel: "gpt-5", InputTokens: 50, CreatedAt: now},
		} {
			if err := s.Record(e); err != nil {
				t.Fatalf("record %s: %v", e.ID, err)
			}
		}
		deleted := now.Add(time.Hour)
		snap := func(id string, equiv, cost *float64, unit, method string) usage.RowSnapshot {
			return usage.RowSnapshot{EventID: id, Snapshot: usage.AccountSnapshot{
				Name: "Acme", OwnerUserID: "u1", DeletedAt: deleted,
				APIEquivUSD: equiv, VendorCost: cost, VendorCostUnit: unit, VendorCostMethod: method,
			}}
		}
		if err := s.WriteAccountSnapshots(ctx, []usage.RowSnapshot{
			snap("s1", f64(1.5), f64(1.5), "USD", "api_price"),
			snap("s2", f64(2.5), f64(2.5), "USD", "api_price"),
			snap("s3", nil, nil, "", "none"),
			snap("s4", f64(3), f64(2), "EUR", "learned"),
		}); err != nil {
			t.Fatal(err)
		}
		for _, groupBy := range []string{"", usage.VendorGroupDay} {
			got, err := s.VendorTokenSums(ctx, usage.Query{UserID: "u1"}, groupBy)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 4 {
				t.Fatalf("groupBy %q: buckets = %+v, want 4", groupBy, got)
			}
			var usd, eur, live, unpriced *usage.VendorTokenBucket
			var equiv float64
			var unpricedRows int64
			for i := range got {
				b := &got[i]
				if b.Snapshotted {
					equiv += b.SnapAPIEquivUSD
					unpricedRows += b.SnapUnpricedRows
				}
				switch {
				case !b.Snapshotted:
					live = b
				case b.SnapEstimated:
					eur = b
				case b.SnapCostUnit == "":
					unpriced = b
				default:
					usd = b
				}
			}
			if usd == nil || eur == nil || live == nil || unpriced == nil {
				t.Fatalf("groupBy %q: buckets = %+v", groupBy, got)
			}
			if usd.Requests != 2 || math.Abs(usd.SnapAPIEquivUSD-4) > 1e-9 || usd.SnapUnpricedRows != 0 ||
				math.Abs(usd.SnapCost-4) > 1e-9 || usd.SnapCostRows != 2 || usd.SnapCostUnit != "USD" {
				t.Errorf("groupBy %q: usd bucket = %+v", groupBy, *usd)
			}
			if unpriced.Requests != 1 || unpriced.SnapUnpricedRows != 1 || unpriced.SnapCostRows != 0 || unpriced.SnapAPIEquivUSD != 0 || unpriced.SnapCost != 0 {
				t.Errorf("groupBy %q: unpriced bucket = %+v", groupBy, *unpriced)
			}
			// s4 (EUR, learned) is snapshotted too: 4 + 3 list-price equivalent, 1 unpriced row.
			if math.Abs(equiv-7) > 1e-9 || unpricedRows != 1 {
				t.Errorf("groupBy %q: snapshotted sums = %v / %d, want 7 / 1", groupBy, equiv, unpricedRows)
			}
			if eur.Requests != 1 || eur.SnapCostUnit != "EUR" || eur.SnapCostRows != 1 || math.Abs(eur.SnapCost-2) > 1e-9 ||
				math.Abs(eur.SnapAPIEquivUSD-3) > 1e-9 || eur.SnapUnpricedRows != 0 {
				t.Errorf("groupBy %q: eur bucket = %+v", groupBy, *eur)
			}
			if live.Requests != 1 || live.InputTokens != 50 || live.SnapCostUnit != "" || live.SnapEstimated ||
				live.SnapAPIEquivUSD != 0 || live.SnapUnpricedRows != 0 || live.SnapCost != 0 || live.SnapCostRows != 0 {
				t.Errorf("groupBy %q: live bucket = %+v", groupBy, *live)
			}
		}
	})
}
