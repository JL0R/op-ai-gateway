// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"op-ai-gateway/internal/usage"
	"slices"
	"testing"
	"time"
)

// TestMigration172AddsSnapshotColumns runs migration 172 against a genuine
// version-171 database holding a usage row and pins what the upgrade owes: the
// eight snapshot columns exist, the old row reads back without a snapshot, and
// the migration is re-runnable.
func TestMigration172AddsSnapshotColumns(t *testing.T) {
	forEachDialectMigratedTo(t, 171, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

		s.Record(usage.Event{ID: "e_pre172", UserID: "u1", AccountID: "va_pre", Model: "m", InputTokens: 1, CreatedAt: now})
		if err := s.LastUsageError(); err != nil {
			t.Fatalf("seed: %v", err)
		}
		if cols := tableColumns(ctx, t, s, "usage_events"); slices.Contains(cols, "account_deleted_at") {
			t.Fatalf("usage_events already has account_deleted_at at v171: %v", cols)
		}

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		cols := tableColumns(ctx, t, s, "usage_events")
		for _, want := range []string{
			"account_name", "account_owner_user_id", "account_deleted_at", "snap_api_equiv_usd",
			"snap_vendor_cost", "snap_vendor_cost_unit", "snap_vendor_cost_method", "snap_vendor_cost_factor",
		} {
			if !slices.Contains(cols, want) {
				t.Errorf("usage_events lacks %s after migration 172 (have %v)", want, cols)
			}
		}

		page, err := s.Query(usage.Query{ScopeAll: true})
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if len(page.Data) != 1 || page.Data[0].AccountSnapshot != nil {
			t.Fatalf("old row = %+v, want one row without a snapshot", page.Data)
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("second migrate: %v", err)
		}
	})
}
