// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMigration151 runs migration 151 against a genuine version-150 database
// holding a chat: chats.pending_approval arrives as a not-null integer column
// defaulting to 0 (no existing chat waits for an approval), it round-trips
// through the store (create, update, by id and in the list), and replaying the
// migration is harmless.
func TestMigration151(t *testing.T) {
	forEachDialectMigratedTo(t, 150, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		if cols := tableColumns(ctx, t, s, "chats"); slices.Contains(cols, "pending_approval") {
			t.Fatalf("chats already has the column at v150: %v", cols)
		}
		if err := createUserAtBaseline(ctx, s, newTestUser("u_m151", "m151@example.test", now)); err != nil {
			t.Fatalf("seed user: %v", err)
		}
		mustExec(ctx, t, s, `insert into chats (id, user_id, title, key_version, blob, created_at, updated_at) values (?, ?, ?, ?, ?, ?, ?)`,
			"chat_pre151", "u_m151", "Pre", 0, []byte("blob"), now, now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		raw, ok := tableColumnDecls(ctx, t, s, "chats")["pending_approval"]
		if !ok {
			t.Fatal("chats lacks pending_approval after migration 151")
		}
		if d := strings.ToLower(raw); !strings.Contains(d, "int") || !strings.Contains(d, "not null") || !strings.Contains(d, "0") {
			t.Errorf("column = %q, want integer not null default 0", raw)
		}
		row, err := s.ChatByID(ctx, "chat_pre151")
		if err != nil || row.PendingApproval {
			t.Fatalf("pre-upgrade chat: err=%v pending=%v, want false", err, row.PendingApproval)
		}
		upd := Chat{ID: "chat_pre151", UserID: "u_m151", Title: "Pre", Blob: []byte("blob2"), CreatedAt: now, UpdatedAt: now.Add(time.Minute), PendingApproval: true}
		if err := s.UpdateChat(ctx, upd); err != nil {
			t.Fatalf("update: %v", err)
		}
		if row, err := s.ChatByID(ctx, "chat_pre151"); err != nil || !row.PendingApproval {
			t.Fatalf("after update: err=%v pending=%v, want true", err, row.PendingApproval)
		}
		list, err := s.ChatsByUser(ctx, "u_m151")
		if err != nil || len(list) != 1 || !list[0].PendingApproval {
			t.Fatalf("list: err=%v %+v, want one pending chat", err, list)
		}
		if err := s.CreateChat(ctx, Chat{ID: "chat_new151", UserID: "u_m151", Blob: []byte("b"), CreatedAt: now, UpdatedAt: now, PendingApproval: true}); err != nil {
			t.Fatalf("create: %v", err)
		}
		if row, err := s.ChatByID(ctx, "chat_new151"); err != nil || !row.PendingApproval {
			t.Fatalf("created chat: err=%v pending=%v, want true", err, row.PendingApproval)
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("re-migrate: %v", err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := migration151Up(ctx, tx, s.dl); err != nil {
			_ = tx.Rollback()
			t.Fatalf("re-running migration151Up: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})
}

// TestMemoryChatPendingApprovalRoundTrip pins the RAM store to the SQL one:
// the flag is written by create and update and read by id and in the list.
func TestMemoryChatPendingApprovalRoundTrip(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	m := NewMemoryChatStore(0)
	if err := m.CreateChat(ctx, Chat{ID: "c1", UserID: "u", Blob: []byte("b"), CreatedAt: now, UpdatedAt: now, PendingApproval: true}); err != nil {
		t.Fatal(err)
	}
	if row, err := m.ChatByID(ctx, "c1"); err != nil || !row.PendingApproval {
		t.Fatalf("created: err=%v pending=%v", err, row.PendingApproval)
	}
	if err := m.UpdateChat(ctx, Chat{ID: "c1", UserID: "u", Blob: []byte("b"), UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if row, _ := m.ChatByID(ctx, "c1"); row.PendingApproval {
		t.Fatal("update did not clear the flag")
	}
	if err := m.SaveChatWithBlobs(ctx, Chat{ID: "c1", UserID: "u", Blob: []byte("b"), UpdatedAt: now, PendingApproval: true}, nil, nil); err != nil {
		t.Fatal(err)
	}
	list, err := m.ChatsByUser(ctx, "u")
	if err != nil || len(list) != 1 || !list[0].PendingApproval {
		t.Fatalf("list: err=%v %+v", err, list)
	}
}
