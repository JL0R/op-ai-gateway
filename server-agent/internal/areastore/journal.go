// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areastore

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The journal is a gapless sequence of records, seq 1, 2, 3, ..., in
// segment files journal/<20-digit first seq>.jsonl, one JSON record per
// line. A segment holds the records from its first seq up to the next
// segment's first seq minus one; the last segment ends at the head. A new
// segment starts once the last one reaches segmentRotateBytes.
//
// Appends are compare-and-swap against the heads index (per file id, the
// version of its newest entry and whether that entry is a delete) and are
// fsynced before they are acknowledged. A failed append is truncated off
// the segment again; if even that fails, the store refuses appends until it
// is reopened, and Open truncates a torn final line.
//
// heads.json snapshots the heads index every headsEvery appends and at
// every compaction; Open replays the records after its seq.
//
// Compaction removes the records up to a truncation seq (meta.json records
// it first, so Open can finish an interrupted one) and drops entries from
// the records it keeps; a record whose entries were all dropped stays as an
// empty record, so seqs stay gapless.

const (
	// KindPut is an entry that writes a file version.
	KindPut = "put"
	// KindDelete is an entry that deletes a file.
	KindDelete = "delete"

	segmentExt = ".jsonl"
	// markEvery is the distance in records between two offset marks of a
	// segment, which let a read seek close to its start.
	markEvery = 64
	// maxReadBytes bounds the record bytes of one Read page (at least one
	// record is always returned).
	maxReadBytes = 32 << 20
)

// Injectable for tests.
var (
	segmentRotateBytes int64 = 64 << 20
	headsEvery               = 1000
	// syncFile and truncateFile are the append path's fsync and undo.
	syncFile     = (*os.File).Sync
	truncateFile = (*os.File).Truncate
)

// Entry is one journal entry: plaintext metadata for compare-and-swap and
// an opaque sealed payload (base64 in JSON).
type Entry struct {
	FileID        string `json:"file_id"`
	NewVersionID  string `json:"new_version_id"`
	BaseVersionID string `json:"base_version_id"`
	Kind          string `json:"kind"`
	Payload       []byte `json:"payload,omitempty"`
}

// Record is one journal record: the entries of one append. Time is the
// server's UTC time at the append.
type Record struct {
	Seq     uint64    `json:"seq"`
	Time    time.Time `json:"time"`
	Entries []Entry   `json:"entries"`
}

// Conflict is an entry Append rejected, with the file's current head
// version ("" for a file that has none). Deleted reports that the head is a
// delete.
type Conflict struct {
	FileID        string `json:"file_id"`
	HeadVersionID string `json:"head_version_id"`
	Deleted       bool   `json:"deleted,omitempty"`
}

// EntryRef names one entry by its identity: the record's seq, the file id
// and the entry's new version id. Naming the entry rather than its position
// makes a drop idempotent: a retried or stale Compact cannot hit another
// entry of the record.
type EntryRef struct {
	Seq       uint64 `json:"seq"`
	FileID    string `json:"file_id"`
	VersionID string `json:"version_id"`
}

// entryKey is an entry's identity within a record.
type entryKey struct{ fileID, versionID string }

// dropSet is the entries to drop, per record seq.
type dropSet map[uint64]map[entryKey]bool

type head struct {
	VersionID string `json:"version_id"`
	Deleted   bool   `json:"deleted"`
}

type headsDoc struct {
	Seq   uint64          `json:"seq"`
	Heads map[string]head `json:"heads"`
}

type segment struct {
	first uint64
	size  int64  // bytes up to the end of the last good record
	marks []mark // contiguous: marks[i].seq == first + i*markEvery
}

type mark struct {
	seq uint64
	off int64
}

func newSegment(first uint64, size int64) segment {
	return segment{first: first, size: size, marks: []mark{{seq: first, off: 0}}}
}

// markIfDue adds the offset mark for the record seq at off when seq is the
// next mark seq.
func (seg *segment) markIfDue(seq uint64, off int64) {
	if last := seg.marks[len(seg.marks)-1]; seq == last.seq+markEvery {
		seg.marks = append(seg.marks, mark{seq: seq, off: off})
	}
}

// markFor returns the last mark at or before the record from.
func (seg *segment) markFor(from uint64) mark {
	if from <= seg.first {
		return seg.marks[0]
	}
	k := min(int((from-seg.first)/markEvery), len(seg.marks)-1)
	return seg.marks[k]
}

func segmentName(first uint64) string { return fmt.Sprintf("%020d%s", first, segmentExt) }

func segmentPath(first uint64) string { return journalDir + "/" + segmentName(first) }

func validEntry(e *Entry) bool {
	if !isLowerHex(e.FileID, 64) || !isLowerHex(e.NewVersionID, 32) || len(e.Payload) > MaxPayloadSize {
		return false
	}
	if e.BaseVersionID != "" && !isLowerHex(e.BaseVersionID, 32) {
		return false
	}
	switch e.Kind {
	case KindPut:
		return true
	case KindDelete:
		return e.BaseVersionID != "" // a delete names the version it deletes
	default:
		return false
	}
}

// Append appends one record with entries, all or nothing. Entries apply in
// order; each is accepted when its base equals the file's head version, or
// when its base is "" and the file has no head or a deleted one. If any
// entry is rejected, nothing is stored and Append returns the conflicts with
// ErrConflict. On success the record is fsynced before Append returns and
// waiters are woken. Appends are never refused for quota.
func (s *Store) Append(entries []Entry) (Record, []Conflict, error) {
	if err := validEntries(entries); err != nil {
		return Record{}, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendLocked(entries)
}

// AppendFenced is Append on an exclusive area: it is refused with ErrFenced
// unless epoch is the current lease's epoch and that lease is live on the
// storage clock. The check and the append happen under one lock, so a break
// or an expiry cannot slip in between.
func (s *Store) AppendFenced(entries []Entry, epoch uint64) (Record, []Conflict, error) {
	if err := validEntries(entries); err != nil {
		return Record{}, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Record{}, nil, ErrClosed
	}
	if err := s.fenceLocked(epoch, s.now().UTC()); err != nil {
		return Record{}, nil, err
	}
	return s.appendLocked(entries)
}

// appendLocked is Append's body. Called with s.mu held.
func (s *Store) appendLocked(entries []Entry) (Record, []Conflict, error) {
	if s.closed {
		return Record{}, nil, ErrClosed
	}
	if s.failed {
		return Record{}, nil, ErrJournalFailed
	}

	if conflicts := s.conflictsLocked(entries); len(conflicts) > 0 {
		return Record{}, conflicts, ErrConflict
	}

	rec := Record{Seq: s.head + 1, Time: s.recordTimeLocked(), Entries: slices.Clone(entries)}
	line, err := json.Marshal(&rec)
	if err != nil {
		return Record{}, nil, err
	}
	line = append(line, '\n')
	if err := s.writeRecord(rec.Seq, line); err != nil {
		return Record{}, nil, err
	}

	s.head, s.lastTime = rec.Seq, rec.Time
	for _, e := range rec.Entries {
		s.heads[e.FileID] = head{VersionID: e.NewVersionID, Deleted: e.Kind == KindDelete}
	}
	s.entriesSinceCkpt += int64(len(rec.Entries))
	s.sinceHeads++
	if s.sinceHeads >= headsEvery {
		// Best effort: a failure only means a longer replay at Open.
		_ = s.writeHeads()
	}
	close(s.notify)
	s.notify = make(chan struct{})
	return rec, nil, nil
}

// validEntries checks an append's entry count and every entry.
func validEntries(entries []Entry) error {
	if len(entries) == 0 || len(entries) > MaxAppendEntries {
		return fmt.Errorf("%w: entry count", ErrInvalid)
	}
	for i := range entries {
		if !validEntry(&entries[i]) {
			return fmt.Errorf("%w: entry", ErrInvalid)
		}
	}
	return nil
}

// conflictsLocked applies entries in order to an overlay of the heads index
// and returns the ones it rejects: an entry is accepted when its base equals
// the file's head version, or when its base is "" and the file has no head
// or a deleted one. Called with s.mu held; the heads index is not changed.
func (s *Store) conflictsLocked(entries []Entry) []Conflict {
	overlay := map[string]head{}
	var conflicts []Conflict
	for i := range entries {
		e := &entries[i]
		cur, ok := overlay[e.FileID]
		if !ok {
			cur, ok = s.heads[e.FileID]
		}
		accept := (ok && e.BaseVersionID == cur.VersionID) || (e.BaseVersionID == "" && (!ok || cur.Deleted))
		if !accept {
			conflicts = append(conflicts, Conflict{FileID: e.FileID, HeadVersionID: cur.VersionID, Deleted: cur.Deleted})
			continue
		}
		overlay[e.FileID] = head{VersionID: e.NewVersionID, Deleted: e.Kind == KindDelete}
	}
	return conflicts
}

// recordTimeLocked is the time of the next record. A record is never older
// than the one before it, even when the clock steps back: the gateway's
// retention assumes record times do not decrease with seq. Called with s.mu
// held.
func (s *Store) recordTimeLocked() time.Time {
	at := s.now().UTC()
	if at.Before(s.lastTime) {
		at = s.lastTime
	}
	return at
}

// writeRecord appends line (record seq) to the last segment, starting a new
// one when there is none or the last one is full, and fsyncs it. A failed
// write is truncated off again. Called with s.mu held.
func (s *Store) writeRecord(seq uint64, line []byte) error {
	s.rotateLocked(seq)
	seg := &s.segs[len(s.segs)-1]
	if s.active == nil {
		if err := s.openActiveLocked(seg); err != nil {
			return err
		}
	}
	_, err := s.active.Write(line)
	if err == nil {
		err = syncFile(s.active)
	}
	if err != nil {
		// Undo the partial record so no later record shares its line.
		if terr := truncateFile(s.active, seg.size); terr != nil || syncFile(s.active) != nil {
			s.failed = true
		}
		return err
	}
	seg.markIfDue(seq, seg.size)
	seg.size += int64(len(line))
	return nil
}

// rotateLocked starts a new segment at seq when there is none or the last
// one is full, closing the active file first. Called with s.mu held.
func (s *Store) rotateLocked(seq uint64) {
	if n := len(s.segs); n > 0 && s.segs[n-1].size < segmentRotateBytes {
		return
	}
	if s.active != nil {
		_ = s.active.Close()
		s.active = nil
	}
	s.segs = append(s.segs, newSegment(seq, 0))
}

// openActiveLocked opens seg, the last segment, for appending as the active
// file. A segment it creates gets its name fsynced into the directory; one
// that could not be created and holds nothing is dropped again. Called with
// s.mu held.
func (s *Store) openActiveLocked(seg *segment) error {
	name := segmentPath(seg.first)
	_, statErr := s.root.Lstat(name)
	f, err := s.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_APPEND, fileMode)
	if err != nil {
		if errors.Is(statErr, fs.ErrNotExist) && seg.size == 0 {
			s.segs = s.segs[:len(s.segs)-1]
		}
		return err
	}
	if errors.Is(statErr, fs.ErrNotExist) {
		// Make the new segment's name durable before a record goes into
		// it; if that fails, drop the empty segment again.
		if err := syncDir(s.root, journalDir); err != nil {
			_ = f.Close()
			if seg.size == 0 {
				_ = s.root.Remove(name)
				s.segs = s.segs[:len(s.segs)-1]
			}
			return err
		}
	}
	s.active = f
	return nil
}

// Read returns the records with seq >= from, oldest first, at most limit
// of them (<= 0 or above MaxReadRecords means MaxReadRecords) and at most
// about maxReadBytes, plus the head seq. from 0 means the oldest retained
// record; a from before that is ErrTruncated.
func (s *Store) Read(from uint64, limit int) ([]Record, uint64, error) {
	if limit <= 0 || limit > MaxReadRecords {
		limit = MaxReadRecords
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, 0, ErrClosed
	}
	oldest := s.truncated + 1
	if from == 0 {
		from = oldest
	}
	if from < oldest {
		return nil, s.head, ErrTruncated
	}
	recs := []Record{}
	if from > s.head {
		return recs, s.head, nil
	}
	var bytesRead int
	err := s.forEach(from, func(rec *Record, n int) (bool, error) {
		recs = append(recs, *rec)
		bytesRead += n
		return len(recs) >= limit || bytesRead >= maxReadBytes, nil
	})
	if err != nil {
		return nil, s.head, err
	}
	return recs, s.head, nil
}

// Wait blocks until the head passes after, ctx ends (its error) or the store
// closes (ErrClosed). It does not hold the store's lock while it blocks.
func (s *Store) Wait(ctx context.Context, after uint64) error {
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return ErrClosed
		}
		if s.head > after {
			s.mu.Unlock()
			return nil
		}
		ch := s.notify
		s.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Compact truncates the journal through truncateThrough and drops the
// entries drop names from the records it keeps.
//   - truncateThrough 0 truncates nothing; otherwise it needs a checkpoint at
//     exactly that seq (ErrNoCheckpoint), and the checkpoints before it are
//     deleted too.
//   - A ref naming a file's current head is ErrDropHead. A ref whose entry
//     is not in the record (already dropped, or never there) is a no-op, so a
//     repeated Compact changes nothing; refs at or below the truncation seq
//     are ignored.
//   - A record whose entries were all dropped stays, empty.
//
// Rewritten segments replace the old ones atomically. Nothing changes when
// a check fails.
//
// The whole compaction, segment rewrites included, holds the area lock, so
// appends and reads wait for it. That is acceptable because compaction is
// what keeps the journal short: it runs at most hourly per area, and it
// rewrites only the segments that straddle the truncation seq or hold a
// dropped entry, each at most segmentRotateBytes long.
func (s *Store) Compact(truncateThrough uint64, drop []EntryRef) error {
	return s.compact(truncateThrough, drop, nil)
}

// CompactAtMarks is Compact for a compaction planned against the snapshot
// marks in p: once a mark below p.PlannedHead was put, re-put or promoted
// after the planning, it is refused with ErrMarksChanged and nothing
// changes. The check runs under the same lock as the compaction.
func (s *Store) CompactAtMarks(truncateThrough uint64, drop []EntryRef, p MarksPlan) error {
	return s.compact(truncateThrough, drop, &p)
}

func (s *Store) compact(truncateThrough uint64, drop []EntryRef, plan *MarksPlan) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if plan != nil && s.changedSinceLocked(*plan) {
		return ErrMarksChanged
	}
	if s.failed {
		return ErrJournalFailed
	}
	if truncateThrough > s.head {
		return fmt.Errorf("%w: truncation past the head", ErrInvalid)
	}
	if _, ok := s.ckpts[truncateThrough]; truncateThrough > 0 && !ok {
		return ErrNoCheckpoint
	}
	newT := max(s.truncated, truncateThrough)
	drops, err := s.checkDrops(newT, drop)
	if err != nil {
		return err
	}

	// heads.json first, so Open never needs a truncated record; then
	// meta.json, so Open finishes an interrupted truncation.
	if err := s.writeHeads(); err != nil {
		return err
	}
	if newT > s.truncated {
		if err := s.writeMeta(newT); err != nil {
			return err
		}
		s.truncated = newT
	}
	// The truncation took effect once meta.json was written, and a rewrite
	// that failed part-way left s.segs at the files in place: finish the
	// bookkeeping either way, then report the rewrite's error (e.g. a failed
	// directory fsync after every segment was replaced).
	err = s.rewriteSegments(newT, drops)
	if truncateThrough > 0 && s.truncated >= truncateThrough {
		s.removeCheckpointsBefore(truncateThrough)
	}
	s.recountSinceCheckpoint()
	return err
}

// checkDrops validates drop and returns the refs that name an entry still
// in the retained records, by seq; nil when none does. Called with s.mu
// held.
func (s *Store) checkDrops(truncated uint64, drop []EntryRef) (dropSet, error) {
	want, lo, hi, err := s.wantedDrops(truncated, drop)
	if err != nil || len(want) == 0 {
		return nil, err
	}
	found, err := s.findDrops(want, lo, hi)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	return found, nil
}

// wantedDrops validates drop and returns its refs above truncated, by seq,
// with the lowest and highest of their seqs. Called with s.mu held.
func (s *Store) wantedDrops(truncated uint64, drop []EntryRef) (want dropSet, lo, hi uint64, err error) {
	want = dropSet{}
	for _, r := range drop {
		if err := s.checkDropRef(r); err != nil {
			return nil, 0, 0, err
		}
		if r.Seq <= truncated {
			continue
		}
		want.add(r.Seq, entryKey{r.FileID, r.VersionID})
		if lo == 0 || r.Seq < lo {
			lo = r.Seq
		}
		hi = max(hi, r.Seq)
	}
	return want, lo, hi, nil
}

// checkDropRef rejects a malformed ref (ErrInvalid) and one naming a file's
// current head (ErrDropHead). Called with s.mu held.
func (s *Store) checkDropRef(r EntryRef) error {
	if r.Seq == 0 || r.Seq > s.head || !isLowerHex(r.FileID, 64) || !isLowerHex(r.VersionID, 32) {
		return fmt.Errorf("%w: entry ref", ErrInvalid)
	}
	if h, ok := s.heads[r.FileID]; ok && h.VersionID == r.VersionID {
		return ErrDropHead
	}
	return nil
}

// findDrops scans the records lo..hi and returns the wanted entries that are
// still in them, by seq. Called with s.mu held.
func (s *Store) findDrops(want dropSet, lo, hi uint64) (dropSet, error) {
	found := dropSet{}
	err := s.forEach(lo, func(rec *Record, _ int) (bool, error) {
		set := want[rec.Seq]
		if set == nil {
			return rec.Seq >= hi, nil
		}
		for i := range rec.Entries {
			if k := (entryKey{rec.Entries[i].FileID, rec.Entries[i].NewVersionID}); set[k] {
				found.add(rec.Seq, k)
			}
		}
		return rec.Seq >= hi, nil
	})
	return found, err
}

// add puts the entry k of record seq into d.
func (d dropSet) add(seq uint64, k entryKey) {
	if d[seq] == nil {
		d[seq] = map[entryKey]bool{}
	}
	d[seq][k] = true
}

// rewriteSegments removes the segments wholly at or below truncated and
// rewrites the one that straddles it (as a segment starting at
// truncated+1) and every one holding an entry of drops. Called with s.mu
// held; also by Open to finish an interrupted compaction.
func (s *Store) rewriteSegments(truncated uint64, drops dropSet) error {
	if s.active != nil {
		// Close before replacing: Windows cannot rename over an open file.
		_ = s.active.Close()
		s.active = nil
	}
	kept := make([]segment, 0, len(s.segs))
	for i := range s.segs {
		seg := s.segs[i]
		last := s.segmentLast(i)
		if last <= truncated {
			if err := s.root.Remove(segmentPath(seg.first)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				s.segs = append(kept, s.segs[i:]...)
				return err
			}
			continue
		}
		if seg.first > truncated && !hasDropIn(drops, seg.first, last) {
			kept = append(kept, seg)
			continue
		}
		nseg, err := s.rewriteSegment(&seg, truncated, drops)
		if err != nil {
			s.segs = append(kept, s.segs[i:]...)
			return err
		}
		kept = append(kept, nseg)
	}
	s.segs = kept
	return syncDir(s.root, journalDir)
}

// segmentLast is the seq of the last record of segment i: the one before the
// next segment's first, or the head for the last segment. Called with s.mu
// held.
func (s *Store) segmentLast(i int) uint64 {
	if i+1 < len(s.segs) {
		return s.segs[i+1].first - 1
	}
	return s.head
}

func hasDropIn(drops dropSet, first, last uint64) bool {
	for seq := range drops {
		if seq >= first && seq <= last {
			return true
		}
	}
	return false
}

// rewriteSegment writes seg's records after truncated, without the dropped
// entries, to a temp file and renames it into place as the segment starting
// at max(seg.first, truncated+1). The old file goes when the name changed;
// if that removal fails, Open discards the old file as wholly truncated.
func (s *Store) rewriteSegment(seg *segment, truncated uint64, drops dropSet) (segment, error) {
	first := max(seg.first, truncated+1)
	nseg := newSegment(first, 0)
	tmp, err := tempName(journalDir, segmentName(first))
	if err != nil {
		return segment{}, err
	}
	f, err := s.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return segment{}, err
	}
	w := bufio.NewWriter(f)
	err = s.copyRetained(w, seg, &nseg, truncated, drops)
	if err == nil {
		err = w.Flush()
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = s.root.Rename(tmp, segmentPath(first))
	}
	if err != nil {
		_ = s.root.Remove(tmp)
		return segment{}, err
	}
	if first != seg.first {
		_ = s.root.Remove(segmentPath(seg.first))
	}
	return nseg, nil
}

// copyRetained writes to w seg's records after truncated, without the
// entries of drops, as the records of nseg, whose size and marks it
// advances.
func (s *Store) copyRetained(w io.Writer, seg, nseg *segment, truncated uint64, drops dropSet) error {
	return s.scanSegment(seg, seg.marks[0], func(rec *Record, _ int) (bool, error) {
		if rec.Seq <= truncated {
			return false, nil
		}
		dropEntries(rec, drops[rec.Seq])
		line, err := json.Marshal(rec)
		if err != nil {
			return true, err
		}
		line = append(line, '\n')
		nseg.markIfDue(rec.Seq, nseg.size)
		nseg.size += int64(len(line))
		_, err = w.Write(line)
		return false, err
	})
}

// dropEntries removes the entries of set (nil: none) from rec.
func dropEntries(rec *Record, set map[entryKey]bool) {
	if set == nil {
		return
	}
	keep := make([]Entry, 0, len(rec.Entries))
	for i := range rec.Entries {
		if !set[entryKey{rec.Entries[i].FileID, rec.Entries[i].NewVersionID}] {
			keep = append(keep, rec.Entries[i])
		}
	}
	rec.Entries = keep
}

// forEach calls fn for each record with seq >= from, in order, until fn
// stops it or the head is reached. Called with s.mu held.
func (s *Store) forEach(from uint64, fn func(rec *Record, n int) (bool, error)) error {
	for i := s.segmentFor(from); i < len(s.segs); i++ {
		seg := &s.segs[i]
		m := seg.markFor(from)
		stopped := false
		last := m.seq - 1
		err := s.scanSegment(seg, m, func(rec *Record, n int) (bool, error) {
			last = rec.Seq
			if rec.Seq < from {
				return false, nil
			}
			stop, err := fn(rec, n)
			stopped = stop
			return stop, err
		})
		if err != nil || stopped {
			return err
		}
		if last != s.segmentLast(i) {
			return fmt.Errorf("%w: journal segment ends early", ErrCorrupt)
		}
	}
	return nil
}

// segmentFor returns the index of the last segment starting at or before
// from (0 when none does). Called with s.mu held.
func (s *Store) segmentFor(from uint64) int {
	i, _ := slices.BinarySearchFunc(s.segs, from, func(seg segment, seq uint64) int {
		switch {
		case seg.first > seq:
			return 1
		case seg.first < seq:
			return -1
		}
		return 0
	})
	if i == len(s.segs) || s.segs[i].first > from {
		i-- // the last segment starting at or before from
	}
	return max(i, 0)
}

// scanSegment reads seg's records from mark m up to seg.size, checking that
// seqs are gapless, and calls fn for each until it stops. It extends seg's
// marks as it passes new mark seqs.
func (s *Store) scanSegment(seg *segment, m mark, fn func(rec *Record, n int) (bool, error)) error {
	f, err := s.root.Open(segmentPath(seg.first))
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(m.off, io.SeekStart); err != nil {
		return err
	}
	rd := bufio.NewReaderSize(io.LimitReader(f, seg.size-m.off), 64<<10)
	off, seq := m.off, m.seq
	for off < seg.size {
		line, err := rd.ReadBytes('\n')
		if err != nil {
			return fmt.Errorf("%w: journal record cut short", ErrCorrupt)
		}
		var rec Record
		if json.Unmarshal(line, &rec) != nil || rec.Seq != seq {
			return fmt.Errorf("%w: journal record", ErrCorrupt)
		}
		seg.markIfDue(seq, off)
		off += int64(len(line))
		seq++
		stop, err := fn(&rec, len(line))
		if err != nil || stop {
			return err
		}
	}
	return nil
}

// loadJournal lists the segments, repairs a torn final line, finishes an
// interrupted truncation, and loads the heads index.
func (s *Store) loadJournal() error {
	if err := s.sweepTemps(journalDir); err != nil {
		return err
	}
	names, err := sortedNames(s.root, journalDir)
	if err != nil {
		return err
	}
	for _, name := range names {
		if first, ok := parseSegmentName(name); ok {
			s.segs = append(s.segs, newSegment(first, 0))
		}
	}
	// Zero-padded names sort numerically.
	if err := s.loadHead(); err != nil {
		return err
	}
	if err := s.rewriteSegments(s.truncated, nil); err != nil {
		return err
	}
	if len(s.segs) > 0 && s.segs[0].first != s.truncated+1 {
		return fmt.Errorf("%w: journal has a gap", ErrCorrupt)
	}
	if err := s.loadHeads(); err != nil {
		return err
	}
	return s.loadLastTime()
}

// parseSegmentName returns the first seq a segment file name carries; ok is
// false for any other name.
func parseSegmentName(name string) (first uint64, ok bool) {
	digits, ok := strings.CutSuffix(name, segmentExt)
	if !ok || len(digits) != 20 {
		return 0, false
	}
	first, err := strconv.ParseUint(digits, 10, 64)
	if err != nil || first == 0 {
		return 0, false
	}
	return first, true
}

// loadHead sets the head: it repairs the last segment's tail and checks the
// segments' continuity; without segments the head is the truncation seq.
func (s *Store) loadHead() error {
	s.head = s.truncated
	n := len(s.segs)
	if n == 0 {
		return nil
	}
	last, err := s.recoverTail(&s.segs[n-1])
	if err != nil {
		return err
	}
	s.head = max(last, s.truncated)
	return s.checkContinuity()
}

// loadLastTime reads the newest record's time, the floor for the next
// record's. A journal truncated through its head has no record left, and
// the floor stays zero until the next append.
func (s *Store) loadLastTime() error {
	if s.head <= s.truncated {
		return nil
	}
	return s.forEach(s.head, func(rec *Record, _ int) (bool, error) {
		s.lastTime = rec.Time.UTC()
		return true, nil
	})
}

// checkContinuity sizes the segments before the last one (complete when
// the next one started) and checks that each starts with its first seq and
// ends right before the next one starts. The one overlap allowed is what an
// interrupted compaction leaves: a segment straddling the truncation seq
// beside its rewrite, which starts at truncation seq + 1 (rewriteSegments
// then removes it). Anything else is ErrCorrupt.
func (s *Store) checkContinuity() error {
	for i := range s.segs[:len(s.segs)-1] {
		seg := &s.segs[i]
		fi, err := s.root.Lstat(segmentPath(seg.first))
		if err != nil {
			return err
		}
		seg.size = fi.Size()
		lo, hi, err := s.segmentBounds(seg)
		if err != nil {
			return err
		}
		next := s.segs[i+1].first
		leftover := next == s.truncated+1 && seg.first <= s.truncated && hi >= next
		if lo != seg.first || (hi+1 != next && !leftover) {
			return fmt.Errorf("%w: journal segments are not contiguous", ErrCorrupt)
		}
	}
	return nil
}

// segmentBounds reads the seqs of seg's first and last records from the
// ends of the file, without scanning it (seg.first, seg.first-1 for an
// empty segment).
func (s *Store) segmentBounds(seg *segment) (lo, hi uint64, err error) {
	if seg.size == 0 {
		return seg.first, seg.first - 1, nil
	}
	f, err := s.root.Open(segmentPath(seg.first))
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	head := make([]byte, 64)
	n, err := f.ReadAt(head, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, 0, err
	}
	lo, ok := lineSeq(head[:n])
	if !ok {
		return 0, 0, fmt.Errorf("%w: journal record", ErrCorrupt)
	}
	// The file ends with a newline; the last line starts after the one
	// before it.
	buf := make([]byte, 64<<10)
	if _, err := f.ReadAt(buf[:1], seg.size-1); err != nil {
		return 0, 0, err
	}
	if buf[0] != '\n' {
		return 0, 0, fmt.Errorf("%w: journal segment cut short", ErrCorrupt)
	}
	start := int64(0)
	for pos := seg.size - 1; pos > 0; {
		k := min(int64(len(buf)), pos)
		if _, err := f.ReadAt(buf[:k], pos-k); err != nil {
			return 0, 0, err
		}
		if j := bytes.LastIndexByte(buf[:k], '\n'); j >= 0 {
			start = pos - k + int64(j) + 1
			break
		}
		pos -= k
	}
	n, err = f.ReadAt(head, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, 0, err
	}
	hi, ok = lineSeq(head[:n])
	if !ok {
		return 0, 0, fmt.Errorf("%w: journal record", ErrCorrupt)
	}
	return lo, hi, nil
}

// lineSeq parses the seq a record line starts with: json.Marshal writes
// Record's fields in order, so every line starts with {"seq":N,.
func lineSeq(b []byte) (uint64, bool) {
	rest, ok := bytes.CutPrefix(b, []byte(`{"seq":`))
	if !ok {
		return 0, false
	}
	digits, _, ok := bytes.Cut(rest, []byte(","))
	if !ok {
		return 0, false
	}
	seq, err := strconv.ParseUint(string(digits), 10, 64)
	return seq, err == nil && seq > 0
}

// recoverTail scans the last segment and truncates whatever follows its
// last good record: a torn final line (what a crash during an append
// leaves), that is an unterminated or an unparseable one. A bad line before
// another line, and a complete record out of sequence, are ErrCorrupt. It returns the
// last good seq (seg.first-1 for an empty segment).
func (s *Store) recoverTail(seg *segment) (uint64, error) {
	name := segmentPath(seg.first)
	f, err := s.root.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	off, seq, torn, err := scanTail(bufio.NewReaderSize(f, 64<<10), seg)
	if err != nil {
		return 0, err
	}
	if torn {
		if err := f.Truncate(off); err != nil {
			return 0, err
		}
		if err := f.Sync(); err != nil {
			return 0, err
		}
	}
	seg.size = off
	return seq - 1, nil
}

// scanTail reads seg's records from rd up to the first line that is not the
// next good record, extending seg's marks. It returns the offset after the
// last good record, the seq the next record would have, and whether a torn
// final line follows (to be truncated); a bad line that is not torn is
// ErrCorrupt.
func scanTail(rd *bufio.Reader, seg *segment) (off int64, seq uint64, torn bool, err error) {
	seq = seg.first
	for {
		line, rerr := rd.ReadBytes('\n')
		if len(line) == 0 && errors.Is(rerr, io.EOF) {
			return off, seq, false, nil
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return 0, 0, false, rerr
		}
		good, err := judgeTailLine(rd, line, rerr == nil, seq)
		if err != nil {
			return 0, 0, false, err
		}
		if !good {
			return off, seq, true, nil
		}
		seg.markIfDue(seq, off)
		off += int64(len(line))
		seq++
	}
}

// judgeTailLine classifies a line of the last segment, read up to its
// newline (complete) or up to EOF: good when it is the record want, an
// ErrCorrupt error when it cannot be a torn append, else torn (good false,
// no error).
func judgeTailLine(rd *bufio.Reader, line []byte, complete bool, want uint64) (good bool, err error) {
	var rec Record
	parsed := json.Unmarshal(line, &rec) == nil
	switch {
	case complete && parsed && rec.Seq == want:
		return true, nil
	case complete && parsed:
		// A complete record with the wrong seq is no torn append.
		return false, fmt.Errorf("%w: journal record out of sequence", ErrCorrupt)
	case complete && !atEOF(rd):
		// An unterminated or unparseable line: torn only when it is the
		// final one.
		return false, fmt.Errorf("%w: journal record", ErrCorrupt)
	}
	return false, nil
}

// atEOF reports whether rd has nothing left to read.
func atEOF(rd *bufio.Reader) bool {
	_, err := rd.Peek(1)
	return errors.Is(err, io.EOF)
}

// loadHeads loads heads.json and replays the records after its seq; it also
// counts the entries since the newest checkpoint. Without a usable
// heads.json the heads are rebuilt from seq 1, which needs an untruncated
// journal.
func (s *Store) loadHeads() error {
	var doc headsDoc
	raw, err := s.root.ReadFile(headsFile)
	switch {
	case err == nil && json.Unmarshal(raw, &doc) == nil && doc.Seq >= s.truncated && doc.Seq <= s.head:
		if doc.Heads != nil {
			s.heads = doc.Heads
		}
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return err
	case s.truncated > 0:
		return fmt.Errorf("%w: heads.json missing or unusable after truncation", ErrCorrupt)
	default:
		doc.Seq = 0
	}
	since := max(s.ckptSeq, s.truncated)
	s.entriesSinceCkpt = 0
	from := min(doc.Seq, since) + 1
	if from > s.head {
		return nil
	}
	err = s.forEach(from, func(rec *Record, _ int) (bool, error) {
		if rec.Seq > doc.Seq {
			for _, e := range rec.Entries {
				s.heads[e.FileID] = head{VersionID: e.NewVersionID, Deleted: e.Kind == KindDelete}
			}
		}
		if rec.Seq > since {
			s.entriesSinceCkpt += int64(len(rec.Entries))
		}
		return false, nil
	})
	if err != nil {
		return err
	}
	s.sinceHeads = int(s.head - doc.Seq)
	return nil
}

// writeHeads snapshots the heads index as of the head. Called with s.mu
// held.
func (s *Store) writeHeads() error {
	raw, err := json.Marshal(headsDoc{Seq: s.head, Heads: s.heads})
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.root, ".", headsFile, raw); err != nil {
		return err
	}
	s.sinceHeads = 0
	return nil
}

// recountSinceCheckpoint recounts the entries after the newest checkpoint
// (or the truncation point). Best effort: on a read error the count stays.
// Called with s.mu held.
func (s *Store) recountSinceCheckpoint() {
	since := max(s.ckptSeq, s.truncated)
	var n int64
	if since < s.head {
		err := s.forEach(since+1, func(rec *Record, _ int) (bool, error) {
			n += int64(len(rec.Entries))
			return false, nil
		})
		if err != nil {
			return
		}
	}
	s.entriesSinceCkpt = n
}
