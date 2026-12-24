// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"context"
	"errors"
	"op-ai-server-agent/internal/areaclient"
	"sync"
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
// from its last renew has run out; then the lease is lost. A lease not held
// again is not released.
func TestLeaseKeeperLostWhenRenewsFailPastTheTTL(t *testing.T) {
	l := &scriptedLeaser{}
	k := NewLeaseKeeper("h", 200*time.Millisecond, 20*time.Millisecond)
	lost := make(chan struct{})
	k.OnLost = func() { close(lost) }
	if err := k.Start(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	l.set(func(l *scriptedLeaser) {
		l.renewErr, l.acquireErr, l.leaseErr = areaclient.ErrUnavailable, areaclient.ErrUnavailable, areaclient.ErrUnavailable
	})
	start := time.Now()
	select {
	case <-lost:
	case <-time.After(5 * time.Second):
		t.Fatal("not lost")
	}
	if d := time.Since(start); d < 200*time.Millisecond {
		t.Fatalf("lost after %v, before the TTL", d)
	}
	if k.Held() {
		t.Fatal("still held after the loss")
	}
	if err := k.Release(context.Background()); err != nil || l.get().released {
		t.Fatalf("a lost lease was released (%v)", err)
	}
}

// Stop and Release cancel a renew that hangs on a black-holed storage
// server instead of waiting out its timeout.
func TestLeaseKeeperStopDoesNotWaitForAHangingRenew(t *testing.T) {
	for _, release := range []bool{false, true} {
		l := &scriptedLeaser{hangRenew: make(chan struct{}, 1)}
		k := NewLeaseKeeper("h", time.Hour, 10*time.Millisecond)
		if err := k.Start(context.Background(), l); err != nil {
			t.Fatal(err)
		}
		select {
		case <-l.hangRenew:
		case <-time.After(5 * time.Second):
			t.Fatal("no renew")
		}
		start := time.Now()
		if release {
			_ = k.Release(context.Background())
		} else {
			k.Stop()
		}
		if d := time.Since(start); d > 300*time.Millisecond {
			t.Fatalf("release=%v: stopping took %v behind a hanging renew", release, d)
		}
	}
}

// A partition longer than the TTL loses the lease; the copy keeps its
// changes but pushes none. The lease merely ran out (its epoch unchanged),
// so once the storage server is back the keeper takes it again under a new
// epoch, and the copy pulls and pushes what it kept.
func TestLeaseKeeperRegainsTheLeaseAfterAPartition(t *testing.T) {
	st := newStoreWith(t, true)
	k := NewLeaseKeeper("srv_wl/ags_1", time.Second, 50*time.Millisecond)
	c, dir := openCopy(t, st, func(s *Spec) { s.Epoch = k.Epoch })
	k.OnLost = c.LeaseLost
	regained := make(chan struct{}, 4)
	k.OnRegained = func(ctx context.Context, epoch uint64) error {
		err := c.LeaseRegained(ctx, func() bool { return k.HeldAt(epoch) })
		if err == nil {
			regained <- struct{}{}
		}
		return err
	}
	if err := k.Start(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(k.Stop)
	first := k.Epoch()
	writeLocal(t, dir, "/a.txt", "one")
	mustPush(t, c)

	st.down.Store(true)
	waitFor(t, 10*time.Second, "the lease lost in the partition", func() bool { return !k.Held() })
	if s := c.State(); s.Error != CodeLeaseLost {
		t.Fatalf("state in the partition %+v", s)
	}
	writeLocal(t, dir, "/a.txt", "offline")
	if _, err := c.Push(context.Background()); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("push while lost: %v", err)
	}

	st.down.Store(false)
	select {
	case <-regained:
	case <-time.After(10 * time.Second):
		t.Fatalf("the lease was not taken again (state %+v)", c.State())
	}
	if !k.Held() || k.Epoch() <= first {
		t.Fatalf("held %v at epoch %d, want a new epoch above %d", k.Held(), k.Epoch(), first)
	}
	if s := c.State(); s.Error != "" {
		t.Fatalf("state after the regain %+v", s)
	}
	mustPush(t, c)
	if got, _ := st.read(t, "/a.txt"); got != "offline" {
		t.Fatalf("after the regain the area has %q", got)
	}
	select {
	case <-k.Lost():
		t.Fatal("a regained lease is lost for good")
	default:
	}
	if err := k.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	if l, err := st.side.Lease(context.Background()); err != nil || l.Holder != "" {
		t.Fatalf("lease after release %+v, %v", l, err)
	}
}

// Another holder that took the lease during the partition keeps it: the
// keeper gives up for good and the copy stays lost.
func TestLeaseKeeperStaysLostToAnotherHolder(t *testing.T) {
	st := newStoreWith(t, true)
	c, dir, k := leasedCopy(t, st, "srv_wl/ags_1", 50*time.Millisecond)
	st.down.Store(true)
	waitFor(t, 10*time.Second, "the lease lost in the partition", func() bool { return !k.Held() })
	waitFor(t, 10*time.Second, "the other holder's lease", func() bool {
		_, err := st.side.Acquire(context.Background(), "srv_other/ags_9", 30*time.Second)
		return err == nil
	})
	st.down.Store(false)
	select {
	case <-k.Lost():
	case <-time.After(10 * time.Second):
		t.Fatal("the keeper did not give up")
	}
	if k.Held() {
		t.Fatal("the keeper holds the other holder's lease")
	}
	writeLocal(t, dir, "/a.txt", "late")
	if _, err := c.Push(context.Background()); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("push after giving up: %v", err)
	}
	if l, err := st.side.Lease(context.Background()); err != nil || l.Holder != "srv_other/ags_9" {
		t.Fatalf("lease %+v, %v", l, err)
	}
}

// A lease broken during the partition (an admin, the gateway) ends the run
// (spec §6.6): the keeper does not take it back once the storage server is
// reachable again, although nobody holds it.
func TestLeaseKeeperStaysLostAfterABreak(t *testing.T) {
	st := newStoreWith(t, true)
	c, dir, k := leasedCopy(t, st, "srv_wl/ags_1", 50*time.Millisecond)
	st.down.Store(true)
	waitFor(t, 10*time.Second, "the lease lost in the partition", func() bool { return !k.Held() })
	broken, err := st.admin.Break(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	st.down.Store(false)
	select {
	case <-k.Lost():
	case <-time.After(10 * time.Second):
		t.Fatal("the keeper did not give up after the break")
	}
	if k.Held() {
		t.Fatal("the keeper took the broken lease back")
	}
	if l, err := st.side.Lease(context.Background()); err != nil || l.Holder != "" || l.Epoch != broken {
		t.Fatalf("lease after the break %+v (%v), want unheld at epoch %d", l, err, broken)
	}
	writeLocal(t, dir, "/a.txt", "late")
	if _, err := c.Push(context.Background()); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("push after the break: %v", err)
	}
}

// A loss that comes while the copy pulls for a regain stays reported: the
// copy clears its loss only while the lease is still held at the regained
// epoch, checked again after the clear.
func TestLeaseRegainedKeepsALossThatCameMeanwhile(t *testing.T) {
	st := newStoreWith(t, false)
	for _, tc := range []struct {
		name string
		held []bool // the answers of held, in order
	}{
		{"lost before the clear", []bool{false}},
		{"lost between the check and the clear", []bool{true, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, dir := openCopy(t, st, nil)
			c.LeaseLost()
			n := 0
			held := func() bool {
				v := tc.held[min(n, len(tc.held)-1)]
				n++
				return v
			}
			if err := c.LeaseRegained(context.Background(), held); !errors.Is(err, ErrLeaseLost) {
				t.Fatalf("LeaseRegained = %v, want ErrLeaseLost", err)
			}
			if s := c.State(); s.Error != CodeLeaseLost {
				t.Fatalf("state %+v, want lease_lost", s)
			}
			writeLocal(t, dir, "/b.txt", "x")
			if _, err := c.Push(context.Background()); !errors.Is(err, ErrLeaseLost) {
				t.Fatalf("push: %v", err)
			}
		})
	}
	c, dir := openCopy(t, st, nil)
	c.LeaseLost()
	if err := c.LeaseRegained(context.Background(), func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	writeLocal(t, dir, "/c.txt", "y")
	mustPush(t, c)
}

type scriptedLeaser struct {
	mu         sync.Mutex
	renewErr   error
	acquireErr error // for every acquire after the first
	leaseErr   error
	leaseEpoch uint64 // the epoch Lease reports
	acquires   int
	released   bool
	// hangRenew, when set, makes every renew signal it and block until its
	// context ends.
	hangRenew chan struct{}
}

func (s *scriptedLeaser) set(fn func(*scriptedLeaser)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

func (s *scriptedLeaser) get() scriptedLeaser {
	s.mu.Lock()
	defer s.mu.Unlock()
	return scriptedLeaser{released: s.released, acquires: s.acquires}
}

func (s *scriptedLeaser) Acquire(context.Context, string, time.Duration) (areaclient.Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acquires++
	if s.acquires > 1 && s.acquireErr != nil {
		return areaclient.Lease{}, s.acquireErr
	}
	return areaclient.Lease{Epoch: uint64(6 + s.acquires)}, nil
}

func (s *scriptedLeaser) Renew(ctx context.Context, _ uint64) (time.Time, error) {
	s.mu.Lock()
	hang, err := s.hangRenew, s.renewErr
	s.mu.Unlock()
	if hang != nil {
		select {
		case hang <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return time.Time{}, ctx.Err()
	}
	return time.Time{}, err
}

func (s *scriptedLeaser) Release(context.Context, uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.released = true
	return nil
}

func (s *scriptedLeaser) Lease(context.Context) (areaclient.Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return areaclient.Lease{Epoch: s.leaseEpoch}, s.leaseErr
}
