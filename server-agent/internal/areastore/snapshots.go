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
	// MaxSnapshots bounds the marks of one area: a mark every 30 s for a
	// day, the hourly and daily ones of the retention and the named ones fit
	// with room to spare.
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
	// restore. It is never replaced by another state at its seq.
	SnapshotRestored = "restored"
)

const snapshotsFile = "snapshots.json"

// snapshotLimit is MaxSnapshots (a variable so tests can lower it).
var snapshotLimit = MaxSnapshots

// Snapshot errors.
var (
	// ErrSnapshotLimit is a new named or restored mark on an area that holds
	// MaxSnapshots (a new auto mark prunes the oldest auto one instead), or
	// a new auto mark on one whose marks are all named or restored.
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
// a named mark: an auto mark at a named one's seq (the holder's interval tick
// at an unchanged head) keeps the kind, label, time and generation of the
// named mark and only updates its state, and a restored mark there (a
// restore that appended nothing) keeps its label and time and takes the
// restored state with a new generation.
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
	if m.State == SnapshotRestored {
		// Only the newest restore stays marked: an older restored mark is
		// bookkeeping (a kept working copy compares generations, and the new
		// mark's is higher), and would otherwise pile up to the mark limit.
		next = slices.DeleteFunc(next, func(x Snapshot) bool { return x.State == SnapshotRestored && x.Seq != m.Seq })
	}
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
	case found:
		next[i] = m
	default:
		if len(next) >= snapshotLimit {
			var ok bool
			if next, ok = pruneOldestAuto(next, m); !ok {
				return ErrSnapshotLimit
			}
			i, _ = slices.BinarySearchFunc(next, m.Seq, func(x Snapshot, seq uint64) int { return compareSeq(x.Seq, seq) })
		}
		next = slices.Insert(next, i, m)
	}
	return s.writeSnapshots(next, gen)
}

// pruneOldestAuto makes room for the new mark m in marks, which hold
// snapshotLimit: for an auto mark (a holder's interval tick) it drops the
// oldest auto mark that is no restore's, so a long-running holder keeps
// marking. Named and restored marks are never pruned, and a new named or
// restored mark is not made room for (ok false: ErrSnapshotLimit).
func pruneOldestAuto(marks []Snapshot, m Snapshot) ([]Snapshot, bool) {
	if m.Kind != SnapshotAuto || m.State == SnapshotRestored {
		return marks, false
	}
	oldest := -1
	for j, x := range marks {
		if x.Kind != SnapshotAuto || x.State == SnapshotRestored {
			continue
		}
		if oldest < 0 || x.Time.Before(marks[oldest].Time) {
			oldest = j
		}
	}
	if oldest < 0 {
		return marks, false
	}
	return slices.Delete(marks, oldest, oldest+1), true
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
