// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"op-ai-gateway/internal/areacrypt"
	"time"
)

// The JSON shapes of the storage listener's area routes. The names are
// copied from server-agent internal/areastore and are part of the contract.

const (
	kindPut    = "put"
	kindDelete = "delete"

	typeFile    = "file"
	typeDir     = "dir"
	typeSymlink = "symlink"

	// sealOverhead is what a seal adds to its plaintext: the 12-byte GCM
	// nonce and the 16-byte tag.
	sealOverhead = 12 + 16
	// maxChunkSealed is the largest sealed chunk.
	maxChunkSealed = areacrypt.MaxChunk + sealOverhead

	// Listener limits the client stays within.
	maxAppendEntries = 1000
	maxAppendBytes   = 16 << 20
	maxIDs           = 1024
	maxReadRecords   = 1000
	maxListChunks    = 1000
	maxPayloadSize   = 1 << 20
	maxCheckpoint    = 256 << 20
	// maxCheckpointPlain bounds a decompressed checkpoint document.
	maxCheckpointPlain = 1 << 30
)

// wireEntry is one journal entry: plaintext CAS metadata and the sealed
// payload (base64 in JSON).
type wireEntry struct {
	FileID        string `json:"file_id"`
	NewVersionID  string `json:"new_version_id"`
	BaseVersionID string `json:"base_version_id"`
	Kind          string `json:"kind"`
	Payload       []byte `json:"payload,omitempty"`
}

// wireRecord is one journal record, the entries of one append.
type wireRecord struct {
	Seq     uint64      `json:"seq"`
	Time    time.Time   `json:"time"`
	Entries []wireEntry `json:"entries"`
}

// wireConflict is an entry an append rejected, with the file's head.
type wireConflict struct {
	FileID        string `json:"file_id"`
	HeadVersionID string `json:"head_version_id"`
	Deleted       bool   `json:"deleted,omitempty"`
}

// appendRequest is an append's body; Epoch is the writer's lease epoch,
// left out when it holds none (a shared area ignores it).
type appendRequest struct {
	Entries []wireEntry `json:"entries"`
	Epoch   uint64      `json:"epoch,omitempty"`
}

type appendResponse struct {
	Seq  uint64    `json:"seq"`
	Time time.Time `json:"time"`
}

type conflictResponse struct {
	Code      string         `json:"code"`
	Conflicts []wireConflict `json:"conflicts"`
}

type readResponse struct {
	Records   []wireRecord `json:"records"`
	HeadSeq   uint64       `json:"head_seq"`
	OldestSeq uint64       `json:"oldest_seq"`
}

type idsRequest struct {
	IDs []string `json:"ids"`
}

type missingResponse struct {
	Missing []string `json:"missing"`
}

// streamLine is one NDJSON line of the subscribe stream: a record, a
// heartbeat or a final error code.
type streamLine struct {
	wireRecord
	Heartbeat bool   `json:"heartbeat"`
	Code      string `json:"code"`
}

type apiError struct {
	Code string `json:"code"`
}

// entryRef names one journal entry to drop.
type entryRef struct {
	Seq       uint64 `json:"seq"`
	FileID    string `json:"file_id"`
	VersionID string `json:"version_id"`
}

// compactRequest truncates the journal through a checkpoint's seq (0: no
// truncation) and drops entries; on an exclusive area only while no mark
// below the planned head is newer than the marks generation planned at.
type compactRequest struct {
	TruncateThroughSeq uint64     `json:"truncate_through_seq"`
	Drop               []entryRef `json:"drop"`
	MarksGeneration    *uint64    `json:"marks_generation,omitempty"`
	PlannedHead        *uint64    `json:"planned_head,omitempty"`
}

type chunkInfo struct {
	ID    string    `json:"id"`
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
}

// chunkPage is one page of the stored chunks; Next is the after of the
// following page, "" at the end.
type chunkPage struct {
	Chunks []chunkInfo `json:"chunks"`
	Next   string      `json:"next"`
}

// deleteRequest deletes the chunks not touched within the last
// GraceSeconds of the storage server's clock.
type deleteRequest struct {
	IDs          []string `json:"ids"`
	GraceSeconds int64    `json:"grace_seconds"`
}

type deleteResponse struct {
	Deleted    int `json:"deleted"`
	KeptRecent int `json:"kept_recent"`
}

// putPayload is the plaintext of a put entry before SealEntry. Path is the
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
	// Mode, UID and GID are a volume entry's file mode (the permission
	// bits with setuid, setgid and sticky; a pointer, so a mode of 0 is
	// recorded too) and numeric owner; absent in every other entry and in
	// entries of writers that predate them (ADR-191).
	Mode *uint32 `json:"mode,omitempty"`
	UID  *int    `json:"uid,omitempty"`
	GID  *int    `json:"gid,omitempty"`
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

// deletePayload is the plaintext of a delete entry before SealEntry.
type deletePayload struct {
	Path   []byte `json:"path"`
	Writer string `json:"writer"`
}

// payloadLimit is the listener's bound on one sealed payload (a variable
// so tests can lower it).
var payloadLimit = maxPayloadSize

// chunkSizeJSON bounds one chunk size in a put payload: at most 7 digits
// (areacrypt.MaxChunk) and its comma.
const chunkSizeJSON = 8

// putPayloadBound is an upper bound of the sealed put payload of a file
// with n chunks written by a writer name of writerLen bytes, at any path
// (a conflict copy may lengthen it to maxPath): the fixed fields, the
// sealed path in base64, the writer JSON-escaped at worst, and per chunk
// 67 bytes of id plus its size. The fixed part holds a volume entry's mode
// and owner ids too.
func putPayloadBound(writerLen, n int) int {
	return 320 + (maxPath+sealOverhead+2)/3*4 + writerLen*6 + n*(chunkIDLen+3+chunkSizeJSON) + sealOverhead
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

// errPayload is any payload that does not open, decode or match its entry.
var errPayload = errors.New("areas: invalid entry payload")

// newPut builds the put entry of node n (its Path, FileID and VersionID
// set) against base, and returns the plaintext payload too.
// It is the single choke point of every put the client writes: a path that
// is not clean (too long, for one) is ErrInvalidPath and a payload over the
// listener's limit is ErrTooLarge, so nothing the client's own decoder
// would refuse ever reaches the journal.
func newPut(k *areacrypt.Keys, n *Node, base, writer string) (wireEntry, []byte, error) {
	if _, err := cleanTarget(n.Path); err != nil {
		return wireEntry{}, nil, err
	}
	chunks := n.Chunks
	if chunks == nil {
		chunks = []string{}
	}
	plain, err := json.Marshal(putPayload{
		Path: k.SealPath(n.FileID, n.Path), Type: n.Type, Size: n.Size, Exec: n.Exec,
		MTime: n.MTime.UTC(), Target: n.Target, Chunks: chunks, Sizes: n.Sizes, Writer: writer,
		Mode: entryMode(n.Mode), UID: ownerID(n.UID), GID: ownerID(n.GID),
	})
	if err != nil {
		return wireEntry{}, nil, err
	}
	if len(plain)+sealOverhead > payloadLimit {
		return wireEntry{}, nil, ErrTooLarge
	}
	e := wireEntry{
		FileID: n.FileID, NewVersionID: n.VersionID, BaseVersionID: base, Kind: kindPut,
		Payload: k.SealEntry(n.FileID, n.VersionID, plain),
	}
	return e, plain, nil
}

// newDelete builds the delete entry of the file at path whose head is base.
func newDelete(k *areacrypt.Keys, path, base, writer string) (wireEntry, error) {
	if _, err := cleanTarget(path); err != nil {
		return wireEntry{}, err
	}
	fid, vid := k.FileID(path), areacrypt.NewVersionID()
	plain, err := json.Marshal(deletePayload{Path: k.SealPath(fid, path), Writer: writer})
	if err != nil {
		return wireEntry{}, err
	}
	return wireEntry{
		FileID: fid, NewVersionID: vid, BaseVersionID: base, Kind: kindDelete,
		Payload: k.SealEntry(fid, vid, plain),
	}, nil
}

// decodePut turns the plaintext payload of a put of fileID/versionID into
// its node. The sealed path must open under fileID, be a clean path and
// hash back to fileID, so a storage server cannot move an entry to another
// name.
func decodePut(k *areacrypt.Keys, fileID, versionID string, plain []byte) (Node, error) {
	var p putPayload
	if err := json.Unmarshal(plain, &p); err != nil {
		return Node{}, errPayload
	}
	path, err := openPath(k, fileID, p.Path)
	if err != nil {
		return Node{}, err
	}
	switch p.Type {
	case typeFile, typeDir, typeSymlink:
	default:
		return Node{}, errPayload
	}
	if p.Size < 0 || len(p.Chunks) > 0 && p.Type != typeFile {
		return Node{}, errPayload
	}
	for _, id := range p.Chunks {
		if !isLowerHex(id, chunkIDLen) {
			return Node{}, errPayload
		}
	}
	return Node{
		Path: path, Type: p.Type, Size: p.Size, Exec: p.Exec, MTime: p.MTime, Target: p.Target,
		VersionID: versionID, FileID: fileID, Chunks: p.Chunks, Sizes: chunkSizes(&p),
		Mode: entryMode(p.Mode), UID: ownerID(p.UID), GID: ownerID(p.GID),
	}, nil
}

// chunkSizes returns the payload's chunk sizes when they are consistent
// (one per chunk, each a possible chunk size, summing to the file size),
// else nil: a reader then sizes the chunks with HEAD, as for an entry
// written without them.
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

func openPath(k *areacrypt.Keys, fileID string, sealed []byte) (string, error) {
	path, err := k.OpenPath(fileID, sealed)
	if err != nil {
		return "", errPayload
	}
	if _, err := cleanTarget(path); err != nil || k.FileID(path) != fileID {
		return "", errPayload
	}
	return path, nil
}

// checkpointDoc is the plaintext of a checkpoint: the tree at Seq as the
// put payloads of its live entries, and Time, the storage server's time of
// record Seq (RFC 3339 with nanoseconds, UTC), so the state still takes
// part in retention once its record is truncated. The document is gzipped
// and then sealed with SealCheckpoint.
type checkpointDoc struct {
	Seq     uint64            `json:"seq"`
	Time    string            `json:"time,omitempty"`
	Entries []checkpointEntry `json:"entries"`
}

type checkpointEntry struct {
	FileID    string          `json:"file_id"`
	VersionID string          `json:"version_id"`
	Payload   json.RawMessage `json:"payload"`
}

// sealCheckpoint gzips and seals the checkpoint document of t.
func sealCheckpoint(k *areacrypt.Keys, t *tree) ([]byte, error) {
	doc := checkpointDoc{Seq: t.seq, Entries: make([]checkpointEntry, 0, len(t.nodes))}
	if !t.time.IsZero() {
		doc.Time = t.time.UTC().Format(time.RFC3339Nano)
	}
	for _, p := range t.sortedPaths() {
		e := t.nodes[p]
		doc.Entries = append(doc.Entries, checkpointEntry{FileID: e.node.FileID, VersionID: e.node.VersionID, Payload: e.plain})
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if err := json.NewEncoder(zw).Encode(&doc); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return k.SealCheckpoint(t.seq, buf.Bytes()), nil
}

// openCheckpoint opens a sealed checkpoint taken at seq into a tree.
func openCheckpoint(k *areacrypt.Keys, seq uint64, sealed []byte) (*tree, error) {
	plain, err := k.OpenCheckpoint(seq, sealed)
	if err != nil {
		return nil, fmt.Errorf("areas: checkpoint: %w", err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(plain))
	if err != nil {
		return nil, errors.New("areas: checkpoint is not gzip")
	}
	var doc checkpointDoc
	if err := json.NewDecoder(io.LimitReader(zr, maxCheckpointPlain)).Decode(&doc); err != nil {
		return nil, errors.New("areas: checkpoint does not decode")
	}
	if doc.Seq != seq {
		return nil, errors.New("areas: checkpoint seq mismatch")
	}
	t := newTree()
	t.seq = seq
	if doc.Time != "" {
		if t.time, err = time.Parse(time.RFC3339Nano, doc.Time); err != nil {
			return nil, errors.New("areas: checkpoint time does not parse")
		}
	}
	for _, e := range doc.Entries {
		n, err := decodePut(k, e.FileID, e.VersionID, e.Payload)
		if err != nil {
			return nil, err
		}
		t.put(n, e.Payload)
	}
	return t, nil
}
