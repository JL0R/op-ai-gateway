// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package files

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/filesrc"
	"op-ai-gateway/internal/routing"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// memFS is an in-memory FS with the area client's write semantics: a "" base
// must not exist, "*" overwrites, an id must be the head or the write becomes a
// conflict copy.
type memFS struct {
	mu      sync.Mutex
	areas   map[string]map[string]*memFile
	seq     int
	writes  int
	writers []string
}

type memFile struct {
	dir     bool
	content []byte
	version string
	// size, when set, is the size the node reports instead of the content's.
	size int64
}

func newMemFS() *memFS { return &memFS{areas: map[string]map[string]*memFile{}} }

func (m *memFS) area(id string) map[string]*memFile {
	if m.areas[id] == nil {
		m.areas[id] = map[string]*memFile{}
	}
	return m.areas[id]
}

func (m *memFS) node(p string, f *memFile) areas.Node {
	n := areas.Node{Path: p, Type: "file", Size: int64(len(f.content)), VersionID: f.version, MTime: time.Unix(1700000000, 0)}
	if f.size > 0 {
		n.Size = f.size
	}
	if f.dir {
		n.Type, n.Size = "dir", 0
	}
	return n
}

// put stores a file directly, as a fixture.
func (m *memFS) put(areaID, p, content string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	v := fmt.Sprintf("v%d", m.seq)
	m.area(areaID)[p] = &memFile{content: []byte(content), version: v}
	return v
}

// putSized stores a file whose node reports size, whatever its content.
func (m *memFS) putSized(areaID, p, content string, size int64) {
	m.put(areaID, p, content)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.areas[areaID][p].size = size
}

func (m *memFS) get(areaID, p string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.areas[areaID][p]
	if !ok {
		return "", false
	}
	return string(f.content), true
}

func (m *memFS) Stat(_ context.Context, areaID, p string) (areas.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p == "/" {
		return areas.Node{Path: "/", Type: "dir"}, nil
	}
	f, ok := m.areas[areaID][p]
	if !ok {
		return areas.Node{}, areas.ErrNotFound
	}
	return m.node(p, f), nil
}

func (m *memFS) List(_ context.Context, areaID, dir string, depth int) ([]areas.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prefix := dir + "/"
	if dir == "/" {
		prefix = "/"
	}
	var out []areas.Node
	for p, f := range m.areas[areaID] {
		if !strings.HasPrefix(p, prefix) || (depth > 0 && strings.Count(p[len(prefix):], "/") >= depth) {
			continue
		}
		out = append(out, m.node(p, f))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (m *memFS) file(areaID, p string) (*memFile, error) {
	f, ok := m.areas[areaID][p]
	if !ok || f.dir {
		return nil, areas.ErrNotFound
	}
	return f, nil
}

func (m *memFS) ReadRange(_ context.Context, areaID, p string, off, n int64) ([]byte, areas.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, err := m.file(areaID, p)
	if err != nil {
		return nil, areas.Node{}, err
	}
	end := min(off+n, int64(len(f.content)))
	if off >= end {
		return []byte{}, m.node(p, f), nil
	}
	return bytes.Clone(f.content[off:end]), m.node(p, f), nil
}

func (m *memFS) Open(_ context.Context, areaID, p string) (io.ReadCloser, areas.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, err := m.file(areaID, p)
	if err != nil {
		return nil, areas.Node{}, err
	}
	return io.NopCloser(bytes.NewReader(bytes.Clone(f.content))), m.node(p, f), nil
}

func (m *memFS) Write(_ context.Context, areaID, p string, r io.Reader, o areas.WriteOptions) (areas.WriteResult, error) {
	data, _ := io.ReadAll(r)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writes++
	m.writers = append(m.writers, o.Writer)
	a := m.area(areaID)
	cur, exists := a[p]
	target, conflict := p, ""
	switch {
	case o.BaseVersion == "" && exists:
		return areas.WriteResult{}, areas.ErrExists
	case o.BaseVersion != "" && o.BaseVersion != "*" && (!exists || cur.version != o.BaseVersion):
		ext := path.Ext(p)
		target = strings.TrimSuffix(p, ext) + " (conflict " + o.Writer + " 2026-01-01 000000 UTC)" + ext
		conflict = target
	}
	m.seq++
	f := &memFile{content: data, version: fmt.Sprintf("v%d", m.seq)}
	a[target] = f
	return areas.WriteResult{Node: m.node(target, f), ConflictPath: conflict}, nil
}

func (m *memFS) Mkdir(_ context.Context, areaID, p, _ string) (areas.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.area(areaID)[p]; ok {
		return areas.Node{}, areas.ErrExists
	}
	m.seq++
	f := &memFile{dir: true, version: fmt.Sprintf("v%d", m.seq)}
	m.area(areaID)[p] = f
	return m.node(p, f), nil
}

func (m *memFS) Move(_ context.Context, areaID, from, to, _ string) (areas.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.area(areaID)
	f, ok := a[from]
	if !ok {
		return areas.Node{}, areas.ErrNotFound
	}
	if _, ok := a[to]; ok {
		return areas.Node{}, areas.ErrExists
	}
	delete(a, from)
	a[to] = f
	return m.node(to, f), nil
}

func (m *memFS) Delete(_ context.Context, areaID, p, base, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.area(areaID)[p]
	if !ok {
		return areas.ErrNotFound
	}
	if base != "" && base != "*" && base != f.version {
		return areas.ErrStale
	}
	delete(m.area(areaID), p)
	return nil
}

// fakeBackend serves fixed roots over a memFS and counts EnsureArea calls.
type fakeBackend struct {
	roots   []Root
	fs      *memFS
	ensured []string
	chatIDs []string
}

func (b *fakeBackend) Roots(_ context.Context, _ mcpgw.Principal, chatID string) ([]Root, error) {
	b.chatIDs = append(b.chatIDs, chatID)
	return append([]Root(nil), b.roots...), nil
}

func (b *fakeBackend) EnsureArea(_ context.Context, _ mcpgw.Principal, _ string, r Root) (string, error) {
	b.ensured = append(b.ensured, r.Path)
	for i := range b.roots {
		if b.roots[i].Path == r.Path {
			b.roots[i].AreaID = "area-" + strings.ReplaceAll(strings.Trim(r.Path, "/"), "/", "-")
			return b.roots[i].AreaID, nil
		}
	}
	return "", fmt.Errorf("no root %s", r.Path)
}

func (b *fakeBackend) FS(context.Context, mcpgw.Principal) FS { return b.fs }

func newEnv(roots ...Root) (*Server, *fakeBackend) {
	b := &fakeBackend{roots: roots, fs: newMemFS()}
	return New(b, Options{Files: dataURLs{}}), b
}

// dataURLs is a resolver of data: URLs only, as the gateway decodes them.
type dataURLs struct{}

func (dataURLs) Resolve(_ context.Context, _ mcpgw.Principal, _, ref string, limit int64) (filesrc.File, error) {
	return filesrc.FromDataURL(ref, limit)
}

// fakeResolver answers fixed references and records every call.
type fakeResolver struct {
	files    map[string]filesrc.File
	errs     map[string]error
	calls    []string
	limits   []int64
	chats    []string
	policies []string
}

func (r *fakeResolver) Resolve(ctx context.Context, _ mcpgw.Principal, policy, ref string, limit int64) (filesrc.File, error) {
	r.calls, r.limits, r.chats = append(r.calls, ref), append(r.limits, limit), append(r.chats, mcpgw.ChatIDFrom(ctx))
	r.policies = append(r.policies, policy)
	if err, ok := r.errs[ref]; ok {
		return filesrc.File{}, err
	}
	if f, ok := r.files[ref]; ok {
		return f, nil
	}
	return filesrc.FromDataURL(ref, limit)
}

// dataURL is s as a base64 data: URL.
func dataURL(s string) string {
	return "data:application/octet-stream;base64," + base64.StdEncoding.EncodeToString([]byte(s))
}

func principal() mcpgw.Principal {
	return mcpgw.Principal{Token: auth.Token{ID: "t1", UserID: "u1"}}
}

type result struct {
	res mcpgw.Result
	m   map[string]any
}

func invoke(t *testing.T, s *Server, tool string, args any) result {
	t.Helper()
	raw, _ := json.Marshal(args)
	res, err := s.Call(mcpgw.WithChatID(context.Background(), "chat1"), principal(), routing.McpServer{}, tool, raw)
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	r := result{res: res}
	if len(res.Content) == 1 && !res.IsError {
		if err := json.Unmarshal([]byte(res.Content[0].Text), &r.m); err != nil {
			t.Fatalf("%s: result is not JSON: %v", tool, err)
		}
	}
	return r
}

func (r result) wantError(t *testing.T, code string) string {
	t.Helper()
	if !r.res.IsError || r.res.ErrorCode != code {
		t.Fatalf("result = %+v; want tool error %s", r.res, code)
	}
	return r.res.Content[0].Text
}

func (r result) wantOK(t *testing.T) result {
	t.Helper()
	if r.res.IsError {
		t.Fatalf("tool error %s: %s", r.res.ErrorCode, r.res.Content[0].Text)
	}
	return r
}

var meRoot = Root{Path: "/me", AreaID: "a-me", Writable: true}

// The version rules hold for a write from a source as for one with content.
func TestWriteToolNeverOverwritesSilently(t *testing.T) {
	for _, mode := range []string{"content", "source"} {
		t.Run(mode, func(t *testing.T) { testWriteNeverOverwrites(t, mode) })
	}
}

func testWriteNeverOverwrites(t *testing.T, mode string) {
	s, b := newEnv(meRoot)
	// with is the arguments of a write of text in the test's mode.
	with := func(args map[string]any, text string) map[string]any {
		if mode == "source" {
			args["source"] = dataURL(text)
		} else {
			args["content"] = text
		}
		return args
	}

	v1 := b.fs.put("a-me", "/notes.txt", "original")

	text := invoke(t, s, "write", with(map[string]any{"path": "/me/notes.txt"}, "mine")).wantError(t, "files.exists")
	if !strings.Contains(text, "read") || !strings.Contains(text, "expected_version") {
		t.Fatalf("error text %q does not tell the model to read first", text)
	}
	if got, _ := b.fs.get("a-me", "/notes.txt"); got != "original" || b.fs.writes != 0 {
		t.Fatalf("file = %q after %d writes; want the original untouched", got, b.fs.writes)
	}

	// Someone else wrote meanwhile: the version the model holds is stale.
	b.fs.put("a-me", "/notes.txt", "theirs")
	r := invoke(t, s, "write", with(map[string]any{"path": "/me/notes.txt", "expected_version": v1}, "mine")).wantOK(t)
	conflict, _ := r.m["conflict_path"].(string)
	if !strings.HasPrefix(conflict, "/me/notes (conflict u1 ") {
		t.Fatalf("conflict_path = %q; want a conflict copy under the root path", conflict)
	}
	if msg, _ := r.m["message"].(string); !strings.Contains(msg, conflict) {
		t.Fatalf("message %q does not say where the content went", msg)
	}
	if got, _ := b.fs.get("a-me", "/notes.txt"); got != "theirs" {
		t.Fatalf("original = %q; want it unchanged", got)
	}
	if got, _ := b.fs.get("a-me", strings.TrimPrefix(conflict, "/me")); got != "mine" {
		t.Fatalf("conflict copy = %q; want the model's content", got)
	}

	// The current version, "*" and a new path all write.
	v3 := b.fs.put("a-me", "/notes.txt", "v3")
	invoke(t, s, "write", with(map[string]any{"path": "/me/notes.txt", "expected_version": v3}, "x")).wantOK(t)
	invoke(t, s, "write", with(map[string]any{"path": "/me/notes.txt", "expected_version": "*"}, "y")).wantOK(t)
	if got, _ := b.fs.get("a-me", "/notes.txt"); got != "y" {
		t.Fatalf("file = %q; want the last write's bytes", got)
	}
	r = invoke(t, s, "write", with(map[string]any{"path": "/me/new/dir.txt"}, "z")).wantOK(t)
	if r.m["version"] == "" || r.m["path"] != "/me/new/dir.txt" {
		t.Fatalf("new file result = %v", r.m)
	}
}

func TestEditRequiresUniqueMatch(t *testing.T) {
	s, b := newEnv(meRoot)
	b.fs.put("a-me", "/f.txt", "one two one")

	invoke(t, s, "edit", map[string]any{"path": "/me/f.txt", "old_string": "one", "new_string": "1"}).wantError(t, "files.edit_ambiguous")
	invoke(t, s, "edit", map[string]any{"path": "/me/f.txt", "old_string": "three", "new_string": "3"}).wantError(t, "files.edit_no_match")
	if got, _ := b.fs.get("a-me", "/f.txt"); got != "one two one" {
		t.Fatalf("content = %q after refused edits", got)
	}
	r := invoke(t, s, "edit", map[string]any{"path": "/me/f.txt", "old_string": "two", "new_string": "2"}).wantOK(t)
	if got, _ := b.fs.get("a-me", "/f.txt"); got != "one 2 one" || r.m["replacements"] != float64(1) {
		t.Fatalf("content = %q, result %v; want the unique replacement", got, r.m)
	}
	invoke(t, s, "edit", map[string]any{"path": "/me/f.txt", "old_string": "one", "new_string": "1", "replace_all": true}).wantOK(t)
	if got, _ := b.fs.get("a-me", "/f.txt"); got != "1 2 1" {
		t.Fatalf("content = %q; want every occurrence replaced", got)
	}
	invoke(t, s, "edit", map[string]any{"path": "/me/f.txt", "old_string": "1", "new_string": "x", "replace_all": true, "expected_version": "old"}).wantError(t, "files.stale")
}

func TestReadCapsAndBinary(t *testing.T) {
	s, b := newEnv(meRoot)
	line := strings.Repeat("a", 10<<10-1) + "\n"
	b.fs.put("a-me", "/big.txt", strings.Repeat(line, 30)) // 300 KiB
	r := invoke(t, s, "read", map[string]any{"path": "/me/big.txt", "limit_lines": 100}).wantOK(t)
	if got := len(r.m["content"].(string)); got != 256<<10 || r.m["truncated"] != true {
		t.Fatalf("read returned %d bytes, truncated=%v; want 256 KiB and truncated", got, r.m["truncated"])
	}

	b.fs.put("a-me", "/lines.txt", "a\nb\nc\nd\n")
	r = invoke(t, s, "read", map[string]any{"path": "/me/lines.txt", "offset_line": 2, "limit_lines": 2}).wantOK(t)
	if r.m["content"] != "b\nc\n" || r.m["truncated"] != true || r.m["next_offset_line"] != float64(4) {
		t.Fatalf("line window = %v", r.m)
	}
	r = invoke(t, s, "read", map[string]any{"path": "/me/lines.txt", "offset_line": 4}).wantOK(t)
	if r.m["content"] != "d\n" || r.m["truncated"] != false {
		t.Fatalf("last line = %v", r.m)
	}
	r = invoke(t, s, "read", map[string]any{"path": "/me/lines.txt", "offset_byte": 2, "limit_bytes": 3}).wantOK(t)
	if r.m["content"] != "b\nc" || r.m["truncated"] != true {
		t.Fatalf("byte window = %v", r.m)
	}

	invoke(t, s, "read", map[string]any{"path": "/me/missing.txt"}).wantError(t, "files.not_found")
}

// A binary file up to 20 MiB comes back as its metadata and the bytes as an
// embedded resource under its file:// path; a larger one as the metadata and
// the download path, without the bytes.
func TestReadBinary(t *testing.T) {
	s, b := newEnv(meRoot)
	png := "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"
	v := b.fs.put("a-me", "/pics/a b#1.png", png)
	r := invoke(t, s, "read", map[string]any{"path": "/me/pics/a b#1.png"}).wantOK(t)
	if len(r.res.Content) != 2 || r.res.Content[0].Type != "text" {
		t.Fatalf("binary read = %+v; want a text block and a resource", r.res.Content)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(r.res.Content[0].Text), &meta); err != nil {
		t.Fatalf("metadata %q is not JSON: %v", r.res.Content[0].Text, err)
	}
	want := map[string]any{"path": "/me/pics/a b#1.png", "type": "file", "size": float64(len(png)), "version": v, "binary": true}
	for k, w := range want {
		if meta[k] != w {
			t.Errorf("metadata %s = %v; want %v", k, meta[k], w)
		}
	}
	if _, has := meta["content"]; has {
		t.Errorf("metadata carries content: %v", meta)
	}
	res := r.res.Content[1]
	if res.Type != "resource" || string(res.Data) != png || res.MimeType != "image/png" ||
		res.URI != "file:///me/pics/a%20b%231.png" || res.Name != "a b#1.png" {
		t.Fatalf("resource = %+v; want the bytes as image/png under the escaped file:// path", res)
	}
	if mcpgw.FileName(res) != "a b#1.png" {
		t.Fatalf("FileName = %q; want the base name", mcpgw.FileName(res))
	}

	// A name that is no clean file name is left out; the type names the file.
	b.fs.put("a-me", "/x\u202e.bin", "\x00\x01")
	r = invoke(t, s, "read", map[string]any{"path": "/me/x\u202e.bin"}).wantOK(t)
	if got := r.res.Content[1]; got.Name != "" || got.MimeType != "application/octet-stream" {
		t.Fatalf("resource = %+v; want no name and the sniffed type", got)
	}

	// Over 20 MiB by the node's size: the download answer, no bytes.
	b.fs.putSized("a-me", "/huge.bin", "PNG\x00\x01\x02", 20<<20+1)
	r = invoke(t, s, "read", map[string]any{"path": "/me/huge.bin"}).wantOK(t)
	if len(r.res.Content) != 1 || r.m["binary"] != true || r.m["size"] != float64(20<<20+1) {
		t.Fatalf("large binary read = %+v; want the metadata alone", r.res.Content)
	}
	if _, has := r.m["content"]; has {
		t.Fatalf("large binary read = %v; want no content", r.m)
	}
	if d, _ := r.m["download"].(string); d != "/api/portal/files/content?path=%2Fme%2Fhuge.bin" {
		t.Fatalf("download = %q", d)
	}
	if msg, _ := r.m["message"].(string); !strings.Contains(msg, "too large to read") {
		t.Fatalf("message = %q; want it to say the file is too large to read", msg)
	}

	// A stale node size does not let more than 20 MiB through.
	b.fs.putSized("a-me", "/grown.bin", "\x00"+strings.Repeat("x", 20<<20), 10)
	r = invoke(t, s, "read", map[string]any{"path": "/me/grown.bin"}).wantOK(t)
	if len(r.res.Content) != 1 || r.m["download"] == nil {
		t.Fatalf("grown binary read = %+v; want the download answer", r.res.Content)
	}
	// It reports the size the read found (at least the cap plus one byte), not
	// the stale one.
	if r.m["size"] != float64(20<<20+1) {
		t.Fatalf("grown binary size = %v; want the %d bytes the read found", r.m["size"], 20<<20+1)
	}

	// An office document sniffs as a zip; its extension names the type, as
	// the file sources of the other tools type it (mcpgw.AreaFileType).
	b.fs.put("a-me", "/r.docx", "PK\x03\x04\x14\x00\x06\x00word/document.xml")
	r = invoke(t, s, "read", map[string]any{"path": "/me/r.docx"}).wantOK(t)
	if got := r.res.Content[1].MimeType; got != "application/vnd.openxmlformats-officedocument.wordprocessingml.document" {
		t.Fatalf("docx type = %q; want the docx type", got)
	}
}

// A write from a source stores the resolved bytes as they are: a data: URL, a
// chat reference and an area path all go through the resolver, inside the
// call's chat and bounded by 20 MiB.
func TestWriteFromSource(t *testing.T) {
	b := &fakeBackend{roots: []Root{meRoot}, fs: newMemFS()}
	img := "\x89PNG\r\n\x1a\n\x00binary"
	fr := &fakeResolver{
		files: map[string]filesrc.File{"blob_abc": {Data: []byte(img), MimeType: "image/png", Name: "file.png"}},
		errs: map[string]error{
			"blob_other": areas.ErrNotFound,
			"blob_out":   filesrc.ErrNotInChat,
			"blob_big":   filesrc.ErrTooLarge,
			"ftp://x":    fmt.Errorf("%w: not a known kind", filesrc.ErrInvalid),
		},
	}
	s := New(b, Options{Files: fr})

	r := invoke(t, s, "write", map[string]any{"path": "/me/data.bin", "source": dataURL("a\x00b")}).wantOK(t)
	if got, _ := b.fs.get("a-me", "/data.bin"); got != "a\x00b" || r.m["size"] != float64(3) {
		t.Fatalf("file = %q, result %v; want the data: URL's bytes", got, r.m)
	}
	invoke(t, s, "write", map[string]any{"path": "/me/pic.png", "source": "blob_abc"}).wantOK(t)
	if got, _ := b.fs.get("a-me", "/pic.png"); got != img {
		t.Fatalf("file = %q; want the chat file's bytes", got)
	}
	for i, limit := range fr.limits {
		if limit != 20<<20 || fr.chats[i] != "chat1" || fr.policies[i] != mcpconf.SaveToFilesRules {
			t.Fatalf("resolve %d: limit %d in chat %q under %q; want 20 MiB inside chat1 under the files rules", i, limit, fr.chats[i], fr.policies[i])
		}
	}

	writes := b.fs.writes
	for ref, want := range map[string]struct{ code, text string }{
		"blob_other": {"files.not_found", ""},
		"blob_out":   {"invalid_arguments", "a chat reference only works inside its chat"},
		"blob_big":   {"files.too_large", "20971520"},
		"ftp://x":    {"invalid_arguments", "not a known kind"},
	} {
		text := invoke(t, s, "write", map[string]any{"path": "/me/new.bin", "source": ref}).wantError(t, want.code)
		if !strings.Contains(text, want.text) {
			t.Errorf("%s: error %q; want it to contain %q", ref, text, want.text)
		}
	}
	if b.fs.writes != writes || len(b.ensured) != 0 {
		t.Fatalf("refused sources wrote %d times", b.fs.writes-writes)
	}

	// Without a resolver a source is refused with the code every built-in
	// answers on a gateway without a file backend, and content still works.
	s = New(b, Options{})
	text := invoke(t, s, "write", map[string]any{"path": "/me/n.bin", "source": "blob_abc"}).wantError(t, filesrc.CodeUnavailable)
	if !strings.Contains(text, "content") {
		t.Fatalf("error %q does not point at content", text)
	}
	invoke(t, s, "write", map[string]any{"path": "/me/n.txt", "content": "hi"}).wantOK(t)
}

// A write from a source into a read-only root is refused before the source
// is resolved: nothing is read for a write that cannot happen.
func TestWriteFromSourceIntoReadOnlyRoot(t *testing.T) {
	ro := Root{Path: "/project/p", AreaID: "a-p", Writable: false}
	b := &fakeBackend{roots: []Root{meRoot, ro}, fs: newMemFS()}
	fr := &fakeResolver{files: map[string]filesrc.File{"blob_abc": {Data: []byte("x"), MimeType: "text/plain"}}}
	s := New(b, Options{Files: fr})
	invoke(t, s, "write", map[string]any{"path": "/project/p/a.txt", "source": "blob_abc"}).wantError(t, "files.read_only")
	if len(fr.calls) != 0 || b.fs.writes != 0 {
		t.Fatalf("resolved %v and wrote %d times; want neither", fr.calls, b.fs.writes)
	}
}

// write takes exactly one of content and source; an empty content counts.
func TestWriteNeedsContentOrSource(t *testing.T) {
	s, b := newEnv(meRoot)
	for name, args := range map[string]map[string]any{
		"neither":       {"path": "/me/a.txt"},
		"both":          {"path": "/me/a.txt", "content": "x", "source": dataURL("y")},
		"empty content": {"path": "/me/a.txt", "content": "", "source": dataURL("y")},
		"empty source":  {"path": "/me/a.txt", "content": "x", "source": ""},
	} {
		text := invoke(t, s, "write", args).wantError(t, "invalid_arguments")
		if !strings.Contains(text, "content") || !strings.Contains(text, "source") {
			t.Errorf("%s: error %q does not name content and source", name, text)
		}
	}
	if b.fs.writes != 0 {
		t.Fatalf("%d writes; want none", b.fs.writes)
	}
	invoke(t, s, "write", map[string]any{"path": "/me/empty.txt", "content": ""}).wantOK(t)
	if got, ok := b.fs.get("a-me", "/empty.txt"); !ok || got != "" {
		t.Fatalf("empty content = %q, %v; want an empty file", got, ok)
	}
}

func TestSearchCaps(t *testing.T) {
	s, b := newEnv(meRoot)
	for i := range 250 {
		b.fs.put("a-me", fmt.Sprintf("/d/f%03d.txt", i), "needle here\n")
	}
	b.fs.put("a-me", "/a-huge.txt", strings.Repeat("needle\n", 300<<10)) // over 1 MiB
	r := invoke(t, s, "search", map[string]any{"path": "/me", "content": "need.e", "max_results": 500}).wantOK(t)
	if n := len(r.m["results"].([]any)); n != 200 || r.m["truncated"] != true {
		t.Fatalf("%d results, truncated=%v; want 200 and truncated", n, r.m["truncated"])
	}
	if r.m["skipped_large"] != float64(1) {
		t.Fatalf("skipped_large = %v; want the 2 MiB file counted", r.m["skipped_large"])
	}

	r = invoke(t, s, "search", map[string]any{"name_glob": "f00?.txt"}).wantOK(t)
	if n := len(r.m["results"].([]any)); n != 10 || r.m["truncated"] != false {
		t.Fatalf("glob search = %d results truncated=%v; want 10", n, r.m["truncated"])
	}
	r = invoke(t, s, "search", map[string]any{"name_glob": "f001.txt", "content": "needle"}).wantOK(t)
	first := r.m["results"].([]any)[0].(map[string]any)
	if first["path"] != "/me/d/f001.txt" || first["line"] != float64(1) || first["text"] != "needle here" {
		t.Fatalf("content hit = %v", first)
	}
	invoke(t, s, "search", map[string]any{"content": "("}).wantError(t, "files.invalid_pattern")
	invoke(t, s, "search", map[string]any{"name_glob": "[a"}).wantError(t, "files.invalid_pattern")
}

func TestReadOnlyRootRefusesWrites(t *testing.T) {
	s, b := newEnv(Root{Path: "/project/p", AreaID: "a-p", Writable: false}, Root{Path: "/chat", Writable: false})
	b.fs.put("a-p", "/x.txt", "x")
	for tool, args := range map[string]any{
		"write":  map[string]any{"path": "/project/p/y.txt", "content": "y"},
		"edit":   map[string]any{"path": "/project/p/x.txt", "old_string": "x", "new_string": "y"},
		"mkdir":  map[string]any{"path": "/project/p/d"},
		"move":   map[string]any{"from": "/project/p/x.txt", "to": "/project/p/z.txt"},
		"delete": map[string]any{"path": "/project/p/x.txt"},
		"write2": map[string]any{"path": "/chat/y.txt", "content": "y"},
	} {
		tool = strings.TrimSuffix(tool, "2")
		invoke(t, s, tool, args).wantError(t, "files.read_only")
	}
	if b.fs.writes != 0 || len(b.ensured) != 0 {
		t.Fatalf("%d writes and %d EnsureArea calls on read-only roots; want none", b.fs.writes, len(b.ensured))
	}
	if got, _ := b.fs.get("a-p", "/x.txt"); got != "x" {
		t.Fatalf("file = %q; want it untouched", got)
	}
	invoke(t, s, "read", map[string]any{"path": "/project/p/x.txt"}).wantOK(t)
}

func TestRootWithoutAreaReadsEmptyAndWriteCreatesIt(t *testing.T) {
	s, b := newEnv(Root{Path: "/chat", Writable: true})
	if r := invoke(t, s, "list", map[string]any{"path": "/chat"}).wantOK(t); len(r.m["entries"].([]any)) != 0 {
		t.Fatalf("list = %v; want empty", r.m)
	}
	if r := invoke(t, s, "stat", map[string]any{"path": "/chat"}).wantOK(t); r.m["type"] != "dir" {
		t.Fatalf("stat of the root = %v; want a dir", r.m)
	}
	invoke(t, s, "stat", map[string]any{"path": "/chat/a.txt"}).wantError(t, "files.not_found")
	invoke(t, s, "read", map[string]any{"path": "/chat/a.txt"}).wantError(t, "files.not_found")
	invoke(t, s, "delete", map[string]any{"path": "/chat/a.txt"}).wantError(t, "files.not_found")
	if r := invoke(t, s, "search", map[string]any{"content": "x"}).wantOK(t); len(r.m["results"].([]any)) != 0 {
		t.Fatalf("search = %v; want empty", r.m)
	}
	if len(b.ensured) != 0 {
		t.Fatalf("reads created an area: %v", b.ensured)
	}
	r := invoke(t, s, "write", map[string]any{"path": "/chat/a.txt", "content": "hi"}).wantOK(t)
	if len(b.ensured) != 1 || r.m["path"] != "/chat/a.txt" {
		t.Fatalf("ensured %v, result %v; want one EnsureArea and the model path", b.ensured, r.m)
	}
	if got, _ := b.fs.get("area-chat", "/a.txt"); got != "hi" {
		t.Fatalf("stored %q in area-chat", got)
	}
	if b.chatIDs[0] != "chat1" {
		t.Fatalf("Roots saw chat id %q; want chat1", b.chatIDs[0])
	}
}

func TestListRootsAndNesting(t *testing.T) {
	s, b := newEnv(meRoot, Root{Path: "/me/groups/a", AreaID: "a-g", Writable: false})
	b.fs.put("a-me", "/x/y.txt", "1")
	b.fs.put("a-g", "/z.txt", "2")
	r := invoke(t, s, "list", map[string]any{"path": "/"}).wantOK(t)
	entries := r.m["entries"].([]any)
	if len(entries) != 2 || entries[0].(map[string]any)["path"] != "/me" || entries[1].(map[string]any)["writable"] != false {
		t.Fatalf("root listing = %v", entries)
	}
	r = invoke(t, s, "list", map[string]any{"path": "/me", "depth": 9}).wantOK(t)
	if n := len(r.m["entries"].([]any)); n != 1 || r.m["entries"].([]any)[0].(map[string]any)["path"] != "/me/x/y.txt" {
		t.Fatalf("list /me = %v", r.m)
	}
	r = invoke(t, s, "list", map[string]any{"path": "/me/groups/a"}).wantOK(t)
	if r.m["entries"].([]any)[0].(map[string]any)["path"] != "/me/groups/a/z.txt" {
		t.Fatalf("group list = %v", r.m)
	}
}

func TestMoveDeleteMkdir(t *testing.T) {
	s, b := newEnv(meRoot, Root{Path: "/chat", AreaID: "a-c", Writable: true})
	v := b.fs.put("a-me", "/a.txt", "a")
	invoke(t, s, "mkdir", map[string]any{"path": "/me/dir"}).wantOK(t)
	r := invoke(t, s, "move", map[string]any{"from": "/me/a.txt", "to": "/me/dir/b.txt"}).wantOK(t)
	if r.m["path"] != "/me/dir/b.txt" {
		t.Fatalf("move = %v", r.m)
	}
	invoke(t, s, "move", map[string]any{"from": "/me/dir/b.txt", "to": "/chat/b.txt"}).wantError(t, "files.cross_root")
	invoke(t, s, "delete", map[string]any{"path": "/me/dir/b.txt", "expected_version": v + "x"}).wantError(t, "files.stale")
	invoke(t, s, "delete", map[string]any{"path": "/me/dir/b.txt", "expected_version": v}).wantOK(t)
	invoke(t, s, "delete", map[string]any{"path": "/me/dir/b.txt"}).wantError(t, "files.not_found")
	if len(b.fs.writers) != 0 {
		t.Fatalf("unexpected writes %v", b.fs.writers)
	}
}

func TestSplitLongestRoot(t *testing.T) {
	roots := []Root{{Path: "/me", AreaID: "me"}, {Path: "/me/groups/a", AreaID: "ga"}, {Path: "/mex", AreaID: "mex"}}
	cases := []struct{ in, area, inner string }{
		{"/me/groups/a/x", "ga", "/x"},
		{"/me/groups/a", "ga", "/"},
		{"/me/groups/b/x", "me", "/groups/b/x"},
		{"/me", "me", "/"},
		{"/mex/y", "mex", "/y"},
	}
	for _, c := range cases {
		root, inner, err := Split(roots, c.in)
		if err != nil || root.AreaID != c.area || inner != c.inner {
			t.Errorf("Split(%q) = %s %q %v; want %s %q", c.in, root.AreaID, inner, err, c.area, c.inner)
		}
	}
	for in, code := range map[string]string{"/other": "files.not_found", "/": "files.not_found", "/me2/x": "files.not_found", "me/x": "files.invalid_path", "/me/../x": "files.invalid_path", "/me//x": "files.invalid_path"} {
		_, _, err := Split(roots, in)
		if pe, ok := err.(*PathError); !ok || pe.Code != code {
			t.Errorf("Split(%q) error = %v; want %s", in, err, code)
		}
	}
}

func TestToolsAreStaticAndReadOnlyFlagged(t *testing.T) {
	s, _ := newEnv()
	tools, err := s.Tools(context.Background(), principal(), routing.McpServer{})
	if err != nil {
		t.Fatal(err)
	}
	readOnly := map[string]bool{"list": true, "stat": true, "read": true, "search": true}
	if len(tools) != 9 {
		t.Fatalf("%d tools; want 9", len(tools))
	}
	for _, tl := range tools {
		if tl.ReadOnly != readOnly[tl.Name] {
			t.Errorf("%s ReadOnly = %v", tl.Name, tl.ReadOnly)
		}
		var sch map[string]any
		if err := json.Unmarshal(tl.InputSchema, &sch); err != nil || sch["type"] != "object" {
			t.Errorf("%s schema = %s", tl.Name, tl.InputSchema)
		}
	}
	if res, _ := s.Call(context.Background(), principal(), routing.McpServer{}, "nope", nil); res.ErrorCode != "unknown_tool" {
		t.Errorf("unknown tool = %+v", res)
	}
}

func TestWriterNamesThePersonForPortalPrincipals(t *testing.T) {
	cases := []struct {
		name string
		tok  auth.Token
		want string
	}{
		{"portal session", auth.Token{UserID: "u1", Name: "Ada Lovelace"}, "Ada Lovelace"},
		{"portal chat run-as token", auth.Token{ID: "t1", UserID: "u1", Name: "Run token", PortalChat: true}, "u1"},
		{"portal session without a name", auth.Token{UserID: "u1"}, "u1"},
		{"bearer token keeps the user id", auth.Token{ID: "t1", UserID: "u1", Name: "CI token"}, "u1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &call{p: mcpgw.Principal{Token: tc.tok}}
			if got := c.writer(); got != tc.want {
				t.Fatalf("writer = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRefusedDetail(t *testing.T) {
	err := fmt.Errorf("wrapped: %w", Refuse("files.module_disabled", "the files module is switched off"))
	if code, detail, ok := RefusedDetail(err); !ok || code != "files.module_disabled" || detail != "the files module is switched off" {
		t.Fatalf("RefusedDetail = %q %q %v", code, detail, ok)
	}
	if _, _, ok := RefusedDetail(errors.New("other")); ok {
		t.Fatal("a plain error is not a refusal")
	}
}

func TestCreateWritesOnlyNewFiles(t *testing.T) {
	_, b := newEnv(meRoot, Root{Path: "/project/p", AreaID: "a-p", Writable: false}, Root{Path: "/chat", Writable: true})
	b.fs.put("a-me", "/old.png", "original")
	ctx := context.Background()
	for p, want := range map[string]string{
		"/me/old.png":        "files.exists",
		"/project/p/new.png": "files.read_only",
		"/me":                "files.invalid_path",
		"/me/../x.png":       "files.invalid_path",
		"/elsewhere/x.png":   "files.not_found",
	} {
		_, err := Create(ctx, b, principal(), "", p, strings.NewReader("new"))
		res, ok := ToolErrorOf(err)
		if !ok || res.ErrorCode != want {
			t.Errorf("%s = %v (%+v); want %s", p, err, res, want)
		}
	}
	if got, _ := b.fs.get("a-me", "/old.png"); got != "original" || b.fs.writes != 0 {
		t.Fatalf("file = %q after %d writes; want nothing written", got, b.fs.writes)
	}
	saved, err := Create(ctx, b, principal(), "", "/chat/sub/new.png", strings.NewReader("new"))
	if err != nil || saved != "/chat/sub/new.png" || len(b.ensured) != 1 {
		t.Fatalf("new file = %q, %v (ensured %v); want it written into a new chat area", saved, err, b.ensured)
	}
	if got, _ := b.fs.get("area-chat", "/sub/new.png"); got != "new" || !slices.Equal(b.fs.writers, []string{"u1"}) {
		t.Fatalf("content %q by %v; want the bytes by the caller", got, b.fs.writers)
	}
	if _, ok := ToolErrorOf(errors.New("network down")); ok {
		t.Fatal("an upstream failure is no refusal")
	}
	if _, ok := ToolErrorOf(nil); ok {
		t.Fatal("no error is no refusal")
	}
}
