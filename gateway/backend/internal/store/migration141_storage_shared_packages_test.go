// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"testing"
	"time"
)

func TestMigration141DefaultsNotShared(t *testing.T) {
	forEachDialectMigratedTo(t, 140, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
		seedM137Server(ctx, t, s, "srv_a", "storage", now)
		mustExec(ctx, t, s, `insert into storage_packages (id, server_id, kind, category, name, version, state, created_at, updated_at)
			values ('pkg_old', 'srv_a', 'binary', '', 'llama', 'b1', 'ready', ?, ?)`, now, now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		var shared bool
		if err := s.db.QueryRowContext(ctx, `select shared from storage_packages where id = 'pkg_old'`).Scan(&shared); err != nil {
			t.Fatal(err)
		}
		if shared {
			t.Error("existing package shared = true, want false")
		}
		var deps int
		if err := s.db.QueryRowContext(ctx, `select count(*) from storage_package_deps`).Scan(&deps); err != nil || deps != 0 {
			t.Errorf("storage_package_deps rows = %d, %v; want 0", deps, err)
		}
	})
}
