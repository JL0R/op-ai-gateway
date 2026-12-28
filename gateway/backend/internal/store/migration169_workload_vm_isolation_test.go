// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestMigration169 runs migration 169 against a genuine version-168 database
// holding a server and a workload container: workload_containers gains
// isolation and ai_servers gains workload_isolation, both "container" for the
// existing rows, and replaying the migration is harmless.
func TestMigration169(t *testing.T) {
	forEachDialectMigratedTo(t, 168, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
		if cols := tableColumns(ctx, t, s, "workload_containers"); slices.Contains(cols, "isolation") {
			t.Fatalf("workload_containers already has isolation at v168: %v", cols)
		}
		if cols := tableColumns(ctx, t, s, "ai_servers"); slices.Contains(cols, "workload_isolation") {
			t.Fatalf("ai_servers already has workload_isolation at v168: %v", cols)
		}
		seedM137Server(ctx, t, s, "srv_w", "workload", now)
		mustExec(ctx, t, s, `insert into workload_containers (id, slug, name, server_id, image, memory_mb, mode, created_at, updated_at)
			values ('wc_pre', 'pre', 'Pre', 'srv_w', 'img@sha256:aa', 128, 'pinned', ?, ?)`, now, now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		if err := rerun(ctx, s, migration169Up); err != nil {
			t.Fatalf("re-running migration169Up: %v", err)
		}
		if cols := tableColumns(ctx, t, s, "workload_containers"); !slices.Contains(cols, "isolation") {
			t.Fatalf("workload_containers lacks isolation: %v", cols)
		}
		if cols := tableColumns(ctx, t, s, "ai_servers"); !slices.Contains(cols, "workload_isolation") {
			t.Fatalf("ai_servers lacks workload_isolation: %v", cols)
		}
		c, err := s.WorkloadContainer(ctx, "wc_pre")
		if err != nil {
			t.Fatal(err)
		}
		if c.Isolation != "container" {
			t.Fatalf("pre-upgrade container isolation = %q; want container", c.Isolation)
		}
		srv, err := s.AIServerByID(ctx, "srv_w")
		if err != nil {
			t.Fatal(err)
		}
		if srv.WorkloadIsolation != "container" {
			t.Fatalf("pre-upgrade server workload_isolation = %q; want container", srv.WorkloadIsolation)
		}
	})
}
