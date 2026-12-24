// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"context"
	"errors"
	"op-ai-server-agent/internal/areaclient"
	"testing"
	"time"
)

// leasedCopy opens a copy of an exclusive area fenced by a keeper of holder
// and starts the keeper through the copy.
func leasedCopy(t *testing.T, st *fakeStore, holder string, every time.Duration) (*Copy, string, *LeaseKeeper) {
	t.Helper()
	k := NewLeaseKeeper(holder, 2*time.Second, every)
	c, dir := openCopy(t, st, func(s *Spec) { s.Epoch = k.Epoch })
	k.OnLost = c.LeaseLost
	if err := k.Start(context.Background(), c); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(k.Stop)
	return c, dir, k
}

// The keeper's epoch fences the copy's appends: they go through while it
// holds the lease. A second run of the same holder (a restarted agent) takes
// the lease over with a new epoch; the first keeper's next renew is fenced,
// so it is lost, the first copy pushes no more and reports lease_lost, and
// a late append under its epoch is refused by the storage server.
func TestLeaseKeeperFencesAndLosesToATakeover(t *testing.T) {
	st := newStoreWith(t, true)
	c1, dir1, k1 := leasedCopy(t, st, "srv_wl/ags_1", 20*time.Millisecond)
	if k1.Epoch() == 0 {
		t.Fatal("no epoch after Start")
	}
	writeLocal(t, dir1, "/a.txt", "one")
	mustPush(t, c1)
	if got, _ := st.read(t, "/a.txt"); got != "one" {
		t.Fatalf("pushed %q", got)
	}

	c2, dir2, k2 := leasedCopy(t, st, "srv_wl/ags_1", time.Hour)
	if k2.Epoch() <= k1.Epoch() {
		t.Fatalf("takeover epoch %d, want above %d", k2.Epoch(), k1.Epoch())
	}
	select {
	case <-k1.Lost():
	case <-time.After(5 * time.Second):
		t.Fatal("the first keeper did not lose its lease")
	}
	writeLocal(t, dir1, "/a.txt", "late")
	if _, err := c1.Push(context.Background()); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("push after the loss: %v", err)
	}
	if s := c1.State(); s.Error != CodeLeaseLost || s.PendingLocal != 1 {
		t.Fatalf("state %+v, want lease_lost with one pending change", s)
	}
	// A pull goes on and does not clear the loss.
	mustPull(t, c1)
	if s := c1.State(); s.Error != CodeLeaseLost {
		t.Fatalf("state after a pull %+v", s)
	}
	// The storage server refuses the old epoch whatever the copy does.
	late, err := st.other.PutEntry("/late", areaclient.Node{Type: areaclient.TypeDir, MTime: time.Now().UTC()}, "", gwWriter)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.other.Append(context.Background(), []areaclient.Entry{late}, k1.Epoch()); !errors.Is(err, areaclient.ErrFenced) {
		t.Fatalf("append under the old epoch: %v", err)
	}
	mustPull(t, c2)
	writeLocal(t, dir2, "/a.txt", "two")
	mustPush(t, c2)
	if got, _ := st.read(t, "/a.txt"); got != "two" {
		t.Fatalf("after the takeover %q", got)
	}
	if err := k2.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	if l, err := st.other.Lease(context.Background()); err != nil || l.Holder != "" {
		t.Fatalf("lease after release %+v, %v", l, err)
	}
}

// Another holder's live lease refuses the start: the run must not go on.
func TestLeaseKeeperStartRefusedWhileLeased(t *testing.T) {
	st := newStoreWith(t, true)
	if _, err := st.other.Acquire(context.Background(), "srv_other/ags_9", 30*time.Second); err != nil {
		t.Fatal(err)
	}
	k := NewLeaseKeeper("srv_wl/ags_1", 0, 0)
	c, _ := openCopy(t, st, func(s *Spec) { s.Epoch = k.Epoch })
	err := k.Start(context.Background(), c)
	var le *areaclient.LeasedError
	if !errors.As(err, &le) || le.Holder != "srv_other/ags_9" {
		t.Fatalf("Start = %v, want leased by the other holder", err)
	}
	k.Stop()
	if err := k.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A keeper that cannot reach the storage server keeps trying until the TTL
// from its last renew has run out; then the lease is lost.
func TestLeaseKeeperLostWhenRenewsFailPastTheTTL(t *testing.T) {
	l := &scriptedLeaser{renewErr: areaclient.ErrUnavailable}
	k := NewLeaseKeeper("h", 200*time.Millisecond, 20*time.Millisecond)
	lost := make(chan struct{})
	k.OnLost = func() { close(lost) }
	if err := k.Start(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	select {
	case <-lost:
	case <-time.After(5 * time.Second):
		t.Fatal("not lost")
	}
	if d := time.Since(start); d < 200*time.Millisecond {
		t.Fatalf("lost after %v, before the TTL", d)
	}
	if err := k.Release(context.Background()); err != nil || l.released {
		t.Fatalf("a lost lease was released (%v)", err)
	}
}

type scriptedLeaser struct {
	renewErr error
	released bool
}

func (s *scriptedLeaser) Acquire(context.Context, string, time.Duration) (areaclient.Lease, error) {
	return areaclient.Lease{Epoch: 7}, nil
}

func (s *scriptedLeaser) Renew(context.Context, uint64) (time.Time, error) {
	return time.Time{}, s.renewErr
}

func (s *scriptedLeaser) Release(context.Context, uint64) error {
	s.released = true
	return nil
}
