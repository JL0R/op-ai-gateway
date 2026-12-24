// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package areasync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// finishesWithin fails the test when fn has not returned after d (a blocked open).
func finishesWithin(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s blocked", what)
	}
}

// A FIFO planted as .opignore neither blocks a pull nor changes the rules.
func TestOpignoreFIFODoesNotBlock(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, nil)
	if err := syscall.Mkfifo(filepath.Join(dir, workDir, ignoreFile), 0o644); err != nil {
		t.Fatal(err)
	}
	finishesWithin(t, 3*time.Second, "a pull with a FIFO .opignore", func() { _ = c.Pull(context.Background()) })
	if !c.ign.Load().ignored("/node_modules", true) || c.ign.Load().ignored("/x.log", false) {
		t.Fatal("the rules changed")
	}
}

// An oversized .opignore (a sparse 1 GiB file) is not read: the rules in
// force stay.
func TestOpignoreOversizeIsNotRead(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, nil)
	writeLocal(t, dir, "/.opignore", "*.log\n")
	c.loadIgnorer()
	if !c.ign.Load().ignored("/x.log", false) {
		t.Fatal("rules not loaded")
	}
	f, err := os.OpenFile(filepath.Join(dir, workDir, ignoreFile), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(1 << 30); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	start := time.Now()
	c.loadIgnorer()
	if took := time.Since(start); took > time.Second {
		t.Fatalf("reading an oversized .opignore took %v", took)
	}
	if !c.ign.Load().ignored("/x.log", false) {
		t.Fatal("an unusable .opignore dropped the rules in force")
	}
	_ = os.Remove(f.Name()) // not for the final push to upload
}

// A file swapped for a FIFO or a link between the scan and the read is not
// opened in a way that blocks or follows: it waits for the next push.
func TestChunkLocalRefusesSwappedFile(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, nil)
	writeLocal(t, dir, "/a.txt", "content")
	writeLocal(t, dir, "/other.txt", "other")
	l, _, err := c.localAt("/a.txt")
	if err != nil || l == nil {
		t.Fatal(err)
	}
	full := filepath.Join(dir, workDir, "a.txt")
	_ = os.Remove(full)
	if err := syscall.Mkfifo(full, 0o644); err != nil {
		t.Fatal(err)
	}
	finishesWithin(t, 3*time.Second, "chunking a FIFO", func() {
		if _, _, err := c.chunkLocal("/a.txt", l, nil); !errors.Is(err, errChanged) {
			t.Errorf("chunkLocal of a FIFO = %v", err)
		}
	})
	_ = os.Remove(full)
	if err := os.Symlink("other.txt", full); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.chunkLocal("/a.txt", l, nil); !errors.Is(err, errChanged) {
		t.Fatalf("chunkLocal through a link = %v", err)
	}
	finishesWithin(t, 3*time.Second, "a push with a FIFO in the tree", func() { _, _ = c.Push(context.Background()) })
}

// A directory the scan cannot read is counted and nothing below it is
// deleted in the area.
func TestUnreadableDirIsNotDeleted(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode 000 directory")
	}
	st := newStore(t)
	st.put(t, "/locked/a.txt", []byte("a"))
	c, dir := openCopy(t, st, nil)
	mustPull(t, c)
	locked := filepath.Join(dir, workDir, "locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	mustPush(t, c)
	if _, ok := st.read(t, "/locked/a.txt"); !ok {
		t.Fatal("a file below an unreadable directory was deleted remotely")
	}
	if s := c.State(); s.Unsyncable != 1 {
		t.Fatalf("state = %+v", s)
	}
}

// Local names the area cannot hold are left out and counted, a directory
// once for everything in it.
func TestUnsyncableLocalNamesAreCounted(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, nil)
	writeLocal(t, dir, "/bad\x01name.txt", "x")
	writeLocal(t, dir, "/bad\x02dir/a.txt", "y")
	writeLocal(t, dir, "/good.txt", "z")
	mustPush(t, c)
	if got := st.tree(t).Paths(); len(got) != 1 || got[0] != "/good.txt" {
		t.Fatalf("area holds %q", got)
	}
	if s := c.State(); s.Unsyncable != 2 {
		t.Fatalf("state = %+v", s)
	}
}

// A mode change of a directory goes through a descriptor of the directory
// itself: a link in its place (here to another directory of the tree) is
// refused, the other directory keeps its mode.
func TestChmodDirRefusesLink(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, nil)
	work := filepath.Join(dir, workDir)
	if err := os.Mkdir(filepath.Join(work, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	if err := chmodDir(c.work, "link", 0o555); !errors.Is(err, errChanged) {
		t.Fatalf("chmodDir through a link = %v", err)
	}
	if fi, _ := os.Stat(filepath.Join(work, "real")); fi.Mode().Perm() != 0o755 {
		t.Fatalf("the link target changed mode: %v", fi.Mode())
	}
}
