// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"op-ai-gateway/internal/usage"
	"reflect"
	"testing"
	"time"
)

func f64(v float64) *float64 { return &v }

func snapshotEvents(now time.Time) []usage.Event {
	stated := 0.5
	return []usage.Event{
		{ID: "a1", UserID: "u1", AccountID: "va_a", Model: "m", ProviderModel: "gpt-5", InputTokens: 100, CreatedAt: now},
		{ID: "a2", UserID: "u1", AccountID: "va_a", Model: "img", BillingUnit: usage.BillingUnitImage, BillingQuantity: 1, VendorCostUSD: &stated, CreatedAt: now.Add(time.Second)},
		{ID: "a3", UserID: "u1", AccountID: "va_a", Model: "m", ProviderModel: "unpriced", InputTokens: 7, CreatedAt: now.Add(2 * time.Second)},
		// Not a spend row (a non-token row without a stated cost) and another account.
		{ID: "a4", UserID: "u1", AccountID: "va_a", Model: "img", BillingUnit: usage.BillingUnitImage, BillingQuantity: 1, CreatedAt: now.Add(3 * time.Second)},
		{ID: "b1", UserID: "u1", AccountID: "va_b", Model: "m", ProviderModel: "gpt-5", InputTokens: 5, CreatedAt: now},
	}
}

func idsOf(evs []usage.Event) []string {
	out := make([]string, 0, len(evs))
	for _, e := range evs {
		out = append(out, e.ID)
	}
	return out
}

// snapshotStore is what the round-trip test needs of a usage store.
type snapshotStore interface {
	usage.Store
}

func runAccountSnapshotRoundTrip(t *testing.T, st snapshotStore) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	for _, e := range snapshotEvents(now) {
		if err := st.Record(e); err != nil {
			t.Fatalf("record %s: %v", e.ID, err)
		}
	}
	first, err := st.UnsnapshottedVendorRows(ctx, "va_a", time.Time{}, "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if got := idsOf(first); !reflect.DeepEqual(got, []string{"a1", "a2"}) {
		t.Fatalf("first page = %v, want [a1 a2]", got)
	}
	last := first[len(first)-1]
	rest, err := st.UnsnapshottedVendorRows(ctx, "va_a", last.CreatedAt, last.ID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if got := idsOf(rest); !reflect.DeepEqual(got, []string{"a3"}) {
		t.Fatalf("cursor page = %v, want [a3]", got)
	}

	deleted := now.Add(time.Hour)
	snaps := []usage.RowSnapshot{
		{EventID: "a1", Snapshot: usage.AccountSnapshot{
			Name: "Acme", OwnerUserID: "u1", DeletedAt: deleted,
			APIEquivUSD: f64(1.25), VendorCost: f64(0.4), VendorCostUnit: "EUR", VendorCostMethod: "stated", VendorCostFactor: f64(0.3),
		}},
		{EventID: "a2", Snapshot: usage.AccountSnapshot{
			Name: "Acme", OwnerUserID: "u1", DeletedAt: deleted,
			VendorCost: f64(0.5), VendorCostUnit: "USD", VendorCostMethod: "api_price",
		}},
		{EventID: "a3", Snapshot: usage.AccountSnapshot{Name: "Acme", OwnerUserID: "u1", DeletedAt: deleted, VendorCostMethod: "none"}},
	}
	if err := st.WriteAccountSnapshots(ctx, snaps); err != nil {
		t.Fatal(err)
	}
	readAll := func() map[string]usage.Event {
		page, err := st.Query(usage.Query{ScopeAll: true, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]usage.Event{}
		for _, r := range page.Data {
			m[r.ID] = r.Event
		}
		return m
	}
	got := readAll()
	for _, rs := range snaps {
		g := got[rs.EventID].AccountSnapshot
		if g == nil || !reflect.DeepEqual(*g, normalizeSnapshotTime(rs.Snapshot)) {
			t.Errorf("%s snapshot = %+v, want %+v", rs.EventID, g, rs.Snapshot)
		}
	}
	if got["a4"].AccountSnapshot != nil || got["b1"].AccountSnapshot != nil {
		t.Errorf("untouched rows gained a snapshot: a4=%+v b1=%+v", got["a4"].AccountSnapshot, got["b1"].AccountSnapshot)
	}
	left, err := st.UnsnapshottedVendorRows(ctx, "va_a", time.Time{}, "", 10)
	if err != nil || len(left) != 0 {
		t.Fatalf("after write: %v, %v; want none", idsOf(left), err)
	}
	other, err := st.UnsnapshottedVendorRows(ctx, "va_b", time.Time{}, "", 10)
	if err != nil || !reflect.DeepEqual(idsOf(other), []string{"b1"}) {
		t.Fatalf("va_b = %v, %v; want [b1]", idsOf(other), err)
	}

	snaps[0].Snapshot.Name = "Renamed"
	snaps[0].Snapshot.VendorCost = nil
	snaps[0].Snapshot.VendorCostUnit = ""
	if err := st.WriteAccountSnapshots(ctx, snaps[:1]); err != nil {
		t.Fatal(err)
	}
	g := readAll()["a1"].AccountSnapshot
	if g == nil || g.Name != "Renamed" || g.VendorCost != nil || g.VendorCostUnit != "" {
		t.Fatalf("overwrite = %+v", g)
	}
}

func normalizeSnapshotTime(s usage.AccountSnapshot) usage.AccountSnapshot {
	s.DeletedAt = s.DeletedAt.UTC()
	return s
}

func TestConformanceAccountSnapshotRoundTrip(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		runAccountSnapshotRoundTrip(t, s)
	})
	t.Run("recorder", func(t *testing.T) {
		runAccountSnapshotRoundTrip(t, usage.NewRecorder())
	})
}
