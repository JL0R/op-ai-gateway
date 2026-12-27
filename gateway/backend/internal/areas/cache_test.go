// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"context"
	"io"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestChunkCacheLRUByBytes(t *testing.T) {
	c := newChunkCache(10)
	c.add("a", make([]byte, 4))
	c.add("b", make([]byte, 4))
	if _, ok := c.get("a"); !ok { // a is now the most recent
		t.Fatal("a missing")
	}
	c.add("c", make([]byte, 4)) // evicts b, the least recent
	if _, ok := c.get("b"); ok {
		t.Fatal("b survived")
	}
	for _, k := range []string{"a", "c"} {
		if _, ok := c.get(k); !ok {
			t.Fatalf("%s evicted", k)
		}
	}
	c.add("huge", make([]byte, 11)) // larger than the cache: not kept
	if _, ok := c.get("huge"); ok || c.size != 8 {
		t.Fatalf("huge kept, size %d", c.size)
	}
}

// waitUntil polls cond for up to 3 s.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestStaleTreeRefusedWhileStreamDown pins that a tree the subscription has
// not vouched for (no record or heartbeat) for more than 45 s is not served
// as is: a read first brings it to the head, and when the storage server
// does not answer, the read fails as unavailable instead of answering from
// the stale tree.
func TestStaleTreeRefusedWhileStreamDown(t *testing.T) {
	env, a, b := staleTreeEnv(t, false)
	ctx := context.Background()
	mustWrite(t, b, "/b.txt", []byte("b"), WriteOptions{})
	env.clock.Advance(time.Second)
	env.fake.failJournalReads(true)
	reads := map[string]func() error{
		"stat": func() error { _, err := a.Stat(ctx, testAreaID, "/a.txt"); return err },
		"list": func() error { _, err := a.List(ctx, testAreaID, "/", 0); return err },
		"open": func() error {
			rc, _, err := a.Open(ctx, testAreaID, "/a.txt")
			if err == nil {
				_ = rc.Close()
			}
			return err
		},
		"read range": func() error { _, _, err := a.ReadRange(ctx, testAreaID, "/a.txt", 0, 1); return err },
	}
	for name, read := range reads {
		if err := read(); Code(err) != "files.storage_unavailable" {
			t.Errorf("%s on a stale tree: %v, want files.storage_unavailable", name, err)
		}
	}

	// Once the journal answers, the read refreshes and sees what the
	// silent stream did not deliver.
	env.fake.failJournalReads(false)
	if n, err := a.Stat(ctx, testAreaID, "/b.txt"); err != nil || n.Size != 1 {
		t.Fatalf("stat after the refresh: %+v %v", n, err)
	}
	rc, _, err := a.Open(ctx, testAreaID, "/b.txt")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(got) != "b" {
		t.Fatalf("read %q, %v", got, err)
	}
}

// staleTreeEnv is a client a (writable or not) whose cached tree of /a.txt
// is stale: its stream is muted and the clock is past staleAfter. b writes
// to the same area.
func staleTreeEnv(t *testing.T, writable bool) (*testEnv, *Client, *Client) {
	t.Helper()
	env := newTestEnv(t)
	a, b := env.client(writable), env.client(true)
	ctx := context.Background()
	streams := env.fake.streamCount()
	mustWrite(t, b, "/a.txt", []byte("a"), WriteOptions{})
	env.fake.mute(true)
	if _, err := a.Stat(ctx, testAreaID, "/a.txt"); err != nil {
		t.Fatal(err)
	}
	// b subscribed with its write, a with its Stat. Wait for both streams:
	// each subscription reads the journal before it streams, and a read that
	// came after a test's holdJournalReads would take the hold meant for a's
	// reads.
	waitUntil(t, "both subscriptions", func() bool { return env.fake.streamCount() >= streams+2 })
	env.clock.Advance(46 * time.Second)
	return env, a, b
}

// holdJournalReads makes the next journal read wait for the returned
// release; the channel it also returns closes when that read is held. The
// release also runs at cleanup, before the fake store closes: a test that
// fails while the read is held would otherwise leave the server's Close
// waiting for that request until the package times out.
func holdJournalReads(t *testing.T, env *testEnv) (held <-chan struct{}, release func()) {
	t.Helper()
	h, r := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	env.fake.setAfterRead(func() {
		if first.CompareAndSwap(false, true) {
			close(h)
			<-r
		}
	})
	var once sync.Once
	release = func() { once.Do(func() { close(r) }) }
	t.Cleanup(release)
	return h, release
}

// waitForRefreshWaiters waits until n goroutines are blocked in a select
// under refreshGated: the one running the held refresh (waiting for its
// HTTP answer) and the callers queued at the gate behind it. A test
// releases the held refresh only once the callers behind it are waiting.
func waitForRefreshWaiters(t *testing.T, n int) {
	t.Helper()
	waitUntil(t, "callers queued at the refresh gate", func() bool {
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		queued := 0
		for _, g := range strings.Split(string(buf), "\n\n") {
			if strings.Contains(g, "[select") && strings.Contains(g, "areaState).refreshGated") &&
				!strings.Contains(g, "(*areaState).run") {
				queued++
			}
		}
		return queued >= n
	})
}

// statBurst fires n concurrent Stats of /a.txt and returns their errors.
func statBurst(a *Client, n int) []error {
	errs := make(chan error, n)
	for range n {
		go func() {
			_, err := a.Stat(context.Background(), testAreaID, "/a.txt")
			errs <- err
		}()
	}
	out := make([]error, 0, n)
	for range n {
		out = append(out, <-errs)
	}
	return out
}

// TestStaleTreeRefreshSingleFlight pins that a burst of reads of one stale
// tree refreshes it once: the readers behind the first wait for it and find
// the tree current.
func TestStaleTreeRefreshSingleFlight(t *testing.T) {
	env, a, _ := staleTreeEnv(t, false)
	held, release := holdJournalReads(t, env)
	before := env.fake.journalReadCount()
	const n = 8
	res := make(chan []error)
	go func() { res <- statBurst(a, n) }()
	<-held
	waitForRefreshWaiters(t, n)
	release()
	for _, err := range <-res {
		if err != nil {
			t.Errorf("stat: %v", err)
		}
	}
	if got := env.fake.journalReadCount() - before; got != 1 {
		t.Fatalf("%d journal reads for %d concurrent reads, want 1", got, n)
	}
}

// TestStaleTreeRefreshFailureShared pins that when the refresh of a burst
// fails, the readers queued behind it take its failure instead of each
// running a refresh against the failing server in turn.
func TestStaleTreeRefreshFailureShared(t *testing.T) {
	env, a, _ := staleTreeEnv(t, false)
	env.fake.failJournalReads(true)
	held, release := holdJournalReads(t, env)
	before := env.fake.journalReadCount()
	const n = 8
	res := make(chan []error)
	go func() { res <- statBurst(a, n) }()
	<-held
	waitForRefreshWaiters(t, n)
	release()
	for _, err := range <-res {
		if Code(err) != "files.storage_unavailable" {
			t.Errorf("stat: %v, want files.storage_unavailable", err)
		}
	}
	if got := env.fake.journalReadCount() - before; got != 1 {
		t.Fatalf("%d journal reads for %d concurrent reads, want 1", got, n)
	}
}

// TestRefreshAfterAppendNotShared pins that a refresh queued behind one that
// started before another client's append runs its own: it must cover the
// append, so the outcome of the earlier refresh is not taken.
func TestRefreshAfterAppendNotShared(t *testing.T) {
	env, a, b := staleTreeEnv(t, true)
	ctx := context.Background()
	st, err := a.area(ctx, testAreaID, false)
	if err != nil {
		t.Fatal(err)
	}
	held, release := holdJournalReads(t, env)
	first := make(chan error, 1)
	go func() { first <- st.refresh(ctx) }()
	<-held // its page was taken before the append below
	mustWrite(t, b, "/b.txt", []byte("b"), WriteOptions{})
	second := make(chan error, 1)
	go func() { second <- st.refresh(ctx) }()
	waitForRefreshWaiters(t, 2)
	before := env.fake.journalReadCount()
	release()
	for _, c := range []chan error{first, second} {
		if err := <-c; err != nil {
			t.Fatal(err)
		}
	}
	if got := env.fake.journalReadCount() - before; got != 1 {
		t.Fatalf("%d journal reads after the release, want the second refresh's 1", got)
	}
	if n, err := a.Stat(ctx, testAreaID, "/b.txt"); err != nil || n.Size != 1 {
		t.Fatalf("stat of the appended file: %+v %v", n, err)
	}
}

// TestStaleTreeFreshenedWhileQueuedSkipsSharedFailure pins that a reader
// queued behind a failing refresh, whose tree a heartbeat freshened while it
// waited, reads the fresh tree instead of taking the shared failure.
func TestStaleTreeFreshenedWhileQueuedSkipsSharedFailure(t *testing.T) {
	env, a, _ := staleTreeEnv(t, false)
	ctx := context.Background()
	st, err := a.area(ctx, testAreaID, false)
	if err != nil {
		t.Fatal(err)
	}
	env.fake.failJournalReads(true)
	held, release := holdJournalReads(t, env)
	first := make(chan error, 1)
	go func() { first <- st.refreshIfStale(ctx) }()
	<-held
	second := make(chan error, 1)
	go func() { second <- st.refreshIfStale(ctx) }()
	waitForRefreshWaiters(t, 2)
	st.markHeard() // a heartbeat arrives while the second reader waits
	release()
	if err := <-first; Code(err) != "files.storage_unavailable" {
		t.Fatalf("held refresh: %v, want files.storage_unavailable", err)
	}
	if err := <-second; err != nil {
		t.Fatalf("reader of the freshened tree: %v, want nil", err)
	}
}

// TestRefreshEndedByCallerCtxNotShared pins that a refresh ended by its own
// caller's context is not shared: it says nothing about the server, so the
// caller queued behind it runs its own refresh.
func TestRefreshEndedByCallerCtxNotShared(t *testing.T) {
	env, a, _ := staleTreeEnv(t, false)
	ctx := context.Background()
	st, err := a.area(ctx, testAreaID, false)
	if err != nil {
		t.Fatal(err)
	}
	held, release := holdJournalReads(t, env)
	defer release()
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	first := make(chan error, 1)
	go func() { first <- st.refreshIfStale(cctx) }()
	<-held
	second := make(chan error, 1)
	go func() { second <- st.refreshIfStale(ctx) }()
	waitForRefreshWaiters(t, 2)
	before := env.fake.journalReadCount()
	cancel()
	if err := <-first; err == nil {
		t.Fatal("refresh with a cancelled context succeeded")
	}
	if err := <-second; err != nil {
		t.Fatalf("queued reader: %v, want its own successful refresh", err)
	}
	if got := env.fake.journalReadCount() - before; got != 1 {
		t.Fatalf("%d journal reads after the cancel, want the queued reader's own 1", got)
	}
}

// TestStaleTreeRefusalKeepsCause pins that refusing a stale tree keeps the
// refresh failure in the error text while the code stays unavailable.
func TestStaleTreeRefusalKeepsCause(t *testing.T) {
	env, a, _ := staleTreeEnv(t, false)
	env.fake.failJournalReadsWith(http.StatusUnauthorized)
	_, err := a.Stat(context.Background(), testAreaID, "/a.txt")
	if Code(err) != "files.storage_unavailable" {
		t.Fatalf("code of %v, want files.storage_unavailable", err)
	}
	if !strings.Contains(err.Error(), "401") {
		t.Fatalf("error %q does not carry the cause", err)
	}
}

// TestTreeAheadOfServerReloads pins that a cached tree whose seq is above
// the server's head (the area directory was restored from a backup) is
// dropped and reloaded, on a refresh and on a subscription reconnect, so
// later writes compare against the heads the server really has.
func TestTreeAheadOfServerReloads(t *testing.T) {
	env := newTestEnv(t)
	a := env.client(true)
	mustWrite(t, a, "/a.txt", []byte("1"), WriteOptions{})
	mustWrite(t, a, "/b.txt", []byte("2"), WriteOptions{})
	mustWrite(t, a, "/c.txt", []byte("3"), WriteOptions{})

	env.fake.rollback(1)
	b := env.client(true)
	mustWrite(t, b, "/a.txt", []byte("restored"), WriteOptions{BaseVersion: "*"}) // seq 2 < A's 3
	want := listPaths(t, b, "/")
	syncTree(t, a)
	if got := listPaths(t, a, "/"); !slices.Equal(got, want) {
		t.Fatalf("after the refresh A has\n%v\nwant\n%v", got, want)
	}
	res := mustWrite(t, a, "/a.txt", []byte("next"), WriteOptions{BaseVersion: "*"})
	if res.ConflictPath != "" {
		t.Fatalf("write after the reload became the conflict copy %q", res.ConflictPath)
	}
	syncTree(t, b)
	if got := string(readAll(t, b, "/a.txt")); got != "next" {
		t.Fatalf("a.txt = %q, want next", got)
	}

	// Again, noticed by the subscription when its stream reconnects.
	mustWrite(t, a, "/d.txt", []byte("4"), WriteOptions{})
	mustWrite(t, a, "/e.txt", []byte("5"), WriteOptions{})
	head := env.fake.headSeq()
	env.fake.rollback(head - 2)
	mustWrite(t, b, "/f.txt", []byte("6"), WriteOptions{}) // head-1 < A's head
	syncTree(t, b)
	want = listPaths(t, b, "/")
	env.fake.srv.CloseClientConnections()
	waitUntil(t, "the subscription to reload", func() bool {
		return slices.Equal(listPaths(t, a, "/"), want)
	})
}
