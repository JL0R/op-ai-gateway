// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areastore

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"
)

// ChunkInfo describes one stored chunk.
type ChunkInfo struct {
	ID    string    `json:"id"`
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
}

// loadChunks counts the stored chunks and removes stray temp files.
func (s *Store) loadChunks() error {
	prefixes, err := readDir(s.root, chunksDir)
	if err != nil {
		return err
	}
	for _, p := range prefixes {
		if !p.IsDir() || !isLowerHex(p.Name(), 2) {
			continue
		}
		if err := s.loadChunkPrefix(p.Name()); err != nil {
			return err
		}
	}
	return nil
}

// loadChunkPrefix removes the stray temp files of one prefix directory and
// counts the chunks it holds.
func (s *Store) loadChunkPrefix(prefix string) error {
	dir := chunksDir + "/" + prefix
	if err := s.sweepTemps(dir); err != nil {
		return err
	}
	files, err := readDir(s.root, dir)
	if err != nil {
		return err
	}
	for _, f := range files {
		if !f.Type().IsRegular() || !ValidChunkID(f.Name()) || f.Name()[:2] != prefix {
			continue
		}
		fi, err := f.Info()
		if err != nil {
			return err
		}
		s.chunkBytes += fi.Size()
		s.chunkCount++
	}
	return nil
}

func chunkPath(id string) string { return chunksDir + "/" + id[:2] + "/" + id }

// PutChunk stores the sealed chunk id, reading exactly size bytes from
// sealed. It is idempotent: when the chunk exists, only its mtime is
// refreshed (whatever its quota). A new chunk that would take the area past
// quota (> 0) is ErrQuota; one the volume has no room for is ErrNoSpace.
func (s *Store) PutChunk(id string, sealed io.Reader, size, quota int64) error {
	if !ValidChunkID(id) || size < 0 || size > MaxChunkSize {
		return fmt.Errorf("%w: chunk", ErrInvalid)
	}
	name := chunkPath(id)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	if done, err := s.touchLocked(name); done {
		s.mu.Unlock()
		return err
	}
	if err := s.admitLocked(size, quota); err != nil {
		s.mu.Unlock()
		return err
	}
	s.mu.Unlock()

	dir := chunksDir + "/" + id[:2]
	tmp, err := s.writeTemp(dir, id, sealed, size)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending -= size
	if err != nil {
		return err
	}
	if s.closed {
		_ = s.root.Remove(tmp)
		return ErrClosed
	}
	if done, err := s.touchLocked(name); done { // a concurrent put won
		_ = s.root.Remove(tmp)
		return err
	}
	// Stamp the store's clock, the one DeleteChunks compares against.
	t := s.now()
	err = s.root.Chtimes(tmp, t, t)
	if err == nil {
		err = s.root.Rename(tmp, name)
	}
	if err != nil {
		_ = s.root.Remove(tmp)
		return err
	}
	// The chunk is in place either way; count it, then report a failed
	// directory fsync (a retried put finds it and touches it).
	s.chunkBytes += size
	s.chunkCount++
	return syncDir(s.root, dir)
}

// touchLocked refreshes the mtime of name; done is false when it does not
// exist.
func (s *Store) touchLocked(name string) (done bool, err error) {
	t := s.now()
	err = s.root.Chtimes(name, t, t)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return true, err
}

// Missing returns the ids of ids that are not stored, in their order, and
// refreshes the mtime of every one that is, so a garbage collection that
// started earlier keeps it.
func (s *Store) Missing(ids []string) ([]string, error) {
	if err := validChunkIDs(ids); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	missing := []string{}
	for _, id := range ids {
		done, err := s.touchLocked(chunkPath(id))
		if err != nil {
			return nil, err
		}
		if !done {
			missing = append(missing, id)
		}
	}
	return missing, nil
}

// GetChunk opens the chunk id for reading; the caller closes the file.
func (s *Store) GetChunk(id string) (*os.File, int64, error) {
	if !ValidChunkID(id) {
		return nil, 0, fmt.Errorf("%w: chunk id", ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, 0, ErrClosed
	}
	return openRegular(s.root, chunkPath(id))
}

// ListChunks lists the chunks with ids after after (exclusive), in id
// order, at most limit of them (<= 0 or above MaxListChunks means
// MaxListChunks). next is the after of the following page, "" at the end.
func (s *Store) ListChunks(after string, limit int) ([]ChunkInfo, string, error) {
	if after != "" && !ValidChunkID(after) {
		return nil, "", fmt.Errorf("%w: chunk id", ErrInvalid)
	}
	if limit <= 0 || limit > MaxListChunks {
		limit = MaxListChunks
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, "", ErrClosed
	}
	prefixes, err := sortedNames(s.root, chunksDir)
	if err != nil {
		return nil, "", err
	}
	out := []ChunkInfo{}
	for _, p := range prefixes {
		if !listablePrefix(p, after) {
			continue
		}
		var full bool
		out, full, err = s.appendChunkPage(out, p, after, limit)
		if err != nil {
			return nil, "", err
		}
		if full {
			return out[:limit], out[limit-1].ID, nil
		}
	}
	return out, "", nil
}

// listablePrefix reports whether prefix directory p is a chunk prefix that
// can hold ids after after.
func listablePrefix(p, after string) bool {
	return isLowerHex(p, 2) && (after == "" || p >= after[:2])
}

// appendChunkPage appends to out the chunks of prefix directory p with ids
// after after, in id order, stopping as soon as out holds more than limit
// (full). Called with s.mu held.
func (s *Store) appendChunkPage(out []ChunkInfo, p, after string, limit int) (_ []ChunkInfo, full bool, _ error) {
	dir := chunksDir + "/" + p
	names, err := sortedNames(s.root, dir)
	if err != nil {
		return nil, false, err
	}
	for _, id := range names {
		if !ValidChunkID(id) || id[:2] != p || id <= after {
			continue
		}
		info, ok, err := s.statChunk(dir, id)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			continue
		}
		out = append(out, info)
		if len(out) > limit {
			return out, true, nil
		}
	}
	return out, false, nil
}

// statChunk describes the chunk id in dir; ok is false when it vanished or
// is not a regular file.
func (s *Store) statChunk(dir, id string) (_ ChunkInfo, ok bool, _ error) {
	fi, err := s.root.Lstat(dir + "/" + id)
	if errors.Is(err, fs.ErrNotExist) {
		return ChunkInfo{}, false, nil
	}
	if err != nil {
		return ChunkInfo{}, false, err
	}
	if !fi.Mode().IsRegular() {
		return ChunkInfo{}, false, nil
	}
	return ChunkInfo{ID: id, Size: fi.Size(), MTime: fi.ModTime().UTC()}, true, nil
}

// DeleteChunks removes each chunk of ids whose mtime is before olderThan;
// one refreshed since (by PutChunk or Missing) is kept and counted in
// keptRecent. The mtime is checked under the area lock, so a refresh is
// never lost to a concurrent delete. Absent ids are skipped. A failed
// removal does not stop the others; the first such error is returned.
func (s *Store) DeleteChunks(ids []string, olderThan time.Time) (deleted, keptRecent int, err error) {
	if err := validChunkIDs(ids); err != nil {
		return 0, 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, 0, ErrClosed
	}
	for _, id := range ids {
		name := chunkPath(id)
		fi, lerr := s.root.Lstat(name)
		if errors.Is(lerr, fs.ErrNotExist) {
			continue
		}
		if lerr != nil {
			err = cmp(err, lerr)
			continue
		}
		if !fi.ModTime().Before(olderThan) {
			keptRecent++
			continue
		}
		if rerr := s.root.Remove(name); rerr != nil {
			if !errors.Is(rerr, fs.ErrNotExist) {
				err = cmp(err, rerr)
			}
			continue
		}
		deleted++
		s.chunkBytes -= fi.Size()
		s.chunkCount--
	}
	return deleted, keptRecent, err
}

// validChunkIDs reports an ErrInvalid error when any of ids is not a chunk
// id.
func validChunkIDs(ids []string) error {
	for _, id := range ids {
		if !ValidChunkID(id) {
			return fmt.Errorf("%w: chunk id", ErrInvalid)
		}
	}
	return nil
}

// cmp keeps the first non-nil error.
func cmp(first, next error) error {
	if first != nil {
		return first
	}
	return next
}
