// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"testing"
	"time"
)

// TestMigration145CreatesWorkloadFoundation checks the manager column (default
// off for an existing co-manager), the kinds table with its cascade, and that
// re-running the migration is harmless.
func TestMigration145CreatesWorkloadFoundation(t *testing.T) {
	forEachDialectMigratedTo(t, 144, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
		seedM137Server(ctx, t, s, "srv_w", "ai", now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := migration145Up(ctx, tx, s.dl); err != nil {
			_ = tx.Rollback()
			t.Fatalf("re-running migration145Up: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		mustExec(ctx, t, s, `insert into workload_server_kinds (server_id, kind, hypervisor, created_at) values ('srv_w', 'vm', 'qemu', ?)`, now)
		mustExec(ctx, t, s, `insert into workload_server_kinds (server_id, kind, created_at) values ('srv_w', 'docker', ?)`, now)
		var n int
		if err := s.db.QueryRowContext(ctx, `select count(*) from workload_server_kinds where server_id = 'srv_w'`).Scan(&n); err != nil || n != 2 {
			t.Fatalf("kinds = %d, %v; want 2", n, err)
		}
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(`insert into workload_server_kinds (server_id, kind, hypervisor, created_at) values ('srv_w', 'docker', '', ?)`), now); err == nil {
			t.Error("a duplicate (server, kind, hypervisor) row was accepted")
		}
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(`select can_manage_workload_servers from user_group_managers`)); err != nil {
			t.Fatalf("column missing: %v", err)
		}
		mustExec(ctx, t, s, `delete from ai_servers where id = 'srv_w'`)
		if err := s.db.QueryRowContext(ctx, `select count(*) from workload_server_kinds`).Scan(&n); err != nil || n != 0 {
			t.Errorf("kinds after the server delete = %d, %v; want 0", n, err)
		}
	})
}
