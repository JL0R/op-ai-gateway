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
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/files"
	"op-ai-gateway/internal/mcpgw/filesrc"
	"op-ai-gateway/internal/portal"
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

	f, err := r.Resolve(mcpgw.WithChatID(ctx, chatA), p, id, 1<<20)
	if err != nil || string(f.Data) != "%PDF-1" || f.MimeType != "application/pdf" || f.Name != "file.pdf" {
		t.Fatalf("in its chat = %+v, %v; want the pdf as file.pdf", f, err)
	}
	// Another chat of the same owner: not found, exactly as an unknown id.
	if _, err := r.Resolve(mcpgw.WithChatID(ctx, chatB), p, id, 1<<20); fileErrCode(err) != "files.not_found" {
		t.Fatalf("in another chat = %v, want files.not_found", err)
	}
	if _, err := r.Resolve(mcpgw.WithChatID(ctx, chatA), p, "blob_00000000000000000000000000000000", 1<<20); fileErrCode(err) != "files.not_found" {
		t.Fatalf("unknown id = %v, want files.not_found", err)
	}
	if _, err := r.Resolve(ctx, p, id, 1<<20); !errors.Is(err, filesrc.ErrNotInChat) {
		t.Fatalf("outside a chat = %v, want ErrNotInChat", err)
	}
	if _, err := r.Resolve(mcpgw.WithChatID(ctx, chatA), p, id, 5); !errors.Is(err, filesrc.ErrTooLarge) {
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
		f, err := r.Resolve(ctx, fileUser, ref, 1<<20)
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
		if f, err := r.Resolve(ctx, fileUser, ref, 1<<20); err != nil || f.MimeType != want {
			t.Errorf("%s type = %q, %v; want %q", ref, f.MimeType, err, want)
		}
	}
	if len(fs.callers) == 0 || fs.callers[0] != (portal.AreaCaller{UserID: fileUser.Token.UserID}) {
		t.Fatalf("the area was read as %+v, want the caller's user", fs.callers)
	}

	// A path the caller has no rights on is what the files tools answer: not
	// found, whether it lies outside every root, in a root without an area, in
	// the chat root outside a chat, or is simply missing.
	tools := files.New(fsvc)
	for _, ref := range []string{"/other/a.bin", "/me/groups/Docs/a.bin", "/chat/a.bin", "/me/missing.bin", "/me", "/me/", "/me/docs"} {
		_, err := r.Resolve(ctx, fileUser, ref, 1<<20)
		res := fileCall(t, tools, fileUser, ctx, "read", map[string]any{"path": ref})
		if code := fileErrCode(err); code != "files.not_found" || !res.IsError || res.ErrorCode != code {
			t.Errorf("%s = %v (%q); the read tool answers %q", ref, err, code, res.ErrorCode)
		}
	}

	if _, err := r.Resolve(ctx, fileUser, "/me/big.bin", 10); !errors.Is(err, filesrc.ErrTooLarge) {
		t.Fatalf("over the limit = %v, want ErrTooLarge", err)
	}
	// The largest limit does not wrap the read bound to a negative one.
	if f, err := r.Resolve(ctx, fileUser, "/me/big.bin", math.MaxInt64); err != nil || len(f.Data) != 100 {
		t.Fatalf("limit MaxInt64 = %d bytes, %v; want the whole file", len(f.Data), err)
	}
	// A node that understates its size is still read no further than limit+1.
	fs.lieSize, fs.served = true, 0
	if _, err := r.Resolve(ctx, fileUser, "/me/big.bin", 10); !errors.Is(err, filesrc.ErrTooLarge) || fs.served > 11 {
		t.Fatalf("understated size = %v after %d bytes, want ErrTooLarge within 11 bytes", err, fs.served)
	}

	// The module switched off, no storage server and a principal without a
	// user are refused as the files tools refuse them.
	for off, want := range map[error]string{
		portal.ErrFilesModuleDisabled:  "files.module_disabled",
		portal.ErrFilesNoStorageServer: "files.no_storage_server",
	} {
		fp.off = off
		_, err := r.Resolve(ctx, fileUser, "/me/a.bin", 1<<20)
		res := fileCall(t, tools, fileUser, ctx, "read", map[string]any{"path": "/me/a.bin"})
		if code := fileErrCode(err); code != want || res.ErrorCode != want {
			t.Errorf("%v = %v (%q); the read tool answers %q, want %q", off, err, code, res.ErrorCode, want)
		}
	}
	fp.off = nil
	service := mcpgw.Principal{Token: auth.Token{ID: "tok_svc", ServiceID: "svc_x"}}
	if _, err := r.Resolve(ctx, service, "/me/a.bin", 1<<20); fileErrCode(err) != "files.not_found" {
		t.Fatalf("service key = %v, want files.not_found", err)
	}
}

func TestResolveDataURLAndRefusals(t *testing.T) {
	r := &fileSources{files: &fileService{s: &Server{}}}
	ctx := context.Background()
	f, err := r.Resolve(ctx, fileUser, " data:audio/mpeg;base64,"+base64.StdEncoding.EncodeToString([]byte("ID3")), 10)
	if err != nil || string(f.Data) != "ID3" || f.MimeType != "audio/mpeg" {
		t.Fatalf("data url = %+v, %v", f, err)
	}
	for _, ref := range []string{"img_0123", "https://example.test/a.pdf", "me/a.bin", ""} {
		if _, err := r.Resolve(ctx, fileUser, ref, 10); !errors.Is(err, filesrc.ErrInvalid) {
			t.Errorf("%q = %v, want ErrInvalid", ref, err)
		}
	}
}
