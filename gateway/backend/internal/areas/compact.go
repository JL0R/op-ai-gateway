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
	// rank orders the candidates of one hourly or daily band slot before
	// their seq: a mark's consistency (markRank); 0 for journal records.
	rank int
}

// markRank is how clean a mark's state is: clean > restored > paused >
// torn. A band slot keeps its cleanest mark, the newest among equals.
func markRank(state string) int {
	switch state {
	case MarkClean:
		return 4
	case MarkRestored:
		return 3
	case MarkPaused:
		return 2
	case MarkTorn:
		return 1
	}
	return 0
}

// better reports whether a is the better representative of a band slot
// than b: the higher rank, then the newer (higher) seq. It is a total order,
// so the slot of a day keeps one of its hours' representatives and R stays
// monotone.
func better(a, b RecordTime) bool {
	if a.rank != b.rank {
		return a.rank > b.rank
	}
	return a.Seq > b.Seq
}

// CompactResult reports one compaction: the area's checkpoint afterwards,
// the journal entries dropped, the auto snapshot marks deleted as outside
// the retention (the conditional deletes sent: one whose mark was promoted
// or replaced since the plan left it alone but is counted), and the chunks
// the GC deleted or kept because they were touched within the grace.
type CompactResult struct {
	CheckpointSeq                             uint64
	DroppedEntries, DeletedChunks, KeptRecent int
	DeletedMarks                              int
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
	return retained(records, head, now, r, true)
}

// RetainedMarks returns, ascending, the journal states retention keeps in
// an area with snapshot marks (volumes, state areas): there the marks plus
// the head are the only candidates, instead of every record. It keeps head,
// every named mark, and the auto marks RetainedSeqs would keep among the
// auto marks by their mark times, without a base state: an auto mark older
// than the daily band is outside the retention. An hourly or daily slot keeps
// its cleanest auto mark (clean > restored > paused > torn), the newest among
// equals, where RetainedSeqs keeps a slot's newest record. Like RetainedSeqs it is
// monotone for marks stamped at their put time, which the storage server
// does.
func RetainedMarks(marks []Mark, head uint64, now time.Time, r Retention) []uint64 {
	var auto []RecordTime
	var named []uint64
	for _, m := range marks {
		if m.Kind == MarkNamed {
			named = append(named, m.Seq)
			continue
		}
		auto = append(auto, RecordTime{Seq: m.Seq, Time: m.Time, rank: markRank(m.State)})
	}
	return mergeSeqs(retained(auto, head, now, r, false), named)
}

// mergeSeqs returns the ascending union of the ascending a and extra.
func mergeSeqs(a, extra []uint64) []uint64 {
	set := map[uint64]bool{}
	for _, s := range a {
		set[s] = true
	}
	for _, s := range extra {
		set[s] = true
	}
	out := make([]uint64, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// retained is RetainedSeqs; withBase adds the base state.
func retained(records []RecordTime, head uint64, now time.Time, r Retention, withBase bool) []uint64 {
	allFrom := now.Add(-r.All)
	hourFrom := now.Add(-r.Hourly).UTC().Truncate(time.Hour)
	dayFrom := now.Add(-r.Daily).UTC().Truncate(24 * time.Hour)
	keep := map[uint64]bool{head: true}
	hours, days := map[time.Time]RecordTime{}, map[time.Time]RecordTime{}
	pick := func(slots map[time.Time]RecordTime, at time.Time, rec RecordTime) {
		if cur, ok := slots[at]; !ok || better(rec, cur) {
			slots[at] = rec
		}
	}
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
			pick(hours, ts.Truncate(time.Hour), rec)
		case !ts.Truncate(24 * time.Hour).Before(dayFrom):
			pick(days, ts.Truncate(24*time.Hour), rec)
		default:
			base, hasBase = max(base, rec.Seq), true
		}
	}
	if hasBase && withBase {
		keep[base] = true
	}
	for _, rec := range hours {
		keep[rec.Seq] = true
	}
	for _, rec := range days {
		keep[rec.Seq] = true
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
	// staleMarks are the auto snapshot marks outside the retention, deleted
	// once the journal compaction succeeded (each only while unchanged).
	staleMarks []Mark
	// marks is the marks generation the plan read and the head it read
	// (nil: a shared area, or a storage server that predates marks). The
	// checkpoint and every compact request carry it: once a mark below that
	// head was put, re-put or promoted, the storage server refuses them and
	// the compaction plans again.
	marks *marksPlan
}

// marksPlan is the precondition of a compaction step on an exclusive area:
// no mark below head newer than generation gen.
type marksPlan struct {
	gen, head uint64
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
//     record itself is truncated). An exclusive area with snapshot marks
//     computes R over its marks instead (RetainedMarks: the head, every
//     named mark, the auto marks the retention keeps). r0 = min(R). A
//     shared area's marks (none should exist: the storage server refuses
//     them) are ignored.
//  3. When r0 > c0 it stores the checkpoint of the tree at r0. When r0 =
//     c0, the checkpoint stays (R3). r0 < c0 is refused: the server serves
//     only its newest checkpoint, so a retained state below it could not be
//     kept.
//  4. An entry at seq s whose file's next entry is at n (or none) is
//     retained iff some r in R has s <= r < n; so every tree at a seq of R
//     replays to the same state afterwards.
//  5. It truncates the journal through r0 (only when it stored that
//     checkpoint; else nothing) and drops the entries in (r0, H] that are
//     not retained. On an exclusive area the checkpoint and each compact
//     request carry the marks generation and head the plan read: a mark
//     below that head put, re-put or promoted since (one that may need a
//     state the plan drops) makes the storage server refuse them, and the
//     compaction plans again, up to maxMarksAttempts plans per run, then
//     ends with ErrUnavailable. Marks at or past the head (the holder's
//     interval ticks), state-only updates and deletes do not refuse it.
//  6. Only once that succeeded, it deletes the auto snapshot marks outside
//     R (each only while it is still the mark the plan read), then the
//     stored chunks that neither the tree at r0 nor a retained
//     entry references and that the storage server has not seen touched
//     since an hour before the job.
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
	// A refusal because a mark below the planned head changed is planned
	// again right away (its checkpoint, if stored, is the next plan's base).
	var res CompactResult
	for range maxMarksAttempts {
		res, err = c.compactOnce(ctx, tp, acc, now, r, jobStart)
		if !errors.Is(err, errMarksChanged) {
			return res, err
		}
	}
	return res, fmt.Errorf("%w: %w (%d plans)", ErrUnavailable, err, maxMarksAttempts)
}

// maxMarksAttempts bounds the plans of one compaction run that the storage
// server refuses because a mark below the planned head changed.
const maxMarksAttempts = 3

// compactOnce plans the compaction once and carries it out; a step the
// storage server refuses because the marks changed is errMarksChanged.
func (c *Client) compactOnce(ctx context.Context, tp *transport, acc Access, now time.Time, r Retention, jobStart time.Time) (CompactResult, error) {
	var (
		plan *compactPlan
		err  error
	)
	for range maxLoadAttempts {
		plan, err = planCompaction(ctx, tp, acc, now, r)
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
		if err := tp.putCheckpoint(ctx, plan.r0, plan.checkpoint, plan.marks); err != nil {
			return res, err
		}
		truncate, res.CheckpointSeq = plan.r0, plan.r0
	}
	// At least one request, the first one carrying the truncation; drops
	// are idempotent, so a batch that fails can be sent again next time.
	for i := 0; i == 0 || i < len(plan.drops); i += compactDropBatch {
		if err := tp.compact(ctx, truncate, plan.drops[i:min(i+compactDropBatch, len(plan.drops))], plan.marks); err != nil {
			return res, err
		}
		truncate = 0
	}
	res.DroppedEntries = len(plan.drops)

	for _, m := range plan.staleMarks {
		if err := tp.deleteMark(ctx, m); err != nil {
			return res, err
		}
		res.DeletedMarks++
	}

	res.DeletedChunks, res.KeptRecent, err = c.collectGarbage(ctx, tp, plan.keep, jobStart)
	return res, err
}

// planCompaction reads the area once: the checkpoint, then the journal
// twice (record times for the retention, then the entries).
func planCompaction(ctx context.Context, tp *transport, acc Access, now time.Time, r Retention) (*compactPlan, error) {
	k := acc.Keys
	c0, base, err := loadBaseCheckpoint(ctx, tp, k)
	if err != nil {
		return nil, err
	}
	head, retained, err := retainedStates(ctx, tp, c0, base, now, r)
	if err != nil {
		return nil, err
	}
	if head == 0 {
		return &compactPlan{empty: true}, nil
	}
	// Only an exclusive area has marks: on a shared one the storage server
	// refuses them, and the gateway would not switch a shared area to mark
	// retention even if one were there. The marks are listed after the head
	// was read; the generation read with them guards every write below
	// against a mark put, promoted or deleted after this listing.
	var (
		marks []Mark
		plan  *marksPlan
		stale []Mark
	)
	if acc.Exclusive {
		var gen *uint64
		if marks, gen, err = tp.marks(ctx); err != nil {
			return nil, err
		}
		if gen != nil {
			plan = &marksPlan{gen: *gen, head: head}
		}
	}
	if len(marks) > 0 {
		retained, stale = markRetention(marks, c0, head, now, r)
	}
	p := &compactPlan{c0: c0, r0: retained[0], keep: map[string]struct{}{}, staleMarks: stale, marks: plan}
	if p.r0 < c0 {
		// Only when the journal below c0 is still there (another writer's
		// checkpoint, or a compact that failed after its checkpoint was
		// stored) and a state in it is retained. Its base checkpoint is not
		// served any more, so it cannot be kept: change nothing.
		return nil, fmt.Errorf("%w: a retained state lies below the latest checkpoint", ErrUnavailable)
	}

	ep := newEntryPlanner(k, p, retained, base)
	// Bound to the head R was computed for: a record appended since then
	// is not decided against an R that does not know it.
	if _, err := scanJournal(ctx, tp, c0, head, ep.record); err != nil {
		return nil, err
	}
	if p.r0 > c0 && p.checkpoint == nil {
		return nil, fmt.Errorf("%w: journal ended before the retained seq", ErrUnavailable)
	}
	ep.finish()
	return p, nil
}

// markRetention returns the retained seqs of an area with marks and its
// auto marks outside them. Only marks within [c0, head] are candidates: one
// past the head was put after the head was read and is left alone; one
// below the checkpoint names a state the area no longer holds, so it cannot
// be retained (an auto one is deleted, a named one is left to its owner).
func markRetention(marks []Mark, c0, head uint64, now time.Time, r Retention) (retained []uint64, stale []Mark) {
	var usable []Mark
	for _, m := range marks {
		if m.Seq >= c0 && m.Seq <= head {
			usable = append(usable, m)
		}
	}
	retained = RetainedMarks(usable, head, now, r)
	for _, m := range marks {
		if m.Kind != MarkNamed && m.Seq <= head && !retainedBetween(retained, m.Seq, m.Seq+1) {
			stale = append(stale, m)
		}
	}
	return retained, stale
}

// loadBaseCheckpoint loads the latest checkpoint: its seq c0 and its tree
// (0 and an empty tree when there is none).
func loadBaseCheckpoint(ctx context.Context, tp *transport, k *areacrypt.Keys) (uint64, *tree, error) {
	c0, sealed, err := tp.latestCheckpoint(ctx)
	switch {
	case errors.Is(err, errNoCheckpoint):
		return 0, newTree(), nil
	case err != nil:
		return 0, nil, err
	}
	base, err := openCheckpoint(k, c0, sealed)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return c0, base, nil
}

// retainedStates reads the journal's record times and returns its head and
// the retained seqs at now (RetainedSeqs); none for an empty journal (head
// 0). The checkpoint's state c0 takes part in retention with its record's
// time. A checkpoint without it cannot be placed: refuse, never guess.
func retainedStates(ctx context.Context, tp *transport, c0 uint64, base *tree, now time.Time, r Retention) (uint64, []uint64, error) {
	var times []RecordTime
	if c0 > 0 {
		if base.time.IsZero() {
			return 0, nil, fmt.Errorf("%w: checkpoint carries no record time", ErrUnavailable)
		}
		times = append(times, RecordTime{Seq: c0, Time: base.time})
	}
	head, err := scanJournal(ctx, tp, c0, toHead, func(rec *wireRecord) error {
		times = append(times, RecordTime{Seq: rec.Seq, Time: rec.Time})
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	if head == 0 {
		return 0, nil, nil
	}
	return head, RetainedSeqs(times, head, now, r), nil
}

// entryPlanner is planCompaction's second journal scan: it builds the tree
// at r0 (when it becomes the new checkpoint) and decides for every entry
// whether it is kept (its chunks join the keep set) or dropped.
type entryPlanner struct {
	k        *areacrypt.Keys
	p        *compactPlan
	retained []uint64
	// tr is the tree being brought to r0; nil once sealed, or from the start
	// when nothing is truncated.
	tr      *tree
	pending map[string]pendingEntry
}

// newEntryPlanner starts the scan from the checkpoint's tree base. The tree
// at r0 is the base of every retained state. When r0 > c0 it becomes the new
// checkpoint and the journal through r0 goes; when r0 = c0 it is c0's tree
// and nothing is truncated. Either way an entry at or below r0 is in that
// tree when still live at r0, and no retained state needs it otherwise.
func newEntryPlanner(k *areacrypt.Keys, p *compactPlan, retained []uint64, base *tree) *entryPlanner {
	ep := &entryPlanner{k: k, p: p, retained: retained, tr: base, pending: map[string]pendingEntry{}}
	if p.r0 <= p.c0 {
		keepTree(p.keep, base)
		ep.tr = nil
	}
	return ep
}

// record handles one journal record of the scan.
func (ep *entryPlanner) record(rec *wireRecord) error {
	if err := ep.advanceTree(rec); err != nil {
		return err
	}
	for i := range rec.Entries {
		if err := ep.entry(rec.Seq, &rec.Entries[i]); err != nil {
			return err
		}
	}
	return nil
}

// advanceTree applies rec to the tree being brought to r0; at r0 it seals
// that tree as the new checkpoint and keeps its chunks.
func (ep *entryPlanner) advanceTree(rec *wireRecord) error {
	if ep.tr == nil || rec.Seq <= ep.tr.seq {
		return nil
	}
	if err := ep.tr.apply(ep.k, rec); err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if rec.Seq != ep.p.r0 {
		return nil
	}
	sealed, err := sealCheckpoint(ep.k, ep.tr)
	if err != nil {
		return err
	}
	ep.p.checkpoint = sealed
	keepTree(ep.p.keep, ep.tr)
	ep.tr = nil
	return nil
}

// entry decides the file's previous entry, now that its next one shows up
// at seq, and makes e the file's pending entry.
func (ep *entryPlanner) entry(seq uint64, e *wireEntry) error {
	var chunks []string
	if seq > ep.p.r0 {
		var err error
		if chunks, err = entryChunks(ep.k, e); err != nil {
			return fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
	}
	if prev, ok := ep.pending[e.FileID]; ok {
		ep.decide(e.FileID, prev, seq)
	}
	ep.pending[e.FileID] = pendingEntry{seq: seq, version: e.NewVersionID, chunks: chunks}
	return nil
}

// decide settles the entry e of fileID whose file's next entry is at next:
// one at or below r0 is in the tree at r0 (or not needed); one no retained
// state between its seq and next sees is dropped; any other keeps its
// chunks.
func (ep *entryPlanner) decide(fileID string, e pendingEntry, next uint64) {
	switch {
	case e.seq <= ep.p.r0:
	case !retainedBetween(ep.retained, e.seq, next):
		ep.p.drops = append(ep.p.drops, entryRef{Seq: e.seq, FileID: fileID, VersionID: e.version})
	default:
		for _, id := range e.chunks {
			ep.p.keep[id] = struct{}{}
		}
	}
}

// finish decides every file's newest entry (no next entry) and sorts the
// drops by seq.
func (ep *entryPlanner) finish() {
	for id, e := range ep.pending {
		ep.decide(id, e, math.MaxUint64)
	}
	sort.Slice(ep.p.drops, func(i, j int) bool { return ep.p.drops[i].Seq < ep.p.drops[j].Seq })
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
		var past bool
		last, past, err = scanRecords(page.Records, c0, upTo, last, fn)
		if err != nil {
			return 0, err
		}
		if past || last >= upTo {
			return upTo, nil
		}
		if len(page.Records) == 0 {
			return journalEnded(c0, upTo, last)
		}
		from = last + 1
	}
}

// scanRecords calls fn for the records of one page in order, after last
// (0: none yet), checking that they continue the scan; past reports a record
// beyond upTo, which ends it. It returns the last seq handled.
func scanRecords(recs []wireRecord, c0, upTo, last uint64, fn func(*wireRecord) error) (_ uint64, past bool, _ error) {
	for i := range recs {
		rec := &recs[i]
		switch {
		case last == 0 && rec.Seq > c0+1:
			return last, false, errTruncated
		case last != 0 && rec.Seq != last+1:
			return last, false, fmt.Errorf("%w: journal record out of sequence", ErrUnavailable)
		case rec.Seq > upTo:
			return last, true, nil
		}
		if err := fn(rec); err != nil {
			return last, false, err
		}
		last = rec.Seq
	}
	return last, false, nil
}

// journalEnded is scanJournal's answer to an empty page before upTo, after
// last (0: no record seen).
func journalEnded(c0, upTo, last uint64) (uint64, error) {
	switch {
	case last == 0 && upTo <= c0:
		return c0, nil // nothing after the checkpoint
	case last == 0:
		return 0, errTruncated
	}
	return 0, fmt.Errorf("%w: journal ended before its head", ErrUnavailable)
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
		d, k, err := c.deleteGarbage(ctx, tp, garbageIDs(page.Chunks, keep), jobStart)
		deleted += d
		kept += k
		if err != nil {
			return deleted, kept, err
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

// garbageIDs returns the ids of chunks outside keep.
func garbageIDs(chunks []chunkInfo, keep map[string]struct{}) []string {
	var ids []string
	for _, ch := range chunks {
		if _, ok := keep[ch.ID]; !ok && isLowerHex(ch.ID, chunkIDLen) {
			ids = append(ids, ch.ID)
		}
	}
	return ids
}

// deleteGarbage asks the storage server to delete ids, maxIDs at a time,
// each request with the grace of its own send time. It returns the chunks
// deleted and kept as recent so far, also on an error.
func (c *Client) deleteGarbage(ctx context.Context, tp *transport, ids []string, jobStart time.Time) (deleted, kept int, err error) {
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
	return deleted, kept, nil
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
