// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestMigration173AddsImageJSON runs migration 173 against a genuine
// version-171 database holding a package: storage_packages gains image_json,
// empty for the existing row, and replaying the migration is harmless.
func TestMigration173AddsImageJSON(t *testing.T) {
	forEachDialectMigratedTo(t, 171, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
		if cols := tableColumns(ctx, t, s, "storage_packages"); slices.Contains(cols, "image_json") {
			t.Fatalf("storage_packages already has image_json at v171: %v", cols)
		}
		seedM137Server(ctx, t, s, "srv_a", "storage", now)
		mustExec(ctx, t, s, `insert into storage_packages (id, server_id, kind, category, name, version, source, state, created_by, created_at, updated_at)
			values ('pkg_pre', 'srv_a', 'model', 'chat', 'qwen', 'q4', 'upload', 'ready', 'usr_a', ?, ?)`, now, now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		if err := rerun(ctx, s, migration173Up); err != nil {
			t.Fatalf("re-running migration173Up: %v", err)
		}
		if cols := tableColumns(ctx, t, s, "storage_packages"); !slices.Contains(cols, "image_json") {
			t.Fatalf("storage_packages lacks image_json: %v", cols)
		}
		got, err := s.StoragePackage(ctx, "pkg_pre")
		if err != nil {
			t.Fatal(err)
		}
		if got.ImageJSON != "" {
			t.Fatalf("pre-upgrade image_json = %q, want empty", got.ImageJSON)
		}
	})
}
