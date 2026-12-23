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
	"op-ai-gateway/internal/areacrypt"
	"slices"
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
	// another hour (day) or in a newer band.
	band := func(ts time.Time) int {
		switch age := now.Sub(ts); {
		case age <= 24*time.Hour:
			return 0
		case age <= 7*24*time.Hour:
			return 1
		case age <= 30*24*time.Hour:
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
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("RetainedSeqs kept %d seqs, want %d\n got %v\nwant %v", len(got), len(want), got, want)
	}
	// Sanity of the expectation itself: one per hour for days 2-7, one per
	// day for days 8-30, every record of the last 24 h, nothing older.
	if len(perHour) < 6*24 || len(perHour) > 6*24+1 || len(perDay) < 23 || len(perDay) > 24 {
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
	for _, s := range got {
		if now.Sub(recs[s-1].Time) > 30*24*time.Hour {
			t.Fatalf("seq %d older than 30 days kept", s)
		}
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
	out := map[string]string{}
	for p, e := range tr.nodes {
		n := e.node
		out[p] = fmt.Sprintf("%s %s %s %d %s %v", n.Type, n.FileID, n.VersionID, n.Size, n.MTime.Format(time.RFC3339Nano), n.Chunks)
	}
	return out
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
	deletes, lists := len(env.fake.chunkDeletes), len(env.fake.compactReqs)
	env.fake.mu.Unlock()
	_, _, _, chunks := env.fake.state()
	if deletes != 0 || !chunks[old.Node.Chunks[0]] || lists != 1 {
		t.Fatalf("after a failed compact: %d chunk deletes, %d compact requests, old chunk kept %v", deletes, lists, chunks[old.Node.Chunks[0]])
	}
}

// TestCompactBelowNewerCheckpoint covers R3: when the oldest retained seq is
// not past the latest checkpoint, no checkpoint is written, nothing is
// truncated, and the chunks of the journal before the checkpoint stay.
func TestCompactBelowNewerCheckpoint(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	now := env.clock.Now()
	env.clock.Advance(-20 * time.Hour)
	env.fake.setClock(env.clock.Now)
	c := env.client(true)
	v1 := mustWrite(t, c, "/x.txt", []byte("x one"), WriteOptions{})
	env.clock.Advance(time.Hour)
	mustWrite(t, c, "/x.txt", []byte("x two"), WriteOptions{BaseVersion: "*"})
	mustWrite(t, c, "/y.txt", []byte("y"), WriteOptions{})
	seq, sealed, err := c.checkpoint(ctx, testAreaID)
	if err != nil {
		t.Fatal(err)
	}
	env.fake.putCheckpoint(seq, sealed)
	env.clock.Advance(time.Hour)
	mustWrite(t, c, "/x.txt", []byte("x three"), WriteOptions{BaseVersion: "*"})
	env.clock.Advance(now.Sub(env.clock.Now()))

	res, err := c.Compact(ctx, testAreaID, now, DefaultRetention)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	env.fake.mu.Lock()
	puts, reqs := env.fake.ckptPuts, slices.Clone(env.fake.compactReqs)
	env.fake.mu.Unlock()
	if puts != 0 || len(reqs) != 1 || reqs[0].TruncateThroughSeq != 0 || len(reqs[0].Drop) != 0 {
		t.Fatalf("checkpoint puts %d, compact requests %+v; want none and one without truncation", puts, reqs)
	}
	if res.CheckpointSeq != seq || res.DroppedEntries != 0 {
		t.Fatalf("result %+v", res)
	}
	_, _, _, chunks := env.fake.state()
	if !chunks[v1.Node.Chunks[0]] {
		t.Fatal("a chunk of a retained entry before the checkpoint was deleted")
	}
	fresh := env.client(true)
	if got := readAll(t, fresh, "/x.txt"); string(got) != "x three" {
		t.Fatalf("x.txt = %q", got)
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
