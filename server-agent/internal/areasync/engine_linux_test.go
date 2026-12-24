// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package areasync

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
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
