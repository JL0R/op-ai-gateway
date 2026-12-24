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

// fileProjectStore is the file-project method set both SQLStore and
// MemoryFileProjectStore expose.
type fileProjectStore interface {
	CreateFileProject(ctx context.Context, p FileProject, owner FileProjectMember) error
	FileProjectByID(ctx context.Context, id string) (FileProject, error)
	FileProjectsOfUser(ctx context.Context, userID string) ([]FileProject, error)
	RenameFileProject(ctx context.Context, id, name string, at time.Time) error
	SetFileProjectStorageServer(ctx context.Context, id, serverID string, at time.Time) error
	SoftDeleteFileProject(ctx context.Context, id string, at time.Time) error
	DeleteFileProject(ctx context.Context, id string) error
	SetFileProjectMember(ctx context.Context, m FileProjectMember) error
	RemoveFileProjectMember(ctx context.Context, projectID, userID string) error
	FileProjectMembers(ctx context.Context, projectID string) ([]FileProjectMember, error)
	FileProjectRole(ctx context.Context, projectID, userID string) (string, error)
	SetFileProjectOwner(ctx context.Context, projectID, userID string) error
	UpsertFileProjectInvite(ctx context.Context, inv FileProjectInvite) error
	FileProjectInvites(ctx context.Context, projectID string) ([]FileProjectInvite, error)
	FileProjectInviteByTokenHash(ctx context.Context, tokenSHA256 string) (FileProjectInvite, error)
	DeleteFileProjectInvite(ctx context.Context, id string) error
	CountFileProjectInvitesBy(ctx context.Context, userID string, since time.Time) (int, error)
}

var (
	_ fileProjectStore = (*SQLStore)(nil)
	_ fileProjectStore = (*MemoryFileProjectStore)(nil)
)

var fileProjectTestUsers = []string{"usr_fp1", "usr_fp2", "usr_fp3"}

func runFileProjectConformance(t *testing.T, s fileProjectStore, chats chatStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	p1 := FileProject{ID: "fpr_1", Name: "Beta", OwnerUserID: "usr_fp1", StorageServerID: "srv_x", CreatedAt: now, UpdatedAt: now}
	owner1 := FileProjectMember{ProjectID: "fpr_1", UserID: "usr_fp1", Role: "owner", JoinedAt: now}
	if err := s.CreateFileProject(ctx, p1, owner1); err != nil {
		t.Fatalf("create: %v", err)
	}
	if got, err := s.FileProjectByID(ctx, "fpr_1"); err != nil || !reflect.DeepEqual(got, p1) {
		t.Fatalf("FileProjectByID = %+v, %v; want %+v", got, err, p1)
	}
	if _, err := s.FileProjectByID(ctx, "fpr_nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing project = %v", err)
	}
	// A reused id conflicts and leaves the first project alone.
	if err := s.CreateFileProject(ctx, FileProject{ID: "fpr_1", Name: "Other", OwnerUserID: "usr_fp2", CreatedAt: now, UpdatedAt: now},
		FileProjectMember{UserID: "usr_fp2", Role: "owner", JoinedAt: now}); !errors.Is(err, ErrConflict) {
		t.Fatalf("reused id = %v, want ErrConflict", err)
	}
	if members, _ := s.FileProjectMembers(ctx, "fpr_1"); len(members) != 1 {
		t.Fatalf("members after the rejected create = %+v", members)
	}
	// A project without a placement choice reads back with an empty server id.
	p2 := FileProject{ID: "fpr_2", Name: "Alpha", OwnerUserID: "usr_fp2", CreatedAt: now, UpdatedAt: now}
	if err := s.CreateFileProject(ctx, p2, FileProjectMember{UserID: "usr_fp2", Role: "owner", JoinedAt: now}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.FileProjectByID(ctx, "fpr_2"); !reflect.DeepEqual(got, p2) {
		t.Fatalf("FileProjectByID(fpr_2) = %+v, want %+v", got, p2)
	}

	later := now.Add(time.Hour)
	// The placement choice is set, replaced and cleared; an unknown project is ErrNotFound.
	for _, server := range []string{"srv_y", ""} {
		if err := s.SetFileProjectStorageServer(ctx, "fpr_2", server, later); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.FileProjectByID(ctx, "fpr_2"); got.StorageServerID != server || !got.UpdatedAt.Equal(later) {
			t.Fatalf("after placement %q: %+v", server, got)
		}
	}
	if err := s.SetFileProjectStorageServer(ctx, "fpr_nope", "srv_y", later); !errors.Is(err, ErrNotFound) {
		t.Fatalf("placement of a missing project = %v, want ErrNotFound", err)
	}
	if err := s.RenameFileProject(ctx, "fpr_2", p2.Name, now); err != nil { // restore updated_at for the later comparisons
		t.Fatal(err)
	}

	// Roles: upsert keeps joined_at, role lookup, "" for a non-member.
	if err := s.SetFileProjectMember(ctx, FileProjectMember{ProjectID: "fpr_1", UserID: "usr_fp2", Role: "reader", JoinedAt: later}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetFileProjectMember(ctx, FileProjectMember{ProjectID: "fpr_1", UserID: "usr_fp3", Role: "writer", JoinedAt: later.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetFileProjectMember(ctx, FileProjectMember{ProjectID: "fpr_1", UserID: "usr_fp2", Role: "writer", JoinedAt: later.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	wantMembers := []FileProjectMember{
		{ProjectID: "fpr_1", UserID: "usr_fp1", Role: "owner", JoinedAt: now},
		{ProjectID: "fpr_1", UserID: "usr_fp2", Role: "writer", JoinedAt: later},
		{ProjectID: "fpr_1", UserID: "usr_fp3", Role: "writer", JoinedAt: later.Add(time.Minute)},
	}
	if got, err := s.FileProjectMembers(ctx, "fpr_1"); err != nil || !reflect.DeepEqual(got, wantMembers) {
		t.Fatalf("FileProjectMembers = %+v, %v; want %+v", got, err, wantMembers)
	}
	if got, err := s.FileProjectMembers(ctx, "fpr_nope"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("members of a missing project = %#v, %v; want empty non-nil", got, err)
	}
	if role, err := s.FileProjectRole(ctx, "fpr_1", "usr_fp2"); err != nil || role != "writer" {
		t.Fatalf("FileProjectRole = %q, %v", role, err)
	}
	if role, err := s.FileProjectRole(ctx, "fpr_2", "usr_fp1"); err != nil || role != "" {
		t.Fatalf("FileProjectRole(non-member) = %q, %v; want empty", role, err)
	}
	if err := s.SetFileProjectMember(ctx, FileProjectMember{ProjectID: "fpr_nope", UserID: "usr_fp2", Role: "reader", JoinedAt: now}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("member of a missing project = %v, want ErrNotFound", err)
	}

	// FileProjectsOfUser: live projects of any role, by name.
	if got, err := s.FileProjectsOfUser(ctx, "usr_fp2"); err != nil || len(got) != 2 || got[0].ID != "fpr_2" || got[1].ID != "fpr_1" {
		t.Fatalf("FileProjectsOfUser = %+v, %v; want Alpha then Beta", got, err)
	}
	if got, err := s.FileProjectsOfUser(ctx, "usr_none"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("FileProjectsOfUser(none) = %#v, %v; want empty non-nil", got, err)
	}

	// Rename, soft delete (first time wins, hidden from the live list).
	if err := s.RenameFileProject(ctx, "fpr_2", "Gamma", later); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.FileProjectByID(ctx, "fpr_2"); got.Name != "Gamma" || !got.UpdatedAt.Equal(later) {
		t.Fatalf("after rename = %+v", got)
	}
	if got, _ := s.FileProjectsOfUser(ctx, "usr_fp2"); got[0].ID != "fpr_1" || got[1].ID != "fpr_2" {
		t.Fatalf("order after rename = %+v", got)
	}
	for name, err := range map[string]error{
		"rename": s.RenameFileProject(ctx, "fpr_nope", "x", now),
		"soft":   s.SoftDeleteFileProject(ctx, "fpr_nope", now),
		"delete": s.DeleteFileProject(ctx, "fpr_nope"),
		"remove": s.RemoveFileProjectMember(ctx, "fpr_1", "usr_none"),
		"owner":  s.SetFileProjectOwner(ctx, "fpr_nope", "usr_fp1"),
		"invite": s.DeleteFileProjectInvite(ctx, "fpi_nope"),
	} {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("%s on a missing row = %v, want ErrNotFound", name, err)
		}
	}
	if err := s.SoftDeleteFileProject(ctx, "fpr_2", later); err != nil {
		t.Fatal(err)
	}
	if err := s.SoftDeleteFileProject(ctx, "fpr_2", later.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.FileProjectByID(ctx, "fpr_2"); got.DeletedAt == nil || !got.DeletedAt.Equal(later) {
		t.Fatalf("DeletedAt = %v, want the first deletion %v", got.DeletedAt, later)
	}
	if got, _ := s.FileProjectsOfUser(ctx, "usr_fp2"); len(got) != 1 || got[0].ID != "fpr_1" {
		t.Fatalf("live projects after a soft delete = %+v", got)
	}

	// Removing a member.
	if err := s.RemoveFileProjectMember(ctx, "fpr_1", "usr_fp3"); err != nil {
		t.Fatal(err)
	}
	if role, _ := s.FileProjectRole(ctx, "fpr_1", "usr_fp3"); role != "" {
		t.Fatalf("removed member still has role %q", role)
	}

	// Owner transfer: one step, old owner becomes writer; a non-member new
	// owner changes nothing.
	if err := s.SetFileProjectOwner(ctx, "fpr_1", "usr_fp3"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("transfer to a non-member = %v, want ErrNotFound", err)
	}
	if got, _ := s.FileProjectByID(ctx, "fpr_1"); got.OwnerUserID != "usr_fp1" {
		t.Fatalf("failed transfer changed the owner: %+v", got)
	}
	if role, _ := s.FileProjectRole(ctx, "fpr_1", "usr_fp1"); role != "owner" {
		t.Fatalf("failed transfer changed the old owner's role to %q", role)
	}
	if err := s.SetFileProjectOwner(ctx, "fpr_1", "usr_fp2"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.FileProjectByID(ctx, "fpr_1"); got.OwnerUserID != "usr_fp2" {
		t.Fatalf("owner after transfer = %+v", got)
	}
	for user, want := range map[string]string{"usr_fp2": "owner", "usr_fp1": "writer"} {
		if role, _ := s.FileProjectRole(ctx, "fpr_1", user); role != want {
			t.Errorf("role of %s after transfer = %q, want %q", user, role, want)
		}
	}
	// A previous owner who left is not resurrected.
	if err := s.RemoveFileProjectMember(ctx, "fpr_1", "usr_fp1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetFileProjectMember(ctx, FileProjectMember{ProjectID: "fpr_1", UserID: "usr_fp3", Role: "reader", JoinedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetFileProjectOwner(ctx, "fpr_1", "usr_fp3"); err != nil {
		t.Fatal(err)
	}
	if members, _ := s.FileProjectMembers(ctx, "fpr_1"); len(members) != 2 {
		t.Fatalf("members after a transfer from a departed owner = %+v", members)
	}
	if role, _ := s.FileProjectRole(ctx, "fpr_1", "usr_fp2"); role != "writer" {
		t.Fatalf("former owner role = %q, want writer", role)
	}

	// Invites: upsert replaces token, role, inviter and times (the id stays);
	// lookup by token hash; unique token hash; listing; counting; delete.
	inv1 := FileProjectInvite{
		ID: "fpi_1", ProjectID: "fpr_1", EmailNorm: "a@example.test", Role: "reader", TokenSHA256: "hash1",
		InvitedBy: "usr_fp3", CreatedAt: now, ExpiresAt: now.Add(48 * time.Hour),
	}
	if err := s.UpsertFileProjectInvite(ctx, inv1); err != nil {
		t.Fatal(err)
	}
	if got, err := s.FileProjectInviteByTokenHash(ctx, "hash1"); err != nil || !reflect.DeepEqual(got, inv1) {
		t.Fatalf("FileProjectInviteByTokenHash = %+v, %v; want %+v", got, err, inv1)
	}
	replaced := inv1
	replaced.ID = "fpi_ignored"
	replaced.Role, replaced.TokenSHA256, replaced.InvitedBy = "writer", "hash2", "usr_fp2"
	replaced.CreatedAt, replaced.ExpiresAt = later, later.Add(48*time.Hour)
	if err := s.UpsertFileProjectInvite(ctx, replaced); err != nil {
		t.Fatal(err)
	}
	replaced.ID = "fpi_1"
	if got, err := s.FileProjectInviteByTokenHash(ctx, "hash2"); err != nil || !reflect.DeepEqual(got, replaced) {
		t.Fatalf("replaced invite = %+v, %v; want %+v", got, err, replaced)
	}
	if _, err := s.FileProjectInviteByTokenHash(ctx, "hash1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the replaced token still resolves: %v", err)
	}
	inv2 := FileProjectInvite{
		ID: "fpi_2", ProjectID: "fpr_1", EmailNorm: "b@example.test", Role: "reader", TokenSHA256: "hash3",
		InvitedBy: "usr_fp3", CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	if err := s.UpsertFileProjectInvite(ctx, inv2); err != nil {
		t.Fatal(err)
	}
	clash := inv2
	clash.ID, clash.EmailNorm = "fpi_3", "c@example.test"
	if err := s.UpsertFileProjectInvite(ctx, clash); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate token hash = %v, want ErrConflict", err)
	}
	if err := s.UpsertFileProjectInvite(ctx, FileProjectInvite{
		ID: "fpi_9", ProjectID: "fpr_nope", EmailNorm: "z@example.test", Role: "reader",
		TokenSHA256: "hash9", InvitedBy: "usr_fp3", CreatedAt: now, ExpiresAt: now,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("invite to a missing project = %v, want ErrNotFound", err)
	}
	if got, err := s.FileProjectInvites(ctx, "fpr_1"); err != nil || len(got) != 2 || got[0].ID != "fpi_2" || got[1].ID != "fpi_1" {
		t.Fatalf("FileProjectInvites = %+v, %v; want fpi_2 then fpi_1 by creation time", got, err)
	}
	if got, err := s.FileProjectInvites(ctx, "fpr_nope"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("invites of a missing project = %#v, %v; want empty non-nil", got, err)
	}
	if n, err := s.CountFileProjectInvitesBy(ctx, "usr_fp3", now); err != nil || n != 1 {
		t.Fatalf("count by usr_fp3 since now = %d, %v; want 1 (the replaced one is usr_fp2's)", n, err)
	}
	if n, err := s.CountFileProjectInvitesBy(ctx, "usr_fp2", later); err != nil || n != 1 {
		t.Fatalf("count by usr_fp2 since later = %d, %v; want 1", n, err)
	}
	if n, err := s.CountFileProjectInvitesBy(ctx, "usr_fp2", later.Add(time.Second)); err != nil || n != 0 {
		t.Fatalf("count by usr_fp2 after the send = %d, %v; want 0", n, err)
	}
	if err := s.DeleteFileProjectInvite(ctx, "fpi_2"); err != nil {
		t.Fatal(err)
	}

	// Project chats and the cascade on a project delete.
	for _, c := range []Chat{
		{ID: "chat_p1", UserID: "usr_fp3", Title: "one", Blob: []byte("b"), CreatedAt: now, UpdatedAt: now, ProjectID: "fpr_1", Shared: true, CreatorUserID: "usr_fp3"},
		{ID: "chat_p2", UserID: "usr_fp2", Title: "two", Blob: []byte("b"), CreatedAt: now, UpdatedAt: later, ProjectID: "fpr_1", CreatorUserID: "usr_fp2"},
		{ID: "chat_other", UserID: "usr_fp3", Title: "other", Blob: []byte("b"), CreatedAt: now, UpdatedAt: now},
	} {
		if err := chats.CreateChat(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteFileProject(ctx, "fpr_1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FileProjectByID(ctx, "fpr_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted project still readable: %v", err)
	}
	if members, _ := s.FileProjectMembers(ctx, "fpr_1"); len(members) != 0 {
		t.Fatalf("members survived the project delete: %+v", members)
	}
	if invites, _ := s.FileProjectInvites(ctx, "fpr_1"); len(invites) != 0 {
		t.Fatalf("invites survived the project delete: %+v", invites)
	}
	if _, err := s.FileProjectInviteByTokenHash(ctx, "hash2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("invite token survived the project delete: %v", err)
	}
	for _, id := range []string{"chat_p1", "chat_p2"} {
		if _, err := chats.ChatByID(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("project chat %s survived the project delete: %v", id, err)
		}
	}
	if _, err := chats.ChatByID(ctx, "chat_other"); err != nil {
		t.Fatalf("personal chat lost with the project: %v", err)
	}
	if got, _ := s.FileProjectsOfUser(ctx, "usr_fp2"); len(got) != 0 {
		t.Fatalf("projects of usr_fp2 after the delete = %+v (fpr_2 is soft-deleted)", got)
	}
}

func TestFileProjectConformance(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		chats := NewMemoryChatStore(0)
		runFileProjectConformance(t, NewMemoryFileProjectStore(chats), chats)
	})
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		now := time.Now().UTC()
		for _, id := range fileProjectTestUsers {
			if err := s.CreateUser(context.Background(), User{
				ID: id, Email: id + "@example.test", DisplayName: id, Role: "user",
				Status: UserStatusActive, PreferredLanguage: "de", CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
		}
		runFileProjectConformance(t, s, s)

		// An unknown owner user is ErrNotFound, not a raw FK error, and leaves no project behind.
		bad := FileProject{ID: "fpr_bad", Name: "Bad", OwnerUserID: "usr_missing", CreatedAt: now, UpdatedAt: now}
		if err := s.CreateFileProject(context.Background(), bad, FileProjectMember{UserID: "usr_missing", Role: "owner", JoinedAt: now}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown owner user = %v, want ErrNotFound", err)
		}
		if _, err := s.FileProjectByID(context.Background(), "fpr_bad"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("rejected project exists: %v", err)
		}
	})
}

// TestChatProjectColumnsRoundTrip proves project_id, shared and creator_user_id
// survive create and read on the memory store and both SQL dialects (ChatByID,
// ChatMetaByID and the summaries), that UpdateChat leaves them alone, and that
// ChatsOfProject filters and orders.
func TestChatProjectColumnsRoundTrip(t *testing.T) {
	type projectChatStore interface {
		chatStore
		ChatsOfProject(ctx context.Context, projectID string, sharedOnly bool) ([]ChatSummary, error)
		ChatMetaByID(ctx context.Context, id string) (ChatMeta, error)
	}
	run := func(t *testing.T, s projectChatStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		shared := Chat{
			ID: "chat_s", UserID: "usr_fp1", Title: "shared", KeyVersion: 1, Blob: []byte("b1"), CreatedAt: now, UpdatedAt: now.Add(time.Minute),
			ProjectID: "fpr_rt", Shared: true, CreatorUserID: "usr_fp1",
		}
		private := Chat{
			ID: "chat_p", UserID: "usr_fp2", Title: "private", KeyVersion: 1, Blob: []byte("b2"), CreatedAt: now, UpdatedAt: now.Add(2 * time.Minute),
			ProjectID: "fpr_rt", CreatorUserID: "usr_fp2",
		}
		personal := Chat{ID: "chat_n", UserID: "usr_fp1", Title: "personal", Blob: []byte("b3"), CreatedAt: now, UpdatedAt: now.Add(3 * time.Minute)}
		for _, c := range []Chat{shared, private, personal} {
			if err := s.CreateChat(ctx, c); err != nil {
				t.Fatalf("create %s: %v", c.ID, err)
			}
		}
		for _, c := range []Chat{shared, private, personal} {
			row, err := s.ChatByID(ctx, c.ID)
			if err != nil || row.ProjectID != c.ProjectID || row.Shared != c.Shared || row.CreatorUserID != c.CreatorUserID {
				t.Fatalf("ChatByID(%s) = %+v, %v; want project %q shared %v creator %q", c.ID, row, err, c.ProjectID, c.Shared, c.CreatorUserID)
			}
			meta, err := s.ChatMetaByID(ctx, c.ID)
			if err != nil || meta.ID != c.ID || meta.UserID != c.UserID || meta.Title != c.Title ||
				meta.ProjectID != c.ProjectID || meta.Shared != c.Shared || meta.CreatorUserID != c.CreatorUserID ||
				!meta.UpdatedAt.Equal(row.UpdatedAt) || !meta.CreatedAt.Equal(row.CreatedAt) {
				t.Fatalf("ChatMetaByID(%s) = %+v, %v; want the row %+v without its blob", c.ID, meta, err, row)
			}
		}
		if _, err := s.ChatMetaByID(ctx, "chat_never"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("ChatMetaByID(unknown) = %v, want ErrNotFound", err)
		}
		upd := shared
		upd.Title, upd.UpdatedAt = "renamed", now.Add(4*time.Minute)
		upd.ProjectID, upd.Shared, upd.CreatorUserID = "", false, ""
		if err := s.UpdateChat(ctx, upd); err != nil {
			t.Fatal(err)
		}
		if row, _ := s.ChatByID(ctx, "chat_s"); row.Title != "renamed" || row.ProjectID != "fpr_rt" || !row.Shared || row.CreatorUserID != "usr_fp1" {
			t.Fatalf("UpdateChat touched the project columns: %+v", row)
		}

		all, err := s.ChatsOfProject(ctx, "fpr_rt", false)
		if err != nil || len(all) != 2 || all[0].ID != "chat_s" || all[1].ID != "chat_p" {
			t.Fatalf("ChatsOfProject = %+v, %v; want chat_s (updated last) then chat_p", all, err)
		}
		if !all[0].Shared || all[0].CreatorUserID != "usr_fp1" || all[1].Shared || all[1].CreatorUserID != "usr_fp2" ||
			all[0].ProjectID != "fpr_rt" || all[1].ProjectID != "fpr_rt" {
			t.Fatalf("ChatsOfProject summaries = %+v", all)
		}
		only, err := s.ChatsOfProject(ctx, "fpr_rt", true)
		if err != nil || len(only) != 1 || only[0].ID != "chat_s" {
			t.Fatalf("ChatsOfProject(sharedOnly) = %+v, %v", only, err)
		}
		if none, err := s.ChatsOfProject(ctx, "fpr_none", false); err != nil || none == nil || len(none) != 0 {
			t.Fatalf("ChatsOfProject(none) = %#v, %v; want empty non-nil", none, err)
		}
		mine, err := s.ChatsByUser(ctx, "usr_fp1")
		if err != nil || len(mine) != 2 {
			t.Fatalf("ChatsByUser = %+v, %v", mine, err)
		}
		for _, c := range mine {
			if want := map[string]string{"chat_s": "fpr_rt", "chat_n": ""}[c.ID]; c.ProjectID != want {
				t.Fatalf("ChatsByUser summary %s project = %q, want %q", c.ID, c.ProjectID, want)
			}
		}
		if err := s.DeleteChat(ctx, "chat_p"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ChatMetaByID(ctx, "chat_p"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("ChatMetaByID(deleted) = %v, want ErrNotFound", err)
		}
	}
	t.Run("memory", func(t *testing.T) { run(t, NewMemoryChatStore(0)) })
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		now := time.Now().UTC()
		for _, id := range fileProjectTestUsers {
			if err := s.CreateUser(context.Background(), User{
				ID: id, Email: id + "@example.test", DisplayName: id, Role: "user",
				Status: UserStatusActive, PreferredLanguage: "de", CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.CreateFileProject(context.Background(), FileProject{ID: "fpr_rt", Name: "RT", OwnerUserID: "usr_fp1", CreatedAt: now, UpdatedAt: now},
			FileProjectMember{UserID: "usr_fp1", Role: "owner", JoinedAt: now}); err != nil {
			t.Fatal(err)
		}
		run(t, s)
	})
}
