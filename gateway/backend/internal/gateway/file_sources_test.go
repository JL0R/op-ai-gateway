// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"math"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/files"
	"op-ai-gateway/internal/mcpgw/filesrc"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"sync"
	"testing"
)

// openAreaFS serves file contents from memory through Open and counts the
// bytes its readers hand out. lieSize makes every node claim one byte, as a
// stale entry might, so the reader alone has to bound the read.
type openAreaFS struct {
	files.FS
	mu      sync.Mutex
	content map[string][]byte // area+path -> bytes
	dirs    map[string]bool   // area+path of directories
	lieSize bool
	served  int64
	callers []portal.AreaCaller
}

type servedReader struct {
	r io.Reader
	f *openAreaFS
}

func (c servedReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.f.mu.Lock()
	c.f.served += int64(n)
	c.f.mu.Unlock()
	return n, err
}

func (f *openAreaFS) Open(ctx context.Context, areaID, p string) (io.ReadCloser, areas.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, _ := ctx.Value(areaCallerKey{}).(portal.AreaCaller)
	f.callers = append(f.callers, c)
	if f.dirs[areaID+p] {
		// An FS that opens a directory instead of refusing it, as the area
		// client does: the resolver must not read it as a file.
		return io.NopCloser(bytes.NewReader(nil)), areas.Node{Path: p, Type: "dir", VersionID: "v1"}, nil
	}
	data, ok := f.content[areaID+p]
	if !ok {
		return nil, areas.Node{}, areas.ErrNotFound
	}
	size := int64(len(data))
	if f.lieSize {
		size = 1
	}
	return io.NopCloser(servedReader{r: bytes.NewReader(data), f: f}), areas.Node{Path: p, Type: "file", Size: size, VersionID: "v1"}, nil
}

func (f *openAreaFS) ReadRange(context.Context, string, string, int64, int64) ([]byte, areas.Node, error) {
	return nil, areas.Node{}, areas.ErrNotFound
}

// fileErrCode is the files.* code a files tool answers err with.
func fileErrCode(err error) string {
	if code, _, ok := files.RefusedDetail(err); ok {
		return code
	}
	var pe *files.PathError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return areas.Code(err)
}

func TestResolveChatRefOnlyInItsChat(t *testing.T) {
	srv, owner, chatA := newRunTestServer(t)
	ctx := context.Background()
	created, err := srv.Portal.CreateChat(ctx, owner, portal.CreateChatRequest{Content: []byte(`{"settings":{},"messages":[]}`)})
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	chatB := created.ID
	id, err := srv.Portal.KeepToolFile(ctx, owner, chatA, "r.pdf", "application/pdf", []byte("%PDF-1"))
	if err != nil {
		t.Fatalf("KeepToolFile: %v", err)
	}
	r := &fileSources{files: &fileService{s: srv}}
	p := mcpgw.Principal{Token: owner}

	f, err := r.Resolve(mcpgw.WithChatID(ctx, chatA), p, mcpconf.SaveToFilesRules, id, 1<<20)
	if err != nil || string(f.Data) != "%PDF-1" || f.MimeType != "application/pdf" || f.Name != "file.pdf" {
		t.Fatalf("in its chat = %+v, %v; want the pdf as file.pdf", f, err)
	}
	// Another chat of the same owner: not found, exactly as an unknown id.
	if _, err := r.Resolve(mcpgw.WithChatID(ctx, chatB), p, mcpconf.SaveToFilesRules, id, 1<<20); fileErrCode(err) != "files.not_found" {
		t.Fatalf("in another chat = %v, want files.not_found", err)
	}
	if _, err := r.Resolve(mcpgw.WithChatID(ctx, chatA), p, mcpconf.SaveToFilesRules, "blob_00000000000000000000000000000000", 1<<20); fileErrCode(err) != "files.not_found" {
		t.Fatalf("unknown id = %v, want files.not_found", err)
	}
	if _, err := r.Resolve(ctx, p, mcpconf.SaveToFilesRules, id, 1<<20); !errors.Is(err, filesrc.ErrNotInChat) {
		t.Fatalf("outside a chat = %v, want ErrNotInChat", err)
	}
	if _, err := r.Resolve(mcpgw.WithChatID(ctx, chatA), p, mcpconf.SaveToFilesRules, id, 5); !errors.Is(err, filesrc.ErrTooLarge) {
		t.Fatalf("over the limit = %v, want ErrTooLarge", err)
	}
}

func TestResolveAreaPath(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	fp := &filePortal{meArea: "far_me"}
	fs := &openAreaFS{content: map[string][]byte{
		"far_me/a.bin":     {0x00, 0x01, 0x02, 0xfe},
		"far_me/pic.png":   png,
		"far_me/notes.txt": []byte("hello"),
		"far_me/big.bin":   bytes.Repeat([]byte{0}, 100),
		"far_me/t.csv":     []byte("a,b\n1,2\n"),
		"far_me/r.docx":    []byte("PK\x03\x04\x14\x00\x06\x00word/document.xml"),
		"far_me/fake.png":  []byte("not an image at all"),
		"far_me/fake.mp3":  []byte("not audio either"),
		"far_me/fake.wav":  bytes.Repeat([]byte{0x01}, 16),
	}, dirs: map[string]bool{"far_me/docs": true}}
	fsvc := &fileService{s: &Server{Portal: fp}, fs: fs}
	r := &fileSources{files: fsvc}
	ctx := context.Background()

	for ref, want := range map[string]filesrc.File{
		"/me/a.bin":     {Data: []byte{0x00, 0x01, 0x02, 0xfe}, MimeType: "application/octet-stream", Name: "a.bin"},
		"/me/pic.png":   {Data: png, MimeType: "image/png", Name: "pic.png"},
		"/me/notes.txt": {Data: []byte("hello"), MimeType: "text/plain", Name: "notes.txt"},
	} {
		f, err := r.Resolve(ctx, fileUser, mcpconf.SaveToAreaRights, ref, 1<<20)
		if err != nil || !bytes.Equal(f.Data, want.Data) || f.MimeType != want.MimeType || f.Name != want.Name {
			t.Errorf("%s = %+v, %v; want %+v", ref, f, err, want)
		}
	}
	// A generic sniffed type (text, zip, octet-stream) gives way to the type of
	// the extension, but an extension never makes a file an image or audio (a
	// type the chat would serve inline).
	for ref, want := range map[string]string{
		"/me/t.csv":    "text/csv",
		"/me/r.docx":   "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"/me/fake.png": "text/plain",
		"/me/fake.mp3": "text/plain",
		"/me/fake.wav": "application/octet-stream",
	} {
		if f, err := r.Resolve(ctx, fileUser, mcpconf.SaveToAreaRights, ref, 1<<20); err != nil || f.MimeType != want {
			t.Errorf("%s type = %q, %v; want %q", ref, f.MimeType, err, want)
		}
	}
	if len(fs.callers) == 0 || fs.callers[0] != (portal.AreaCaller{UserID: fileUser.Token.UserID}) {
		t.Fatalf("the area was read as %+v, want the caller's user", fs.callers)
	}

	// A path the caller has no rights on is what the files tools answer: not
	// found, whether it lies outside every root, in a root without an area, in
	// the chat root outside a chat, or is simply missing.
	tools := files.New(fsvc, files.Options{})
	for _, ref := range []string{"/other/a.bin", "/me/groups/Docs/a.bin", "/chat/a.bin", "/me/missing.bin", "/me", "/me/", "/me/docs"} {
		_, err := r.Resolve(ctx, fileUser, mcpconf.SaveToAreaRights, ref, 1<<20)
		res := fileCall(t, tools, fileUser, ctx, "read", map[string]any{"path": ref})
		if code := fileErrCode(err); code != "files.not_found" || !res.IsError || res.ErrorCode != code {
			t.Errorf("%s = %v (%q); the read tool answers %q", ref, err, code, res.ErrorCode)
		}
	}

	if _, err := r.Resolve(ctx, fileUser, mcpconf.SaveToAreaRights, "/me/big.bin", 10); !errors.Is(err, filesrc.ErrTooLarge) {
		t.Fatalf("over the limit = %v, want ErrTooLarge", err)
	}
	// The largest limit does not wrap the read bound to a negative one.
	if f, err := r.Resolve(ctx, fileUser, mcpconf.SaveToAreaRights, "/me/big.bin", math.MaxInt64); err != nil || len(f.Data) != 100 {
		t.Fatalf("limit MaxInt64 = %d bytes, %v; want the whole file", len(f.Data), err)
	}
	// A node that understates its size is still read no further than limit+1.
	fs.lieSize, fs.served = true, 0
	if _, err := r.Resolve(ctx, fileUser, mcpconf.SaveToAreaRights, "/me/big.bin", 10); !errors.Is(err, filesrc.ErrTooLarge) || fs.served > 11 {
		t.Fatalf("understated size = %v after %d bytes, want ErrTooLarge within 11 bytes", err, fs.served)
	}

	// The module switched off, no storage server and a principal without a
	// user are refused as the files tools refuse them.
	for off, want := range map[error]string{
		portal.ErrFilesModuleDisabled:  "files.module_disabled",
		portal.ErrFilesNoStorageServer: "files.no_storage_server",
	} {
		fp.off = off
		_, err := r.Resolve(ctx, fileUser, mcpconf.SaveToAreaRights, "/me/a.bin", 1<<20)
		res := fileCall(t, tools, fileUser, ctx, "read", map[string]any{"path": "/me/a.bin"})
		if code := fileErrCode(err); code != want || res.ErrorCode != want {
			t.Errorf("%v = %v (%q); the read tool answers %q, want %q", off, err, code, res.ErrorCode, want)
		}
	}
	fp.off = nil
	service := mcpgw.Principal{Token: auth.Token{ID: "tok_svc", ServiceID: "svc_x"}}
	if _, err := r.Resolve(ctx, service, mcpconf.SaveToAreaRights, "/me/a.bin", 1<<20); fileErrCode(err) != "files.not_found" {
		t.Fatalf("service key = %v, want files.not_found", err)
	}
}

// The save_to policy governs a server's file-area access both ways: under the
// files rules an area path as a source needs the caller's files grant, as a
// save does, so a principal given only the images server reads no area file
// through edit_image; under the area rights the area's read right suffices. A
// chat reference and a data: URL are no area access.
func TestResolveAreaPathFollowsSaveToPolicy(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	images := routing.McpServer{ID: "srv_img", Slug: "img", Kind: mcpconf.KindImages, Enabled: true}
	fs := &openAreaFS{content: map[string][]byte{"far_me/a.png": png}}
	dir := &fakeMCPDirectory{servers: map[string][]routing.McpServer{fileUser.Token.ID: {images}}}
	r := &fileSources{files: &fileService{s: &Server{Portal: &filePortal{meArea: "far_me"}, mcpDirectory: dir}, fs: fs}}
	ctx := context.Background()

	for _, policy := range []string{mcpconf.SaveToFilesRules, "", "bogus"} {
		_, err := r.Resolve(ctx, fileUser, policy, "/me/a.png", 1<<20)
		code, detail, _ := files.RefusedDetail(err)
		if code != "files.not_granted" || detail != "reading a file-area path needs access to a files server" {
			t.Fatalf("policy %q, images only = %v; want files.not_granted", policy, err)
		}
	}
	if len(fs.callers) != 0 {
		t.Fatalf("a refused source was opened %d times", len(fs.callers))
	}
	if f, err := r.Resolve(ctx, fileUser, mcpconf.SaveToAreaRights, "/me/a.png", 1<<20); err != nil || !bytes.Equal(f.Data, png) {
		t.Fatalf("area rights = %+v, %v; want the file", f, err)
	}
	// A data: URL is no area access: it resolves under the files rules too.
	if _, err := r.Resolve(ctx, fileUser, mcpconf.SaveToFilesRules, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(png), 1<<20); err != nil {
		t.Fatalf("data url under the files rules = %v", err)
	}
	// The directory failing never allows.
	dir.effErr = errors.New("directory down")
	if _, err := r.Resolve(ctx, fileUser, mcpconf.SaveToFilesRules, "/me/a.png", 1<<20); err == nil {
		t.Fatal("a directory error allowed the read")
	}
	dir.effErr = nil
	// With a files server the files rules are met.
	dir.servers[fileUser.Token.ID] = []routing.McpServer{images, saveFilesServer}
	if f, err := r.Resolve(ctx, fileUser, mcpconf.SaveToFilesRules, "/me/a.png", 1<<20); err != nil || !bytes.Equal(f.Data, png) {
		t.Fatalf("with a files server = %+v, %v; want the file", f, err)
	}
	// AreaAccess is the same check, worded for a save.
	dir.servers[fileUser.Token.ID] = []routing.McpServer{images}
	if code, detail, _ := files.RefusedDetail(r.AreaAccess(ctx, fileUser, mcpconf.SaveToFilesRules)); code != "files.not_granted" || detail != "saving needs access to a files server" {
		t.Fatalf("AreaAccess = %q %q; want files.not_granted", code, detail)
	}
	if err := r.AreaAccess(ctx, fileUser, mcpconf.SaveToAreaRights); err != nil {
		t.Fatalf("AreaAccess under the area rights = %v", err)
	}
}

func TestResolveDataURLAndRefusals(t *testing.T) {
	r := &fileSources{files: &fileService{s: &Server{}}}
	ctx := context.Background()
	f, err := r.Resolve(ctx, fileUser, mcpconf.SaveToFilesRules, " data:audio/mpeg;base64,"+base64.StdEncoding.EncodeToString([]byte("ID3")), 10)
	if err != nil || string(f.Data) != "ID3" || f.MimeType != "audio/mpeg" {
		t.Fatalf("data url = %+v, %v", f, err)
	}
	for _, ref := range []string{"img_0123", "https://example.test/a.pdf", "me/a.bin", ""} {
		if _, err := r.Resolve(ctx, fileUser, mcpconf.SaveToFilesRules, ref, 10); !errors.Is(err, filesrc.ErrInvalid) {
			t.Errorf("%q = %v, want ErrInvalid", ref, err)
		}
	}
}

// saveAreaFS is an area file system for saves: files live in memory, a write
// with an empty base version refuses an existing path as the area client does,
// and every write's options are recorded.
type saveAreaFS struct {
	files.FS
	mu      sync.Mutex
	content map[string][]byte // area+path -> bytes
	opts    []areas.WriteOptions
	callers []portal.AreaCaller
}

func (f *saveAreaFS) Stat(_ context.Context, areaID, p string) (areas.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if data, ok := f.content[areaID+p]; ok {
		return areas.Node{Path: p, Type: "file", Size: int64(len(data)), VersionID: "v1"}, nil
	}
	return areas.Node{}, areas.ErrNotFound
}

func (f *saveAreaFS) Write(ctx context.Context, areaID, p string, r io.Reader, o areas.WriteOptions) (areas.WriteResult, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return areas.WriteResult{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, _ := ctx.Value(areaCallerKey{}).(portal.AreaCaller)
	f.callers = append(f.callers, c)
	f.opts = append(f.opts, o)
	if _, exists := f.content[areaID+p]; exists && o.BaseVersion != "*" {
		return areas.WriteResult{}, areas.ErrExists
	}
	if f.content == nil {
		f.content = map[string][]byte{}
	}
	f.content[areaID+p] = data
	return areas.WriteResult{Node: areas.Node{Path: p, Type: "file", Size: int64(len(data)), VersionID: "v2"}}, nil
}

// saveEnv is a Saver over fp and fs whose caller (fileUser) is granted the
// servers in dir.
func saveEnv(servers ...routing.McpServer) (*fileSources, *filePortal, *saveAreaFS, *fakeMCPDirectory) {
	fp := &filePortal{meArea: "far_me", extra: []portal.AreaRoot{{Path: "/shared", Scope: portal.AreaScopeGroup, ScopeRef: "grp_ro", AreaID: "far_ro", Writable: false}}}
	fs := &saveAreaFS{content: map[string][]byte{"far_me/a.png": []byte("old")}}
	dir := &fakeMCPDirectory{servers: map[string][]routing.McpServer{fileUser.Token.ID: servers}}
	return &fileSources{files: &fileService{s: &Server{Portal: fp, mcpDirectory: dir}, fs: fs}}, fp, fs, dir
}

var (
	saveFilesServer = routing.McpServer{ID: "srv_files", Slug: "files", Kind: mcpconf.KindFiles, Enabled: true}
	saveFile        = filesrc.File{Data: []byte("\x89PNG new"), MimeType: "image/png", Name: "file.png"}
)

func TestSaveNeverOverwrites(t *testing.T) {
	r, _, fs, _ := saveEnv(saveFilesServer)
	ctx := context.Background()
	for _, policy := range []string{mcpconf.SaveToFilesRules, mcpconf.SaveToAreaRights} {
		if _, err := r.Save(ctx, fileUser, policy, "/me/a.png", saveFile); fileErrCode(err) != "files.exists" {
			t.Fatalf("%s: existing path = %v, want files.exists", policy, err)
		}
	}
	if got := string(fs.content["far_me/a.png"]); got != "old" {
		t.Fatalf("the existing file became %q", got)
	}
	saved, err := r.Save(ctx, fileUser, mcpconf.SaveToFilesRules, "/me/new/b.png", saveFile)
	if err != nil || saved != "/me/new/b.png" || !bytes.Equal(fs.content["far_me/new/b.png"], saveFile.Data) {
		t.Fatalf("new path = %q, %v; content %q", saved, err, fs.content["far_me/new/b.png"])
	}
	// Every write asked for a new file, named the writer as the files tools do
	// and ran as the caller.
	for i, o := range fs.opts {
		if o.BaseVersion != "" || o.Writer != fileUser.Token.UserID || fs.callers[i] != (portal.AreaCaller{UserID: fileUser.Token.UserID}) {
			t.Fatalf("write %d = %+v as %+v; want a new file by %s", i, o, fs.callers[i], fileUser.Token.UserID)
		}
	}
	// The file tools' own refusal for an existing file is the same code.
	tools := files.New(r.files, files.Options{})
	if res := fileCall(t, tools, fileUser, ctx, "write", map[string]any{"path": "/me/a.png", "content": "x"}); res.ErrorCode != "files.exists" {
		t.Fatalf("the write tool answers %+v", res)
	}
}

func TestSaveIntoReadOnlyRoot(t *testing.T) {
	r, _, fs, _ := saveEnv(saveFilesServer)
	ctx := context.Background()
	tools := files.New(r.files, files.Options{})
	for _, ref := range []string{"/shared/x.png", "/other/x.png", "/me", "me/x.png", "/me/../x.png", " /me/x.png"} {
		_, err := r.Save(ctx, fileUser, mcpconf.SaveToAreaRights, ref, saveFile)
		res := fileCall(t, tools, fileUser, ctx, "write", map[string]any{"path": ref, "content": "x"})
		if code := fileErrCode(err); code == "" || code != res.ErrorCode {
			t.Errorf("%s = %v (%q); the write tool answers %q", ref, err, code, res.ErrorCode)
		}
	}
	if _, err := r.Save(ctx, fileUser, mcpconf.SaveToFilesRules, "/shared/x.png", saveFile); fileErrCode(err) != "files.read_only" {
		t.Fatalf("read-only root = %v, want files.read_only", err)
	}
	if len(fs.opts) != 0 {
		t.Fatalf("refused saves wrote %d times", len(fs.opts))
	}
	// Over the chat blob cap nothing is written either.
	big := filesrc.File{Data: make([]byte, portal.DefaultMaxChatBlobBytes+1), MimeType: "application/octet-stream"}
	if _, err := r.Save(ctx, fileUser, mcpconf.SaveToAreaRights, "/me/big.bin", big); fileErrCode(err) != "files.too_large" {
		t.Fatalf("over the cap = %v, want files.too_large", err)
	}
	// A principal without a user reaches no area.
	service := mcpgw.Principal{Token: auth.Token{ID: "tok_svc", ServiceID: "svc_x"}}
	if _, err := r.Save(ctx, service, mcpconf.SaveToAreaRights, "/me/s.png", saveFile); fileErrCode(err) != "files.not_found" {
		t.Fatalf("service key = %v, want files.not_found", err)
	}
	// The chat root of the call's chat takes saves.
	if saved, err := r.Save(mcpgw.WithChatID(ctx, "chat_1"), fileUser, mcpconf.SaveToAreaRights, "/chat/c.png", saveFile); err != nil || saved != "/chat/c.png" || fs.content["far_chat_chat_1/c.png"] == nil {
		t.Fatalf("chat root = %q, %v", saved, err)
	}
}

func TestSaveUnderFilesRulesNeedsFilesGrant(t *testing.T) {
	ws := routing.McpServer{ID: "srv_ws", Slug: "ws", Kind: mcpconf.KindWebSearch, Enabled: true}
	disabled := saveFilesServer
	disabled.Enabled = false
	r, _, fs, dir := saveEnv(ws, disabled)
	ctx := context.Background()
	// No enabled files server: refused, and an unknown policy is the files rules.
	for _, policy := range []string{mcpconf.SaveToFilesRules, "", "bogus"} {
		_, err := r.Save(ctx, fileUser, policy, "/me/b.png", saveFile)
		code, detail, _ := files.RefusedDetail(err)
		if code != "files.not_granted" || detail != "saving needs access to a files server" {
			t.Fatalf("policy %q without a files server = %v, want files.not_granted", policy, err)
		}
	}
	if len(fs.opts) != 0 {
		t.Fatalf("a refused save wrote %d times", len(fs.opts))
	}
	// The directory failing never allows.
	dir.effErr = errors.New("directory down")
	if _, err := r.Save(ctx, fileUser, mcpconf.SaveToFilesRules, "/me/b.png", saveFile); err == nil {
		t.Fatal("a directory error allowed the save")
	}
	dir.effErr = nil
	dir.servers[fileUser.Token.ID] = []routing.McpServer{ws, saveFilesServer}
	if saved, err := r.Save(ctx, fileUser, mcpconf.SaveToFilesRules, "/me/b.png", saveFile); err != nil || saved != "/me/b.png" {
		t.Fatalf("with a files server = %q, %v", saved, err)
	}
}

func TestSaveUnderAreaRightsNeedsNoFilesGrant(t *testing.T) {
	r, _, fs, _ := saveEnv()
	r.files.s.mcpDirectory = nil // no MCP directory at all: area rights need none
	saved, err := r.Save(context.Background(), fileUser, mcpconf.SaveToAreaRights, "/me/b.png", saveFile)
	if err != nil || saved != "/me/b.png" || !bytes.Equal(fs.content["far_me/b.png"], saveFile.Data) {
		t.Fatalf("area rights = %q, %v", saved, err)
	}
	// Without a directory the files rules cannot be met.
	if _, err := r.Save(context.Background(), fileUser, mcpconf.SaveToFilesRules, "/me/c.png", saveFile); fileErrCode(err) != "files.not_granted" {
		t.Fatalf("files rules without a directory = %v, want files.not_granted", err)
	}
}
