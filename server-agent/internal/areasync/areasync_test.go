// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"op-ai-server-agent/internal/areaclient"
	"op-ai-server-agent/internal/areacrypt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// A remote symlink is materialized as a symlink and never followed for a
// write: neither out of the working tree (absolute or "..") nor to another
// directory inside it. The entries below it are skipped and counted.
func TestApplyRemoteNeverFollowsSymlinkOutOfRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	st := newStore(t)
	outside := t.TempDir()
	st.putSymlink(t, "/x", outside)
	st.put(t, "/x/f", []byte("escaped"))
	st.put(t, "/sub/keep", []byte("k"))
	st.putSymlink(t, "/y", "sub")
	st.put(t, "/y/g", []byte("redirected"))
	st.putSymlink(t, "/z", "../..")
	st.put(t, "/z/h", []byte("up"))

	c, dir := openCopy(t, st, nil)
	mustPull(t, c)
	mustPull(t, c) // a second pass counts the same paths once

	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Fatalf("the outside directory got %v", ents)
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, workDir, "sub")); len(ents) != 1 || ents[0].Name() != "keep" {
		t.Fatalf("a write went through the in-tree link: %v", ents)
	}
	for _, name := range []string{"h", "f", "g"} {
		if _, err := os.Lstat(filepath.Join(filepath.Dir(dir), name)); err == nil {
			t.Fatalf("%s was written above the copy", name)
		}
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 3 {
		t.Fatalf("the copy directory holds %v", ents)
	}
	for name, want := range map[string]string{"x": outside, "y": "sub", "z": "../.."} {
		got, err := os.Readlink(filepath.Join(dir, workDir, name))
		if err != nil || got != want {
			t.Fatalf("link %s = %q, %v; want %q", name, got, err, want)
		}
	}
	if s := c.State(); s.Skipped != 3 || s.Error != CodeEntrySkipped {
		t.Fatalf("state = %+v, want 3 skipped", s)
	}
}

// A journal entry that opens with the area keys but whose path breaks the
// area path rules is skipped and counted; the rest of its record applies.
func TestRemoteEntryWithUncleanPathIsSkipped(t *testing.T) {
	st := newStore(t)
	k := st.keys
	bad := "/a/../../escape"
	fid, vid := k.FileID(bad), areacrypt.NewVersionID()
	plain, _ := json.Marshal(map[string]any{
		"path": k.SealPath(fid, bad), "type": "file", "size": 0, "exec": false,
		"mtime": time.Now().UTC(), "target": "", "chunks": []string{}, "writer": "mallory",
	})
	badEntry := areaclient.Entry{FileID: fid, NewVersionID: vid, Kind: areaclient.KindPut, Payload: k.SealEntry(fid, vid, plain)}
	good, err := st.other.PutEntry("/ok.txt", areaclient.Node{Type: areaclient.TypeFile, MTime: time.Now()}, "", gwWriter)
	if err != nil {
		t.Fatal(err)
	}
	st.mustAppend(t, badEntry, good)

	c, dir := openCopy(t, st, nil)
	mustPull(t, c)
	if _, ok := readLocal(t, dir, "/ok.txt"); !ok {
		t.Fatal("the clean entry of the record was not applied")
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(dir), "escape")); err == nil {
		t.Fatal("the unclean path was written")
	}
	if s := c.State(); s.Skipped != 1 {
		t.Fatalf("state = %+v, want 1 skipped", s)
	}
}

// Both sides changed one file: whichever side notices first, the remote
// version keeps the name, the local edit becomes the conflict copy, and both
// end up in the area.
func TestLocalEditDuringRemoteChangeBecomesConflictCopy(t *testing.T) {
	const copyName = "/doc (conflict agent 01234567 2026-12-24 101500 UTC).txt"
	for _, pullFirst := range []bool{false, true} {
		name := map[bool]string{false: "push notices", true: "pull notices"}[pullFirst]
		t.Run(name, func(t *testing.T) {
			st := newStore(t)
			st.put(t, "/doc.txt", []byte("v1"))
			c, dir := openCopy(t, st, nil)
			mustPull(t, c)
			writeLocal(t, dir, "/doc.txt", "local edit")
			st.put(t, "/doc.txt", []byte("remote edit"))

			if pullFirst {
				mustPull(t, c)
			}
			res := mustPush(t, c)
			if !pullFirst && (res.Conflicts != 1 || !slices.Equal(res.ConflictPaths, []string{copyName})) {
				t.Fatalf("push result = %+v", res)
			}
			if got, _ := readLocal(t, dir, "/doc.txt"); got != "remote edit" {
				t.Fatalf("local original = %q", got)
			}
			if got, _ := readLocal(t, dir, copyName); got != "local edit" {
				t.Fatalf("local conflict copy = %q", got)
			}
			if got, _ := st.read(t, "/doc.txt"); got != "remote edit" {
				t.Fatalf("remote original = %q", got)
			}
			if got, _ := st.read(t, copyName); got != "local edit" {
				t.Fatalf("remote conflict copy = %q", got)
			}
			if s := c.State(); s.Conflicts != 1 {
				t.Fatalf("state = %+v", s)
			}
			// Settled: nothing more to push.
			if res := mustPush(t, c); res.Pushed != 0 || res.Conflicts != 0 {
				t.Fatalf("second push = %+v", res)
			}
		})
	}
}

// Changing the last byte of a 10 MiB file re-uploads only the chunks that
// changed, counted where they arrive: at the storage listener.
func TestPushUploadsOnlyMissingChunks(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, nil)
	data := make([]byte, 10<<20)
	_, _ = rand.Read(data)
	full := filepath.Join(dir, workDir, "big.bin")
	if err := os.WriteFile(full, data, 0o644); err != nil {
		t.Fatal(err)
	}
	mustPush(t, c)
	if n := st.chunkPuts.Load(); n < 3 {
		t.Fatalf("first push stored %d chunks, want the whole file's", n)
	}
	st.chunkPuts.Store(0)

	data[len(data)-1] ^= 0xff
	if err := os.WriteFile(full, data, 0o644); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	_ = os.Chtimes(full, later, later)
	if res := mustPush(t, c); res.Pushed != 1 {
		t.Fatalf("push = %+v", res)
	}
	if n := st.chunkPuts.Load(); n < 1 || n > 2 {
		t.Fatalf("the one-byte change stored %d chunks, want 1 or 2", n)
	}
	if got, _ := st.read(t, "/big.bin"); got != string(data) {
		t.Fatal("the area does not hold the changed file")
	}
}

// .opignore and the defaults keep build output local: it is never pushed,
// and a pull never deletes it, not even with the directory around it.
func TestOpignoreKeepsBuildOutputLocal(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, nil)
	writeLocal(t, dir, "/.opignore", "# logs stay local\n*.log\n!keep.log\n/build/\n")
	writeLocal(t, dir, "/node_modules/x/index.js", "module")
	writeLocal(t, dir, "/debug.log", "noise")
	writeLocal(t, dir, "/keep.log", "kept")
	writeLocal(t, dir, "/build/out.o", "obj")
	writeLocal(t, dir, "/src/dist/bundle.js", "bundle")
	writeLocal(t, dir, "/src/main.go", "package main")
	mustPush(t, c)
	want := []string{"/.opignore", "/keep.log", "/src", "/src/main.go"}
	if got := st.tree(t).Paths(); !slices.Equal(got, want) {
		t.Fatalf("area holds %v, want %v", got, want)
	}

	// A remote node_modules is neither materialized nor, when deleted,
	// allowed to take the local one with it.
	st.put(t, "/node_modules/remote.js", []byte("r"))
	mustPull(t, c)
	if _, ok := readLocal(t, dir, "/node_modules/remote.js"); ok {
		t.Fatal("an ignored remote path was materialized")
	}
	st.del(t, "/node_modules")
	mustPull(t, c)
	if _, ok := readLocal(t, dir, "/node_modules/x/index.js"); !ok {
		t.Fatal("a pull deleted ignored local output")
	}

	// The directory around ignored output is deleted remotely: the synced
	// file goes, the output stays, and the directory is not pushed back.
	st.put(t, "/web/app.js", []byte("app"))
	mustPull(t, c)
	writeLocal(t, dir, "/web/node_modules/lib.js", "lib")
	st.del(t, "/web")
	mustPull(t, c)
	if _, ok := readLocal(t, dir, "/web/app.js"); ok {
		t.Fatal("the remote delete of web/app.js was not applied")
	}
	if _, ok := readLocal(t, dir, "/web/node_modules/lib.js"); !ok {
		t.Fatal("a pull deleted ignored output below a deleted directory")
	}
	mustPush(t, c)
	if _, ok := st.tree(t).Nodes["/web"]; ok {
		t.Fatal("a directory holding only ignored output was pushed back")
	}
}

// A conflict inside .git never leaves a conflict copy (it would corrupt the
// repository): the local side is dropped and the drop is reported.
func TestGitConflictCopyDropped(t *testing.T) {
	const ref = "/repo/.git/refs/heads/main"
	for _, pullFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "push", true: "pull"}[pullFirst], func(t *testing.T) {
			st := newStore(t)
			st.put(t, ref, []byte("aaa\n"))
			c, dir := openCopy(t, st, nil)
			mustPull(t, c)
			writeLocal(t, dir, ref, "bbb\n")
			st.put(t, ref, []byte("ccc\n"))
			if pullFirst {
				mustPull(t, c)
			} else if res := mustPush(t, c); res.Conflicts != 0 || len(res.ConflictPaths) != 0 {
				t.Fatalf("push = %+v", res)
			}
			if s := c.State(); s.Error != CodeGitConflictDropped || s.Conflicts != 0 || s.GitDropped != 1 {
				t.Fatalf("state = %+v", s)
			}
			if got, _ := readLocal(t, dir, ref); got != "ccc\n" {
				t.Fatalf("local ref = %q", got)
			}
			ents, _ := os.ReadDir(filepath.Join(dir, workDir, "repo", ".git", "refs", "heads"))
			if len(ents) != 1 {
				t.Fatalf("refs/heads holds %v", ents)
			}
			mustPush(t, c)
			for _, p := range st.tree(t).Paths() {
				if strings.Contains(p, "conflict") {
					t.Fatalf("a conflict copy reached the area: %s", p)
				}
			}
			// The drop outlives the clean operations after it.
			mustPush(t, c)
			mustPull(t, c)
			if s := c.State(); s.Error != CodeGitConflictDropped || s.GitDropped != 1 {
				t.Fatalf("state after clean operations = %+v", s)
			}
		})
	}
}

// A read-only copy materializes files 0444 and directories 0555 and never
// appends or uploads anything, even with a key that could; remote changes
// still arrive.
func TestReadOnlyCopyNeverPushes(t *testing.T) {
	st := newStore(t)
	st.put(t, "/a/b.txt", []byte("one"))
	c, dir := openCopy(t, st, func(s *Spec) { s.ReadOnly = true })
	mustPull(t, c)
	appends, puts := st.appends.Load(), st.chunkPuts.Load()

	file, sub := filepath.Join(dir, workDir, "a", "b.txt"), filepath.Join(dir, workDir, "a")
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(file); fi.Mode().Perm() != 0o444 {
			t.Fatalf("file mode %v", fi.Mode())
		}
		if fi, _ := os.Stat(sub); fi.Mode().Perm() != 0o555 {
			t.Fatalf("dir mode %v", fi.Mode())
		}
	}
	writeLocal(t, dir, "/new.txt", "local")
	_ = os.Chmod(sub, 0o755)
	_ = os.Chmod(file, 0o644)
	writeLocal(t, dir, "/a/b.txt", "changed here")
	_ = os.Chmod(sub, 0o555)
	if res, err := c.Push(context.Background()); err != nil || res.Pushed != 0 {
		t.Fatalf("Push = %+v, %v", res, err)
	}
	if st.appends.Load() != appends || st.chunkPuts.Load() != puts {
		t.Fatal("a read-only copy pushed")
	}

	st.put(t, "/a/b.txt", []byte("two"))
	st.put(t, "/a/c/d.txt", []byte("three"))
	appends, puts = st.appends.Load(), st.chunkPuts.Load()
	mustPull(t, c)
	if got, _ := readLocal(t, dir, "/a/b.txt"); got != "two" {
		t.Fatalf("remote change not applied: %q", got)
	}
	if got, _ := readLocal(t, dir, "/a/c/d.txt"); got != "three" {
		t.Fatalf("remote file below a locked dir not applied: %q", got)
	}
	if runtime.GOOS != "windows" {
		for _, p := range []string{sub, filepath.Join(sub, "c")} {
			if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o555 {
				t.Fatalf("%s mode %v after the pull", p, fi.Mode())
			}
		}
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st.appends.Load() != appends || st.chunkPuts.Load() != puts {
		t.Fatalf("a read-only copy wrote to the area: %d appends, %d chunks", st.appends.Load()-appends, st.chunkPuts.Load()-puts)
	}
}

// Ruling: a remote delete of a file changed locally since its base keeps
// the local file and pushes it back as a new version; an unchanged file is
// deleted.
func TestRemoteDeleteKeepsLocallyModifiedFile(t *testing.T) {
	st := newStore(t)
	st.put(t, "/kept.txt", []byte("v1"))
	st.put(t, "/gone.txt", []byte("v1"))
	c, dir := openCopy(t, st, nil)
	mustPull(t, c)
	writeLocal(t, dir, "/kept.txt", "still working on it")
	st.del(t, "/kept.txt")
	st.del(t, "/gone.txt")
	mustPull(t, c)
	if _, ok := readLocal(t, dir, "/gone.txt"); ok {
		t.Fatal("an unchanged file survived its remote delete")
	}
	if got, _ := readLocal(t, dir, "/kept.txt"); got != "still working on it" {
		t.Fatalf("local edit lost: %q", got)
	}
	mustPush(t, c)
	if got, ok := st.read(t, "/kept.txt"); !ok || got != "still working on it" {
		t.Fatalf("not pushed back: %q %v", got, ok)
	}

	// The same race seen by a push first.
	writeLocal(t, dir, "/kept.txt", "again")
	st.del(t, "/kept.txt")
	mustPush(t, c)
	if got, _ := st.read(t, "/kept.txt"); got != "again" {
		t.Fatalf("push after a remote delete: %q", got)
	}
}

// Local deletes reach the area; a directory delete is held back (and the
// directory restored) while the area has something new below it.
func TestLocalDeletesArePushed(t *testing.T) {
	st := newStore(t)
	st.put(t, "/d/a.txt", []byte("a"))
	st.put(t, "/e/b.txt", []byte("b"))
	c, dir := openCopy(t, st, nil)
	mustPull(t, c)
	if err := os.RemoveAll(filepath.Join(dir, workDir, "d")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(dir, workDir, "e")); err != nil {
		t.Fatal(err)
	}
	st.put(t, "/e/new.txt", []byte("new"))
	mustPush(t, c)
	if got := st.tree(t).Paths(); !slices.Equal(got, []string{"/e", "/e/new.txt"}) {
		t.Fatalf("area holds %v", got)
	}
	mustPull(t, c)
	if got, _ := readLocal(t, dir, "/e/new.txt"); got != "new" {
		t.Fatalf("the new remote file did not arrive: %q", got)
	}
	if res := mustPush(t, c); res.Pushed != 0 {
		t.Fatalf("not settled: %+v", res)
	}
}

// Ruling: a record that does not follow the tree reloads it from the latest
// checkpoint before anything else is applied.
func TestStreamGapReloadsTree(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, nil)
	mustPull(t, c)
	st.put(t, "/one.txt", []byte("1"))
	st.put(t, "/two.txt", []byte("2"))
	page, err := st.other.Read(context.Background(), 1)
	if err != nil || len(page.Records) != 2 {
		t.Fatalf("Read = %+v, %v", page, err)
	}
	if err := c.onRecord(context.Background(), page.Records[1]); err != nil { // seq 2 after 0: a gap
		t.Fatal(err)
	}
	for _, p := range []string{"/one.txt", "/two.txt"} {
		if _, ok := readLocal(t, dir, p); !ok {
			t.Fatalf("%s missing after the reload", p)
		}
	}
	if seq := c.treeSeq(); seq != 2 {
		t.Fatalf("tree at seq %d", seq)
	}
}

// Ruling: targets are tried in order while they are unavailable; with none
// left the copy is paused.
func TestTargetsTriedInOrder(t *testing.T) {
	st := newStore(t)
	st.put(t, "/f.txt", []byte("f"))
	dead := httptest.NewServer(nil)
	deadURL := dead.URL
	dead.Close()
	deadTarget := areaclient.Target{BaseURL: deadURL, Secret: testRW}

	c, dir := openCopy(t, st, func(s *Spec) { s.Targets = []areaclient.Target{deadTarget, st.target(testRW)} })
	mustPull(t, c)
	if _, ok := readLocal(t, dir, "/f.txt"); !ok || c.State().Paused {
		t.Fatalf("fallback target not used: %+v", c.State())
	}

	c2, _ := openCopy(t, st, func(s *Spec) { s.Targets = []areaclient.Target{deadTarget} })
	if err := c2.Pull(context.Background()); !errors.Is(err, areaclient.ErrUnavailable) {
		t.Fatalf("Pull without a target = %v", err)
	}
	if s := c2.State(); !s.Paused || s.Error != CodeStorageUnavailable {
		t.Fatalf("state = %+v", s)
	}
}

// Ruling: the append epoch is Spec.Epoch() when set, else left out.
func TestAppendCarriesEpoch(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, nil)
	writeLocal(t, dir, "/a.txt", "a")
	mustPush(t, c)
	if body := st.lastAppend(); bytes.Contains(body, []byte(`"epoch"`)) {
		t.Fatalf("unfenced append sent an epoch: %s", body)
	}
	c2, dir2 := openCopy(t, st, func(s *Spec) { s.Epoch = func() uint64 { return 7 } })
	mustPull(t, c2)
	writeLocal(t, dir2, "/b.txt", "b")
	mustPush(t, c2)
	if body := st.lastAppend(); !bytes.Contains(body, []byte(`"epoch":7`)) {
		t.Fatalf("fenced append without its epoch: %s", body)
	}
}

// Interval mode pushes and pulls on its own; Close makes the final push.
func TestIntervalModeSyncsBothWaysAndClosePushes(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, func(s *Spec) { s.IntervalSeconds = 1 })
	writeLocal(t, dir, "/local.txt", "from the agent")
	done := make(chan struct{})
	go func() {
		c.Run(context.Background())
		close(done)
	}()
	waitFor(t, 5*time.Second, "the interval push", func() bool { _, ok := st.read(t, "/local.txt"); return ok })
	st.put(t, "/remote.txt", []byte("from the chat"))
	waitFor(t, 5*time.Second, "the interval pull", func() bool { _, ok := readLocal(t, dir, "/remote.txt"); return ok })

	writeLocal(t, dir, "/last.txt", "written at the end")
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-done
	if got, _ := st.read(t, "/last.txt"); got != "written at the end" {
		t.Fatalf("final push missing: %q", got)
	}
	if err := c.Pull(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Pull after Close = %v", err)
	}
}

// Live mode applies remote records from the subscription as they come.
func TestLiveAppliesRemoteRecords(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, func(s *Spec) { s.Mode = ModeLive })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.Run(ctx)
		close(done)
	}()
	defer func() { cancel(); <-done }()
	waitFor(t, 5*time.Second, "the first sync", func() bool { return !c.State().LastPull.IsZero() })
	st.put(t, "/chat.txt", []byte("hello"))
	waitFor(t, 5*time.Second, "the streamed record", func() bool { got, _ := readLocal(t, dir, "/chat.txt"); return got == "hello" })
}

// The index is written through tmp/ and a rename: staging left by a crash
// does not disturb the next Open, which still has every base.
func TestIndexSurvivesCrashMidWrite(t *testing.T) {
	st := newStore(t)
	st.put(t, "/a.txt", []byte("a"))
	dir := t.TempDir()
	spec := Spec{AreaID: testArea, Keys: testKeys(t), Targets: []areaclient.Target{st.target(testRW)}, Mode: ModeInterval, Writer: testWriter}
	c, err := Open(dir, spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	mustPull(t, c)
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A crash in the middle of the next index write: a torn staging file.
	if err := os.WriteFile(filepath.Join(dir, tmpDir, "index-0011223344556677.json"), []byte(`{"version":1,"ent`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = Open(dir, spec, nil)
	if err != nil {
		t.Fatalf("Open after a torn write: %v", err)
	}
	defer c.Close(context.Background())
	if b, ok := c.index["/a.txt"]; !ok || b.VersionID != st.tree(t).Nodes["/a.txt"].VersionID {
		t.Fatalf("index lost its base: %+v", c.index)
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, tmpDir)); len(ents) != 0 {
		t.Fatalf("staging not cleared: %v", ents)
	}
	// Nothing to do: the base matched.
	if res := mustPush(t, c); res.Pushed != 0 {
		t.Fatalf("push after reopen = %+v", res)
	}

	// An index of another area is refused.
	other := spec
	otherKeys, _ := areacrypt.Derive("far_ffffffffffffffffffffffffffffffff", bytes.Repeat([]byte{1}, 32))
	other.AreaID, other.Keys = otherKeys.AreaID, otherKeys
	if _, err := Open(dir, other, nil); !errors.Is(err, errIndexArea) {
		t.Fatalf("Open with another area = %v", err)
	}
}

func TestOpenRefusesBadSpec(t *testing.T) {
	k := testKeys(t)
	good := Spec{AreaID: testArea, Keys: k, Targets: []areaclient.Target{{BaseURL: "http://127.0.0.1:1"}}, Mode: ModeLive}
	for name, edit := range map[string]func(*Spec){
		"no keys":       func(s *Spec) { s.Keys = nil },
		"other area":    func(s *Spec) { s.AreaID = "far_ffffffffffffffffffffffffffffffff" },
		"no targets":    func(s *Spec) { s.Targets = nil },
		"unknown mode":  func(s *Spec) { s.Mode = "sometimes" },
		"tls mismatch":  func(s *Spec) { s.Targets[0].TLS = true },
		"empty area id": func(s *Spec) { s.AreaID = "" },
	} {
		s := good
		s.Targets = slices.Clone(good.Targets)
		edit(&s)
		if _, err := Open(t.TempDir(), s, nil); err == nil {
			t.Errorf("%s: Open succeeded", name)
		}
	}
}

// Conflict names are the gateway client's, byte for byte (the same table as
// gateway/backend/internal/areas TestConflictNameEdgeCases).
func TestConflictNameMatchesGateway(t *testing.T) {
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
		{"/doc.txt", "agent 01234567", 1, "/doc (conflict agent 01234567 2026-12-22 101500 UTC).txt"},
	} {
		if got := conflictName(tc.path, tc.writer, now, tc.n); got != tc.want {
			t.Errorf("conflictName(%q,%q,%d) = %q, want %q", tc.path, tc.writer, tc.n, got, tc.want)
		}
	}
	long := "/" + strings.Repeat("é", 120) + ".txt"
	if got := conflictName(long, "bob", now, 1); areaclient.CleanPath(got) != nil {
		t.Fatalf("long conflict name %q is not a clean path", got)
	}
}

func TestIgnoreRules(t *testing.T) {
	ig := newIgnorer([]byte("# comment\n*.log\n!keep.log\n/root-only.txt\ndocs/*.tmp\n**/gen/**\ncache?/\n\\#literal\n"), nil)
	for _, tc := range []struct {
		path  string
		isDir bool
		want  bool
	}{
		{"/node_modules", true, true},
		{"/a/node_modules/x.js", false, true},
		{"/node_modules", false, false}, // a file of that name is not a directory
		{"/src/target/x", false, true},
		{"/x.log", false, true},
		{"/deep/er/x.log", false, true},
		{"/keep.log", false, false},
		{"/sub/keep.log", false, false},
		{"/root-only.txt", false, true},
		{"/sub/root-only.txt", false, false},
		{"/docs/a.tmp", false, true},
		{"/docs/sub/a.tmp", false, false},
		{"/x/gen/y/z.go", false, true},
		{"/gen", true, false},
		{"/cache1", true, true},
		{"/cache1", false, false},
		{"/#literal", false, true},
		{"/main.go", false, false},
	} {
		if got := ig.ignored(tc.path, tc.isDir); got != tc.want {
			t.Errorf("ignored(%q, dir=%v) = %v, want %v", tc.path, tc.isDir, got, tc.want)
		}
	}
	// A "!" line can bring back a default.
	if newIgnorer([]byte("!dist/\n"), nil).ignored("/dist/app.js", false) {
		t.Error("!dist/ did not re-include dist")
	}
}

// PendingChanges counts what the next push would send: nothing after a
// pull or a push, a local write until it is pushed.
func TestPendingChangesCountsUnpushedWrites(t *testing.T) {
	st := newStore(t)
	st.put(t, "/a.txt", []byte("remote"))
	c, dir := openCopy(t, st, nil)
	mustPull(t, c)
	if n, err := c.PendingChanges(); err != nil || n != 0 {
		t.Fatalf("after the pull: %d, %v", n, err)
	}
	writeLocal(t, dir, "/b.txt", "local")
	if n, err := c.PendingChanges(); err != nil || n != 1 {
		t.Fatalf("after a local write: %d, %v", n, err)
	}
	mustPush(t, c)
	if n, err := c.PendingChanges(); err != nil || n != 0 {
		t.Fatalf("after the push: %d, %v", n, err)
	}
	if err := c.Abort(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PendingChanges(); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed copy: %v", err)
	}
}
