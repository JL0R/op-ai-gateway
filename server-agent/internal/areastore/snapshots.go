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
)

const snapshotsFile = "snapshots.json"

// snapshotLimit is MaxSnapshots (a variable so tests can lower it).
var snapshotLimit = MaxSnapshots

// ErrSnapshotLimit is a new mark on an area that holds MaxSnapshots.
var ErrSnapshotLimit = errors.New("areastore: too many snapshot marks")

// Snapshot is one snapshot mark: a journal seq whose state a writer marked
// for restore, the storage clock's time of the mark, its kind (auto marks
// are pruned by retention, named ones are kept), its consistency state and a
// label sealed by the key holders (the store never opens it).
type Snapshot struct {
	Seq         uint64    `json:"seq"`
	Time        time.Time `json:"time"`
	Kind        string    `json:"kind"`
	State       string    `json:"state"`
	LabelSealed string    `json:"label_sealed"`
}

type snapshotsDoc struct {
	Snapshots []Snapshot `json:"snapshots"`
}

// loadSnapshots reads snapshots.json; absent means no marks.
func (s *Store) loadSnapshots() error {
	raw, err := s.root.ReadFile(snapshotsFile)
	if errors.Is(err, fs.ErrNotExist) {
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
	s.marks = d.Snapshots
	return nil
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

// writeSnapshots makes marks durable and then current. Called with s.mu
// held.
func (s *Store) writeSnapshots(marks []Snapshot) error {
	if marks == nil {
		marks = []Snapshot{}
	}
	raw, err := json.Marshal(snapshotsDoc{Snapshots: marks})
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.root, ".", snapshotsFile, raw); err != nil {
		return err
	}
	s.marks = marks
	return nil
}

func validSnapshot(m *Snapshot) bool {
	return m.Seq > 0 && len(m.LabelSealed) <= MaxSnapshotLabel &&
		(m.Kind == SnapshotAuto || m.Kind == SnapshotNamed) &&
		(m.State == SnapshotClean || m.State == SnapshotPaused || m.State == SnapshotTorn)
}

// PutSnapshot marks the state at m.Seq, stamped with the storage clock. The
// seq must be a state the area still holds: at most the head, and not below
// the truncation point (whose state the checkpoint there holds); a seq
// before it is ErrTruncated. A mark at a seq already marked replaces it.
func (s *Store) PutSnapshot(m Snapshot) error {
	if !validSnapshot(&m) {
		return fmt.Errorf("%w: snapshot mark", ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	switch {
	case m.Seq > s.head:
		return fmt.Errorf("%w: snapshot seq past the head", ErrInvalid)
	case m.Seq < s.truncated:
		return ErrTruncated
	}
	m.Time = s.now().UTC()
	i, found := slices.BinarySearchFunc(s.marks, m.Seq, func(x Snapshot, seq uint64) int { return compareSeq(x.Seq, seq) })
	next := slices.Clone(s.marks)
	if found {
		next[i] = m
	} else {
		if len(next) >= snapshotLimit {
			return ErrSnapshotLimit
		}
		next = slices.Insert(next, i, m)
	}
	return s.writeSnapshots(next)
}

// Snapshots returns the area's marks, ascending by seq.
func (s *Store) Snapshots() ([]Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	return slices.Clone(s.marks), nil
}

// DeleteSnapshot removes the mark at seq; a seq without one is a no-op.
func (s *Store) DeleteSnapshot(seq uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	i, found := slices.BinarySearchFunc(s.marks, seq, func(x Snapshot, seq uint64) int { return compareSeq(x.Seq, seq) })
	if !found {
		return nil
	}
	return s.writeSnapshots(slices.Delete(slices.Clone(s.marks), i, i+1))
}

// --- routes ---

type snapshotRequest struct {
	Seq         uint64 `json:"seq"`
	Kind        string `json:"kind"`
	State       string `json:"state"`
	LabelSealed string `json:"label_sealed"`
}

// handleSnapshotPut backs POST /snapshots {"seq","kind","state","label_sealed"}.
func (s *Service) handleSnapshotPut(w http.ResponseWriter, r *http.Request, c *call) {
	var req snapshotRequest
	if !s.decode(w, r, maxSmallBody, &req) {
		return
	}
	m := Snapshot{Seq: req.Seq, Kind: req.Kind, State: req.State, LabelSealed: req.LabelSealed}
	if err := c.st.PutSnapshot(m); err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleSnapshots backs GET /snapshots.
func (s *Service) handleSnapshots(w http.ResponseWriter, _ *http.Request, c *call) {
	marks, err := c.st.Snapshots()
	if err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	if marks == nil {
		marks = []Snapshot{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"snapshots": marks})
}

// handleSnapshotDelete backs DELETE /snapshots/{seq} (admin).
func (s *Service) handleSnapshotDelete(w http.ResponseWriter, r *http.Request, c *call) {
	seq, err := strconv.ParseUint(r.PathValue("seq"), 10, 64)
	if err != nil || seq == 0 {
		writeError(w, codeInvalidRequest)
		return
	}
	if err := c.st.DeleteSnapshot(seq); err != nil {
		s.fail(w, c.areaID, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
