// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areastore

import (
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"
)

// markedStore is a store on a fake clock whose holder appends a record and
// marks the new head, re-acquiring the lease (at most an hour) for every
// mark so the clock may jump days between them.
type markedStore struct {
	t   *testing.T
	s   *Store
	c   *clock
	ver int
}

func newMarkedStore(t *testing.T) *markedStore {
	t.Helper()
	s, _, c := newStore(t)
	return &markedStore{t: t, s: s, c: c}
}

func (ms *markedStore) epoch() uint64 {
	ms.t.Helper()
	ep, _, err := ms.s.Acquire("holder", time.Hour)
	if err != nil {
		ms.t.Fatal(err)
	}
	return ep
}

// appendOne appends one record after advancing the clock by after and
// returns the new head.
func (ms *markedStore) appendOne(after time.Duration) uint64 {
	ms.t.Helper()
	ms.c.add(after)
	base := ""
	if ms.ver > 0 {
		base = "v" + strconv.Itoa(ms.ver)
	}
	ms.ver++
	return mustAppend(ms.t, ms.s, put("f", base, "v"+strconv.Itoa(ms.ver))).Seq
}

// mark puts a mark of kind and state at seq; it must succeed.
func (ms *markedStore) mark(seq uint64, kind, state string) {
	ms.t.Helper()
	if err := ms.s.PutSnapshot(Snapshot{Seq: seq, Kind: kind, State: state}, ms.epoch()); err != nil {
		ms.t.Fatalf("mark %d %s/%s: %v", seq, kind, state, err)
	}
}

// next appends one record after advancing the clock and marks it.
func (ms *markedStore) next(after time.Duration, kind, state string) uint64 {
	ms.t.Helper()
	seq := ms.appendOne(after)
	ms.mark(seq, kind, state)
	return seq
}

func (ms *markedStore) marks() []Snapshot {
	ms.t.Helper()
	marks, _, err := ms.s.Snapshots()
	if err != nil {
		ms.t.Fatal(err)
	}
	return marks
}

func seqsOf(marks []Snapshot) []uint64 {
	out := make([]uint64, 0, len(marks))
	for _, m := range marks {
		out = append(out, m.Seq)
	}
	return out
}

// TestMarkLimitThinsDenseRun: at the limit a new auto mark thins the dense
// run of recent marks rather than dropping the oldest: the day-spaced marks
// stay, and of equal gaps the older mark goes.
func TestMarkLimitThinsDenseRun(t *testing.T) {
	defer func(n int) { snapshotLimit = n }(snapshotLimit)
	snapshotLimit = 8
	ms := newMarkedStore(t)
	for range 3 {
		ms.next(24*time.Hour, SnapshotAuto, SnapshotClean)
	}
	for range 5 {
		ms.next(time.Minute, SnapshotAuto, SnapshotPaused)
	}
	newest := ms.next(time.Minute, SnapshotAuto, SnapshotPaused)
	got := seqsOf(ms.marks())
	if want := []uint64{1, 2, 3, 5, 6, 7, 8, newest}; !slices.Equal(got, want) {
		t.Fatalf("marks after a put at the limit = %v, want %v (the day-spaced 1-3 stay, the oldest of the dense run goes)", got, want)
	}
}

// TestRestoredMarkMakesRoomAtLimit: an admin restore at the limit is marked;
// an auto mark makes room for it by the thinning rule.
func TestRestoredMarkMakesRoomAtLimit(t *testing.T) {
	defer func(n int) { snapshotLimit = n }(snapshotLimit)
	snapshotLimit = 3
	ms := newMarkedStore(t)
	for range 3 {
		ms.next(time.Minute, SnapshotAuto, SnapshotClean)
	}
	head := ms.appendOne(time.Minute)
	if err := ms.s.PutSnapshot(Snapshot{Seq: head, Kind: SnapshotNamed, State: SnapshotRestored}, ms.epoch()); err != nil {
		t.Fatalf("restored mark at the limit: %v", err)
	}
	got := ms.marks()
	if !slices.Equal(seqsOf(got), []uint64{2, 3, head}) || got[2].Kind != SnapshotNamed || got[2].State != SnapshotRestored {
		t.Fatalf("marks after the restored put = %+v, want the auto mark at 1 gone and a named restored one at %d", got, head)
	}
	// A named mark makes room the same way.
	head = ms.appendOne(time.Minute)
	if err := ms.s.PutSnapshot(Snapshot{Seq: head, Kind: SnapshotNamed, State: SnapshotClean}, ms.epoch()); err != nil {
		t.Fatalf("named mark at the limit: %v", err)
	}
	if got := seqsOf(ms.marks()); !slices.Equal(got, []uint64{3, 4, head}) {
		t.Fatalf("marks after the named put = %v", got)
	}
}

// TestSupersededRestoredMarkIsDemoted: a no-op restore takes over the stop's
// auto mark; the next restore demotes it to an auto mark that keeps its
// state, generation and time, instead of deleting it. Only the newest
// restore stays named.
func TestSupersededRestoredMarkIsDemoted(t *testing.T) {
	ms := newMarkedStore(t)
	for range 4 {
		ms.appendOne(time.Minute)
	}
	five := ms.next(time.Minute, SnapshotAuto, SnapshotClean)
	if err := ms.s.PutSnapshot(Snapshot{Seq: five, Kind: SnapshotNamed, State: SnapshotRestored, LabelSealed: "sealed"}, ms.epoch()); err != nil {
		t.Fatal(err)
	}
	before := ms.marks()
	if len(before) != 1 || before[0].Kind != SnapshotNamed || before[0].State != SnapshotRestored {
		t.Fatalf("no-op restore over the auto mark: %+v", before)
	}
	ms.appendOne(time.Minute)
	seven := ms.appendOne(time.Minute)
	if err := ms.s.PutSnapshot(Snapshot{Seq: seven, Kind: SnapshotNamed, State: SnapshotRestored}, ms.epoch()); err != nil {
		t.Fatal(err)
	}
	got := ms.marks()
	if len(got) != 2 || got[0].Seq != five || got[1].Seq != seven {
		t.Fatalf("marks after the second restore = %+v, want 5 and 7", got)
	}
	old, newest := got[0], got[1]
	if old.Kind != SnapshotAuto || old.State != SnapshotRestored || old.Gen != before[0].Gen ||
		!old.Time.Equal(before[0].Time) || old.LabelSealed != "" {
		t.Fatalf("superseded restore %+v, want an auto restored mark with gen %d and time %v, no label", old, before[0].Gen, before[0].Time)
	}
	if newest.Kind != SnapshotNamed || newest.State != SnapshotRestored || newest.Gen <= old.Gen {
		t.Fatalf("newest restore %+v, want named restored with a generation above %d", newest, old.Gen)
	}
	// A holder's tick at the demoted mark does not lower it.
	ms.mark(five, SnapshotAuto, SnapshotTorn)
	if got := ms.marks(); got[0].State != SnapshotRestored || got[0].Gen != old.Gen {
		t.Fatalf("demoted mark after a tick %+v", got[0])
	}
}

// TestAutoRePutKeepsCleanState: the next start's tick at an unchanged head
// keeps the stop's clean state and only refreshes the time; a better state
// still replaces a worse one.
func TestAutoRePutKeepsCleanState(t *testing.T) {
	for _, tc := range []struct{ first, second, want string }{
		{SnapshotClean, SnapshotTorn, SnapshotClean},
		{SnapshotClean, SnapshotPaused, SnapshotClean},
		{SnapshotPaused, SnapshotTorn, SnapshotPaused},
		{SnapshotTorn, SnapshotPaused, SnapshotPaused},
		{SnapshotPaused, SnapshotClean, SnapshotClean},
	} {
		t.Run(tc.first+"-"+tc.second, func(t *testing.T) {
			ms := newMarkedStore(t)
			seq := ms.next(time.Minute, SnapshotAuto, tc.first)
			before := ms.marks()[0]
			ms.c.add(time.Minute)
			ms.mark(seq, SnapshotAuto, tc.second)
			got := ms.marks()
			if len(got) != 1 || got[0].Kind != SnapshotAuto || got[0].State != tc.want || !got[0].Time.Equal(ms.c.now()) || got[0].Gen <= before.Gen {
				t.Fatalf("after %s then %s: %+v, want state %s at the new time with a new generation", tc.first, tc.second, got, tc.want)
			}
		})
	}
}

// TestThinMarksSparesHeadNamedAndNewestRestore: the head mark, named marks
// and the newest restore are never thinned; a demoted (older) restore is;
// with nothing left to thin the limit refuses.
func TestThinMarksSparesHeadNamedAndNewestRestore(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	marks := []Snapshot{
		{Seq: 1, Kind: SnapshotNamed, State: SnapshotClean, Time: at(0)},
		{Seq: 2, Kind: SnapshotAuto, State: SnapshotRestored, Time: at(1), Gen: 9}, // the newest restore
		{Seq: 3, Kind: SnapshotAuto, State: SnapshotRestored, Time: at(2), Gen: 4}, // a demoted one
		{Seq: 4, Kind: SnapshotAuto, State: SnapshotTorn, Time: at(60)},
		{Seq: 5, Kind: SnapshotAuto, State: SnapshotClean, Time: at(500)}, // the head mark
	}
	got, ok := thinMarks(slices.Clone(marks))
	if !ok || !slices.Equal(seqsOf(got), []uint64{1, 2, 4, 5}) {
		t.Fatalf("thinned to %v, %v; want the demoted restore at 3 gone", seqsOf(got), ok)
	}
	got, ok = thinMarks(slices.Clone([]Snapshot{marks[0], marks[1], marks[4]}))
	if ok {
		t.Fatalf("thinned %v; only named, the newest restore and the head were left", seqsOf(got))
	}
	// A candidate at the low end uses its one neighbour's gap.
	got, ok = thinMarks([]Snapshot{
		{Seq: 1, Kind: SnapshotAuto, State: SnapshotClean, Time: at(0)},
		{Seq: 2, Kind: SnapshotAuto, State: SnapshotClean, Time: at(1)},
		{Seq: 3, Kind: SnapshotAuto, State: SnapshotClean, Time: at(100)},
		{Seq: 4, Kind: SnapshotAuto, State: SnapshotClean, Time: at(101)},
	})
	if !ok || !slices.Equal(seqsOf(got), []uint64{2, 3, 4}) {
		t.Fatalf("thinned to %v, %v; want the end mark 1 (gap 1 min) gone", seqsOf(got), ok)
	}
}

// TestMarkLimitWithNothingToThin: at the limit with only the head mark and
// named marks a new mark is refused.
func TestMarkLimitWithNothingToThin(t *testing.T) {
	defer func(n int) { snapshotLimit = n }(snapshotLimit)
	snapshotLimit = 2
	ms := newMarkedStore(t)
	ms.next(time.Minute, SnapshotNamed, SnapshotClean)
	ms.next(time.Minute, SnapshotAuto, SnapshotClean)
	head := ms.appendOne(time.Minute)
	if err := ms.s.PutSnapshot(Snapshot{Seq: head, Kind: SnapshotAuto, State: SnapshotClean}, ms.epoch()); !errors.Is(err, ErrSnapshotLimit) {
		t.Fatalf("mark with only the named and the head mark: %v, want ErrSnapshotLimit", err)
	}
}
