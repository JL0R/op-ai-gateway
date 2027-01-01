// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"fmt"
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
		// Same created_at as a1: paging past a1 takes the (created_at = ? and id > ?) branch.
		{ID: "a1x", UserID: "u1", AccountID: "va_a", Model: "m", ProviderModel: "gpt-5", InputTokens: 3, CreatedAt: now},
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
	// page through the unsnapshotted rows: limit 1 twice (the second page is
	// a1x, at a1's created_at), then the rest
	var cursorAt time.Time
	var cursorID string
	for _, want := range [][]string{{"a1"}, {"a1x"}, {"a2", "a3"}, {}} {
		limit := max(len(want), 1)
		page, err := st.VendorRowsForSnapshot(ctx, "va_a", true, cursorAt, cursorID, limit)
		if err != nil {
			t.Fatal(err)
		}
		if got := idsOf(page); !reflect.DeepEqual(got, want) {
			t.Fatalf("page after (%v, %q) = %v, want %v", cursorAt, cursorID, got, want)
		}
		if len(page) > 0 {
			last := page[len(page)-1]
			cursorAt, cursorID = last.CreatedAt, last.ID
		}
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
		{EventID: "a1x", Snapshot: usage.AccountSnapshot{Name: "Acme", OwnerUserID: "u1", DeletedAt: deleted, APIEquivUSD: f64(0.01), VendorCostMethod: "none"}},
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
	left, err := st.VendorRowsForSnapshot(ctx, "va_a", true, time.Time{}, "", 10)
	if err != nil || len(left) != 0 {
		t.Fatalf("after write: %v, %v; want none", idsOf(left), err)
	}
	// every spend row, already snapshotted ones included, still pages in order
	all, err := st.VendorRowsForSnapshot(ctx, "va_a", false, time.Time{}, "", 2)
	if err != nil || !reflect.DeepEqual(idsOf(all), []string{"a1", "a1x"}) {
		t.Fatalf("all rows first page = %v, %v; want [a1 a1x]", idsOf(all), err)
	}
	for _, e := range all {
		if e.AccountSnapshot == nil {
			t.Fatalf("all rows: %s lost its snapshot", e.ID)
		}
	}
	rest, err := st.VendorRowsForSnapshot(ctx, "va_a", false, all[1].CreatedAt, all[1].ID, 10)
	if err != nil || !reflect.DeepEqual(idsOf(rest), []string{"a2", "a3"}) {
		t.Fatalf("all rows after a1x = %v, %v; want [a2 a3] (a4 is no spend row)", idsOf(rest), err)
	}
	other, err := st.VendorRowsForSnapshot(ctx, "va_b", true, time.Time{}, "", 10)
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

// runAccountSnapshotFullBatch writes one full snapshot batch (the portal's
// vendorSnapshotBatch, 500 rows) in a single call, NULL and non-NULL values
// mixed and an unknown id among them, then overwrites every row with a second
// batch: each row ends with exactly its own latest snapshot.
func runAccountSnapshotFullBatch(t *testing.T, st snapshotStore) {
	const n = 500
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	for i := range n {
		e := usage.Event{
			ID: fmt.Sprintf("r%03d", i), UserID: "u1", AccountID: "va_big", Model: "m", ProviderModel: "gpt-5",
			InputTokens: i + 1, CreatedAt: now.Add(time.Duration(i) * time.Millisecond),
		}
		if err := st.Record(e); err != nil {
			t.Fatalf("record %s: %v", e.ID, err)
		}
	}
	batch := func(deleted time.Time, name string, scale float64) []usage.RowSnapshot {
		rows := make([]usage.RowSnapshot, 0, n+1)
		for i := range n {
			sn := usage.AccountSnapshot{Name: name, OwnerUserID: "u1", DeletedAt: deleted, VendorCostMethod: "none"}
			if i%2 == 0 {
				sn.APIEquivUSD = f64(scale * float64(i))
			}
			if i%3 == 0 {
				sn.VendorCost, sn.VendorCostUnit, sn.VendorCostMethod = f64(scale*float64(i)/10), "EUR", "learned"
				sn.VendorCostFactor = f64(scale)
			}
			rows = append(rows, usage.RowSnapshot{EventID: fmt.Sprintf("r%03d", i), Snapshot: sn})
		}
		// an id no row has is a no-op, not an error
		return append(rows, usage.RowSnapshot{EventID: "gone", Snapshot: usage.AccountSnapshot{Name: name, DeletedAt: deleted}})
	}
	check := func(want []usage.RowSnapshot) {
		t.Helper()
		all, err := st.VendorRowsForSnapshot(ctx, "va_big", false, time.Time{}, "", 2*n)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]*usage.AccountSnapshot{}
		for _, e := range all {
			got[e.ID] = e.AccountSnapshot
		}
		if len(got) != n {
			t.Fatalf("%d rows read back, want %d", len(got), n)
		}
		for _, rs := range want[:n] {
			g := got[rs.EventID]
			if g == nil || !reflect.DeepEqual(*g, normalizeSnapshotTime(rs.Snapshot)) {
				t.Fatalf("%s snapshot = %+v, want %+v", rs.EventID, g, rs.Snapshot)
			}
		}
	}
	first := batch(now.Add(time.Hour), "Big", 1)
	if err := st.WriteAccountSnapshots(ctx, first); err != nil {
		t.Fatal(err)
	}
	check(first)
	second := batch(now.Add(2*time.Hour), "Big renamed", 2)
	if err := st.WriteAccountSnapshots(ctx, second); err != nil {
		t.Fatal(err)
	}
	check(second)
	if err := st.WriteAccountSnapshots(ctx, nil); err != nil {
		t.Fatalf("empty batch: %v", err)
	}
}

func TestConformanceAccountSnapshotFullBatch(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		runAccountSnapshotFullBatch(t, s)
	})
	t.Run("recorder", func(t *testing.T) {
		runAccountSnapshotFullBatch(t, usage.NewRecorder())
	})
}
