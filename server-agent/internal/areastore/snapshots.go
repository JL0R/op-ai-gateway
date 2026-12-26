// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areastore

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"slices"
	"strconv"
	"time"
)

// Bounds of the snapshot marks.
const (
	// MaxSnapshotLabel bounds a mark's sealed label (opaque to the store).
	MaxSnapshotLabel = 4 << 10
	// MaxSnapshots bounds the marks of one area. The default retention (a
	// day of every mark at the default 60 s interval, a week of hourly and a
	// month of daily ones, about 1,640 marks, at most twice that between two
	// daily compactions) fits with room to spare; a lengthened retention, a
	// short interval or a compaction that keeps failing can reach it, and
	// then the store thins the marks (thinMarks) instead of refusing new
	// ones.
	MaxSnapshots = 10_000
)

// Snapshot kinds and states.
const (
	SnapshotAuto  = "auto"
	SnapshotNamed = "named"

	SnapshotClean  = "clean"
	SnapshotPaused = "paused"
	SnapshotTorn   = "torn"
	// SnapshotRestored marks the head an admin restore left: the area's state
	// was reset to an earlier snapshot there. A holder reads it before it
	// merges a kept working copy that predates it, which would undo the
	// restore. It is never replaced by another state at its seq. Only the
	// newest restore's mark stays named: a newer restored mark demotes the
	// older ones to auto marks (keeping their state, generation and time),
	// which retention then prunes like any auto mark.
	SnapshotRestored = "restored"
)

const snapshotsFile = "snapshots.json"

// snapshotLimit is MaxSnapshots (a variable so tests can lower it).
var snapshotLimit = MaxSnapshots

// Snapshot errors.
var (
	// ErrSnapshotLimit is a new mark on an area that holds MaxSnapshots
	// with no mark thinMarks may drop for it: every mark is named, the
	// newest restore's or the head mark.
	ErrSnapshotLimit = errors.New("areastore: too many snapshot marks")
	// ErrMarksChanged is a compaction step refused because a mark below the
	// head it was planned for was put or promoted after the planning; plan
	// again.
	ErrMarksChanged = errors.New("areastore: snapshot marks changed since the compaction was planned")
)

// Snapshot is one snapshot mark: a journal seq whose state a writer marked
// for restore, the storage clock's time of the mark, its kind (auto marks
// are pruned by retention, named ones are kept), its consistency state and a
// label sealed by the key holders (the store never opens it). Gen is the
// marks generation at which the mark at Seq last needed a state it did not
// before: when it was put new, re-put (a new time) or promoted to named. A
// state-only update keeps it.
type Snapshot struct {
	Seq         uint64    `json:"seq"`
	Time        time.Time `json:"time"`
	Kind        string    `json:"kind"`
	State       string    `json:"state"`
	LabelSealed string    `json:"label_sealed"`
	Gen         uint64    `json:"gen,omitempty"`
}

// snapshotsDoc is snapshots.json. Generation is the highest generation
// issued to a mark. A compaction planned at one generation for a head H is
// refused only by a mark below H whose Gen is newer (MarksPlan): only such a
// mark can need a state the plan drops. Interval marks at or past the head
// (the holder's ticks) do not refuse it.
type snapshotsDoc struct {
	Generation uint64     `json:"generation"`
	Snapshots  []Snapshot `json:"snapshots"`
}

// MarksPlan is what a compaction planned against: the marks generation it
// listed and the head it read. A step of it is refused (ErrMarksChanged)
// once a mark below PlannedHead has a newer Gen.
type MarksPlan struct {
	Generation, PlannedHead uint64
}

// changedSinceLocked reports whether a mark below p.PlannedHead was put,
// re-put or promoted after p was listed. Called with s.mu held.
func (s *Store) changedSinceLocked(p MarksPlan) bool {
	for _, m := range s.marks {
		if m.Seq >= p.PlannedHead {
			break
		}
		if m.Gen > p.Generation {
			return true
		}
	}
	return false
}

// loadSnapshots reads snapshots.json; absent means no marks. The generation
// continues one past the file's and is stored before the area serves: a
// generation handed out before a crash whose write never became durable
// (renamed, but its directory fsync failed) is never issued again, so a
// compaction planned at it cannot pass a mark put after the restart.
func (s *Store) loadSnapshots() error {
	raw, err := s.root.ReadFile(snapshotsFile)
	if errors.Is(err, fs.ErrNotExist) {
		s.marksGen = 1
		return nil
	}
	if err != nil {
		return err
	}
	var d snapshotsDoc
	if err := json.Unmarshal(raw, &d); err != nil {
		return fmt.Errorf("%w: snapshots.json does not parse", ErrCorrupt)
	}
	slices.SortFunc(d.Snapshots, func(a, b Snapshot) int { return compareSeq(a.Seq, b.Seq) })
	s.marks, s.marksGen = d.Snapshots, d.Generation
	return s.writeSnapshots(s.marks, d.Generation+1)
}

func compareSeq(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// writeSnapshots stores marks with generation gen and makes them current
// once they are in place: also when only the directory fsync after the
// rename failed (readers of the file see them; the error is still
// reported), never when the write failed before. Called with s.mu held.
func (s *Store) writeSnapshots(marks []Snapshot, gen uint64) error {
	if marks == nil {
		marks = []Snapshot{}
	}
	raw, err := json.Marshal(snapshotsDoc{Generation: gen, Snapshots: marks})
	if err != nil {
		return err
	}
	renamed, err := writeFileAtomicRenamed(s.root, ".", snapshotsFile, raw)
	if renamed {
		s.marks, s.marksGen = marks, gen
	}
	return err
}

func validSnapshot(m *Snapshot) bool {
	return m.Seq > 0 && len(m.LabelSealed) <= MaxSnapshotLabel &&
		(m.Kind == SnapshotAuto || m.Kind == SnapshotNamed) &&
		(m.State == SnapshotClean || m.State == SnapshotPaused || m.State == SnapshotTorn || m.State == SnapshotRestored)
}

func (s *Store) findMarkLocked(seq uint64) (int, bool) {
	return slices.BinarySearchFunc(s.marks, seq, func(x Snapshot, seq uint64) int { return compareSeq(x.Seq, seq) })
}

// PutSnapshot marks the state at m.Seq, stamped with the storage clock and
// the next marks generation.
// Marks exist on exclusive areas only, so the put is fenced like an append:
// epoch must be the current lease's and that lease live, checked under the
// same lock as the put (a fenced former holder cannot mark the new holder's
// states). The seq must be a state the area can still serve: at most the
// head, and not below the newest checkpoint or the truncation point (the
// state at the newest checkpoint is its own; one before it cannot be
// restored any more, even while the journal below it is not truncated yet).
// A seq before them is ErrTruncated.
//
// A mark at a seq already marked replaces it, except that a put never lowers
// a mark:
//   - a restored mark is never replaced by another state at its seq (a
//     holder's tick after a restore at an unchanged head);
//   - an auto mark at a named one's seq (the holder's interval tick at an
//     unchanged head) keeps the kind, label, time and generation of the
//     named mark and only updates its state;
//   - a restored mark at a named one's seq (a restore that appended
//     nothing) keeps its label and time and takes the restored state with a
//     new generation;
//   - an auto mark at an auto one's seq (the next start's tick at the
//     stop's unchanged head) keeps the better state (clean, then paused,
//     then torn) and its label, and takes the new time and generation.
//
// A new restored mark demotes every other restored mark to an auto mark that
// keeps its state, generation and time (its label is dropped): only the
// newest restore stays named, and the older restore points stay under
// retention instead of being deleted. A new mark on an area at the limit
// makes room with thinMarks, whatever its kind.
func (s *Store) PutSnapshot(m Snapshot, epoch uint64) error {
	if !validSnapshot(&m) {
		return fmt.Errorf("%w: snapshot mark", ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if err := s.fenceLocked(epoch, s.now().UTC()); err != nil {
		return err
	}
	switch {
	case m.Seq > s.head:
		return fmt.Errorf("%w: snapshot seq past the head", ErrInvalid)
	case m.Seq < max(s.truncated, s.ckptSeq):
		return ErrTruncated
	}
	m.Time = s.now().UTC()
	gen := s.marksGen + 1
	m.Gen = gen
	next := slices.Clone(s.marks)
	i, found := slices.BinarySearchFunc(next, m.Seq, func(x Snapshot, seq uint64) int { return compareSeq(x.Seq, seq) })
	switch {
	case found && next[i].State == SnapshotRestored && m.State != SnapshotRestored:
		return nil // a restore's mark is never lowered by a holder's tick
	case found && next[i].Kind == SnapshotNamed && m.State == SnapshotRestored:
		// A restore to a named mark's own state (nothing appended): the
		// named mark keeps its label and time, and takes the restored state
		// with a new generation, so a kept working copy still sees the
		// restore.
		next[i].State = SnapshotRestored
		next[i].Gen = gen
	case found && next[i].Kind == SnapshotNamed && m.Kind == SnapshotAuto:
		// A state-only update needs no state the mark did not need before.
		next[i].State = m.State
		gen = s.marksGen
	case found && next[i].Kind == SnapshotAuto && m.Kind == SnapshotAuto && m.State != SnapshotRestored:
		// The content at the seq is the same: a clean state captured at a
		// stop stays clean though the next start's tick found it paused or
		// torn. The new time keeps the mark in retention's newest band.
		if autoRank(m.State) > autoRank(next[i].State) {
			next[i].State = m.State
		}
		next[i].Time, next[i].Gen = m.Time, gen
	case found:
		next[i] = m
	default:
		if len(next) >= snapshotLimit {
			var ok bool
			if next, ok = thinMarks(next); !ok {
				return ErrSnapshotLimit
			}
			i, _ = slices.BinarySearchFunc(next, m.Seq, func(x Snapshot, seq uint64) int { return compareSeq(x.Seq, seq) })
		}
		next = slices.Insert(next, i, m)
	}
	if m.State == SnapshotRestored {
		// Only the newest restore stays named. An older restored mark is
		// kept as an auto mark: a kept working copy compares the highest
		// generation of a restored mark, which is the new one's, and
		// retention prunes the old ones, so they do not pile up as named
		// marks; but a state an admin restored stays restorable while
		// retention keeps it.
		for j := range next {
			if next[j].State == SnapshotRestored && next[j].Seq != m.Seq {
				next[j].Kind, next[j].LabelSealed = SnapshotAuto, ""
			}
		}
	}
	return s.writeSnapshots(next, gen)
}

// autoRank orders the states an auto re-put may keep: clean > paused >
// torn.
func autoRank(state string) int {
	switch state {
	case SnapshotClean:
		return 3
	case SnapshotPaused:
		return 2
	case SnapshotTorn:
		return 1
	}
	return 0
}

// thinMarks makes room for one new mark in marks (ascending by seq, holding
// snapshotLimit) without knowing the area's retention (the gateway's): it
// drops the auto mark whose removal leaves the smallest gap, that is the one
// with the smallest time between its neighbours (a mark at the low end: its
// one neighbour), ties to the older. A dense recent run is thinned and the
// sparse older marks, the daily and hourly representatives, survive. Named
// marks, the newest restored mark (the highest generation in the restored
// state, which a kept working copy compares) and the mark with the highest
// seq (the head's) are never dropped; ok is false when nothing else is
// left (ErrSnapshotLimit).
func thinMarks(marks []Snapshot) ([]Snapshot, bool) {
	newestRestore := newestRestoredMark(marks)
	drop := -1
	var dropGap time.Duration
	for j := 0; j < len(marks)-1; j++ { // the last mark is the head's
		x := marks[j]
		if x.Kind != SnapshotAuto || j == newestRestore {
			continue
		}
		gap := markGap(marks, j)
		if drop < 0 || gap < dropGap || (gap == dropGap && x.Time.Before(marks[drop].Time)) {
			drop, dropGap = j, gap
		}
	}
	if drop < 0 {
		return marks, false
	}
	return slices.Delete(marks, drop, drop+1), true
}

// newestRestoredMark is the index of the restored mark with the highest
// generation in marks (the later one on a tie), -1 when there is none.
func newestRestoredMark(marks []Snapshot) int {
	newest := -1
	for j, x := range marks {
		if x.State == SnapshotRestored && (newest < 0 || x.Gen >= marks[newest].Gen) {
			newest = j
		}
	}
	return newest
}

// markGap is the time between the neighbours of marks[j] (j below the last
// index), measured from marks[j] itself for the first mark.
func markGap(marks []Snapshot, j int) time.Duration {
	prev := marks[j].Time
	if j > 0 {
		prev = marks[j-1].Time
	}
	return marks[j+1].Time.Sub(prev)
}

// Snapshots returns the area's marks, ascending by seq, and their
// generation.
func (s *Store) Snapshots() ([]Snapshot, uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, 0, ErrClosed
	}
	return slices.Clone(s.marks), s.marksGen, nil
}

// MarkCondition is the precondition of a conditional DeleteSnapshot: the
// mark is deleted only while it still has this kind and time.
type MarkCondition struct {
	Kind string
	Time time.Time
}

// DeleteSnapshot removes the mark at seq; a seq without one is a no-op. With
// a condition, a mark that changed since it was read (promoted to named, or
// replaced by a newer mark) is left alone, which is a no-op too.
func (s *Store) DeleteSnapshot(seq uint64, cond *MarkCondition) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	i, found := s.findMarkLocked(seq)
	if !found {
		return nil
	}
	if cond != nil && (s.marks[i].Kind != cond.Kind || !s.marks[i].Time.Equal(cond.Time)) {
		return nil
	}
	// A deleted mark needs no state: the generation stays.
	return s.writeSnapshots(slices.Delete(slices.Clone(s.marks), i, i+1), s.marksGen)
}

// --- routes ---

type snapshotRequest struct {
	Seq         uint64 `json:"seq"`
	Kind        string `json:"kind"`
	State       string `json:"state"`
	LabelSealed string `json:"label_sealed"`
	Epoch       uint64 `json:"epoch"`
}

// handleSnapshotPut backs POST /snapshots {"seq","kind","state",
// "label_sealed","epoch"}. Only an exclusive area takes marks (409
// area.not_exclusive otherwise): on a shared area a mark would switch the
// gateway's retention from every record to the marks.
func (s *Service) handleSnapshotPut(w http.ResponseWriter, r *http.Request, c *call) {
	var req snapshotRequest
	if !s.decode(w, r, maxSmallBody, &req) {
		return
	}
	if !c.grant.exclusive {
		writeError(w, codeNotExclusive)
		return
	}
	m := Snapshot{Seq: req.Seq, Kind: req.Kind, State: req.State, LabelSealed: req.LabelSealed}
	if err := c.st.PutSnapshot(m, req.Epoch); err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleSnapshots backs GET /snapshots: {"snapshots":[...],"generation"}.
func (s *Service) handleSnapshots(w http.ResponseWriter, _ *http.Request, c *call) {
	marks, gen, err := c.st.Snapshots()
	if err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	if marks == nil {
		marks = []Snapshot{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"snapshots": marks, "generation": gen})
}

// handleSnapshotDelete backs DELETE /snapshots/{seq}[?kind=&time=] (admin).
// With kind and time (RFC 3339) the delete is conditional: a mark that no
// longer has them is left alone.
func (s *Service) handleSnapshotDelete(w http.ResponseWriter, r *http.Request, c *call) {
	seq, err := strconv.ParseUint(r.PathValue("seq"), 10, 64)
	if err != nil || seq == 0 {
		writeError(w, codeInvalidRequest)
		return
	}
	var cond *MarkCondition
	q := r.URL.Query()
	if q.Has("kind") || q.Has("time") {
		at, err := time.Parse(time.RFC3339Nano, q.Get("time"))
		if err != nil || q.Get("kind") == "" {
			writeError(w, codeInvalidRequest)
			return
		}
		cond = &MarkCondition{Kind: q.Get("kind"), Time: at}
	}
	if err := c.st.DeleteSnapshot(seq, cond); err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
