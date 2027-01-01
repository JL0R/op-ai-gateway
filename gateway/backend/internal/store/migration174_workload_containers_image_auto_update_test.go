// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestMigration174AddsImageAutoUpdate runs migration 174 against a genuine
// version-173 database holding a workload container: workload_containers
// gains image_auto_update, false for the existing row, and replaying the
// migration is harmless.
func TestMigration174AddsImageAutoUpdate(t *testing.T) {
	forEachDialectMigratedTo(t, 173, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
		if cols := tableColumns(ctx, t, s, "workload_containers"); slices.Contains(cols, "image_auto_update") {
			t.Fatalf("workload_containers already has image_auto_update at v173: %v", cols)
		}
		seedM137Server(ctx, t, s, "srv_w", "workload", now)
		mustExec(ctx, t, s, `insert into workload_containers (id, slug, name, server_id, image, memory_mb, mode, created_at, updated_at)
			values ('wc_pre', 'pre', 'Pre', 'srv_w', 'img@sha256:aa', 128, 'pinned', ?, ?)`, now, now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		if err := rerun(ctx, s, migration174Up); err != nil {
			t.Fatalf("re-running migration174Up: %v", err)
		}
		if cols := tableColumns(ctx, t, s, "workload_containers"); !slices.Contains(cols, "image_auto_update") {
			t.Fatalf("workload_containers lacks image_auto_update: %v", cols)
		}
		got, err := s.WorkloadContainer(ctx, "wc_pre")
		if err != nil {
			t.Fatal(err)
		}
		if got.ImageAutoUpdate {
			t.Fatal("pre-upgrade container ImageAutoUpdate = true, want false")
		}
	})
}
