// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/logbuffer"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/tracing"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// testLayout is an OCI layout written by writeTestLayout: its index digest
// and its files by layout path.
type testLayout struct {
	indexDigest string
	files       map[string][]byte
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// writeTestLayout writes an OCI layout into dir: oci-layout, index.json
// naming an index blob, the index blob, and one blob per extra content (in
// reverse order, with scattered mtimes, so nothing about the files' order
// on disk carries into the tar).
func writeTestLayout(t *testing.T, dir string, extra ...[]byte) testLayout {
	t.Helper()
	index := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`)
	indexDigest := "sha256:" + sha256Hex(index)
	top, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"manifests":     []map[string]any{{"mediaType": "application/vnd.oci.image.index.v1+json", "digest": indexDigest, "size": len(index)}},
	})
	l := testLayout{indexDigest: indexDigest, files: map[string][]byte{
		"oci-layout":                       []byte(`{"imageLayoutVersion":"1.0.0"}`),
		"index.json":                       top,
		"blobs/sha256/" + sha256Hex(index): index,
	}}
	for _, b := range extra {
		l.files["blobs/sha256/"+sha256Hex(b)] = b
	}
	names := slices.Sorted(func(yield func(string) bool) {
		for n := range l.files {
			if !yield(n) {
				return
			}
		}
	})
	slices.Reverse(names)
	for i, name := range names {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, l.files[name], 0o600); err != nil {
			t.Fatal(err)
		}
		at := time.Date(2026, 1, 1+i, 0, 0, 0, 0, time.UTC)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	return l
}

func readTarLayout(t *testing.T, dir string) ([]byte, int64) {
	t.Helper()
	rc, size, err := tarLayout(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	raw, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return raw, size
}

// untar is the entries of a tar in order, with their content.
func untar(t *testing.T, raw []byte) ([]*tar.Header, map[string][]byte) {
	t.Helper()
	var hdrs []*tar.Header
	files := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(raw))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return hdrs, files
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		hdrs = append(hdrs, hdr)
		files[hdr.Name] = b
	}
}

func TestTarLayoutIsDeterministic(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	la := writeTestLayout(t, a, []byte("layer one"), []byte("config"))
	writeTestLayout(t, b, []byte("config"), []byte("layer one"))
	rawA, sizeA := readTarLayout(t, a)
	rawB, sizeB := readTarLayout(t, b)
	if int64(len(rawA)) != sizeA || int64(len(rawB)) != sizeB {
		t.Fatalf("sizes %d/%d, announced %d/%d", len(rawA), len(rawB), sizeA, sizeB)
	}
	if !bytes.Equal(rawA, rawB) {
		t.Fatal("the same layout gave two different tars")
	}
	if again, _ := readTarLayout(t, a); !bytes.Equal(again, rawA) {
		t.Fatal("a second tar of the same directory differs")
	}
	hdrs, files := untar(t, rawA)
	var names []string
	for _, h := range hdrs {
		names = append(names, h.Name)
		if h.Typeflag != tar.TypeReg || h.Mode != 0o644 || h.Uid != 0 || h.Gid != 0 || h.Uname != "" || !h.ModTime.Equal(time.Unix(0, 0)) {
			t.Fatalf("header %+v", h)
		}
	}
	var blobs []string
	for name := range la.files {
		if strings.HasPrefix(name, "blobs/") {
			blobs = append(blobs, name)
		}
	}
	slices.Sort(blobs)
	if want := append([]string{"oci-layout", "index.json"}, blobs...); !slices.Equal(names, want) {
		t.Fatalf("entries %v, want %v", names, want)
	}
	for name, content := range la.files {
		if !bytes.Equal(files[name], content) {
			t.Fatalf("%s differs", name)
		}
	}
}

func TestTarLayoutRefusesOddEntries(t *testing.T) {
	for name, mutate := range map[string]func(dir string) error{
		"no index.json": func(dir string) error { return os.Remove(filepath.Join(dir, "index.json")) },
		"a blob that is not a digest": func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "blobs", "sha256", "notahash"), []byte("x"), 0o600)
		},
		"a directory among the blobs": func(dir string) error {
			return os.Mkdir(filepath.Join(dir, "blobs", "sha256", strings.Repeat("a", 64)), 0o755)
		},
		"a symlinked blob": func(dir string) error {
			return os.Symlink(filepath.Join(dir, "oci-layout"), filepath.Join(dir, "blobs", "sha256", strings.Repeat("b", 64)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeTestLayout(t, dir)
			if err := mutate(dir); err != nil {
				t.Fatal(err)
			}
			if rc, _, err := tarLayout(dir); err == nil {
				rc.Close()
				t.Fatal("tarLayout accepted it")
			}
		})
	}
}

// importRecordingPortal answers the import's portal calls: the plan records
// the manifest it is given and answers plan, the upload target is listener,
// and chunks and outcomes are recorded.
type importRecordingPortal struct {
	portal.API
	mu        sync.Mutex
	manifests []portal.ReferenceImageManifest
	plan      func(m portal.ReferenceImageManifest) []portal.ReferenceImageImport
	listener  string
	targets   []string
	chunks    int
	outcomes  map[string]error
	invalid   int
	invalidAt []time.Time
	// settles counts SettleReferenceImageImports, which hands over
	// handover once.
	settles  int
	handover []portal.ReferenceImageImport
}

func (p *importRecordingPortal) SettleReferenceImageImports(context.Context, time.Time) ([]portal.ReferenceImageImport, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.settles++
	out := p.handover
	p.handover = nil
	return out, nil
}

func (p *importRecordingPortal) PlanReferenceImageImports(_ context.Context, m portal.ReferenceImageManifest, _ time.Time) ([]portal.ReferenceImageImport, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.manifests = append(p.manifests, m)
	if p.plan == nil {
		return nil, nil
	}
	return p.plan(m), nil
}

func (p *importRecordingPortal) NoteReferenceManifestInvalid(modTime time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.invalid++
	p.invalidAt = append(p.invalidAt, modTime)
}

func (p *importRecordingPortal) ReferenceImportUploadTarget(_ context.Context, serverID, jobID string) (portal.StorageListenerTarget, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.targets = append(p.targets, serverID+" "+jobID)
	return portal.StorageListenerTarget{BaseURL: p.listener, Secret: "upload-secret"}, nil
}

func (p *importRecordingPortal) NoteUploadChunk(string, time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.chunks++
}

func (p *importRecordingPortal) NoteReferenceImageImport(_ context.Context, jobID string, err error, _ time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.outcomes == nil {
		p.outcomes = map[string]error{}
	}
	p.outcomes[jobID] = err
}

// writeTestManifest writes the build manifest of one image, agent-codex in
// the layout directory agent-codex, into <dir>/images.
func writeTestManifest(t *testing.T, dir, builtAt, indexDigest string) string {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"schema": 1, "built_at": builtAt, "git_revision": "0123abcd",
		"images": []map[string]any{
			{"name": "agent-codex", "version_label": "2.16.1", "index_digest": indexDigest, "index_size": 90, "dir": "agent-codex"},
			{"name": "agent-claude", "error": "pack.rootfs_missing"},
		},
	})
	p := filepath.Join(dir, "images", "manifest.json")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestImportReferenceImagesStreamsChunks(t *testing.T) {
	dir := t.TempDir()
	layer := make([]byte, portal.StorageUploadChunkBytes+1<<20)
	if _, err := rand.Read(layer); err != nil {
		t.Fatal(err)
	}
	layout := writeTestLayout(t, filepath.Join(dir, "images", "agent-codex"), layer, []byte(`{"config":true}`))
	writeTestManifest(t, dir, "2027-01-01T10:00:00Z", layout.indexDigest)

	var (
		mu       sync.Mutex
		body     []byte
		requests int
	)
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests++
		if r.Method == http.MethodGet && r.URL.Path == "/v1/uploads/sjb_ref" {
			// The stream asks for the session before the first chunk.
			_, _ = fmt.Fprint(w, `{"files":[]}`)
			return
		}
		offset, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		if r.Method != http.MethodPut || r.URL.Path != "/v1/uploads/sjb_ref/files/0" || r.Header.Get("Authorization") != "Bearer upload-secret" ||
			err != nil || offset != int64(len(body)) || r.ContentLength > portal.StorageUploadChunkBytes {
			http.Error(w, `{"code":"upload.invalid_request"}`, http.StatusBadRequest)
			return
		}
		chunk, _ := io.ReadAll(r.Body)
		body = append(body, chunk...)
		_, _ = fmt.Fprintf(w, `{"received_bytes":%d,"complete":false}`, len(body))
	}))
	defer listener.Close()

	want, size := readTarLayout(t, filepath.Join(dir, "images", "agent-codex"))
	fp := &importRecordingPortal{listener: listener.URL, plan: func(m portal.ReferenceImageManifest) []portal.ReferenceImageImport {
		img := m.Images[0]
		return []portal.ReferenceImageImport{{JobID: "sjb_ref", ServerID: "srv_st", Name: img.Name, Dir: img.Dir, TarSize: img.TarSize}}
	}}
	s := &Server{Portal: fp, agentBinaryDir: dir}
	s.storageListener = newStorageListenerClient(func(context.Context) (string, error) { return "", nil })
	s.importReferenceImages(context.Background(), time.Now().UTC(), false)

	if len(fp.manifests) != 1 || fp.invalid != 0 {
		t.Fatalf("plans = %+v, invalid %d", fp.manifests, fp.invalid)
	}
	m := fp.manifests[0]
	if m.BuiltAt != "2027-01-01T10:00:00Z" || m.GitRevision != "0123abcd" || len(m.Images) != 2 ||
		m.Images[0].TarSize != size || m.Images[0].IndexDigest != layout.indexDigest || m.Images[1].Error != "pack.rootfs_missing" || m.Images[1].TarSize != 0 {
		t.Fatalf("manifest = %+v (tar size %d)", m, size)
	}
	if err, ok := fp.outcomes["sjb_ref"]; !ok || err != nil {
		t.Fatalf("outcomes = %v", fp.outcomes)
	}
	if requests != 3 || fp.chunks != 2 || len(fp.targets) != 3 || fp.targets[0] != "srv_st sjb_ref" {
		t.Fatalf("requests %d, chunks %d, targets %v", requests, fp.chunks, fp.targets)
	}
	if !bytes.Equal(body, want) {
		t.Fatalf("the listener got %d bytes, want the layout's tar of %d", len(body), len(want))
	}
	// The reassembled body is the layout: its index names the manifest's
	// index digest, and every blob is what its name says.
	_, files := untar(t, body)
	var top struct {
		Manifests []struct {
			Digest string `json:"digest"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(files["index.json"], &top); err != nil || len(top.Manifests) != 1 || top.Manifests[0].Digest != m.Images[0].IndexDigest {
		t.Fatalf("index.json = %s, %v", files["index.json"], err)
	}
	for name, content := range files {
		if h, ok := strings.CutPrefix(name, "blobs/sha256/"); ok && sha256Hex(content) != h {
			t.Fatalf("blob %s has digest %s", name, sha256Hex(content))
		}
	}
	if _, ok := files["blobs/sha256/"+strings.TrimPrefix(layout.indexDigest, "sha256:")]; !ok {
		t.Fatal("the index blob is missing")
	}
}

func TestImportReferenceImagesReportsAFailedStream(t *testing.T) {
	dir := t.TempDir()
	layout := writeTestLayout(t, filepath.Join(dir, "images", "agent-codex"), []byte("layer"))
	writeTestManifest(t, dir, "2027-01-01T10:00:00Z", layout.indexDigest)
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"code":"upload.not_found"}`, http.StatusNotFound)
	}))
	defer listener.Close()
	fp := &importRecordingPortal{listener: listener.URL, plan: func(m portal.ReferenceImageManifest) []portal.ReferenceImageImport {
		img := m.Images[0]
		return []portal.ReferenceImageImport{{JobID: "sjb_ref", ServerID: "srv_st", Name: img.Name, Dir: img.Dir, TarSize: img.TarSize}}
	}}
	s := &Server{Portal: fp, agentBinaryDir: dir}
	s.storageListener = newStorageListenerClient(func(context.Context) (string, error) { return "", nil })
	s.importReferenceImages(context.Background(), time.Now().UTC(), false)
	if err := fp.outcomes["sjb_ref"]; err == nil {
		t.Fatalf("outcomes = %v, want the failed stream", fp.outcomes)
	}
}

func TestReferenceManifestPollerReadsOnMtimeChange(t *testing.T) {
	dir := t.TempDir()
	layout := writeTestLayout(t, filepath.Join(dir, "images", "agent-codex"), []byte("layer"))
	fp := &importRecordingPortal{}
	s := &Server{Portal: fp, agentBinaryDir: dir}

	// No manifest yet: nothing is planned.
	s.importReferenceImages(context.Background(), time.Now().UTC(), false)
	if len(fp.manifests) != 0 {
		t.Fatalf("plans without a manifest = %+v", fp.manifests)
	}

	p := writeTestManifest(t, dir, "2027-01-01T10:00:00Z", layout.indexDigest)
	first := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(p, first, first); err != nil {
		t.Fatal(err)
	}
	s.importReferenceImages(context.Background(), time.Now().UTC(), false)
	// A rewrite that keeps the mtime is not read: the pass plans with what
	// it has.
	writeTestManifest(t, dir, "2027-01-02T10:00:00Z", layout.indexDigest)
	if err := os.Chtimes(p, first, first); err != nil {
		t.Fatal(err)
	}
	s.importReferenceImages(context.Background(), time.Now().UTC(), false)
	// A new mtime is.
	second := first.Add(time.Hour)
	if err := os.Chtimes(p, second, second); err != nil {
		t.Fatal(err)
	}
	s.importReferenceImages(context.Background(), time.Now().UTC(), false)
	var got []string
	for _, m := range fp.manifests {
		got = append(got, m.BuiltAt)
	}
	if want := []string{"2027-01-01T10:00:00Z", "2027-01-01T10:00:00Z", "2027-01-02T10:00:00Z"}; !slices.Equal(got, want) {
		t.Fatalf("planned builds %v, want %v", got, want)
	}

	// A manual import reads the manifest again whatever its mtime.
	writeTestManifest(t, dir, "2027-01-03T10:00:00Z", layout.indexDigest)
	if err := os.Chtimes(p, second, second); err != nil {
		t.Fatal(err)
	}
	s.importReferenceImages(context.Background(), time.Now().UTC(), true)
	if last := fp.manifests[len(fp.manifests)-1]; last.BuiltAt != "2027-01-03T10:00:00Z" {
		t.Fatalf("forced read = %+v", last)
	}
}

// TestImportReferenceImagesNotesAnInvalidManifest: a build manifest that
// cannot be decoded, or has another schema, is reported to the portal (which
// shows it) with the file's mtime, and nothing is planned.
func TestImportReferenceImagesNotesAnInvalidManifest(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "images"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "images", "manifest.json")
	fp := &importRecordingPortal{}
	s := &Server{Portal: fp, agentBinaryDir: dir}
	for i, raw := range []string{`{`, `{"schema":2,"built_at":"2027-01-01T10:00:00Z","images":[]}`} {
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		at := time.Date(2027, 1, 1, 10, i, 0, 0, time.UTC)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
		s.importReferenceImages(context.Background(), time.Now().UTC(), false)
		if fp.invalid != i+1 || len(fp.manifests) != 0 {
			t.Fatalf("%s: invalid %d, plans %d", raw, fp.invalid, len(fp.manifests))
		}
		if got := fp.invalidAt[i]; !got.Equal(at) {
			t.Fatalf("%s: noted with mtime %v, want %v", raw, got, at)
		}
	}
}

// TestStreamOfAChangedLayoutRereadsTheManifest: a layout whose tar size no
// longer matches the manifest's read fails its stream and makes the next
// pass read the manifest again, though its mtime stayed.
func TestStreamOfAChangedLayoutRereadsTheManifest(t *testing.T) {
	dir := t.TempDir()
	layout := writeTestLayout(t, filepath.Join(dir, "images", "agent-codex"), []byte("layer"))
	p := writeTestManifest(t, dir, "2027-01-01T10:00:00Z", layout.indexDigest)
	at := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
	fp := &importRecordingPortal{plan: func(m portal.ReferenceImageManifest) []portal.ReferenceImageImport {
		img := m.Images[0]
		return []portal.ReferenceImageImport{{JobID: "sjb_ref", ServerID: "srv_st", Name: img.Name, Dir: img.Dir, TarSize: img.TarSize}}
	}}
	s := &Server{Portal: fp, agentBinaryDir: dir}
	s.storageListener = newStorageListenerClient(func(context.Context) (string, error) { return "", nil })
	if _, ok, err := s.refImages.current(context.Background(), dir, false); !ok || err != nil {
		t.Fatalf("first read = %v, %v", ok, err)
	}
	// The layout grows after the read.
	writeTestLayout(t, filepath.Join(dir, "images", "agent-codex"), []byte("a larger layer than before, past one tar block"+strings.Repeat("x", 600)))
	s.importReferenceImages(context.Background(), time.Now().UTC(), false)
	if err := fp.outcomes["sjb_ref"]; !errors.Is(err, errReferenceLayoutChanged) {
		t.Fatalf("outcome = %v", err)
	}
	s.refImages.mu.Lock()
	loaded := s.refImages.loaded
	s.refImages.mu.Unlock()
	if loaded {
		t.Fatal("the poller keeps the stale manifest")
	}
}

// TestLayoutFilesRefusesAFileUSTARCannotHold: a layout file of 8 GiB or more
// is refused up front (the entry shows as import.entry_invalid) rather than
// failing every stream.
func TestLayoutFilesRefusesAFileUSTARCannotHold(t *testing.T) {
	dir := t.TempDir()
	writeTestLayout(t, dir, []byte("layer"))
	big := filepath.Join(dir, "blobs", "sha256", strings.Repeat("c", 64))
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	// Sparse: no disk is used.
	if err := f.Truncate(maxUSTARFileBytes + 1); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if _, err := layoutFiles(dir); !errors.Is(err, errReferenceLayoutInvalid) {
		t.Fatalf("layoutFiles = %v", err)
	}
	if err := os.Truncate(big, maxUSTARFileBytes); err != nil {
		t.Fatal(err)
	}
	if _, err := layoutFiles(dir); err != nil {
		t.Fatalf("layoutFiles at the limit = %v", err)
	}
}

// TestManualImportRunsUnderTheRolloutLoop: a manual import streams under
// the rollout loop's context, and not before the loop runs.
func TestManualImportRunsUnderTheRolloutLoop(t *testing.T) {
	dir := t.TempDir()
	layout := writeTestLayout(t, filepath.Join(dir, "images", "agent-codex"), []byte("layer"))
	writeTestManifest(t, dir, "2027-01-01T10:00:00Z", layout.indexDigest)
	fp := &importRecordingPortal{}
	s := &Server{Portal: fp, agentBinaryDir: dir}
	s.startManualReferenceImageImport(time.Now().UTC())
	if s.refImages.running.Load() {
		t.Fatal("an import started without the rollout loop")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.refImages.setLoopContext(ctx)
	s.startManualReferenceImageImport(time.Now().UTC())
	deadline := time.Now().Add(5 * time.Second)
	for {
		fp.mu.Lock()
		n := len(fp.manifests)
		fp.mu.Unlock()
		if n == 1 && !s.refImages.running.Load() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("plans = %d", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLoadReferenceImageManifest(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "images"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "images", "manifest.json")
	for name, raw := range map[string]string{
		"another schema": `{"schema":2,"built_at":"2027-01-01T10:00:00Z","images":[]}`,
		"not json":       `{`,
	} {
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := loadReferenceImageManifest(context.Background(), dir); err == nil {
			t.Fatalf("%s: loaded", name)
		}
	}
	// An entry whose directory escapes or whose layout is missing gets no
	// tar size (the portal does not import it).
	raw := `{"schema":1,"built_at":"2027-01-01T10:00:00Z","images":[
		{"name":"agent-codex","index_digest":"sha256:` + strings.Repeat("1", 64) + `","dir":"../agent-codex"},
		{"name":"agent-claude","index_digest":"sha256:` + strings.Repeat("2", 64) + `","dir":"agent-claude"}]}`
	if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
	m, mtime, err := loadReferenceImageManifest(context.Background(), dir)
	if err != nil || !mtime.Equal(at) || len(m.Images) != 2 || m.Images[0].TarSize != 0 || m.Images[1].TarSize != 0 {
		t.Fatalf("manifest = %+v, %v, %v", m, mtime, err)
	}
}

// rolloutImportPortal answers the switch passes of the rollout loop and
// records the import's plan.
type rolloutImportPortal struct{ *importRecordingPortal }

func (rolloutImportPortal) ApplyQueuedImageSwitches(context.Context, time.Time) error {
	return errors.New("store down")
}

func (rolloutImportPortal) AutoSwitchWorkloadImages(context.Context, time.Time) error { return nil }

func (rolloutImportPortal) ConfirmIdleImageSwitches(context.Context, time.Time) error { return nil }

func (rolloutImportPortal) RollBackFailedImageSwitches(context.Context, time.Time) error { return nil }

func (rolloutImportPortal) PreCopyWorkloadImages(context.Context, time.Time) error { return nil }

func (rolloutImportPortal) DetectWorkloadImageStalls(context.Context, time.Time) error { return nil }

func (rolloutImportPortal) HealWorkloadImageDrift(context.Context, time.Time) error { return nil }

// TestRolloutPassStartsReferenceImport: the rollout pass starts the import
// after the switch passes (a failing pass does not stop it), in the
// background, one at a time.
func TestRolloutPassStartsReferenceImport(t *testing.T) {
	dir := t.TempDir()
	layout := writeTestLayout(t, filepath.Join(dir, "images", "agent-codex"), []byte("layer"))
	writeTestManifest(t, dir, "2027-01-01T10:00:00Z", layout.indexDigest)
	fp := &importRecordingPortal{}
	s := &Server{Portal: rolloutImportPortal{fp}, agentBinaryDir: dir}
	s.workloadImageRolloutPass(context.Background(), time.Now().UTC())
	deadline := time.Now().Add(5 * time.Second)
	for {
		fp.mu.Lock()
		n := len(fp.manifests)
		fp.mu.Unlock()
		if n == 1 && !s.refImages.running.Load() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("plans = %d, running %v", n, s.refImages.running.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	// While an import runs, another start is a no-op.
	s.refImages.running.Store(true)
	s.startReferenceImageImport(context.Background(), time.Now().UTC(), true)
	time.Sleep(50 * time.Millisecond)
	fp.mu.Lock()
	defer fp.mu.Unlock()
	if len(fp.manifests) != 1 {
		t.Fatalf("plans while running = %d", len(fp.manifests))
	}
}

// TestImportWithoutAManifestStillSettles: with the build manifest removed,
// or unreadable, the import pass plans nothing but still lets the portal
// settle the earlier uploads, and streams the uploads a manual import handed
// over (final review B-M1).
func TestImportWithoutAManifestStillSettles(t *testing.T) {
	dir := t.TempDir()
	writeTestLayout(t, filepath.Join(dir, "images", "agent-codex"), []byte("layer"))
	_, size := readTarLayout(t, filepath.Join(dir, "images", "agent-codex"))
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"code":"upload.not_found"}`, http.StatusNotFound)
	}))
	defer listener.Close()
	fp := &importRecordingPortal{listener: listener.URL, handover: []portal.ReferenceImageImport{
		{JobID: "sjb_manual", ServerID: "srv_st", Name: "agent-codex", Dir: "agent-codex", TarSize: size},
	}}
	s := &Server{Portal: fp, agentBinaryDir: dir}
	s.storageListener = newStorageListenerClient(func(context.Context) (string, error) { return "", nil })
	s.importReferenceImages(context.Background(), time.Now().UTC(), false)
	if fp.settles != 1 || len(fp.manifests) != 0 {
		t.Fatalf("settles %d, plans %d without a manifest", fp.settles, len(fp.manifests))
	}
	if _, streamed := fp.outcomes["sjb_manual"]; !streamed || len(fp.targets) == 0 {
		t.Fatalf("the handed-over upload was not streamed: outcomes %v, targets %v", fp.outcomes, fp.targets)
	}
	// An unreadable manifest settles too, and is noted.
	if err := os.WriteFile(filepath.Join(dir, "images", "manifest.json"), []byte(`{`), 0o600); err != nil {
		t.Fatal(err)
	}
	s.importReferenceImages(context.Background(), time.Now().UTC(), false)
	if fp.settles != 2 || fp.invalid != 1 || len(fp.manifests) != 0 {
		t.Fatalf("settles %d, invalid %d, plans %d with an unreadable manifest", fp.settles, fp.invalid, len(fp.manifests))
	}
}

// shortUploadSessionWait makes the stream's wait for its upload session
// quick for the test.
func shortUploadSessionWait(t *testing.T, wait time.Duration) {
	t.Helper()
	w, first, maxRetry := referenceUploadSessionWait, referenceUploadSessionFirstRetry, referenceUploadSessionMaxRetry
	referenceUploadSessionWait, referenceUploadSessionFirstRetry, referenceUploadSessionMaxRetry = wait, 2*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() {
		referenceUploadSessionWait, referenceUploadSessionFirstRetry, referenceUploadSessionMaxRetry = w, first, maxRetry
	})
}

// sessionRaceListener is a storage listener that learns the upload session
// sjb_ref only after known status requests: until then every request
// answers 404 upload.session_unknown, as the agent does before it applied
// the transfer document. It records the bytes it took.
type sessionRaceListener struct {
	mu          sync.Mutex
	known       int
	gets, early int
	body        []byte
}

func (l *sessionRaceListener) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r.Method == http.MethodGet {
		l.gets++
	}
	if l.known < 0 || l.gets <= l.known {
		if r.Method == http.MethodPut {
			l.early++
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, `{"code":"upload.session_unknown"}`)
		return
	}
	if r.Method == http.MethodGet {
		_, _ = fmt.Fprint(w, `{"files":[]}`)
		return
	}
	chunk, _ := io.ReadAll(r.Body)
	l.body = append(l.body, chunk...)
	_, _ = fmt.Fprintf(w, `{"received_bytes":%d,"complete":false}`, len(l.body))
}

// TestStreamWaitsForTheUploadSession: the upload the portal just created
// reaches the storage agent asynchronously, so the listener does not know
// its session yet; the stream waits for it (probing the status with a
// backoff) and sends no chunk before, then streams the whole layout
// (live check, bug 1).
func TestStreamWaitsForTheUploadSession(t *testing.T) {
	shortUploadSessionWait(t, 5*time.Second)
	dir := t.TempDir()
	layout := writeTestLayout(t, filepath.Join(dir, "images", "agent-codex"), []byte("layer"))
	writeTestManifest(t, dir, "2027-01-01T10:00:00Z", layout.indexDigest)
	l := &sessionRaceListener{known: 3}
	listener := httptest.NewServer(l)
	defer listener.Close()
	fp := &importRecordingPortal{listener: listener.URL, plan: func(m portal.ReferenceImageManifest) []portal.ReferenceImageImport {
		img := m.Images[0]
		return []portal.ReferenceImageImport{{JobID: "sjb_ref", ServerID: "srv_st", Name: img.Name, Dir: img.Dir, TarSize: img.TarSize}}
	}}
	s := &Server{Portal: fp, agentBinaryDir: dir}
	s.storageListener = newStorageListenerClient(func(context.Context) (string, error) { return "", nil })
	s.importReferenceImages(context.Background(), time.Now().UTC(), false)

	if err, ok := fp.outcomes["sjb_ref"]; !ok || err != nil {
		t.Fatalf("outcomes = %v", fp.outcomes)
	}
	want, _ := readTarLayout(t, filepath.Join(dir, "images", "agent-codex"))
	if l.gets != 4 || l.early != 0 || !bytes.Equal(l.body, want) {
		t.Fatalf("status probes %d, chunks before the session %d, %d of %d bytes", l.gets, l.early, len(l.body), len(want))
	}
}

// TestStreamOfAnUnknownSessionFailsVisibly: a session the agent never
// learns ends the wait after referenceUploadSessionWait; the failure is
// logged with the fixed code upload.session_unknown (no error text) and
// recorded on the stream's span (live check, bug 1; Workload Images §18.6).
func TestStreamOfAnUnknownSessionFailsVisibly(t *testing.T) {
	shortUploadSessionWait(t, 50*time.Millisecond)
	logs := logbuffer.NewBuffer(256, logbuffer.LevelTrace)
	prev := slog.Default()
	slog.SetDefault(slog.New(logs.Handler(io.Discard)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	p, err := tracing.Setup(tracing.Options{Enabled: true, SampleRatio: 1}, logs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })

	dir := t.TempDir()
	layout := writeTestLayout(t, filepath.Join(dir, "images", "agent-codex"), []byte("layer"))
	writeTestManifest(t, dir, "2027-01-01T10:00:00Z", layout.indexDigest)
	l := &sessionRaceListener{known: -1}
	listener := httptest.NewServer(l)
	defer listener.Close()
	fp := &importRecordingPortal{listener: listener.URL, plan: func(m portal.ReferenceImageManifest) []portal.ReferenceImageImport {
		img := m.Images[0]
		return []portal.ReferenceImageImport{{JobID: "sjb_ref", ServerID: "srv_st", Name: img.Name, Dir: img.Dir, TarSize: img.TarSize}}
	}}
	s := &Server{Portal: fp, agentBinaryDir: dir}
	s.storageListener = newStorageListenerClient(func(context.Context) (string, error) { return "", nil })
	s.importReferenceImages(context.Background(), time.Now().UTC(), false)

	if err := fp.outcomes["sjb_ref"]; !errors.Is(err, errReferenceUploadSessionUnknown) {
		t.Fatalf("outcome = %v", err)
	}
	if l.gets < 2 || l.early != 0 {
		t.Fatalf("status probes %d, chunks %d", l.gets, l.early)
	}
	var line, span map[string]any
	for _, r := range logs.Snapshot() {
		switch {
		case r.Msg == "workload image: import: streaming failed":
			line = r.Attrs
		case r.Msg == "span" && r.Attrs["span"] == "gateway.WorkloadImageImport.stream":
			span = r.Attrs
		}
	}
	if line == nil || line["code"] != "upload.session_unknown" || line["job"] != "sjb_ref" || line["server"] != "srv_st" || line["image"] != "agent-codex" {
		t.Fatalf("line = %v", line)
	}
	if span == nil || span["status"] != "Error" {
		t.Fatalf("stream span = %v", span)
	}
}

// TestReferenceStreamCodes: every stream failure has a fixed code.
func TestReferenceStreamCodes(t *testing.T) {
	for err, want := range map[error]string{
		errReferenceUploadSessionUnknown:               "upload.session_unknown",
		errReferenceLayoutInvalid:                      "import.layout_invalid",
		fmt.Errorf("x: %w", errReferenceLayoutChanged): "import.layout_changed",
		errReferenceChunkRefused:                       "import.chunk_refused",
		errStorageAgentUnreachable:                     "storage.agent_unreachable",
		&storageListenerError{Status: http.StatusConflict, Code: "upload.offset_mismatch"}: "upload.offset_mismatch",
		&storageListenerError{Status: http.StatusNotFound, Code: "upload.session_unknown"}: "upload.session_unknown",
		&storageListenerError{Status: http.StatusTeapot, Code: "made.up"}:                  "storage.agent_bad_response",
		context.Canceled: "canceled",
		errors.New("open /var/lib/x: no such file"): "failed",
	} {
		if got := referenceStreamCode(err); got != want {
			t.Fatalf("code of %v = %q, want %q", err, got, want)
		}
	}
}
