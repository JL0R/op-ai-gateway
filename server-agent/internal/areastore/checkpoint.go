// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areastore

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"
)

// A checkpoint is a key holder's sealed full-tree state "the area as of seq
// N", stored as checkpoints/<20-digit seq>.ckpt. The store keeps them as
// opaque bytes; Compact needs one at its truncation seq.

const checkpointExt = ".ckpt"

func checkpointName(seq uint64) string { return fmt.Sprintf("%020d%s", seq, checkpointExt) }

func checkpointPath(seq uint64) string { return checkpointsDir + "/" + checkpointName(seq) }

// loadCheckpoints lists the checkpoints and removes stray temp files.
func (s *Store) loadCheckpoints() error {
	if err := s.sweepTemps(checkpointsDir); err != nil {
		return err
	}
	entries, err := readDir(s.root, checkpointsDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		digits, ok := strings.CutSuffix(e.Name(), checkpointExt)
		if !ok || len(digits) != 20 || !e.Type().IsRegular() {
			continue
		}
		seq, err := strconv.ParseUint(digits, 10, 64)
		if err != nil || seq == 0 {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			return err
		}
		s.ckpts[seq] = fi.Size()
		s.ckptSeq = max(s.ckptSeq, seq)
	}
	return nil
}

// PutCheckpoint stores the sealed checkpoint for seq, reading exactly size
// bytes from r; an existing one for seq is replaced. seq must lie in the
// retained journal (from the truncation seq up to the head). Like a chunk,
// a checkpoint counts toward the area's stored bytes: one that would take
// the area past quota (> 0) is ErrQuota, one the volume has no room for is
// ErrNoSpace.
func (s *Store) PutCheckpoint(seq uint64, r io.Reader, size, quota int64) error {
	return s.putCheckpoint(seq, r, size, quota, checkpointCond{})
}

// checkpointCond are the preconditions of a checkpoint put, each checked
// when the upload starts and again when it is renamed into place.
type checkpointCond struct {
	// epoch, when set, fences the put: it must be the current lease's
	// epoch and that lease live (a lease holder on an exclusive area).
	epoch *uint64
	// marksGen, when set, must still be the marks generation: the
	// gateway's compaction planned its checkpoint at that generation, and a
	// mark put, promoted or deleted since may need a state below it.
	marksGen *uint64
}

// putCheckpoint is PutCheckpoint under the preconditions in cond.
func (s *Store) putCheckpoint(seq uint64, r io.Reader, size, quota int64, cond checkpointCond) error {
	if seq == 0 || size < 0 || size > MaxCheckpointSize {
		return fmt.Errorf("%w: checkpoint", ErrInvalid)
	}
	s.mu.Lock()
	if err := s.checkCheckpointCondLocked(seq, cond); err != nil {
		s.mu.Unlock()
		return err
	}
	if err := s.admitLocked(size, quota); err != nil {
		s.mu.Unlock()
		return err
	}
	s.mu.Unlock()

	tmp, err := s.writeTemp(checkpointsDir, checkpointName(seq), r, size)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending -= size
	if err != nil {
		return err
	}
	if err := s.checkCheckpointCondLocked(seq, cond); err != nil { // closed, compacted, fenced or marks changed meanwhile
		_ = s.root.Remove(tmp)
		return err
	}
	if err := s.root.Rename(tmp, checkpointPath(seq)); err != nil {
		_ = s.root.Remove(tmp)
		return err
	}
	// The checkpoint is in place either way; record it, then report a
	// failed directory fsync.
	s.ckpts[seq] = size
	if seq > s.ckptSeq {
		s.ckptSeq = seq
		s.recountSinceCheckpoint()
	}
	return syncDir(s.root, checkpointsDir)
}

// checkCheckpointCondLocked is checkCheckpointSeqLocked plus the
// preconditions in cond. Called with s.mu held.
func (s *Store) checkCheckpointCondLocked(seq uint64, cond checkpointCond) error {
	if err := s.checkCheckpointSeqLocked(seq); err != nil {
		return err
	}
	if cond.marksGen != nil && *cond.marksGen != s.marksGen {
		return ErrMarksChanged
	}
	if cond.epoch != nil {
		return s.fenceLocked(*cond.epoch, s.now().UTC())
	}
	return nil
}

func (s *Store) checkCheckpointSeqLocked(seq uint64) error {
	if s.closed {
		return ErrClosed
	}
	if seq > s.head || seq < s.truncated {
		return fmt.Errorf("%w: checkpoint seq outside the journal", ErrInvalid)
	}
	return nil
}

// LatestCheckpoint opens the newest checkpoint; the caller closes the file.
// Without one it is ErrNotFound.
func (s *Store) LatestCheckpoint() (seq uint64, f *os.File, size int64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, nil, 0, ErrClosed
	}
	if s.ckptSeq == 0 {
		return 0, nil, 0, ErrNotFound
	}
	f, size, err = openRegular(s.root, checkpointPath(s.ckptSeq))
	if err != nil {
		return 0, nil, 0, err
	}
	return s.ckptSeq, f, size, nil
}

// removeCheckpointsBefore deletes the checkpoints older than seq. A file
// that cannot be removed now (on Windows, one a reader still has open)
// stays counted and is retried by the next compaction. Called with s.mu
// held.
func (s *Store) removeCheckpointsBefore(seq uint64) {
	for c := range s.ckpts {
		if c >= seq {
			continue
		}
		if err := s.root.Remove(checkpointPath(c)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		delete(s.ckpts, c)
	}
	s.ckptSeq = 0
	for c := range s.ckpts {
		s.ckptSeq = max(s.ckptSeq, c)
	}
	// Best effort: a removal a crash undoes leaves an old checkpoint that
	// Open counts again and the next compaction removes.
	_ = syncDir(s.root, checkpointsDir)
}
