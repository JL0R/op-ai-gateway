// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"
)

// TestMigration146WorkloadDockerRuntime checks the four tables and their
// columns, the router columns on ai_servers with their defaults for an
// existing server, the cascades, the energy table's independence from the
// container table, and that re-running the migration is harmless.
func TestMigration146WorkloadDockerRuntime(t *testing.T) {
	forEachDialectMigratedTo(t, 145, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		seedM137Server(ctx, t, s, "srv_w", "workload", now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := migration146Up(ctx, tx, s.dl); err != nil {
			_ = tx.Rollback()
			t.Fatalf("re-running migration146Up: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		wantColumns := map[string][]string{
			"workload_containers": {
				"admin_state", "args", "cpu_millis", "created_at", "created_by", "env", "health_path", "id",
				"idle_timeout_seconds", "image", "image_auto_update", "isolation", "memory_mb", "mode", "name", "port", "registry_auth",
				"server_id", "slug", "startup_timeout_seconds", "updated_at", "volumes", "workload_type",
			},
			"workload_container_secrets": {"container_id", "name", "value"},
			"resource_group_containers":  {"container_id", "created_at", "resource_group_id"},
			"workload_container_energy": {
				"bucket_start", "container_id", "container_name", "cpu_seconds", "energy_marginal_wh",
				"energy_source", "energy_wh", "host_busy_seconds", "instance_key", "server_id", "server_name",
			},
		}
		for table, want := range wantColumns {
			if got := tableColumns(ctx, t, s, table); !reflect.DeepEqual(got, want) {
				t.Errorf("%s columns = %v, want %v", table, got, want)
			}
		}
		if got := tableColumnDecls(ctx, t, s, "ai_servers"); got["workload_router_port"] == "" || got["workload_router_token"] == "" {
			t.Fatalf("ai_servers lacks the router columns: %v", got)
		}

		var port int
		var token string
		if err := s.db.QueryRowContext(ctx, s.dl.rebind(`select workload_router_port, workload_router_token from ai_servers where id = 'srv_w'`)).Scan(&port, &token); err != nil || port != 0 || token != "" {
			t.Fatalf("existing server router = %d %q, %v; want 0 and empty", port, token, err)
		}

		mustExec(ctx, t, s, `insert into resource_groups (id, name, status, created_at, updated_at) values ('rg_w', 'rg', 'active', ?, ?)`, now, now)
		mustExec(ctx, t, s, `insert into workload_containers (id, slug, name, server_id, image, memory_mb, mode, created_at, updated_at)
			values ('wc_1', 'one', 'One', 'srv_w', 'img@sha256:aa', 128, 'pinned', ?, ?)`, now, now)
		mustExec(ctx, t, s, `insert into workload_container_secrets (container_id, name, value) values ('wc_1', 'K', 'enc:x')`)
		mustExec(ctx, t, s, `insert into resource_group_containers (resource_group_id, container_id, created_at) values ('rg_w', 'wc_1', ?)`, now)
		mustExec(ctx, t, s, `insert into workload_container_energy (container_id, server_id, bucket_start) values ('wc_1', 'srv_w', ?)`, now)

		if _, err := s.db.ExecContext(ctx, s.dl.rebind(`insert into workload_containers (id, slug, name, server_id, image, memory_mb, mode, created_at, updated_at)
			values ('wc_2', 'one', 'Two', 'srv_w', 'img@sha256:bb', 128, 'pinned', ?, ?)`), now, now); err == nil {
			t.Error("a duplicate slug was accepted")
		}
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(`insert into workload_container_energy (container_id, server_id, bucket_start) values ('wc_1', 'srv_w', ?)`), now); err == nil {
			t.Error("a duplicate (container, bucket) energy row was accepted")
		}
		var busy, wh float64
		var source string
		if err := s.db.QueryRowContext(ctx, `select host_busy_seconds, energy_wh, energy_source from workload_container_energy`).Scan(&busy, &wh, &source); err != nil || busy != 0 || wh != 0 || source != "unpriced" {
			t.Fatalf("energy defaults = %v %v %q, %v", busy, wh, source, err)
		}

		count := func(table string) int {
			var n int
			if err := s.db.QueryRowContext(ctx, `select count(*) from `+table).Scan(&n); err != nil {
				t.Fatalf("count %s: %v", table, err)
			}
			return n
		}
		mustExec(ctx, t, s, `delete from resource_groups where id = 'rg_w'`)
		if n := count("resource_group_containers"); n != 0 || count("workload_containers") != 1 {
			t.Errorf("resource-group delete left %d links / %d containers, want 0 / 1", n, count("workload_containers"))
		}
		mustExec(ctx, t, s, `delete from ai_servers where id = 'srv_w'`)
		for _, table := range []string{"workload_containers", "workload_container_secrets"} {
			if n := count(table); n != 0 {
				t.Errorf("%s after the server delete = %d, want 0", table, n)
			}
		}
		if n := count("workload_container_energy"); n != 1 {
			t.Errorf("energy rows after the server delete = %d, want 1 (no FK)", n)
		}
		// The reconciler's unpriced walk reads through this partial index
		// instead of scanning every priced bucket.
		if !indexExists(t, s, "idx_workload_container_energy_unpriced") {
			t.Error("idx_workload_container_energy_unpriced missing")
		}
		if !slices.Contains(tableColumns(ctx, t, s, "workload_container_energy"), "server_name") {
			t.Error("server_name missing")
		}
	})
}
