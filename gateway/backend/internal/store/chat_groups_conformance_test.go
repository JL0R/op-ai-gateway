// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

// chatGroupStore is the chat-group method set both SQLStore and
// MemoryChatGroupStore expose.
type chatGroupStore interface {
	CreateChatGroup(ctx context.Context, g ChatGroup) error
	RenameChatGroup(ctx context.Context, id, name string, at time.Time) error
	DeleteChatGroup(ctx context.Context, id string) error
	ChatGroupByID(ctx context.Context, id string) (ChatGroup, error)
	ChatGroupsByOwner(ctx context.Context, ownerKind, ownerID string) ([]ChatGroup, error)
	SetChatGroupMembers(ctx context.Context, groupID string, chatIDs []string) error
	ChatGroupMembers(ctx context.Context, groupID string) ([]string, error)
	ChatGroupsOfChat(ctx context.Context, chatID string) ([]string, error)
}

var (
	_ chatGroupStore = (*SQLStore)(nil)
	_ chatGroupStore = (*MemoryChatGroupStore)(nil)
)

// runChatGroupConformance drives one store; chats is the chat store the group
// store follows (the SQL store is its own).
func runChatGroupConformance(t *testing.T, s chatGroupStore, chats chatStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{"chat_1", "chat_2", "chat_3"} {
		if err := chats.CreateChat(ctx, Chat{ID: id, UserID: "usr_cg", Title: id, KeyVersion: 1, Blob: []byte("b"), CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	g1 := ChatGroup{ID: "cgr_1", OwnerKind: "user", OwnerID: "usr_cg", Name: "Work", CreatedAt: now, UpdatedAt: now}
	if err := s.CreateChatGroup(ctx, g1); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ChatGroupByID(ctx, "cgr_1"); err != nil || !reflect.DeepEqual(got, g1) {
		t.Fatalf("ChatGroupByID = %+v, %v; want %+v", got, err, g1)
	}
	if _, err := s.ChatGroupByID(ctx, "cgr_nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing group = %v", err)
	}

	// Names are unique per owner, not globally.
	if err := s.CreateChatGroup(ctx, ChatGroup{ID: "cgr_dup", OwnerKind: "user", OwnerID: "usr_cg", Name: "Work", CreatedAt: now, UpdatedAt: now}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate name = %v, want ErrConflict", err)
	}
	if err := s.CreateChatGroup(ctx, ChatGroup{ID: "cgr_other", OwnerKind: "user", OwnerID: "usr_other", Name: "Work", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("same name for another owner: %v", err)
	}
	g2 := ChatGroup{ID: "cgr_2", OwnerKind: "user", OwnerID: "usr_cg", Name: "Home", CreatedAt: now, UpdatedAt: now}
	if err := s.CreateChatGroup(ctx, g2); err != nil {
		t.Fatal(err)
	}
	if list, err := s.ChatGroupsByOwner(ctx, "user", "usr_cg"); err != nil || len(list) != 2 || list[0].ID != "cgr_2" || list[1].ID != "cgr_1" {
		t.Fatalf("ChatGroupsByOwner = %+v, %v; want Home then Work", list, err)
	}
	if list, err := s.ChatGroupsByOwner(ctx, "user", "usr_none"); err != nil || list == nil || len(list) != 0 {
		t.Fatalf("ChatGroupsByOwner(none) = %#v, %v; want empty non-nil", list, err)
	}

	// Rename: conflict with a sibling, success otherwise, missing group.
	if err := s.RenameChatGroup(ctx, "cgr_2", "Work", now); !errors.Is(err, ErrConflict) {
		t.Fatalf("rename onto a used name = %v, want ErrConflict", err)
	}
	later := now.Add(time.Hour)
	if err := s.RenameChatGroup(ctx, "cgr_2", "Garden", later); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ChatGroupByID(ctx, "cgr_2"); got.Name != "Garden" || !got.UpdatedAt.Equal(later) {
		t.Fatalf("after rename = %+v", got)
	}
	if err := s.RenameChatGroup(ctx, "cgr_nope", "x", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rename missing = %v", err)
	}

	// Member set replace (repeated ids collapse), failed replace changes nothing.
	if err := s.SetChatGroupMembers(ctx, "cgr_1", []string{"chat_1", "chat_2", "chat_2"}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ChatGroupMembers(ctx, "cgr_1"); err != nil || !reflect.DeepEqual(got, []string{"chat_1", "chat_2"}) {
		t.Fatalf("members = %v, %v", got, err)
	}
	if err := s.SetChatGroupMembers(ctx, "cgr_1", []string{"chat_3", "chat_missing"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown member chat = %v, want ErrNotFound", err)
	}
	if got, _ := s.ChatGroupMembers(ctx, "cgr_1"); !reflect.DeepEqual(got, []string{"chat_1", "chat_2"}) {
		t.Fatalf("failed replace changed the set: %v", got)
	}
	if err := s.SetChatGroupMembers(ctx, "cgr_nope", []string{"chat_1"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("members of a missing group = %v", err)
	}
	if err := s.SetChatGroupMembers(ctx, "cgr_1", []string{"chat_2", "chat_3"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ChatGroupMembers(ctx, "cgr_1"); !reflect.DeepEqual(got, []string{"chat_2", "chat_3"}) {
		t.Fatalf("replaced members = %v", got)
	}
	if err := s.SetChatGroupMembers(ctx, "cgr_2", []string{"chat_3"}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ChatGroupsOfChat(ctx, "chat_3"); err != nil || !reflect.DeepEqual(got, []string{"cgr_1", "cgr_2"}) {
		t.Fatalf("ChatGroupsOfChat = %v, %v", got, err)
	}
	if got, err := s.ChatGroupsOfChat(ctx, "chat_1"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("ChatGroupsOfChat(chat_1) = %#v, %v; want empty non-nil", got, err)
	}
	if _, err := s.ChatGroupMembers(ctx, "cgr_nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ChatGroupMembers(missing) = %v", err)
	}

	// Deleting a chat removes its memberships.
	if err := chats.DeleteChat(ctx, "chat_3"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ChatGroupMembers(ctx, "cgr_1"); !reflect.DeepEqual(got, []string{"chat_2"}) {
		t.Fatalf("members after a chat delete = %v", got)
	}
	if got, _ := s.ChatGroupsOfChat(ctx, "chat_3"); len(got) != 0 {
		t.Fatalf("deleted chat still in groups: %v", got)
	}

	// Deleting a group removes its members but not the chats.
	if err := s.DeleteChatGroup(ctx, "cgr_1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ChatGroupMembers(ctx, "cgr_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("members of a deleted group = %v", err)
	}
	if got, _ := s.ChatGroupsOfChat(ctx, "chat_2"); len(got) != 0 {
		t.Fatalf("chat_2 still in a group: %v", got)
	}
	if _, err := chats.ChatByID(ctx, "chat_2"); err != nil {
		t.Fatalf("group delete removed a chat: %v", err)
	}
	if err := s.DeleteChatGroup(ctx, "cgr_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete = %v", err)
	}
}

func TestChatGroupStoreConformance(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		chats := NewMemoryChatStore(0)
		runChatGroupConformance(t, NewMemoryChatGroupStore(chats), chats)
	})
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		now := time.Now().UTC()
		if err := s.CreateUser(context.Background(), User{
			ID: "usr_cg", Email: "cg@example.test", DisplayName: "cg", Role: "user",
			Status: UserStatusActive, PreferredLanguage: "de", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		runChatGroupConformance(t, s, s)
	})
}
