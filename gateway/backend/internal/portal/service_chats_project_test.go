// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/acphub"
	"op-ai-gateway/internal/routing"
	"strings"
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
		if isCreator := who == "usr_w1"; c.IsCreator != isCreator {
			t.Errorf("%s lists is_creator %v, want %v", who, c.IsCreator, isCreator)
		}
		got, err := e.svc.GetChat(e.ctx, chatToken(who), shared.ID)
		if err != nil || got.CanWrite != canWrite || got.IsCreator != (who == "usr_w1") {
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

// TestSharedChatSaveCannotForgeServerKeysByCase: encoding/json matches keys
// case-insensitively and lets the last one win, so a save that hides a forged
// turn_user_id or run_as_token_id behind a case variant -- inside settings or
// in a second, differently cased "settings" member -- must not reach the
// readers: what parseChatDoc + the settings struct and approvalTurnOwner see is
// the stored value, under exactly one canonical key.
func TestSharedChatSaveCannotForgeServerKeysByCase(t *testing.T) {
	// The creator may set the run-as token, so the creator's saves carry the
	// stored one; the forgery they try is the turn.
	cases := []struct {
		name, saver, content string
	}{
		{"turn case variant in settings", "usr_w1", `{"settings":{"run_as_token_id":"tok_w1","turn_user_id":"usr_w2","Turn_User_ID":"usr_w1"},"messages":[]}`},
		{"turn in a second Settings member", "usr_w1", `{"settings":{"turn_user_id":"usr_w2"},"Settings":{"run_as_token_id":"tok_w1","turn_user_id":"usr_w1"},"messages":[]}`},
		{"turn upper-cased throughout", "usr_w1", `{"SETTINGS":{"run_as_token_id":"tok_w1","TURN_USER_ID":"usr_w1"},"messages":[]}`},
		{"turn duplicated canonical key", "usr_w1", `{"settings":{"run_as_token_id":"tok_w1","turn_user_id":"usr_w2","turn_user_id":"usr_w1"},"messages":[]}`},
		{"turn by an escaped key", "usr_w1", `{"settings":{"run_as_token_id":"tok_w1","turn_user_id":"usr_w2","turn\u005fuser_id":"usr_w1"},"messages":[]}`},
		{"run-as case variant in settings", "usr_w2", `{"settings":{"run_as_token_id":"tok_w1","RUN_AS_TOKEN_ID":"tok_w2"},"messages":[]}`},
		{"run-as in a second Settings member", "usr_w2", `{"settings":{"run_as_token_id":"tok_w1"},"Settings":{"Run_As_Token_ID":"tok_w2","turn_user_id":"usr_w2"},"messages":[]}`},
		{"run-as in a SETTINGS member only", "usr_w2", `{"SETTINGS":{"run_as_token_id":"tok_w2"},"messages":[]}`},
		{"settings not an object", "usr_w2", `{"settings":"x","messages":[]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Stored: usr_w1's chat with run-as tok_w1, usr_w2's turn.
			e := newSharedChatEnv(t)
			shared := e.chat("usr_w1", true)
			if _, _, err := e.svc.PrepareChatRun(e.ctx, chatToken("usr_w1"), shared.ID, PrepareRunRequest{
				UserMessage: json.RawMessage(`"first"`), Settings: ChatRunSettings{Model: "m", RunAsTokenID: "tok_w1"},
			}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := e.svc.PrepareChatRun(e.ctx, chatToken("usr_w2"), shared.ID, PrepareRunRequest{
				UserMessage: json.RawMessage(`"second"`), Settings: ChatRunSettings{Model: "m"},
			}); err != nil {
				t.Fatal(err)
			}
			cur, err := e.svc.GetChat(e.ctx, chatToken(tc.saver), shared.ID)
			if err != nil {
				t.Fatal(err)
			}
			base := cur.UpdatedAt.Format(time.RFC3339Nano)
			content := json.RawMessage(tc.content)
			if _, err := e.svc.SaveChat(e.ctx, chatToken(tc.saver), shared.ID, UpdateChatRequest{Content: &content, BaseUpdatedAt: &base}); err != nil {
				t.Fatal(err)
			}
			got := storedChatSettings(t, e, shared.ID)
			if got.TurnUserID != "usr_w2" || got.RunAsTokenID != "tok_w1" {
				t.Fatalf("readers see turn %q, run-as %q; want usr_w2 and tok_w1", got.TurnUserID, got.RunAsTokenID)
			}
			row, err := e.svc.chats.ChatByID(e.ctx, shared.ID)
			if err != nil {
				t.Fatal(err)
			}
			stored, err := e.svc.openChat(row)
			if err != nil {
				t.Fatal(err)
			}
			if owner := approvalTurnOwner(chatMetaOf(row), parseChatDoc(stored).Settings); owner != "usr_w2" {
				t.Fatalf("approvalTurnOwner = %q, want usr_w2", owner)
			}
			assertOneCanonicalKey(t, stored, "settings")
			settings, _ := parseJSONObject(parseChatDoc(stored).Settings)
			for _, key := range []string{"turn_user_id", "run_as_token_id"} {
				assertOneCanonicalKey(t, mustRaw(t, settings), key)
			}
		})
	}
}

// assertOneCanonicalKey fails unless the object raw has exactly one member
// whose key folds to key, and that member is spelled key.
func assertOneCanonicalKey(t *testing.T, raw json.RawMessage, key string) {
	t.Helper()
	obj, ok := parseJSONObject(raw)
	if !ok {
		t.Fatalf("not an object: %s", raw)
	}
	var found []string
	for _, f := range obj {
		if strings.EqualFold(f.key, key) {
			found = append(found, f.key)
		}
	}
	if len(found) != 1 || found[0] != key {
		t.Fatalf("keys folding to %q = %q in %s, want exactly one canonical", key, found, raw)
	}
}

func mustRaw(t *testing.T, obj jsonObject) json.RawMessage {
	t.Helper()
	raw, err := obj.marshal()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestPinServerSettingsKeepsCleanContent: content whose settings already show
// the stored values under their canonical keys comes back byte for byte, and
// content that is no JSON object is left alone.
func TestPinServerSettingsKeepsCleanContent(t *testing.T) {
	stored := json.RawMessage(`{"settings":{"turn_user_id":"usr_w2","run_as_token_id":"tok_w1","agent_session_id":"ses_1","agent_template_id":"tpl"},"messages":[]}`)
	for _, tc := range []struct {
		content string
		creator bool
	}{
		{`{"messages":[{"id":"m"}],  "settings":{"model":"m", "turn_user_id":"usr_w2","run_as_token_id":"tok_w1","agent_session_id":"ses_1","agent_template_id":"tpl"}}`, false},
		{`{"settings":{"turn_user_id":"usr_w2","run_as_token_id":"tok_other","agent_session_id":"ses_1","agent_template_id":"tpl"},"messages":[]}`, true},
		{`["not","an","object"]`, false},
	} {
		if got := pinServerSettings(json.RawMessage(tc.content), stored, chatSaver{creator: tc.creator}); string(got) != tc.content {
			t.Errorf("pinServerSettings(%s) = %s, want it unchanged", tc.content, got)
		}
	}
	// A case-variant agent binding is dropped too: the readers see the stored
	// session, never the client's.
	forged := json.RawMessage(`{"settings":{"turn_user_id":"usr_w2","run_as_token_id":"tok_w1","agent_session_id":"ses_1","Agent_Session_ID":"ses_x","agent_template_id":"tpl"},"messages":[]}`)
	var st ChatRunSettings
	if err := json.Unmarshal(parseChatDoc(pinServerSettings(forged, stored, chatSaver{})).Settings, &st); err != nil {
		t.Fatal(err)
	}
	if st.AgentSessionID != "ses_1" {
		t.Fatalf("agent_session_id = %q, want the stored ses_1", st.AgentSessionID)
	}
}

// TestAgentSessionLosesSharedChatWithMembership: the ACP side of a shared
// project chat follows the session user's current membership -- the load
// replay needs read access, the hub's writes (append, checkpoint, commit,
// interrupt) need write access. A creator removed from the project, or
// demoted to reader, whose agent session still runs, neither replays the
// transcript nor appends to it.
func TestAgentSessionLosesSharedChatWithMembership(t *testing.T) {
	e := newSharedChatEnv(t)
	shared := e.chat("usr_w1", true)
	sess := routing.AgentSession{ID: "ses_1", UserID: "usr_w1", ChatID: shared.ID}
	turn := acphub.ChatMessage{Role: acphub.RoleUser}
	if err := e.svc.AgentChatAppendTurn(e.ctx, shared.ID, turn); err != nil {
		t.Fatalf("the creator's session appends: %v", err)
	}
	if msgs, err := e.svc.AgentChatMessages(e.ctx, sess); err != nil || len(msgs) != 1 {
		t.Fatalf("the creator's replay = %d messages, %v; want 1", len(msgs), err)
	}

	if _, err := e.svc.SetFileProjectMemberRole(e.ctx, "usr_o", e.project.ID, "usr_w1", FileProjectRoleReader); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.AgentChatAppendTurn(e.ctx, shared.ID, turn); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("a demoted creator's session appends: %v, want ErrPrincipalForbidden", err)
	}
	if err := e.svc.AgentChatMarkInterrupted(e.ctx, shared.ID); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("a demoted creator's session marks interrupted: %v, want ErrPrincipalForbidden", err)
	}
	if msgs, err := e.svc.AgentChatMessages(e.ctx, sess); err != nil || len(msgs) != 1 {
		t.Fatalf("a reader's replay = %d messages, %v; want 1 (read stays)", len(msgs), err)
	}

	if err := e.svc.RemoveFileProjectMember(e.ctx, "usr_o", e.project.ID, "usr_w1"); err != nil {
		t.Fatal(err)
	}
	if msgs, err := e.svc.AgentChatMessages(e.ctx, sess); err != nil || msgs != nil {
		t.Fatalf("a removed creator's replay = %d messages, %v; want none", len(msgs), err)
	}
	if err := e.svc.AgentChatAppendTurn(e.ctx, shared.ID, turn); !errors.Is(err, ErrChatNotFound) {
		t.Fatalf("a removed creator's session appends: %v, want ErrChatNotFound", err)
	}
	if msgs, err := e.svc.AgentChatMessages(e.ctx, routing.AgentSession{UserID: "usr_w2", ChatID: shared.ID}); err != nil || len(msgs) != 1 {
		t.Fatalf("a writer's replay = %d messages, %v; the transcript must be unchanged", len(msgs), err)
	}
}

// TestDemotedCreatorCannotDeleteSharedChat: deleting a project chat needs
// write access as well as being its creator.
func TestDemotedCreatorCannotDeleteSharedChat(t *testing.T) {
	e := newSharedChatEnv(t)
	shared := e.chat("usr_w1", true)
	if _, err := e.svc.SetFileProjectMemberRole(e.ctx, "usr_o", e.project.ID, "usr_w1", FileProjectRoleReader); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteChat(e.ctx, chatToken("usr_w1"), shared.ID); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("a demoted creator DeleteChat = %v, want ErrPrincipalForbidden", err)
	}
	if _, err := e.svc.GetChat(e.ctx, chatToken("usr_w2"), shared.ID); err != nil {
		t.Fatalf("the chat is gone after a refused delete: %v", err)
	}
}

// TestSharedChatAlwaysAllowIsPerMember: in a project chat "always allow" is
// each member's own. One member's allow never runs another member's tool calls
// unasked, and no member's send, save or approval answer adds or removes
// anyone but themself.
func TestSharedChatAlwaysAllowIsPerMember(t *testing.T) {
	e := newSharedChatEnv(t)
	shared := e.chat("usr_w1", true)
	on, off := true, false
	send := func(who string, allow *bool) ChatRunSettings {
		t.Helper()
		_, settings, err := e.svc.PrepareChatRun(e.ctx, chatToken(who), shared.ID, PrepareRunRequest{
			UserMessage: json.RawMessage(`"turn"`), Settings: ChatRunSettings{Model: "m", ToolsAlwaysAllow: allow},
		})
		if err != nil {
			t.Fatal(err)
		}
		return settings
	}
	save := func(who, content string) {
		t.Helper()
		cur, err := e.svc.GetChat(e.ctx, chatToken(who), shared.ID)
		if err != nil {
			t.Fatal(err)
		}
		base := cur.UpdatedAt.Format(time.RFC3339Nano)
		raw := json.RawMessage(content)
		if _, err := e.svc.SaveChat(e.ctx, chatToken(who), shared.ID, UpdateChatRequest{Content: &raw, BaseUpdatedAt: &base}); err != nil {
			t.Fatal(err)
		}
	}
	users := func() string {
		t.Helper()
		got := storedChatSettings(t, e, shared.ID)
		if got.ToolsAlwaysAllow != nil {
			t.Fatalf("a project chat stored the chat-wide flag: %+v", got)
		}
		return strings.Join(got.ToolsAlwaysAllowUsers, ",")
	}

	if s := send("usr_w1", &on); !s.AlwaysAllowsTools() {
		t.Fatalf("usr_w1 allowed tools, but its own turn asks: %+v", s)
	}
	if s := send("usr_w2", nil); s.AlwaysAllowsTools() {
		t.Fatalf("usr_w1's allow runs usr_w2's turn unasked: %+v", s)
	}
	if got := users(); got != "usr_w1" {
		t.Fatalf("allowed members %q, want usr_w1", got)
	}
	// usr_w2 cannot set usr_w1's flag, nor clear it, by a save.
	save("usr_w2", `{"settings":{"model":"m","tools_always_allow_users":["usr_w2"]},"messages":[]}`)
	if got := users(); got != "usr_w1" {
		t.Fatalf("after usr_w2's forged save: %q, want usr_w1 only", got)
	}
	save("usr_w2", `{"settings":{"model":"m","Tools_Always_Allow_Users":[],"tools_always_allow":true},"messages":[]}`)
	if got := users(); got != "usr_w1,usr_w2" {
		t.Fatalf("after usr_w2 allowed for itself: %q, want usr_w1,usr_w2", got)
	}
	// usr_w1's save without the flag clears usr_w1 alone.
	save("usr_w1", `{"settings":{"model":"m","tools_always_allow_users":["usr_w1","usr_w2"]},"messages":[]}`)
	if got := users(); got != "usr_w2" {
		t.Fatalf("after usr_w1's save without the flag: %q, want usr_w2", got)
	}
	if s := send("usr_w1", nil); s.AlwaysAllowsTools() {
		t.Fatalf("usr_w2's allow runs usr_w1's turn unasked: %+v", s)
	}
	if s := send("usr_w2", &off); s.AlwaysAllowsTools() || users() != "" {
		t.Fatalf("usr_w2 turned its allow off: %+v, members %q", s, users())
	}

	// An approval answer's always_allow_chat is the answering member's own.
	stored := storedChatSettings(t, e, shared.ID) // usr_w2's turn
	waiting := json.RawMessage(`{"settings":` + mustMarshal(t, stored) + `,"messages":[` +
		`{"id":"u","role":"user","content":"turn"},` +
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
	run, err := e.svc.PrepareChatApprovalRun(e.ctx, chatToken("usr_w2"), shared.ID, ChatApprovalRequest{
		Decisions: []ChatApprovalDecision{{CallID: "c1", Allow: true}}, AlwaysAllowChat: &on,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !run.Settings.AlwaysAllowsTools() || users() != "usr_w2" {
		t.Fatalf("approval answer's allow: run %+v, members %q, want usr_w2", run.Settings, users())
	}
}
