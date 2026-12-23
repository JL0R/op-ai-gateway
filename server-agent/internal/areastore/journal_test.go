// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areastore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testArea = "far_0123456789abcdef0123456789abcdef"

// clock is a settable test clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)} }

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func openStore(t *testing.T, dir string, c *clock) *Store {
	t.Helper()
	s, err := Open(dir, testArea, c.now)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func newStore(t *testing.T) (*Store, string, *clock) {
	t.Helper()
	dir := t.TempDir()
	c := newClock()
	return openStore(t, dir, c), dir, c
}

// fid is a file id (64 lowercase hex) derived from name.
func fid(name string) string {
	sum := sha256.Sum256([]byte("file:" + name))
	return hex.EncodeToString(sum[:])
}

// vid is a version id (32 lowercase hex) derived from name.
func vid(name string) string {
	sum := sha256.Sum256([]byte("version:" + name))
	return hex.EncodeToString(sum[:16])
}

func put(file, base, version string) Entry {
	e := Entry{FileID: fid(file), NewVersionID: vid(version), Kind: KindPut, Payload: []byte("sealed " + version)}
	if base != "" {
		e.BaseVersionID = vid(base)
	}
	return e
}

func del(file, base, version string) Entry {
	return Entry{FileID: fid(file), NewVersionID: vid(version), BaseVersionID: vid(base), Kind: KindDelete}
}

// ref names the entry of file at seq with new version version.
func ref(seq uint64, file, version string) EntryRef {
	return EntryRef{Seq: seq, FileID: fid(file), VersionID: vid(version)}
}

func mustAppend(t *testing.T, s *Store, entries ...Entry) Record {
	t.Helper()
	rec, conflicts, err := s.Append(entries)
	if err != nil || len(conflicts) != 0 {
		t.Fatalf("Append: err=%v conflicts=%v", err, conflicts)
	}
	return rec
}

func readAll(t *testing.T, s *Store, from uint64) ([]Record, uint64) {
	t.Helper()
	recs, head, err := s.Read(from, 0)
	if err != nil {
		t.Fatalf("Read(%d): %v", from, err)
	}
	return recs, head
}

func seqs(recs []Record) []uint64 {
	out := make([]uint64, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.Seq)
	}
	return out
}

func wantSeqs(t *testing.T, recs []Record, want ...uint64) {
	t.Helper()
	if got := seqs(recs); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("seqs = %v, want %v", got, want)
	}
}

func TestAppendCAS(t *testing.T) {
	s, _, _ := newStore(t)

	rec := mustAppend(t, s, put("a", "", "a1"))
	if rec.Seq != 1 || len(rec.Entries) != 1 {
		t.Fatalf("first record = %+v", rec)
	}

	// A stale base is a conflict that lists the head.
	_, conflicts, err := s.Append([]Entry{put("a", "a0", "a2")})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("stale base: err = %v, want ErrConflict", err)
	}
	if len(conflicts) != 1 || conflicts[0].FileID != fid("a") || conflicts[0].HeadVersionID != vid("a1") {
		t.Fatalf("conflicts = %+v", conflicts)
	}
	// base "" on an existing, live file is a conflict too.
	if _, conflicts, err = s.Append([]Entry{put("a", "", "a2")}); !errors.Is(err, ErrConflict) || len(conflicts) != 1 {
		t.Fatalf("re-create live file: err=%v conflicts=%v", err, conflicts)
	}

	mustAppend(t, s, put("a", "a1", "a2"))
	mustAppend(t, s, del("a", "a2", "a3"))
	// After a delete, base "" is accepted again.
	mustAppend(t, s, put("a", "", "a4"))

	// A mixed append with one conflict stores nothing.
	before := s.Usage()
	_, conflicts, err = s.Append([]Entry{put("b", "", "b1"), put("a", "a1", "a5")})
	if !errors.Is(err, ErrConflict) || len(conflicts) != 1 || conflicts[0].FileID != fid("a") || conflicts[0].HeadVersionID != vid("a4") {
		t.Fatalf("mixed append: err=%v conflicts=%+v", err, conflicts)
	}
	if after := s.Usage(); after.HeadSeq != before.HeadSeq || after.StoredBytes != before.StoredBytes {
		t.Fatalf("mixed append changed the store: %+v -> %+v", before, after)
	}
	// b is still new, so base "" works.
	mustAppend(t, s, put("b", "", "b1"))

	// Entries in one append apply in order.
	rec = mustAppend(t, s, put("c", "", "c1"), put("c", "c1", "c2"), del("c", "c2", "c3"), put("c", "", "c4"))
	if len(rec.Entries) != 4 {
		t.Fatalf("ordered append = %+v", rec)
	}
	if _, conflicts, err = s.Append([]Entry{put("c", "c2", "c5")}); !errors.Is(err, ErrConflict) || conflicts[0].HeadVersionID != vid("c4") {
		t.Fatalf("after ordered append: err=%v conflicts=%+v", err, conflicts)
	}
}

func TestAppendValidates(t *testing.T) {
	s, _, _ := newStore(t)
	cases := map[string][]Entry{
		"empty":          nil,
		"bad file id":    {{FileID: "x", NewVersionID: vid("1"), Kind: KindPut}},
		"bad version":    {{FileID: fid("a"), NewVersionID: "ABC", Kind: KindPut}},
		"bad base":       {{FileID: fid("a"), NewVersionID: vid("1"), BaseVersionID: "zz", Kind: KindPut}},
		"bad kind":       {{FileID: fid("a"), NewVersionID: vid("1"), Kind: "move"}},
		"delete no base": {{FileID: fid("a"), NewVersionID: vid("1"), Kind: KindDelete}},
		"big payload":    {{FileID: fid("a"), NewVersionID: vid("1"), Kind: KindPut, Payload: make([]byte, MaxPayloadSize+1)}},
	}
	for name, entries := range cases {
		if _, _, err := s.Append(entries); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	if u := s.Usage(); u.HeadSeq != 0 {
		t.Fatalf("invalid appends advanced the head: %+v", u)
	}
}

func TestAppendGaplessAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	s, err := Open(dir, testArea, c.now)
	if err != nil {
		t.Fatal(err)
	}
	mustAppend(t, s, put("a", "", "a1"))
	c.add(time.Second)
	mustAppend(t, s, put("b", "", "b1"))
	c.add(time.Second)
	mustAppend(t, s, put("a", "a1", "a2"), del("b", "b1", "b2"))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s = openStore(t, dir, c)
	recs, head := readAll(t, s, 0)
	if head != 3 {
		t.Fatalf("head = %d, want 3", head)
	}
	wantSeqs(t, recs, 1, 2, 3)
	if !recs[0].Time.Equal(newClock().now()) || recs[0].Time.Location() != time.UTC {
		t.Fatalf("record time = %v", recs[0].Time)
	}
	if !bytes.Equal(recs[0].Entries[0].Payload, []byte("sealed a1")) {
		t.Fatalf("payload = %q", recs[0].Entries[0].Payload)
	}
	// The heads survived: a2 is a's head, b is deleted.
	if _, _, err := s.Append([]Entry{put("a", "a1", "a3")}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale base after reopen: %v", err)
	}
	rec := mustAppend(t, s, put("a", "a2", "a3"), put("b", "", "b3"))
	if rec.Seq != 4 {
		t.Fatalf("next seq = %d, want 4", rec.Seq)
	}
}

// A storage clock that steps back must not give a record an earlier time
// than the record before it: retention's monotonicity assumes record times
// do not decrease with seq. Each record's time is clamped to at least the
// previous record's, also across a reopen.
func TestRecordTimeNeverStepsBack(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	s, err := Open(dir, testArea, c.now)
	if err != nil {
		t.Fatal(err)
	}
	first := mustAppend(t, s, put("a", "", "a1"))
	c.add(-time.Hour)
	second := mustAppend(t, s, put("b", "", "b1"))
	if !second.Time.Equal(first.Time) {
		t.Fatalf("record after a clock step back has time %v, want the previous %v", second.Time, first.Time)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	c.add(-time.Hour)
	s = openStore(t, dir, c)
	third := mustAppend(t, s, put("c", "", "c1"))
	if !third.Time.Equal(first.Time) {
		t.Fatalf("record after a reopen and a step back has time %v, want %v", third.Time, first.Time)
	}
	c.add(3 * time.Hour)
	fourth := mustAppend(t, s, put("d", "", "d1"))
	if !fourth.Time.Equal(c.now()) {
		t.Fatalf("record after the clock moved on has time %v, want %v", fourth.Time, c.now())
	}
	recs, _ := readAll(t, s, 0)
	for i := 1; i < len(recs); i++ {
		if recs[i].Time.Before(recs[i-1].Time) {
			t.Fatalf("stored record %d is older than record %d", recs[i].Seq, recs[i-1].Seq)
		}
	}
}

func TestHeadsIndexSnapshotAndReplay(t *testing.T) {
	old := headsEvery
	headsEvery = 3
	t.Cleanup(func() { headsEvery = old })

	dir := t.TempDir()
	c := newClock()
	s, err := Open(dir, testArea, c.now)
	if err != nil {
		t.Fatal(err)
	}
	prev := ""
	for i := range 5 {
		v := fmt.Sprintf("a%d", i)
		mustAppend(t, s, put("a", prev, v))
		prev = v
	}
	_ = s.Close()

	raw, err := os.ReadFile(filepath.Join(dir, testArea, "heads.json"))
	if err != nil {
		t.Fatalf("heads.json: %v", err)
	}
	if !strings.Contains(string(raw), `"seq":3`) {
		t.Fatalf("heads.json = %s, want the snapshot at seq 3", raw)
	}

	// Reopen replays records 4 and 5 on top of the snapshot.
	s = openStore(t, dir, c)
	if _, _, err := s.Append([]Entry{put("a", "a3", "x")}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale base after replay: %v", err)
	}
	mustAppend(t, s, put("a", "a4", "a5"))
}

func TestTornTailRecovery(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	s, err := Open(dir, testArea, c.now)
	if err != nil {
		t.Fatal(err)
	}
	mustAppend(t, s, put("a", "", "a1"))
	mustAppend(t, s, put("b", "", "b1"))
	mustAppend(t, s, put("c", "", "c1"))
	_ = s.Close()

	seg := filepath.Join(dir, testArea, "journal", fmt.Sprintf("%020d.jsonl", 1))
	f, err := os.OpenFile(seg, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"seq":4,"time":"2026-12-22T10:00:00Z","entries":[{"file_id":"`); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	s = openStore(t, dir, c)
	if u := s.Usage(); u.HeadSeq != 3 {
		t.Fatalf("head after torn tail = %d, want 3", u.HeadSeq)
	}
	if rec := mustAppend(t, s, put("d", "", "d1")); rec.Seq != 4 {
		t.Fatalf("next seq = %d, want 4", rec.Seq)
	}
	recs, head := readAll(t, s, 0)
	if head != 4 {
		t.Fatalf("head = %d", head)
	}
	wantSeqs(t, recs, 1, 2, 3, 4)
	if recs[3].Entries[0].FileID != fid("d") {
		t.Fatalf("record 4 = %+v", recs[3])
	}
}

func TestCorruptMiddleLineRefusesOpen(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	s, err := Open(dir, testArea, c.now)
	if err != nil {
		t.Fatal(err)
	}
	mustAppend(t, s, put("a", "", "a1"))
	mustAppend(t, s, put("b", "", "b1"))
	_ = s.Close()

	seg := filepath.Join(dir, testArea, "journal", fmt.Sprintf("%020d.jsonl", 1))
	raw, err := os.ReadFile(seg)
	if err != nil {
		t.Fatal(err)
	}
	raw[2] = '#' // break the first line, keep the second
	if err := os.WriteFile(seg, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, testArea, c.now); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Open with a corrupt middle line: %v, want ErrCorrupt", err)
	}
}

func TestReadPagingAndBounds(t *testing.T) {
	s, _, _ := newStore(t)
	for i := range 5 {
		mustAppend(t, s, put(fmt.Sprint(i), "", fmt.Sprint(i)))
	}
	recs, head, err := s.Read(2, 2)
	if err != nil || head != 5 {
		t.Fatalf("Read: head=%d err=%v", head, err)
	}
	wantSeqs(t, recs, 2, 3)
	recs, _, _ = s.Read(6, 10)
	wantSeqs(t, recs)
	recs, _, _ = s.Read(5, 10)
	wantSeqs(t, recs, 5)
}

func TestReadTruncated(t *testing.T) {
	s, _, _ := newStore(t)
	mustAppend(t, s, put("a", "", "a1"))
	mustAppend(t, s, put("a", "a1", "a2"))
	mustAppend(t, s, put("a", "a2", "a3"))
	if err := s.PutCheckpoint(2, strings.NewReader("ckpt2"), 5, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Compact(2, nil); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if _, _, err := s.Read(1, 0); !errors.Is(err, ErrTruncated) {
		t.Fatalf("Read(1) after truncation: %v, want ErrTruncated", err)
	}
	recs, head := readAll(t, s, 3)
	if head != 3 {
		t.Fatalf("head = %d", head)
	}
	wantSeqs(t, recs, 3)
	recs, _ = readAll(t, s, 0)
	wantSeqs(t, recs, 3)
	if u := s.Usage(); u.OldestSeq != 3 || u.HeadSeq != 3 || u.CheckpointSeq != 2 || u.EntriesSinceCheckpoint != 1 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestCompactDropsEntriesKeepsSeqs(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	s := openStore(t, dir, c)
	mustAppend(t, s, put("a", "", "a1"), put("b", "", "b1")) // seq 1
	mustAppend(t, s, put("a", "a1", "a2"))                   // seq 2
	mustAppend(t, s, put("a", "a2", "a3"))                   // seq 3

	// Truncation without a checkpoint at exactly that seq is refused.
	if err := s.Compact(2, nil); !errors.Is(err, ErrNoCheckpoint) {
		t.Fatalf("Compact without checkpoint: %v, want ErrNoCheckpoint", err)
	}
	// The current head cannot be dropped.
	if err := s.Compact(0, []EntryRef{ref(3, "a", "a3")}); !errors.Is(err, ErrDropHead) {
		t.Fatalf("drop head: %v, want ErrDropHead", err)
	}
	if err := s.Compact(0, []EntryRef{ref(1, "b", "b1")}); !errors.Is(err, ErrDropHead) {
		t.Fatalf("drop b's head: %v, want ErrDropHead", err)
	}
	if err := s.Compact(0, []EntryRef{ref(9, "a", "a1")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("drop past head: %v, want ErrInvalid", err)
	}

	// Dropping superseded entries keeps their records, empty if need be.
	if err := s.Compact(0, []EntryRef{ref(2, "a", "a2"), ref(1, "a", "a1")}); err != nil {
		t.Fatalf("Compact drop: %v", err)
	}
	check := func(s *Store) {
		t.Helper()
		recs, head := readAll(t, s, 0)
		if head != 3 {
			t.Fatalf("head = %d", head)
		}
		wantSeqs(t, recs, 1, 2, 3)
		if len(recs[0].Entries) != 1 || recs[0].Entries[0].FileID != fid("b") {
			t.Fatalf("record 1 = %+v", recs[0])
		}
		if len(recs[1].Entries) != 0 {
			t.Fatalf("record 2 = %+v, want empty", recs[1])
		}
	}
	check(s)
	_ = s.Close()

	s = openStore(t, dir, c)
	check(s)
	if rec := mustAppend(t, s, put("a", "a3", "a4")); rec.Seq != 4 {
		t.Fatalf("next seq = %d", rec.Seq)
	}
}

func TestCompactTruncatesSegmentsAndCheckpoints(t *testing.T) {
	old := segmentRotateBytes
	segmentRotateBytes = 1 // every append starts a new segment
	t.Cleanup(func() { segmentRotateBytes = old })

	dir := t.TempDir()
	c := newClock()
	s := openStore(t, dir, c)
	prev := ""
	for i := 1; i <= 6; i++ {
		v := fmt.Sprintf("a%d", i)
		mustAppend(t, s, put("a", prev, v))
		prev = v
	}
	segs, _ := filepath.Glob(filepath.Join(dir, testArea, "journal", "*.jsonl"))
	if len(segs) != 6 {
		t.Fatalf("segments = %v, want 6", segs)
	}
	for _, seq := range []uint64{2, 4} {
		if err := s.PutCheckpoint(seq, strings.NewReader("ck"), 2, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Compact(4, []EntryRef{ref(5, "a", "a5")}); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	segs, _ = filepath.Glob(filepath.Join(dir, testArea, "journal", "*.jsonl"))
	if len(segs) != 2 {
		t.Fatalf("segments after compaction = %v, want 2", segs)
	}
	ckpts, _ := filepath.Glob(filepath.Join(dir, testArea, "checkpoints", "*.ckpt"))
	if len(ckpts) != 1 || filepath.Base(ckpts[0]) != fmt.Sprintf("%020d.ckpt", 4) {
		t.Fatalf("checkpoints = %v", ckpts)
	}
	_ = s.Close()

	s = openStore(t, dir, c)
	recs, head := readAll(t, s, 0)
	if head != 6 {
		t.Fatalf("head = %d", head)
	}
	wantSeqs(t, recs, 5, 6)
	if len(recs[0].Entries) != 0 {
		t.Fatalf("record 5 = %+v, want empty", recs[0])
	}
	if u := s.Usage(); u.OldestSeq != 5 || u.CheckpointSeq != 4 {
		t.Fatalf("usage = %+v", u)
	}
	mustAppend(t, s, put("a", "a6", "a7"))
}

func TestCompactStraddlingSegmentAndLeftoverRecovery(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	s := openStore(t, dir, c)
	mustAppend(t, s, put("a", "", "a1"))
	mustAppend(t, s, put("a", "a1", "a2"))
	mustAppend(t, s, put("a", "a2", "a3"))
	if err := s.PutCheckpoint(2, strings.NewReader("ck"), 2, 0); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(dir, testArea, "journal")
	orig, err := os.ReadFile(filepath.Join(journal, fmt.Sprintf("%020d.jsonl", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Compact(2, nil); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	segs, _ := filepath.Glob(filepath.Join(journal, "*.jsonl"))
	if len(segs) != 1 || filepath.Base(segs[0]) != fmt.Sprintf("%020d.jsonl", 3) {
		t.Fatalf("segments = %v", segs)
	}

	// A crash after the rewritten segment was renamed into place but before
	// the old one was removed leaves both; Open discards the old one.
	if err := os.WriteFile(filepath.Join(journal, fmt.Sprintf("%020d.jsonl", 1)), orig, 0o600); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, dir, c)
	recs, _ := readAll(t, s, 0)
	wantSeqs(t, recs, 3)
	segs, _ = filepath.Glob(filepath.Join(journal, "*.jsonl"))
	if len(segs) != 1 {
		t.Fatalf("segments after recovery = %v", segs)
	}
	_ = s.Close()

	// A crash after meta.json recorded the truncation but before any
	// segment was rewritten: Open finishes the job.
	if err := os.Remove(segs[0]); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(journal, fmt.Sprintf("%020d.jsonl", 1)), orig, 0o600); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, dir, c)
	recs, head := readAll(t, s, 0)
	if head != 3 {
		t.Fatalf("head = %d", head)
	}
	wantSeqs(t, recs, 3)
	if rec := mustAppend(t, s, put("a", "a3", "a4")); rec.Seq != 4 {
		t.Fatalf("next seq = %d", rec.Seq)
	}
}

func TestCompactWholeJournalKeepsHead(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	s := openStore(t, dir, c)
	mustAppend(t, s, put("a", "", "a1"))
	mustAppend(t, s, put("a", "a1", "a2"))
	if err := s.PutCheckpoint(2, strings.NewReader("ck"), 2, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Compact(2, nil); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	s = openStore(t, dir, c)
	recs, head := readAll(t, s, 0)
	if head != 2 || len(recs) != 0 {
		t.Fatalf("head=%d recs=%v", head, seqs(recs))
	}
	if _, _, err := s.Read(1, 0); !errors.Is(err, ErrTruncated) {
		t.Fatalf("Read(1): %v", err)
	}
	if _, _, err := s.Append([]Entry{put("a", "", "x")}); !errors.Is(err, ErrConflict) {
		t.Fatalf("heads lost across full truncation: %v", err)
	}
	if rec := mustAppend(t, s, put("a", "a2", "a3")); rec.Seq != 3 {
		t.Fatalf("next seq = %d, want 3", rec.Seq)
	}
}

func TestWaitWakesOnAppend(t *testing.T) {
	s, _, _ := newStore(t)
	mustAppend(t, s, put("a", "", "a1"))

	// Already past: returns at once.
	if err := s.Wait(context.Background(), 0); err != nil {
		t.Fatalf("Wait(0): %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- s.Wait(context.Background(), 1) }()
	select {
	case err := <-done:
		t.Fatalf("Wait returned early: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	mustAppend(t, s, put("a", "a1", "a2"))
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Wait: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not wake on append")
	}

	// Cancellation ends a wait.
	ctx, cancel := context.WithCancel(context.Background())
	go func() { done <- s.Wait(ctx, 2) }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled Wait: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait ignored cancellation")
	}

	// Close ends a wait.
	go func() { done <- s.Wait(context.Background(), 2) }()
	time.Sleep(20 * time.Millisecond)
	_ = s.Close()
	select {
	case err := <-done:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("Wait after Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait ignored Close")
	}
}

func TestConcurrentAppendsStayGapless(t *testing.T) {
	s, _, _ := newStore(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 10 {
				f := fmt.Sprintf("f%d-%d", i, j)
				if _, _, err := s.Append([]Entry{put(f, "", f)}); err != nil {
					t.Errorf("Append: %v", err)
				}
				_, _, _ = s.Read(0, 5)
			}
		})
	}
	wg.Wait()
	recs, head := readAll(t, s, 0)
	if head != 80 || len(recs) != 80 {
		t.Fatalf("head=%d records=%d", head, len(recs))
	}
	for i, r := range recs {
		if r.Seq != uint64(i+1) {
			t.Fatalf("record %d has seq %d", i, r.Seq)
		}
	}
}

func TestReadSeeksByMarksAcrossSegments(t *testing.T) {
	old := segmentRotateBytes
	segmentRotateBytes = 16 << 10 // a few segments of well over markEvery records
	t.Cleanup(func() { segmentRotateBytes = old })

	dir := t.TempDir()
	c := newClock()
	s := openStore(t, dir, c)
	const n = 600
	for i := range n {
		mustAppend(t, s, Entry{FileID: fid(fmt.Sprint(i)), NewVersionID: vid(fmt.Sprint(i)), Kind: KindPut})
	}
	check := func(s *Store) {
		t.Helper()
		for _, from := range []uint64{1, 63, 64, 65, 129, 300, 599, 600} {
			recs, head, err := s.Read(from, 3)
			if err != nil || head != n {
				t.Fatalf("Read(%d): head=%d err=%v", from, head, err)
			}
			want := []uint64{}
			for q := from; q < from+3 && q <= n; q++ {
				want = append(want, q)
			}
			wantSeqs(t, recs, want...)
		}
	}
	check(s)
	segs, _ := filepath.Glob(filepath.Join(dir, testArea, "journal", "*.jsonl"))
	if len(segs) < 3 {
		t.Fatalf("segments = %d, want several", len(segs))
	}
	_ = s.Close()
	s = openStore(t, dir, c) // marks of the earlier segments are rebuilt lazily
	check(s)
	check(s)
}

// segmentBytes returns the content of every journal segment, by name.
func segmentBytes(t *testing.T, dir string) map[string]string {
	t.Helper()
	segs, err := filepath.Glob(filepath.Join(dir, testArea, "journal", "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, p := range segs {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(p)] = string(raw)
	}
	return out
}

func TestCompactTwiceIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	s := openStore(t, dir, c)
	mustAppend(t, s, put("a", "", "a1"), put("b", "", "b1"), put("c", "", "c1")) // seq 1
	mustAppend(t, s, put("a", "a1", "a2"), put("b", "b1", "b2"))                 // seq 2
	mustAppend(t, s, put("a", "a2", "a3"))                                       // seq 3

	drop := []EntryRef{ref(1, "a", "a1"), ref(1, "b", "b1"), ref(2, "a", "a2")}
	if err := s.Compact(0, drop); err != nil {
		t.Fatalf("first Compact: %v", err)
	}
	after := segmentBytes(t, dir)
	// A retry of the same call (say after a timed-out but completed
	// request) changes nothing.
	if err := s.Compact(0, drop); err != nil {
		t.Fatalf("second Compact: %v", err)
	}
	if got := segmentBytes(t, dir); fmt.Sprint(got) != fmt.Sprint(after) {
		t.Fatalf("second Compact changed the journal:\n%v\n->\n%v", after, got)
	}
	recs, _ := readAll(t, s, 0)
	wantSeqs(t, recs, 1, 2, 3)
	if len(recs[0].Entries) != 1 || recs[0].Entries[0].FileID != fid("c") {
		t.Fatalf("record 1 = %+v, want only c1", recs[0])
	}
	if len(recs[1].Entries) != 1 || recs[1].Entries[0].NewVersionID != vid("b2") {
		t.Fatalf("record 2 = %+v, want only b2", recs[1])
	}
}

func TestCompactStaleRefDropsNothingElse(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	s := openStore(t, dir, c)
	mustAppend(t, s, put("a", "", "a1"), put("b", "", "b1"), put("c", "", "c1")) // seq 1
	mustAppend(t, s, put("a", "a1", "a2"), put("b", "b1", "b2"))                 // seq 2

	// An earlier compaction dropped a1, so b1 and c1 moved up in record 1.
	if err := s.Compact(0, []EntryRef{ref(1, "a", "a1")}); err != nil {
		t.Fatal(err)
	}
	// A drop list computed before it still names a1, and a ref to the
	// wrong seq names nothing either: both are no-ops.
	before := segmentBytes(t, dir)
	if err := s.Compact(0, []EntryRef{ref(1, "a", "a1"), ref(2, "b", "b1")}); err != nil {
		t.Fatalf("stale Compact: %v", err)
	}
	if got := segmentBytes(t, dir); fmt.Sprint(got) != fmt.Sprint(before) {
		t.Fatalf("stale refs changed the journal")
	}
	recs, _ := readAll(t, s, 0)
	if len(recs[0].Entries) != 2 || recs[0].Entries[0].FileID != fid("b") || recs[0].Entries[1].FileID != fid("c") {
		t.Fatalf("record 1 = %+v, want b1 and c1", recs[0])
	}
	// A malformed ref is still refused.
	if err := s.Compact(0, []EntryRef{{Seq: 1, FileID: "x", VersionID: vid("a1")}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("malformed ref: %v, want ErrInvalid", err)
	}
}

func TestTornTailWithWrongSeqIsCorrupt(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	s, err := Open(dir, testArea, c.now)
	if err != nil {
		t.Fatal(err)
	}
	mustAppend(t, s, put("a", "", "a1"))
	mustAppend(t, s, put("b", "", "b1"))
	_ = s.Close()

	seg := filepath.Join(dir, testArea, "journal", fmt.Sprintf("%020d.jsonl", 1))
	raw, err := os.ReadFile(seg)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(raw), "\n")
	// A complete, terminated final record that repeats seq 2 is no torn
	// append.
	if err := os.WriteFile(seg, []byte(lines[0]+lines[1]+lines[1]), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, testArea, c.now); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Open with an out-of-sequence final record: %v, want ErrCorrupt", err)
	}
	// An unparseable but terminated final line is torn and truncated.
	if err := os.WriteFile(seg, []byte(lines[0]+lines[1]+"{\"seq\":3,garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, dir, c)
	if u := s.Usage(); u.HeadSeq != 2 {
		t.Fatalf("head = %d, want 2", u.HeadSeq)
	}
}

func TestOpenRefusesSegmentGapOrOverlap(t *testing.T) {
	old := segmentRotateBytes
	segmentRotateBytes = 1 // one record per segment
	t.Cleanup(func() { segmentRotateBytes = old })

	build := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		s, err := Open(dir, testArea, nil)
		if err != nil {
			t.Fatal(err)
		}
		prev := ""
		for i := 1; i <= 4; i++ {
			v := fmt.Sprintf("a%d", i)
			mustAppend(t, s, put("a", prev, v))
			prev = v
		}
		_ = s.Close()
		return filepath.Join(dir, testArea, "journal")
	}
	segPath := func(journal string, first uint64) string {
		return filepath.Join(journal, fmt.Sprintf("%020d.jsonl", first))
	}

	t.Run("gap", func(t *testing.T) {
		journal := build(t)
		if err := os.Remove(segPath(journal, 2)); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(filepath.Dir(filepath.Dir(journal)), testArea, nil); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Open with a missing middle segment: %v, want ErrCorrupt", err)
		}
	})
	t.Run("overlap", func(t *testing.T) {
		journal := build(t)
		// Segment 2 also carries record 3, which segment 3 holds.
		two, _ := os.ReadFile(segPath(journal, 2))
		three, _ := os.ReadFile(segPath(journal, 3))
		if err := os.WriteFile(segPath(journal, 2), append(two, three...), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(filepath.Dir(filepath.Dir(journal)), testArea, nil); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Open with overlapping segments: %v, want ErrCorrupt", err)
		}
	})
	t.Run("wrong first seq", func(t *testing.T) {
		journal := build(t)
		// Segment 2's file holds record 3 instead of record 2.
		three, _ := os.ReadFile(segPath(journal, 3))
		if err := os.WriteFile(segPath(journal, 2), three, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(filepath.Dir(filepath.Dir(journal)), testArea, nil); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Open with a misnamed segment: %v, want ErrCorrupt", err)
		}
	})
}

func TestFailedAppendIsUndone(t *testing.T) {
	oldSync, oldTrunc := syncFile, truncateFile
	t.Cleanup(func() { syncFile, truncateFile = oldSync, oldTrunc })
	errSync := errors.New("injected fsync failure")

	dir := t.TempDir()
	c := newClock()
	s, err := Open(dir, testArea, c.now)
	if err != nil {
		t.Fatal(err)
	}
	mustAppend(t, s, put("a", "", "a1"))

	// One failed fsync: the record is truncated off again, the next append
	// takes its seq and the heads are unchanged.
	fail := 1
	syncFile = func(f *os.File) error {
		if fail > 0 {
			fail--
			return errSync
		}
		return oldSync(f)
	}
	if _, _, err := s.Append([]Entry{put("a", "a1", "lost")}); !errors.Is(err, errSync) {
		t.Fatalf("Append with a failing fsync: %v", err)
	}
	if rec := mustAppend(t, s, put("a", "a1", "a2")); rec.Seq != 2 {
		t.Fatalf("next seq = %d, want 2", rec.Seq)
	}
	recs, _ := readAll(t, s, 0)
	wantSeqs(t, recs, 1, 2)

	// fsync and the undo both fail: the store refuses appends until it is
	// reopened.
	syncFile = func(*os.File) error { return errSync }
	truncateFile = func(*os.File, int64) error { return errSync }
	if _, _, err := s.Append([]Entry{put("a", "a2", "a3")}); !errors.Is(err, errSync) {
		t.Fatalf("Append: %v", err)
	}
	syncFile, truncateFile = oldSync, oldTrunc
	if _, _, err := s.Append([]Entry{put("a", "a2", "a4")}); !errors.Is(err, ErrJournalFailed) {
		t.Fatalf("Append after a failed undo: %v, want ErrJournalFailed", err)
	}
	if err := s.Compact(0, nil); !errors.Is(err, ErrJournalFailed) {
		t.Fatalf("Compact after a failed undo: %v, want ErrJournalFailed", err)
	}
	_ = s.Close()

	// The write itself went through, so after the reopen the record is
	// there: an unacknowledged append may survive a failed fsync, and its
	// writer learns the outcome by reading (its retry sees a conflict).
	s = openStore(t, dir, c)
	recs, head := readAll(t, s, 0)
	if head != 3 {
		t.Fatalf("head after reopen = %d, want 3", head)
	}
	wantSeqs(t, recs, 1, 2, 3)
	if rec := mustAppend(t, s, put("a", "a3", "a5")); rec.Seq != 4 {
		t.Fatalf("next seq = %d, want 4", rec.Seq)
	}
}
