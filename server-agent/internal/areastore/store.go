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
//	  lease.json                   the exclusive lease and its epoch high-water mark
//	  snapshots.json               snapshot marks (journal seqs kept for restore)
//
// The store never decrypts anything: chunks, entry payloads and checkpoints
// are opaque bytes sealed by key holders. It only sees the plaintext
// metadata it needs for compare-and-swap appends (file and version ids, the
// entry kind) and for garbage collection (chunk ids and mtimes).
//
// Every write is durable before it is acknowledged: chunk and checkpoint
// files are written to a dot-temp file, fsynced and renamed into place, and
// the directory is fsynced; journal appends are fsynced. A failed directory
// fsync fails the write (Windows cannot fsync a directory and skips it). A crash leaves at most a torn final journal line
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
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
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
	lastTime  time.Time // time of the newest record; zero when none is known
	truncated uint64    // records with seq <= truncated are gone
	failed    bool      // an append could not be undone on disk

	heads      map[string]head // per file id, as of head
	sinceHeads int             // appends since heads.json was written

	ckpts            map[uint64]int64 // checkpoint seq -> size
	ckptSeq          uint64           // the newest checkpoint's seq; 0 = none
	entriesSinceCkpt int64
	created          time.Time

	lease    leaseDoc   // lease.json as of the last durable write
	marks    []Snapshot // snapshots.json, ascending by seq
	marksGen uint64     // its generation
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
	_, statErr := os.Lstat(areaDir)
	created := errors.Is(statErr, fs.ErrNotExist)
	for _, sub := range []string{chunksDir, journalDir, checkpointsDir} {
		subDir := filepath.Join(areaDir, sub)
		if _, err := os.Lstat(subDir); errors.Is(err, fs.ErrNotExist) {
			created = true
		}
		if err := os.MkdirAll(subDir, dirMode); err != nil {
			return nil, err
		}
	}
	if created {
		// Make the new directories' names durable.
		if err := syncPath(dir); err != nil {
			return nil, err
		}
		if err := syncPath(areaDir); err != nil {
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
	// Before the sweep: a lease temp file a crash left can raise the
	// epoch high-water mark.
	if err := s.loadLease(); err != nil {
		return err
	}
	if err := s.loadSnapshots(); err != nil {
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

// writeTemp streams exactly size bytes of r into a new fsynced dot-temp file
// in dir and returns its name. A short body is io.ErrUnexpectedEOF.
func (s *Store) writeTemp(dir, name string, r io.Reader, size int64) (string, error) {
	if _, err := s.root.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		if err := s.root.MkdirAll(dir, dirMode); err != nil {
			return "", err
		}
		if err := syncDir(s.root, path.Dir(dir)); err != nil { // make the new directory's name durable
			return "", err
		}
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
// also on Windows), then fsyncs dir. An error after the rename means the new
// file may or may not survive a crash.
func writeFileAtomic(root *os.Root, dir, name string, raw []byte) error {
	_, err := writeFileAtomicRenamed(root, dir, name, raw)
	return err
}

// writeFileAtomicRenamed is writeFileAtomic that also reports whether the
// new content was renamed into place: after a failed directory fsync it was
// (a reader of the file sees it), though it may not survive a crash.
func writeFileAtomicRenamed(root *os.Root, dir, name string, raw []byte) (renamed bool, err error) {
	tmp, err := tempName(dir, name)
	if err != nil {
		return false, err
	}
	if err := writeSynced(root, tmp, raw); err != nil {
		_ = root.Remove(tmp)
		return false, err
	}
	if err := root.Rename(tmp, dir+"/"+name); err != nil {
		_ = root.Remove(tmp)
		return false, err
	}
	return true, syncDir(root, dir)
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

// syncDir makes a rename (or a new name) in dir durable. A failed directory
// fsync is an error: the write it follows is not durable. Windows cannot
// fsync a directory (its renames are durable through the file system's
// journal), and a file system that does not support it (EINVAL, ENOTSUP)
// has nothing to fsync; both are ignored.
func syncDir(root *os.Root, dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := root.Open(dir)
	if err != nil {
		return err
	}
	return syncDirFile(d)
}

// syncPath is syncDir for a directory outside the area root.
func syncPath(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return syncDirFile(d)
}

// dirSync fsyncs an open directory (a variable so tests can inject a
// failure).
var dirSync = func(d *os.File) error { return d.Sync() }

func syncDirFile(d *os.File) error {
	err := dirSync(d)
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, errors.ErrUnsupported) {
		return nil
	}
	return err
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
