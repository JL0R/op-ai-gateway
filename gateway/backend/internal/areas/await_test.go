// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

// awaitClient is a writable client of the test area whose wait for a new
// area's grant has the given budget and first pause.
func (e *testEnv) awaitClient(budget, pause time.Duration) *Client {
	e.t.Helper()
	acc := e.access(true)
	c := New(Options{
		Resolve: func(_ context.Context, areaID string) (Access, error) {
			if areaID != testAreaID {
				return Access{}, ErrNotFound
			}
			return acc, nil
		},
		HTTP:        func(Target) *http.Client { return e.fake.srv.Client() },
		Now:         e.clock.Now,
		AwaitBudget: budget,
		AwaitPause:  pause,
	})
	e.t.Cleanup(c.Close)
	return c
}

func TestAwaitAreaDefaults(t *testing.T) {
	c := New(Options{Resolve: func(context.Context, string) (Access, error) { return Access{}, ErrNotFound }})
	defer c.Close()
	if c.o.AwaitBudget != 5*time.Second || c.o.AwaitPause != 50*time.Millisecond {
		t.Fatalf("budget %v, pause %v; want 5s and 50ms", c.o.AwaitBudget, c.o.AwaitPause)
	}
}

// A storage server that has not fetched a new area's grant yet answers 401;
// the wait retries until it serves the area, and leaves the tree loaded.
func TestAwaitAreaWaitsForTheGrant(t *testing.T) {
	e := newTestEnv(t)
	e.fake.withholdGrant(3)
	c := e.awaitClient(5*time.Second, time.Millisecond)
	if err := c.AwaitArea(context.Background(), testAreaID); err != nil {
		t.Fatalf("AwaitArea = %v, want nil once the grant arrived", err)
	}
	if n := e.fake.deniedCount(); n != 3 {
		t.Fatalf("%d requests were refused, want all 3", n)
	}
	if _, err := c.Mkdir(context.Background(), testAreaID, "/docs", "ann"); err != nil {
		t.Fatalf("Mkdir after the wait = %v", err)
	}
}

func TestAwaitAreaGivesUpAfterTheBudget(t *testing.T) {
	e := newTestEnv(t)
	e.fake.withholdGrant(-1)
	c := e.awaitClient(150*time.Millisecond, 10*time.Millisecond)
	start := time.Now()
	err := c.AwaitArea(context.Background(), testAreaID)
	elapsed := time.Since(start)
	if Code(err) != "files.storage_unavailable" {
		t.Fatalf("AwaitArea = %v, want files.storage_unavailable", err)
	}
	if elapsed < 150*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("gave up after %v, want about the 150ms budget", elapsed)
	}
	if n := e.fake.deniedCount(); n < 3 {
		t.Fatalf("%d attempts, want the wait to retry", n)
	}
}

// Only the grant's 401 is waited for: a server that fails otherwise is
// answered at once, as before.
func TestAwaitAreaReturnsOtherFailuresAtOnce(t *testing.T) {
	e := newTestEnv(t)
	e.fake.failJournalReads(true)
	c := e.awaitClient(10*time.Second, 10*time.Millisecond)
	start := time.Now()
	err := c.AwaitArea(context.Background(), testAreaID)
	if Code(err) != "files.storage_unavailable" {
		t.Fatalf("AwaitArea = %v, want files.storage_unavailable", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("a 503 was retried for %v", elapsed)
	}
}

func TestAwaitAreaEndsWithTheContext(t *testing.T) {
	e := newTestEnv(t)
	e.fake.withholdGrant(-1)
	c := e.awaitClient(10*time.Second, 10*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := c.AwaitArea(ctx, testAreaID)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AwaitArea = %v, want the context's error", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("the wait outlived its context by %v", elapsed)
	}
}

func TestAwaitAreaOfAnUnknownAreaIsNotFound(t *testing.T) {
	e := newTestEnv(t)
	c := e.awaitClient(time.Second, time.Millisecond)
	if err := c.AwaitArea(context.Background(), "far_ffffffffffffffffffffffffffffffff"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("AwaitArea = %v, want files.not_found", err)
	}
}

// The subscription, refused like the wait while the grant was missing, is
// woken when the wait succeeds instead of sitting out its backoff (1 s and
// more): another writer's change reaches the tree long before that.
func TestAwaitAreaWakesTheSubscription(t *testing.T) {
	e := newTestEnv(t)
	e.fake.withholdGrant(-1)
	c := e.awaitClient(10*time.Second, time.Millisecond)
	done := make(chan error, 1)
	go func() { done <- c.AwaitArea(context.Background(), testAreaID) }()
	// The subscription starts with the wait's first resolve and is refused
	// within the first few attempts; then the grant arrives.
	waitUntil(t, "the refused attempts", func() bool { return e.fake.deniedCount() >= 6 })
	e.fake.withholdGrant(0)
	if err := <-done; err != nil {
		t.Fatalf("AwaitArea = %v", err)
	}
	seq, _ := c.Seq(testAreaID)
	other := e.client(true)
	if _, err := other.Mkdir(context.Background(), testAreaID, "/docs", "bob"); err != nil {
		t.Fatalf("other writer: %v", err)
	}
	pollWithin(t, 600*time.Millisecond, "the other writer's change in the tree", func() bool {
		got, ok := c.Seq(testAreaID)
		return ok && got > seq
	})
}

// pollWithin polls cond every millisecond and fails the test when it is still
// false after d.
func pollWithin(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", d, what)
		}
		time.Sleep(time.Millisecond)
	}
}
