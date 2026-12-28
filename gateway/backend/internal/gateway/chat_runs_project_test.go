// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/files"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// meRootsPortal is the real portal service, except that the file roots of a
// call are just /me, whose area is the calling user's own ("far_me_<user>"),
// and every user the roots were asked for is recorded.
type meRootsPortal struct {
	portal.API
	mu    sync.Mutex
	users []string
}

func (p *meRootsPortal) FileRoots(_ context.Context, userID, _ string) ([]portal.AreaRoot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.users = append(p.users, userID)
	return []portal.AreaRoot{{Path: "/me", Scope: portal.AreaScopeAll, AreaID: "far_me_" + userID, Writable: true}}, nil
}

func (p *meRootsPortal) askedFor() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.users)
}

// perAreaFS holds one text file per area and records who read which area.
type perAreaFS struct {
	files.FS
	content map[string]string // area id -> the content of /a.txt
	mu      sync.Mutex
	reads   []string // caller user id + " " + area id
}

func (f *perAreaFS) note(ctx context.Context, areaID string) {
	c, _ := ctx.Value(areaCallerKey{}).(portal.AreaCaller)
	f.mu.Lock()
	f.reads = append(f.reads, c.UserID+" "+areaID)
	f.mu.Unlock()
}

func (f *perAreaFS) file(areaID, path string) ([]byte, areas.Node, error) {
	text, ok := f.content[areaID]
	if !ok || path != "/a.txt" {
		return nil, areas.Node{}, areas.ErrNotFound
	}
	return []byte(text), areas.Node{Path: path, Type: "file", Size: int64(len(text)), VersionID: "v1"}, nil
}

func (f *perAreaFS) ReadRange(ctx context.Context, areaID, path string, off, n int64) ([]byte, areas.Node, error) {
	f.note(ctx, areaID)
	data, node, err := f.file(areaID, path)
	if err != nil {
		return nil, node, err
	}
	end := min(off+n, int64(len(data)))
	return data[min(off, end):end], node, nil
}

func (f *perAreaFS) Open(ctx context.Context, areaID, path string) (io.ReadCloser, areas.Node, error) {
	f.note(ctx, areaID)
	data, node, err := f.file(areaID, path)
	if err != nil {
		return nil, node, err
	}
	return io.NopCloser(bytes.NewReader(data)), node, nil
}

func (f *perAreaFS) readLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reads)
}

// sharedRunEnv is a run test server with a file project "Team": usr_a owns it
// and creates the chats, usr_b writes, usr_r reads, usr_s is no member. Each
// has a bearer token "<id>-secret" (gateway:use, every MCP server). The files
// MCP server (slug files, approval auto) is granted to usr_a and usr_b and
// serves /me from fs.
type sharedRunEnv struct {
	srv      *Server
	svc      *portal.Service
	roots    *meRootsPortal
	fs       *perAreaFS
	stub     *hostedStub
	project  string
	files    routing.McpServer
	settings portal.SystemSettingsStore
}

var sharedRunUsers = []string{"usr_a", "usr_b", "usr_r", "usr_s"}

func newSharedRunEnv(t *testing.T, script func(n int, req inference.Request) provider.Response) *sharedRunEnv {
	t.Helper()
	ctx := context.Background()
	cipher, err := capture.New(testCaptureKey)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	tokens := auth.NewTokenStore()
	directory := portal.NewMemoryDirectory(auth.NewTokenStore())
	for _, id := range sharedRunUsers {
		tokens.AddPlainToken(auth.Token{ID: "tok_" + id, UserID: id, Name: id, Active: true, Scopes: []string{"gateway:use"}, McpAccess: auth.McpAccessAll}, id+"-secret")
		directory.AddUser(store.User{
			ID: id, Email: id + "@example.test", DisplayName: id, Role: "user", Status: store.UserStatusActive,
			PreferredLanguage: "de", CreatedAt: now, UpdatedAt: now,
		})
	}
	settings := portal.NewMemorySystemSettings()
	for k, v := range map[string]string{"files_enabled": "true", "storage_enabled": "true"} {
		if err := settings.SetSystemSetting(ctx, k, v, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	recorder := usage.NewRecorder()
	routeStore := routing.NewMemoryStore()
	seedGatewayTestRoutes(routeStore, now)
	chats := store.NewMemoryChatStore(0)
	projects := store.NewMemoryFileProjectStore(chats)
	svc := portal.NewService(portal.ServiceDeps{
		Users: directory, Tokens: directory, Usage: recorder, Routes: routeStore, SystemSettings: settings,
		ModelLister: provider.NewMock(), Chats: chats, FileProjects: projects, Cipher: cipher,
	})
	e := &sharedRunEnv{svc: svc, roots: &meRootsPortal{API: svc}, stub: &hostedStub{script: script}, settings: settings}
	e.fs = &perAreaFS{content: map[string]string{"far_me_usr_a": "A's notes", "far_me_usr_b": "B's notes"}}
	e.srv = New(ServerDeps{
		Tokens: tokens, Usage: recorder, Provider: e.stub, Routes: routeStore, Portal: e.roots,
		Captures: &fakeCaptureStore{}, Cipher: cipher, InternalAuthSecret: "test-internal-secret",
		Users: directory, ChatRuns: NewChatRunRegistry(5),
	})
	ts := httptest.NewServer(e.srv)
	t.Cleanup(ts.Close)
	e.srv.selfBaseURL = ts.URL

	e.files = routing.McpServer{ID: "srv_files", Slug: "files", Name: "files", Kind: mcpconf.KindFiles, Enabled: true}
	dir := &chatToolDir{granted: map[string][]routing.McpServer{"usr_a": {e.files}, "usr_b": {e.files}}, selected: map[string][]string{}}
	g, err := mcpgw.New(mcpgw.Options{
		Directory: dir, Calls: &hostedCalls{},
		Builtins: map[string]mcpgw.Builtin{mcpconf.KindFiles: files.New(&fileService{s: e.srv, fs: e.fs}, files.Options{})},
		Settings: func(routing.McpServer) (int, string) { return 1000, mcpconf.ApprovalAuto },
	})
	if err != nil {
		t.Fatal(err)
	}
	e.srv.mcp, e.srv.mcpDirectory = g, dir

	p, err := svc.CreateFileProject(ctx, "usr_a", "Team")
	if err != nil {
		t.Fatal(err)
	}
	for id, role := range map[string]string{"usr_b": portal.FileProjectRoleWriter, "usr_r": portal.FileProjectRoleReader} {
		if err := projects.SetFileProjectMember(ctx, store.FileProjectMember{ProjectID: p.ID, UserID: id, Role: role, JoinedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	e.project = p.ID
	return e
}

// chat creates a project chat as usr_a with the given stored settings.
func (e *sharedRunEnv) chat(t *testing.T, shared bool, settings string) string {
	t.Helper()
	dto, err := e.svc.CreateChat(context.Background(), auth.Token{UserID: "usr_a", Scopes: []string{"gateway:use"}}, portal.CreateChatRequest{
		Title: "plan", Content: json.RawMessage(`{"settings":` + settings + `,"messages":[]}`), ProjectID: e.project, Shared: shared,
	})
	if err != nil {
		t.Fatal(err)
	}
	return dto.ID
}

// do sends method path (body JSON, "" for none) as userID's bearer token.
func (e *sharedRunEnv) do(t *testing.T, userID, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	authBearer(r, userID+"-secret")
	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, r)
	return w
}

func wantCode(t *testing.T, what string, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rec.Code != status || (code != "" && errorCode(t, rec) != code) {
		t.Fatalf("%s = %d %s, want %d %s", what, rec.Code, rec.Body.String(), status, code)
	}
}

func startedRunID(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var res startRunResponse
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &res) != nil {
		t.Fatalf("run start = %d %s", rec.Code, rec.Body.String())
	}
	return res.RunID
}

// TestSharedChatTurnSeesOnlyWritersMe: creator A and writer B each have
// /me/a.txt with different content. B's turn in A's shared chat -- whose stored
// settings carry A's run-as token -- reads B's file as B: the roots are computed
// for B and the area is read as B, never as A.
func TestSharedChatTurnSeesOnlyWritersMe(t *testing.T) {
	e := newSharedRunEnv(t, func(n int, _ inference.Request) provider.Response {
		if n == 0 {
			return provider.Response{Text: "reading", ToolCalls: []inference.ToolCall{{Name: "files_read", Arguments: `{"path":"/me/a.txt"}`}}}
		}
		return provider.Response{Text: "done"}
	})
	chatID := e.chat(t, true, `{"run_as_token_id":"tok_usr_a"}`)
	body := `{"user_message":"what is in my notes?","settings":{"model":"qwen-coder","run_as_token_id":"tok_usr_a","mcp_server_ids":["srv_files"]}}`
	runID := startedRunID(t, e.do(t, "usr_b", http.MethodPost, "/api/portal/chats/"+chatID+"/runs", body))
	run := e.srv.ChatRuns.GetByID(runID)
	waitFor(t, func() bool { return run.statusValue() != "running" })
	if got := run.statusValue(); got != "completed" {
		t.Fatalf("B's turn ended %q (%q)", got, runError(t, run))
	}
	if run.UserID != "usr_b" {
		t.Fatalf("the run belongs to %q, want usr_b", run.UserID)
	}
	if asked := e.roots.askedFor(); len(asked) == 0 || slices.ContainsFunc(asked, func(u string) bool { return u != "usr_b" }) {
		t.Fatalf("roots were computed for %v, want usr_b only", asked)
	}
	if reads := e.fs.readLog(); len(reads) == 0 || slices.ContainsFunc(reads, func(r string) bool { return r != "usr_b far_me_usr_b" }) {
		t.Fatalf("reads = %v, want B's own area read as B", reads)
	}
	got := e.do(t, "usr_a", http.MethodGet, "/api/portal/chats/"+chatID, "")
	if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "B's notes") || strings.Contains(got.Body.String(), "A's notes") {
		t.Fatalf("the transcript A reads = %d %s, want B's file content and not A's", got.Code, got.Body.String())
	}
}

// TestTurnLockIsPerChat: while A's run is active in a shared chat, B's start
// is 409 portal.chat_run_active, and so is a PUT; B's own runs elsewhere are
// unaffected.
func TestTurnLockIsPerChat(t *testing.T) {
	e := newSharedRunEnv(t, func(int, inference.Request) provider.Response { return provider.Response{Text: "ok"} })
	chatID := e.chat(t, true, `{}`)
	run, err := e.srv.ChatRuns.start("usr_a", chatID)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"user_message":"hi","settings":{"model":"qwen-coder"}}`
	wantCode(t, "B's start during A's run", e.do(t, "usr_b", http.MethodPost, "/api/portal/chats/"+chatID+"/runs", body), http.StatusConflict, "portal.chat_run_active")
	wantCode(t, "A's own second start", e.do(t, "usr_a", http.MethodPost, "/api/portal/chats/"+chatID+"/runs", body), http.StatusConflict, "portal.chat_run_active")
	wantCode(t, "B's save during A's run", e.do(t, "usr_b", http.MethodPut, "/api/portal/chats/"+chatID, `{"title":"x"}`), http.StatusConflict, "portal.chat_run_active")
	wantCode(t, "B's cancel of A's run", e.do(t, "usr_b", http.MethodPost, "/api/portal/chats/"+chatID+"/runs/"+run.ID+"/cancel", ""), http.StatusNotFound, codeChatRunNotFound)

	other := e.chat(t, true, `{}`)
	if _, err := e.srv.ChatRuns.start("usr_b", other); err != nil {
		t.Fatalf("B's run in another chat: %v", err)
	}
	e.srv.ChatRuns.retire(run)
	runID := startedRunID(t, e.do(t, "usr_b", http.MethodPost, "/api/portal/chats/"+chatID+"/runs", body))
	if r := e.srv.ChatRuns.GetByID(runID); r == nil || r.UserID != "usr_b" {
		t.Fatalf("B's turn after A's = %+v", r)
	}
}

// TestReaderCanFollowButNotWrite: a reader gets the transcript, follows the
// run events and sees the run in the active list, but starts no run, answers
// no approval and saves nothing; a stranger sees none of it.
func TestReaderCanFollowButNotWrite(t *testing.T) {
	e := newSharedRunEnv(t, func(int, inference.Request) provider.Response { return provider.Response{Text: "ok"} })
	chatID := e.chat(t, true, `{}`)
	run, err := e.srv.ChatRuns.start("usr_a", chatID)
	if err != nil {
		t.Fatal(err)
	}
	var active struct {
		Data []activeRunDTO `json:"data"`
	}
	rec := e.do(t, "usr_r", http.MethodGet, "/api/portal/chats/runs/active", "")
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &active) != nil || len(active.Data) != 1 || active.Data[0].RunID != run.ID {
		t.Fatalf("reader's active runs = %d %s, want A's run", rec.Code, rec.Body.String())
	}
	rec = e.do(t, "usr_s", http.MethodGet, "/api/portal/chats/runs/active", "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), run.ID) {
		t.Fatalf("stranger's active runs = %d %s, want none", rec.Code, rec.Body.String())
	}
	run.finish("completed", "", nil)

	wantCode(t, "reader GET chat", e.do(t, "usr_r", http.MethodGet, "/api/portal/chats/"+chatID, ""), http.StatusOK, "")
	events := e.do(t, "usr_r", http.MethodGet, "/api/portal/chats/"+chatID+"/runs/"+run.ID+"/events", "")
	if events.Code != http.StatusOK || !strings.Contains(events.Body.String(), "event: snapshot") {
		t.Fatalf("reader run events = %d %s", events.Code, events.Body.String())
	}
	e.srv.ChatRuns.retire(run)
	wantCode(t, "reader POST runs", e.do(t, "usr_r", http.MethodPost, "/api/portal/chats/"+chatID+"/runs", `{"user_message":"hi","settings":{"model":"qwen-coder"}}`), http.StatusForbidden, portal.CodePrincipalForbidden)
	wantCode(t, "reader approvals", e.do(t, "usr_r", http.MethodPost, "/api/portal/chats/"+chatID+"/approvals", `{"decisions":[{"call_id":"c1","allow":true}]}`), http.StatusForbidden, portal.CodePrincipalForbidden)
	wantCode(t, "reader PUT", e.do(t, "usr_r", http.MethodPut, "/api/portal/chats/"+chatID, `{"title":"x"}`), http.StatusForbidden, portal.CodePrincipalForbidden)
	wantCode(t, "reader DELETE", e.do(t, "usr_r", http.MethodDelete, "/api/portal/chats/"+chatID, ""), http.StatusForbidden, portal.CodePrincipalForbidden)

	for what, path := range map[string]string{
		"stranger GET chat":   "/api/portal/chats/" + chatID,
		"stranger run events": "/api/portal/chats/" + chatID + "/runs/" + run.ID + "/events",
	} {
		if rec := e.do(t, "usr_s", http.MethodGet, path, ""); rec.Code != http.StatusNotFound {
			t.Fatalf("%s = %d %s, want 404", what, rec.Code, rec.Body.String())
		}
	}
}

// TestSharedSaveNeedsCurrentBaseOverHTTP: the PUT of a shared chat answers
// 409 chat.stale on an older base and 400 request.invalid on an unreadable one.
func TestSharedSaveNeedsCurrentBaseOverHTTP(t *testing.T) {
	e := newSharedRunEnv(t, func(int, inference.Request) provider.Response { return provider.Response{Text: "ok"} })
	chatID := e.chat(t, true, `{}`)
	wantCode(t, "save without a base", e.do(t, "usr_b", http.MethodPut, "/api/portal/chats/"+chatID, `{"title":"x"}`), http.StatusConflict, "chat.stale")
	wantCode(t, "save with a bad base", e.do(t, "usr_b", http.MethodPut, "/api/portal/chats/"+chatID, `{"title":"x","base_updated_at":"soon"}`), http.StatusBadRequest, "request.invalid")
	var cur portal.ChatDTO
	rec := e.do(t, "usr_b", http.MethodGet, "/api/portal/chats/"+chatID, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &cur); err != nil {
		t.Fatal(err)
	}
	if !cur.Shared || !cur.CanWrite || cur.ProjectID != e.project {
		t.Fatalf("B's view of the chat = %+v", cur)
	}
	wantCode(t, "save on the current base", e.do(t, "usr_b", http.MethodPut, "/api/portal/chats/"+chatID,
		`{"title":"x","base_updated_at":"`+cur.UpdatedAt.Format(time.RFC3339Nano)+`"}`), http.StatusOK, "")
}

// TestSharedAgentChatCreatorOnly: a shared agent chat takes prompts only from
// its creator; a writer gets 403 chat.agent_creator_only (and may still read),
// and answers none of its approvals.
func TestSharedAgentChatCreatorOnly(t *testing.T) {
	e := newSharedRunEnv(t, func(int, inference.Request) provider.Response { return provider.Response{Text: "ok"} })
	chatID := e.chat(t, true, `{"agent_template_id":"atpl_x"}`)
	for _, who := range []string{"usr_b", "usr_r"} {
		wantCode(t, who+" prompts the agent chat", e.do(t, who, http.MethodPost, "/api/portal/chats/"+chatID+"/runs", `{"user_message":"hi"}`), http.StatusForbidden, "chat.agent_creator_only")
		wantCode(t, who+" reads the agent chat", e.do(t, who, http.MethodGet, "/api/portal/chats/"+chatID, ""), http.StatusOK, "")
	}
	wantCode(t, "writer answers the agent's approval", e.do(t, "usr_b", http.MethodPost, "/api/portal/chats/"+chatID+"/approvals", `{"decisions":[{"call_id":"c1","option_id":"allow"}]}`), http.StatusForbidden, portal.CodePrincipalForbidden)
}

// TestDemotedCreatorCannotDeleteSharedChat: deleting a project chat needs
// write access as well as being its creator -- a creator demoted to reader is
// 403 and does not cancel another member's active run in it.
func TestDemotedCreatorCannotDeleteSharedChat(t *testing.T) {
	e := newSharedRunEnv(t, func(int, inference.Request) provider.Response { return provider.Response{Text: "ok"} })
	dto, err := e.svc.CreateChat(context.Background(), auth.Token{UserID: "usr_b", Scopes: []string{"gateway:use"}}, portal.CreateChatRequest{
		Title: "plan", Content: json.RawMessage(`{"settings":{},"messages":[]}`), ProjectID: e.project, Shared: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	run, err := e.srv.ChatRuns.start("usr_a", dto.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.SetFileProjectMemberRole(context.Background(), "usr_a", e.project, "usr_b", portal.FileProjectRoleReader); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "the demoted creator's delete", e.do(t, "usr_b", http.MethodDelete, "/api/portal/chats/"+dto.ID, ""), http.StatusForbidden, "portal.principal_forbidden")
	if got := e.srv.ChatRuns.Get(dto.ID); got != run || run.statusValue() != "running" {
		t.Fatalf("A's run after the refused delete = %+v (status %q), want it still running", got, run.statusValue())
	}
	wantCode(t, "the chat after the refused delete", e.do(t, "usr_a", http.MethodGet, "/api/portal/chats/"+dto.ID, ""), http.StatusOK, "")
}

// TestReaderGetsNoVoiceTicket: a voice ticket is only issued for a chat the
// caller may write -- a reader of a shared chat is 403 before any ASR leg could
// run on their budget, a stranger 404.
func TestReaderGetsNoVoiceTicket(t *testing.T) {
	e := newSharedRunEnv(t, func(int, inference.Request) provider.Response { return provider.Response{Text: "ok"} })
	chatID := e.chat(t, true, `{}`)
	body := `{"chat_id":"` + chatID + `","asr_model":"asr","llm_model":"qwen-coder","tts_model":"tts"}`
	wantCode(t, "the reader's voice ticket", e.do(t, "usr_r", http.MethodPost, "/api/portal/voice-chat-ticket", body), http.StatusForbidden, "portal.principal_forbidden")
	wantCode(t, "the stranger's voice ticket", e.do(t, "usr_s", http.MethodPost, "/api/portal/voice-chat-ticket", body), http.StatusNotFound, "")
	// A writer passes the chat check and meets the next gate: no voice-capable
	// transcription model is configured here.
	wantCode(t, "the writer's voice ticket", e.do(t, "usr_b", http.MethodPost, "/api/portal/voice-chat-ticket", body), http.StatusBadRequest, "portal.voice_chat_asr_unavailable")
}

// TestSharedAgentChatSyncForReaders: the sync state of a shared agent chat is
// readable by every project member who reads the chat, and by no one else.
func TestSharedAgentChatSyncForReaders(t *testing.T) {
	e := newSharedRunEnv(t, func(int, inference.Request) provider.Response { return provider.Response{Text: "ok"} })
	chatID := e.chat(t, true, `{"agent_template_id":"atpl_x"}`)
	wantCode(t, "sync with the agents module off", e.do(t, "usr_a", http.MethodGet, "/api/portal/chats/"+chatID+"/sync", ""), http.StatusConflict, "agents.module_disabled")
	setWorkloadSwitch(t, e.settings, true)
	setAgentsSwitch(t, e.settings, true)
	for _, who := range []string{"usr_a", "usr_b", "usr_r"} {
		rec := e.do(t, who, http.MethodGet, "/api/portal/chats/"+chatID+"/sync", "")
		if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"data":[]}` {
			t.Fatalf("%s reads the sync state = %d %s", who, rec.Code, rec.Body.String())
		}
	}
	if rec := e.do(t, "usr_s", http.MethodGet, "/api/portal/chats/"+chatID+"/sync", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("a non-member reads the sync state = %d %s", rec.Code, rec.Body.String())
	}
}
