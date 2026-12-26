// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areaclient

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"op-ai-server-agent/internal/areacrypt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Entry kinds and node types of the wire format.
const (
	KindPut    = "put"
	KindDelete = "delete"

	TypeFile    = "file"
	TypeDir     = "dir"
	TypeSymlink = "symlink"
)

// Path limits of an area path (the gateway's rules).
const (
	maxSegment = 255
	maxPath    = 4096
	// maxCheckpointPlain bounds a decompressed checkpoint document.
	maxCheckpointPlain = 1 << 30
	// maxPayload is the listener's bound on one sealed payload.
	maxPayload = 1 << 20
)

// ErrPayload is an entry, path or checkpoint that does not open, decode or
// match: a storage server (or a writer) that sent something the area keys
// do not vouch for.
var ErrPayload = errors.New("areaclient: invalid entry payload")

// ErrGap is a record that does not follow the tree's seq.
var ErrGap = errors.New("areaclient: journal record out of sequence")

// Node is one live entry of an area. Its path is the key it is stored under
// in Tree.Nodes.
type Node struct {
	Type   string // file, dir or symlink
	Size   int64
	Exec   bool
	MTime  time.Time
	Target string // a symlink's target
	// VersionID and FileID name the entry's head version and its file.
	VersionID, FileID string
	// Chunks are the ids of a file's content chunks; Sizes their plaintext
	// sizes, nil for an entry written without them.
	Chunks []string
	Sizes  []int64
	// Mode is a workload volume entry's file mode: the permission bits with
	// setuid (04000), setgid (02000) and sticky (01000); nil for an entry
	// that carries none, which a working copy materializes with its
	// defaults (a mode of 0 is a mode).
	Mode *uint32
	// UID and GID are a volume entry's numeric owner; nil when it has none.
	UID, GID *int
}

// modeBits are the bits of an entry's mode: permissions, setuid, setgid
// and sticky.
const modeBits = 0o7777

// maxOwnerID is the largest numeric owner id an entry keeps (the 32-bit id
// space without -1, which chown reads as "unchanged").
const maxOwnerID = 1<<32 - 2

// entryMode is a copy of the optional mode v with only the modeBits.
func entryMode(v *uint32) *uint32 {
	if v == nil {
		return nil
	}
	m := *v & modeBits
	return &m
}

// ownerID is a payload's owner id when it is one, else nil.
func ownerID(v *int) *int {
	if v == nil || *v < 0 || *v > maxOwnerID {
		return nil
	}
	id := *v
	return &id
}

// Tree is an area's namespace at journal seq Seq: every live entry by clean
// path ("/docs/a.txt"; the root is implicit). It is not safe for concurrent
// use.
type Tree struct {
	Seq uint64
	// Time is the storage server's time of record Seq (zero at seq 0 and
	// for a checkpoint that does not carry it).
	Time  time.Time
	Nodes map[string]Node

	keys *areacrypt.Keys
	byID map[string]string // file id -> path
}

// NewTree returns the empty tree (seq 0) of the area keys belong to.
func NewTree(keys *areacrypt.Keys) *Tree {
	return &Tree{keys: keys, Nodes: map[string]Node{}, byID: map[string]string{}}
}

// Paths returns the paths of the tree, sorted.
func (t *Tree) Paths() []string {
	out := make([]string, 0, len(t.Nodes))
	for p := range t.Nodes {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Apply applies the next record; one that does not follow Seq is ErrGap. A
// record that fails partway leaves the tree half-applied, so the caller
// drops the tree on any error.
func (t *Tree) Apply(rec Record) error {
	if rec.Seq != t.Seq+1 {
		return ErrGap
	}
	for i := range rec.Entries {
		e := &rec.Entries[i]
		plain, err := t.keys.OpenEntry(e.FileID, e.NewVersionID, e.Payload)
		if err != nil {
			return ErrPayload
		}
		switch e.Kind {
		case KindPut:
			path, n, err := t.decodePut(e.FileID, e.NewVersionID, plain)
			if err != nil {
				return err
			}
			t.put(path, n)
		case KindDelete:
			if path, ok := t.byID[e.FileID]; ok {
				delete(t.Nodes, path)
				delete(t.byID, e.FileID)
			}
		default:
			return ErrPayload
		}
	}
	t.Seq, t.Time = rec.Seq, rec.Time
	return nil
}

func (t *Tree) put(path string, n Node) {
	t.Nodes[path] = n
	t.byID[n.FileID] = path
}

// LoadCheckpoint replaces the tree with the state of cp.
func (t *Tree) LoadCheckpoint(cp Checkpoint) error {
	t.Seq, t.Time = cp.Seq, cp.Time
	t.Nodes, t.byID = map[string]Node{}, map[string]string{}
	for _, e := range cp.Entries {
		path, n, err := t.decodePut(e.FileID, e.VersionID, e.Payload)
		if err != nil {
			return err
		}
		t.put(path, n)
	}
	return nil
}

// Checkpoint is an opened checkpoint: the tree at Seq as the put payloads of
// its live entries, and Time, the storage server's time of record Seq (zero
// when the checkpoint does not carry it).
type Checkpoint struct {
	Seq     uint64
	Time    time.Time
	Entries []CheckpointEntry
}

// CheckpointEntry is one live entry of a checkpoint; Payload is the
// plaintext put payload.
type CheckpointEntry struct {
	FileID    string          `json:"file_id"`
	VersionID string          `json:"version_id"`
	Payload   json.RawMessage `json:"payload"`
}

// LatestCheckpoint fetches and opens the newest checkpoint, or ErrNoCheckpoint.
func (c *Client) LatestCheckpoint(ctx context.Context) (Checkpoint, error) {
	resp, err := c.do(ctx, http.MethodGet, "/checkpoints/latest", nil, "")
	if err != nil {
		return Checkpoint{}, err
	}
	defer resp.Body.Close()
	seq, err := strconv.ParseUint(resp.Header.Get("X-OP-Area-Checkpoint-Seq"), 10, 64)
	if err != nil || seq == 0 {
		return Checkpoint{}, fmt.Errorf("%w: checkpoint without a seq", ErrUnavailable)
	}
	sealed, err := io.ReadAll(io.LimitReader(resp.Body, maxCheckpoint+1))
	if err != nil || len(sealed) > maxCheckpoint {
		return Checkpoint{}, fmt.Errorf("%w: unreadable checkpoint", ErrUnavailable)
	}
	cp, err := openCheckpoint(c.keys, seq, sealed)
	if err != nil {
		return Checkpoint{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return cp, nil
}

type checkpointDoc struct {
	Seq     uint64            `json:"seq"`
	Time    string            `json:"time,omitempty"`
	Entries []CheckpointEntry `json:"entries"`
}

func openCheckpoint(k *areacrypt.Keys, seq uint64, sealed []byte) (Checkpoint, error) {
	plain, err := k.OpenCheckpoint(seq, sealed)
	if err != nil {
		return Checkpoint{}, fmt.Errorf("checkpoint: %w", err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(plain))
	if err != nil {
		return Checkpoint{}, errors.New("checkpoint is not gzip")
	}
	var doc checkpointDoc
	if err := json.NewDecoder(io.LimitReader(zr, maxCheckpointPlain)).Decode(&doc); err != nil {
		return Checkpoint{}, errors.New("checkpoint does not decode")
	}
	if doc.Seq != seq {
		return Checkpoint{}, errors.New("checkpoint seq mismatch")
	}
	cp := Checkpoint{Seq: seq, Entries: doc.Entries}
	if doc.Time != "" { // a checkpoint of an older writer has no time
		if cp.Time, err = time.Parse(time.RFC3339Nano, doc.Time); err != nil {
			return Checkpoint{}, errors.New("checkpoint time does not parse")
		}
	}
	return cp, nil
}

// maxLoadAttempts bounds the reloads of LoadTree when the journal is
// compacted past the read.
const maxLoadAttempts = 5

// LoadTree builds the area's tree from the newest checkpoint plus the
// journal after it, up to the head. A journal compacted meanwhile restarts
// the load from the then newest checkpoint.
func (c *Client) LoadTree(ctx context.Context) (*Tree, error) {
	for range maxLoadAttempts {
		t := NewTree(c.keys)
		cp, err := c.LatestCheckpoint(ctx)
		switch {
		case errors.Is(err, ErrNoCheckpoint):
		case err != nil:
			return nil, err
		default:
			if err := t.LoadCheckpoint(cp); err != nil {
				return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
			}
		}
		err = c.readInto(ctx, t)
		if errors.Is(err, ErrTruncated) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return t, nil
	}
	return nil, fmt.Errorf("%w: journal keeps moving past the checkpoint", ErrUnavailable)
}

// readInto applies the journal after t.Seq up to the head.
func (c *Client) readInto(ctx context.Context, t *Tree) error {
	for {
		page, err := c.Read(ctx, t.Seq+1)
		if err != nil {
			return err
		}
		if page.HeadSeq < t.Seq {
			return fmt.Errorf("%w: the area's checkpoint is ahead of its journal", ErrUnavailable)
		}
		for _, rec := range page.Records {
			if err := t.Apply(rec); err != nil {
				return fmt.Errorf("%w: %w", ErrUnavailable, err)
			}
		}
		if len(page.Records) == 0 || t.Seq >= page.HeadSeq {
			return nil
		}
	}
}

// --- payloads (the gateway's JSON field names) ---

// putPayload is the plaintext of a put entry before sealing. Path is the
// path sealed with the name key (base64 in JSON).
type putPayload struct {
	Path   []byte    `json:"path"`
	Type   string    `json:"type"`
	Size   int64     `json:"size"`
	Exec   bool      `json:"exec"`
	MTime  time.Time `json:"mtime"`
	Target string    `json:"target"`
	Chunks []string  `json:"chunks"`
	// Sizes is the plaintext size of each chunk; absent in entries of
	// writers that predate it.
	Sizes  []int64 `json:"sizes,omitempty"`
	Writer string  `json:"writer"`
	// Mode, UID and GID are a volume entry's file mode and numeric owner;
	// absent in every other entry and in entries of older writers.
	Mode *uint32 `json:"mode,omitempty"`
	UID  *int    `json:"uid,omitempty"`
	GID  *int    `json:"gid,omitempty"`
}

type deletePayload struct {
	Path   []byte `json:"path"`
	Writer string `json:"writer"`
}

// PutEntry builds the put entry of the node n at path whose head is base
// ("" when the path does not exist or is deleted); writer is recorded in it.
// The file id comes from path; n.VersionID is used when set, else a new
// version id is made. Its payload carries the chunk sizes.
func (c *Client) PutEntry(path string, n Node, base, writer string) (Entry, error) {
	if err := CleanPath(path); err != nil {
		return Entry{}, err
	}
	fid := c.keys.FileID(path)
	vid := n.VersionID
	if vid == "" {
		vid = areacrypt.NewVersionID()
	}
	chunks := n.Chunks
	if chunks == nil {
		chunks = []string{}
	}
	plain, err := json.Marshal(putPayload{
		Path: c.keys.SealPath(fid, path), Type: n.Type, Size: n.Size, Exec: n.Exec,
		MTime: n.MTime.UTC(), Target: n.Target, Chunks: chunks, Sizes: n.Sizes, Writer: writer,
		Mode: entryMode(n.Mode), UID: ownerID(n.UID), GID: ownerID(n.GID),
	})
	if err != nil {
		return Entry{}, err
	}
	if len(plain)+sealOverhead > maxPayload {
		return Entry{}, ErrTooLarge
	}
	return Entry{
		FileID: fid, NewVersionID: vid, BaseVersionID: base, Kind: KindPut,
		Payload: c.keys.SealEntry(fid, vid, plain),
	}, nil
}

// DeleteEntry builds the delete entry of the file at path whose head is base.
func (c *Client) DeleteEntry(path, base, writer string) (Entry, error) {
	if err := CleanPath(path); err != nil {
		return Entry{}, err
	}
	fid, vid := c.keys.FileID(path), areacrypt.NewVersionID()
	plain, err := json.Marshal(deletePayload{Path: c.keys.SealPath(fid, path), Writer: writer})
	if err != nil {
		return Entry{}, err
	}
	return Entry{
		FileID: fid, NewVersionID: vid, BaseVersionID: base, Kind: KindDelete,
		Payload: c.keys.SealEntry(fid, vid, plain),
	}, nil
}

// decodePut turns the plaintext put payload of fileID/versionID into its
// path and node. The sealed path must open under fileID, be a clean path and
// hash back to fileID, so a storage server cannot move an entry to another
// name.
func (t *Tree) decodePut(fileID, versionID string, plain []byte) (string, Node, error) {
	var p putPayload
	if err := json.Unmarshal(plain, &p); err != nil {
		return "", Node{}, ErrPayload
	}
	path, err := t.keys.OpenPath(fileID, p.Path)
	if err != nil || CleanPath(path) != nil || t.keys.FileID(path) != fileID {
		return "", Node{}, ErrPayload
	}
	switch p.Type {
	case TypeFile, TypeDir, TypeSymlink:
	default:
		return "", Node{}, ErrPayload
	}
	if p.Size < 0 || len(p.Chunks) > 0 && p.Type != TypeFile {
		return "", Node{}, ErrPayload
	}
	for _, id := range p.Chunks {
		if !isLowerHex(id, chunkIDLen) {
			return "", Node{}, ErrPayload
		}
	}
	return path, Node{
		Type: p.Type, Size: p.Size, Exec: p.Exec, MTime: p.MTime, Target: p.Target,
		VersionID: versionID, FileID: fileID, Chunks: p.Chunks, Sizes: chunkSizes(&p),
		Mode: entryMode(p.Mode), UID: ownerID(p.UID), GID: ownerID(p.GID),
	}, nil
}

// chunkSizes returns the payload's chunk sizes when they are consistent (one
// per chunk, each a possible chunk size, summing to the file size), else
// nil: the caller then sizes the chunks by fetching them, as for an entry
// written without sizes.
func chunkSizes(p *putPayload) []int64 {
	if len(p.Sizes) == 0 || len(p.Sizes) != len(p.Chunks) {
		return nil
	}
	var sum int64
	for _, s := range p.Sizes {
		if s <= 0 || s > areacrypt.MaxChunk {
			return nil
		}
		sum += s
	}
	if sum != p.Size {
		return nil
	}
	return p.Sizes
}

func isLowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// CleanPath validates an area path like the gateway does: absolute,
// "/"-separated, valid UTF-8 without control characters, no ".", ".." or
// empty segment and no trailing "/", segments within 255 bytes and the whole
// within 4096. The root "/" is not an entry path and is refused too. A path
// from a remote entry is checked here before anything touches a host path.
func CleanPath(p string) error {
	if len(p) < 2 || p[0] != '/' || len(p) > maxPath || !utf8.ValidString(p) {
		return ErrInvalidPath
	}
	for _, r := range p {
		if unicode.IsControl(r) {
			return ErrInvalidPath
		}
	}
	for seg := range strings.SplitSeq(p[1:], "/") {
		if seg == "" || seg == "." || seg == ".." || len(seg) > maxSegment {
			return ErrInvalidPath
		}
	}
	return nil
}

// ErrInvalidPath is a path that is not a clean area path.
var ErrInvalidPath = errors.New("areaclient: invalid path")
