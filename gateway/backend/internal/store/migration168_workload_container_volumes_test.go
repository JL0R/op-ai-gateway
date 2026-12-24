// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestMigration168 runs migration 168 against a genuine version-167 database
// holding a workload container: workload_containers gains volumes, the
// empty array for the existing row, and replaying the migration is harmless.
func TestMigration168(t *testing.T) {
	forEachDialectMigratedTo(t, 167, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		if cols := tableColumns(ctx, t, s, "workload_containers"); slices.Contains(cols, "volumes") {
			t.Fatalf("workload_containers already has volumes at v167: %v", cols)
		}
		seedM137Server(ctx, t, s, "srv_w", "workload", now)
		mustExec(ctx, t, s, `insert into workload_containers (id, slug, name, server_id, image, memory_mb, mode, created_at, updated_at)
			values ('wc_pre', 'pre', 'Pre', 'srv_w', 'img@sha256:aa', 128, 'pinned', ?, ?)`, now, now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		if err := rerun(ctx, s, migration168Up); err != nil {
			t.Fatalf("re-running migration168Up: %v", err)
		}
		if cols := tableColumns(ctx, t, s, "workload_containers"); !slices.Contains(cols, "volumes") {
			t.Fatalf("workload_containers lacks volumes: %v", cols)
		}
		got, err := s.WorkloadContainer(ctx, "wc_pre")
		if err != nil {
			t.Fatal(err)
		}
		if got.Volumes == nil || len(got.Volumes) != 0 {
			t.Fatalf("pre-upgrade container volumes = %#v; want the empty list", got.Volumes)
		}
	})
}
