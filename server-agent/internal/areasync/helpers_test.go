// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/areaclient"
	"op-ai-server-agent/internal/areacrypt"
	"op-ai-server-agent/internal/areastore"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testArea   = "far_0123456789abcdef0123456789abcdef"
	testRW     = "rw-secret-for-the-areasync-test"
	testRO     = "ro-secret-for-the-areasync-test"
	testAdmin  = "admin-secret-for-the-areasync-test"
	testWriter = "agent 01234567"
	gwWriter   = "alice"
)

// testNow is the clock of every copy in these tests, so conflict names are
// known.
var testNow = time.Date(2026, 12, 24, 10, 15, 0, 0, time.UTC)

func testKeys(t *testing.T) *areacrypt.Keys {
	t.Helper()
	k, err := areacrypt.Derive(testArea, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// fakeStore is the real storage listener code (internal/areastore) behind
// httptest, counting what reaches it: chunks put (each frame of a batch-put)
// and journal appends.
type fakeStore struct {
	srv       *httptest.Server
	keys      *areacrypt.Keys
	other     *areaclient.Client // another writer of the area (as the gateway)
	chunkPuts atomic.Int64
	appends   atomic.Int64
	// journalReads counts the journal page reads (a push or pull catching up);
	// the stream is not counted.
	journalReads atomic.Int64

	// down makes the store unreachable for the copies (503 to every
	// request); side reaches it anyway, as another host would.
	down atomic.Bool
	side *areaclient.Client
	// admin reaches the store past the partition with an admin key (to
	// break a lease).
	admin *areaclient.Client

	// markRefusal, when set, answers every snapshot mark put with
	// markRefusalStatus (409 when zero) and that area code instead of the
	// store.
	markRefusal       atomic.Pointer[string]
	markRefusalStatus atomic.Int32

	mu         sync.Mutex
	appendBody []byte
	onBatchGet func() // run (once) when a chunk batch-get arrives
}

// onNextBatchGet runs fn when the next chunk batch-get reaches the
// listener, before it is answered: a local write while a download is in
// flight.
func (st *fakeStore) onNextBatchGet(fn func()) {
	st.mu.Lock()
	st.onBatchGet = fn
	st.mu.Unlock()
}

func newStore(t *testing.T) *fakeStore {
	t.Helper()
	return newStoreWith(t, false)
}

// newStoreWith is newStore for an exclusive area when exclusive is set:
// every append needs the current lease's epoch.
func newStoreWith(t *testing.T, exclusive bool) *fakeStore {
	t.Helper()
	svc := areastore.New(t.TempDir(), time.Now)
	t.Cleanup(func() { _ = svc.Close() })
	svc.SetHeartbeat(20 * time.Millisecond)
	grant := transfer.AreaGrant{AreaID: testArea, Exclusive: exclusive}
	for _, k := range []struct{ secret, access string }{{testRW, "rw"}, {testRO, "ro"}, {testAdmin, "admin"}} {
		sum := sha256.Sum256([]byte(k.secret))
		grant.Keys = append(grant.Keys, transfer.AreaKey{SecretSHA256: hex.EncodeToString(sum[:]), Access: k.access})
	}
	svc.Apply(transfer.Document{Storage: &transfer.StorageSection{Areas: []transfer.AreaGrant{grant}}})
	st := &fakeStore{keys: testKeys(t)}
	h := svc.Handler()
	st.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if st.down.Load() {
			http.Error(w, "partitioned", http.StatusServiceUnavailable)
			return
		}
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chunks/batch-get"):
			st.mu.Lock()
			fn := st.onBatchGet
			st.onBatchGet = nil
			st.mu.Unlock()
			if fn != nil {
				fn()
			}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chunks/batch-put"):
			body, _ := io.ReadAll(r.Body)
			st.chunkPuts.Add(countFrames(body))
			r.Body = io.NopCloser(bytes.NewReader(body))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/snapshots") && st.markRefusal.Load() != nil:
			w.Header().Set("Content-Type", "application/json")
			status := int(st.markRefusalStatus.Load())
			if status == 0 {
				status = http.StatusConflict
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"code":"` + *st.markRefusal.Load() + `"}`))
			return
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/chunks/"):
			st.chunkPuts.Add(1)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/journal"):
			st.journalReads.Add(1)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/journal"):
			body, _ := io.ReadAll(r.Body)
			st.appends.Add(1)
			st.mu.Lock()
			st.appendBody = body
			st.mu.Unlock()
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(st.srv.Close)
	st.other = areaclient.New(areaclient.Target{BaseURL: st.srv.URL, Secret: testRW}, st.keys, nil)
	side := httptest.NewServer(h)
	t.Cleanup(side.Close)
	st.side = areaclient.New(areaclient.Target{BaseURL: side.URL, Secret: testRW}, st.keys, nil)
	st.admin = areaclient.New(areaclient.Target{BaseURL: side.URL, Secret: testAdmin}, st.keys, nil)
	return st
}

func countFrames(body []byte) int64 {
	var n int64
	for len(body) >= 4 {
		size := int(binary.BigEndian.Uint32(body))
		if 4+size > len(body) {
			break
		}
		body = body[4+size:]
		n++
	}
	return n
}

func (st *fakeStore) lastAppend() []byte {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.appendBody
}

func (st *fakeStore) target(secret string) areaclient.Target {
	return areaclient.Target{BaseURL: st.srv.URL, Secret: secret}
}

func (st *fakeStore) tree(t *testing.T) *areaclient.Tree {
	t.Helper()
	tr, err := st.other.LoadTree(context.Background())
	if err != nil {
		t.Fatalf("LoadTree: %v", err)
	}
	return tr
}

// put writes content at p as another writer would, over whatever is there,
// creating missing parent directories (but not replacing a non-directory on
// the way: a hostile writer may put below a symlink).
func (st *fakeStore) put(t *testing.T, p string, content []byte) {
	t.Helper()
	st.putWith(t, p, content, nil)
}

// putWith is put with the node edited by edit (a mode, an owner) first.
func (st *fakeStore) putWith(t *testing.T, p string, content []byte, edit func(*areaclient.Node)) {
	t.Helper()
	ctx := context.Background()
	var chunks []areaclient.Chunk
	var ids []string
	var sizes []int64
	ch := areacrypt.NewChunker(bytes.NewReader(content), st.keys.Gear())
	for {
		c, err := ch.Next(nil)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		id := st.keys.ChunkID(c)
		chunks, ids, sizes = append(chunks, areaclient.Chunk{ID: id, Plain: bytes.Clone(c)}), append(ids, id), append(sizes, int64(len(c)))
	}
	if err := st.other.PutBatch(ctx, chunks); err != nil {
		t.Fatal(err)
	}
	n := areaclient.Node{
		Type: areaclient.TypeFile, Size: int64(len(content)), MTime: time.Now().UTC(), Chunks: ids, Sizes: sizes,
	}
	if edit != nil {
		edit(&n)
	}
	st.appendNode(t, p, n)
}

func (st *fakeStore) putSymlink(t *testing.T, p, target string) {
	t.Helper()
	st.appendNode(t, p, areaclient.Node{Type: areaclient.TypeSymlink, Target: target, MTime: time.Now().UTC()})
}

func (st *fakeStore) appendNode(t *testing.T, p string, n areaclient.Node) {
	t.Helper()
	tr := st.tree(t)
	var entries []areaclient.Entry
	for _, d := range ancestors(p) {
		if _, ok := tr.Nodes[d]; ok {
			continue
		}
		e, err := st.other.PutEntry(d, areaclient.Node{Type: areaclient.TypeDir, MTime: time.Now().UTC()}, "", gwWriter)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, e)
	}
	e, err := st.other.PutEntry(p, n, tr.Nodes[p].VersionID, gwWriter)
	if err != nil {
		t.Fatal(err)
	}
	st.mustAppend(t, append(entries, e)...)
}

func (st *fakeStore) mustAppend(t *testing.T, entries ...areaclient.Entry) {
	t.Helper()
	if _, _, err := st.other.Append(context.Background(), entries, 0); err != nil {
		t.Fatalf("Append: %v", err)
	}
}

// del deletes p (and everything below it) as another writer would.
func (st *fakeStore) del(t *testing.T, p string) {
	t.Helper()
	tr := st.tree(t)
	var entries []areaclient.Entry
	paths := tr.Paths()
	for i := len(paths) - 1; i >= 0; i-- {
		q := paths[i]
		if q != p && !within(q, p) {
			continue
		}
		e, err := st.other.DeleteEntry(q, tr.Nodes[q].VersionID, gwWriter)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, e)
	}
	st.mustAppend(t, entries...)
}

// read returns the content of the file p in the area.
func (st *fakeStore) read(t *testing.T, p string) (string, bool) {
	t.Helper()
	n, ok := st.tree(t).Nodes[p]
	if !ok || n.Type != areaclient.TypeFile {
		return "", false
	}
	data, err := st.other.GetBatch(context.Background(), n.Chunks)
	if err != nil {
		t.Fatalf("GetBatch: %v", err)
	}
	return string(bytes.Join(data, nil)), true
}

// openCopy opens a working copy of the store's area in a fresh directory.
func openCopy(t *testing.T, st *fakeStore, edit func(*Spec)) (*Copy, string) {
	t.Helper()
	dir := t.TempDir()
	s := Spec{
		AreaID: testArea, Root: "/me", Keys: testKeys(t), Targets: []areaclient.Target{st.target(testRW)},
		Mode: ModeInterval, Writer: testWriter,
	}
	if edit != nil {
		edit(&s)
	}
	c, err := Open(dir, s, func() time.Time { return testNow })
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		_ = c.Close(context.Background())
		_ = c.Abort()
		makeWritable(dir)
	})
	return c, dir
}

// makeWritable undoes a read-only copy's modes so the test can clean up.
func makeWritable(dir string) {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o755)
		}
		return nil
	})
}

func mustPull(t *testing.T, c *Copy) {
	t.Helper()
	if err := c.Pull(context.Background()); err != nil {
		t.Fatalf("Pull: %v", err)
	}
}

func mustPush(t *testing.T, c *Copy) PushResult {
	t.Helper()
	res, err := c.Push(context.Background())
	if err != nil {
		t.Fatalf("Push: %v", err)
	}
	return res
}

// writeLocal writes a file in the working tree with an mtime that differs
// from anything written before (an edit within one mtime tick is otherwise
// invisible, as for any mtime-based sync).
func writeLocal(t *testing.T, dir, p, content string) {
	t.Helper()
	full := filepath.Join(dir, workDir, filepath.FromSlash(p[1:]))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	mtime := time.Now().Add(time.Duration(localEdits.Add(1)) * time.Second)
	if err := os.Chtimes(full, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

var localEdits atomic.Int64

// editLocal is writeLocal for a hook that runs off the test goroutine.
func editLocal(dir, p, content string) {
	full := filepath.Join(dir, workDir, filepath.FromSlash(p[1:]))
	_ = os.WriteFile(full, []byte(content), 0o644)
	mtime := time.Now().Add(time.Duration(localEdits.Add(1)) * time.Second)
	_ = os.Chtimes(full, mtime, mtime)
}

// setAsideHook installs testHookAside for the test.
func setAsideHook(t *testing.T, fn func(p string)) {
	t.Helper()
	testHookAside = fn
	t.Cleanup(func() { testHookAside = nil })
}

func readLocal(t *testing.T, dir, p string) (string, bool) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, workDir, filepath.FromSlash(p[1:])))
	if err != nil {
		return "", false
	}
	return string(data), true
}

// waitFor polls cond for up to d.
func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
