// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"slices"
	"testing"
	"time"
)

func TestSweepMarksOrphansAndPurgesAfterWindow(t *testing.T) {
	e := newAreaEnv(t)
	e.chat("chat_a", "usr_a")
	chatArea, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeChat, "chat_a")
	if err != nil {
		t.Fatal(err)
	}
	meArea, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	g, _ := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerUser, "usr_a", "Docs")
	groupArea, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeGroup, g.ID)
	if err != nil {
		t.Fatal(err)
	}
	var purged []string
	failing := false
	purge := func(_ context.Context, a AreaAccess) error {
		purged = append(purged, a.Area.ID)
		if failing {
			return errors.New("storage server unreachable")
		}
		return nil
	}
	// Nothing is orphaned yet; the purge window is irrelevant for live areas.
	if err := e.svc.SweepFileAreas(e.ctx, e.now, purge); err != nil || len(purged) != 0 {
		t.Fatalf("clean sweep = %v, purged %v", err, purged)
	}
	if err := e.chats.DeleteChat(e.ctx, "chat_a"); err != nil {
		t.Fatal(err)
	}
	if err := e.groups.DeleteChatGroup(e.ctx, g.ID); err != nil {
		t.Fatal(err)
	}
	detected := e.now.Add(time.Hour)
	if err := e.svc.SweepFileAreas(e.ctx, detected, purge); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{chatArea.ID, groupArea.ID} {
		if a, _ := e.areas.FileAreaByID(e.ctx, id); a.DeletedAt == nil || !a.DeletedAt.Equal(detected) {
			t.Fatalf("area %s after detection = %+v", id, a)
		}
	}
	if a, _ := e.areas.FileAreaByID(e.ctx, meArea.ID); a.DeletedAt != nil {
		t.Fatal("a live area was soft-deleted")
	}
	// Day 6: kept. Day 7: purged, row gone, document pushed.
	if err := e.svc.SweepFileAreas(e.ctx, detected.Add(6*24*time.Hour), purge); err != nil || len(purged) != 0 {
		t.Fatalf("day 6 = %v, purged %v", err, purged)
	}
	// AreaAccess needs a listening server for the purge client; give the status one.
	setStorageListening(t, e, "srv_files")
	failing = true
	if err := e.svc.SweepFileAreas(e.ctx, detected.Add(7*24*time.Hour), purge); err == nil {
		t.Fatal("a failing purge reported no error")
	}
	if len(purged) != 2 {
		t.Fatalf("purge attempts = %v, want both areas", purged)
	}
	if _, err := e.areas.FileAreaByID(e.ctx, chatArea.ID); err != nil {
		t.Fatalf("row dropped although the purge failed: %v", err)
	}
	failing, purged, e.changed = false, nil, nil
	if err := e.svc.SweepFileAreas(e.ctx, detected.Add(7*24*time.Hour+time.Hour), purge); err != nil {
		t.Fatal(err)
	}
	slices.Sort(purged)
	want := []string{chatArea.ID, groupArea.ID}
	slices.Sort(want)
	if !slices.Equal(purged, want) {
		t.Fatalf("purged = %v, want %v", purged, want)
	}
	if all, _ := e.areas.AllFileAreas(e.ctx); len(all) != 1 || all[0].ID != meArea.ID {
		t.Fatalf("areas after purge = %+v", all)
	}
	if len(e.changed) != 2 {
		t.Fatalf("document pushes = %v", e.changed)
	}
}

func TestSweepSoftDeletesAreasOfDeletedUsers(t *testing.T) {
	e := newAreaEnv(t)
	area, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.areas.SoftDeleteFileArea(e.ctx, area.ID, e.now); err != nil {
		t.Fatal(err)
	}
	// An area whose user vanished: re-create the row owned by an unknown user.
	other := area
	other.ID, other.OwnerID = "far_00000000000000000000000000000001", "usr_gone"
	sec, _ := e.areas.FileAreaSecrets(e.ctx, area.ID)
	sec[0].AreaID = other.ID
	if err := e.areas.CreateFileArea(e.ctx, other, sec[0]); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SweepFileAreas(e.ctx, e.now, nil); err != nil {
		t.Fatal(err)
	}
	if a, _ := e.areas.FileAreaByID(e.ctx, other.ID); a.DeletedAt == nil {
		t.Fatal("area of a deleted user was not soft-deleted")
	}
}

// setStorageListening gives serverID a plaintext loopback listener on 7443, the
// dial target AreaAccess resolves.
func setStorageListening(t *testing.T, e *areaEnv, serverID string) {
	t.Helper()
	raw, _ := json.Marshal(StorageCaps{BinariesDir: true, ListenPort: 7443, Listening: true})
	s := string(raw)
	if err := e.routes.UpsertTransferCapabilities(e.ctx, serverID, &s, nil, nil, nil, e.now); err != nil {
		t.Fatal(err)
	}
	srv, err := e.routes.AIServerByID(e.ctx, serverID)
	if err != nil {
		t.Fatal(err)
	}
	srv.LANAddress, srv.LANSource = "127.0.0.1", routing.LANSourceManual
	if err := e.routes.UpdateAIServer(e.ctx, srv); err != nil {
		t.Fatal(err)
	}
}

func TestAreaAccessResolvesKeysAndTarget(t *testing.T) {
	e := newAreaEnv(t)
	area, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	setStorageListening(t, e, "srv_files")
	acc, err := e.svc.AreaAccess(e.ctx, area.ID)
	if err != nil {
		t.Fatal(err)
	}
	if acc.Area.ID != area.ID || acc.Keys == nil || acc.Keys.AreaID != area.ID || acc.Target.BaseURL != "http://127.0.0.1:7443" || len(acc.Target.Secret) != 64 {
		t.Fatalf("access = %+v", acc)
	}
	if _, err := e.svc.AreaAccess(e.ctx, "far_missing"); !errors.Is(err, ErrFilesNotFound) {
		t.Fatalf("missing area = %v", err)
	}
	// Without a routing store there is nothing to dial: an error, not a panic.
	e.svc.routes = nil
	if _, err := e.svc.AreaAccess(e.ctx, area.ID); !errors.Is(err, ErrStorageAgentUnreachable) {
		t.Fatalf("AreaAccess without routes = %v, want ErrStorageAgentUnreachable", err)
	}
}

func TestLiveFileAreasAndMarkCompacted(t *testing.T) {
	e := newAreaEnv(t)
	e.chat("chat_a", "usr_a")
	live, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	gone, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeChat, "chat_a")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.areas.SoftDeleteFileArea(e.ctx, gone.ID, e.now); err != nil {
		t.Fatal(err)
	}
	areas, err := e.svc.LiveFileAreas(e.ctx)
	if err != nil || len(areas) != 1 || areas[0].ID != live.ID {
		t.Fatalf("LiveFileAreas = %+v, %v; want only the live area", areas, err)
	}
	at := e.now.Add(time.Hour)
	if err := e.svc.MarkFileAreaCompacted(e.ctx, live.ID, at); err != nil {
		t.Fatal(err)
	}
	if a, _ := e.areas.FileAreaByID(e.ctx, live.ID); a.LastCompactedAt == nil || !a.LastCompactedAt.Equal(at) {
		t.Fatalf("last_compacted_at = %v, want %v", a.LastCompactedAt, at)
	}
}

// A restart without the capture key falls back to a volatile, empty chat store
// while the area rows stay on SQL. The sweep must not read that as "every chat
// is gone": without the key, or on a volatile store, it marks nothing.
func TestSweepWithoutKeyOrOnVolatileStoreMarksNothing(t *testing.T) {
	for _, tc := range []struct {
		name  string
		strip func(e *areaEnv)
	}{
		{"no cipher", func(e *areaEnv) { e.svc.cipher = nil }},
		{"volatile store", func(e *areaEnv) { e.svc.settingsVolatile = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newAreaEnv(t)
			e.chat("chat_a", "usr_a")
			area, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeChat, "chat_a")
			if err != nil {
				t.Fatal(err)
			}
			tc.strip(e)
			e.svc.chats = store.NewMemoryChatStore(1 << 20)
			purged := 0
			purge := func(context.Context, AreaAccess) error { purged++; return nil }
			if err := e.svc.SweepFileAreas(e.ctx, e.now.Add(8*24*time.Hour), purge); err != nil {
				t.Fatal(err)
			}
			if a, _ := e.areas.FileAreaByID(e.ctx, area.ID); a.DeletedAt != nil {
				t.Fatal("the sweep soft-deleted a chat area it could not see")
			}
			if purged != 0 {
				t.Fatalf("purges = %d, want 0", purged)
			}
		})
	}
}
