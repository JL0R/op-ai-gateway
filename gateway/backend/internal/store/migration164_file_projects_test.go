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

// TestMigration164 runs migration 164 against a genuine version-163 database
// holding a user: the file project tables arrive with their columns, the role
// checks, the unique invite per project and address, the unique token hash, the
// user index and the cascades, and replaying the migration is harmless.
func TestMigration164(t *testing.T) {
	forEachDialectMigratedTo(t, 163, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		if err := createUserAtBaseline(ctx, s, newTestUser("u_m164", "m164@example.test", now)); err != nil {
			t.Fatal(err)
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		if err := rerun(ctx, s, migration164Up); err != nil {
			t.Fatalf("re-running migration164Up: %v", err)
		}

		wantColumns := map[string][]string{
			"file_projects":        {"created_at", "deleted_at", "id", "name", "owner_user_id", "storage_server_id", "updated_at"},
			"file_project_members": {"joined_at", "project_id", "role", "user_id"},
			"file_project_invites": {"created_at", "email_norm", "expires_at", "id", "invited_by", "project_id", "role", "token_sha256"},
		}
		for table, want := range wantColumns {
			slices.Sort(want)
			if got := tableColumns(ctx, t, s, table); !reflect.DeepEqual(got, want) {
				t.Errorf("%s columns = %v, want %v", table, got, want)
			}
		}
		if !indexExists(t, s, "idx_file_project_members_user") {
			t.Error("idx_file_project_members_user missing")
		}

		mustExec(ctx, t, s, `insert into file_projects (id, name, owner_user_id, created_at, updated_at) values ('fpr_1', 'P', 'u_m164', ?, ?)`, now, now)
		member := `insert into file_project_members (project_id, user_id, role, joined_at) values (?, ?, ?, ?)`
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(member), "fpr_1", "u_m164", "admin", now); err == nil {
			t.Error("a member role outside owner/writer/reader was accepted")
		}
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(member), "fpr_1", "u_nope", "reader", now); err == nil {
			t.Error("a member with an unknown user was accepted")
		}
		mustExec(ctx, t, s, member, "fpr_1", "u_m164", "owner", now)
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(member), "fpr_1", "u_m164", "reader", now); err == nil {
			t.Error("a duplicate (project, user) member was accepted")
		}

		invite := `insert into file_project_invites (id, project_id, email_norm, role, token_sha256, invited_by, created_at, expires_at)
			values (?, 'fpr_1', ?, ?, ?, 'u_m164', ?, ?)`
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(invite), "fpi_x", "a@example.test", "owner", "h0", now, now); err == nil {
			t.Error("an invite for the owner role was accepted")
		}
		mustExec(ctx, t, s, invite, "fpi_1", "a@example.test", "reader", "h1", now, now)
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(invite), "fpi_2", "a@example.test", "writer", "h2", now, now); err == nil {
			t.Error("a second invite for one project and address was accepted")
		}
		if _, err := s.db.ExecContext(ctx, s.dl.rebind(invite), "fpi_3", "b@example.test", "writer", "h1", now, now); err == nil {
			t.Error("a duplicate token hash was accepted")
		}

		// Deleting the project removes members and invites; deleting a user only
		// their memberships.
		mustExec(ctx, t, s, `insert into file_projects (id, name, owner_user_id, created_at, updated_at) values ('fpr_2', 'Q', 'u_m164', ?, ?)`, now, now)
		mustExec(ctx, t, s, member, "fpr_2", "u_m164", "owner", now)
		mustExec(ctx, t, s, `delete from users where id = 'u_m164'`)
		count := func(q string) int {
			var n int
			if err := s.db.QueryRowContext(ctx, q).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if n := count(`select count(*) from file_project_members`); n != 0 {
			t.Errorf("members after the user delete = %d, want 0", n)
		}
		if n := count(`select count(*) from file_projects`); n != 2 {
			t.Errorf("projects after the user delete = %d, want 2 (no FK on the owner)", n)
		}
		mustExec(ctx, t, s, `delete from file_projects where id = 'fpr_1'`)
		if n := count(`select count(*) from file_project_invites`); n != 0 {
			t.Errorf("invites after the project delete = %d, want 0", n)
		}
	})
}
