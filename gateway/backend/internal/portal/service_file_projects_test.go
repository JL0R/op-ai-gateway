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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// projEnv is a service with the files module on, a memory project store, SMTP on
// with a recording sender, and a clock the test moves.
type projEnv struct {
	*groupTestEnv
	projects *store.MemoryFileProjectStore
	mu       sync.Mutex
	now      time.Time
	removed  [][2]string
	// roleChanged are the role_changed hook calls (project, user).
	roleChanged [][2]string
	mails       chan FileProjectInviteMail
}

func newProjEnv(t *testing.T) *projEnv {
	t.Helper()
	e := &projEnv{groupTestEnv: newGroupTestEnv(t), mails: make(chan FileProjectInviteMail, 64)}
	e.now = e.groupTestEnv.now
	chats := store.NewMemoryChatStore(1 << 20)
	e.projects = store.NewMemoryFileProjectStore(chats)
	e.svc = NewService(ServiceDeps{
		Users: e.dir, Groups: e.dir, Routes: e.routes, SystemSettings: NewMemorySystemSettings(),
		Chats: chats, FileProjects: e.projects, Clock: func() time.Time { e.mu.Lock(); defer e.mu.Unlock(); return e.now },
	})
	e.svc.SetFileProjectMemberHook(func(_ context.Context, projectID, userID, reason string) {
		e.mu.Lock()
		defer e.mu.Unlock()
		switch reason {
		case routing.AgentEndMemberRemoved:
			e.removed = append(e.removed, [2]string{projectID, userID})
		case routing.AgentEndRoleChanged:
			e.roleChanged = append(e.roleChanged, [2]string{projectID, userID})
		default:
			e.t.Errorf("hook reason %q", reason)
		}
	})
	e.svc.SetFileProjectInviteSender(func(_ context.Context, m FileProjectInviteMail) error { e.mails <- m; return nil })
	enableStorageModules(t, e.svc)
	setFilesSetting(t, e.svc, filesEnabledKey, "true")
	setFilesSetting(t, e.svc, smtpEnabledKey, "true")
	for _, id := range []string{"usr_o", "usr_w1", "usr_w2", "usr_r", "usr_s"} {
		e.createUser(id, "user")
	}
	return e
}

func (e *projEnv) advance(d time.Duration) { e.mu.Lock(); e.now = e.now.Add(d); e.mu.Unlock() }

// project creates a project owned by owner and adds the members (user id -> role),
// each one a minute after the one before so the join order is the argument order.
func (e *projEnv) project(owner, name string, members ...[2]string) FileProjectDTO {
	e.t.Helper()
	p, err := e.svc.CreateFileProject(e.ctx, owner, name)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, m := range members {
		e.advance(time.Minute)
		err := e.projects.SetFileProjectMember(e.ctx, store.FileProjectMember{ProjectID: p.ID, UserID: m[0], Role: m[1], JoinedAt: e.svc.clock()})
		if err != nil {
			e.t.Fatal(err)
		}
	}
	return p
}

func (e *projEnv) removedCalls() [][2]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.removed)
}

// drainMails waits for the sends in flight and returns what was mailed.
func (e *projEnv) drainMails() []FileProjectInviteMail {
	e.svc.WaitFileProjectInviteSends()
	var out []FileProjectInviteMail
	for {
		select {
		case m := <-e.mails:
			out = append(out, m)
		default:
			return out
		}
	}
}

func (e *projEnv) group(id string, active []string, invited ...string) {
	e.t.Helper()
	g := store.UserGroup{ID: id, Tier: store.GroupTierUser, Name: id, OwnerUserID: active[0], CreatedAt: e.now, UpdatedAt: e.now}
	if err := e.dir.CreateUserGroup(e.ctx, g); err != nil {
		e.t.Fatal(err)
	}
	for _, u := range active {
		if err := e.dir.SetUserGroupMember(e.ctx, id, u, store.GroupStateMember, ""); err != nil {
			e.t.Fatal(err)
		}
	}
	for _, u := range invited {
		if err := e.dir.SetUserGroupMember(e.ctx, id, u, store.GroupStateInvited, active[0]); err != nil {
			e.t.Fatal(err)
		}
	}
}

func TestOwnerLeavesPassesToLongestWriter(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs", [2]string{"usr_w1", "writer"}, [2]string{"usr_w2", "writer"}, [2]string{"usr_r", "reader"})
	if err := e.svc.RemoveFileProjectMember(e.ctx, "usr_o", p.ID, "usr_o"); err != nil {
		t.Fatal(err)
	}
	got, err := e.svc.GetFileProject(e.ctx, "usr_w1", p.ID)
	if err != nil || got.Role != FileProjectRoleOwner {
		t.Fatalf("w1 = %+v, %v; want the owner", got, err)
	}
	roles := map[string]string{}
	for _, m := range got.Members {
		roles[m.UserID] = m.Role
	}
	if len(roles) != 3 || roles["usr_w2"] != "writer" || roles["usr_r"] != "reader" {
		t.Fatalf("members = %v", roles)
	}
	if rec, _ := e.projects.FileProjectByID(e.ctx, p.ID); rec.OwnerUserID != "usr_w1" || rec.DeletedAt != nil {
		t.Fatalf("project row = %+v", rec)
	}
	if _, err := e.svc.GetFileProject(e.ctx, "usr_o", p.ID); !errors.Is(err, ErrFileProjectNotFound) {
		t.Fatalf("the former owner = %v, want not found", err)
	}
	if calls := e.removedCalls(); !slices.Equal(calls, [][2]string{{p.ID, "usr_o"}}) {
		t.Fatalf("hook calls = %v", calls)
	}
}

func TestOwnerLeavesTieBrokenByUserID(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs", [2]string{"usr_w2", "writer"})
	// usr_w1 joins at the very same instant as usr_w2: the lower id wins.
	w2 := e.mustMember(p.ID, "usr_w2")
	if err := e.projects.SetFileProjectMember(e.ctx, store.FileProjectMember{ProjectID: p.ID, UserID: "usr_w1", Role: "writer", JoinedAt: w2.JoinedAt}); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.RemoveFileProjectMember(e.ctx, "usr_o", p.ID, "usr_o"); err != nil {
		t.Fatal(err)
	}
	if rec, _ := e.projects.FileProjectByID(e.ctx, p.ID); rec.OwnerUserID != "usr_w1" {
		t.Fatalf("owner = %s, want usr_w1", rec.OwnerUserID)
	}
}

func (e *projEnv) mustMember(projectID, userID string) store.FileProjectMember {
	e.t.Helper()
	members, _ := e.projects.FileProjectMembers(e.ctx, projectID)
	for _, m := range members {
		if m.UserID == userID {
			return m
		}
	}
	e.t.Fatalf("%s is no member of %s", userID, projectID)
	return store.FileProjectMember{}
}

func TestLastMemberLeavingSoftDeletes(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs", [2]string{"usr_r", "reader"})
	if err := e.svc.RemoveFileProjectMember(e.ctx, "usr_o", p.ID, "usr_o"); err != nil {
		t.Fatal(err)
	}
	if rec, err := e.projects.FileProjectByID(e.ctx, p.ID); err != nil || rec.DeletedAt == nil {
		t.Fatalf("project row = %+v, %v; want soft-deleted", rec, err)
	}
	if _, err := e.svc.GetFileProject(e.ctx, "usr_r", p.ID); !errors.Is(err, ErrFileProjectNotFound) {
		t.Fatalf("reader = %v, want not found", err)
	}
	if list, _ := e.svc.ListFileProjects(e.ctx, "usr_r"); len(list) != 0 {
		t.Fatalf("reader still lists %+v", list)
	}
	calls := e.removedCalls()
	slices.SortFunc(calls, func(a, b [2]string) int { return strings.Compare(a[1], b[1]) })
	if !slices.Equal(calls, [][2]string{{p.ID, "usr_o"}, {p.ID, "usr_r"}}) {
		t.Fatalf("hook calls = %v, want one per member", calls)
	}
}

func TestOwnerDeleteSoftDeletesAndNeedsOwner(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs", [2]string{"usr_w1", "writer"})
	if err := e.svc.DeleteFileProject(e.ctx, "usr_w1", p.ID); !errors.Is(err, ErrFileProjectForbidden) {
		t.Fatalf("writer delete = %v, want forbidden", err)
	}
	if err := e.svc.DeleteFileProject(e.ctx, "usr_o", p.ID); err != nil {
		t.Fatal(err)
	}
	if rec, _ := e.projects.FileProjectByID(e.ctx, p.ID); rec.DeletedAt == nil {
		t.Fatal("project not soft-deleted")
	}
	if len(e.removedCalls()) != 2 {
		t.Fatalf("hook calls = %v", e.removedCalls())
	}
}

func TestNonMemberSees404(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs")
	ctx, s := e.ctx, e.svc
	calls := map[string]func(id string) error{
		"get":        func(id string) error { _, err := s.GetFileProject(ctx, "usr_s", id); return err },
		"rename":     func(id string) error { _, err := s.RenameFileProject(ctx, "usr_s", id, "X"); return err },
		"placement":  func(id string) error { _, err := s.SetFileProjectStorageServer(ctx, "usr_s", id, ""); return err },
		"delete":     func(id string) error { return s.DeleteFileProject(ctx, "usr_s", id) },
		"candidates": func(id string) error { _, err := s.FileProjectCandidates(ctx, "usr_s", id, ""); return err },
		"add": func(id string) error {
			_, err := s.AddFileProjectMember(ctx, "usr_s", id, "usr_r", "reader")
			return err
		},
		"role": func(id string) error {
			_, err := s.SetFileProjectMemberRole(ctx, "usr_s", id, "usr_o", "reader")
			return err
		},
		"remove": func(id string) error { return s.RemoveFileProjectMember(ctx, "usr_s", id, "usr_o") },
		"invite": func(id string) error {
			_, err := s.InviteToFileProject(ctx, "usr_s", id, "a@example.test", "reader")
			return err
		},
		"invites": func(id string) error { _, err := s.ListFileProjectInvites(ctx, "usr_s", id); return err },
		"revoke":  func(id string) error { return s.RevokeFileProjectInvite(ctx, "usr_s", id, "fpi_x") },
	}
	for name, call := range calls {
		real, unknown := call(p.ID), call("fpr_unknown")
		if !errors.Is(real, ErrFileProjectNotFound) || real != unknown {
			t.Errorf("%s: stranger on a real project = %v, on an unknown id = %v; want the same not found", name, real, unknown)
		}
	}
	if list, _ := s.ListFileProjects(ctx, "usr_s"); len(list) != 0 {
		t.Fatalf("stranger lists %+v", list)
	}
}

func TestReaderCannotManage(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs", [2]string{"usr_r", "reader"}, [2]string{"usr_w1", "writer"})
	ctx, s := e.ctx, e.svc
	for _, who := range []string{"usr_r", "usr_w1"} {
		checks := map[string]error{
			"rename":     second(s.RenameFileProject(ctx, who, p.ID, "X")),
			"placement":  second(s.SetFileProjectStorageServer(ctx, who, p.ID, "")),
			"delete":     s.DeleteFileProject(ctx, who, p.ID),
			"candidates": second(s.FileProjectCandidates(ctx, who, p.ID, "")),
			"add":        second(s.AddFileProjectMember(ctx, who, p.ID, "usr_s", "reader")),
			"role":       second(s.SetFileProjectMemberRole(ctx, who, p.ID, "usr_w2", "reader")),
			"remove":     s.RemoveFileProjectMember(ctx, who, p.ID, "usr_o"),
			"invite":     second(s.InviteToFileProject(ctx, who, p.ID, "a@example.test", "reader")),
			"invites":    second(s.ListFileProjectInvites(ctx, who, p.ID)),
			"revoke":     s.RevokeFileProjectInvite(ctx, who, p.ID, "fpi_x"),
		}
		for name, err := range checks {
			if !errors.Is(err, ErrFileProjectForbidden) {
				t.Errorf("%s as %s = %v, want forbidden", who, name, err)
			}
		}
		if got, err := s.GetFileProject(ctx, who, p.ID); err != nil || got.Name != "Docs" {
			t.Errorf("%s may read the project: %+v, %v", who, got, err)
		}
	}
}

// second drops the value of a (value, error) call.
func second[T any](_ T, err error) error { return err }

func TestRemoveMemberFiresHook(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs", [2]string{"usr_w1", "writer"}, [2]string{"usr_r", "reader"})
	if err := e.svc.RemoveFileProjectMember(e.ctx, "usr_o", p.ID, "usr_w1"); err != nil {
		t.Fatal(err)
	}
	if got := e.removedCalls(); !slices.Equal(got, [][2]string{{p.ID, "usr_w1"}}) {
		t.Fatalf("hook calls = %v", got)
	}
	// A member leaving fires it as well; a member removing someone else is refused.
	if err := e.svc.RemoveFileProjectMember(e.ctx, "usr_r", p.ID, "usr_o"); !errors.Is(err, ErrFileProjectForbidden) {
		t.Fatalf("reader removing the owner = %v", err)
	}
	if err := e.svc.RemoveFileProjectMember(e.ctx, "usr_r", p.ID, "usr_r"); err != nil {
		t.Fatal(err)
	}
	if got := e.removedCalls(); len(got) != 2 || got[1] != [2]string{p.ID, "usr_r"} {
		t.Fatalf("hook calls = %v", got)
	}
	if err := e.svc.RemoveFileProjectMember(e.ctx, "usr_o", p.ID, "usr_w1"); !errors.Is(err, ErrFileProjectMemberNotFound) {
		t.Fatalf("removing a non-member = %v", err)
	}
}

func (e *projEnv) roleChangedCalls() [][2]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.roleChanged)
}

// TestRoleChangeFiresTheHook: any change of a member's role fires the member hook with
// role_changed (the agent layer ends that member's sessions in the project, whose area
// keys carry the old access); setting the role a member has already fires nothing, and
// the writer who inherits a project from its leaving owner changes role too.
func TestRoleChangeFiresTheHook(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs", [2]string{"usr_w1", "writer"}, [2]string{"usr_r", "reader"})
	if _, err := e.svc.SetFileProjectMemberRole(e.ctx, "usr_o", p.ID, "usr_w1", "reader"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.SetFileProjectMemberRole(e.ctx, "usr_o", p.ID, "usr_r", "writer"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.SetFileProjectMemberRole(e.ctx, "usr_o", p.ID, "usr_r", "writer"); err != nil {
		t.Fatal(err)
	}
	if got := e.roleChangedCalls(); !slices.Equal(got, [][2]string{{p.ID, "usr_w1"}, {p.ID, "usr_r"}}) {
		t.Fatalf("role_changed calls = %v, want the demotion and the promotion only", got)
	}
	if got := e.removedCalls(); len(got) != 0 {
		t.Fatalf("member_removed calls = %v", got)
	}
	// usr_r (now the only writer) inherits the project when the owner leaves.
	if err := e.svc.RemoveFileProjectMember(e.ctx, "usr_o", p.ID, "usr_o"); err != nil {
		t.Fatal(err)
	}
	if got := e.roleChangedCalls(); len(got) != 3 || got[2] != [2]string{p.ID, "usr_r"} {
		t.Fatalf("role_changed calls = %v, want the heir last", got)
	}
	if got := e.removedCalls(); !slices.Equal(got, [][2]string{{p.ID, "usr_o"}}) {
		t.Fatalf("member_removed calls = %v", got)
	}
}

func TestOwnerCannotDemoteSelfAndRolesValidated(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs", [2]string{"usr_w1", "writer"})
	if _, err := e.svc.SetFileProjectMemberRole(e.ctx, "usr_o", p.ID, "usr_o", "writer"); !errors.Is(err, ErrFileProjectLastOwner) {
		t.Fatalf("self demotion = %v, want ErrFileProjectLastOwner", err)
	}
	if _, err := e.svc.SetFileProjectMemberRole(e.ctx, "usr_o", p.ID, "usr_w1", "owner"); !errors.Is(err, ErrFileProjectRoleInvalid) {
		t.Fatalf("promotion to owner = %v, want role invalid", err)
	}
	got, err := e.svc.SetFileProjectMemberRole(e.ctx, "usr_o", p.ID, "usr_w1", "reader")
	if err != nil {
		t.Fatal(err)
	}
	if e.mustMember(p.ID, "usr_w1").Role != "reader" || len(got.Members) != 2 {
		t.Fatalf("after demotion: %+v", got)
	}
	if _, err := e.svc.SetFileProjectMemberRole(e.ctx, "usr_o", p.ID, "usr_s", "reader"); !errors.Is(err, ErrFileProjectMemberNotFound) {
		t.Fatalf("role of a non-member = %v", err)
	}
}

func TestFileProjectNameRules(t *testing.T) {
	e := newProjEnv(t)
	for _, bad := range []string{"", "   ", "a\nb", strings.Repeat("x", 81)} {
		if _, err := e.svc.CreateFileProject(e.ctx, "usr_o", bad); !errors.Is(err, ErrFileProjectNameInvalid) {
			t.Errorf("name %q = %v, want invalid", bad, err)
		}
	}
	p, err := e.svc.CreateFileProject(e.ctx, "usr_o", "  "+strings.Repeat("ä", 80)+" ")
	if err != nil || len([]rune(p.Name)) != 80 {
		t.Fatalf("80-rune name = %+v, %v", p, err)
	}
	if _, err := e.svc.CreateFileProject(e.ctx, "usr_o", p.Name); !errors.Is(err, ErrFileProjectNameTaken) {
		t.Fatalf("duplicate = %v, want taken", err)
	}
	// Names are unique per owner only.
	if _, err := e.svc.CreateFileProject(e.ctx, "usr_w1", p.Name); err != nil {
		t.Fatalf("same name for another owner = %v", err)
	}
	other, _ := e.svc.CreateFileProject(e.ctx, "usr_o", "Other")
	if _, err := e.svc.RenameFileProject(e.ctx, "usr_o", other.ID, p.Name); !errors.Is(err, ErrFileProjectNameTaken) {
		t.Fatalf("rename onto a taken name = %v", err)
	}
	if got, err := e.svc.RenameFileProject(e.ctx, "usr_o", other.ID, "Other"); err != nil || got.Name != "Other" {
		t.Fatalf("rename to its own name = %+v, %v", got, err)
	}
	// A soft-deleted project frees its name.
	if err := e.svc.DeleteFileProject(e.ctx, "usr_o", p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.CreateFileProject(e.ctx, "usr_o", p.Name); err != nil {
		t.Fatalf("name of a deleted project = %v", err)
	}
}

func TestCandidatesOnlyShareGroupOrProject(t *testing.T) {
	e := newProjEnv(t)
	for id, name := range map[string]string{"usr_g": "Gina Group", "usr_p": "Paul Project", "usr_i": "Ida Invited", "usr_x": "Xavier Stranger"} {
		e.createUser(id, "user")
		u, _ := e.dir.UserByID(e.ctx, id)
		u.DisplayName = name
		if err := e.dir.UpdateUser(e.ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	e.group("ugr_1", []string{"usr_o", "usr_g"})
	e.group("ugr_2", []string{"usr_s"}, "usr_i")
	if err := e.dir.SetUserGroupMember(e.ctx, "ugr_2", "usr_o", store.GroupStateMember, ""); err != nil {
		t.Fatal(err)
	}
	e.project("usr_p", "Theirs", [2]string{"usr_o", "reader"})
	// A user who only shares an invitation with the owner is no candidate.
	if err := e.dir.SetUserGroupMember(e.ctx, "ugr_1", "usr_i", store.GroupStateInvited, "usr_o"); err != nil {
		t.Fatal(err)
	}
	mine := e.project("usr_o", "Mine")

	got, err := e.svc.FileProjectCandidates(e.ctx, "usr_o", mine.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	// usr_s shares group ugr_2 (active) with the owner, so it is a candidate too; usr_i and usr_x are not.
	var ids []string
	for _, c := range got {
		ids = append(ids, c.ID)
	}
	if want := []string{"usr_g", "usr_p", "usr_s"}; !slices.Equal(ids, want) {
		t.Fatalf("candidates = %v, want %v", ids, want)
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), "@") || strings.Contains(strings.ToLower(string(raw)), "email") {
		t.Fatalf("candidate JSON carries contact details: %s", raw)
	}
	if got, _ := e.svc.FileProjectCandidates(e.ctx, "usr_o", mine.ID, "  PAUL"); len(got) != 1 || got[0].ID != "usr_p" {
		t.Fatalf("query PAUL = %+v", got)
	}
	// A current member drops out; a disabled user too.
	if _, err := e.svc.AddFileProjectMember(e.ctx, "usr_o", mine.ID, "usr_g", "writer"); err != nil {
		t.Fatal(err)
	}
	e.setUserStatus("usr_p", store.UserStatusDisabled)
	got, _ = e.svc.FileProjectCandidates(e.ctx, "usr_o", mine.ID, "")
	if len(got) != 1 || got[0].ID != "usr_s" {
		t.Fatalf("candidates after add and disable = %+v", got)
	}
}

func TestCandidatesAreCappedAtTwenty(t *testing.T) {
	e := newProjEnv(t)
	ids := []string{"usr_o"}
	for i := 0; i < 25; i++ {
		id := "usr_c" + string(rune('a'+i))
		e.createUser(id, "user")
		ids = append(ids, id)
	}
	e.group("ugr_big", ids)
	p := e.project("usr_o", "Mine")
	if got, _ := e.svc.FileProjectCandidates(e.ctx, "usr_o", p.ID, ""); len(got) != 20 {
		t.Fatalf("%d candidates, want 20", len(got))
	}
}

func TestAddMemberOutsideCandidatesIs404(t *testing.T) {
	e := newProjEnv(t)
	e.group("ugr_1", []string{"usr_o", "usr_w1"})
	p := e.project("usr_o", "Mine")
	_, errStranger := e.svc.AddFileProjectMember(e.ctx, "usr_o", p.ID, "usr_s", "reader")
	_, errUnknown := e.svc.AddFileProjectMember(e.ctx, "usr_o", p.ID, "usr_nobody", "reader")
	if !errors.Is(errStranger, ErrFileProjectUserNotFound) || errStranger != errUnknown {
		t.Fatalf("stranger = %v, unknown = %v; want the same user_not_found", errStranger, errUnknown)
	}
	if _, err := e.svc.AddFileProjectMember(e.ctx, "usr_o", p.ID, "usr_w1", "owner"); !errors.Is(err, ErrFileProjectRoleInvalid) {
		t.Fatalf("owner role = %v", err)
	}
	got, err := e.svc.AddFileProjectMember(e.ctx, "usr_o", p.ID, "usr_w1", "writer")
	if err != nil || len(got.Members) != 2 {
		t.Fatalf("add candidate = %+v, %v", got, err)
	}
	if _, err := e.svc.AddFileProjectMember(e.ctx, "usr_o", p.ID, "usr_w1", "reader"); !errors.Is(err, ErrFileProjectAlreadyMember) {
		t.Fatalf("add twice = %v", err)
	}
}

func TestStoragePlacement(t *testing.T) {
	e := newProjEnv(t)
	filesServer(t, e.groupTestEnv, "srv_ok", []string{routing.ServerRoleStorage}, true)
	filesServer(t, e.groupTestEnv, "srv_off", []string{routing.ServerRoleStorage}, false)
	filesServer(t, e.groupTestEnv, "srv_ai", []string{routing.ServerRoleAI}, true)
	e.svc.agentFeatures = fakeAgentFeatures{"srv_ok": {AgentFeatureAreaStore}, "srv_off": {AgentFeatureAreaStore}, "srv_ai": {AgentFeatureAreaStore}}
	p := e.project("usr_o", "Mine", [2]string{"usr_w1", "writer"})
	for _, id := range []string{"srv_off", "srv_ai", "srv_missing"} {
		if _, err := e.svc.SetFileProjectStorageServer(e.ctx, "usr_o", p.ID, id); !errors.Is(err, ErrFilesDefaultServerNotAllowed) {
			t.Fatalf("server %s = %v, want ErrFilesDefaultServerNotAllowed", id, err)
		}
	}
	got, err := e.svc.SetFileProjectStorageServer(e.ctx, "usr_o", p.ID, "srv_ok")
	if err != nil || got.StorageServerID != "srv_ok" {
		t.Fatalf("placement = %+v, %v", got, err)
	}
	if member, _ := e.svc.GetFileProject(e.ctx, "usr_w1", p.ID); member.StorageServerID != "" {
		t.Fatalf("a member sees the placement: %+v", member)
	}
	servers, err := e.svc.FileProjectStorageServers(e.ctx, "usr_o", p.ID)
	if err != nil || len(servers) != 1 || servers[0] != (FileProjectServerDTO{ID: "srv_ok", Name: "srv_ok"}) {
		t.Fatalf("eligible servers = %+v, %v", servers, err)
	}
	// Only the owner, who may choose, sees which servers exist.
	if _, err := e.svc.FileProjectStorageServers(e.ctx, "usr_w1", p.ID); !errors.Is(err, ErrFileProjectForbidden) {
		t.Fatalf("a writer's server list = %v, want ErrFileProjectForbidden", err)
	}
	if _, err := e.svc.FileProjectStorageServers(e.ctx, "usr_x", p.ID); !errors.Is(err, ErrFileProjectNotFound) {
		t.Fatalf("a stranger's server list = %v, want ErrFileProjectNotFound", err)
	}
	if got, err := e.svc.SetFileProjectStorageServer(e.ctx, "usr_o", p.ID, ""); err != nil || got.StorageServerID != "" {
		t.Fatalf("clearing = %+v, %v", got, err)
	}
}

func TestProjectsNeedFilesModule(t *testing.T) {
	e := newProjEnv(t)
	setFilesSetting(t, e.svc, filesEnabledKey, "false")
	if _, err := e.svc.CreateFileProject(e.ctx, "usr_o", "Docs"); !errors.Is(err, ErrFilesModuleDisabled) {
		t.Fatalf("module off = %v", err)
	}
}

// leavingOwnerProjects is a FileProjectStore whose first role lookup of the
// owner reads the role, then starts that owner's leave in the background and
// gives it a moment to run before it answers, and which logs the membership
// writes in order.
type leavingOwnerProjects struct {
	FileProjectStore
	svc   *Service
	owner string
	fired atomic.Bool
	mu    sync.Mutex
	log   []string
	left  chan error
}

func (l *leavingOwnerProjects) record(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.log = append(l.log, event)
}

func (l *leavingOwnerProjects) FileProjectRole(ctx context.Context, projectID, userID string) (string, error) {
	role, err := l.FileProjectStore.FileProjectRole(ctx, projectID, userID)
	if userID == l.owner && l.fired.CompareAndSwap(false, true) {
		go func() { l.left <- l.svc.RemoveFileProjectMember(context.Background(), l.owner, projectID, l.owner) }()
		select {
		case err := <-l.left: // the leave ran in between: put its result back
			l.left <- err
		case <-time.After(200 * time.Millisecond): // the leave waits for the lock
		}
	}
	return role, err // the answer from before the leave had its chance
}

func (l *leavingOwnerProjects) SetFileProjectMember(ctx context.Context, m store.FileProjectMember) error {
	l.record("set " + m.UserID + " " + m.Role)
	return l.FileProjectStore.SetFileProjectMember(ctx, m)
}

func (l *leavingOwnerProjects) RemoveFileProjectMember(ctx context.Context, projectID, userID string) error {
	l.record("remove " + userID)
	return l.FileProjectStore.RemoveFileProjectMember(ctx, projectID, userID)
}

// TestOwnerCheckHoldsTheProjectLock: the owner check of a role change runs
// under the project lock, so an owner who leaves at the same moment leaves
// either before the check (and the change is refused) or after the change --
// never in between, where a former owner would still change a role.
func TestOwnerCheckHoldsTheProjectLock(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs", [2]string{"usr_w1", FileProjectRoleWriter}, [2]string{"usr_w2", FileProjectRoleWriter})
	racing := &leavingOwnerProjects{FileProjectStore: e.projects, svc: e.svc, owner: "usr_o", left: make(chan error, 1)}
	e.svc.fileProjects = racing
	_, err := e.svc.SetFileProjectMemberRole(e.ctx, "usr_o", p.ID, "usr_w2", FileProjectRoleReader)
	if leaveErr := <-racing.left; leaveErr != nil {
		t.Fatalf("leave: %v", leaveErr)
	}
	racing.mu.Lock()
	defer racing.mu.Unlock()
	if err != nil {
		if !errors.Is(err, ErrFileProjectNotFound) || slices.Contains(racing.log, "set usr_w2 reader") {
			t.Fatalf("refused change = %v, log %v", err, racing.log)
		}
		return
	}
	set, removed := slices.Index(racing.log, "set usr_w2 reader"), slices.Index(racing.log, "remove usr_o")
	if set < 0 || removed < 0 || set > removed {
		t.Fatalf("the role changed after its owner left: %v", racing.log)
	}
}

// blockingUserList is a UserReader whose ListUsers -- the address lookup of an
// invite -- waits until release is closed.
type blockingUserList struct {
	UserReader
	called  chan struct{}
	release chan struct{}
}

func (b *blockingUserList) ListUsers(ctx context.Context) ([]store.User, error) {
	b.called <- struct{}{}
	<-b.release
	return b.UserReader.ListUsers(ctx)
}

// TestInviteAnswersBeforeTheAddressLookup pins the non-enumeration guard: the
// invite's answer goes out before anything looks the address up, so neither
// its body nor its timing can tell an address with an account from one
// without. The lookup (and the mail) run afterwards, in the background.
func TestInviteAnswersBeforeTheAddressLookup(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs")
	users := &blockingUserList{UserReader: e.svc.users, called: make(chan struct{}, 1), release: make(chan struct{})}
	e.svc.users = users
	done := make(chan error, 1)
	go func() {
		_, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "usr_w1@example.test", FileProjectRoleWriter)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		close(users.release)
		t.Fatal("the invite waited for the address lookup")
	}
	select {
	case <-users.called:
	case <-time.After(5 * time.Second):
		t.Fatal("the address was never looked up")
	}
	close(users.release)
	e.svc.fileProjectInviteWG.Wait()
}
