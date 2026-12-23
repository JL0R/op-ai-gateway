// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"context"
	"errors"
	"fmt"
	"math"
	"op-ai-gateway/internal/areacrypt"
	"sort"
	"time"
)

// Retention says which past states of an area compaction keeps: every
// state younger than All, the last state of each UTC hour younger than
// Hourly, and the last state of each UTC day younger than Daily.
type Retention struct{ All, Hourly, Daily time.Duration }

// DefaultRetention keeps everything for 24 h, then hourly for 7 days, then
// daily for 30 days.
var DefaultRetention = Retention{All: 24 * time.Hour, Hourly: 7 * 24 * time.Hour, Daily: 30 * 24 * time.Hour}

// gcGrace is how long before a compaction job's start a chunk must have
// been last touched (stored, or found by a missing check) to be deleted.
// A writer re-runs its missing check when 30 min passed since the last one,
// so every chunk a pending write relies on was touched within the grace.
const gcGrace = time.Hour

// compactDropBatch bounds the drops of one compact request: about 130 bytes
// of JSON each, well within the listener's 16 MiB body.
const compactDropBatch = 50_000

// RecordTime is a journal record's seq and the storage server's time of it.
type RecordTime struct {
	Seq  uint64
	Time time.Time
}

// CompactResult reports one compaction: the area's checkpoint afterwards,
// the journal entries dropped, and the chunks the GC deleted or kept
// because they were touched within the grace.
type CompactResult struct {
	CheckpointSeq                             uint64
	DroppedEntries, DeletedChunks, KeptRecent int
}

// RetainedSeqs returns, ascending, the journal states retention keeps:
// head; every seq with a time at or after now − All; the greatest seq of
// each UTC hour in the hourly band, below now − All; the greatest seq of
// each UTC day among its records in the daily band; and the base state,
// the greatest seq before the daily band. The base state is the one that
// was current when the daily band starts: a file written 40 days ago and
// overwritten a minute ago has no other record of its previous version
// inside the bands, yet that version was live until a minute ago.
//
// Both band edges below All are aligned. An hour belongs entirely to the
// hourly band when it starts at or after the start of the hour holding
// now − Hourly, and entirely to the daily band otherwise; a day belongs to
// the daily band iff it starts at or after the start of the UTC day
// holding now − Daily. Cutting an hour (a day) would let its early records
// join their day's daily part (the base state), whose greatest seq could
// then be a record that was not the greatest of its hour (day) a moment
// before: a seq that left R would come back, after compaction may have
// dropped it. Aligned, R is monotone: once a seq is not in R, it never is
// again at a later now. When the daily band's first day leaves it, the new
// base state is that day's greatest seq, which was its representative.
// (The edge at now − All needs no alignment: leaving the All band only
// narrows.) Monotonicity assumes record times do not decrease with seq;
// the storage server's journal clamps them so.
func RetainedSeqs(records []RecordTime, head uint64, now time.Time, r Retention) []uint64 {
	allFrom := now.Add(-r.All)
	hourFrom := now.Add(-r.Hourly).UTC().Truncate(time.Hour)
	dayFrom := now.Add(-r.Daily).UTC().Truncate(24 * time.Hour)
	keep := map[uint64]bool{head: true}
	hours, days := map[time.Time]uint64{}, map[time.Time]uint64{}
	var base uint64
	hasBase := false
	for _, rec := range records {
		ts := rec.Time.UTC()
		switch {
		case !ts.Before(allFrom):
			keep[rec.Seq] = true
		case !ts.Truncate(time.Hour).Before(hourFrom):
			// Truncate counts from the zero time, a UTC midnight, so hours
			// and days are UTC ones.
			h := ts.Truncate(time.Hour)
			hours[h] = max(hours[h], rec.Seq)
		case !ts.Truncate(24 * time.Hour).Before(dayFrom):
			d := ts.Truncate(24 * time.Hour)
			days[d] = max(days[d], rec.Seq)
		default:
			base, hasBase = max(base, rec.Seq), true
		}
	}
	if hasBase {
		keep[base] = true
	}
	for _, s := range hours {
		keep[s] = true
	}
	for _, s := range days {
		keep[s] = true
	}
	out := make([]uint64, 0, len(keep))
	for s := range keep {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// retainedBetween reports whether some seq of retained (ascending) lies in
// [s, next).
func retainedBetween(retained []uint64, s, next uint64) bool {
	i := sort.Search(len(retained), func(i int) bool { return retained[i] >= s })
	return i < len(retained) && retained[i] < next
}

// compactPlan is what one read of an area decided.
type compactPlan struct {
	// empty: the area has no journal record and no checkpoint.
	empty  bool
	c0, r0 uint64
	// checkpoint is the sealed tree at r0, set only when r0 > c0.
	checkpoint []byte
	drops      []entryRef
	keep       map[string]struct{}
}

// pendingEntry is the newest entry of a file seen so far; whether it is
// retained is decided when the file's next entry (or the end) shows up.
type pendingEntry struct {
	seq     uint64
	version string
	chunks  []string
}

// Compact compacts an area's journal and collects its chunk garbage:
//
//  1. It loads the latest checkpoint c0 and reads the journal to its head
//     H. An area with an empty journal and no checkpoint (H = 0) has
//     nothing to compact.
//  2. It computes the retained seqs R (RetainedSeqs at now) over the
//     journal's records and, when c0 > 0, the checkpoint's state c0 at the
//     time its record was written (the checkpoint carries it, since the
//     record itself is truncated). r0 = min(R).
//  3. When r0 > c0 it stores the checkpoint of the tree at r0. When r0 =
//     c0, the checkpoint stays (R3). r0 < c0 is refused: the server serves
//     only its newest checkpoint, so a retained state below it could not be
//     kept.
//  4. An entry at seq s whose file's next entry is at n (or none) is
//     retained iff some r in R has s <= r < n; so every tree at a seq of R
//     replays to the same state afterwards.
//  5. It truncates the journal through r0 (only when it stored that
//     checkpoint; else nothing) and drops the entries in (r0, H] that are
//     not retained.
//  6. Only once that succeeded, it deletes the stored chunks that neither
//     the tree at r0 nor a retained entry references and that the storage
//     server has not seen touched since an hour before the job.
//
// It never holds the journal: it reads it twice. In memory are the trees,
// the keep set, the record times, the newest entry of every file (about the
// size of the tree at the head), the drops and the sealed checkpoint.
func (c *Client) Compact(ctx context.Context, areaID string, now time.Time, r Retention) (CompactResult, error) {
	jobStart := c.o.Now()
	acc, err := c.resolve(ctx, areaID)
	if err != nil {
		return CompactResult{}, err
	}
	tp := newTransport(acc, c.o.HTTP(acc.Target))
	var plan *compactPlan
	for range maxLoadAttempts {
		plan, err = planCompaction(ctx, tp, acc.Keys, now, r)
		if !errors.Is(err, errTruncated) {
			break
		}
	}
	switch {
	case errors.Is(err, errTruncated):
		return CompactResult{}, fmt.Errorf("%w: journal keeps moving past the checkpoint", ErrUnavailable)
	case err != nil:
		return CompactResult{}, err
	case plan.empty:
		return CompactResult{}, nil
	}

	res := CompactResult{CheckpointSeq: plan.c0}
	var truncate uint64
	if plan.checkpoint != nil {
		if err := tp.putCheckpoint(ctx, plan.r0, plan.checkpoint); err != nil {
			return res, err
		}
		truncate, res.CheckpointSeq = plan.r0, plan.r0
	}
	// At least one request, the first one carrying the truncation; drops
	// are idempotent, so a batch that fails can be sent again next time.
	for i := 0; i == 0 || i < len(plan.drops); i += compactDropBatch {
		if err := tp.compact(ctx, truncate, plan.drops[i:min(i+compactDropBatch, len(plan.drops))]); err != nil {
			return res, err
		}
		truncate = 0
	}
	res.DroppedEntries = len(plan.drops)

	res.DeletedChunks, res.KeptRecent, err = c.collectGarbage(ctx, tp, plan.keep, jobStart)
	return res, err
}

// planCompaction reads the area once: the checkpoint, then the journal
// twice (record times for the retention, then the entries).
func planCompaction(ctx context.Context, tp *transport, k *areacrypt.Keys, now time.Time, r Retention) (*compactPlan, error) {
	base := newTree()
	c0, sealed, err := tp.latestCheckpoint(ctx)
	switch {
	case errors.Is(err, errNoCheckpoint):
		c0 = 0
	case err != nil:
		return nil, err
	default:
		if base, err = openCheckpoint(k, c0, sealed); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
	}

	// The checkpoint's state takes part in retention with its record's
	// time. A checkpoint without it cannot be placed: refuse, never guess.
	var times []RecordTime
	if c0 > 0 {
		if base.time.IsZero() {
			return nil, fmt.Errorf("%w: checkpoint carries no record time", ErrUnavailable)
		}
		times = append(times, RecordTime{Seq: c0, Time: base.time})
	}
	head, err := scanJournal(ctx, tp, c0, toHead, func(rec *wireRecord) error {
		times = append(times, RecordTime{Seq: rec.Seq, Time: rec.Time})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if head == 0 {
		return &compactPlan{empty: true}, nil
	}
	retained := RetainedSeqs(times, head, now, r)
	times = nil
	p := &compactPlan{c0: c0, r0: retained[0], keep: map[string]struct{}{}}
	if p.r0 < c0 {
		// Only when the journal below c0 is still there (another writer's
		// checkpoint, or a compact that failed after its checkpoint was
		// stored) and a state in it is retained. Its base checkpoint is not
		// served any more, so it cannot be kept: change nothing.
		return nil, fmt.Errorf("%w: a retained state lies below the latest checkpoint", ErrUnavailable)
	}

	// The tree at r0 is the base of every retained state. When r0 > c0 it
	// becomes the new checkpoint and the journal through r0 goes; when
	// r0 = c0 it is c0's tree and nothing is truncated. Either way an entry
	// at or below r0 is in that tree when still live at r0, and no retained
	// state needs it otherwise.
	truncating := p.r0 > c0
	tr := base
	if !truncating {
		keepTree(p.keep, base)
		tr = nil
	}
	pending := map[string]pendingEntry{}
	decide := func(fileID string, e pendingEntry, next uint64) {
		switch {
		case e.seq <= p.r0:
		case !retainedBetween(retained, e.seq, next):
			p.drops = append(p.drops, entryRef{Seq: e.seq, FileID: fileID, VersionID: e.version})
		default:
			for _, id := range e.chunks {
				p.keep[id] = struct{}{}
			}
		}
	}
	// Bound to the head R was computed for: a record appended since then
	// is not decided against an R that does not know it.
	_, err = scanJournal(ctx, tp, c0, head, func(rec *wireRecord) error {
		if tr != nil && rec.Seq > tr.seq {
			if err := tr.apply(k, rec); err != nil {
				return fmt.Errorf("%w: %w", ErrUnavailable, err)
			}
			if rec.Seq == p.r0 {
				sealed, err := sealCheckpoint(k, tr)
				if err != nil {
					return err
				}
				p.checkpoint = sealed
				keepTree(p.keep, tr)
				tr = nil
			}
		}
		for i := range rec.Entries {
			e := &rec.Entries[i]
			var chunks []string
			if rec.Seq > p.r0 {
				var err error
				if chunks, err = entryChunks(k, e); err != nil {
					return fmt.Errorf("%w: %w", ErrUnavailable, err)
				}
			}
			if prev, ok := pending[e.FileID]; ok {
				decide(e.FileID, prev, rec.Seq)
			}
			pending[e.FileID] = pendingEntry{seq: rec.Seq, version: e.NewVersionID, chunks: chunks}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if truncating && p.checkpoint == nil {
		return nil, fmt.Errorf("%w: journal ended before the retained seq", ErrUnavailable)
	}
	for id, e := range pending {
		decide(id, e, math.MaxUint64)
	}
	sort.Slice(p.drops, func(i, j int) bool { return p.drops[i].Seq < p.drops[j].Seq })
	return p, nil
}

// toHead makes scanJournal read to the head its first page reports.
const toHead = math.MaxUint64

// scanJournal calls fn for every record from the oldest retained one up to
// upTo (toHead: the head the first page reports) and returns that head. The
// journal must reach back to c0+1 (else it was truncated past the
// checkpoint read before: errTruncated) and be gapless.
func scanJournal(ctx context.Context, tp *transport, c0, upTo uint64, fn func(*wireRecord) error) (uint64, error) {
	var from, last uint64 // from 0 is the oldest retained record
	for {
		page, err := tp.readJournal(ctx, from)
		if err != nil {
			return 0, err
		}
		if upTo == toHead {
			upTo = page.HeadSeq
		}
		for i := range page.Records {
			rec := &page.Records[i]
			switch {
			case last == 0 && rec.Seq > c0+1:
				return 0, errTruncated
			case last != 0 && rec.Seq != last+1:
				return 0, fmt.Errorf("%w: journal record out of sequence", ErrUnavailable)
			case rec.Seq > upTo:
				return upTo, nil
			}
			if err := fn(rec); err != nil {
				return 0, err
			}
			last = rec.Seq
		}
		if last >= upTo {
			return upTo, nil
		}
		if len(page.Records) == 0 {
			if last == 0 && upTo <= c0 {
				return c0, nil // nothing after the checkpoint
			}
			if last == 0 {
				return 0, errTruncated
			}
			return 0, fmt.Errorf("%w: journal ended before its head", ErrUnavailable)
		}
		from = last + 1
	}
}

// keepTree adds the chunks of every file of t to keep.
func keepTree(keep map[string]struct{}, t *tree) {
	for _, e := range t.nodes {
		for _, id := range e.node.Chunks {
			keep[id] = struct{}{}
		}
	}
}

// entryChunks returns the chunk ids a journal entry references.
func entryChunks(k *areacrypt.Keys, e *wireEntry) ([]string, error) {
	switch e.Kind {
	case kindPut:
		plain, err := k.OpenEntry(e.FileID, e.NewVersionID, e.Payload)
		if err != nil {
			return nil, errPayload
		}
		n, err := decodePut(k, e.FileID, e.NewVersionID, plain)
		return n.Chunks, err
	case kindDelete:
		return nil, nil
	}
	return nil, errPayload
}

// collectGarbage pages through the stored chunks and asks the storage
// server to delete those outside keep that were not touched within the
// grace.
//
// The cutoff is "an hour before the job started", but measured on the
// storage server's clock: that clock stamped the chunks' mtimes, and the
// server takes a grace in seconds, not a time, and computes its cutoff at
// request time. So every delete request sends grace_seconds = 3600 plus the
// seconds elapsed since the job started (rounded up): the cutoff, the
// server's now minus that grace, stays at or before the job's start minus
// 1 h on the server's clock however long the job runs, and a chunk a writer
// refreshed with a missing check shortly before the job started survives.
func (c *Client) collectGarbage(ctx context.Context, tp *transport, keep map[string]struct{}, jobStart time.Time) (deleted, kept int, err error) {
	after := ""
	for {
		page, err := tp.listChunks(ctx, after)
		if err != nil {
			return deleted, kept, err
		}
		var ids []string
		for _, ch := range page.Chunks {
			if _, ok := keep[ch.ID]; !ok && isLowerHex(ch.ID, chunkIDLen) {
				ids = append(ids, ch.ID)
			}
		}
		for len(ids) > 0 {
			n := min(len(ids), maxIDs)
			out, err := tp.deleteChunks(ctx, ids[:n], graceSeconds(jobStart, c.o.Now()))
			if err != nil {
				return deleted, kept, err
			}
			deleted += out.Deleted
			kept += out.KeptRecent
			ids = ids[n:]
		}
		switch {
		case page.Next == "":
			return deleted, kept, nil
		case page.Next <= after:
			return deleted, kept, fmt.Errorf("%w: chunk listing does not advance", ErrUnavailable)
		}
		after = page.Next
	}
}

// graceSeconds is the GC grace of a delete request sent at now by a job
// that started at jobStart: gcGrace plus the elapsed seconds, rounded up.
func graceSeconds(jobStart, now time.Time) int64 {
	elapsed := max(now.Sub(jobStart), 0)
	return int64(gcGrace/time.Second) + int64(math.Ceil(elapsed.Seconds()))
}

// Purge removes an area and all its data from its storage server. An area
// the server already purged counts as purged. Any cached tree of the area
// is dropped.
func (c *Client) Purge(ctx context.Context, acc Access) error {
	if acc.AreaID == "" {
		return fmt.Errorf("%w: area access is incomplete", ErrUnavailable)
	}
	c.mu.Lock()
	if st := c.states[acc.AreaID]; st != nil {
		c.dropLocked(st)
	}
	c.mu.Unlock()
	return newTransport(acc, c.o.HTTP(acc.Target)).purge(ctx)
}
