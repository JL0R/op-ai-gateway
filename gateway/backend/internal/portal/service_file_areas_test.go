// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"slices"
	"strings"
	"testing"
	"time"
)

type areaEnv struct {
	*groupTestEnv
	areas  *store.MemoryFileAreaStore
	chats  *store.MemoryChatStore
	groups *store.MemoryChatGroupStore
	// projects is the file-project store the service is built with.
	projects *store.MemoryFileProjectStore
	changed  []string
	now      time.Time
}

// newAreaEnv builds a service with every dependency the areas need: the files
// module on, a cipher on a non-volatile store, one eligible default server.
func newAreaEnv(t *testing.T) *areaEnv {
	t.Helper()
	e := &areaEnv{groupTestEnv: newGroupTestEnv(t)}
	e.now = e.groupTestEnv.now
	e.areas = store.NewMemoryFileAreaStore()
	e.chats = store.NewMemoryChatStore(1 << 20)
	e.groups = store.NewMemoryChatGroupStore(e.chats)
	e.projects = store.NewMemoryFileProjectStore(e.chats)
	e.svc = NewService(ServiceDeps{
		Users: e.dir, Groups: e.dir, Routes: e.routes, SystemSettings: NewMemorySystemSettings(),
		Chats: e.chats, FileAreas: e.areas, ChatGroups: e.groups, FileProjects: e.projects, Cipher: newTestCipher(t),
		Clock: func() time.Time { return e.now },
	})
	e.svc.SetTransferDocumentChangedHook(func(id string) { e.changed = append(e.changed, id) })
	enableStorageModules(t, e.svc)
	setFilesSetting(t, e.svc, filesEnabledKey, "true")
	filesServer(t, e.groupTestEnv, "srv_files", []string{routing.ServerRoleStorage}, true)
	e.svc.agentFeatures = fakeAgentFeatures{"srv_files": {AgentFeatureStorageRole, AgentFeatureAreaStore}}
	setFilesSetting(t, e.svc, filesDefaultStorageServerKey, "srv_files")
	e.createUser("usr_a", "user")
	e.createUser("usr_b", "user")
	e.createUser("usr_c", "user")
	return e
}

func (e *areaEnv) chat(id, owner string) {
	e.t.Helper()
	if err := e.chats.CreateChat(e.ctx, store.Chat{ID: id, UserID: owner, Title: "secret title " + id, CreatedAt: e.now, UpdatedAt: e.now}); err != nil {
		e.t.Fatal(err)
	}
}

func TestEnsureUserAreaIsIdempotentAndSealed(t *testing.T) {
	e := newAreaEnv(t)
	a1, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	a2, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil || a2.ID != a1.ID {
		t.Fatalf("second ensure = %+v, %v; want the same area", a2, err)
	}
	if all, _ := e.areas.AllFileAreas(e.ctx); len(all) != 1 {
		t.Fatalf("%d areas, want 1", len(all))
	}
	if !strings.HasPrefix(a1.ID, "far_") || len(a1.ID) != 36 || a1.StorageServerID != "srv_files" || a1.QuotaBytes != DefaultFilesUserAreaQuotaBytes || a1.KeyVersion != capture.KeyVersion {
		t.Fatalf("area = %+v", a1)
	}
	if !strings.HasPrefix(a1.DEKSealed, "enc:") {
		t.Fatalf("dek_sealed = %q, want enc: prefix", a1.DEKSealed)
	}
	secs, _ := e.areas.FileAreaSecrets(e.ctx, a1.ID)
	if len(secs) != 1 || !strings.HasPrefix(secs[0].SecretSealed, "enc:") || secs[0].Access != AreaAccessAdmin || secs[0].Principal != AreaPrincipalGateway {
		t.Fatalf("secrets = %+v", secs)
	}
	plain, err := capture.OpenSecret(e.svc.cipher, secs[0].SecretSealed)
	if err != nil || len(plain) != 64 {
		t.Fatalf("secret = %q, %v", plain, err)
	}
	sum := sha256.Sum256([]byte(plain))
	if secs[0].SecretSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatal("secret_sha256 is not sha256(secret)")
	}
	if !slices.Equal(e.changed, []string{"srv_files"}) {
		t.Fatalf("document hook calls = %v, want one push for srv_files", e.changed)
	}
	grants, err := e.svc.areaGrants(e.ctx, "srv_files")
	if err != nil || len(grants) != 1 || grants[0].AreaID != a1.ID || len(grants[0].Keys) != 1 ||
		grants[0].Keys[0].SecretSHA256 != secs[0].SecretSHA256 || grants[0].Keys[0].Access != "admin" {
		t.Fatalf("grants = %+v, %v", grants, err)
	}
	if _, err := e.svc.AreaAccess(e.ctx, a1.ID); !errors.Is(err, ErrStorageAgentUnreachable) {
		t.Fatalf("AreaAccess on a server that does not listen = %v, want ErrStorageAgentUnreachable", err)
	}
}

func TestEnsureRefusesWithoutKeyOrServer(t *testing.T) {
	e := newAreaEnv(t)
	ensure := func() error { _, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, ""); return err }

	cipher := e.svc.cipher
	e.svc.cipher = nil
	if err := ensure(); !errors.Is(err, ErrFilesKeyRequired) {
		t.Fatalf("no cipher = %v, want ErrFilesKeyRequired", err)
	}
	e.svc.cipher, e.svc.settingsVolatile = cipher, true
	if err := ensure(); !errors.Is(err, ErrFilesKeyRequired) {
		t.Fatalf("volatile store = %v, want ErrFilesKeyRequired", err)
	}
	e.svc.settingsVolatile = false

	// Every way the default server can stop being eligible after it was chosen.
	e.svc.agentFeatures = fakeAgentFeatures{"srv_files": {AgentFeatureStorageRole}}
	if err := ensure(); !errors.Is(err, ErrFilesNoStorageServer) {
		t.Fatalf("server without area_store = %v, want ErrFilesNoStorageServer", err)
	}
	e.svc.agentFeatures = fakeAgentFeatures{"srv_files": {AgentFeatureAreaStore}}
	off := false
	srv, _ := e.routes.AIServerByID(e.ctx, "srv_files")
	srv.FilesAllowed = off
	if err := e.routes.UpdateAIServer(e.ctx, srv); err != nil {
		t.Fatal(err)
	}
	if err := ensure(); !errors.Is(err, ErrFilesNoStorageServer) {
		t.Fatalf("opted-out server = %v, want ErrFilesNoStorageServer", err)
	}
	srv.FilesAllowed = true
	if err := e.routes.UpdateAIServer(e.ctx, srv); err != nil {
		t.Fatal(err)
	}
	if err := e.routes.UpdateServerRoles(e.ctx, "srv_files", []string{routing.ServerRoleAI}); err != nil {
		t.Fatal(err)
	}
	if err := ensure(); !errors.Is(err, ErrFilesNoStorageServer) {
		t.Fatalf("server without the storage role = %v, want ErrFilesNoStorageServer", err)
	}
	setFilesSetting(t, e.svc, filesDefaultStorageServerKey, "srv_gone")
	if err := ensure(); !errors.Is(err, ErrFilesNoStorageServer) {
		t.Fatalf("deleted server = %v, want ErrFilesNoStorageServer", err)
	}
	setFilesSetting(t, e.svc, filesDefaultStorageServerKey, "")
	if err := ensure(); !errors.Is(err, ErrFilesNoStorageServer) {
		t.Fatalf("no default = %v, want ErrFilesNoStorageServer", err)
	}
	setFilesSetting(t, e.svc, filesEnabledKey, "false")
	if err := ensure(); !errors.Is(err, ErrFilesModuleDisabled) {
		t.Fatalf("module off = %v, want ErrFilesModuleDisabled", err)
	}
	if all, _ := e.areas.AllFileAreas(e.ctx); len(all) != 0 {
		t.Fatalf("refusals created %d areas", len(all))
	}
}

func TestEnsureRefusesForeignChatOrGroup(t *testing.T) {
	e := newAreaEnv(t)
	e.chat("chat_b", "usr_b")
	gb, err := e.svc.CreateChatGroup(e.ctx, "usr_b", AreaOwnerUser, "usr_b", "B group")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ scope, ref string }{
		{AreaScopeChat, "chat_b"},
		{AreaScopeChat, "chat_missing"},
		{AreaScopeGroup, gb.ID},
		{AreaScopeGroup, "cgr_missing"},
		{AreaScopeAll, "x"},
		{"bogus", ""},
	} {
		if _, err := e.svc.EnsureUserArea(e.ctx, "usr_a", c.scope, c.ref); !errors.Is(err, ErrFilesNotFound) {
			t.Errorf("ensure(%s,%s) = %v, want ErrFilesNotFound", c.scope, c.ref, err)
		}
	}
	e.chat("chat_a", "usr_a")
	if _, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeChat, "chat_a"); err != nil {
		t.Fatalf("own chat: %v", err)
	}
}

func TestChatAreaRootsListsGroupsOfChat(t *testing.T) {
	e := newAreaEnv(t)
	e.chat("chat_a", "usr_a")
	e.chat("chat_other", "usr_a")
	g1, _ := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerUser, "usr_a", "A/B")
	g2, _ := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerUser, "usr_a", "Docs")
	g3, _ := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerUser, "usr_a", "Elsewhere")
	for _, g := range []ChatGroupDTO{g1, g2} {
		if err := e.svc.SetChatGroupChats(e.ctx, "usr_a", g.ID, []string{"chat_a"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.svc.SetChatGroupChats(e.ctx, "usr_a", g3.ID, []string{"chat_other"}); err != nil {
		t.Fatal(err)
	}
	me, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	roots, err := e.svc.ChatAreaRoots(e.ctx, "usr_a", "chat_a")
	if err != nil {
		t.Fatal(err)
	}
	want := []AreaRoot{
		{Path: "/me", Scope: AreaScopeAll, AreaID: me.ID, Writable: true},
		{Path: "/me/groups/A_B", Scope: AreaScopeGroup, ScopeRef: g1.ID, Writable: true},
		{Path: "/me/groups/Docs", Scope: AreaScopeGroup, ScopeRef: g2.ID, Writable: true},
		{Path: "/chat", Scope: AreaScopeChat, ScopeRef: "chat_a", Writable: true},
	}
	if !slices.Equal(roots, want) {
		t.Fatalf("roots = %+v\nwant   %+v", roots, want)
	}
	if _, err := e.svc.ChatAreaRoots(e.ctx, "usr_b", "chat_a"); !errors.Is(err, ErrFilesNotFound) {
		t.Fatalf("foreign chat = %v, want ErrFilesNotFound", err)
	}
	if got := safeGroupPathName("..\x00a/b"); got != ".._a_b" {
		t.Fatalf("safeGroupPathName = %q", got)
	}
	if got := safeGroupPathName(".."); got != "__" {
		t.Fatalf("safeGroupPathName(..) = %q", got)
	}
}

// Group roots come from all of the user's groups, so a group's root is the same
// in every chat and in ListMyAreas. "A/B" and "A_B" both map to the segment
// "A_B": the group whose name is already safe keeps it, the other gets " (2)".
func TestGroupRootsAreStableAcrossChatsAndAreaList(t *testing.T) {
	e := newAreaEnv(t)
	e.chat("chat_slash", "usr_a")
	e.chat("chat_under", "usr_a")
	e.chat("chat_both", "usr_a")
	slash, err := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerUser, "usr_a", "A/B")
	if err != nil {
		t.Fatal(err)
	}
	under, err := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerUser, "usr_a", "A_B")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SetChatGroupChats(e.ctx, "usr_a", slash.ID, []string{"chat_slash", "chat_both"}); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SetChatGroupChats(e.ctx, "usr_a", under.ID, []string{"chat_under", "chat_both"}); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{slash.ID: "/me/groups/A_B (2)", under.ID: "/me/groups/A_B"}
	for _, chat := range []string{"chat_slash", "chat_under", "chat_both"} {
		roots, err := e.svc.ChatAreaRoots(e.ctx, "usr_a", chat)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range roots {
			if r.Scope == AreaScopeGroup && r.Path != want[r.ScopeRef] {
				t.Fatalf("%s: root of %s = %q, want %q", chat, r.ScopeRef, r.Path, want[r.ScopeRef])
			}
		}
	}
	for _, g := range []ChatGroupDTO{slash, under} {
		if _, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeGroup, g.ID); err != nil {
			t.Fatal(err)
		}
	}
	mine, err := e.svc.ListMyAreas(e.ctx, "usr_a")
	if err != nil || len(mine) != 2 {
		t.Fatalf("ListMyAreas = %+v, %v", mine, err)
	}
	for _, a := range mine {
		if a.Root != want[a.ScopeRef] {
			t.Fatalf("ListMyAreas root of %s = %q, want %q", a.ScopeRef, a.Root, want[a.ScopeRef])
		}
	}
}

func TestChatGroupsCRUDAndDeleteSoftDeletesArea(t *testing.T) {
	e := newAreaEnv(t)
	g, err := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerUser, "usr_a", "  Docs  ")
	if err != nil || g.Name != "Docs" {
		t.Fatalf("create = %+v, %v", g, err)
	}
	if !strings.HasPrefix(g.ID, "cgr_") || len(g.ID) != 36 {
		t.Fatalf("id = %q", g.ID)
	}
	if _, err := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerUser, "usr_a", "Docs"); !errors.Is(err, ErrChatGroupNameTaken) {
		t.Fatalf("duplicate = %v", err)
	}
	for _, bad := range []string{"", "   ", strings.Repeat("x", 81), "a\nb"} {
		if _, err := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerUser, "usr_a", bad); !errors.Is(err, ErrChatGroupNameInvalid) {
			t.Errorf("name %q = %v, want invalid", bad, err)
		}
	}
	if _, err := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerUser, "usr_a", strings.Repeat("ä", 80)); err != nil {
		t.Fatalf("80 runes refused: %v", err)
	}
	if _, err := e.svc.RenameChatGroup(e.ctx, "usr_b", g.ID, "Mine"); !errors.Is(err, ErrChatGroupNotFound) {
		t.Fatalf("foreign rename = %v", err)
	}
	if got, err := e.svc.RenameChatGroup(e.ctx, "usr_a", g.ID, "Papers"); err != nil || got.Name != "Papers" {
		t.Fatalf("rename = %+v, %v", got, err)
	}
	e.chat("chat_b", "usr_b")
	if err := e.svc.SetChatGroupChats(e.ctx, "usr_a", g.ID, []string{"chat_b"}); !errors.Is(err, ErrChatGroupChatNotFound) {
		t.Fatalf("foreign chat = %v", err)
	}
	e.chat("chat_a", "usr_a")
	if err := e.svc.SetChatGroupChats(e.ctx, "usr_a", g.ID, []string{"chat_a", "chat_a"}); err != nil {
		t.Fatal(err)
	}
	list, err := e.svc.ListChatGroups(e.ctx, "usr_a")
	if err != nil || len(list) != 2 || list[0].Name != "Papers" || !slices.Equal(list[0].ChatIDs, []string{"chat_a"}) {
		t.Fatalf("list = %+v, %v", list, err)
	}
	area, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeGroup, g.ID)
	if err != nil {
		t.Fatal(err)
	}
	mine, err := e.svc.ListMyAreas(e.ctx, "usr_a")
	if err != nil || len(mine) != 1 || mine[0].Root != "/me/groups/Papers" || mine[0].ID != area.ID {
		t.Fatalf("ListMyAreas = %+v, %v", mine, err)
	}
	if err := e.svc.DeleteChatGroup(e.ctx, "usr_b", g.ID); !errors.Is(err, ErrChatGroupNotFound) {
		t.Fatalf("foreign delete = %v", err)
	}
	if err := e.svc.DeleteChatGroup(e.ctx, "usr_a", g.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := e.areas.FileAreaByID(e.ctx, area.ID)
	if got.DeletedAt == nil {
		t.Fatal("group area was not soft-deleted")
	}
	if mine, _ := e.svc.ListMyAreas(e.ctx, "usr_a"); len(mine) != 0 {
		t.Fatalf("ListMyAreas after delete = %+v", mine)
	}
}

func TestAdminAreaListShowsNoTitles(t *testing.T) {
	e := newAreaEnv(t)
	e.chat("chat_a", "usr_a")
	g, _ := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerUser, "usr_a", "Top secret group")
	for _, c := range [][2]string{{AreaScopeAll, ""}, {AreaScopeGroup, g.ID}, {AreaScopeChat, "chat_a"}} {
		if _, err := e.svc.EnsureUserArea(e.ctx, "usr_a", c[0], c[1]); err != nil {
			t.Fatal(err)
		}
	}
	admin, plain := token("usr_s", "admin"), token("usr_a")
	if _, err := e.svc.ListFileAreasAdmin(e.ctx, plain); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("non-admin list = %v", err)
	}
	list, err := e.svc.ListFileAreasAdmin(e.ctx, admin)
	if err != nil || len(list) != 3 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	raw, _ := json.Marshal(list)
	for _, leak := range []string{"Top secret group", "secret title", "chat_a", g.ID} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("admin list leaks %q: %s", leak, raw)
		}
	}
	if list[0].OwnerName != "usr_a" || list[0].StorageServerName != "srv_files" {
		t.Fatalf("names = %+v", list[0])
	}
	if err := e.svc.SetFileAreaQuota(e.ctx, plain, list[0].ID, 5); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("non-admin quota = %v", err)
	}
	if err := e.svc.SetFileAreaQuota(e.ctx, admin, list[0].ID, -1); !errors.Is(err, ErrFilesQuotaInvalid) {
		t.Fatalf("negative quota = %v", err)
	}
	if err := e.svc.SetFileAreaQuota(e.ctx, admin, "far_nope", 1); !errors.Is(err, ErrFilesNotFound) {
		t.Fatalf("missing area = %v", err)
	}
	e.changed = nil
	if err := e.svc.SetFileAreaQuota(e.ctx, admin, list[0].ID, 77); err != nil {
		t.Fatal(err)
	}
	got, _ := e.areas.FileAreaByID(e.ctx, list[0].ID)
	if got.QuotaBytes != 77 || !slices.Equal(e.changed, []string{"srv_files"}) {
		t.Fatalf("quota = %d, pushes = %v", got.QuotaBytes, e.changed)
	}
}

// Every chat-group method shares EnsureUserArea's readiness gate, so the HTTP layer
// and the service agree: no cipher or a volatile store is files.key_required and a
// module that is off is files.module_disabled, before any group is touched.
func TestChatGroupMethodsNeedFilesReadiness(t *testing.T) {
	e := newAreaEnv(t)
	g, err := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerUser, "usr_a", "Docs")
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]func() error{
		"create": func() error {
			_, err := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerUser, "usr_a", "Other")
			return err
		},
		"rename": func() error { _, err := e.svc.RenameChatGroup(e.ctx, "usr_a", g.ID, "Renamed"); return err },
		"delete": func() error { return e.svc.DeleteChatGroup(e.ctx, "usr_a", g.ID) },
		"list":   func() error { _, err := e.svc.ListChatGroups(e.ctx, "usr_a"); return err },
		"chats":  func() error { return e.svc.SetChatGroupChats(e.ctx, "usr_a", g.ID, nil) },
	}
	cipher := e.svc.cipher
	e.svc.cipher = nil
	for name, call := range calls {
		if err := call(); !errors.Is(err, ErrFilesKeyRequired) {
			t.Errorf("%s without a cipher = %v, want ErrFilesKeyRequired", name, err)
		}
	}
	e.svc.cipher, e.svc.settingsVolatile = cipher, true
	for name, call := range calls {
		if err := call(); !errors.Is(err, ErrFilesKeyRequired) {
			t.Errorf("%s on a volatile store = %v, want ErrFilesKeyRequired", name, err)
		}
	}
	e.svc.settingsVolatile = false
	setFilesSetting(t, e.svc, filesEnabledKey, "false")
	for name, call := range calls {
		if err := call(); !errors.Is(err, ErrFilesModuleDisabled) {
			t.Errorf("%s with the module off = %v, want ErrFilesModuleDisabled", name, err)
		}
	}
	setFilesSetting(t, e.svc, filesEnabledKey, "true")
	if list, err := e.svc.ListChatGroups(e.ctx, "usr_a"); err != nil || len(list) != 1 || list[0].Name != "Docs" {
		t.Fatalf("refused calls changed the groups: %+v, %v", list, err)
	}
}

// An exclusive area's grant tells the storage server to fence its appends; a
// shared area's grant carries no exclusive field at all (unchanged wire).
func TestExclusiveAreaGrantIsExclusive(t *testing.T) {
	e := newAreaEnv(t)
	shared, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	excl := shared
	excl.ID = "far_" + strings.Repeat("e", 32)
	excl.OwnerKind, excl.OwnerID, excl.Scope, excl.Mode = "session", "ses_1", "state", AreaModeExclusive
	sec := store.FileAreaSecret{
		AreaID: excl.ID, Principal: AreaPrincipalGateway, Access: AreaAccessAdmin,
		SecretSealed: "enc:x", SecretSHA256: strings.Repeat("ab", 32), CreatedAt: e.now,
	}
	if err := e.areas.CreateFileArea(e.ctx, excl, sec); err != nil {
		t.Fatal(err)
	}
	grants, err := e.svc.areaGrants(e.ctx, "srv_files")
	if err != nil || len(grants) != 2 {
		t.Fatalf("grants = %+v, %v", grants, err)
	}
	for _, g := range grants {
		raw, _ := json.Marshal(g)
		switch g.AreaID {
		case excl.ID:
			if !g.Exclusive || !strings.Contains(string(raw), `"exclusive":true`) {
				t.Fatalf("exclusive grant %s", raw)
			}
		case shared.ID:
			if g.Exclusive || strings.Contains(string(raw), "exclusive") {
				t.Fatalf("shared grant %s", raw)
			}
		}
	}
}

func TestPatchFileArea(t *testing.T) {
	e := newAreaEnv(t)
	a, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	admin, plain := token("usr_s", "admin"), token("usr_a")
	n := func(v int64) *int64 { return &v }
	set := func(v *int64) RetentionBandPatch { return RetentionBandPatch{Set: true, Seconds: v} }
	if err := e.svc.PatchFileArea(e.ctx, plain, a.ID, FileAreaPatch{AllSeconds: set(n(60))}); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("non-admin = %v", err)
	}
	for name, p := range map[string]FileAreaPatch{
		"negative":              {AllSeconds: set(n(-1))},
		"hourly below all":      {AllSeconds: set(n(7200)), HourlySeconds: set(n(3600))},
		"daily below hourly":    {HourlySeconds: set(n(7200)), DailySeconds: set(n(3600))},
		"all past the default":  {AllSeconds: set(n(DefaultAreaRetentionHourlySeconds + 1))},
		"daily under default h": {DailySeconds: set(n(DefaultAreaRetentionHourlySeconds - 1))},
		"beyond 100 years":      {DailySeconds: set(n(maxAreaRetentionSeconds + 1))},
		"with a valid quota":    {QuotaBytes: n(9), DailySeconds: set(n(60))},
	} {
		if err := e.svc.PatchFileArea(e.ctx, admin, a.ID, p); !errors.Is(err, ErrFilesRetentionInvalid) {
			t.Errorf("%s = %v, want ErrFilesRetentionInvalid", name, err)
		}
	}
	for name, p := range map[string]FileAreaPatch{
		"nothing":        {},
		"negative quota": {QuotaBytes: n(-1), AllSeconds: set(n(60))},
	} {
		if err := e.svc.PatchFileArea(e.ctx, admin, a.ID, p); !errors.Is(err, ErrFilesQuotaInvalid) {
			t.Errorf("%s = %v, want ErrFilesQuotaInvalid", name, err)
		}
	}
	if got, _ := e.areas.FileAreaByID(e.ctx, a.ID); got.QuotaBytes != a.QuotaBytes || FileAreaRetentionOf(got) != (FileAreaRetention{}) {
		t.Fatalf("a refused patch changed the area: %+v", got)
	}
	if err := e.svc.PatchFileArea(e.ctx, admin, "far_nope", FileAreaPatch{AllSeconds: set(nil)}); !errors.Is(err, ErrFilesNotFound) {
		t.Fatalf("missing area = %v", err)
	}
	// Zero bands are fine (keep nothing but the head and named marks).
	if err := e.svc.PatchFileArea(e.ctx, admin, a.ID, FileAreaPatch{AllSeconds: set(n(0)), HourlySeconds: set(n(0)), DailySeconds: set(n(0))}); err != nil {
		t.Fatal(err)
	}
	// Bands merge into the stored ones: hourly back to its default, daily
	// set, all set; then one band alone keeps the others.
	if err := e.svc.PatchFileArea(e.ctx, admin, a.ID, FileAreaPatch{
		AllSeconds: set(n(60)), HourlySeconds: set(nil), DailySeconds: set(n(90 * 24 * 3600)),
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.PatchFileArea(e.ctx, admin, a.ID, FileAreaPatch{AllSeconds: set(n(3600))}); err != nil {
		t.Fatal(err)
	}
	got, _ := e.areas.FileAreaByID(e.ctx, a.ID)
	if r := FileAreaRetentionOf(got); r.AllSeconds == nil || *r.AllSeconds != 3600 || r.HourlySeconds != nil || r.DailySeconds == nil || *r.DailySeconds != 90*24*3600 {
		t.Fatalf("stored retention = %+v", r)
	}
	if all, hourly, daily := FileAreaRetentionOf(got).Effective(); all != 3600 || hourly != DefaultAreaRetentionHourlySeconds || daily != 90*24*3600 {
		t.Fatalf("effective = %d %d %d", all, hourly, daily)
	}
	list, _ := e.svc.ListFileAreasAdmin(e.ctx, admin)
	raw, _ := json.Marshal(list[0])
	if !strings.Contains(string(raw), `"retention_all_seconds":3600,"retention_hourly_seconds":null,"retention_daily_seconds":7776000`) {
		t.Fatalf("admin list retention: %s", raw)
	}
}

// racingAreas changes an area's daily retention band right after each of
// the next races reads of it: a concurrent admin patch between a patch's
// read and its write.
type racingAreas struct {
	FileAreaStore
	races int
	daily int64
}

func (r *racingAreas) FileAreaByID(ctx context.Context, id string) (store.FileArea, error) {
	a, err := r.FileAreaStore.FileAreaByID(ctx, id)
	if err == nil && r.races > 0 {
		r.races--
		r.daily += 24 * 3600
		d := r.daily
		_ = r.FileAreaStore.UpdateFileAreaSettings(ctx, id, store.FileAreaSettings{Retention: &store.FileAreaRetentionBands{DailySeconds: &d}})
	}
	return a, err
}

// TestPatchFileAreaConcurrentPatches: a patch overtaken by a concurrent one
// merges again into the new settings (neither change is lost); one
// overtaken twice is files.conflict and stores nothing.
func TestPatchFileAreaConcurrentPatches(t *testing.T) {
	e := newAreaEnv(t)
	a, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	admin := token("usr_s", "admin")
	all := int64(3600)
	racing := &racingAreas{FileAreaStore: e.areas, races: 1, daily: 60 * 24 * 3600}
	e.svc.fileAreas = racing
	if err := e.svc.PatchFileArea(e.ctx, admin, a.ID, FileAreaPatch{AllSeconds: RetentionBandPatch{Set: true, Seconds: &all}}); err != nil {
		t.Fatalf("patch overtaken once: %v", err)
	}
	got, _ := e.areas.FileAreaByID(e.ctx, a.ID)
	if r := FileAreaRetentionOf(got); r.AllSeconds == nil || *r.AllSeconds != 3600 || r.DailySeconds == nil || *r.DailySeconds != 61*24*3600 {
		t.Fatalf("after a patch overtaken once: %+v, want both changes", r)
	}

	racing.races = 2
	quota := int64(42)
	if err := e.svc.PatchFileArea(e.ctx, admin, a.ID, FileAreaPatch{QuotaBytes: &quota}); !errors.Is(err, ErrFilesConflict) {
		t.Fatalf("patch overtaken twice = %v, want ErrFilesConflict", err)
	}
	got, _ = e.areas.FileAreaByID(e.ctx, a.ID)
	if got.QuotaBytes == 42 || got.RetentionDailySeconds == nil || *got.RetentionDailySeconds != 63*24*3600 {
		t.Fatalf("after a patch overtaken twice: quota %d, daily %v; want only the concurrent changes", got.QuotaBytes, got.RetentionDailySeconds)
	}
}
