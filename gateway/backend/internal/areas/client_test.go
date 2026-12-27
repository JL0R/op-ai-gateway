// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net/http"
	"op-ai-gateway/internal/areacrypt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testAreaID = "far_0123456789abcdef0123456789abcdef"

// testClock is a settable clock safe for concurrent use.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock(t time.Time) *testClock { return &testClock{t: t} }

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type testEnv struct {
	t     *testing.T
	fake  *fakeStore
	keys  *areacrypt.Keys
	clock *testClock
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dek := bytes.Repeat([]byte{7}, 32)
	keys, err := areacrypt.Derive(testAreaID, dek)
	if err != nil {
		t.Fatal(err)
	}
	return &testEnv{
		t: t, fake: newFakeStore(t, testAreaID), keys: keys,
		clock: newTestClock(time.Date(2026, 12, 22, 10, 15, 0, 0, time.UTC)),
	}
}

func (e *testEnv) access(writable bool) Access {
	secret := e.fake.secret
	if !writable {
		secret = e.fake.roSecret
	}
	return Access{
		AreaID: testAreaID, Keys: e.keys, Writable: writable,
		Target: Target{BaseURL: e.fake.srv.URL, ServerName: "storage", Secret: secret},
	}
}

func (e *testEnv) client(writable bool) *Client {
	e.t.Helper()
	return e.clientFor(e.access(writable))
}

// clientFor is a client whose resolver answers acc for the test area.
func (e *testEnv) clientFor(acc Access) *Client {
	e.t.Helper()
	c := New(Options{
		Resolve: func(_ context.Context, areaID string) (Access, error) {
			if areaID != testAreaID {
				return Access{}, ErrNotFound
			}
			return acc, nil
		},
		HTTP: func(Target) *http.Client { return e.fake.srv.Client() },
		Now:  e.clock.Now,
	})
	e.t.Cleanup(c.Close)
	return c
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func readAll(t *testing.T, c *Client, path string) []byte {
	t.Helper()
	rc, _, err := c.Open(context.Background(), testAreaID, path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return b
}

// syncTree brings c's tree of the test area to the journal head now. A client
// learns of another client's write only through its subscription or a refresh
// (file-areas.md section 6), so a test that reads one client's write through
// another must sync it first rather than race the stream.
func syncTree(t *testing.T, c *Client) {
	t.Helper()
	ctx := context.Background()
	st, err := c.area(ctx, testAreaID, false)
	if err != nil {
		t.Fatalf("area: %v", err)
	}
	if err := st.refresh(ctx); err != nil {
		t.Fatalf("refresh: %v", err)
	}
}

func mustWrite(t *testing.T, c *Client, path string, data []byte, o WriteOptions) WriteResult {
	t.Helper()
	res, err := c.Write(context.Background(), testAreaID, path, bytes.NewReader(data), o)
	if err != nil {
		t.Fatalf("Write %s: %v", path, err)
	}
	return res
}

func listPaths(t *testing.T, c *Client, dir string) []string {
	t.Helper()
	nodes, err := c.List(context.Background(), testAreaID, dir, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	out := make([]string, len(nodes))
	for i, n := range nodes {
		out[i] = n.Type + " " + n.Path + " " + n.VersionID
	}
	return out
}

func TestWriteReadRoundTrip(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(true)
	ctx := context.Background()
	for _, size := range []int{0, 100 << 10, 9 << 20} {
		path := fmt.Sprintf("/data/f%d.bin", size)
		data := randomBytes(t, size)
		res := mustWrite(t, c, path, data, WriteOptions{Writer: "alice", Exec: size == 0})
		if res.ConflictPath != "" || res.Node.Path != path || res.Node.Size != int64(size) || res.Node.Type != "file" {
			t.Fatalf("write result %+v", res)
		}
		if got := readAll(t, c, path); !bytes.Equal(got, data) {
			t.Fatalf("size %d: content differs (%d bytes read)", size, len(got))
		}
		st, err := c.Stat(ctx, testAreaID, path)
		if err != nil || st.VersionID != res.Node.VersionID || st.Exec != (size == 0) || st.FileID != env.keys.FileID(path) {
			t.Fatalf("stat %+v %v", st, err)
		}
		// A fresh client sees the same through the journal alone.
		if got := readAll(t, env.client(false), path); !bytes.Equal(got, data) {
			t.Fatalf("size %d: fresh client read differs", size)
		}
	}
	big := readAll(t, c, "/data/f9437184.bin")
	off, n := int64(4<<20+12345), int64(2<<20)
	got, node, err := c.ReadRange(ctx, testAreaID, "/data/f9437184.bin", off, n)
	if err != nil || node.Size != 9<<20 {
		t.Fatalf("ReadRange: %v", err)
	}
	if !bytes.Equal(got, big[off:off+n]) {
		t.Fatal("ReadRange content differs")
	}
	// A fresh client has no chunk cached: it sizes the leading chunks from
	// the entry (no HEAD) and fetches only the ones the range covers.
	fresh := env.client(false)
	readsBefore, headsBefore := env.fake.chunkReadCount(), env.fake.chunkHeadCount()
	got, _, err = fresh.ReadRange(ctx, testAreaID, "/data/f9437184.bin", off, n)
	if err != nil || !bytes.Equal(got, big[off:off+n]) {
		t.Fatalf("fresh ReadRange: %v", err)
	}
	if reads, heads := env.fake.chunkReadCount()-readsBefore, env.fake.chunkHeadCount()-headsBefore; reads < 1 || heads != 0 {
		t.Fatalf("%d chunk requests with %d HEADs, want batch-gets only", reads, heads)
	}
	if huge, _, err := fresh.ReadRange(ctx, testAreaID, "/data/f9437184.bin", 1, 1<<62); err != nil || !bytes.Equal(huge, big[1:]) {
		t.Fatalf("ReadRange with a huge n: %d bytes, %v", len(huge), err)
	}
	tail, _, err := c.ReadRange(ctx, testAreaID, "/data/f9437184.bin", 9<<20-10, 100)
	if err != nil || !bytes.Equal(tail, big[9<<20-10:]) {
		t.Fatalf("ReadRange tail: %d bytes, %v", len(tail), err)
	}
	if d, err := c.Stat(ctx, testAreaID, "/data"); err != nil || d.Type != "dir" {
		t.Fatalf("parent dir: %+v %v", d, err)
	}
	if _, err := c.Stat(ctx, testAreaID, "/nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if _, err := c.Write(ctx, testAreaID, "/data/f0.bin", strings.NewReader("x"), WriteOptions{}); !errors.Is(err, ErrExists) {
		t.Fatalf("write over existing with empty base: %v", err)
	}
}

func TestWriteDedupsUnchangedChunks(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(true)
	data := randomBytes(t, 9<<20)
	mustWrite(t, c, "/big.bin", data, WriteOptions{Writer: "alice"})
	_, _, _, before := env.fake.counters()
	edited := append([]byte(nil), data...)
	copy(edited[5<<20:], "0123456789")
	res := mustWrite(t, c, "/big.bin", edited, WriteOptions{BaseVersion: "*", Writer: "alice"})
	_, _, _, after := env.fake.counters()
	if up := after - before; up > 3 || up < 1 {
		t.Fatalf("rewrite uploaded %d chunks, want 1..3", up)
	}
	if res.ConflictPath != "" {
		t.Fatalf("conflict on overwrite: %s", res.ConflictPath)
	}
	if !bytes.Equal(readAll(t, c, "/big.bin"), edited) {
		t.Fatal("edited content differs")
	}
}

func TestConcurrentWritersConflictCopy(t *testing.T) {
	env := newTestEnv(t)
	alice, bob := env.client(true), env.client(true)
	ctx := context.Background()
	base := mustWrite(t, alice, "/doc.txt", []byte("v1"), WriteOptions{Writer: "alice"})
	// Both clients have loaded the tree at the same base.
	if _, err := bob.Stat(ctx, testAreaID, "/doc.txt"); err != nil {
		t.Fatal(err)
	}
	// The subscriptions are held, as a lagging stream would be: no client learns
	// of another's write until it refreshes (see syncTree).
	env.fake.hold(true)
	ra := mustWrite(t, alice, "/doc.txt", []byte("alice v2"), WriteOptions{BaseVersion: base.Node.VersionID, Writer: "alice"})
	rb := mustWrite(t, bob, "/doc.txt", []byte("bob v2"), WriteOptions{BaseVersion: base.Node.VersionID, Writer: "bob"})
	if ra.ConflictPath != "" {
		t.Fatalf("first writer got a conflict copy %q", ra.ConflictPath)
	}
	const want = "/doc (conflict bob 2026-12-22 101500 UTC).txt"
	if rb.ConflictPath != want || rb.Node.Path != want {
		t.Fatalf("conflict path %q node %q, want %q", rb.ConflictPath, rb.Node.Path, want)
	}
	for _, c := range []*Client{alice, bob, env.client(false)} {
		syncTree(t, c)
		if got := string(readAll(t, c, "/doc.txt")); got != "alice v2" {
			t.Fatalf("doc.txt = %q", got)
		}
		if got := string(readAll(t, c, want)); got != "bob v2" {
			t.Fatalf("conflict copy = %q", got)
		}
	}
	env.fake.hold(false)

	// Truly concurrent: exactly one keeps the name, the other is a copy.
	cur, _ := alice.Stat(ctx, testAreaID, "/doc.txt")
	var wg sync.WaitGroup
	results := make([]WriteResult, 2)
	errs := make([]error, 2)
	for i, c := range []*Client{alice, bob} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = c.Write(ctx, testAreaID, "/doc.txt", strings.NewReader(fmt.Sprintf("race %d", i)),
				WriteOptions{BaseVersion: cur.VersionID, Writer: fmt.Sprintf("w%d", i)})
		}()
	}
	wg.Wait()
	reader := env.client(false)
	copies := 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("racer %d: %v", i, errs[i])
		}
		if results[i].ConflictPath != "" {
			copies++
			if got := string(readAll(t, reader, results[i].ConflictPath)); got != fmt.Sprintf("race %d", i) {
				t.Fatalf("racer %d copy = %q", i, got)
			}
		} else if got := string(readAll(t, reader, "/doc.txt")); got != fmt.Sprintf("race %d", i) {
			t.Fatalf("winner %d: doc = %q", i, got)
		}
	}
	if copies != 1 {
		t.Fatalf("%d conflict copies, want 1", copies)
	}
}

func TestConflictNameEdgeCases(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 15, 0, 0, time.UTC)
	for _, tc := range []struct {
		path, writer string
		n            int
		want         string
	}{
		{"/doc.txt", "bob", 1, "/doc (conflict bob 2026-12-22 101500 UTC).txt"},
		{"/.env", "bob", 1, "/.env (conflict bob 2026-12-22 101500 UTC)"},
		{"/a/archive.tar.gz", "bob", 1, "/a/archive.tar (conflict bob 2026-12-22 101500 UTC).gz"},
		{"/a/README", "bob", 1, "/a/README (conflict bob 2026-12-22 101500 UTC)"},
		{"/doc.txt", "bob", 2, "/doc (conflict bob 2026-12-22 101500 UTC) 2.txt"},
		{"/doc.txt", "x/y\nz", 1, "/doc (conflict x_y_z 2026-12-22 101500 UTC).txt"},
		{"/doc.txt", strings.Repeat("w", 70), 1, "/doc (conflict " + strings.Repeat("w", 64) + " 2026-12-22 101500 UTC).txt"},
	} {
		if got := conflictName(tc.path, tc.writer, now, tc.n); got != tc.want {
			t.Errorf("conflictName(%q,%q,%d) = %q, want %q", tc.path, tc.writer, tc.n, got, tc.want)
		}
	}
	long := "/" + strings.Repeat("é", 120) + ".txt" // 245 bytes
	got := conflictName(long, "bob", now, 1)
	if _, err := CleanPath(got); err != nil {
		t.Fatalf("long conflict name %q is not a clean path: %v", got, err)
	}

	// The first conflict name is taken: the copy gets " 2".
	env := newTestEnv(t)
	alice, bob := env.client(true), env.client(true)
	base := mustWrite(t, alice, "/doc.txt", []byte("v1"), WriteOptions{Writer: "alice"})
	mustWrite(t, alice, "/doc (conflict bob 2026-12-22 101500 UTC).txt", []byte("taken"), WriteOptions{Writer: "alice"})
	if _, err := bob.Stat(context.Background(), testAreaID, "/doc.txt"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, alice, "/doc.txt", []byte("alice"), WriteOptions{BaseVersion: base.Node.VersionID, Writer: "alice"})
	rb := mustWrite(t, bob, "/doc.txt", []byte("bob"), WriteOptions{BaseVersion: base.Node.VersionID, Writer: "bob"})
	if want := "/doc (conflict bob 2026-12-22 101500 UTC) 2.txt"; rb.ConflictPath != want {
		t.Fatalf("conflict path %q, want %q", rb.ConflictPath, want)
	}
	if got := string(readAll(t, bob, rb.ConflictPath)); got != "bob" {
		t.Fatalf("copy = %q", got)
	}
}

func TestWriteBaseVersionModes(t *testing.T) {
	env := newTestEnv(t)
	alice, bob := env.client(true), env.client(true)
	ctx := context.Background()
	mustWrite(t, alice, "/f.txt", []byte("v1"), WriteOptions{Writer: "alice"})
	if _, err := bob.Stat(ctx, testAreaID, "/f.txt"); err != nil {
		t.Fatal(err)
	}
	// Bob's tree is held back, so his "*" base is stale: one reload and
	// retry overwrites without a conflict copy.
	env.fake.hold(true)
	mustWrite(t, alice, "/f.txt", []byte("v2"), WriteOptions{BaseVersion: "*", Writer: "alice"})
	_, _, appendsBefore, _ := env.fake.counters()
	res := mustWrite(t, bob, "/f.txt", []byte("v3"), WriteOptions{BaseVersion: "*", Writer: "bob"})
	_, _, appendsAfter, _ := env.fake.counters()
	env.fake.hold(false)
	if res.ConflictPath != "" {
		t.Fatalf("overwrite made a conflict copy %q", res.ConflictPath)
	}
	if n := appendsAfter - appendsBefore; n != 2 {
		t.Fatalf("%d appends for a stale \"*\" write, want 2 (refused, then retried)", n)
	}
	if got := string(readAll(t, env.client(false), "/f.txt")); got != "v3" {
		t.Fatalf("f.txt = %q", got)
	}
	// "" races a writer that created the path meanwhile: a conflict copy.
	env.fake.hold(true)
	mustWrite(t, alice, "/new.txt", []byte("alice"), WriteOptions{Writer: "alice"})
	res = mustWrite(t, bob, "/new.txt", []byte("bob"), WriteOptions{Writer: "bob"})
	env.fake.hold(false)
	if res.ConflictPath != "/new (conflict bob 2026-12-22 101500 UTC).txt" {
		t.Fatalf("race on create: %+v", res)
	}
}

func TestMkdir(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(true)
	ctx := context.Background()
	n, err := c.Mkdir(ctx, testAreaID, "/a/b/c", "alice")
	if err != nil || n.Type != "dir" || n.Path != "/a/b/c" {
		t.Fatalf("Mkdir: %+v %v", n, err)
	}
	if got := listPaths(t, c, "/"); len(got) != 3 {
		t.Fatalf("listing %v", got)
	}
	if _, err := c.Mkdir(ctx, testAreaID, "/a/b", "alice"); !errors.Is(err, ErrExists) {
		t.Fatalf("Mkdir existing: %v", err)
	}
	mustWrite(t, c, "/file", []byte("x"), WriteOptions{})
	if _, err := c.Mkdir(ctx, testAreaID, "/file/sub", "alice"); !errors.Is(err, ErrExists) {
		t.Fatalf("Mkdir under a file: %v", err)
	}
	nodes, err := c.List(ctx, testAreaID, "/a", 1)
	if err != nil || len(nodes) != 1 || nodes[0].Path != "/a/b" {
		t.Fatalf("depth 1: %+v %v", nodes, err)
	}
}

func TestMoveAndRecursiveDelete(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(true)
	ctx := context.Background()
	if _, err := c.Mkdir(ctx, testAreaID, "/big", "alice"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i := range 1500 {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if _, err := c.Write(ctx, testAreaID, fmt.Sprintf("/big/f%04d", i), bytes.NewReader(nil), WriteOptions{Writer: "alice"}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	mustWrite(t, c, "/big/sub/inner.txt", []byte("inner"), WriteOptions{})
	mustWrite(t, c, "/other.txt", []byte("other"), WriteOptions{})

	if _, err := c.Move(ctx, testAreaID, "/big", "/other.txt", "alice"); !errors.Is(err, ErrExists) {
		t.Fatalf("move onto an existing target: %v", err)
	}
	if _, err := c.Move(ctx, testAreaID, "/big", "/big/sub/x", "alice"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("move into itself: %v", err)
	}
	n, err := c.Move(ctx, testAreaID, "/big", "/moved/here", "alice")
	if err != nil || n.Path != "/moved/here" || n.Type != "dir" {
		t.Fatalf("Move: %+v %v", n, err)
	}
	env.fake.mu.Lock()
	for _, size := range env.fake.appendSizes {
		if size > 1000 {
			t.Errorf("append of %d entries", size)
		}
	}
	env.fake.mu.Unlock()
	if _, err := c.Stat(ctx, testAreaID, "/big"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("source still there: %v", err)
	}
	nodes, err := c.List(ctx, testAreaID, "/moved/here", 0)
	if err != nil || len(nodes) != 1502 {
		t.Fatalf("moved listing: %d nodes, %v", len(nodes), err)
	}
	if got := string(readAll(t, c, "/moved/here/sub/inner.txt")); got != "inner" {
		t.Fatalf("moved content %q", got)
	}
	// A fresh client agrees.
	if got, want := listPaths(t, env.client(false), "/"), listPaths(t, c, "/"); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatal("fresh client listing differs")
	}
	f, err := c.Move(ctx, testAreaID, "/other.txt", "/moved/other.txt", "alice")
	if err != nil || f.Type != "file" || string(readAll(t, c, "/moved/other.txt")) != "other" {
		t.Fatalf("file move: %+v %v", f, err)
	}

	env.fake.mu.Lock()
	env.fake.appendSizes = nil
	env.fake.mu.Unlock()
	if err := c.Delete(ctx, testAreaID, "/moved", "", "alice"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	env.fake.mu.Lock()
	deleteAppends := slices.Clone(env.fake.appendSizes)
	env.fake.mu.Unlock()
	total := 0
	for _, size := range deleteAppends {
		if size > 1000 {
			t.Errorf("delete append of %d entries", size)
		}
		total += size
	}
	if total != 1505 || len(deleteAppends) < 2 { // /moved, here, 1500 files, sub, inner, other
		t.Fatalf("recursive delete appends %v", deleteAppends)
	}
	if got := listPaths(t, c, "/"); len(got) != 0 {
		t.Fatalf("after delete: %v", got)
	}
	if got := listPaths(t, env.client(false), "/"); len(got) != 0 {
		t.Fatalf("fresh client after delete: %v", got)
	}
	if err := c.Delete(ctx, testAreaID, "/moved", "", "alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete twice: %v", err)
	}
}

func TestDeleteStaleBaseRefused(t *testing.T) {
	env := newTestEnv(t)
	alice, bob := env.client(true), env.client(true)
	ctx := context.Background()
	v1 := mustWrite(t, alice, "/x.txt", []byte("1"), WriteOptions{})
	mustWrite(t, alice, "/x.txt", []byte("2"), WriteOptions{BaseVersion: "*"})
	if err := alice.Delete(ctx, testAreaID, "/x.txt", v1.Node.VersionID, "alice"); !errors.Is(err, ErrStale) {
		t.Fatalf("delete with an old base: %v", err)
	}
	// Bob's tree lags: the server refuses his base.
	cur, _ := bob.Stat(ctx, testAreaID, "/x.txt")
	env.fake.hold(true)
	mustWrite(t, alice, "/x.txt", []byte("3"), WriteOptions{BaseVersion: "*"})
	err := bob.Delete(ctx, testAreaID, "/x.txt", cur.VersionID, "bob")
	env.fake.hold(false)
	if !errors.Is(err, ErrStale) {
		t.Fatalf("delete racing a write: %v", err)
	}
	if got := string(readAll(t, alice, "/x.txt")); got != "3" {
		t.Fatalf("x.txt = %q", got)
	}
}

func TestTreeFollowsSubscription(t *testing.T) {
	env := newTestEnv(t)
	a, b := env.client(false), env.client(true)
	ctx := context.Background()
	if got := listPaths(t, a, "/"); len(got) != 0 {
		t.Fatalf("initial %v", got)
	}
	mustWrite(t, b, "/live.txt", []byte("hello"), WriteOptions{})
	deadline := time.Now().Add(time.Second)
	for {
		if n, err := a.Stat(ctx, testAreaID, "/live.txt"); err == nil {
			if n.Size != 5 {
				t.Fatalf("size %d", n.Size)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("write not visible in the cached tree within 1 s")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTreeReloadsAfterTruncation(t *testing.T) {
	env := newTestEnv(t)
	a, b := env.client(false), env.client(true)
	ctx := context.Background()
	mustWrite(t, b, "/a.txt", []byte("a"), WriteOptions{})
	mustWrite(t, b, "/b.txt", []byte("b"), WriteOptions{})
	initial := listPaths(t, a, "/")
	if len(initial) != 2 {
		t.Fatalf("initial %v", initial)
	}
	old := strings.Join(initial, "\n")
	// A falls behind; meanwhile the area changes and is compacted past A.
	env.fake.hold(true)
	mustWrite(t, b, "/c.txt", []byte("c"), WriteOptions{})
	if err := b.Delete(ctx, testAreaID, "/a.txt", "", "bob"); err != nil {
		t.Fatal(err)
	}
	seq, sealed, err := b.checkpoint(ctx, testAreaID)
	if err != nil || seq != env.fake.headSeq() {
		t.Fatalf("checkpoint at %d: %v", seq, err)
	}
	atCheckpoint := strings.Join(listPaths(t, b, "/"), "\n")
	// Counted before the compaction: A's subscription may already reload in the
	// window before d.txt is written.
	ckptBefore := env.fake.checkpointReads()
	env.fake.compact(seq, sealed)
	mustWrite(t, b, "/d.txt", []byte("d"), WriteOptions{}) // after the checkpoint
	env.fake.hold(false)

	want := strings.Join(listPaths(t, b, "/"), "\n")
	// Never a partial state: A shows only a state the area really had -- its old
	// tree, the checkpoint's (A's subscription may reload in the window between
	// the compaction and the write of d.txt, at the head of that moment), or the
	// full new one.
	states := []string{old, atCheckpoint, want}
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := strings.Join(listPaths(t, a, "/"), "\n")
		if got == want {
			break
		}
		if !slices.Contains(states, got) {
			t.Fatalf("partial tree:\n%s\nwant one of\n%s", got, strings.Join(states, "\n--\n"))
		}
		if time.Now().After(deadline) {
			t.Fatalf("A did not reload:\n%s\nwant\n%s", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if env.fake.checkpointReads() == ckptBefore {
		t.Fatal("A caught up without reloading the checkpoint")
	}
	// A fresh client loads from the checkpoint plus the journal after it.
	if got := strings.Join(listPaths(t, env.client(false), "/"), "\n"); got != want {
		t.Fatalf("fresh client:\n%s\nwant\n%s", got, want)
	}
}

// TestTreeReloadInCompactionWindowIsComplete pins what A of the test above may
// show when it reloads between a compaction and the next write: the complete
// state at the checkpoint (the head of that moment), never a mix of its old
// tree and the new one, and then the later write once the stream delivers it.
func TestTreeReloadInCompactionWindowIsComplete(t *testing.T) {
	env := newTestEnv(t)
	a, b := env.client(false), env.client(true)
	ctx := context.Background()
	mustWrite(t, b, "/a.txt", []byte("a"), WriteOptions{})
	mustWrite(t, b, "/b.txt", []byte("b"), WriteOptions{})
	if got := listPaths(t, a, "/"); len(got) != 2 {
		t.Fatalf("initial %v", got)
	}
	env.fake.hold(true)
	mustWrite(t, b, "/c.txt", []byte("c"), WriteOptions{})
	if err := b.Delete(ctx, testAreaID, "/a.txt", "", "bob"); err != nil {
		t.Fatal(err)
	}
	seq, sealed, err := b.checkpoint(ctx, testAreaID)
	if err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	atCheckpoint := strings.Join(listPaths(t, b, "/"), "\n")
	env.fake.compact(seq, sealed)

	// A reloads now, in the window (its journal is gone: the refresh drops the
	// tree and loads the checkpoint plus the journal after it, still empty).
	syncTree(t, a)
	if got := strings.Join(listPaths(t, a, "/"), "\n"); got != atCheckpoint {
		t.Fatalf("reload in the window:\n%s\nwant the checkpoint state\n%s", got, atCheckpoint)
	}

	mustWrite(t, b, "/d.txt", []byte("d"), WriteOptions{})
	env.fake.hold(false)
	want := strings.Join(listPaths(t, b, "/"), "\n")
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := strings.Join(listPaths(t, a, "/"), "\n")
		if got == want {
			return
		}
		if got != atCheckpoint {
			t.Fatalf("partial tree:\n%s\nwant\n%s or\n%s", got, atCheckpoint, want)
		}
		if time.Now().After(deadline) {
			t.Fatalf("A did not catch up:\n%s\nwant\n%s", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRemissingAfter30Minutes(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(true)
	if _, err := c.Stat(context.Background(), testAreaID, "/"); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	env.fake.onBatchPut = func() {
		once.Do(func() {
			env.clock.Advance(31 * time.Minute)
			env.fake.dropChunks() // as if collected meanwhile
		})
	}
	_, missingBefore, _, _ := env.fake.counters()
	data := randomBytes(t, 100<<10)
	mustWrite(t, c, "/slow.bin", data, WriteOptions{})
	_, missingAfter, _, _ := env.fake.counters()
	if calls := missingAfter - missingBefore; calls != 2 {
		t.Fatalf("%d missing checks, want 2", calls)
	}
	if !bytes.Equal(readAll(t, c, "/slow.bin"), data) {
		t.Fatal("content differs after the re-upload")
	}

	// Within 30 minutes there is no second check.
	env.fake.onBatchPut = func() { env.clock.Advance(29 * time.Minute) }
	_, missingBefore, _, _ = env.fake.counters()
	mustWrite(t, c, "/fast.bin", randomBytes(t, 100<<10), WriteOptions{})
	_, missingAfter, _, _ = env.fake.counters()
	if calls := missingAfter - missingBefore; calls != 1 {
		t.Fatalf("%d missing checks, want 1", calls)
	}
}

func TestQuotaAndUnavailableErrors(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(true)
	env.fake.quota = 10 << 10
	_, err := c.Write(context.Background(), testAreaID, "/big.bin", bytes.NewReader(randomBytes(t, 100<<10)), WriteOptions{})
	if !errors.Is(err, ErrQuota) || Code(err) != "files.quota_exceeded" {
		t.Fatalf("over quota: %v (%q)", err, Code(err))
	}
	if _, _, appends, _ := env.fake.counters(); appends != 0 {
		t.Fatalf("%d appends after a quota refusal", appends)
	}

	dead := newTestEnv(t)
	url := dead.fake.srv.URL
	dead.fake.srv.Close()
	acc := dead.access(true)
	acc.Target.BaseURL = url
	dc := New(Options{
		Resolve: func(context.Context, string) (Access, error) { return acc, nil },
		HTTP:    func(Target) *http.Client { return &http.Client{Timeout: 5 * time.Second} },
	})
	defer dc.Close()
	if _, err := dc.Stat(context.Background(), testAreaID, "/x"); !errors.Is(err, ErrUnavailable) || Code(err) != "files.storage_unavailable" {
		t.Fatalf("dial failure: %v", err)
	}
}

func TestReadOnlyAccess(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(false)
	ctx := context.Background()
	checks := map[string]error{}
	_, checks["write"] = c.Write(ctx, testAreaID, "/x", strings.NewReader("x"), WriteOptions{})
	_, checks["mkdir"] = c.Mkdir(ctx, testAreaID, "/d", "w")
	_, checks["move"] = c.Move(ctx, testAreaID, "/x", "/y", "w")
	checks["delete"] = c.Delete(ctx, testAreaID, "/x", "", "w")
	for op, err := range checks {
		if !errors.Is(err, ErrReadOnly) || Code(err) != "files.read_only" {
			t.Errorf("%s: %v", op, err)
		}
	}
	if requests, _, _, _ := env.fake.counters(); requests != 0 {
		t.Fatalf("%d requests before the read-only refusal", requests)
	}
}

func TestOpenSurvivesEvictionAndCache(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(true)
	data := randomBytes(t, 3<<20)
	mustWrite(t, c, "/f.bin", data, WriteOptions{})
	readAll(t, c, "/f.bin")
	before := env.fake.chunkReadCount()
	if !bytes.Equal(readAll(t, c, "/f.bin"), data) {
		t.Fatal("content")
	}
	if after := env.fake.chunkReadCount(); after != before {
		t.Fatalf("second read fetched chunks %d times, want 0 (chunk cache)", after-before)
	}
	env.clock.Advance(11 * time.Minute)
	c.evictIdle()
	if n := c.cachedTrees(); n != 0 {
		t.Fatalf("%d trees cached after the idle window", n)
	}
	if !bytes.Equal(readAll(t, c, "/f.bin"), data) {
		t.Fatal("content after eviction")
	}
}

// TestResolveIsCalledPerOperation pins that the caller's access is resolved
// on every operation, not once per cached tree, and that write permission
// comes from that call's resolution only: an access that turns read-only
// refuses the very next write although the area's tree stays cached.
func TestResolveIsCalledPerOperation(t *testing.T) {
	env := newTestEnv(t)
	var calls atomic.Int32
	var writable atomic.Bool
	writable.Store(true)
	acc := env.access(true) // the rw key: only Writable says read-only
	c := New(Options{
		Resolve: func(_ context.Context, areaID string) (Access, error) {
			calls.Add(1)
			a := acc
			a.Writable = writable.Load()
			return a, nil
		},
		HTTP: func(Target) *http.Client { return env.fake.srv.Client() },
		Now:  env.clock.Now,
	})
	t.Cleanup(c.Close)
	ctx := context.Background()
	mustWrite(t, c, "/a.txt", []byte("a"), WriteOptions{})
	ops := []struct {
		name string
		run  func() error
	}{
		{"stat", func() error { _, err := c.Stat(ctx, testAreaID, "/a.txt"); return err }},
		{"list", func() error { _, err := c.List(ctx, testAreaID, "/", 0); return err }},
		{"write", func() error {
			_, err := c.Write(ctx, testAreaID, "/b.txt", strings.NewReader("b"), WriteOptions{})
			return err
		}},
		{"delete", func() error { return c.Delete(ctx, testAreaID, "/b.txt", "", "w") }},
		{"read", func() error { _, _, err := c.ReadRange(ctx, testAreaID, "/a.txt", 0, 1); return err }},
	}
	for _, op := range ops {
		before := calls.Load()
		if err := op.run(); err != nil {
			t.Fatalf("%s: %v", op.name, err)
		}
		if n := calls.Load() - before; n != 1 {
			t.Fatalf("%s resolved %d times, want once", op.name, n)
		}
	}
	if n := c.cachedTrees(); n != 1 {
		t.Fatalf("%d cached trees, want the one area", n)
	}

	writable.Store(false)
	_, _, appendsBefore, _ := env.fake.counters()
	if _, err := c.Write(ctx, testAreaID, "/c.txt", strings.NewReader("c"), WriteOptions{}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("write after the access turned read-only: %v", err)
	}
	if _, err := c.Mkdir(ctx, testAreaID, "/d", "w"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("mkdir after the access turned read-only: %v", err)
	}
	if err := c.Delete(ctx, testAreaID, "/a.txt", "", "w"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("delete after the access turned read-only: %v", err)
	}
	if _, _, appends, _ := env.fake.counters(); appends != appendsBefore {
		t.Fatalf("%d appends after the access turned read-only", appends-appendsBefore)
	}
	if _, err := c.Stat(ctx, testAreaID, "/a.txt"); err != nil {
		t.Fatalf("read on a read-only access: %v", err)
	}
	// The cached state kept no permission either way.
	writable.Store(true)
	mustWrite(t, c, "/c.txt", []byte("c"), WriteOptions{})
}

// TestReadRangeUsesPayloadSizes pins that a file this client wrote records
// the plaintext size of every chunk in its entry, so a reader without the
// chunks cached finds a range's chunks without one HEAD per leading chunk;
// an entry without sizes (an older writer) still reads through HEADs.
func TestReadRangeUsesPayloadSizes(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(true)
	ctx := context.Background()
	data := make([]byte, 4<<20) // five chunks with the test area's keys
	_, _ = mrand.NewChaCha8([32]byte{1}).Read(data)
	res := mustWrite(t, c, "/f.bin", data, WriteOptions{})
	n := res.Node
	if len(n.Chunks) != 5 || len(n.Sizes) != len(n.Chunks) {
		t.Fatalf("%d chunks, %d sizes; want 5 of each", len(n.Chunks), len(n.Sizes))
	}
	var sum int64
	for _, s := range n.Sizes {
		sum += s
	}
	if sum != n.Size {
		t.Fatalf("sizes sum to %d, file is %d", sum, n.Size)
	}

	fresh := env.client(false)
	st, err := fresh.Stat(ctx, testAreaID, "/f.bin")
	if err != nil || !slices.Equal(st.Sizes, n.Sizes) {
		t.Fatalf("sizes through the journal = %v (%v), want %v", st.Sizes, err, n.Sizes)
	}
	headsBefore := env.fake.chunkHeadCount()
	size := int64(len(data))
	got, _, err := fresh.ReadRange(ctx, testAreaID, "/f.bin", size-10, 10)
	if err != nil || !bytes.Equal(got, data[size-10:]) {
		t.Fatalf("tail: %v", err)
	}
	// A range across a chunk boundary.
	edge := n.Sizes[0] + n.Sizes[1]
	got, _, err = fresh.ReadRange(ctx, testAreaID, "/f.bin", edge-100, 200)
	if err != nil || !bytes.Equal(got, data[edge-100:edge+100]) {
		t.Fatalf("across a boundary: %v", err)
	}
	if heads := env.fake.chunkHeadCount() - headsBefore; heads != 0 {
		t.Fatalf("%d chunk HEADs, want none", heads)
	}

	// The same content under an entry without sizes.
	legacy := Node{
		Path: "/legacy.bin", Type: typeFile, Size: n.Size, MTime: n.MTime, Chunks: n.Chunks,
		FileID: env.keys.FileID("/legacy.bin"), VersionID: areacrypt.NewVersionID(),
	}
	e, _, err := newPut(env.keys, &legacy, "", "old writer")
	if err != nil {
		t.Fatal(err)
	}
	env.fake.appendRaw(fEntry{FileID: e.FileID, NewVersionID: e.NewVersionID, Kind: e.Kind, Payload: e.Payload})
	old := env.client(false)
	headsBefore = env.fake.chunkHeadCount()
	got, node, err := old.ReadRange(ctx, testAreaID, "/legacy.bin", size-10, 10)
	if err != nil || !bytes.Equal(got, data[size-10:]) || node.Sizes != nil {
		t.Fatalf("legacy tail: %v (sizes %v)", err, node.Sizes)
	}
	if env.fake.chunkHeadCount() == headsBefore {
		t.Fatal("an entry without sizes was read without HEADs")
	}
}

// TestSeqFollowsEveryWriter pins that Seq is the journal head the client
// sees: its own write moves it at once, another client's write once the
// subscription delivers it.
func TestSeqFollowsEveryWriter(t *testing.T) {
	env := newTestEnv(t)
	a, b := env.client(true), env.client(true)
	mustWrite(t, a, "/a.txt", []byte("a"), WriteOptions{})
	s1, ok := a.Seq(testAreaID)
	if !ok || s1 == 0 {
		t.Fatalf("seq after a's write = %d, %v", s1, ok)
	}
	mustWrite(t, b, "/b.txt", []byte("b"), WriteOptions{})
	waitUntil(t, "b's write in a's seq", func() bool {
		s, ok := a.Seq(testAreaID)
		return ok && s > s1
	})
}

// TestSeqIsAPeek pins that Seq loads nothing: an area this client never
// read has no seq and stays uncached, and a stale tree (its subscription
// silent past staleAfter) has none either, so a watcher reads through the
// usual path instead of trusting a frozen seq.
func TestSeqIsAPeek(t *testing.T) {
	env := newTestEnv(t)
	a := env.client(true)
	if s, ok := a.Seq(testAreaID); ok {
		t.Fatalf("seq of an unread area = %d, want none", s)
	}
	if n := a.cachedTrees(); n != 0 {
		t.Fatalf("cached trees after Seq = %d, want 0", n)
	}

	_, stale, _ := staleTreeEnv(t, true)
	if s, ok := stale.Seq(testAreaID); ok {
		t.Fatalf("seq of a stale tree = %d, want none", s)
	}
}
