// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMigration154To157 runs migrations 154-157 against a genuine version-153
// database holding a token, a server and an energy bucket: the agent and vault
// tables arrive with their columns, the new columns default as specified
// (agent_access none, instance_key empty), the old energy row survives with an
// empty instance key, the energy unique key now includes the instance key, and
// replaying each migration is harmless.
func TestMigration154To157(t *testing.T) {
	forEachDialectMigratedTo(t, 153, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
		if err := createUserAtBaseline(ctx, s, newTestUser("u_m", "m@example.test", now)); err != nil {
			t.Fatal(err)
		}
		seedBaselineToken(ctx, t, s, "tok_m", "u_m", "t", "secret-m", now)
		seedM137Server(ctx, t, s, "srv_m", "workload", now)
		mustExec(ctx, t, s, `insert into workload_container_energy (container_id, server_id, bucket_start, cpu_seconds, energy_wh, energy_source)
			values ('wc_old', 'srv_m', ?, 12.5, 3.25, 'measured')`, now)
		mustExec(ctx, t, s, `insert into mcp_tool_calls (id, at) values ('call_old', ?)`, now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		for _, up := range []func(ctx context.Context) error{
			func(ctx context.Context) error { return rerun(ctx, s, migration154Up) },
			func(ctx context.Context) error { return rerun(ctx, s, migration155Up) },
			func(ctx context.Context) error { return rerun(ctx, s, migration156Up) },
			func(ctx context.Context) error { return rerun(ctx, s, migration157Up) },
		} {
			if err := up(ctx); err != nil {
				t.Fatalf("re-running a migration: %v", err)
			}
		}

		wantColumns := map[string][]string{
			"agent_templates": {
				"approval", "approval_wait_seconds", "bind_run_token_address", "container_id", "created_at", "default_model",
				"description", "id", "idle_timeout_seconds", "initial_mode", "max_session_seconds", "max_sessions", "name",
				"owner_user_id", "repo_hosts", "repo_ref", "repo_url", "repo_user_editable", "slug",
				"task_permission_wait_seconds", "updated_at",
				// Added by migration 166.
				"state_dir", "sync_interval_seconds", "sync_mode", "workspace_gid", "workspace_uid",
				// Added by migration 171.
				"catalog_allow_http",
			},
			"resource_group_agents": {"created_at", "resource_group_id", "template_id"},
			"agent_sessions": {
				"acp_session_id", "chat_id", "created_at", "end_reason", "ended_at", "id", "instance_key", "last_activity_at",
				"origin", "parent_token_id", "repo_ref", "repo_url", "started_at", "state", "template_id", "user_id", "vault_entry_ids",
				// Added by migration 178.
				"resume_mode", "resumed_from", "state_clean", "state_dir", "worktree_key",
			},
			"agent_run_tokens": {"created_at", "expires_at", "parent_token_id", "revoked", "session_id", "token_hash", "token_sealed"},
			"vault_entries": {
				"allow_private_address", "allow_push", "base_url", "created_at", "header_name", "header_prefix", "host", "id", "kind",
				"name", "owner_user_id", "path_prefix", "release_allowed", "release_env", "updated_at", "username", "value", "version",
			},
			"vault_entry_agents":           {"entry_id", "template_id"},
			"resource_group_vault_entries": {"created_at", "entry_id", "resource_group_id"},
			"vault_access_log":             {"agent_session_id", "bytes", "entry_id", "entry_name", "id", "kind", "outcome", "at", "user_id"},
			"token_agents":                 {"template_id", "token_id"},
			"token_vault_entries":          {"entry_id", "token_id"},
		}
		for table, want := range wantColumns {
			slices.Sort(want)
			if got := tableColumns(ctx, t, s, table); !reflect.DeepEqual(got, want) {
				t.Errorf("%s columns = %v, want %v", table, got, want)
			}
		}
		for table, col := range map[string]string{
			"api_tokens": "agent_access", "ai_servers": "user_agents_allowed", "usage_events": "agent_session_id",
			"mcp_tool_calls": "agent_session_id", "workload_container_energy": "instance_key",
		} {
			if _, ok := tableColumnDecls(ctx, t, s, table)[col]; !ok {
				t.Errorf("%s lacks %s", table, col)
			}
		}

		var access string
		if err := s.db.QueryRowContext(ctx, s.dl.rebind(`select agent_access from api_tokens where id = 'tok_m'`)).Scan(&access); err != nil || access != "none" {
			t.Fatalf("existing token agent_access = %q, %v; want none", access, err)
		}
		var allowed int
		if err := s.db.QueryRowContext(ctx, s.dl.rebind(`select user_agents_allowed from ai_servers where id = 'srv_m'`)).Scan(&allowed); err != nil || allowed != 0 {
			t.Fatalf("existing server user_agents_allowed = %d, %v; want 0", allowed, err)
		}
		var sessionID string
		if err := s.db.QueryRowContext(ctx, s.dl.rebind(`select agent_session_id from mcp_tool_calls where id = 'call_old'`)).Scan(&sessionID); err != nil || sessionID != "" {
			t.Fatalf("existing MCP call agent_session_id = %q, %v; want empty", sessionID, err)
		}

		if d := strings.ToLower(tableColumnDecls(ctx, t, s, "usage_events")["agent_session_id"]); !strings.Contains(d, "not null") || !strings.Contains(d, "''") {
			t.Errorf("usage_events.agent_session_id = %q, want text not null default ''", d)
		}

		var key string
		var cpu, wh float64
		var source string
		if err := s.db.QueryRowContext(ctx, s.dl.rebind(`select instance_key, cpu_seconds, energy_wh, energy_source from workload_container_energy where container_id = 'wc_old'`)).Scan(&key, &cpu, &wh, &source); err != nil ||
			key != "" || cpu != 12.5 || wh != 3.25 || source != "measured" {
			t.Fatalf("old energy row = %q %v %v %q, %v; want it kept with an empty instance key", key, cpu, wh, source, err)
		}
		insert := `insert into workload_container_energy (container_id, instance_key, server_id, bucket_start) values (?, ?, 'srv_m', ?)`
		mustExec(ctx, t, s, insert, "wc_old", "u1/session:ags_1", now)
		mustExec(ctx, t, s, insert, "wc_old", "u2/session:ags_2", now)
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(insert), "wc_old", "u2/session:ags_2", now); err == nil {
			t.Error("a duplicate (container, instance key, bucket) energy row was accepted")
		}
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(insert), "wc_old", "", now); err == nil {
			t.Error("a duplicate (container, empty key, bucket) energy row was accepted")
		}
		// The per-session reads (MCP call counts, energy by instance key) each
		// have an index led by their column.
		for _, idx := range []string{
			"idx_workload_container_energy_server", "idx_workload_container_energy_unpriced",
			"idx_mcp_tool_calls_agent_session", "idx_workload_container_energy_instance",
		} {
			if !indexExists(t, s, idx) {
				t.Errorf("%s missing after the rebuild", idx)
			}
		}
		// usage_events is the busiest write table and nothing reads it by
		// agent_session_id (per-session usage goes through session_id), so that
		// column has no index of its own.
		if indexExists(t, s, "idx_usage_events_agent_session") {
			t.Error("idx_usage_events_agent_session exists; nothing queries it")
		}
		if !strings.Contains(strings.ToLower(tableColumnDecls(ctx, t, s, "workload_container_energy")["energy_source"]), "unpriced") {
			t.Error("energy_source lost its default in the rebuild")
		}
	})
}

// rerun runs one migration function again in its own transaction.
func rerun(ctx context.Context, s *SQLStore, up func(context.Context, *sql.Tx, dialect) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := up(ctx, tx, s.dl); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}
