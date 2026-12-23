// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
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
