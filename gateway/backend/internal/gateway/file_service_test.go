// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/files"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"op-ai-gateway/internal/usage"
	"slices"
	"strings"
	"sync"
	"testing"
)

// filePortal serves the file roots of a user from memory and records what the
// file service asked; everything else is the embedded portal's.
type filePortal struct {
	portal.API
	mu      sync.Mutex
	chatIDs []string
	ensured []string          // scope/scopeRef of every EnsureArea
	meArea  string            // the /me area once ensured
	off     error             // returned by FileRoots when set
	extra   []portal.AreaRoot // further roots, after the fixed ones
}

// ChatAccess lets every chat be read; the access rules have their own tests.
func (p *filePortal) ChatAccess(context.Context, auth.Token, string) (portal.ChatAccessDTO, error) {
	return portal.ChatAccessDTO{Read: true}, nil
}

func (p *filePortal) FileRoots(_ context.Context, userID, chatID string) ([]portal.AreaRoot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.chatIDs = append(p.chatIDs, chatID)
	if p.off != nil {
		return nil, p.off
	}
	roots := []portal.AreaRoot{
		{Path: "/me", Scope: portal.AreaScopeAll, AreaID: p.meArea, Writable: true},
		{Path: "/me/groups/Docs", Scope: portal.AreaScopeGroup, ScopeRef: "grp_docs", Writable: true},
	}
	if chatID != "" {
		roots = append(roots, portal.AreaRoot{Path: "/chat", Scope: portal.AreaScopeChat, ScopeRef: chatID, AreaID: "far_chat_" + chatID, Writable: true})
	}
	return append(roots, p.extra...), nil
}

func (p *filePortal) EnsureArea(_ context.Context, caller portal.AreaCaller, _, _, scope, scopeRef string) (store.FileArea, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ensured = append(p.ensured, caller.UserID+"/"+scope+"/"+scopeRef)
	if scope == portal.AreaScopeAll {
		p.meArea = "far_me"
	}
	return store.FileArea{ID: "far_me"}, nil
}

func (p *filePortal) chats() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.chatIDs)
}

// fakeAreaFS is the file system behind the file service: it records the area
// and the caller of every operation. The unused methods stay nil.
type fakeAreaFS struct {
	files.FS
	mu      sync.Mutex
	listed  []string
	written map[string]string // area/path -> content
	callers []portal.AreaCaller
}

func (f *fakeAreaFS) note(ctx context.Context) {
	c, _ := ctx.Value(areaCallerKey{}).(portal.AreaCaller)
	f.callers = append(f.callers, c)
}

func (f *fakeAreaFS) List(ctx context.Context, areaID, _ string, _ int) ([]areas.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.note(ctx)
	f.listed = append(f.listed, areaID)
	return []areas.Node{{Path: "/x.txt", Type: "file", Size: 1}}, nil
}

func (f *fakeAreaFS) Stat(ctx context.Context, _, _ string) (areas.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.note(ctx)
	return areas.Node{}, areas.ErrNotFound
}

func (f *fakeAreaFS) Write(ctx context.Context, areaID, p string, r io.Reader, _ areas.WriteOptions) (areas.WriteResult, error) {
	data, _ := io.ReadAll(r)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.note(ctx)
	if f.written == nil {
		f.written = map[string]string{}
	}
	f.written[areaID+p] = string(data)
	return areas.WriteResult{Node: areas.Node{Path: p, Type: "file", Size: int64(len(data)), VersionID: "v1"}}, nil
}

func fileCall(t *testing.T, s *files.Server, p mcpgw.Principal, ctx context.Context, tool string, args any) mcpgw.Result {
	t.Helper()
	raw, _ := json.Marshal(args)
	res, err := s.Call(ctx, p, routing.McpServer{}, tool, raw)
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	return res
}

func rootPaths(t *testing.T, res mcpgw.Result) []string {
	t.Helper()
	var out struct{ Entries []struct{ Path string } }
	if res.IsError || json.Unmarshal([]byte(res.Content[0].Text), &out) != nil {
		t.Fatalf("list result = %+v", res)
	}
	var paths []string
	for _, e := range out.Entries {
		paths = append(paths, e.Path)
	}
	return paths
}

var fileUser = mcpgw.Principal{Token: auth.Token{ID: "tok_x", UserID: "usr_dev", Name: "CI"}}

// filesChatEnv is a chat run server whose MCP core serves the files kind (slug
// files, approval auto) from fp and fs.
func filesChatEnv(t *testing.T, script func(n int, req inference.Request) provider.Response) (*chatToolEnv, *filePortal, *fakeAreaFS) {
	t.Helper()
	e := newChatToolEnv(t, script)
	fp := &filePortal{API: e.srv.Portal}
	fs := &fakeAreaFS{}
	e.srv.Portal = fp
	srv := routing.McpServer{ID: "srv_files", Slug: "files", Name: "files", Kind: mcpconf.KindFiles, Enabled: true}
	e.dir.granted["usr_dev"] = []routing.McpServer{srv}
	g, err := mcpgw.New(mcpgw.Options{
		Directory: e.dir,
		Calls:     e.calls,
		Builtins:  map[string]mcpgw.Builtin{mcpconf.KindFiles: files.New(&fileService{s: e.srv, fs: fs}, files.Options{})},
		Settings:  func(routing.McpServer) (int, string) { return 1000, mcpconf.ApprovalAuto },
	})
	if err != nil {
		t.Fatal(err)
	}
	e.srv.mcp = g
	e.ws = srv
	return e, fp, fs
}

func filesCallRound(tool, args string) func(n int, req inference.Request) provider.Response {
	return func(n int, _ inference.Request) provider.Response {
		if n == 0 {
			return provider.Response{Text: "looking", ToolCalls: []inference.ToolCall{{Name: "files_" + tool, Arguments: args}}}
		}
		return provider.Response{Text: "done"}
	}
}

func TestChatRunPassesChatIDToFileTools(t *testing.T) {
	e, fp, fs := filesChatEnv(t, filesCallRound("list", `{"path":"/chat"}`))
	run, _ := e.runCollecting(t, toolRunPrep(e.ws.ID))
	if got := run.statusValue(); got != "completed" {
		t.Fatalf("status = %q (%q)", got, runError(t, run))
	}
	if chats := fp.chats(); len(chats) == 0 || chats[0] != e.chatID {
		t.Fatalf("roots were asked for chats %v, want %q", chats, e.chatID)
	}
	if want := "far_chat_" + e.chatID; !slices.Equal(fs.listed, []string{want}) {
		t.Fatalf("listed areas = %v, want [%s]", fs.listed, want)
	}
	if len(fs.callers) != 1 || fs.callers[0] != (portal.AreaCaller{UserID: "usr_dev"}) {
		t.Fatalf("the file system ran as %+v, want the chat's user", fs.callers)
	}
}

func TestExternalMCPCallerHasNoChatRoot(t *testing.T) {
	fp := &filePortal{}
	s := &Server{Portal: fp}
	srv := files.New(&fileService{s: s, fs: &fakeAreaFS{}}, files.Options{})
	res := fileCall(t, srv, fileUser, context.Background(), "list", map[string]any{"path": "/"})
	if got := rootPaths(t, res); !slices.Equal(got, []string{"/me", "/me/groups/Docs"}) {
		t.Fatalf("roots = %v, want /me and the group, no /chat", got)
	}
	if chats := fp.chats(); !slices.Equal(chats, []string{""}) {
		t.Fatalf("roots were asked for chats %v, want none", chats)
	}
	// A /chat path is outside every root.
	res = fileCall(t, srv, fileUser, context.Background(), "list", map[string]any{"path": "/chat"})
	if !res.IsError || res.ErrorCode != "files.not_found" {
		t.Fatalf("list /chat = %+v, want files.not_found", res)
	}
}

// sessionRoutes serves agent sessions by id; every other store method is nil.
type sessionRoutes struct {
	routing.Store
	sessions map[string]routing.AgentSession
}

func (r sessionRoutes) AgentSessionByID(_ context.Context, id string) (routing.AgentSession, error) {
	if sess, ok := r.sessions[id]; ok {
		return sess, nil
	}
	return routing.AgentSession{}, storeerr.ErrNotFound
}

func TestAgentRunTokenUsesItsSessionsChat(t *testing.T) {
	routes := sessionRoutes{sessions: map[string]routing.AgentSession{
		"ags_a": {ID: "ags_a", ChatID: "chat_agent", UserID: "usr_dev"},
		"ags_b": {ID: "ags_b", ChatID: "chat_other", UserID: "usr_else"},
	}}
	fp := &filePortal{}
	srv := files.New(&fileService{s: &Server{Portal: fp, Routes: routes}, fs: &fakeAreaFS{}}, files.Options{})
	run := func(session string) mcpgw.Result {
		p := mcpgw.Principal{Token: auth.Token{ID: "tok_run", UserID: "usr_dev", AgentSessionID: session}}
		return fileCall(t, srv, p, context.Background(), "list", map[string]any{"path": "/"})
	}
	if got := rootPaths(t, run("ags_a")); !slices.Contains(got, "/chat") || fp.chats()[0] != "chat_agent" {
		t.Fatalf("roots = %v for chats %v, want the session's chat", got, fp.chats())
	}
	// A session of another user, and an unknown one, reach nothing.
	for _, id := range []string{"ags_b", "ags_gone"} {
		if res := run(id); !res.IsError || res.ErrorCode != "files.not_found" {
			t.Fatalf("session %s = %+v, want files.not_found", id, res)
		}
	}
}

func TestFirstWriteCreatesArea(t *testing.T) {
	fp := &filePortal{}
	fs := &fakeAreaFS{}
	srv := files.New(&fileService{s: &Server{Portal: fp}, fs: fs}, files.Options{})
	write := func(path string) {
		t.Helper()
		res := fileCall(t, srv, fileUser, context.Background(), "write", map[string]any{"path": path, "content": "hello"})
		if res.IsError {
			t.Fatalf("write %s: %+v", path, res)
		}
	}
	write("/me/a.txt")
	write("/me/b.txt")
	if want := []string{"usr_dev/all/"}; !slices.Equal(fp.ensured, want) {
		t.Fatalf("EnsureArea calls = %v, want exactly %v", fp.ensured, want)
	}
	if fs.written["far_me/a.txt"] != "hello" || fs.written["far_me/b.txt"] != "hello" {
		t.Fatalf("stored = %v", fs.written)
	}
	for _, c := range fs.callers {
		if c != (portal.AreaCaller{UserID: "usr_dev"}) {
			t.Fatalf("the file system ran as %+v, want the calling user", c)
		}
	}
	// A group root maps to its own scope.
	write("/me/groups/Docs/c.txt")
	if got := fp.ensured[len(fp.ensured)-1]; got != "usr_dev/group/grp_docs" {
		t.Fatalf("group first write ensured %q", got)
	}
}

func TestFileToolsRefuseWhenModuleOffAndForServiceKeys(t *testing.T) {
	fp := &filePortal{off: portal.ErrFilesModuleDisabled}
	srv := files.New(&fileService{s: &Server{Portal: fp}, fs: &fakeAreaFS{}}, files.Options{})
	res := fileCall(t, srv, fileUser, context.Background(), "list", map[string]any{"path": "/"})
	if !res.IsError || res.ErrorCode != "files.module_disabled" {
		t.Fatalf("module off = %+v, want files.module_disabled", res)
	}
	fp.off = nil
	asked := len(fp.chats())
	service := mcpgw.Principal{Token: auth.Token{ID: "tok_svc", ServiceID: "svc_1"}}
	res = fileCall(t, srv, service, context.Background(), "list", map[string]any{"path": "/"})
	if !res.IsError || res.ErrorCode != "files.not_found" || len(fp.chats()) != asked {
		t.Fatalf("service key = %+v (roots asked %v), want files.not_found without a lookup", res, fp.chats())
	}
}

// The model reads the same accurate no_storage_server detail as the panel: the
// default placement's sentence, or the project's server by name.
func TestFileToolsNoStorageServerDetail(t *testing.T) {
	for err, want := range map[error]string{
		portal.ErrFilesNoStorageServer: noDefaultStorageServerMsg,
		fmt.Errorf("ensure: %w", &portal.ProjectStorageServerError{Server: "Project box"}): `the project's storage server "Project box" cannot hold file areas now`,
	} {
		fp := &filePortal{off: err}
		srv := files.New(&fileService{s: &Server{Portal: fp}, fs: &fakeAreaFS{}}, files.Options{})
		res := fileCall(t, srv, fileUser, context.Background(), "list", map[string]any{"path": "/"})
		if !res.IsError || res.ErrorCode != "files.no_storage_server" || !strings.Contains(fmt.Sprint(res.Content), want) {
			t.Fatalf("%v = %+v, want files.no_storage_server with %q", err, res, want)
		}
	}
}

func TestCallerFSResolvesNothingWithoutUser(t *testing.T) {
	fp := &areaCallerPortal{writable: true}
	s := &Server{Portal: fp}
	s.Areas = areas.New(areas.Options{Resolve: s.resolveArea})
	fs := (&fileService{s: s}).FS(context.Background(), mcpgw.Principal{Token: auth.Token{ServiceID: "svc_1"}})
	if _, err := fs.Stat(context.Background(), "far_0123456789abcdef0123456789abcdef", "/a"); areas.Code(err) != "files.not_found" {
		t.Fatalf("service key Stat = %v, want files.not_found", err)
	}
	if len(fp.callers) != 0 {
		t.Fatalf("the portal was asked for %v", fp.callers)
	}
}

// A files tool call of a portal chat run is in-process: no loopback request,
// so the capture rules never see it. Usage metadata of the run is recorded, and
// no capture is stored whatever the switch and the override say.
func TestFileToolRoundIsNotCaptured(t *testing.T) {
	e, fp, fs := filesChatEnv(t, filesCallRound("write", `{"path":"/me/a.txt","content":"hello"}`))
	gate := captureProbe(e.srv)
	caps := e.srv.Captures.(*fakeCaptureStore)
	run, _ := e.runCollecting(t, toolRunPrep(e.ws.ID))
	if got := run.statusValue(); got != "completed" {
		t.Fatalf("status = %q (%q)", got, runError(t, run))
	}
	rec := e.srv.Usage.(*usage.Recorder)
	waitFor(t, func() bool { return len(rec.ByUser("usr_dev")) > 0 })
	if gate.Load() != 0 || caps.count() != 0 {
		t.Fatalf("gate consulted %d times, %d captures; want 0 and 0", gate.Load(), caps.count())
	}
	if fs.written["far_me/a.txt"] != "hello" || len(fp.ensured) != 1 {
		t.Fatalf("write stored %v after ensures %v", fs.written, fp.ensured)
	}
	if !strings.Contains(strings.Join(fp.chats(), ","), e.chatID) {
		t.Fatalf("the write did not run in the chat: %v", fp.chats())
	}
}

// splitPath is the panel routes' entry: it resolves a path against the roots of
// the user in a chat, with the portal's refusals mapped.
func TestSplitPathResolvesAgainstTheUsersRoots(t *testing.T) {
	fp := &filePortal{}
	f := &fileService{s: &Server{Portal: fp}}
	root, inner, err := f.splitPath(context.Background(), "usr_dev", "chat_x", "/chat/notes/a.txt")
	if err != nil || root.Path != "/chat" || root.AreaID != "far_chat_chat_x" || inner != "/notes/a.txt" {
		t.Fatalf("splitPath = %+v, %q, %v", root, inner, err)
	}
	if _, _, err := f.splitPath(context.Background(), "usr_dev", "", "/chat/a"); err == nil {
		t.Fatal("/chat resolved without a chat")
	}
	fp.off = portal.ErrFilesModuleDisabled
	if _, _, err := f.splitPath(context.Background(), "usr_dev", "", "/me/a"); err == nil || !strings.Contains(err.Error(), "files.module_disabled") {
		t.Fatalf("module off = %v, want files.module_disabled", err)
	}
}

// grantingAreaFS is fakeAreaFS behind a storage server that serves an area
// only once AwaitArea waited for its grant: a write into an area nobody
// waited for is files.storage_unavailable, as on a real first write.
type grantingAreaFS struct {
	*fakeAreaFS
	awaitErr error // what AwaitArea returns; nil grants the area
	awaited  []string
	waiters  []portal.AreaCaller
}

func (g *grantingAreaFS) AwaitArea(ctx context.Context, areaID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	c, _ := ctx.Value(areaCallerKey{}).(portal.AreaCaller)
	g.waiters = append(g.waiters, c)
	if g.awaitErr != nil {
		return g.awaitErr
	}
	g.awaited = append(g.awaited, areaID)
	return nil
}

func (g *grantingAreaFS) Write(ctx context.Context, areaID, p string, r io.Reader, o areas.WriteOptions) (areas.WriteResult, error) {
	g.mu.Lock()
	served := slices.Contains(g.awaited, areaID)
	g.mu.Unlock()
	if !served {
		return areas.WriteResult{}, areas.ErrUnavailable
	}
	return g.fakeAreaFS.Write(ctx, areaID, p, r, o)
}

// The file tools' first write into a root without an area waits until the
// storage server serves the new area, as the caller; a root that already has
// its area does not wait.
func TestFirstWriteWaitsForTheAreasGrant(t *testing.T) {
	fp := &filePortal{}
	fs := &grantingAreaFS{fakeAreaFS: &fakeAreaFS{}}
	srv := files.New(&fileService{s: &Server{Portal: fp}, fs: fs}, files.Options{})
	for _, name := range []string{"a.txt", "b.txt"} {
		res := fileCall(t, srv, fileUser, context.Background(), "write", map[string]any{"path": "/me/" + name, "content": "hello"})
		if res.IsError {
			t.Fatalf("write /me/%s: %+v", name, res)
		}
	}
	if !slices.Equal(fs.awaited, []string{"far_me"}) {
		t.Fatalf("waited for %v, want once for far_me", fs.awaited)
	}
	if len(fs.waiters) != 1 || fs.waiters[0] != (portal.AreaCaller{UserID: "usr_dev"}) {
		t.Fatalf("waited as %+v, want the calling user", fs.waiters)
	}
}

// A new area the storage server never serves within the wait is the
// operation's own files.storage_unavailable, with nothing written.
func TestFirstWriteFailsWhenTheAreaIsNeverServed(t *testing.T) {
	fp := &filePortal{}
	fs := &grantingAreaFS{fakeAreaFS: &fakeAreaFS{}, awaitErr: areas.ErrUnavailable}
	srv := files.New(&fileService{s: &Server{Portal: fp}, fs: fs}, files.Options{})
	res := fileCall(t, srv, fileUser, context.Background(), "write", map[string]any{"path": "/me/a.txt", "content": "hello"})
	if !res.IsError || res.ErrorCode != "files.storage_unavailable" || len(fs.written) != 0 {
		t.Fatalf("write = %+v, stored %v; want files.storage_unavailable and nothing stored", res, fs.written)
	}
}

// An FS without the wait (none of the test fakes above) is used as before.
func TestEnsureAreaWithoutAwaiterDoesNotWait(t *testing.T) {
	fp := &filePortal{}
	f := &fileService{s: &Server{Portal: fp}}
	id, err := f.EnsureArea(context.Background(), fileUser, "", files.Root{Path: "/me", Writable: true})
	if err != nil || id != "far_me" {
		t.Fatalf("EnsureArea = %q, %v", id, err)
	}
}
