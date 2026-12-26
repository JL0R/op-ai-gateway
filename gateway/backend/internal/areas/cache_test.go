// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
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
	env := newTestEnv(t)
	a, b := env.client(false), env.client(true)
	ctx := context.Background()
	mustWrite(t, b, "/a.txt", []byte("a"), WriteOptions{})
	env.fake.mute(true)
	streams := env.fake.streamCount()
	if _, err := a.Stat(ctx, testAreaID, "/a.txt"); err != nil {
		t.Fatal(err)
	}
	// A's subscription is connected to a stream that stays silent.
	waitUntil(t, "a's subscription", func() bool { return env.fake.streamCount() > streams })
	mustWrite(t, b, "/b.txt", []byte("b"), WriteOptions{})
	env.clock.Advance(46 * time.Second)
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

// staleTreeEnv is a client whose cached tree of /a.txt is stale: the stream
// is muted and the clock is past staleAfter.
func staleTreeEnv(t *testing.T) (*testEnv, *Client) {
	t.Helper()
	env := newTestEnv(t)
	a, b := env.client(false), env.client(true)
	ctx := context.Background()
	mustWrite(t, b, "/a.txt", []byte("a"), WriteOptions{})
	env.fake.mute(true)
	streams := env.fake.streamCount()
	if _, err := a.Stat(ctx, testAreaID, "/a.txt"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "a's subscription", func() bool { return env.fake.streamCount() > streams })
	env.clock.Advance(46 * time.Second)
	return env, a
}

// TestStaleTreeRefreshSingleFlight pins that a burst of reads of one stale
// tree refreshes it once: the readers behind the first wait for it and find
// the tree current.
func TestStaleTreeRefreshSingleFlight(t *testing.T) {
	env, a := staleTreeEnv(t)
	env.fake.setAfterRead(func() { time.Sleep(150 * time.Millisecond) })
	before := env.fake.journalReadCount()
	const n = 8
	errs := make(chan error, n)
	for range n {
		go func() {
			_, err := a.Stat(context.Background(), testAreaID, "/a.txt")
			errs <- err
		}()
	}
	for range n {
		if err := <-errs; err != nil {
			t.Errorf("stat: %v", err)
		}
	}
	if got := env.fake.journalReadCount() - before; got != 1 {
		t.Fatalf("%d journal reads for %d concurrent reads, want 1", got, n)
	}
}

// TestStaleTreeRefusalKeepsCause pins that refusing a stale tree keeps the
// refresh failure in the error text while the code stays unavailable.
func TestStaleTreeRefusalKeepsCause(t *testing.T) {
	env, a := staleTreeEnv(t)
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
