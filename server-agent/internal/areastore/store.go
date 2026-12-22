// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package areastore is the storage server's on-disk store for file areas.
// Each area is one directory under storage_areas_dir:
//
//	<area_id>/
//	  meta.json                    area id, creation time, truncation point
//	  heads.json                   per-file head versions as of a seq
//	  chunks/<id[0:2]>/<id>        sealed chunks, addressed by id
//	  journal/<20-digit seq>.jsonl gapless record log, one record per line
//	  checkpoints/<20-digit seq>.ckpt sealed full-tree states
//
// The store never decrypts anything: chunks, entry payloads and checkpoints
// are opaque bytes sealed by key holders. It only sees the plaintext
// metadata it needs for compare-and-swap appends (file and version ids, the
// entry kind) and for garbage collection (chunk ids and mtimes).
//
// Every write is durable before it is acknowledged: chunk and checkpoint
// files are written to a dot-temp file, fsynced and renamed into place;
// journal appends are fsynced. Directory fsync is best effort (it is not
// possible on Windows). A crash leaves at most a torn final journal line
// and stray temp files; Open truncates the one and removes the others.
package areastore

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"op-ai-server-agent/internal/diskspace"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Bounds the store enforces itself; the listener applies its own body
// limits on top.
const (
	// MaxChunkSize bounds one sealed chunk: the 4 MiB chunker maximum plus
	// the seal's nonce and tag.
	MaxChunkSize = 4<<20 + 64
	// MaxCheckpointSize bounds one sealed checkpoint.
	MaxCheckpointSize = 256 << 20
	// MaxAppendEntries bounds the entries of one append.
	MaxAppendEntries = 1000
	// MaxPayloadSize bounds one entry's sealed payload.
	MaxPayloadSize = 1 << 20
	// MaxReadRecords bounds one Read page.
	MaxReadRecords = 1000
	// MaxListChunks bounds one ListChunks page.
	MaxListChunks = 1000
)

// Errors. Their texts are fixed and name no path or id.
var (
	ErrInvalid      = errors.New("areastore: invalid request")
	ErrNotFound     = errors.New("areastore: not found")
	ErrQuota        = errors.New("areastore: area quota exceeded")
	ErrNoSpace      = errors.New("areastore: not enough free disk space")
	ErrConflict     = errors.New("areastore: version conflict")
	ErrTruncated    = errors.New("areastore: journal truncated before the requested seq")
	ErrNoCheckpoint = errors.New("areastore: no checkpoint at the truncation seq")
	ErrDropHead     = errors.New("areastore: entry is a current head")
	ErrCorrupt      = errors.New("areastore: area data is corrupt")
	ErrClosed       = errors.New("areastore: store is closed")
	// ErrJournalFailed is returned by every append after a failed append
	// could not be undone on disk; reopening the store repairs the journal.
	ErrJournalFailed = errors.New("areastore: journal write failed; reopen the area")
)

const (
	metaFile       = "meta.json"
	headsFile      = "heads.json"
	chunksDir      = "chunks"
	journalDir     = "journal"
	checkpointsDir = "checkpoints"
	tmpMarker      = ".tmp-"
	dirMode        = 0o700
	fileMode       = 0o600
)

// freeSpace reports the free bytes of the volume holding a path
// (injectable for tests).
var freeSpace = diskspace.Free

// ChunkInfo describes one stored chunk.
type ChunkInfo struct {
	ID    string    `json:"id"`
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
}

// AreaUsage is an area's usage. StoredBytes counts the chunk, journal
// segment and checkpoint files; meta.json and heads.json are not counted.
type AreaUsage struct {
	StoredBytes            int64  `json:"stored_bytes"`
	ChunkCount             int64  `json:"chunk_count"`
	HeadSeq                uint64 `json:"head_seq"`
	OldestSeq              uint64 `json:"oldest_seq"`
	CheckpointSeq          uint64 `json:"checkpoint_seq"`
	EntriesSinceCheckpoint int64  `json:"entries_since_checkpoint"`
}

// Store is one area's store. It is safe for concurrent use; one mutex
// guards its state. Chunk and checkpoint bodies are streamed to disk
// outside the mutex, so a slow upload does not stall the journal.
type Store struct {
	dir    string // the area directory
	areaID string
	now    func() time.Time
	root   *os.Root

	mu     sync.Mutex
	closed bool
	notify chan struct{} // closed and replaced on every append and at Close

	chunkBytes int64
	chunkCount int64
	pending    int64 // bytes reserved by chunk and checkpoint writes in flight

	segs      []segment // journal segments, by first seq
	active    *os.File  // append handle of the last segment; nil until needed
	head      uint64    // seq of the newest record
	truncated uint64    // records with seq <= truncated are gone
	failed    bool      // an append could not be undone on disk

	heads      map[string]head // per file id, as of head
	sinceHeads int             // appends since heads.json was written

	ckpts            map[uint64]int64 // checkpoint seq -> size
	ckptSeq          uint64           // the newest checkpoint's seq; 0 = none
	entriesSinceCkpt int64
	created          time.Time
}

type meta struct {
	AreaID           string    `json:"area_id"`
	Created          time.Time `json:"created"`
	TruncatedThrough uint64    `json:"truncated_through"`
}

// ValidAreaID reports whether id is "far_" plus 32 lowercase hex digits.
func ValidAreaID(id string) bool {
	rest, ok := strings.CutPrefix(id, "far_")
	return ok && isLowerHex(rest, 32)
}

// ValidChunkID reports whether id is 64 lowercase hex digits.
func ValidChunkID(id string) bool { return isLowerHex(id, 64) }

func isLowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Open opens (creating if needed) the store of areaID under dir, the
// storage_areas_dir. now is the clock for record times and chunk mtimes;
// nil means time.Now. Open repairs what a crash can leave: a torn final
// journal line, an interrupted compaction and stray temp files.
func Open(dir, areaID string, now func() time.Time) (*Store, error) {
	if !ValidAreaID(areaID) {
		return nil, fmt.Errorf("%w: area id", ErrInvalid)
	}
	if now == nil {
		now = time.Now
	}
	areaDir := filepath.Join(dir, areaID)
	for _, sub := range []string{chunksDir, journalDir, checkpointsDir} {
		if err := os.MkdirAll(filepath.Join(areaDir, sub), dirMode); err != nil {
			return nil, err
		}
	}
	root, err := os.OpenRoot(areaDir)
	if err != nil {
		return nil, err
	}
	s := &Store{
		dir: areaDir, areaID: areaID, now: now, root: root,
		notify: make(chan struct{}),
		heads:  map[string]head{},
		ckpts:  map[uint64]int64{},
	}
	if err := s.load(); err != nil {
		_ = root.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) load() error {
	if err := s.loadMeta(); err != nil {
		return err
	}
	if err := s.sweepTemps("."); err != nil {
		return err
	}
	if err := s.loadChunks(); err != nil {
		return err
	}
	if err := s.loadCheckpoints(); err != nil {
		return err
	}
	return s.loadJournal()
}

// loadMeta reads meta.json, writing it for a new area. A meta.json of
// another area is ErrCorrupt.
func (s *Store) loadMeta() error {
	raw, err := s.root.ReadFile(metaFile)
	if errors.Is(err, fs.ErrNotExist) {
		s.created = s.now().UTC()
		return s.writeMeta(0)
	}
	if err != nil {
		return err
	}
	var m meta
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("%w: meta.json does not parse", ErrCorrupt)
	}
	if m.AreaID != s.areaID {
		return fmt.Errorf("%w: meta.json names another area", ErrCorrupt)
	}
	s.created, s.truncated = m.Created, m.TruncatedThrough
	return nil
}

func (s *Store) writeMeta(truncated uint64) error {
	raw, err := json.Marshal(meta{AreaID: s.areaID, Created: s.created, TruncatedThrough: truncated})
	if err != nil {
		return err
	}
	return writeFileAtomic(s.root, ".", metaFile, raw)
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
		dir := chunksDir + "/" + p.Name()
		if err := s.sweepTemps(dir); err != nil {
			return err
		}
		files, err := readDir(s.root, dir)
		if err != nil {
			return err
		}
		for _, f := range files {
			if !f.Type().IsRegular() || !ValidChunkID(f.Name()) || f.Name()[:2] != p.Name() {
				continue
			}
			fi, err := f.Info()
			if err != nil {
				return err
			}
			s.chunkBytes += fi.Size()
			s.chunkCount++
		}
	}
	return nil
}

// sweepTemps removes the dot-temp files a crash left in dir.
func (s *Store) sweepTemps(dir string) error {
	entries, err := readDir(s.root, dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") && strings.Contains(e.Name(), tmpMarker) && e.Type().IsRegular() {
			if err := s.root.Remove(dir + "/" + e.Name()); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// Close releases the store. Waiters return ErrClosed.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeLocked()
}

func (s *Store) closeLocked() error {
	if s.closed {
		return nil
	}
	s.closed = true
	close(s.notify)
	if s.active != nil {
		_ = s.active.Close()
		s.active = nil
	}
	return s.root.Close()
}

// Purge closes the store and removes the area directory with everything in
// it.
func (s *Store) Purge() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.closeLocked()
	return os.RemoveAll(s.dir)
}

// Usage reports the area's usage.
func (s *Store) Usage() AreaUsage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return AreaUsage{
		StoredBytes:            s.storedLocked(),
		ChunkCount:             s.chunkCount,
		HeadSeq:                s.head,
		OldestSeq:              s.truncated + 1,
		CheckpointSeq:          s.ckptSeq,
		EntriesSinceCheckpoint: s.entriesSinceCkpt,
	}
}

func (s *Store) storedLocked() int64 {
	n := s.chunkBytes
	for i := range s.segs {
		n += s.segs[i].size
	}
	for _, size := range s.ckpts {
		n += size
	}
	return n
}

// admitLocked checks quota and free space for a new file of size bytes and
// reserves them. quota <= 0 is unlimited. Called with s.mu held.
func (s *Store) admitLocked(size, quota int64) error {
	if s.closed {
		return ErrClosed
	}
	if quota > 0 && s.storedLocked()+s.pending+size > quota {
		return ErrQuota
	}
	// An unknown free space does not block writes.
	if free, err := freeSpace(s.dir); err == nil {
		avail := int64(min(free, math.MaxInt64)) - s.pending
		if avail < size+diskspace.SafetyMargin(size) {
			return ErrNoSpace
		}
	}
	s.pending += size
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
	syncDir(s.root, dir)
	s.chunkBytes += size
	s.chunkCount++
	return nil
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
	for _, id := range ids {
		if !ValidChunkID(id) {
			return nil, fmt.Errorf("%w: chunk id", ErrInvalid)
		}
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
		if !isLowerHex(p, 2) || (after != "" && p < after[:2]) {
			continue
		}
		dir := chunksDir + "/" + p
		names, err := sortedNames(s.root, dir)
		if err != nil {
			return nil, "", err
		}
		for _, id := range names {
			if !ValidChunkID(id) || id[:2] != p || id <= after {
				continue
			}
			fi, err := s.root.Lstat(dir + "/" + id)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, "", err
			}
			if !fi.Mode().IsRegular() {
				continue
			}
			out = append(out, ChunkInfo{ID: id, Size: fi.Size(), MTime: fi.ModTime().UTC()})
			if len(out) > limit {
				return out[:limit], out[limit-1].ID, nil
			}
		}
	}
	return out, "", nil
}

// DeleteChunks removes each chunk of ids whose mtime is before olderThan;
// one refreshed since (by PutChunk or Missing) is kept and counted in
// keptRecent. The mtime is checked under the area lock, so a refresh is
// never lost to a concurrent delete. Absent ids are skipped. A failed
// removal does not stop the others; the first such error is returned.
func (s *Store) DeleteChunks(ids []string, olderThan time.Time) (deleted, keptRecent int, err error) {
	for _, id := range ids {
		if !ValidChunkID(id) {
			return 0, 0, fmt.Errorf("%w: chunk id", ErrInvalid)
		}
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

// cmp keeps the first non-nil error.
func cmp(first, next error) error {
	if first != nil {
		return first
	}
	return next
}

// writeTemp streams exactly size bytes of r into a new fsynced dot-temp file
// in dir and returns its name. A short body is io.ErrUnexpectedEOF.
func (s *Store) writeTemp(dir, name string, r io.Reader, size int64) (string, error) {
	if err := s.root.MkdirAll(dir, dirMode); err != nil {
		return "", err
	}
	tmp, err := tempName(dir, name)
	if err != nil {
		return "", err
	}
	f, err := s.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return "", err
	}
	_, err = io.CopyN(f, r, size)
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = s.root.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

func tempName(dir, name string) (string, error) {
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", err
	}
	return dir + "/." + name + tmpMarker + hex.EncodeToString(rnd[:]), nil
}

// writeFileAtomic writes raw to dir/name inside root through a dot-temp file
// in dir that is fsynced and renamed into place (replacing an existing file,
// also on Windows), then fsyncs dir (best effort).
func writeFileAtomic(root *os.Root, dir, name string, raw []byte) error {
	tmp, err := tempName(dir, name)
	if err != nil {
		return err
	}
	if err := writeSynced(root, tmp, raw); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	if err := root.Rename(tmp, dir+"/"+name); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	syncDir(root, dir)
	return nil
}

// writeSynced writes b to a new file name below root and fsyncs it.
func writeSynced(root *os.Root, name string, b []byte) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if serr := f.Sync(); err == nil {
		err = serr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// syncDir makes a rename in dir durable where the platform supports it
// (directory fsync fails on Windows, which is ignored).
func syncDir(root *os.Root, dir string) {
	d, err := root.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

func readDir(root *os.Root, name string) ([]os.DirEntry, error) {
	d, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.ReadDir(-1)
}

func sortedNames(root *os.Root, dir string) ([]string, error) {
	entries, err := readDir(root, dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names, nil
}

// openRegular opens name for reading when it is a regular file; absent is
// ErrNotFound.
func openRegular(root *os.Root, name string) (*os.File, int64, error) {
	f, err := root.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, ErrNotFound
	}
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, 0, ErrNotFound
	}
	return f, fi.Size(), nil
}
