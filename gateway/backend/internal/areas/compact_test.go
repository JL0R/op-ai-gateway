// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"op-ai-gateway/internal/areacrypt"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRetainedSeqs(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 15, 0, 0, time.UTC)
	var recs []RecordTime
	for ts := now.Add(-40 * 24 * time.Hour); !ts.After(now); ts = ts.Add(10 * time.Minute) {
		recs = append(recs, RecordTime{Seq: uint64(len(recs) + 1), Time: ts})
	}
	head := recs[len(recs)-1].Seq
	got := RetainedSeqs(recs, head, now, DefaultRetention)

	// The expectation, worked out per record from its successor: a record
	// in the hourly (daily) band is kept when the next record lies in
	// another hour (day) or in a newer band. The hourly band holds whole
	// UTC hours: the hour of now − 7 d (10:00 to 11:00, cut at 10:15) is
	// hourly entirely, so its 10:00 and 10:10 records are hourly too. The
	// daily band holds whole UTC days: the day of now − 30 d is daily
	// entirely, from its midnight. Of the older records only the last, the
	// base state that was current when the daily band starts, is kept.
	hourlyFrom := now.Add(-7 * 24 * time.Hour).Truncate(time.Hour)
	dailyFrom := now.Add(-30 * 24 * time.Hour).Truncate(24 * time.Hour)
	band := func(ts time.Time) int {
		switch age := now.Sub(ts); {
		case age <= 24*time.Hour:
			return 0
		case !ts.Truncate(time.Hour).Before(hourlyFrom):
			return 1
		case !ts.Truncate(24 * time.Hour).Before(dailyFrom):
			return 2
		}
		return 3
	}
	var want []uint64
	perHour, perDay := map[time.Time]int{}, map[time.Time]int{}
	for i, rec := range recs {
		b := band(rec.Time)
		last := i == len(recs)-1
		switch b {
		case 0:
			want = append(want, rec.Seq)
		case 1:
			if last || band(recs[i+1].Time) != 1 || !recs[i+1].Time.Truncate(time.Hour).Equal(rec.Time.Truncate(time.Hour)) {
				want = append(want, rec.Seq)
				perHour[rec.Time.Truncate(time.Hour)]++
			}
		case 2:
			if last || band(recs[i+1].Time) != 2 || !recs[i+1].Time.Truncate(24*time.Hour).Equal(rec.Time.Truncate(24*time.Hour)) {
				want = append(want, rec.Seq)
				perDay[rec.Time.Truncate(24*time.Hour)]++
			}
		case 3:
			if last || band(recs[i+1].Time) != 3 {
				want = append(want, rec.Seq)
			}
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("RetainedSeqs kept %d seqs, want %d\n got %v\nwant %v", len(got), len(want), got, want)
	}
	// Sanity of the expectation itself: one per hour for days 2-7, one per
	// whole UTC day from the day of now − 30 d, every record of the last
	// 24 h, and exactly one older state: the last record before that day.
	if len(perHour) < 6*24 || len(perHour) > 6*24+1 || len(perDay) != 24 {
		t.Fatalf("hours %d, days %d", len(perHour), len(perDay))
	}
	for _, n := range perHour {
		if n != 1 {
			t.Fatal("two seqs kept in one hour")
		}
	}
	for _, n := range perDay {
		if n != 1 {
			t.Fatal("two seqs kept in one day")
		}
	}
	var older []uint64
	for _, s := range got {
		if recs[s-1].Time.Before(dailyFrom) {
			older = append(older, s)
		}
	}
	if len(older) != 1 || recs[older[0]].Time.Before(dailyFrom) {
		t.Fatalf("older than the daily band kept %v, want exactly the base state (the record before %s)", older, dailyFrom)
	}
	if got[len(got)-1] != head {
		t.Fatal("head not retained")
	}

	// A journal idle for 40 days keeps only its head.
	later := now.Add(40 * 24 * time.Hour)
	if got := RetainedSeqs(recs, head, later, DefaultRetention); !slices.Equal(got, []uint64{head}) {
		t.Fatalf("idle journal kept %v, want only the head %d", got, head)
	}
	// An empty journal keeps its head 0.
	if got := RetainedSeqs(nil, 0, now, DefaultRetention); !slices.Equal(got, []uint64{0}) {
		t.Fatalf("empty journal = %v", got)
	}
}

// TestRetainedSeqsIsMonotone: a seq that retention once let go never comes
// back at a later now, so compaction can drop it for good. Records are
// spread randomly within hours (several per hour, distinct times), which
// is where a band edge inside an hour would bring a seq back. The journal
// grows with now (only records up to now exist, the newest is the head),
// and now runs past every band edge, the day edge at now − 30 d included,
// while records lie on both sides of it. At every now the base state (the
// last record before the daily band's first day) is retained.
func TestRetainedSeqsIsMonotone(t *testing.T) {
	rng := rand.New(rand.NewPCG(10, 20))
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	var recs []RecordTime
	for ts := base; ts.Before(base.Add(40 * 24 * time.Hour)); ts = ts.Add(time.Duration(1+rng.IntN(45)) * time.Minute) {
		recs = append(recs, RecordTime{Seq: uint64(len(recs) + 1), Time: ts})
	}
	last := recs[len(recs)-1].Time
	gone := map[uint64]time.Time{} // seq -> the now that first left it out
	crossedDayEdge := false
	for now := base; now.Before(last.Add(35 * 24 * time.Hour)); now = now.Add(time.Duration(1+rng.IntN(25)) * time.Minute) {
		n := sort.Search(len(recs), func(i int) bool { return recs[i].Time.After(now) })
		visible := recs[:n]
		head := visible[len(visible)-1].Seq
		dailyFrom := now.Add(-DefaultRetention.Daily).Truncate(24 * time.Hour)
		var baseState uint64
		for _, r := range visible {
			if r.Time.Before(dailyFrom) {
				baseState = r.Seq
			}
		}
		if baseState != 0 && baseState != head {
			crossedDayEdge = true
		}
		in := map[uint64]bool{}
		for _, s := range RetainedSeqs(visible, head, now, DefaultRetention) {
			in[s] = true
			if at, ok := gone[s]; ok {
				t.Fatalf("seq %d (at %s) left R at %s and is back at %s", s, recs[s-1].Time.Format(time.RFC3339), at.Format(time.RFC3339), now.Format(time.RFC3339))
			}
		}
		if baseState != 0 && !in[baseState] {
			t.Fatalf("base state %d not retained at %s", baseState, now.Format(time.RFC3339))
		}
		for _, r := range visible {
			if _, ok := gone[r.Seq]; !ok && !in[r.Seq] {
				gone[r.Seq] = now
			}
		}
	}
	if len(gone) < len(recs)/2 || !crossedDayEdge {
		t.Fatalf("only %d of %d seqs ever left R (day edge crossed: %v): not a useful run", len(gone), len(recs), crossedDayEdge)
	}
}

// toWire turns a fake record into the client's record type.
func toWire(t *testing.T, rec fRecord) wireRecord {
	t.Helper()
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	var w wireRecord
	if err := json.Unmarshal(b, &w); err != nil {
		t.Fatal(err)
	}
	return w
}

// treeAt replays the fake's journal from its checkpoint (none: from the
// start) to seq r and describes every node.
func treeAt(t *testing.T, keys *areacrypt.Keys, recs []fRecord, ckptSeq uint64, ckpt []byte, r uint64) map[string]string {
	t.Helper()
	tr := newTree()
	if ckpt != nil {
		var err error
		if tr, err = openCheckpoint(keys, ckptSeq, ckpt); err != nil {
			t.Fatal(err)
		}
	}
	if r < tr.seq {
		t.Fatalf("seq %d is before the checkpoint %d", r, tr.seq)
	}
	for _, rec := range recs {
		if rec.Seq <= tr.seq {
			continue
		}
		if rec.Seq > r {
			break
		}
		w := toWire(t, rec)
		if err := tr.apply(keys, &w); err != nil {
			t.Fatalf("replay to %d at seq %d: %v", r, rec.Seq, err)
		}
	}
	if tr.seq != r {
		t.Fatalf("replay reached %d, want %d", tr.seq, r)
	}
	return describeTree(tr)
}

// describeTree describes every node of tr, chunks included.
func describeTree(tr *tree) map[string]string {
	out := map[string]string{}
	for p, e := range tr.nodes {
		n := e.node
		out[p] = fmt.Sprintf("%s %s %s %d %s %v", n.Type, n.FileID, n.VersionID, n.Size, n.MTime.Format(time.RFC3339Nano), n.Chunks)
	}
	return out
}

// replaySnapshots replays recs from a checkpoint (none: from the start) in
// one pass and describes the tree at each seq of seqs (ascending), with the
// chunks those trees reference. A seq before the checkpoint cannot be
// rebuilt and is returned in lost.
func replaySnapshots(t *testing.T, keys *areacrypt.Keys, ckptSeq uint64, ckpt []byte, recs []fRecord, seqs []uint64) (trees map[uint64]map[string]string, chunks map[string]bool, lost []uint64) {
	t.Helper()
	tr := newTree()
	if ckpt != nil {
		var err error
		if tr, err = openCheckpoint(keys, ckptSeq, ckpt); err != nil {
			t.Fatal(err)
		}
	}
	trees, chunks = map[uint64]map[string]string{}, map[string]bool{}
	i := 0
	for _, r := range seqs {
		if r < tr.seq {
			lost = append(lost, r)
			continue
		}
		for tr.seq < r {
			for i < len(recs) && recs[i].Seq <= tr.seq {
				i++
			}
			if i == len(recs) || recs[i].Seq != tr.seq+1 {
				t.Fatalf("journal has no record %d (checkpoint %d)", tr.seq+1, ckptSeq)
			}
			w := toWire(t, recs[i])
			if err := tr.apply(keys, &w); err != nil {
				t.Fatalf("replay at seq %d: %v", recs[i].Seq, err)
			}
		}
		trees[r] = describeTree(tr)
		for _, e := range tr.nodes {
			for _, id := range e.node.Chunks {
				chunks[id] = true
			}
		}
	}
	return trees, chunks, lost
}

func recordTimes(recs []fRecord) []RecordTime {
	out := make([]RecordTime, len(recs))
	for i, r := range recs {
		out[i] = RecordTime{Seq: r.Seq, Time: r.Time}
	}
	return out
}

func entryCount(recs []fRecord, after uint64) int {
	n := 0
	for _, r := range recs {
		if r.Seq > after {
			n += len(r.Entries)
		}
	}
	return n
}

func TestCompactKeepsEveryRetainedState(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	now := env.clock.Now()
	env.clock.Advance(-40 * 24 * time.Hour)
	env.fake.setClock(env.clock.Now)
	c := env.client(true)

	current := map[string][]byte{}
	write := func(path, content string) WriteResult {
		res := mustWrite(t, c, path, []byte(content), WriteOptions{BaseVersion: "*", Writer: "w"})
		current[path] = []byte(content)
		return res
	}
	// One step every 6 h for 40 days: two versions of a.txt 10 min apart,
	// every third step a b file, every seventh a delete, one move.
	var droppedOld, droppedHourly, keptHourly WriteResult
	for i := range 160 {
		first := write("/docs/a.txt", fmt.Sprintf("a %d first", i))
		env.clock.Advance(10 * time.Minute)
		second := write("/docs/a.txt", fmt.Sprintf("a %d second", i))
		switch i {
		case 0:
			droppedOld = first
		case 148: // three days old: the hourly band
			droppedHourly, keptHourly = first, second
		}
		if i%3 == 0 {
			write(fmt.Sprintf("/docs/b%d.txt", i%4), fmt.Sprintf("b %d", i))
		}
		if i%7 == 3 {
			p := fmt.Sprintf("/docs/b%d.txt", (i/7)%4)
			if n, err := c.Stat(ctx, testAreaID, p); err == nil {
				if err := c.Delete(ctx, testAreaID, p, n.VersionID, "w"); err != nil {
					t.Fatal(err)
				}
				delete(current, p)
			}
		}
		if i == 100 {
			if _, err := c.Stat(ctx, testAreaID, "/docs/b0.txt"); err == nil {
				if _, err := c.Move(ctx, testAreaID, "/docs/b0.txt", "/docs/moved.txt", "w"); err != nil {
					t.Fatal(err)
				}
				current["/docs/moved.txt"] = current["/docs/b0.txt"]
				delete(current, "/docs/b0.txt")
			}
		}
		env.clock.Advance(6*time.Hour - 10*time.Minute)
	}
	env.clock.Advance(now.Sub(env.clock.Now()))

	recs, _, _, _ := env.fake.state()
	head := recs[len(recs)-1].Seq
	retained := RetainedSeqs(recordTimes(recs), head, now, DefaultRetention)
	if len(retained) == 0 {
		t.Fatal("RetainedSeqs kept nothing")
	}
	r0 := retained[0]
	if r0 <= 1 || len(retained) >= len(recs) {
		t.Fatalf("history retains %d of %d records from %d: not a useful script", len(retained), len(recs), r0)
	}
	before := map[uint64]map[string]string{}
	keepChunks := map[string]bool{}
	for _, r := range retained {
		before[r] = treeAt(t, env.keys, recs, 0, nil, r)
	}
	full := newTree()
	for _, rec := range recs {
		w := toWire(t, rec)
		if err := full.apply(env.keys, &w); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(retained, rec.Seq) {
			for _, e := range full.nodes {
				for _, id := range e.node.Chunks {
					keepChunks[id] = true
				}
			}
		}
	}

	res, err := c.Compact(ctx, testAreaID, now, DefaultRetention)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	after, ckptSeq, ckpt, chunks := env.fake.state()
	if res.CheckpointSeq != r0 || ckptSeq != r0 || len(after) == 0 || after[0].Seq != r0+1 {
		t.Fatalf("checkpoint %d (result %d), first record %d; want checkpoint and truncation at %d", ckptSeq, res.CheckpointSeq, after[0].Seq, r0)
	}
	if want := entryCount(recs, r0) - entryCount(after, r0); res.DroppedEntries != want || want == 0 {
		t.Fatalf("dropped %d entries, journal lost %d", res.DroppedEntries, want)
	}
	for _, r := range retained {
		if got := treeAt(t, env.keys, after, ckptSeq, ckpt, r); !maps.Equal(got, before[r]) {
			t.Fatalf("tree at retained seq %d changed:\n got %v\nwant %v", r, got, before[r])
		}
	}
	for id := range keepChunks {
		if !chunks[id] {
			t.Fatalf("a chunk of a retained state was deleted")
		}
	}
	for name, w := range map[string]WriteResult{"older than 30 days": droppedOld, "hourly band": droppedHourly} {
		if chunks[w.Node.Chunks[0]] {
			t.Fatalf("the chunk of a dropped version (%s) is still stored", name)
		}
	}
	if !chunks[keptHourly.Node.Chunks[0]] {
		t.Fatal("the chunk of a retained hourly version was deleted")
	}
	if res.DeletedChunks == 0 {
		t.Fatal("nothing was garbage-collected")
	}

	// A fresh client reads the current files back intact.
	fresh := env.client(true)
	nodes, err := fresh.List(ctx, testAreaID, "/docs", 0)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, n := range nodes {
		paths = append(paths, n.Path)
	}
	if want := slices.Sorted(maps.Keys(current)); !slices.Equal(paths, want) {
		t.Fatalf("files after compaction %v, want %v", paths, want)
	}
	for p, content := range current {
		if got := readAll(t, fresh, p); !bytes.Equal(got, content) {
			t.Fatalf("%s reads %q, want %q", p, got, content)
		}
	}
}

// TestCompactKeepsTheStateCurrentAtTheWindowStart: a file written 40 days
// ago and overwritten 30 minutes ago keeps both versions. The old version
// has no record inside the bands, but it is the state that was current
// when the daily band starts (and until half an hour ago), so retention
// keeps it and the GC must not delete its chunk.
func TestCompactKeepsTheStateCurrentAtTheWindowStart(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	now := env.clock.Now()
	env.clock.Advance(-40 * 24 * time.Hour)
	env.fake.setClock(env.clock.Now)
	c := env.client(true)

	old := mustWrite(t, c, "/notes.txt", []byte("written forty days ago"), WriteOptions{})
	env.clock.Advance(now.Sub(env.clock.Now()) - 30*time.Minute)
	cur := mustWrite(t, c, "/notes.txt", []byte("overwritten half an hour ago"), WriteOptions{BaseVersion: "*", Writer: "w"})
	env.clock.Advance(30 * time.Minute)

	before, _, _, _ := env.fake.state()
	if len(before) != 2 {
		t.Fatalf("%d records, want 2", len(before))
	}
	oldTree := treeAt(t, env.keys, before, 0, nil, before[0].Seq)
	res, err := c.Compact(ctx, testAreaID, now, DefaultRetention)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	after, ckptSeq, ckpt, chunks := env.fake.state()
	if !chunks[old.Node.Chunks[0]] {
		t.Fatal("the chunk of the version current until 30 minutes ago was deleted")
	}
	if !chunks[cur.Node.Chunks[0]] {
		t.Fatal("the chunk of the head version was deleted")
	}
	if res.DeletedChunks != 0 || res.DroppedEntries != 0 {
		t.Fatalf("compaction result %+v, want nothing dropped or deleted", res)
	}
	if got := treeAt(t, env.keys, after, ckptSeq, ckpt, before[0].Seq); !maps.Equal(got, oldTree) {
		t.Fatalf("tree at the old version = %v, want %v", got, oldTree)
	}
}

// setChunkListHook sets the fake's chunk-list hook under its lock.
func (f *fakeStore) setChunkListHook(fn func()) {
	f.mu.Lock()
	f.onChunkList = fn
	f.mu.Unlock()
}

// TestCompactGCRaceKeepsRefreshedChunk pins Review Focus 3 on the GC side:
// a chunk no entry references, but which a writer's missing check found
// (and so refreshed) 10 min before the job started, survives a GC that
// runs long. The cutoff is measured on the storage server's clock, so the
// grace grows with the job's elapsed time.
func TestCompactGCRaceKeepsRefreshedChunk(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	jobStart := env.clock.Now()
	env.clock.Advance(-40 * 24 * time.Hour)
	env.fake.setClock(env.clock.Now)
	c := env.client(true)

	gone := mustWrite(t, c, "/gone.txt", []byte("content nobody needs"), WriteOptions{})
	dedup := mustWrite(t, c, "/dedup.txt", []byte("content a writer is about to reuse"), WriteOptions{})
	env.clock.Advance(time.Hour)
	for _, w := range []WriteResult{gone, dedup} {
		if err := c.Delete(ctx, testAreaID, w.Node.Path, w.Node.VersionID, "w"); err != nil {
			t.Fatal(err)
		}
	}

	// 10 min before the job: a writer's missing check finds the chunk.
	env.clock.Advance(jobStart.Add(-10 * time.Minute).Sub(env.clock.Now()))
	tp := newTransport(env.access(true), env.fake.srv.Client())
	if missing, err := tp.missing(ctx, dedup.Node.Chunks); err != nil || len(missing) != 0 {
		t.Fatalf("missing check = %v, %v", missing, err)
	}
	env.clock.Advance(10 * time.Minute)

	// The job runs long: two hours pass before it deletes anything.
	env.fake.setChunkListHook(func() { env.clock.Advance(2 * time.Hour) })
	res, err := c.Compact(ctx, testAreaID, jobStart, DefaultRetention)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	_, _, _, chunks := env.fake.state()
	if !chunks[dedup.Node.Chunks[0]] {
		t.Fatal("the chunk refreshed 10 min before the job was deleted")
	}
	if chunks[gone.Node.Chunks[0]] {
		t.Fatal("the stale unreferenced chunk was kept")
	}
	if res.DeletedChunks != 1 || res.KeptRecent != 1 {
		t.Fatalf("result %+v, want 1 deleted and 1 kept recent", res)
	}
	env.fake.mu.Lock()
	grace := env.fake.chunkDeletes[0].GraceSeconds
	env.fake.mu.Unlock()
	if grace != 3600+2*3600 {
		t.Fatalf("grace_seconds = %d, want 1 h plus the 2 h the job ran", grace)
	}
}

func TestCompactFailureDeletesNothing(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	now := env.clock.Now()
	env.clock.Advance(-40 * 24 * time.Hour)
	env.fake.setClock(env.clock.Now)
	c := env.client(true)
	old := mustWrite(t, c, "/f.txt", []byte("old"), WriteOptions{})
	env.clock.Advance(time.Hour)
	mustWrite(t, c, "/f.txt", []byte("new"), WriteOptions{BaseVersion: "*"})
	env.clock.Advance(now.Sub(env.clock.Now()))

	env.fake.mu.Lock()
	env.fake.failCompact = true
	env.fake.mu.Unlock()
	if _, err := c.Compact(ctx, testAreaID, now, DefaultRetention); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Compact against a failing compact = %v, want ErrUnavailable", err)
	}
	env.fake.mu.Lock()
	deletes, compacts := len(env.fake.chunkDeletes), len(env.fake.compactReqs)
	env.fake.mu.Unlock()
	_, _, _, chunks := env.fake.state()
	if deletes != 0 || !chunks[old.Node.Chunks[0]] || compacts != 1 {
		t.Fatalf("after a failed compact: %d chunk deletes, %d compact requests, old chunk kept %v", deletes, compacts, chunks[old.Node.Chunks[0]])
	}
}

// TestCompactRepeatedlyKeepsEveryRetainedState compacts an area daily for
// 45 simulated days, with runs of hourly compactions on two days, and after
// every pass checks the full-history oracle: every state RetainedSeqs names
// over the history as appended (truncation and drops undone) still replays
// to the same tree from what the storage server keeps, and its chunks are
// still stored. The retained checkpoint state takes part in R, so a later
// compaction never truncates it away while retention still needs it.
func TestCompactRepeatedlyKeepsEveryRetainedState(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.fake.setClock(env.clock.Now)
	c := env.client(true)

	setClock := func(ts time.Time) { env.clock.Advance(ts.Sub(env.clock.Now())) }
	// One slot writes three records in one hour at distinct times (+0,
	// +20 min, +40 min), so an hour edge can fall between them.
	writes := 0
	write := func(slot time.Time) {
		writes++
		setClock(slot)
		mustWrite(t, c, "/a.txt", []byte(fmt.Sprintf("a %d", writes)), WriteOptions{BaseVersion: "*", Writer: "w"})
		setClock(slot.Add(20 * time.Minute))
		mustWrite(t, c, fmt.Sprintf("/b%d.txt", writes%3), []byte(fmt.Sprintf("b %d", writes)), WriteOptions{BaseVersion: "*", Writer: "w"})
		setClock(slot.Add(40 * time.Minute))
		if writes%2 == 0 {
			p := fmt.Sprintf("/b%d.txt", (writes/2)%3)
			if n, err := c.Stat(ctx, testAreaID, p); err == nil {
				if err := c.Delete(ctx, testAreaID, p, n.VersionID, "w"); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	passes, truncations := 0, 0
	compact := func(pass string) {
		t.Helper()
		before, _, _, _ := env.fake.state()
		if _, err := c.Compact(ctx, testAreaID, env.clock.Now(), DefaultRetention); err != nil {
			t.Fatalf("%s: Compact: %v", pass, err)
		}
		passes++
		hist := env.fake.fullHistory()
		recs, ckptSeq, ckpt, stored := env.fake.state()
		if len(recs) < len(before) && len(recs) > 0 && recs[0].Seq > before[0].Seq {
			truncations++
		}
		retained := RetainedSeqs(recordTimes(hist), hist[len(hist)-1].Seq, env.clock.Now(), DefaultRetention)
		want, wantChunks, _ := replaySnapshots(t, env.keys, 0, nil, hist, retained)
		got, _, lost := replaySnapshots(t, env.keys, ckptSeq, ckpt, recs, retained)
		if len(lost) > 0 {
			t.Fatalf("%s: retained states %v are below the only checkpoint %d: unrebuildable", pass, lost, ckptSeq)
		}
		for _, r := range retained {
			if !maps.Equal(got[r], want[r]) {
				t.Fatalf("%s: tree at retained seq %d changed:\n got %v\nwant %v", pass, r, got[r], want[r])
			}
		}
		for id := range wantChunks {
			if !stored[id] {
				t.Fatalf("%s: a chunk of a retained state was deleted", pass)
			}
		}
	}
	// A slot every 3 h. The daily pass runs 10 min past the day's first
	// slot time, so 7 days back its edge falls between that slot's first
	// and second record. On days 12 and 38 a pass also runs every hour.
	start := env.clock.Now()
	for day := range 45 {
		dayStart := start.Add(time.Duration(day) * 24 * time.Hour)
		for k := range 8 {
			slot := dayStart.Add(time.Duration(k) * 3 * time.Hour)
			write(slot)
			if day == 12 || day == 38 {
				for h := range 3 {
					setClock(slot.Add(50*time.Minute + time.Duration(h)*time.Hour))
					compact(fmt.Sprintf("day %d, slot %d, hourly pass %d", day, k, h))
				}
			}
		}
		setClock(dayStart.Add(24*time.Hour + 10*time.Minute))
		compact(fmt.Sprintf("day %d", day))
	}
	if passes < 90 || truncations < 10 {
		t.Fatalf("%d passes, %d of them truncated: not a useful script", passes, truncations)
	}

	// The daily band really reaches back to the UTC day of now − 30 d, the
	// oldest retained state is the base state (the last record before that
	// day), and the journal starts at it.
	hist := env.fake.fullHistory()
	now := env.clock.Now()
	retained := RetainedSeqs(recordTimes(hist), hist[len(hist)-1].Seq, now, DefaultRetention)
	dayFrom := now.Add(-30 * 24 * time.Hour).Truncate(24 * time.Hour)
	if oldest, next := hist[retained[0]-1].Time, hist[retained[0]].Time; !oldest.Before(dayFrom) || next.Before(dayFrom) {
		t.Fatalf("the oldest retained state is at %s (next record %s), want the last record before %s", oldest, next, dayFrom)
	}
	if second := hist[retained[1]-1].Time; second.Before(dayFrom) || !second.Before(dayFrom.Add(24*time.Hour)) {
		t.Fatalf("the daily band's first state is at %s, want within the day from %s", second, dayFrom)
	}
	if _, ckptSeq, _, _ := env.fake.state(); ckptSeq != retained[0] {
		t.Fatalf("checkpoint at %d, want the oldest retained state %d", ckptSeq, retained[0])
	}
}

// TestCompactEmptyAreaIgnoresWritesBetweenPasses: an area that is empty
// when the job reads it has nothing to compact, even when a writer appends
// while the job runs; nothing the writer wrote is dropped.
func TestCompactEmptyAreaIgnoresWritesBetweenPasses(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	w := env.client(true)
	if _, err := w.List(ctx, testAreaID, "/", 1); err != nil {
		t.Fatal(err)
	}
	var fired atomic.Bool
	var writeErr error
	env.fake.setAfterRead(func() {
		if !fired.CompareAndSwap(false, true) {
			return
		}
		// The job's first journal page is taken (head 0); the writer
		// appends twice before the job reads on.
		for i, base := range []string{"", "*"} {
			if _, err := w.Write(ctx, testAreaID, "/new.txt", strings.NewReader(fmt.Sprintf("v%d", i+1)), WriteOptions{BaseVersion: base}); err != nil {
				writeErr = err
			}
		}
	})
	res, err := env.client(true).Compact(ctx, testAreaID, env.clock.Now(), DefaultRetention)
	if !fired.Load() || writeErr != nil {
		t.Fatalf("hook fired %v, writes %v", fired.Load(), writeErr)
	}
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	env.fake.mu.Lock()
	reqs := slices.Clone(env.fake.compactReqs)
	env.fake.mu.Unlock()
	for _, r := range reqs {
		if len(r.Drop) > 0 {
			t.Fatalf("compact request %+v drops entries written during the job", r)
		}
	}
	recs, _, _, _ := env.fake.state()
	if res.DroppedEntries != 0 || entryCount(recs, 0) != entryCount(env.fake.fullHistory(), 0) {
		t.Fatalf("result %+v; journal holds %d of %d entries", res, entryCount(recs, 0), entryCount(env.fake.fullHistory(), 0))
	}
	if got := readAll(t, env.client(true), "/new.txt"); string(got) != "v2" {
		t.Fatalf("new.txt = %q", got)
	}
}

// TestCompactKeepsARetainedCheckpoint: a checkpoint whose state is still
// retained stays the base: no new checkpoint, no truncation, but the
// entries after it that retention does not name are dropped.
func TestCompactKeepsARetainedCheckpoint(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	now := env.clock.Now()
	env.clock.Advance(-3 * 24 * time.Hour)
	env.fake.setClock(env.clock.Now)
	c := env.client(true)
	mustWrite(t, c, "/x.txt", []byte("x one"), WriteOptions{})
	seq, sealed, err := c.checkpoint(ctx, testAreaID)
	if err != nil {
		t.Fatal(err)
	}
	env.fake.compact(seq, sealed) // the state of 3 days ago, truncated through
	// Two more versions in a later hour: the first is not retained.
	env.clock.Advance(2 * time.Hour)
	dropped := mustWrite(t, c, "/x.txt", []byte("x two"), WriteOptions{BaseVersion: "*"})
	env.clock.Advance(10 * time.Minute)
	mustWrite(t, c, "/x.txt", []byte("x three"), WriteOptions{BaseVersion: "*"})
	env.clock.Advance(now.Sub(env.clock.Now()))

	res, err := c.Compact(ctx, testAreaID, now, DefaultRetention)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	env.fake.mu.Lock()
	puts, reqs := env.fake.ckptPuts, slices.Clone(env.fake.compactReqs)
	env.fake.mu.Unlock()
	if puts != 0 || len(reqs) != 1 || reqs[0].TruncateThroughSeq != 0 || len(reqs[0].Drop) != 1 || reqs[0].Drop[0].VersionID != dropped.Node.VersionID {
		t.Fatalf("checkpoint puts %d, compact requests %+v; want none and one dropping only x two", puts, reqs)
	}
	if res.CheckpointSeq != seq || res.DroppedEntries != 1 {
		t.Fatalf("result %+v", res)
	}
	recs, ckptSeq, ckpt, _ := env.fake.state()
	if got := treeAt(t, env.keys, recs, ckptSeq, ckpt, seq); len(got) != 1 {
		t.Fatalf("the checkpoint state is %v", got)
	}
	if got := readAll(t, env.client(true), "/x.txt"); string(got) != "x three" {
		t.Fatalf("x.txt = %q", got)
	}
}

// TestCompactRefusesRetainedStateBelowCheckpoint: a retained state below
// the latest checkpoint (one another writer took without truncating)
// cannot be kept, since the server serves only its newest checkpoint; the
// compaction refuses and changes nothing.
func TestCompactRefusesRetainedStateBelowCheckpoint(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	now := env.clock.Now()
	env.clock.Advance(-20 * time.Hour)
	env.fake.setClock(env.clock.Now)
	c := env.client(true)
	mustWrite(t, c, "/x.txt", []byte("x one"), WriteOptions{})
	env.clock.Advance(time.Hour)
	mustWrite(t, c, "/x.txt", []byte("x two"), WriteOptions{BaseVersion: "*"})
	seq, sealed, err := c.checkpoint(ctx, testAreaID)
	if err != nil {
		t.Fatal(err)
	}
	env.fake.putCheckpoint(seq, sealed)
	env.clock.Advance(now.Sub(env.clock.Now()))

	if _, err := c.Compact(ctx, testAreaID, now, DefaultRetention); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Compact = %v, want ErrUnavailable", err)
	}
	assertUntouched(t, env)
}

// TestCompactRefusesCheckpointWithoutTime: a checkpoint that does not say
// when its record was written cannot take part in retention; the
// compaction refuses rather than guess, and changes nothing.
func TestCompactRefusesCheckpointWithoutTime(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	c := env.client(true)
	mustWrite(t, c, "/x.txt", []byte("x"), WriteOptions{})
	st, err := c.area(ctx, testAreaID, false)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := st.load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tr.time = time.Time{}
	sealed, err := sealCheckpoint(env.keys, tr)
	if err != nil {
		t.Fatal(err)
	}
	env.fake.compact(tr.seq, sealed)
	mustWrite(t, c, "/y.txt", []byte("y"), WriteOptions{})

	if _, err := c.Compact(ctx, testAreaID, env.clock.Now(), DefaultRetention); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Compact = %v, want ErrUnavailable", err)
	}
	assertUntouched(t, env)
	// Reading still works: the time matters to compaction only.
	if got := readAll(t, env.client(true), "/x.txt"); string(got) != "x" {
		t.Fatalf("x.txt = %q", got)
	}
}

func assertUntouched(t *testing.T, env *testEnv) {
	t.Helper()
	env.fake.mu.Lock()
	defer env.fake.mu.Unlock()
	if env.fake.ckptPuts != 0 || len(env.fake.compactReqs) != 0 || len(env.fake.chunkDeletes) != 0 {
		t.Fatalf("a refused compaction wrote: %d checkpoint puts, %d compact requests, %d chunk deletes",
			env.fake.ckptPuts, len(env.fake.compactReqs), len(env.fake.chunkDeletes))
	}
}

func TestPurge(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	c := env.client(true)
	mustWrite(t, c, "/f.txt", []byte("f"), WriteOptions{})
	if err := c.Purge(ctx, env.access(true)); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	// Purged already: the server answers 410 area.purged, which is done.
	if err := c.Purge(ctx, env.access(true)); err != nil {
		t.Fatalf("second Purge: %v", err)
	}
	ro := env.access(false)
	ro.Target.Secret = "wrong"
	if err := c.Purge(ctx, ro); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Purge with an unknown key = %v, want ErrUnavailable", err)
	}
}
