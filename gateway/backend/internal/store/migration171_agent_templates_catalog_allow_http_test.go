// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestMigration171 runs migration 171 against a genuine version-169 database
// holding an agent template: agent_templates gains catalog_allow_http, off for
// the existing row, and replaying the migration is harmless.
func TestMigration171(t *testing.T) {
	forEachDialectMigratedTo(t, 169, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
		if cols := tableColumns(ctx, t, s, "agent_templates"); slices.Contains(cols, "catalog_allow_http") {
			t.Fatalf("agent_templates already has catalog_allow_http at v169: %v", cols)
		}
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
		if err := rerun(ctx, s, migration171Up); err != nil {
			t.Fatalf("re-running migration171Up: %v", err)
		}
		if cols := tableColumns(ctx, t, s, "agent_templates"); !slices.Contains(cols, "catalog_allow_http") {
			t.Fatalf("agent_templates lacks catalog_allow_http: %v", cols)
		}
		got, err := s.AgentTemplateByID(ctx, "agt_pre")
		if err != nil {
			t.Fatal(err)
		}
		if got.CatalogAllowHTTP {
			t.Fatal("pre-upgrade template has catalog_allow_http on, want off")
		}
	})
}
