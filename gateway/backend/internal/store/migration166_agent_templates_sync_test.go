// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestMigration166 runs migration 166 against a genuine version-165 database
// holding an agent template: agent_templates gains sync_mode, sync_interval_seconds,
// workspace_uid, workspace_gid and state_dir with their defaults (auto, 30, 1000,
// 1000, empty) for the existing row, and replaying the migration is harmless.
func TestMigration166(t *testing.T) {
	forEachDialectMigratedTo(t, 165, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		if cols := tableColumns(ctx, t, s, "agent_templates"); slices.Contains(cols, "sync_mode") {
			t.Fatalf("agent_templates already has sync_mode at v165: %v", cols)
		}
		// Raw inserts: the store's writers need the columns of later
		// migrations (volumes 168, workload_isolation and isolation 169).
		seedM137Server(ctx, t, s, "srv_a", "workload", now)
		mustExec(ctx, t, s, `insert into workload_containers (id, slug, name, server_id, image, memory_mb, mode, workload_type, created_at, updated_at)
			values ('wc_1', 'agent-one', 'agent-one', 'srv_a', 'agent@sha256:aa', 512, 'on_demand', 'agent', ?, ?)`, now, now)
		mustExec(ctx, t, s, `insert into agent_templates (id, slug, name, description, container_id, repo_url, repo_ref,
			repo_user_editable, repo_hosts, max_sessions, idle_timeout_seconds, max_session_seconds, approval,
			bind_run_token_address, approval_wait_seconds, task_permission_wait_seconds, initial_mode, default_model,
			created_at, updated_at)
			values ('agt_pre', 'pre', 'Pre', '', 'wc_1', '', '', 1, '[]', 10, 1800, 86400, 'agent', 1, 3300, 600, 'agent', '', ?, ?)`, now, now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		if err := rerun(ctx, s, migration166Up); err != nil {
			t.Fatalf("re-running migration166Up: %v", err)
		}
		cols := tableColumns(ctx, t, s, "agent_templates")
		for _, want := range []string{"sync_mode", "sync_interval_seconds", "workspace_uid", "workspace_gid", "state_dir"} {
			if !slices.Contains(cols, want) {
				t.Errorf("agent_templates lacks %s: %v", want, cols)
			}
		}
		got, err := s.AgentTemplateByID(ctx, "agt_pre")
		if err != nil {
			t.Fatal(err)
		}
		if got.SyncMode != "auto" || got.SyncIntervalSeconds != 30 || got.WorkspaceUID != 1000 || got.WorkspaceGID != 1000 || got.StateDir != "" {
			t.Fatalf("pre-upgrade template sync settings = %q %d %d %d %q; want the defaults",
				got.SyncMode, got.SyncIntervalSeconds, got.WorkspaceUID, got.WorkspaceGID, got.StateDir)
		}
	})
}
