// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestMigration174CreatesWorkloadImageSwitches runs migration 174 against a
// genuine version-172 database: the table appears with every column (the
// first start of the auto-rollback included) and both indexes (the
// open-switch list reads by state), and replaying the migration is harmless.
func TestMigration174CreatesWorkloadImageSwitches(t *testing.T) {
	forEachDialectMigratedTo(t, 172, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		if err := rerun(ctx, s, migration174Up); err != nil {
			t.Fatalf("re-running migration174Up: %v", err)
		}
		cols := tableColumns(ctx, t, s, "workload_image_switches")
		for _, want := range []string{
			"id", "container_id", "server_id", "image_name", "from_image", "to_image", "mode", "state",
			"initiated_by", "error_code", "created_at", "updated_at", "applied_at", "first_started_at",
		} {
			if !slices.Contains(cols, want) {
				t.Fatalf("workload_image_switches lacks %s: %v", want, cols)
			}
		}
		for _, idx := range []string{"idx_workload_image_switches_container", "idx_workload_image_switches_state"} {
			if !indexExists(t, s, idx) {
				t.Fatalf("index %s missing", idx)
			}
		}
		now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
		mustExec(ctx, t, s, `insert into workload_image_switches (id, container_id, created_at, updated_at)
			values ('wis_1', 'wc_gone', ?, ?)`, now, now)
	})
}

// TestMigration174AddsFirstStartedAtToAnEarlierTable: a table an earlier
// form of migration 174 created without first_started_at gets the column
// when the migration runs again.
func TestMigration174AddsFirstStartedAtToAnEarlierTable(t *testing.T) {
	forEachDialectMigratedTo(t, 172, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		mustExec(ctx, t, s, `create table workload_image_switches (
			id text primary key, container_id text not null default '', server_id text not null default '',
			image_name text not null default '', from_image text not null default '', to_image text not null default '',
			mode text not null default '', state text not null default '', initiated_by text not null default '',
			error_code text not null default '', created_at `+s.dl.timestampType()+` not null,
			updated_at `+s.dl.timestampType()+` not null, applied_at `+s.dl.timestampType()+`
		)`)
		if err := rerun(ctx, s, migration174Up); err != nil {
			t.Fatalf("migration174Up on the earlier table: %v", err)
		}
		if cols := tableColumns(ctx, t, s, "workload_image_switches"); !slices.Contains(cols, "first_started_at") {
			t.Fatalf("workload_image_switches lacks first_started_at: %v", cols)
		}
	})
}
