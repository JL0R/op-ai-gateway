// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestMigration165 runs migration 165 against a genuine version-164 database
// holding a personal chat: chats gains project_id, shared and creator_user_id
// with NULL/0/NULL for the existing row, a project delete takes its chats with
// it, the (project_id, updated_at) index exists, and replaying the migration is
// harmless.
func TestMigration165(t *testing.T) {
	forEachDialectMigratedTo(t, 164, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		if err := createUserAtBaseline(ctx, s, newTestUser("u_m165", "m165@example.test", now)); err != nil {
			t.Fatal(err)
		}
		if cols := tableColumns(ctx, t, s, "chats"); slices.Contains(cols, "project_id") {
			t.Fatalf("chats already has project_id at v164: %v", cols)
		}
		mustExec(ctx, t, s, `insert into chats (id, user_id, title, key_version, blob, created_at, updated_at) values (?, ?, ?, ?, ?, ?, ?)`,
			"chat_pre165", "u_m165", "Pre", 0, []byte("blob"), now, now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		if err := rerun(ctx, s, migration165Up); err != nil {
			t.Fatalf("re-running migration165Up: %v", err)
		}
		cols := tableColumns(ctx, t, s, "chats")
		for _, want := range []string{"project_id", "shared", "creator_user_id"} {
			if !slices.Contains(cols, want) {
				t.Errorf("chats lacks %s: %v", want, cols)
			}
		}
		if !indexExists(t, s, "idx_chats_project_updated") {
			t.Error("idx_chats_project_updated missing")
		}
		row, err := s.ChatByID(ctx, "chat_pre165")
		if err != nil || row.ProjectID != "" || row.Shared || row.CreatorUserID != "" {
			t.Fatalf("pre-upgrade chat = %+v, %v; want a personal chat", row, err)
		}
		var projectNull, creatorNull bool
		if err := s.db.QueryRowContext(ctx, `select project_id is null, creator_user_id is null from chats where id = 'chat_pre165'`).Scan(&projectNull, &creatorNull); err != nil || !projectNull || !creatorNull {
			t.Fatalf("pre-upgrade chat project_id/creator_user_id NULL = %v/%v, %v", projectNull, creatorNull, err)
		}

		// A project chat goes with its project; an unknown project is refused.
		mustExec(ctx, t, s, `insert into file_projects (id, name, owner_user_id, created_at, updated_at) values ('fpr_1', 'P', 'u_m165', ?, ?)`, now, now)
		pc := Chat{ID: "chat_proj", UserID: "u_m165", Title: "T", Blob: []byte("b"), CreatedAt: now, UpdatedAt: now, ProjectID: "fpr_1", Shared: true, CreatorUserID: "u_m165"}
		if err := s.CreateChat(ctx, pc); err != nil {
			t.Fatalf("create project chat: %v", err)
		}
		bad := pc
		bad.ID, bad.ProjectID = "chat_bad", "fpr_missing"
		if err := s.CreateChat(ctx, bad); err == nil {
			t.Error("a chat of an unknown project was accepted")
		}
		mustExec(ctx, t, s, `delete from file_projects where id = 'fpr_1'`)
		if _, err := s.ChatByID(ctx, "chat_proj"); err == nil {
			t.Error("the project chat survived its project")
		}
		if _, err := s.ChatByID(ctx, "chat_pre165"); err != nil {
			t.Errorf("personal chat lost: %v", err)
		}
	})
}
