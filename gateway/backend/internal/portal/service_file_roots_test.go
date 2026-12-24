// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"slices"
	"testing"
)

// TestAreaAccessForRefusesOtherUsersAndDeleted pins the caller-checked
// resolver: a user reaches only their own live areas, with the same answer
// for another user's area, a soft-deleted one and an unknown id; only the
// system caller (compaction, sweep, purge) resolves every area.
func TestAreaAccessForRefusesOtherUsersAndDeleted(t *testing.T) {
	e := newAreaEnv(t)
	own, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	other, err := e.svc.EnsureUserArea(e.ctx, "usr_b", AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	e.chat("chat_a", "usr_a")
	deleted, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeChat, "chat_a")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.areas.SoftDeleteFileArea(e.ctx, deleted.ID, e.now); err != nil {
		t.Fatal(err)
	}
	setStorageListening(t, e, "srv_files")

	userA := AreaCaller{UserID: "usr_a"}
	acc, writable, err := e.svc.AreaAccessFor(e.ctx, userA, own.ID)
	if err != nil || !writable || acc.Area.ID != own.ID || acc.Keys == nil || acc.Target.Secret == "" {
		t.Fatalf("own area = %+v, writable %v, %v", acc.Area, writable, err)
	}
	refused := map[string]struct {
		caller AreaCaller
		id     string
	}{
		"another user's area":  {userA, other.ID},
		"own soft-deleted":     {userA, deleted.ID},
		"unknown id":           {userA, "far_00000000000000000000000000000000"},
		"no user, not system":  {AreaCaller{}, own.ID},
		"the owner of another": {AreaCaller{UserID: "usr_b"}, own.ID},
	}
	for name, c := range refused {
		acc, writable, err := e.svc.AreaAccessFor(e.ctx, c.caller, c.id)
		if !errors.Is(err, ErrFilesNotFound) || writable || acc.Keys != nil {
			t.Errorf("%s = writable %v, keys %v, %v; want ErrFilesNotFound", name, writable, acc.Keys != nil, err)
		}
	}

	system := AreaCaller{System: true}
	for _, id := range []string{own.ID, other.ID, deleted.ID} {
		acc, writable, err := e.svc.AreaAccessFor(e.ctx, system, id)
		if err != nil || !writable || acc.Area.ID != id || acc.Keys == nil {
			t.Fatalf("system on %s = %+v, writable %v, %v", id, acc.Area, writable, err)
		}
	}
	if _, _, err := e.svc.AreaAccessFor(e.ctx, system, "far_00000000000000000000000000000000"); !errors.Is(err, ErrFilesNotFound) {
		t.Fatalf("system on an unknown id = %v", err)
	}
}

// TestFileRootsWithoutChatListsMeAndEveryGroup pins the roots of an external
// /mcp client: no chat, so no /chat, but /me and every group of the user (also
// one that holds no chat); with a chat they are the chat's roots.
func TestFileRootsWithoutChatListsMeAndEveryGroup(t *testing.T) {
	e := newAreaEnv(t)
	e.chat("chat_a", "usr_a")
	g1, _ := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerUser, "usr_a", "Docs")
	g2, _ := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerUser, "usr_a", "Elsewhere")
	if err := e.svc.SetChatGroupChats(e.ctx, "usr_a", g1.ID, []string{"chat_a"}); err != nil {
		t.Fatal(err)
	}
	me, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	roots, err := e.svc.FileRoots(e.ctx, "usr_a", "")
	if err != nil {
		t.Fatal(err)
	}
	want := []AreaRoot{
		{Path: "/me", Scope: AreaScopeAll, AreaID: me.ID, Writable: true},
		{Path: "/me/groups/Docs", Scope: AreaScopeGroup, ScopeRef: g1.ID, Writable: true},
		{Path: "/me/groups/Elsewhere", Scope: AreaScopeGroup, ScopeRef: g2.ID, Writable: true},
	}
	if !slices.Equal(roots, want) {
		t.Fatalf("roots = %+v\nwant   %+v", roots, want)
	}
	inChat, err := e.svc.FileRoots(e.ctx, "usr_a", "chat_a")
	if err != nil || len(inChat) != 3 || inChat[2].Path != "/chat" {
		t.Fatalf("chat roots = %+v, %v; want /me, /me/groups/Docs, /chat", inChat, err)
	}
}
