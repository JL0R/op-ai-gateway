// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestMigration167 runs migration 167 against a genuine version-166 database
// holding a file area: file_areas gains retention_all_seconds,
// retention_hourly_seconds and retention_daily_seconds, NULL (the defaults) for
// the existing row, and replaying the migration is harmless.
func TestMigration167(t *testing.T) {
	forEachDialectMigratedTo(t, 166, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		if cols := tableColumns(ctx, t, s, "file_areas"); slices.Contains(cols, "retention_all_seconds") {
			t.Fatalf("file_areas already has retention_all_seconds at v166: %v", cols)
		}
		seedM137Server(ctx, t, s, "srv_m", "storage", now)
		mustExec(ctx, t, s, `insert into file_areas (id, owner_kind, owner_id, scope, storage_server_id, dek_sealed, key_version, created_at, updated_at)
			values ('far_pre', 'user', 'u1', 'all', 'srv_m', 'enc:dek', 1, ?, ?)`, now, now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		if err := rerun(ctx, s, migration167Up); err != nil {
			t.Fatalf("re-running migration167Up: %v", err)
		}
		cols := tableColumns(ctx, t, s, "file_areas")
		for _, want := range []string{"retention_all_seconds", "retention_hourly_seconds", "retention_daily_seconds"} {
			if !slices.Contains(cols, want) {
				t.Errorf("file_areas lacks %s: %v", want, cols)
			}
		}
		got, err := s.FileAreaByID(ctx, "far_pre")
		if err != nil {
			t.Fatal(err)
		}
		if got.RetentionAllSeconds != nil || got.RetentionHourlySeconds != nil || got.RetentionDailySeconds != nil {
			t.Fatalf("pre-upgrade area retention = %v %v %v; want NULL (the defaults)",
				got.RetentionAllSeconds, got.RetentionHourlySeconds, got.RetentionDailySeconds)
		}
	})
}
