// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package areasync

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A burst of 50 writes within 100 ms becomes one push: inotify reports every
// write, the 200 ms debounce waits for the burst to settle.
func TestDebounceCoalescesBursts(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, func(s *Spec) { s.Mode = ModeLive })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.Run(ctx)
		close(done)
	}()
	defer func() { cancel(); <-done }()
	waitFor(t, 5*time.Second, "the first sync", func() bool { return !c.State().LastPush.IsZero() })
	before := st.appends.Load()

	start := time.Now()
	for i := range 50 {
		name := filepath.Join(dir, workDir, fmt.Sprintf("f%02d.txt", i))
		if err := os.WriteFile(name, []byte(fmt.Sprint(i)), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Logf("the burst took %v (more than 100 ms)", took)
	}
	waitFor(t, 5*time.Second, "the push", func() bool { return st.appends.Load() > before })
	time.Sleep(time.Second) // a second push would come within the debounce
	if n := st.appends.Load() - before; n != 1 {
		t.Fatalf("%d appends for one burst, want 1", n)
	}
	if got := len(st.tree(t).Nodes); got != 50 {
		t.Fatalf("area holds %d files, want 50", got)
	}
}

// New directories are watched as they appear: a file written in a fresh
// subdirectory is pushed without waiting for the rescan.
func TestWatcherArmsNewDirectories(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, func(s *Spec) { s.Mode = ModeLive })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.Run(ctx)
		close(done)
	}()
	defer func() { cancel(); <-done }()
	waitFor(t, 5*time.Second, "the first sync", func() bool { return !c.State().LastPush.IsZero() })
	sub := filepath.Join(dir, workDir, "new", "deeper")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "the directory push", func() bool { _, ok := st.tree(t).Nodes["/new/deeper"]; return ok })
	if err := os.WriteFile(filepath.Join(sub, "late.txt"), []byte("late"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "the file push", func() bool { got, _ := st.read(t, "/new/deeper/late.txt"); return got == "late" })
}

// The watcher opens directories without following links or blocking: a
// FIFO where a directory was does not hang it.
func TestWatcherDoesNotBlockOnFIFO(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, nil)
	if err := syscall.Mkfifo(filepath.Join(dir, workDir, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	w, err := newWatcher(c.work, func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	done := make(chan struct{})
	go func() {
		w.(*inotifyWatcher).add("pipe")
		_ = w.(*inotifyWatcher).addTree("pipe")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the watcher blocked on a FIFO")
	}
}

// limitedFactory is a watcher factory whose directory watches fail with
// ENOSPC after the first (the root) one.
func limitedFactory(root *os.Root, skip func(string) bool) (watcher, error) {
	var n atomic.Int32
	return newInotifyWatcher(root, skip, func(fd int, path string, mask uint32) (int, error) {
		if n.Add(1) > 1 {
			return -1, syscall.ENOSPC
		}
		return unix.InotifyAddWatch(fd, path, mask)
	})
}

// logCapture swaps the default logger for one writing to the returned
// buffer and restores it with the test.
func logCapture(t *testing.T) *syncBuffer {
	t.Helper()
	b := &syncBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(b, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return b
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func runLiveCopy(t *testing.T, c *Copy) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })
}

// A directory the kernel would not watch (inotify limit) is counted: the
// copy reports sync.watch_limited and logs it once.
func TestWatchAddFailureReportsWatchLimited(t *testing.T) {
	logs := logCapture(t)
	old := watcherFactory
	watcherFactory = limitedFactory
	t.Cleanup(func() { watcherFactory = old })
	st := newStore(t)
	c, dir := openCopy(t, st, func(s *Spec) { s.Mode = ModeLive })
	if err := os.MkdirAll(filepath.Join(dir, workDir, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	runLiveCopy(t, c)
	waitFor(t, 5*time.Second, "the watch_limited state", func() bool { return c.State().Error == CodeWatchLimited })
	for range 3 {
		mustPush(t, c)
	}
	if got := c.State().Error; got != CodeWatchLimited {
		t.Fatalf("state error %q after more pushes, want %q", got, CodeWatchLimited)
	}
	if n := strings.Count(logs.String(), "file watches"); n != 1 {
		t.Fatalf("%d log lines about the watch limit, want 1:\n%s", n, logs.String())
	}
}

// A watcher that cannot start (inotify instance limit) leaves the copy on
// its rescans and says so.
func TestWatchInitFailureReportsWatchLimited(t *testing.T) {
	logs := logCapture(t)
	old := watcherFactory
	watcherFactory = func(*os.Root, func(string) bool) (watcher, error) { return nil, syscall.EMFILE }
	t.Cleanup(func() { watcherFactory = old })
	st := newStore(t)
	c, _ := openCopy(t, st, func(s *Spec) { s.Mode = ModeLive })
	runLiveCopy(t, c)
	waitFor(t, 5*time.Second, "the watch_limited state", func() bool { return c.State().Error == CodeWatchLimited })
	mustPush(t, c)
	if n := strings.Count(logs.String(), "file watches"); n != 1 {
		t.Fatalf("%d log lines about the watch limit, want 1:\n%s", n, logs.String())
	}
}

// Without a problem the code is not set.
func TestWatchHealthyReportsNoWatchLimited(t *testing.T) {
	st := newStore(t)
	c, _ := openCopy(t, st, func(s *Spec) { s.Mode = ModeLive })
	runLiveCopy(t, c)
	waitFor(t, 5*time.Second, "the first sync", func() bool { return !c.State().LastPush.IsZero() })
	if got := c.State().Error; got != "" {
		t.Fatalf("state error %q, want none", got)
	}
}

// What the engine itself places or removes for a remote record is not a
// local change: its inotify events do not arm a push. Any other event
// still does.
func TestRemoteApplyDoesNotArmPush(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, func(s *Spec) { s.Mode = ModeLive })
	runLiveCopy(t, c)
	waitFor(t, 5*time.Second, "the first sync", func() bool { return !c.State().LastPush.IsZero() })
	time.Sleep(300 * time.Millisecond) // the follower has caught up and subscribed

	st.put(t, "/dir/remote.txt", []byte("remote"))
	reads := st.journalReads.Load() // after the helper's own reads
	waitFor(t, 5*time.Second, "the remote file", func() bool { got, ok := readLocal(t, dir, "/dir/remote.txt"); return ok && got == "remote" })
	time.Sleep(time.Second)
	if n := st.journalReads.Load() - reads; n != 0 {
		t.Fatalf("%d journal reads after a remote apply, want none (a push ran)", n)
	}

	st.del(t, "/dir/remote.txt")
	reads = st.journalReads.Load()
	waitFor(t, 5*time.Second, "the remote delete", func() bool { _, ok := readLocal(t, dir, "/dir/remote.txt"); return !ok })
	time.Sleep(time.Second)
	if n := st.journalReads.Load() - reads; n != 0 {
		t.Fatalf("%d journal reads after a remote delete, want none", n)
	}

	// A local change still arms the push.
	writeLocal(t, dir, "/local.txt", "mine")
	waitFor(t, 5*time.Second, "the local push", func() bool { got, _ := st.read(t, "/local.txt"); return got == "mine" })
}

// The suppression is per name and verified: within the window after a
// remote apply, a local write to another name and a local edit of the
// applied name itself are both pushed promptly (not left to the 60 s
// rescan).
func TestRemoteApplyWindowStillPushesLocalEdits(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, func(s *Spec) { s.Mode = ModeLive })
	runLiveCopy(t, c)
	waitFor(t, 5*time.Second, "the first sync", func() bool { return !c.State().LastPush.IsZero() })
	time.Sleep(300 * time.Millisecond)

	st.put(t, "/applied.txt", []byte("remote"))
	waitFor(t, 5*time.Second, "the remote file", func() bool { got, ok := readLocal(t, dir, "/applied.txt"); return ok && got == "remote" })
	// Inside the window: another name, then the applied name itself.
	writeLocal(t, dir, "/other.txt", "other")
	waitFor(t, 2*time.Second, "the other name's push", func() bool { got, _ := st.read(t, "/other.txt"); return got == "other" })

	st.put(t, "/applied2.txt", []byte("remote2"))
	waitFor(t, 5*time.Second, "the second remote file", func() bool { got, ok := readLocal(t, dir, "/applied2.txt"); return ok && got == "remote2" })
	editLocal(dir, "/applied2.txt", "edited locally")
	waitFor(t, 3*time.Second, "the edit of an applied name", func() bool { got, _ := st.read(t, "/applied2.txt"); return got == "edited locally" })
}

// The unwatched marks go when a re-add succeeds and when the directory is
// forgotten.
func TestWatcherUnwatchedMarksClear(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, nil)
	if err := os.MkdirAll(filepath.Join(dir, workDir, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	var fail atomic.Bool
	fail.Store(true)
	var first atomic.Bool
	w, err := newInotifyWatcher(c.work, func(string) bool { return false }, func(fd int, p string, m uint32) (int, error) {
		if first.CompareAndSwap(false, true) || !fail.Load() {
			return unix.InotifyAddWatch(fd, p, m) // the root
		}
		return -1, syscall.ENOSPC
	})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	iw := w.(*inotifyWatcher)
	if n := iw.Limited(); n != 2 {
		t.Fatalf("Limited = %d, want 2 (a and a/b)", n)
	}
	fail.Store(false)
	iw.add("a")
	if n := iw.Limited(); n != 1 {
		t.Fatalf("Limited = %d after a re-add, want 1", n)
	}
	iw.forget("a/b")
	if n := iw.Limited(); n != 0 {
		t.Fatalf("Limited = %d after forget, want 0", n)
	}
}
