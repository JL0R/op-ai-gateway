// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"context"
	"op-ai-server-agent/internal/areaclient"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A local write that lands while the remote version downloads is never
// overwritten: the remote version takes the name, the write becomes the
// conflict copy, and both reach the area.
func TestLocalWriteDuringDownloadIsKept(t *testing.T) {
	for _, tc := range []struct {
		name, path, copyName string
		existing             bool
	}{
		{"existing file", "/doc.txt", "/doc (conflict agent 01234567 2026-12-24 101500 UTC).txt", true},
		{"absent file", "/new.txt", "/new (conflict agent 01234567 2026-12-24 101500 UTC).txt", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newStore(t)
			if tc.existing {
				st.put(t, tc.path, []byte("v1"))
			}
			c, dir := openCopy(t, st, nil)
			mustPull(t, c)
			st.put(t, tc.path, []byte("remote v2"))
			st.onNextBatchGet(func() { editLocal(dir, tc.path, "agent edit") })
			mustPull(t, c)
			if got, _ := readLocal(t, dir, tc.path); got != "remote v2" {
				t.Fatalf("local original = %q", got)
			}
			if got, _ := readLocal(t, dir, tc.copyName); got != "agent edit" {
				t.Fatalf("the write during the download was lost: conflict copy = %q", got)
			}
			mustPush(t, c)
			if got, _ := st.read(t, tc.copyName); got != "agent edit" {
				t.Fatalf("remote conflict copy = %q", got)
			}
			if got, _ := st.read(t, tc.path); got != "remote v2" {
				t.Fatalf("remote original = %q", got)
			}
		})
	}
}

// The path recreated between moving the old file aside and placing the new
// one: the placement does not replace it, it becomes a conflict copy.
func TestPathRecreatedDuringPlacementIsKept(t *testing.T) {
	st := newStore(t)
	st.put(t, "/doc.txt", []byte("v1"))
	c, dir := openCopy(t, st, nil)
	mustPull(t, c)
	st.put(t, "/doc.txt", []byte("remote v2"))
	first := true
	setAsideHook(t, func(string) {
		if first {
			first = false
			editLocal(dir, "/doc.txt", "recreated")
		}
	})
	mustPull(t, c)
	if got, _ := readLocal(t, dir, "/doc.txt"); got != "remote v2" {
		t.Fatalf("local original = %q", got)
	}
	if got, _ := readLocal(t, dir, "/doc (conflict agent 01234567 2026-12-24 101500 UTC).txt"); got != "recreated" {
		t.Fatalf("recreated file lost: %q", got)
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, workDir)); len(ents) != 2 {
		t.Fatalf("working tree holds %v (the unchanged old file should be gone)", ents)
	}
}

// A remote delete of an unchanged file: a write that reaches the file after
// it was moved aside (through a descriptor the agent kept open) keeps it,
// and it goes back to its name and is pushed again.
func TestLocalWriteDuringRemoteDeleteIsKept(t *testing.T) {
	st := newStore(t)
	st.put(t, "/f.txt", []byte("v1"))
	c, dir := openCopy(t, st, nil)
	mustPull(t, c)
	fd, err := os.OpenFile(filepath.Join(dir, workDir, "f.txt"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	setAsideHook(t, func(string) { _, _ = fd.WriteString(" and a late edit") })
	st.del(t, "/f.txt")
	mustPull(t, c)
	if got, _ := readLocal(t, dir, "/f.txt"); got != "v1 and a late edit" {
		t.Fatalf("late edit lost: %q", got)
	}
	mustPush(t, c)
	if got, _ := st.read(t, "/f.txt"); got != "v1 and a late edit" {
		t.Fatalf("not pushed back: %q", got)
	}

	// The path recreated right after the move: the new file stays and is
	// pushed; the unchanged old one goes.
	st.del(t, "/f.txt")
	setAsideHook(t, func(string) { editLocal(dir, "/f.txt", "recreated") })
	mustPull(t, c)
	if got, _ := readLocal(t, dir, "/f.txt"); got != "recreated" {
		t.Fatalf("recreated file = %q", got)
	}
	mustPush(t, c)
	if got, _ := st.read(t, "/f.txt"); got != "recreated" {
		t.Fatalf("recreated file not pushed: %q", got)
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, workDir)); len(ents) != 1 {
		t.Fatalf("working tree holds %v", ents)
	}
}

// Leftovers of a crash in the working tree are cleared at Open: staging is
// removed, a moved-aside file becomes a conflict copy (it may hold the only
// copy of an edit); a user file that merely looks similar is left alone.
func TestOpenSweepsLeftovers(t *testing.T) {
	st := newStore(t)
	dir := t.TempDir()
	work := filepath.Join(dir, workDir)
	files := map[string]string{
		".opsync-0123456789abcdef.tmp":             "staging",
		".opsync-old-0123456789abcdef-doc.txt.tmp": "lost edit",
		"sub/.opsync-old-fedcba9876543210.tmp":     "anonymous",
		".opsync-notes.tmp":                        "a user file",
		".opsync-old-xyz.tmp":                      "another user file",
	}
	for name, content := range files {
		full := filepath.Join(work, filepath.FromSlash(name))
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	spec := Spec{AreaID: testArea, Keys: testKeys(t), Targets: []areaclient.Target{st.target(testRW)}, Mode: ModeInterval, Writer: testWriter}
	c, err := Open(dir, spec, func() time.Time { return testNow })
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	if _, ok := readLocal(t, dir, "/.opsync-0123456789abcdef.tmp"); ok {
		t.Fatal("staging left in place")
	}
	want := map[string]string{
		"/doc (conflict agent 01234567 2026-12-24 101500 UTC).txt":       "lost edit",
		"/sub/recovered (conflict agent 01234567 2026-12-24 101500 UTC)": "anonymous",
		"/.opsync-notes.tmp":   "a user file",
		"/.opsync-old-xyz.tmp": "another user file",
	}
	for p, content := range want {
		if got, _ := readLocal(t, dir, p); got != content {
			t.Fatalf("%s = %q, want %q", p, got, content)
		}
	}
	if s := c.State(); s.Conflicts != 2 {
		t.Fatalf("state = %+v", s)
	}
	mustPush(t, c)
	for p, content := range want {
		if got, _ := st.read(t, p); got != content {
			t.Fatalf("area %s = %q, want %q", p, got, content)
		}
	}
}

// One Run at a time: a second call while one runs returns at once.
func TestRunRefusesSecondConcurrentCall(t *testing.T) {
	st := newStore(t)
	c, _ := openCopy(t, st, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.Run(ctx)
		close(done)
	}()
	defer func() { cancel(); <-done }()
	waitFor(t, 5*time.Second, "the first sync", func() bool { return !c.State().LastPull.IsZero() })
	second := make(chan struct{})
	go func() {
		c.Run(context.Background())
		close(second)
	}()
	select {
	case <-second:
	case <-time.After(2 * time.Second):
		t.Fatal("a second Run did not return")
	}
}

// A remote directory delete is applied: its files are moved aside and go,
// then the directory goes too, and the next push leaves the area empty. A
// file changed during the delete is put back and keeps its directory, and
// both are pushed again.
func TestRemoteDirectoryDeleteIsApplied(t *testing.T) {
	t.Run("unchanged", func(t *testing.T) {
		st := newStore(t)
		st.put(t, "/d/f.txt", []byte("f"))
		c, dir := openCopy(t, st, nil)
		mustPull(t, c)
		st.del(t, "/d")
		mustPull(t, c)
		if _, err := os.Lstat(filepath.Join(dir, workDir, "d")); !os.IsNotExist(err) {
			t.Fatalf("local d after the remote delete: %v", err)
		}
		mustPush(t, c)
		if got := st.tree(t).Paths(); len(got) != 0 {
			t.Fatalf("the push brought back %v", got)
		}
	})
	t.Run("changed during the delete", func(t *testing.T) {
		st := newStore(t)
		st.put(t, "/d/f.txt", []byte("f"))
		c, dir := openCopy(t, st, nil)
		mustPull(t, c)
		fd, err := os.OpenFile(filepath.Join(dir, workDir, "d", "f.txt"), os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer fd.Close()
		setAsideHook(t, func(string) { _, _ = fd.WriteString(" edited") })
		st.del(t, "/d")
		mustPull(t, c)
		if got, _ := readLocal(t, dir, "/d/f.txt"); got != "f edited" {
			t.Fatalf("local d/f.txt = %q", got)
		}
		mustPush(t, c)
		if got, _ := st.read(t, "/d/f.txt"); got != "f edited" {
			t.Fatalf("area d/f.txt = %q", got)
		}
		if n, ok := st.tree(t).Nodes["/d"]; !ok || n.Type != areaclient.TypeDir {
			t.Fatal("the directory was not pushed back")
		}
	})
}

// A placement that fails after the local file was moved aside puts the
// original back (the path counts as skipped and is retried next pass).
func TestFailedPlacementPutsOriginalBack(t *testing.T) {
	st := newStore(t)
	st.put(t, "/doc.txt", []byte("v1"))
	c, dir := openCopy(t, st, nil)
	mustPull(t, c)
	writeLocal(t, dir, "/other.txt", "unrelated")
	st.put(t, "/doc.txt", []byte("v2"))
	testHookBeforePlace = func(_, tmp string) { _ = c.work.Remove(tmp) } // the staged file vanishes
	t.Cleanup(func() { testHookBeforePlace = nil })
	mustPull(t, c)
	if got, _ := readLocal(t, dir, "/doc.txt"); got != "v1" {
		t.Fatalf("original not put back: %q", got)
	}
	if s := c.State(); s.Skipped != 1 || s.Conflicts != 0 {
		t.Fatalf("state = %+v", s)
	}
	testHookBeforePlace = nil
	mustPull(t, c)
	if got, _ := readLocal(t, dir, "/doc.txt"); got != "v2" {
		t.Fatalf("the retry did not apply v2: %q", got)
	}
}

// A directory that appears locally where a remote directory is being made
// is taken as is, not moved aside as a conflict copy.
func TestDirectoryAppearingDuringApplyIsAdopted(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, nil)
	mustPull(t, c)
	e, err := st.other.PutEntry("/x", areaclient.Node{Type: areaclient.TypeDir, MTime: time.Now()}, "", gwWriter)
	if err != nil {
		t.Fatal(err)
	}
	st.mustAppend(t, e)
	t.Cleanup(func() { testHookBeforePlace = nil })
	testHookBeforePlace = func(p, _ string) {
		if p == "/x" {
			_ = os.Mkdir(filepath.Join(dir, workDir, "x"), 0o755)
			editLocal(dir, "/x/mine.txt", "mine")
		}
	}
	mustPull(t, c)
	if got, _ := readLocal(t, dir, "/x/mine.txt"); got != "mine" {
		t.Fatalf("x/mine.txt = %q", got)
	}
	if s := c.State(); s.Conflicts != 0 {
		t.Fatalf("state = %+v", s)
	}
	if b, ok := c.index["/x"]; !ok || b.VersionID != e.NewVersionID {
		t.Fatalf("x not adopted: %+v", b)
	}
	mustPush(t, c)
	if got, _ := st.read(t, "/x/mine.txt"); got != "mine" {
		t.Fatalf("area x/mine.txt = %q", got)
	}
}
