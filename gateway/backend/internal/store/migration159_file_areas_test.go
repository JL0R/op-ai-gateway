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

// TestMigration159To161 runs migrations 159-161 against a genuine version-158
// database holding a user who had chat logging on and a server: the file-area
// and chat-group tables arrive with their columns and defaults, the live-area
// unique index lets a new area follow a soft delete, the server gets
// files_allowed = 0, the chat logging opt-in is reset, and replaying each
// migration is harmless.
func TestMigration159To161(t *testing.T) {
	forEachDialectMigratedTo(t, 158, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		for _, id := range []string{"u_on", "u_off"} {
			if err := createUserAtBaseline(ctx, s, newTestUser(id, id+"@example.test", now)); err != nil {
				t.Fatal(err)
			}
		}
		mustExec(ctx, t, s, `update users set chat_log_communication = 1 where id = 'u_on'`)
		seedM137Server(ctx, t, s, "srv_m", "storage", now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		for _, up := range []func(ctx context.Context) error{
			func(ctx context.Context) error { return rerun(ctx, s, migration159Up) },
			func(ctx context.Context) error { return rerun(ctx, s, migration160Up) },
			func(ctx context.Context) error { return rerun(ctx, s, migration161Up) },
		} {
			if err := up(ctx); err != nil {
				t.Fatalf("re-running a migration: %v", err)
			}
		}

		wantColumns := map[string][]string{
			"file_areas": {
				"created_at", "deleted_at", "dek_sealed", "entries_since_checkpoint", "head_seq", "id", "key_version",
				"last_compacted_at", "mode", "name", "owner_id", "owner_kind", "quota_bytes", "scope", "scope_ref",
				"storage_server_id", "updated_at", "usage_at", "used_bytes",
				// migration 167
				"retention_all_seconds", "retention_daily_seconds", "retention_hourly_seconds",
			},
			"file_area_secrets":  {"access", "area_id", "created_at", "principal", "secret_sealed", "secret_sha256"},
			"chat_groups":        {"created_at", "id", "name", "owner_id", "owner_kind", "updated_at"},
			"chat_group_members": {"chat_id", "group_id"},
		}
		for table, want := range wantColumns {
			slices.Sort(want)
			if got := tableColumns(ctx, t, s, table); !reflect.DeepEqual(got, want) {
				t.Errorf("%s columns = %v, want %v", table, got, want)
			}
		}
		if _, ok := tableColumnDecls(ctx, t, s, "ai_servers")["files_allowed"]; !ok {
			t.Error("ai_servers lacks files_allowed")
		}
		for _, idx := range []string{"idx_file_areas_live_owner_scope", "idx_file_areas_owner", "idx_file_areas_server", "idx_chat_group_members_chat"} {
			if !indexExists(t, s, idx) {
				t.Errorf("%s missing", idx)
			}
		}

		var allowed int
		if err := s.db.QueryRowContext(ctx, s.dl.rebind(`select files_allowed from ai_servers where id = 'srv_m'`)).Scan(&allowed); err != nil || allowed != 0 {
			t.Fatalf("existing server files_allowed = %d, %v; want 0", allowed, err)
		}
		for id, want := range map[string]int{"u_on": 0, "u_off": 0} {
			var got int
			if err := s.db.QueryRowContext(ctx, s.dl.rebind(`select chat_log_communication from users where id = ?`), id).Scan(&got); err != nil || got != want {
				t.Fatalf("user %s chat_log_communication = %d, %v; want %d", id, got, err, want)
			}
		}

		// Defaults of a row that names only the required columns.
		insert := `insert into file_areas (id, owner_kind, owner_id, scope, storage_server_id, dek_sealed, key_version, created_at, updated_at)
			values (?, 'user', 'u_on', 'user', 'srv_m', 'enc:x', 1, ?, ?)`
		mustExec(ctx, t, s, insert, "far_1", now, now)
		var name, scopeRef, mode string
		var quota, used, head, since int64
		var usageAt, deletedAt, compactedAt *time.Time
		if err := s.db.QueryRowContext(ctx, s.dl.rebind(`select name, scope_ref, mode, quota_bytes, used_bytes, head_seq, entries_since_checkpoint,
			usage_at, deleted_at, last_compacted_at from file_areas where id = 'far_1'`)).
			Scan(&name, &scopeRef, &mode, &quota, &used, &head, &since, &usageAt, &deletedAt, &compactedAt); err != nil {
			t.Fatal(err)
		}
		if name != "" || scopeRef != "" || mode != "shared" || quota != 0 || used != 0 || head != 0 || since != 0 ||
			usageAt != nil || deletedAt != nil || compactedAt != nil {
			t.Errorf("file_areas defaults = %q %q %q %d %d %d %d %v %v %v", name, scopeRef, mode, quota, used, head, since, usageAt, deletedAt, compactedAt)
		}

		// One live area per owner/scope/ref; a soft delete frees the slot.
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(insert), "far_2", now, now); err == nil {
			t.Fatal("a second live area for the same owner/scope/ref was accepted")
		}
		mustExec(ctx, t, s, `update file_areas set deleted_at = ? where id = 'far_1'`, now)
		mustExec(ctx, t, s, insert, "far_2", now, now)
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(insert), "far_3", now, now); err == nil {
			t.Fatal("a third live area was accepted next to far_2")
		}

		// The storage server reference has no cascade.
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(`delete from ai_servers where id = 'srv_m'`)); err == nil {
			t.Error("deleting a server that holds areas was accepted")
		}

		// The secret cascades with its area; the primary key is (area, principal).
		sec := `insert into file_area_secrets (area_id, principal, access, secret_sealed, secret_sha256, created_at) values ('far_2', ?, 'rw', 's', 'h', ?)`
		mustExec(ctx, t, s, sec, "user:u_on", now)
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(sec), "user:u_on", now); err == nil {
			t.Error("a duplicate (area, principal) secret was accepted")
		}
		mustExec(ctx, t, s, `delete from file_areas where id = 'far_2'`)
		var n int
		if err := s.db.QueryRowContext(ctx, `select count(*) from file_area_secrets`).Scan(&n); err != nil || n != 0 {
			t.Errorf("secrets after area delete = %d, %v; want 0", n, err)
		}

		// chat_groups: unique name per owner.
		grp := `insert into chat_groups (id, owner_kind, owner_id, name, created_at, updated_at) values (?, 'user', 'u_on', ?, ?, ?)`
		mustExec(ctx, t, s, grp, "cgr_1", "Work", now, now)
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(grp), "cgr_2", "Work", now, now); err == nil {
			t.Error("a duplicate group name for one owner was accepted")
		}
		if d := strings.ToLower(tableColumnDecls(ctx, t, s, "file_areas")["mode"]); !strings.Contains(d, "shared") {
			t.Errorf("file_areas.mode = %q, want default 'shared'", d)
		}
	})
}
