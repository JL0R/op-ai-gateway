// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMigration149 runs migration 149 against a genuine version-148 database
// holding a workload container: workload_containers.workload_type arrives not
// null with the default generic (the existing row reads generic);
// mcp_servers.container_id is nullable, unique (one container, at most one MCP
// server, any number without one) and cascades with the container;
// mcp_user_credentials has the composite key and cascades with user and server;
// replaying the migration is harmless.
func TestMigration149(t *testing.T) {
	forEachDialectMigratedTo(t, 148, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		seedM137Server(ctx, t, s, "srv_w", "workload", now)
		mustExec(ctx, t, s, `insert into workload_containers (id, slug, name, server_id, image, memory_mb, mode, created_at, updated_at)
			values ('wc_pre', 'pre', 'Pre', 'srv_w', 'img@sha256:aa', 128, 'pinned', ?, ?)`, now, now)
		if err := createUserAtBaseline(ctx, s, newTestUser("u_m149", "m149@example.test", now)); err != nil {
			t.Fatalf("seed user: %v", err)
		}
		if slices.Contains(tableColumns(ctx, t, s, "workload_containers"), "workload_type") {
			t.Fatal("workload_containers already has workload_type at v148")
		}

		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := migration149Up(ctx, tx, s.dl); err != nil {
			_ = tx.Rollback()
			t.Fatalf("re-running migration149Up: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		raw := tableColumnDecls(ctx, t, s, "workload_containers")["workload_type"]
		if d := strings.ToLower(raw); !strings.Contains(d, "text") && !strings.Contains(d, "character") {
			t.Errorf("workload_type = %q, want a text column", raw)
		}
		var wt string
		if err := s.db.QueryRowContext(ctx, s.dl.rebind(`select workload_type from workload_containers where id = 'wc_pre'`)).Scan(&wt); err != nil || wt != "generic" {
			t.Fatalf("existing row workload_type = %q, %v; want generic", wt, err)
		}
		wantCols := map[string][]string{
			"mcp_servers":          {"container_id", "created_at", "description", "enabled", "id", "kind", "name", "settings", "slug", "updated_at"},
			"mcp_user_credentials": {"credential_values", "server_id", "updated_at", "user_id", "version"},
		}
		for table, want := range wantCols {
			if got := tableColumns(ctx, t, s, table); !reflect.DeepEqual(got, want) {
				t.Errorf("%s columns = %v, want %v", table, got, want)
			}
		}

		ins := `insert into mcp_servers (id, slug, name, kind, enabled, settings, created_at, updated_at, container_id) values (?, ?, ?, 'container', 1, '{}', ?, ?, ?)`
		mustExec(ctx, t, s, ins, "mcp_1", "one", "One", now, now, "wc_pre")
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(ins), "mcp_2", "two", "Two", now, now, "wc_pre"); err == nil {
			t.Error("a second MCP server on the same container was accepted")
		}
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(ins), "mcp_3", "three", "Three", now, now, "wc_missing"); err == nil {
			t.Error("a container_id naming no container was accepted")
		}
		mustExec(ctx, t, s, `insert into mcp_servers (id, slug, name, kind, created_at, updated_at) values ('mcp_a', 'aa', 'A', 'builtin_images', ?, ?)`, now, now)
		mustExec(ctx, t, s, `insert into mcp_servers (id, slug, name, kind, created_at, updated_at) values ('mcp_b', 'bb', 'B', 'builtin_images', ?, ?)`, now, now)

		cred := `insert into mcp_user_credentials (user_id, server_id, credential_values, version, updated_at) values (?, ?, '{}', 1, ?)`
		mustExec(ctx, t, s, cred, "u_m149", "mcp_1", now)
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(cred), "u_m149", "mcp_1", now); err == nil {
			t.Error("a duplicate (user, server) credentials row was accepted")
		}
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(cred), "u_nobody", "mcp_1", now); err == nil {
			t.Error("credentials for an unknown user were accepted")
		}
		count := func(table string) int {
			var n int
			if err := s.db.QueryRowContext(ctx, `select count(*) from `+table).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		mustExec(ctx, t, s, `delete from workload_containers where id = 'wc_pre'`)
		if count("mcp_servers") != 2 || count("mcp_user_credentials") != 0 {
			t.Errorf("container delete left %d servers / %d credentials, want 2 / 0 (the server and its credentials cascade)", count("mcp_servers"), count("mcp_user_credentials"))
		}
	})
}
