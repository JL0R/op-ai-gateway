// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"context"
	"errors"
	"fmt"
	"io"
	"op-ai-gateway/internal/areacrypt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// pathsAt returns the paths ListAt shows below dir at seq.
func pathsAt(t *testing.T, c *Client, seq uint64, dir string) []string {
	t.Helper()
	nodes, err := c.ListAt(context.Background(), testAreaID, seq, dir, 0)
	if err != nil {
		t.Fatalf("ListAt %d %s: %v", seq, dir, err)
	}
	out := make([]string, len(nodes))
	for i, n := range nodes {
		out[i] = n.Path
	}
	return out
}

func readAt(t *testing.T, c *Client, seq uint64, path string) string {
	t.Helper()
	rc, _, err := c.OpenAt(context.Background(), testAreaID, seq, path)
	if err != nil {
		t.Fatalf("OpenAt %d %s: %v", seq, path, err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read %s at %d: %v", path, seq, err)
	}
	return string(b)
}

func storedChunks(f *fakeStore) int {
	_, _, _, stored := f.counters()
	return stored
}

func TestVersionsListsRetainedEntriesNewestFirst(t *testing.T) {
	env := newTestEnv(t)
	env.fake.setClock(env.clock.Now)
	c := env.client(true)
	ctx := context.Background()
	mustWrite(t, c, "/notes.txt", []byte("v1"), WriteOptions{Writer: "alice"})
	env.clock.Advance(time.Minute)
	mustWrite(t, c, "/notes.txt", []byte("v2 longer"), WriteOptions{BaseVersion: "*", Writer: "bob"})
	env.clock.Advance(time.Minute)
	head := mustWrite(t, c, "/notes.txt", []byte("v3"), WriteOptions{BaseVersion: "*", Writer: "alice"})

	vs, err := c.Versions(ctx, testAreaID, "/notes.txt")
	if err != nil {
		t.Fatalf("Versions: %v", err)
	}
	if len(vs) != 3 {
		t.Fatalf("%d versions, want 3: %+v", len(vs), vs)
	}
	if vs[0].VersionID != head.Node.VersionID || vs[0].Writer != "alice" || vs[0].Size != 2 || vs[0].Deleted {
		t.Fatalf("newest version %+v, want the head %s by alice", vs[0], head.Node.VersionID)
	}
	if vs[1].Writer != "bob" || vs[1].Size != int64(len("v2 longer")) {
		t.Fatalf("second version %+v", vs[1])
	}
	for i := 1; i < len(vs); i++ {
		if vs[i].Seq >= vs[i-1].Seq || vs[i].Time.After(vs[i-1].Time) {
			t.Fatalf("not newest first: %+v", vs)
		}
	}
	if !vs[2].Time.Equal(env.clock.Now().Add(-2 * time.Minute)) {
		t.Fatalf("oldest version at %v", vs[2].Time)
	}
	// Each version reads back as of its seq.
	if got := readAt(t, c, vs[1].Seq, "/notes.txt"); got != "v2 longer" {
		t.Fatalf("OpenAt the second version = %q", got)
	}

	if err := c.Delete(ctx, testAreaID, "/notes.txt", "", "carol"); err != nil {
		t.Fatal(err)
	}
	vs, err = c.Versions(ctx, testAreaID, "/notes.txt")
	if err != nil || len(vs) != 4 || !vs[0].Deleted || vs[0].Writer != "carol" {
		t.Fatalf("after delete: %+v, %v", vs, err)
	}
	if _, err := c.Versions(ctx, testAreaID, "/never.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Versions of a path never written = %v, want ErrNotFound", err)
	}
}

func TestListAtShowsTreeAsOfSeq(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(true)
	ctx := context.Background()
	if _, err := c.Mkdir(ctx, testAreaID, "/docs", "alice"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, c, "/docs/a.txt", []byte("alpha"), WriteOptions{Writer: "alice"})
	s1 := env.fake.headSeq()
	if err := c.Delete(ctx, testAreaID, "/docs/a.txt", "", "alice"); err != nil {
		t.Fatal(err)
	}
	s2 := env.fake.headSeq()

	if got := pathsAt(t, c, s1, "/docs"); !slices.Equal(got, []string{"/docs/a.txt"}) {
		t.Fatalf("ListAt(s1) = %v", got)
	}
	if got := pathsAt(t, c, s2, "/docs"); len(got) != 0 {
		t.Fatalf("ListAt(s2) = %v", got)
	}
	if got := readAt(t, c, s1, "/docs/a.txt"); got != "alpha" {
		t.Fatalf("OpenAt(s1) = %q", got)
	}
	if _, _, err := c.OpenAt(ctx, testAreaID, s2, "/docs/a.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenAt(s2) of the deleted file = %v", err)
	}
	if _, _, err := c.OpenAt(ctx, testAreaID, s1, "/docs"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenAt of a directory = %v", err)
	}
	if _, err := c.ListAt(ctx, testAreaID, s2+1, "/", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ListAt past the head = %v", err)
	}
	if _, err := c.ListAt(ctx, testAreaID, s1, "/docs/a.txt", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ListAt of a file = %v", err)
	}
}

// TestHistoryAcrossACheckpoint: after a compaction the checkpoint's state is
// the oldest snapshot (at its record time), a seq below it is gone, and the
// checkpoint's version of a file still shows.
func TestHistoryAcrossACheckpoint(t *testing.T) {
	env := newTestEnv(t)
	env.fake.setClock(env.clock.Now)
	c := env.client(true)
	ctx := context.Background()
	mustWrite(t, c, "/x.txt", []byte("one"), WriteOptions{Writer: "alice"})
	env.clock.Advance(time.Minute)
	first := mustWrite(t, c, "/x.txt", []byte("two"), WriteOptions{BaseVersion: "*", Writer: "alice"})
	ckptTime := env.clock.Now()
	seq, sealed, err := c.checkpoint(ctx, testAreaID)
	if err != nil {
		t.Fatal(err)
	}
	env.fake.compact(seq, sealed)
	env.clock.Advance(time.Minute)
	mustWrite(t, c, "/x.txt", []byte("three"), WriteOptions{BaseVersion: "*", Writer: "bob"})

	snaps, err := c.Snapshots(ctx, testAreaID)
	if err != nil {
		t.Fatalf("Snapshots: %v", err)
	}
	want := []Snapshot{{Seq: seq + 1, Time: env.clock.Now()}, {Seq: seq, Time: ckptTime}}
	if len(snaps) != 2 || snaps[0].Seq != want[0].Seq || !snaps[0].Time.Equal(want[0].Time) ||
		snaps[1].Seq != want[1].Seq || !snaps[1].Time.Equal(want[1].Time) {
		t.Fatalf("Snapshots = %+v, want %+v", snaps, want)
	}
	if _, err := c.ListAt(ctx, testAreaID, seq-1, "/", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ListAt below the checkpoint = %v", err)
	}
	if got := readAt(t, c, seq, "/x.txt"); got != "two" {
		t.Fatalf("OpenAt the checkpoint = %q", got)
	}
	vs, err := c.Versions(ctx, testAreaID, "/x.txt")
	if err != nil || len(vs) != 2 || vs[1].VersionID != first.Node.VersionID || vs[1].Seq != seq || vs[1].Writer != "alice" {
		t.Fatalf("Versions = %+v, %v", vs, err)
	}
}

// TestSnapshotsKeepTheNewestThousand: a journal longer than the cap lists only
// its newest 1000 records, newest first; an area without a checkpoint has no
// state of its own at seq 0.
func TestSnapshotsKeepTheNewestThousand(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(false)
	const n = 1003
	for i := range n {
		p := "/d" + strings.Repeat("x", i%7) + string(rune('a'+i%26))
		d := Node{Path: p, Type: typeDir, MTime: time.Now(), FileID: env.keys.FileID(p), VersionID: areacrypt.NewVersionID()}
		e, _, err := newPut(env.keys, &d, "", "w")
		if err != nil {
			t.Fatal(err)
		}
		env.fake.appendRaw(fEntry(e))
	}
	snaps, err := c.Snapshots(context.Background(), testAreaID)
	if err != nil {
		t.Fatalf("Snapshots: %v", err)
	}
	if len(snaps) != 1000 || snaps[0].Seq != n || snaps[999].Seq != n-999 {
		t.Fatalf("%d snapshots from %d to %d", len(snaps), snaps[0].Seq, snaps[len(snaps)-1].Seq)
	}
}

// docsAtS1 sets up /docs at s1 (a.txt, b.txt, sub/c.txt) and changes it after:
// a.txt edited, b.txt deleted, new.txt and sub/d.txt added.
func docsAtS1(t *testing.T, env *testEnv, c *Client) uint64 {
	t.Helper()
	ctx := context.Background()
	mustWrite(t, c, "/docs/a.txt", []byte("a at s1"), WriteOptions{Writer: "alice"})
	mustWrite(t, c, "/docs/b.txt", []byte("b at s1"), WriteOptions{Writer: "alice"})
	mustWrite(t, c, "/docs/sub/c.txt", []byte("c at s1"), WriteOptions{Writer: "alice"})
	mustWrite(t, c, "/keep.txt", []byte("outside"), WriteOptions{Writer: "alice"})
	s1 := env.fake.headSeq()
	mustWrite(t, c, "/docs/a.txt", []byte("a edited"), WriteOptions{BaseVersion: "*", Writer: "bob"})
	if err := c.Delete(ctx, testAreaID, "/docs/b.txt", "", "bob"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, c, "/docs/new.txt", []byte("added"), WriteOptions{Writer: "bob"})
	mustWrite(t, c, "/docs/sub/d.txt", []byte("added below"), WriteOptions{Writer: "bob"})
	mustWrite(t, c, "/keep.txt", []byte("outside edited"), WriteOptions{BaseVersion: "*", Writer: "bob"})
	return s1
}

func TestRestoreFolderInPlace(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(true)
	ctx := context.Background()
	s1 := docsAtS1(t, env, c)
	stored := storedChunks(env.fake)

	res, err := c.RestoreAt(ctx, testAreaID, s1, "/docs", "", "carol")
	if err != nil {
		t.Fatalf("RestoreAt: %v", err)
	}
	if res.Restored != 2 || res.Deleted != 2 || len(res.ConflictPaths) != 0 {
		t.Fatalf("result %+v, want a.txt and b.txt restored, new.txt and sub/d.txt deleted", res)
	}
	if got, want := pathsAt(t, c, env.fake.headSeq(), "/docs"), pathsAt(t, c, s1, "/docs"); !slices.Equal(got, want) {
		t.Fatalf("restored /docs = %v, want %v", got, want)
	}
	for p, want := range map[string]string{"/docs/a.txt": "a at s1", "/docs/b.txt": "b at s1", "/docs/sub/c.txt": "c at s1", "/keep.txt": "outside edited"} {
		if got := string(readAll(t, c, p)); got != want {
			t.Fatalf("%s = %q, want %q", p, got, want)
		}
	}
	if got := storedChunks(env.fake); got != stored {
		t.Fatalf("restore stored %d chunks, want none (the old chunks are reused)", got-stored)
	}
	vs, err := c.Versions(ctx, testAreaID, "/docs/a.txt")
	if err != nil || vs[0].Writer != "carol" || vs[0].Size != int64(len("a at s1")) {
		t.Fatalf("restored a.txt version %+v, %v", vs, err)
	}
	// A restore of the state it already has changes nothing.
	head := env.fake.headSeq()
	if res, err := c.RestoreAt(ctx, testAreaID, s1, "/docs", "", "carol"); err != nil || res.Restored != 0 || res.Deleted != 0 {
		t.Fatalf("second restore %+v, %v", res, err)
	}
	if env.fake.headSeq() != head {
		t.Fatal("a no-op restore appended")
	}
}

func TestRestoreToNewPath(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(true)
	ctx := context.Background()
	s1 := docsAtS1(t, env, c)
	before := listPaths(t, c, "/docs")
	stored := storedChunks(env.fake)

	res, err := c.RestoreAt(ctx, testAreaID, s1, "/docs", "/docs (restored)", "carol")
	if err != nil {
		t.Fatalf("RestoreAt: %v", err)
	}
	if res.Restored != 5 || res.Deleted != 0 || len(res.ConflictPaths) != 0 {
		t.Fatalf("result %+v, want the dir and its 4 entries", res)
	}
	if got := listPaths(t, c, "/docs"); !slices.Equal(got, before) {
		t.Fatalf("original changed:\n%v\nwant\n%v", got, before)
	}
	var want []string
	for _, p := range pathsAt(t, c, s1, "/docs") {
		want = append(want, "/docs (restored)"+strings.TrimPrefix(p, "/docs"))
	}
	if got := pathsAt(t, c, env.fake.headSeq(), "/docs (restored)"); !slices.Equal(got, want) {
		t.Fatalf("copy = %v, want %v", got, want)
	}
	if got := string(readAll(t, c, "/docs (restored)/a.txt")); got != "a at s1" {
		t.Fatalf("restored a.txt = %q", got)
	}
	if got := storedChunks(env.fake); got != stored {
		t.Fatalf("restore stored %d chunks", got-stored)
	}
	// A single file to a new name, and an existing destination.
	if _, err := c.RestoreAt(ctx, testAreaID, s1, "/docs/b.txt", "/old/b.txt", "carol"); err != nil {
		t.Fatalf("RestoreAt file: %v", err)
	}
	if got := string(readAll(t, c, "/old/b.txt")); got != "b at s1" {
		t.Fatalf("/old/b.txt = %q", got)
	}
	if _, err := c.RestoreAt(ctx, testAreaID, s1, "/docs/b.txt", "/old/b.txt", "carol"); !errors.Is(err, ErrExists) {
		t.Fatalf("restore onto an existing path = %v, want ErrExists", err)
	}
}

func TestRestoreConflictBecomesConflictCopy(t *testing.T) {
	env := newTestEnv(t)
	c, eve := env.client(true), env.client(true)
	ctx := context.Background()
	s1 := docsAtS1(t, env, c)
	syncTree(t, eve)

	// Eve overwrites a.txt just before the restore's first append lands.
	var calls atomic.Int32
	env.fake.mu.Lock()
	env.fake.beforeAppend = func() {
		if calls.Add(1) == 1 {
			// Not mustWrite: this runs on the fake's handler goroutine.
			if _, err := eve.Write(ctx, testAreaID, "/docs/a.txt", strings.NewReader("eve's edit"), WriteOptions{BaseVersion: "*", Writer: "eve"}); err != nil {
				t.Errorf("eve's write: %v", err)
			}
		}
	}
	env.fake.mu.Unlock()
	res, err := c.RestoreAt(ctx, testAreaID, s1, "/docs", "", "carol")
	if err != nil {
		t.Fatalf("RestoreAt: %v", err)
	}
	want := "/docs/a (conflict carol 2026-12-22 101500 UTC).txt"
	if !slices.Equal(res.ConflictPaths, []string{want}) || res.Restored != 1 || res.Deleted != 2 {
		t.Fatalf("result %+v, want one conflict copy %q", res, want)
	}
	if got := string(readAll(t, c, "/docs/a.txt")); got != "eve's edit" {
		t.Fatalf("a.txt = %q, want eve's edit kept", got)
	}
	if got := string(readAll(t, c, want)); got != "a at s1" {
		t.Fatalf("conflict copy = %q, want the restored content", got)
	}
	if got := string(readAll(t, c, "/docs/b.txt")); got != "b at s1" {
		t.Fatalf("b.txt = %q", got)
	}
}

func TestRestoreRefusals(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(true)
	ctx := context.Background()
	s1 := docsAtS1(t, env, c)

	if _, err := env.client(false).RestoreAt(ctx, testAreaID, s1, "/docs", "", "x"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("read-only restore = %v", err)
	}
	if _, err := c.RestoreAt(ctx, testAreaID, s1, "/docs/new.txt", "", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("restore of a path absent at seq = %v", err)
	}
	if _, err := c.RestoreAt(ctx, testAreaID, env.fake.headSeq()+1, "/docs", "", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("restore past the head = %v", err)
	}
	if _, err := c.RestoreAt(ctx, testAreaID, s1, "/docs", "/", "x"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("restore to the root = %v", err)
	}
	// Content that is gone from the storage server fails before any append.
	head := env.fake.headSeq()
	env.fake.dropChunks()
	if _, err := c.RestoreAt(ctx, testAreaID, s1, "/docs", "", "x"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("restore with missing chunks = %v, want ErrUnavailable", err)
	}
	if env.fake.headSeq() != head {
		t.Fatal("a refused restore appended")
	}
}

// TestRestoreSplitsRecords: a restore of more than 1000 entries goes in
// records of at most 1000, parents first.
func TestRestoreSplitsRecords(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(true)
	put := func(p, typ string) {
		n := Node{Path: p, Type: typ, MTime: env.clock.Now(), FileID: env.keys.FileID(p), VersionID: areacrypt.NewVersionID()}
		e, _, err := newPut(env.keys, &n, "", "w")
		if err != nil {
			t.Fatal(err)
		}
		env.fake.appendRaw(fEntry(e))
	}
	put("/big", typeDir)
	for i := range 1001 {
		put(fmt.Sprintf("/big/f%04d", i), typeFile)
	}
	seq := env.fake.headSeq()
	res, err := c.RestoreAt(context.Background(), testAreaID, seq, "/big", "/copy", "w")
	if err != nil || res.Restored != 1002 {
		t.Fatalf("RestoreAt = %+v, %v", res, err)
	}
	env.fake.mu.Lock()
	sizes := slices.Clone(env.fake.appendSizes)
	env.fake.mu.Unlock()
	if !slices.Equal(sizes, []int{1000, 2}) {
		t.Fatalf("append sizes %v, want [1000 2]", sizes)
	}
	if got := pathsAt(t, c, env.fake.headSeq(), "/copy"); len(got) != 1001 || got[0] != "/copy/f0000" {
		t.Fatalf("copy holds %d paths", len(got))
	}
}
