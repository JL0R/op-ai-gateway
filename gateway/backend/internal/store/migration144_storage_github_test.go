// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

// TestMigration144 checks the GitHub columns of an existing package (empty,
// no publication time, not excluded) and the defaults of a new source row.
func TestMigration144(t *testing.T) {
	forEachDialectMigratedTo(t, 143, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		seedM137Server(ctx, t, s, "srv_a", "storage", now)
		mustExec(ctx, t, s, `insert into storage_packages (id, server_id, kind, category, name, version, state, created_at, updated_at)
			values ('pkg_old', 'srv_a', 'binary', '', 'llama', 'b1', 'ready', ?, ?)`, now, now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		var repo, tag string
		var published sql.NullTime
		var excluded bool
		if err := s.db.QueryRowContext(ctx, `select gh_repo, gh_tag, gh_published_at, exclude_from_cleanup from storage_packages where id = 'pkg_old'`).
			Scan(&repo, &tag, &published, &excluded); err != nil {
			t.Fatal(err)
		}
		if repo != "" || tag != "" || published.Valid || excluded {
			t.Errorf("existing package = %q %q %v %v, want empty, no time, not excluded", repo, tag, published, excluded)
		}

		mustExec(ctx, t, s, `insert into storage_github_sources (id, server_id, repo, mode, created_at) values ('gsr_1', 'srv_a', 'ggml-org/llama.cpp', 'manual', ?)`, now)
		var interval, keep int
		var tracked, state, errText, available string
		var checked sql.NullTime
		if err := s.db.QueryRowContext(ctx, `select check_interval_seconds, keep_versions, tracked_json, state, error, available_tag, last_checked_at
			from storage_github_sources where id = 'gsr_1'`).Scan(&interval, &keep, &tracked, &state, &errText, &available, &checked); err != nil {
			t.Fatal(err)
		}
		if interval != 21600 || keep != 3 || tracked != "[]" || state != "" || errText != "" || available != "" || checked.Valid {
			t.Errorf("source defaults = %d %d %q %q %q %q %v", interval, keep, tracked, state, errText, available, checked)
		}
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(`insert into storage_github_sources (id, server_id, repo, mode, created_at) values ('gsr_2', 'srv_a', 'ggml-org/llama.cpp', 'auto', ?)`), now); err == nil {
			t.Error("a second source for the same repository was accepted")
		}
		mustExec(ctx, t, s, `delete from ai_servers where id = 'srv_a'`)
		var n int
		if err := s.db.QueryRowContext(ctx, `select count(*) from storage_github_sources`).Scan(&n); err != nil || n != 0 {
			t.Errorf("sources after the server delete = %d, %v; want 0", n, err)
		}
	})
}
