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

// TestMigration147McpGatewayCore runs migration 147 against a genuine version
// 146 database that already holds a token: the five tables with exactly their
// columns, api_tokens.mcp_access reading none for the existing token, the
// cascades (server, token, resource group) and the call record that outlives
// its server, and that re-running the migration is harmless.
func TestMigration147McpGatewayCore(t *testing.T) {
	forEachDialectMigratedTo(t, 146, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

		if cols := tableColumns(ctx, t, s, "api_tokens"); slices.Contains(cols, "mcp_access") {
			t.Fatalf("api_tokens already has mcp_access at v146: %v", cols)
		}
		if err := createUserAtBaseline(ctx, s, newTestUser("u_m147", "m147@example.test", now)); err != nil {
			t.Fatalf("seed user: %v", err)
		}
		seedBaselineToken(ctx, t, s, "tok_pre147", "u_m147", "Pre", "hash-pre147", now)

		// Exactly 147, not the latest: the column lists below describe
		// migration 147 itself, and later migrations extend these tables.
		if err := s.migrateTo(ctx, 147); err != nil {
			t.Fatalf("migrate to 147: %v", err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := migration147Up(ctx, tx, s.dl); err != nil {
			_ = tx.Rollback()
			t.Fatalf("re-running migration147Up: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		wantColumns := map[string][]string{
			"mcp_servers":                {"created_at", "description", "enabled", "id", "kind", "name", "settings", "slug", "updated_at"},
			"resource_group_mcp_servers": {"created_at", "mcp_server_id", "resource_group_id"},
			"token_mcp_servers":          {"mcp_server_id", "token_id"},
			"mcp_tool_calls": {
				"at", "client_name", "client_version", "duration_ms", "endpoint", "error_code", "id", "oauth_client_id",
				"outcome", "project_id", "server_id", "server_slug", "service_id", "token_id", "tool", "user_id",
			},
			"mcp_images": {"blob", "created_at", "expires_at", "id", "key_version", "mime_type", "principal", "server_id", "token_id"},
		}
		for table, want := range wantColumns {
			if got := tableColumns(ctx, t, s, table); !reflect.DeepEqual(got, want) {
				t.Errorf("%s columns = %v, want %v", table, got, want)
			}
		}
		var access string
		if err := s.db.QueryRowContext(ctx, `select mcp_access from api_tokens where id = 'tok_pre147'`).Scan(&access); err != nil || access != "none" {
			t.Fatalf("existing token mcp_access = %q, %v; want none", access, err)
		}
		for _, idx := range []string{
			"idx_mcp_tool_calls_server", "idx_mcp_tool_calls_token", "idx_mcp_tool_calls_at",
			"idx_resource_group_mcp_servers_server", "idx_token_mcp_servers_server",
		} {
			if !indexExists(t, s, idx) {
				t.Errorf("index %s missing", idx)
			}
		}

		mustExec(ctx, t, s, `insert into resource_groups (id, name, status, created_at, updated_at) values ('rg_m', 'rg', 'active', ?, ?)`, now, now)
		seedAll := func() {
			mustExec(ctx, t, s, `insert into mcp_servers (id, slug, name, kind, created_at, updated_at) values ('mcp_1', 'one', 'One', 'builtin_web_search', ?, ?)`, now, now)
			mustExec(ctx, t, s, `insert into resource_group_mcp_servers (resource_group_id, mcp_server_id, created_at) values ('rg_m', 'mcp_1', ?)`, now)
			mustExec(ctx, t, s, `insert into token_mcp_servers (token_id, mcp_server_id) values ('tok_pre147', 'mcp_1')`)
			mustExec(ctx, t, s, `insert into mcp_images (id, server_id, principal, created_at, expires_at, mime_type, blob) values ('img_1', 'mcp_1', 'u_m147', ?, ?, 'image/png', ?)`, now, now, []byte{1, 2, 3})
		}
		count := func(table string) int {
			var n int
			if err := s.db.QueryRowContext(ctx, `select count(*) from `+table).Scan(&n); err != nil {
				t.Fatalf("count %s: %v", table, err)
			}
			return n
		}
		seedAll()
		mustExec(ctx, t, s, `insert into mcp_tool_calls (id, at, server_id, server_slug, tool, token_id) values ('call_1', ?, 'mcp_1', 'one', 'web_search', 'tok_pre147')`, now)

		var enabled int
		var settings string
		if err := s.db.QueryRowContext(ctx, `select enabled, settings from mcp_servers where id = 'mcp_1'`).Scan(&enabled, &settings); err != nil || enabled != 0 || settings != "{}" {
			t.Fatalf("server defaults = %d %q, %v; want 0 and {}", enabled, settings, err)
		}
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(`insert into mcp_servers (id, slug, name, kind, created_at, updated_at) values ('mcp_2', 'one', 'Two', 'x', ?, ?)`), now, now); err == nil {
			t.Error("a duplicate slug was accepted")
		}
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(`insert into resource_group_mcp_servers (resource_group_id, mcp_server_id, created_at) values ('rg_m', 'mcp_1', ?)`), now); err == nil {
			t.Error("a duplicate resource-group link was accepted")
		}

		// The server delete cascades links, selections and image ids; the call stays.
		mustExec(ctx, t, s, `delete from mcp_servers where id = 'mcp_1'`)
		for _, table := range []string{"resource_group_mcp_servers", "token_mcp_servers", "mcp_images"} {
			if n := count(table); n != 0 {
				t.Errorf("%s after the server delete = %d, want 0", table, n)
			}
		}
		if n := count("mcp_tool_calls"); n != 1 {
			t.Errorf("mcp_tool_calls after the server delete = %d, want 1 (no FK)", n)
		}

		// The token delete cascades its selection; the resource-group delete its links.
		seedAll()
		mustExec(ctx, t, s, `delete from api_tokens where id = 'tok_pre147'`)
		if n := count("token_mcp_servers"); n != 0 || count("resource_group_mcp_servers") != 1 || count("mcp_servers") != 1 {
			t.Errorf("token delete left %d selections / %d links / %d servers, want 0 / 1 / 1", n, count("resource_group_mcp_servers"), count("mcp_servers"))
		}
		mustExec(ctx, t, s, `delete from resource_groups where id = 'rg_m'`)
		if n := count("resource_group_mcp_servers"); n != 0 || count("mcp_servers") != 1 {
			t.Errorf("resource-group delete left %d links / %d servers, want 0 / 1", n, count("mcp_servers"))
		}
	})
}
