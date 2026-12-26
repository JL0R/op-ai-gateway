// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"context"
	"errors"
	"net/http"
	"op-ai-server-agent/internal/areaclient"
	"testing"
	"time"
)

// A NoRegain keeper (a workload volume's) gives the lease up for good on
// its first loss: Lost closes right after OnLost, and the keeper never
// tries to acquire it again although the storage server comes back.
func TestLeaseKeeperNoRegainEndsAtTheFirstLoss(t *testing.T) {
	// The storage server still reports the keeper's epoch: a regaining
	// keeper would take the lease again.
	l := &scriptedLeaser{leaseEpoch: 7}
	k := NewLeaseKeeper("h", 200*time.Millisecond, 20*time.Millisecond)
	k.NoRegain = true
	lost := make(chan struct{})
	k.OnLost = func() { close(lost) }
	if err := k.Start(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(k.Stop)
	l.set(func(l *scriptedLeaser) { l.renewErr = areaclient.ErrUnavailable })
	select {
	case <-k.Lost():
	case <-time.After(5 * time.Second):
		t.Fatal("Lost was not closed")
	}
	select {
	case <-lost:
	default:
		t.Fatal("Lost closed before OnLost ran")
	}
	l.set(func(l *scriptedLeaser) { l.renewErr = nil })
	time.Sleep(100 * time.Millisecond)
	if k.Held() || l.get().acquires != 1 {
		t.Fatalf("held %v after %d acquires, want lost after the first", k.Held(), l.get().acquires)
	}
}

// Mark puts a mark at the head the last push left, under the lease epoch;
// an empty area gets none, and a copy whose lease another run took over is
// refused.
func TestMarkAtThePushedHead(t *testing.T) {
	st := newStoreWith(t, true)
	c, dir, k := leasedCopy(t, st, "srv_wl/ctr_1", time.Hour)
	if seq, err := c.Mark(context.Background(), areaclient.SnapshotAuto, areaclient.SnapshotPaused); err != nil || seq != 0 {
		t.Fatalf("empty area mark = %d, %v; want none", seq, err)
	}
	writeLocal(t, dir, "/a.txt", "one")
	mustPush(t, c)
	writeLocal(t, dir, "/b.txt", "two")
	mustPush(t, c)
	seq, err := c.Mark(context.Background(), areaclient.SnapshotAuto, areaclient.SnapshotPaused)
	if err != nil {
		t.Fatal(err)
	}
	if head := st.tree(t).Seq; seq != head || seq == 0 {
		t.Fatalf("marked %d, head %d", seq, head)
	}
	marks, _, err := st.admin.Snapshots(context.Background())
	if err != nil || len(marks) != 1 || marks[0].Seq != seq || marks[0].Kind != areaclient.SnapshotAuto || marks[0].State != areaclient.SnapshotPaused {
		t.Fatalf("marks %+v, %v", marks, err)
	}
	if _, err := st.other.Acquire(context.Background(), "srv_other/ctr_1", time.Minute); err == nil {
		t.Fatal("another holder took a live lease")
	}
	k.Stop()
	if _, err := st.other.Acquire(context.Background(), "srv_wl/ctr_1", time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Mark(context.Background(), areaclient.SnapshotAuto, areaclient.SnapshotClean); !errors.Is(err, areaclient.ErrFenced) {
		t.Fatalf("mark under a taken-over lease: %v", err)
	}
}

// A mark the store refuses for its limit is reported as that, not as an
// unreachable server: the copy is not paused and its error is
// sync.snapshot_limit.
func TestMarkAtTheLimitIsNotAnOutage(t *testing.T) {
	st := newStoreWith(t, true)
	c, dir, _ := leasedCopy(t, st, "srv_wl/ctr_1", time.Hour)
	writeLocal(t, dir, "/a.txt", "one")
	mustPush(t, c)
	code := "area.snapshot_limit"
	st.markRefusal.Store(&code)
	if _, err := c.Mark(context.Background(), areaclient.SnapshotNamed, areaclient.SnapshotClean); !errors.Is(err, areaclient.ErrSnapshotLimit) {
		t.Fatalf("mark at the limit = %v, want ErrSnapshotLimit", err)
	}
	if s := c.State(); s.Paused || s.Error != CodeSnapshotLimit {
		t.Fatalf("state after a refused mark = paused %v, error %q; want not paused, %s", s.Paused, s.Error, CodeSnapshotLimit)
	}
}

// A mark put the store answers 410 area.journal_truncated (the seq went
// below a checkpoint between the head read and the put) is a lost race, not
// an unreachable server: the copy is not paused and its error is
// sync.stale.
func TestTruncatedMarkIsStale(t *testing.T) {
	st := newStoreWith(t, true)
	c, dir, _ := leasedCopy(t, st, "srv_wl/ctr_1", time.Hour)
	writeLocal(t, dir, "/a.txt", "one")
	mustPush(t, c)
	code := "area.journal_truncated"
	st.markRefusalStatus.Store(http.StatusGone)
	st.markRefusal.Store(&code)
	if _, err := c.Mark(context.Background(), areaclient.SnapshotAuto, areaclient.SnapshotClean); !errors.Is(err, areaclient.ErrTruncated) {
		t.Fatalf("truncated mark = %v, want ErrTruncated", err)
	}
	if s := c.State(); s.Paused || s.Error != CodeStale {
		t.Fatalf("state after a truncated mark = paused %v, error %q; want not paused, %s", s.Paused, s.Error, CodeStale)
	}
}

// NoDefaultIgnores syncs what the default list keeps local (a volume's
// dist/ or .cache/ is data like any other).
func TestNoDefaultIgnoresPushesEverything(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, func(s *Spec) { s.NoDefaultIgnores = true })
	writeLocal(t, dir, "/dist/app.js", "x")
	writeLocal(t, dir, "/node_modules/m/index.js", "y")
	mustPush(t, c)
	for _, p := range []string{"/dist/app.js", "/node_modules/m/index.js"} {
		if _, ok := st.read(t, p); !ok {
			t.Errorf("%s was not pushed", p)
		}
	}
}
