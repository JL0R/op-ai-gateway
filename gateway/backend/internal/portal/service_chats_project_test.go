// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// sharedChatEnv is a project env with project "Team": usr_o owns it, usr_w1 and
// usr_w2 write, usr_r reads; usr_s is no member.
type sharedChatEnv struct {
	*projEnv
	project FileProjectDTO
}

func newSharedChatEnv(t *testing.T) sharedChatEnv {
	t.Helper()
	e := newProjEnv(t)
	p := e.project("usr_o", "Team", [2]string{"usr_w1", FileProjectRoleWriter}, [2]string{"usr_w2", FileProjectRoleWriter}, [2]string{"usr_r", FileProjectRoleReader})
	return sharedChatEnv{projEnv: e, project: p}
}

// chat creates a project chat of the env's project as creator.
func (e sharedChatEnv) chat(creator string, shared bool) ChatDTO {
	e.t.Helper()
	dto, err := e.svc.CreateChat(e.ctx, chatToken(creator), CreateChatRequest{
		Title: "plan", Content: json.RawMessage(`{"settings":{},"messages":[]}`), ProjectID: e.project.ID, Shared: shared,
	})
	if err != nil {
		e.t.Fatalf("create project chat as %s: %v", creator, err)
	}
	return dto
}

func listedChat(t *testing.T, e sharedChatEnv, userID, chatID string) (ChatSummaryDTO, bool) {
	t.Helper()
	list, err := e.svc.ListChats(e.ctx, chatToken(userID))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range list {
		if c.ID == chatID {
			return c, true
		}
	}
	return ChatSummaryDTO{}, false
}

// TestPrivateProjectChatInvisibleToMembers: a private project chat is its
// creator's alone -- no other member, not the project owner, not an admin, and
// not its own creator after leaving the project sees it, in the list or by id.
func TestPrivateProjectChatInvisibleToMembers(t *testing.T) {
	e := newSharedChatEnv(t)
	e.createUser("usr_admin", "admin")
	private := e.chat("usr_w1", false)
	if private.ProjectID != e.project.ID || private.Shared || !private.CanWrite {
		t.Fatalf("created = %+v", private)
	}
	if _, ok := listedChat(t, e, "usr_w1", private.ID); !ok {
		t.Fatal("the creator does not see their private project chat")
	}
	for _, who := range []string{"usr_o", "usr_w2", "usr_r", "usr_s", "usr_admin"} {
		if _, ok := listedChat(t, e, who, private.ID); ok {
			t.Errorf("%s lists the private chat", who)
		}
		if _, err := e.svc.GetChat(e.ctx, chatToken(who), private.ID); !errors.Is(err, ErrChatNotFound) {
			t.Errorf("%s GetChat = %v, want ErrChatNotFound", who, err)
		}
	}
	if err := e.svc.RemoveFileProjectMember(e.ctx, "usr_o", e.project.ID, "usr_w1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := listedChat(t, e, "usr_w1", private.ID); ok {
		t.Fatal("a removed creator still lists their private project chat")
	}
	if _, err := e.svc.GetChat(e.ctx, chatToken("usr_w1"), private.ID); !errors.Is(err, ErrChatNotFound) {
		t.Fatalf("a removed creator GetChat = %v, want ErrChatNotFound", err)
	}
}

// TestSharedChatVisibleToEveryMemberReadersReadOnly: a shared chat is listed
// for every member with the caller's can_write and the creator's name; a reader
// gets it but writes nothing; a stranger and an admin see nothing. A creator
// who left keeps the chat with the project: creator_name "" and former_member.
func TestSharedChatVisibleToEveryMemberReadersReadOnly(t *testing.T) {
	e := newSharedChatEnv(t)
	e.createUser("usr_admin", "admin")
	shared := e.chat("usr_w1", true)
	for who, canWrite := range map[string]bool{"usr_o": true, "usr_w1": true, "usr_w2": true, "usr_r": false} {
		c, ok := listedChat(t, e, who, shared.ID)
		if !ok || c.ProjectID != e.project.ID || !c.Shared || c.CanWrite != canWrite || c.CreatorName != "usr_w1" || c.FormerMember {
			t.Errorf("%s lists %+v (listed %v), want shared, can_write %v, creator usr_w1", who, c, ok, canWrite)
		}
		got, err := e.svc.GetChat(e.ctx, chatToken(who), shared.ID)
		if err != nil || got.CanWrite != canWrite {
			t.Errorf("%s GetChat = %+v, %v", who, got, err)
		}
	}
	for _, who := range []string{"usr_s", "usr_admin"} {
		if _, ok := listedChat(t, e, who, shared.ID); ok {
			t.Errorf("%s lists the shared chat", who)
		}
		if _, err := e.svc.GetChat(e.ctx, chatToken(who), shared.ID); !errors.Is(err, ErrChatNotFound) {
			t.Errorf("%s GetChat = %v, want ErrChatNotFound", who, err)
		}
	}
	base := shared.UpdatedAt.Format(time.RFC3339Nano)
	content := json.RawMessage(`{"settings":{},"messages":[{"id":"m","role":"user","content":"x"}]}`)
	if _, err := e.svc.SaveChat(e.ctx, chatToken("usr_r"), shared.ID, UpdateChatRequest{Content: &content, BaseUpdatedAt: &base}); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("reader SaveChat = %v, want ErrPrincipalForbidden", err)
	}
	if _, _, err := e.svc.PrepareChatRun(e.ctx, chatToken("usr_r"), shared.ID, PrepareRunRequest{UserMessage: json.RawMessage(`"hi"`)}); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("reader PrepareChatRun = %v, want ErrPrincipalForbidden", err)
	}
	if err := e.svc.DeleteChat(e.ctx, chatToken("usr_w2"), shared.ID); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("another writer DeleteChat = %v, want ErrPrincipalForbidden", err)
	}

	if err := e.svc.RemoveFileProjectMember(e.ctx, "usr_o", e.project.ID, "usr_w1"); err != nil {
		t.Fatal(err)
	}
	c, ok := listedChat(t, e, "usr_w2", shared.ID)
	if !ok || c.CreatorName != "" || !c.FormerMember {
		t.Fatalf("after the creator left: %+v (listed %v), want creator_name \"\" and former_member", c, ok)
	}
	if _, ok := listedChat(t, e, "usr_w1", shared.ID); ok {
		t.Fatal("the removed creator still lists the shared chat")
	}
	if _, err := e.svc.GetChat(e.ctx, chatToken("usr_w1"), shared.ID); !errors.Is(err, ErrChatNotFound) {
		t.Fatalf("the removed creator GetChat = %v, want ErrChatNotFound", err)
	}
}

// TestCreateProjectChatNeedsWriter: a reader cannot start a project chat and a
// stranger answers like an unknown project.
func TestCreateProjectChatNeedsWriter(t *testing.T) {
	e := newSharedChatEnv(t)
	req := CreateChatRequest{ProjectID: e.project.ID, Shared: true}
	if _, err := e.svc.CreateChat(e.ctx, chatToken("usr_r"), req); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("reader create = %v, want ErrPrincipalForbidden", err)
	}
	if _, err := e.svc.CreateChat(e.ctx, chatToken("usr_s"), req); !errors.Is(err, ErrFileProjectNotFound) {
		t.Fatalf("stranger create = %v, want ErrFileProjectNotFound", err)
	}
	row, err := e.projEnv.svc.chats.ChatMetaByID(e.ctx, e.chat("usr_o", true).ID)
	if err != nil || row.UserID != "usr_o" || row.CreatorUserID != "usr_o" || !row.Shared || row.ProjectID != e.project.ID {
		t.Fatalf("stored owner chat = %+v, %v", row, err)
	}
	personal, err := e.svc.CreateChat(e.ctx, chatToken("usr_o"), CreateChatRequest{Shared: true})
	if err != nil || personal.Shared || personal.ProjectID != "" {
		t.Fatalf("shared without a project = %+v, %v; want a plain personal chat", personal, err)
	}
}

// TestSharedSaveNeedsCurrentBase: a save of a shared chat must name the stored
// updated_at -- a missing or an older base is chat.stale, so a member's change
// is never silently overwritten; an unreadable base is invalid. A personal
// chat saves without one, as before.
func TestSharedSaveNeedsCurrentBase(t *testing.T) {
	e := newSharedChatEnv(t)
	shared := e.chat("usr_w1", true)
	content := json.RawMessage(`{"settings":{},"messages":[{"id":"m1","role":"user","content":"one"}]}`)
	if _, err := e.svc.SaveChat(e.ctx, chatToken("usr_w2"), shared.ID, UpdateChatRequest{Content: &content}); !errors.Is(err, ErrChatStale) {
		t.Fatalf("save without a base = %v, want ErrChatStale", err)
	}
	bad := "yesterday"
	if _, err := e.svc.SaveChat(e.ctx, chatToken("usr_w2"), shared.ID, UpdateChatRequest{Content: &content, BaseUpdatedAt: &bad}); !errors.Is(err, ErrChatBaseInvalid) {
		t.Fatalf("save with an unreadable base = %v, want ErrChatBaseInvalid", err)
	}
	base := shared.UpdatedAt.Format(time.RFC3339Nano)
	e.advance(time.Second)
	saved, err := e.svc.SaveChat(e.ctx, chatToken("usr_w2"), shared.ID, UpdateChatRequest{Content: &content, BaseUpdatedAt: &base})
	if err != nil {
		t.Fatalf("save on the current base: %v", err)
	}
	other := json.RawMessage(`{"settings":{},"messages":[{"id":"m2","role":"user","content":"two"}]}`)
	e.advance(time.Second)
	if _, err := e.svc.SaveChat(e.ctx, chatToken("usr_w1"), shared.ID, UpdateChatRequest{Content: &other, BaseUpdatedAt: &base}); !errors.Is(err, ErrChatStale) {
		t.Fatalf("save on the older base = %v, want ErrChatStale", err)
	}
	got, err := e.svc.GetChat(e.ctx, chatToken("usr_o"), shared.ID)
	if err != nil || string(got.Content) != string(content) {
		t.Fatalf("stored content = %s, %v; want the first save's", got.Content, err)
	}
	next := saved.UpdatedAt.Format(time.RFC3339Nano)
	if _, err := e.svc.SaveChat(e.ctx, chatToken("usr_w1"), shared.ID, UpdateChatRequest{Content: &other, BaseUpdatedAt: &next}); err != nil {
		t.Fatalf("save on the echoed base: %v", err)
	}

	private := e.chat("usr_w1", false)
	if _, err := e.svc.SaveChat(e.ctx, chatToken("usr_w1"), private.ID, UpdateChatRequest{Content: &content}); err != nil {
		t.Fatalf("private project chat save without a base: %v", err)
	}
	personal, err := e.svc.CreateChat(e.ctx, chatToken("usr_w1"), CreateChatRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.SaveChat(e.ctx, chatToken("usr_w1"), personal.ID, UpdateChatRequest{Content: &content}); err != nil {
		t.Fatalf("personal chat save without a base: %v", err)
	}
}

// TestCheckChatBaseComparesAtStoredPrecision: the base matches the stored
// updated_at at microseconds (PostgreSQL's precision), whichever of the two
// carries more digits.
func TestCheckChatBaseComparesAtStoredPrecision(t *testing.T) {
	stored := time.Date(2026, 12, 24, 10, 0, 0, 123456000, time.UTC)
	for base, want := range map[string]error{
		"2026-12-24T10:00:00.123456789Z":      nil,
		"2026-12-24T10:00:00.123456Z":         nil,
		"2026-12-24T11:00:00.123456789+01:00": nil,
		"2026-12-24T10:00:00.123457Z":         ErrChatStale,
		"2026-12-24 10:00:00":                 ErrChatBaseInvalid,
	} {
		if err := checkChatBase(&base, stored); !errors.Is(err, want) {
			t.Errorf("base %s = %v, want %v", base, err, want)
		}
	}
	if err := checkChatBase(nil, stored); !errors.Is(err, ErrChatStale) {
		t.Errorf("no base = %v, want ErrChatStale", err)
	}
}

// TestSharedChatTurnIsTheWritersOwn: a turn in a shared chat runs as the member
// who writes it -- the creator's run-as token is not handed to another member's
// run, yet stays stored for the creator -- and the waiting approvals of that
// turn are its writer's: another writer and a reader are refused.
func TestSharedChatTurnIsTheWritersOwn(t *testing.T) {
	e := newSharedChatEnv(t)
	shared := e.chat("usr_w1", true)
	_, settings, err := e.svc.PrepareChatRun(e.ctx, chatToken("usr_w1"), shared.ID, PrepareRunRequest{
		UserMessage: json.RawMessage(`"first"`), Settings: ChatRunSettings{Model: "m", RunAsTokenID: "tok_w1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if settings.TurnUserID != "usr_w1" {
		t.Fatalf("creator's turn settings = %+v", settings)
	}
	_, settings, err = e.svc.PrepareChatRun(e.ctx, chatToken("usr_w2"), shared.ID, PrepareRunRequest{
		UserMessage: json.RawMessage(`"second"`), Settings: ChatRunSettings{Model: "m", RunAsTokenID: "tok_forged", TurnUserID: "usr_w1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if settings.RunAsTokenID != "" || settings.TurnUserID != "usr_w2" {
		t.Fatalf("another member's turn runs with run-as %q as %q, want none as usr_w2", settings.RunAsTokenID, settings.TurnUserID)
	}
	stored := storedChatSettings(t, e, shared.ID)
	if stored.RunAsTokenID != "tok_w1" || stored.TurnUserID != "usr_w2" {
		t.Fatalf("stored settings = %+v, want the creator's token kept and the turn usr_w2's", stored)
	}

	// The turn waits for an approval: only usr_w2 answers it.
	waiting := json.RawMessage(`{"settings":` + mustMarshal(t, stored) + `,"messages":[` +
		`{"id":"u","role":"user","content":"second"},` +
		`{"id":"a","role":"assistant","content":"","status":"awaiting_approval","pending_approval":["c1"],` +
		`"tool_calls":[{"id":"c1","name":"files_write","arguments":"{}"}]}]}`)
	row, err := e.svc.chats.ChatByID(e.ctx, shared.ID)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := e.svc.sealedChatUpdate(row, row.Title, waiting)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.chats.UpdateChat(e.ctx, updated); err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{"usr_w1", "usr_o", "usr_r"} {
		if _, err := e.svc.ChatPendingApproval(e.ctx, chatToken(who), shared.ID); !errors.Is(err, ErrPrincipalForbidden) {
			t.Errorf("%s ChatPendingApproval = %v, want ErrPrincipalForbidden", who, err)
		}
		req := ChatApprovalRequest{Decisions: []ChatApprovalDecision{{CallID: "c1", Allow: true}}}
		if _, err := e.svc.PrepareChatApprovalRun(e.ctx, chatToken(who), shared.ID, req); !errors.Is(err, ErrPrincipalForbidden) {
			t.Errorf("%s PrepareChatApprovalRun = %v, want ErrPrincipalForbidden", who, err)
		}
	}
	pending, err := e.svc.ChatPendingApproval(e.ctx, chatToken("usr_w2"), shared.ID)
	if err != nil || len(pending) != 1 || pending[0] != "c1" {
		t.Fatalf("the turn's writer ChatPendingApproval = %v, %v", pending, err)
	}

	// A save keeps the server-owned keys: no member re-assigns the turn, and
	// another member does not swap the creator's run-as token.
	cur, err := e.svc.GetChat(e.ctx, chatToken("usr_w1"), shared.ID)
	if err != nil {
		t.Fatal(err)
	}
	base := cur.UpdatedAt.Format(time.RFC3339Nano)
	forged := json.RawMessage(`{"settings":{"model":"m","turn_user_id":"usr_w1","run_as_token_id":"tok_w2"},"messages":[]}`)
	if _, err := e.svc.SaveChat(e.ctx, chatToken("usr_w2"), shared.ID, UpdateChatRequest{Content: &forged, BaseUpdatedAt: &base}); err != nil {
		t.Fatal(err)
	}
	if got := storedChatSettings(t, e, shared.ID); got.TurnUserID != "usr_w2" || got.RunAsTokenID != "tok_w1" {
		t.Fatalf("after a forged save: %+v, want turn usr_w2 and run-as tok_w1 kept", got)
	}
}

func storedChatSettings(t *testing.T, e sharedChatEnv, chatID string) ChatRunSettings {
	t.Helper()
	row, err := e.svc.chats.ChatByID(e.ctx, chatID)
	if err != nil {
		t.Fatal(err)
	}
	content, err := e.svc.openChat(row)
	if err != nil {
		t.Fatal(err)
	}
	var st ChatRunSettings
	if err := json.Unmarshal(parseChatDoc(content).Settings, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func mustMarshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestPersonalChatSettingsCarryNoTurn: a personal chat never stores a turn
// owner, not even one a client sends.
func TestPersonalChatSettingsCarryNoTurn(t *testing.T) {
	e := newSharedChatEnv(t)
	chat, err := e.svc.CreateChat(e.ctx, chatToken("usr_o"), CreateChatRequest{Content: json.RawMessage(`{"settings":{"turn_user_id":"usr_x"},"messages":[]}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.svc.PrepareChatRun(e.ctx, chatToken("usr_o"), chat.ID, PrepareRunRequest{
		UserMessage: json.RawMessage(`"hi"`), Settings: ChatRunSettings{Model: "m", TurnUserID: "usr_x"},
	}); err != nil {
		t.Fatal(err)
	}
	if got := storedChatSettings(t, e, chat.ID); got.TurnUserID != "" {
		t.Fatalf("personal chat stored turn %q", got.TurnUserID)
	}
}
