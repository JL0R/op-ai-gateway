// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"strconv"
	"testing"
	"time"
)

// project creates a project owned by owner and adds the members (user id -> role).
func (e *areaEnv) project(owner, name string, members ...[2]string) string {
	e.t.Helper()
	p, err := e.svc.CreateFileProject(e.ctx, owner, name)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, m := range members {
		if err := e.projects.SetFileProjectMember(e.ctx, store.FileProjectMember{ProjectID: p.ID, UserID: m[0], Role: m[1], JoinedAt: e.now}); err != nil {
			e.t.Fatal(err)
		}
	}
	return p.ID
}

// projectChat creates a chat of a project, created by creator.
func (e *areaEnv) projectChat(id, creator, projectID string, shared bool) {
	e.t.Helper()
	chat := store.Chat{ID: id, UserID: creator, Title: "t " + id, CreatedAt: e.now, UpdatedAt: e.now, ProjectID: projectID, Shared: shared, CreatorUserID: creator}
	if err := e.chats.CreateChat(e.ctx, chat); err != nil {
		e.t.Fatal(err)
	}
}

func TestProjectChatRootsForWriter(t *testing.T) {
	e := newAreaEnv(t)
	pid := e.project("usr_a", "Alpha", [2]string{"usr_b", FileProjectRoleWriter})
	e.projectChat("chat_p", "usr_a", pid, true)
	g, err := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerProject, pid, "Docs")
	if err != nil {
		t.Fatal(err)
	}
	other, err := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerProject, pid, "Other")
	if err != nil {
		t.Fatal(err)
	}
	_ = other
	if err := e.svc.SetChatGroupChats(e.ctx, "usr_b", g.ID, []string{"chat_p"}); err != nil {
		t.Fatal(err)
	}
	for _, caller := range []string{"usr_a", "usr_b"} {
		roots, err := e.svc.FileRoots(e.ctx, caller, "chat_p")
		if err != nil {
			t.Fatal(err)
		}
		want := []AreaRoot{
			{Path: "/me", Scope: AreaScopeAll, Writable: true},
			{Path: "/project/Alpha", Scope: AreaScopeAll, Writable: true, OwnerKind: AreaOwnerProject, OwnerID: pid},
			{Path: "/project/Alpha/chat", Scope: AreaScopeChat, ScopeRef: "chat_p", Writable: true, OwnerKind: AreaOwnerProject, OwnerID: pid},
			{Path: "/project/Alpha/groups/Docs", Scope: AreaScopeGroup, ScopeRef: g.ID, Writable: true, OwnerKind: AreaOwnerProject, OwnerID: pid},
		}
		if !slices.Equal(roots, want) {
			t.Fatalf("roots of %s = %+v\nwant %+v", caller, roots, want)
		}
	}
	// A stranger sees the chat as unknown.
	if _, err := e.svc.FileRoots(e.ctx, "usr_c", "chat_p"); !errors.Is(err, ErrFilesNotFound) {
		t.Fatalf("stranger = %v, want ErrFilesNotFound", err)
	}
	// The same areas are found once they exist, per owner.
	area, err := e.svc.EnsureArea(e.ctx, AreaCaller{UserID: "usr_b"}, AreaOwnerProject, pid, AreaScopeChat, "chat_p")
	if err != nil {
		t.Fatal(err)
	}
	roots, _ := e.svc.FileRoots(e.ctx, "usr_a", "chat_p")
	if roots[2].AreaID != area.ID || roots[0].AreaID != "" {
		t.Fatalf("area ids = %+v", roots)
	}
}

func TestReaderRootsAreReadOnly(t *testing.T) {
	e := newAreaEnv(t)
	pid := e.project("usr_a", "Alpha", [2]string{"usr_c", FileProjectRoleReader})
	e.projectChat("chat_p", "usr_a", pid, true)
	g, _ := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerProject, pid, "Docs")
	if err := e.svc.SetChatGroupChats(e.ctx, "usr_a", g.ID, []string{"chat_p"}); err != nil {
		t.Fatal(err)
	}
	roots, err := e.svc.FileRoots(e.ctx, "usr_c", "chat_p")
	if err != nil || len(roots) != 4 {
		t.Fatalf("roots = %+v, %v", roots, err)
	}
	for _, r := range roots {
		if want := r.Path == "/me"; r.Writable != want {
			t.Errorf("%s writable = %v, want %v", r.Path, r.Writable, want)
		}
	}
	// A reader never creates a project area, but reads one that exists.
	if _, err := e.svc.EnsureArea(e.ctx, AreaCaller{UserID: "usr_c"}, AreaOwnerProject, pid, AreaScopeAll, ""); !errors.Is(err, ErrFilesNotFound) {
		t.Fatalf("reader ensure = %v, want ErrFilesNotFound", err)
	}
	if all, _ := e.areas.AllFileAreas(e.ctx); len(all) != 0 {
		t.Fatalf("the reader created %d areas", len(all))
	}
	made, err := e.svc.EnsureArea(e.ctx, AreaCaller{UserID: "usr_a"}, AreaOwnerProject, pid, AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.svc.EnsureArea(e.ctx, AreaCaller{UserID: "usr_c"}, AreaOwnerProject, pid, AreaScopeAll, "")
	if err != nil || got.ID != made.ID {
		t.Fatalf("reader ensure of an existing area = %+v, %v", got, err)
	}
	setStorageListening(t, e, "srv_files")
	if _, writable, err := e.svc.AreaAccessFor(e.ctx, AreaCaller{UserID: "usr_c"}, made.ID); err != nil || writable {
		t.Fatalf("reader access = writable %v, %v; want read-only", writable, err)
	}
	if _, writable, err := e.svc.AreaAccessFor(e.ctx, AreaCaller{UserID: "usr_a"}, made.ID); err != nil || !writable {
		t.Fatalf("owner access = writable %v, %v", writable, err)
	}
	// Writing a user area of someone else is not possible through EnsureArea.
	if _, err := e.svc.EnsureArea(e.ctx, AreaCaller{UserID: "usr_a"}, AreaOwnerUser, "usr_b", AreaScopeAll, ""); !errors.Is(err, ErrFilesNotFound) {
		t.Fatalf("foreign user area = %v", err)
	}
}

func TestRemovedMemberLosesAccessImmediately(t *testing.T) {
	e := newAreaEnv(t)
	pid := e.project("usr_a", "Alpha", [2]string{"usr_b", FileProjectRoleWriter})
	area, err := e.svc.EnsureArea(e.ctx, AreaCaller{UserID: "usr_b"}, AreaOwnerProject, pid, AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	setStorageListening(t, e, "srv_files")
	b := AreaCaller{UserID: "usr_b"}
	if _, writable, err := e.svc.AreaAccessFor(e.ctx, b, area.ID); err != nil || !writable {
		t.Fatalf("before removal = writable %v, %v", writable, err)
	}
	if err := e.svc.RemoveFileProjectMember(e.ctx, "usr_a", pid, "usr_b"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.svc.AreaAccessFor(e.ctx, b, area.ID); !errors.Is(err, ErrFilesNotFound) {
		t.Fatalf("after removal = %v, want ErrFilesNotFound", err)
	}
	if _, err := e.svc.EnsureArea(e.ctx, b, AreaOwnerProject, pid, AreaScopeAll, ""); !errors.Is(err, ErrFilesNotFound) {
		t.Fatalf("ensure after removal = %v", err)
	}
	if _, _, err := e.svc.AreaAccessFor(e.ctx, AreaCaller{UserID: "usr_a"}, area.ID); err != nil {
		t.Fatalf("the owner lost access: %v", err)
	}
	// A soft-deleted project reads as not found for everyone but the system.
	if err := e.svc.DeleteFileProject(e.ctx, "usr_a", pid); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.svc.AreaAccessFor(e.ctx, AreaCaller{UserID: "usr_a"}, area.ID); !errors.Is(err, ErrFilesNotFound) {
		t.Fatalf("owner after project delete = %v", err)
	}
	if _, _, err := e.svc.AreaAccessFor(e.ctx, AreaCaller{System: true}, area.ID); err != nil {
		t.Fatalf("system after project delete = %v", err)
	}
}

func TestPrivateProjectChatAreaIsOnlyForItsCreator(t *testing.T) {
	e := newAreaEnv(t)
	pid := e.project("usr_a", "Alpha", [2]string{"usr_b", FileProjectRoleWriter})
	e.projectChat("chat_priv", "usr_a", pid, false)
	if _, err := e.svc.EnsureArea(e.ctx, AreaCaller{UserID: "usr_b"}, AreaOwnerProject, pid, AreaScopeChat, "chat_priv"); !errors.Is(err, ErrFilesNotFound) {
		t.Fatalf("member on a private chat = %v", err)
	}
	if _, err := e.svc.FileRoots(e.ctx, "usr_b", "chat_priv"); !errors.Is(err, ErrFilesNotFound) {
		t.Fatalf("roots of a private chat = %v", err)
	}
	area, err := e.svc.EnsureArea(e.ctx, AreaCaller{UserID: "usr_a"}, AreaOwnerProject, pid, AreaScopeChat, "chat_priv")
	if err != nil {
		t.Fatal(err)
	}
	setStorageListening(t, e, "srv_files")
	if _, _, err := e.svc.AreaAccessFor(e.ctx, AreaCaller{UserID: "usr_b"}, area.ID); !errors.Is(err, ErrFilesNotFound) {
		t.Fatalf("member on a private chat area = %v", err)
	}
}

func TestProjectGroupRefusesForeignChat(t *testing.T) {
	e := newAreaEnv(t)
	pid := e.project("usr_a", "Alpha", [2]string{"usr_b", FileProjectRoleWriter}, [2]string{"usr_c", FileProjectRoleReader})
	other := e.project("usr_a", "Beta")
	e.chat("chat_mine", "usr_a")
	e.projectChat("chat_other_project", "usr_a", other, true)
	e.projectChat("chat_private", "usr_b", pid, false)
	e.projectChat("chat_shared", "usr_b", pid, true)
	g, err := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerProject, pid, "Docs")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"chat_mine", "chat_other_project", "chat_private", "chat_missing"} {
		if err := e.svc.SetChatGroupChats(e.ctx, "usr_a", g.ID, []string{id}); !errors.Is(err, ErrChatGroupChatNotFound) {
			t.Errorf("chat %s = %v, want chat_groups.chat_not_found", id, err)
		}
	}
	if err := e.svc.SetChatGroupChats(e.ctx, "usr_a", g.ID, []string{"chat_shared"}); err != nil {
		t.Fatal(err)
	}
	// A personal group refuses a project chat too.
	mine, _ := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerUser, "usr_a", "Mine")
	if err := e.svc.SetChatGroupChats(e.ctx, "usr_a", mine.ID, []string{"chat_shared"}); !errors.Is(err, ErrChatGroupChatNotFound) {
		t.Errorf("personal group with a project chat = %v", err)
	}
	// A reader does not manage groups -- the refusal of a project write, not
	// file_projects.forbidden ("only the owner"), since writers may do it --
	// and a stranger does not see them.
	if _, err := e.svc.CreateChatGroup(e.ctx, "usr_c", AreaOwnerProject, pid, "Nope"); !errors.Is(err, ErrPrincipalForbidden) {
		t.Errorf("reader create = %v", err)
	}
	if _, err := e.svc.RenameChatGroup(e.ctx, "usr_c", g.ID, "Renamed"); !errors.Is(err, ErrPrincipalForbidden) {
		t.Errorf("reader rename = %v", err)
	}
	if err := e.svc.SetChatGroupChats(e.ctx, "usr_c", g.ID, nil); !errors.Is(err, ErrPrincipalForbidden) {
		t.Errorf("reader set = %v", err)
	}
	if err := e.svc.DeleteChatGroup(e.ctx, "usr_c", g.ID); !errors.Is(err, ErrPrincipalForbidden) {
		t.Errorf("reader delete = %v", err)
	}
	e.createUser("usr_x", "user")
	if _, err := e.svc.CreateChatGroup(e.ctx, "usr_x", AreaOwnerProject, pid, "Nope"); !errors.Is(err, ErrChatGroupNotFound) {
		t.Errorf("stranger create = %v", err)
	}
	if err := e.svc.SetChatGroupChats(e.ctx, "usr_x", g.ID, nil); !errors.Is(err, ErrChatGroupNotFound) {
		t.Errorf("stranger set = %v", err)
	}
	// A writer's replace keeps another member's private chat in the group.
	if err := e.chatGroupsAdd(g.ID, "chat_private"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SetChatGroupChats(e.ctx, "usr_a", g.ID, []string{"chat_shared"}); err != nil {
		t.Fatal(err)
	}
	if members, _ := e.groups.ChatGroupMembers(e.ctx, g.ID); !slices.Equal(sorted(members), []string{"chat_private", "chat_shared"}) {
		t.Fatalf("members = %v, want the private chat kept", members)
	}
	list, err := e.svc.ListProjectChatGroups(e.ctx, "usr_a", pid)
	if err != nil || len(list) != 1 || !slices.Equal(list[0].ChatIDs, []string{"chat_shared"}) {
		t.Fatalf("list for usr_a = %+v, %v; must hide usr_b's private chat", list, err)
	}
	if _, err := e.svc.ListProjectChatGroups(e.ctx, "usr_x", pid); !errors.Is(err, ErrChatGroupNotFound) {
		t.Fatalf("stranger list = %v", err)
	}
}

func sorted(in []string) []string { out := slices.Clone(in); slices.Sort(out); return out }

// chatGroupsAdd adds a chat to a group at the store, past the service's checks.
func (e *areaEnv) chatGroupsAdd(groupID, chatID string) error {
	members, err := e.groups.ChatGroupMembers(e.ctx, groupID)
	if err != nil {
		return err
	}
	return e.groups.SetChatGroupMembers(e.ctx, groupID, append(members, chatID))
}

func TestFileRootsWithoutChatListsProjects(t *testing.T) {
	e := newAreaEnv(t)
	alpha := e.project("usr_a", "Alpha", [2]string{"usr_b", FileProjectRoleReader})
	beta := e.project("usr_b", "Beta", [2]string{"usr_a", FileProjectRoleWriter})
	gone := e.project("usr_a", "Gone")
	e.project("usr_b", "Foreign")
	ga, _ := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerProject, alpha, "Docs")
	if err := e.svc.DeleteFileProject(e.ctx, "usr_a", gone); err != nil {
		t.Fatal(err)
	}
	roots, err := e.svc.FileRoots(e.ctx, "usr_a", "")
	if err != nil {
		t.Fatal(err)
	}
	want := []AreaRoot{
		{Path: "/me", Scope: AreaScopeAll, Writable: true},
		{Path: "/project/Alpha", Scope: AreaScopeAll, Writable: true, OwnerKind: AreaOwnerProject, OwnerID: alpha},
		{Path: "/project/Alpha/groups/Docs", Scope: AreaScopeGroup, ScopeRef: ga.ID, Writable: true, OwnerKind: AreaOwnerProject, OwnerID: alpha},
		{Path: "/project/Beta", Scope: AreaScopeAll, Writable: true, OwnerKind: AreaOwnerProject, OwnerID: beta},
	}
	if !slices.Equal(roots, want) {
		t.Fatalf("roots = %+v\nwant   %+v", roots, want)
	}
	asReader, err := e.svc.FileRoots(e.ctx, "usr_b", "")
	if err != nil {
		t.Fatal(err)
	}
	gotWritable := map[string]bool{}
	for _, r := range asReader {
		gotWritable[r.Path] = r.Writable
	}
	wantWritable := map[string]bool{
		"/me": true, "/project/Alpha": false, "/project/Alpha/groups/Docs": false, "/project/Beta": true, "/project/Foreign": true,
	}
	if len(gotWritable) != len(wantWritable) {
		t.Fatalf("reader roots = %+v", asReader)
	}
	for path, w := range wantWritable {
		if got, ok := gotWritable[path]; !ok || got != w {
			t.Errorf("%s writable = %v (present %v), want %v", path, got, ok, w)
		}
	}
}

func TestProjectRootNamesAreUniqueAndStable(t *testing.T) {
	e := newAreaEnv(t)
	slash := e.project("usr_a", "A/B")
	under := e.project("usr_a", "A_B")
	same1 := e.project("usr_a", "Same", [2]string{"usr_b", FileProjectRoleWriter})
	same2 := e.project("usr_b", "Same", [2]string{"usr_a", FileProjectRoleReader})
	var first []AreaRoot
	for i := 0; i < 3; i++ {
		roots, err := e.svc.FileRoots(e.ctx, "usr_a", "")
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = roots
		} else if !slices.Equal(first, roots) {
			t.Fatalf("run %d differs: %+v vs %+v", i, roots, first)
		}
	}
	byID := map[string]string{}
	for _, r := range first {
		if r.OwnerID != "" && r.Scope == AreaScopeAll {
			byID[r.OwnerID] = r.Path
		}
	}
	if byID[slash] != "/project/A_B" || byID[under] != "/project/A_B (2)" {
		t.Fatalf("sanitised names = %v", byID)
	}
	lo, hi := same1, same2
	if lo > hi {
		lo, hi = hi, lo
	}
	if byID[lo] != "/project/Same" || byID[hi] != "/project/Same (2)" {
		t.Fatalf("duplicate names = %v, want the lower id first", byID)
	}
}

func TestProjectAreaPlacementAndQuota(t *testing.T) {
	e := newAreaEnv(t)
	filesServer(t, e.groupTestEnv, "srv_proj", []string{routing.ServerRoleStorage}, true)
	e.svc.agentFeatures = fakeAgentFeatures{"srv_files": {AgentFeatureStorageRole, AgentFeatureAreaStore}, "srv_proj": {AgentFeatureStorageRole, AgentFeatureAreaStore}}
	pid := e.project("usr_a", "Alpha")
	own := e.project("usr_a", "Own")
	if _, err := e.svc.SetFileProjectStorageServer(e.ctx, "usr_a", own, "srv_proj"); err != nil {
		t.Fatal(err)
	}
	setFilesSetting(t, e.svc, filesProjectAreaQuotaBytesKey, strconv.Itoa(12345))
	def, err := e.svc.EnsureArea(e.ctx, AreaCaller{UserID: "usr_a"}, AreaOwnerProject, pid, AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	if def.StorageServerID != "srv_files" || def.QuotaBytes != 12345 || def.OwnerKind != AreaOwnerProject || def.OwnerID != pid {
		t.Fatalf("default-placed area = %+v", def)
	}
	placed, err := e.svc.EnsureArea(e.ctx, AreaCaller{UserID: "usr_a"}, AreaOwnerProject, own, AreaScopeAll, "")
	if err != nil || placed.StorageServerID != "srv_proj" {
		t.Fatalf("project-placed area = %+v, %v", placed, err)
	}
	// A user area keeps the user quota.
	mine, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil || mine.QuotaBytes != DefaultFilesUserAreaQuotaBytes {
		t.Fatalf("user area = %+v, %v", mine, err)
	}
	// A project server that stopped being eligible is refused by name, not
	// replaced by the default server, which is still eligible.
	moved := e.project("usr_a", "Moved")
	if _, err := e.svc.SetFileProjectStorageServer(e.ctx, "usr_a", moved, "srv_proj"); err != nil {
		t.Fatal(err)
	}
	proj, _ := e.routes.AIServerByID(e.ctx, "srv_proj")
	proj.Name = "Project box"
	if err := e.routes.UpdateAIServer(e.ctx, proj); err != nil {
		t.Fatal(err)
	}
	e.svc.agentFeatures = fakeAgentFeatures{"srv_files": {AgentFeatureStorageRole, AgentFeatureAreaStore}}
	_, err = e.svc.EnsureArea(e.ctx, AreaCaller{UserID: "usr_a"}, AreaOwnerProject, moved, AreaScopeAll, "")
	var pe *ProjectStorageServerError
	if !errors.Is(err, ErrFilesNoStorageServer) || !errors.As(err, &pe) || pe.Server != "Project box" {
		t.Fatalf("ineligible project server = %v (%+v), want files.no_storage_server naming Project box", err, pe)
	}
	if _, err := e.areas.LiveFileAreaFor(e.ctx, AreaOwnerProject, moved, AreaScopeAll, ""); !errors.Is(err, storeerr.ErrNotFound) {
		t.Fatalf("the area fell back to the default server: %v", err)
	}
	again := e.project("usr_a", "Again")
	if _, err := e.svc.SetFileProjectStorageServer(e.ctx, "usr_a", again, "srv_files"); err != nil {
		t.Fatal(err)
	}
	e.svc.agentFeatures = fakeAgentFeatures{}
	if _, err := e.svc.EnsureArea(e.ctx, AreaCaller{UserID: "usr_a"}, AreaOwnerProject, again, AreaScopeAll, ""); !errors.Is(err, ErrFilesNoStorageServer) {
		t.Fatalf("ineligible project server = %v", err)
	}
}

func TestSweepOrphansDeletedProjectAreas(t *testing.T) {
	e := newAreaEnv(t)
	live := e.project("usr_a", "Live")
	dead := e.project("usr_a", "Dead")
	e.projectChat("chat_dead", "usr_a", dead, true)
	g, _ := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerProject, live, "Docs")
	ensure := func(pid, scope, ref string) store.FileArea {
		a, err := e.svc.EnsureArea(e.ctx, AreaCaller{UserID: "usr_a"}, AreaOwnerProject, pid, scope, ref)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	liveAll := ensure(live, AreaScopeAll, "")
	liveGroup := ensure(live, AreaScopeGroup, g.ID)
	deadAll := ensure(dead, AreaScopeAll, "")
	deadChat := ensure(dead, AreaScopeChat, "chat_dead")
	if err := e.svc.DeleteFileProject(e.ctx, "usr_a", dead); err != nil {
		t.Fatal(err)
	}
	// A group removed from the live project orphans its area.
	if err := e.svc.DeleteChatGroup(e.ctx, "usr_a", g.ID); err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(time.Hour)
	if err := e.svc.SweepFileAreas(e.ctx, e.now, nil); err != nil {
		t.Fatal(err)
	}
	for id, wantDeleted := range map[string]bool{liveAll.ID: false, liveGroup.ID: true, deadAll.ID: true, deadChat.ID: true} {
		a, err := e.areas.FileAreaByID(e.ctx, id)
		if err != nil || (a.DeletedAt != nil) != wantDeleted {
			t.Errorf("area %s deleted = %v, want %v (%v)", id, a.DeletedAt != nil, wantDeleted, err)
		}
	}
}

func TestPersonalScopesRefuseTheCreatorsOwnProjectChat(t *testing.T) {
	e := newAreaEnv(t)
	pid := e.project("usr_a", "Alpha")
	e.projectChat("chat_priv", "usr_a", pid, false)
	if _, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeChat, "chat_priv"); !errors.Is(err, ErrFilesNotFound) {
		t.Fatalf("user chat area for a project chat = %v, want ErrFilesNotFound", err)
	}
	if all, _ := e.areas.AllFileAreas(e.ctx); len(all) != 0 {
		t.Fatalf("%d areas created", len(all))
	}
	mine, err := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerUser, "usr_a", "Mine")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SetChatGroupChats(e.ctx, "usr_a", mine.ID, []string{"chat_priv"}); !errors.Is(err, ErrChatGroupChatNotFound) {
		t.Fatalf("personal group with the creator's own project chat = %v", err)
	}
}

// TestFileProjectAreasListUsageAndQuotaForMembers: a member sees the project's
// existing areas with root, usage and quota; a private chat of another member
// stays out; a non-member gets not found.
func TestFileProjectAreasListUsageAndQuotaForMembers(t *testing.T) {
	e := newAreaEnv(t)
	pid := e.project("usr_a", "Alpha", [2]string{"usr_b", FileProjectRoleWriter}, [2]string{"usr_c", FileProjectRoleReader})
	e.projectChat("chat_shared", "usr_a", pid, true)
	e.projectChat("chat_private", "usr_a", pid, false)
	g, err := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerProject, pid, "Docs")
	if err != nil {
		t.Fatal(err)
	}
	owner := AreaCaller{UserID: "usr_a"}
	var all store.FileArea
	for _, sc := range [][2]string{{AreaScopeAll, ""}, {AreaScopeChat, "chat_shared"}, {AreaScopeChat, "chat_private"}, {AreaScopeGroup, g.ID}} {
		a, err := e.svc.EnsureArea(e.ctx, owner, AreaOwnerProject, pid, sc[0], sc[1])
		if err != nil {
			t.Fatal(err)
		}
		if sc[0] == AreaScopeAll {
			all = a
		}
	}
	if err := e.areas.RecordFileAreaUsage(e.ctx, all.ID, 4096, 3, 1, e.now); err != nil {
		t.Fatal(err)
	}
	want := []FileProjectAreaDTO{
		{Root: "/project/Alpha", Scope: AreaScopeAll, UsedBytes: 4096, QuotaBytes: DefaultFilesProjectAreaQuotaBytes},
		{Root: "/project/Alpha/chat", Scope: AreaScopeChat, ChatID: "chat_shared", QuotaBytes: DefaultFilesProjectAreaQuotaBytes},
		{Root: "/project/Alpha/groups/Docs", Scope: AreaScopeGroup, QuotaBytes: DefaultFilesProjectAreaQuotaBytes},
	}
	for _, who := range []string{"usr_a", "usr_b", "usr_c"} {
		got, err := e.svc.FileProjectAreas(e.ctx, who, pid)
		if err != nil {
			t.Fatalf("%s: %v", who, err)
		}
		if who == "usr_a" {
			// The creator also sees the area of their own private chat.
			if len(got) != 4 {
				t.Fatalf("owner sees %+v, want 4 areas", got)
			}
			continue
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s sees %+v\nwant %+v", who, got, want)
		}
	}
	if _, err := e.svc.FileProjectAreas(e.ctx, "usr_x", pid); !errors.Is(err, ErrFileProjectNotFound) {
		t.Fatalf("non-member = %v, want ErrFileProjectNotFound", err)
	}
}
