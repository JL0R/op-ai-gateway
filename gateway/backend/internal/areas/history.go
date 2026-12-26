// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"op-ai-gateway/internal/areacrypt"
	"slices"
	"sort"
	"time"
)

// An area's history is what its storage server still holds: the latest
// checkpoint's state and the state after every journal record since then
// (file-areas.md sections 6 and 7). The calls here rebuild a past state in
// memory, from the checkpoint and the journal pages up to it, for the one
// call; such a tree never enters the live-tree cache. Each call resolves
// the caller's access like every other operation.

// maxSnapshots bounds the states Snapshots lists (the newest ones).
const maxSnapshots = 1000

// Snapshot is a stored state of an area: the journal seq it follows and
// the storage server's time of that record (zero for a checkpoint that
// does not carry it).
type Snapshot struct {
	Seq  uint64
	Time time.Time
}

// Version is one stored entry of a path: a put (its size) or a delete, at
// the seq and time of its record, with the writer it names.
type Version struct {
	VersionID string
	Seq       uint64
	Time      time.Time
	Size      int64
	Writer    string
	Deleted   bool
}

// RestoreResult reports a RestoreAt: the entries written at their restored
// paths, the paths deleted, and the conflict copies stored for files that
// another writer changed while the restore ran.
type RestoreResult struct {
	Restored, Deleted int
	ConflictPaths     []string
}

// errStopScan ends a history scan once it has what it needs.
var errStopScan = errors.New("areas: history scan done")

// scanHistory loads the latest checkpoint, calls start with its seq and
// tree, then fn with every journal record after it up to the head. Either
// may end the scan early with errStopScan. A journal truncated meanwhile
// restarts the scan from the then latest checkpoint.
func scanHistory(ctx context.Context, st *areaState, start func(c0 uint64, base *tree) error, fn func(*wireRecord) error) error {
	for range maxLoadAttempts {
		c0, base, err := loadBaseCheckpoint(ctx, st.tp, st.keys)
		if err != nil {
			return err
		}
		if err = start(c0, base); err == nil {
			_, err = scanJournal(ctx, st.tp, c0, toHead, fn)
		}
		switch {
		case errors.Is(err, errStopScan):
			return nil
		case !errors.Is(err, errTruncated):
			return err
		}
	}
	return fmt.Errorf("%w: journal keeps moving past the checkpoint", ErrUnavailable)
}

// treeAtSeq rebuilds the area's tree as of seq. A seq that is not stored
// (0, below the latest checkpoint or past the head) is ErrNotFound.
func treeAtSeq(ctx context.Context, st *areaState, seq uint64) (*tree, error) {
	if seq == 0 {
		return nil, ErrNotFound
	}
	var t *tree
	found := false
	err := scanHistory(ctx, st, func(c0 uint64, base *tree) error {
		if seq < c0 {
			return ErrNotFound
		}
		t, found = base, seq == c0
		if found {
			return errStopScan
		}
		return nil
	}, func(rec *wireRecord) error {
		if err := t.apply(st.keys, rec); err != nil {
			return fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
		if rec.Seq == seq {
			found = true
			return errStopScan
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrNotFound
	}
	return t, nil
}

// Snapshots returns the stored states of an area, newest first, at most
// the newest 1000: the latest checkpoint's state (when it carries a time or
// any entry) and the state after every journal record after it.
func (c *Client) Snapshots(ctx context.Context, areaID string) ([]Snapshot, error) {
	st, err := c.area(ctx, areaID, false)
	if err != nil {
		return nil, err
	}
	var snaps []Snapshot // ascending, trimmed to the newest as it grows
	err = scanHistory(ctx, st, func(c0 uint64, base *tree) error {
		snaps = snaps[:0]
		if !base.time.IsZero() || len(base.nodes) > 0 {
			snaps = append(snaps, Snapshot{Seq: c0, Time: base.time})
		}
		return nil
	}, func(rec *wireRecord) error {
		snaps = append(snaps, Snapshot{Seq: rec.Seq, Time: rec.Time})
		if len(snaps) >= 2*maxSnapshots {
			snaps = append(snaps[:0], snaps[len(snaps)-maxSnapshots:]...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	snaps = snaps[max(len(snaps)-maxSnapshots, 0):]
	out := make([]Snapshot, len(snaps))
	for i, s := range snaps {
		out[len(snaps)-1-i] = s
	}
	return out, nil
}

// ListAt is List as of seq: the nodes below the directory dir at most
// depth levels down, sorted by path. A seq that is not stored, or a dir
// that was missing or not a directory then, is ErrNotFound.
func (c *Client) ListAt(ctx context.Context, areaID string, seq uint64, dir string, depth int) ([]Node, error) {
	dir, err := CleanPath(dir)
	if err != nil {
		return nil, err
	}
	st, err := c.area(ctx, areaID, false)
	if err != nil {
		return nil, err
	}
	t, err := treeAtSeq(ctx, st, seq)
	if err != nil {
		return nil, err
	}
	if n, ok := t.lookup(dir); !ok || n.Type != typeDir {
		return nil, ErrNotFound
	}
	out := t.below(dir, depth)
	for i := range out {
		out[i] = exportNode(out[i])
	}
	return out, nil
}

// OpenAt is Open as of seq: a reader of the file at path as it was then.
// Content that garbage collection removed since reads as
// ErrUnavailable.
func (c *Client) OpenAt(ctx context.Context, areaID string, seq uint64, path string) (io.ReadCloser, Node, error) {
	path, err := cleanTarget(path)
	if err != nil {
		return nil, Node{}, err
	}
	st, err := c.area(ctx, areaID, false)
	if err != nil {
		return nil, Node{}, err
	}
	t, err := treeAtSeq(ctx, st, seq)
	if err != nil {
		return nil, Node{}, err
	}
	n, ok := t.lookup(path)
	if !ok || n.Type != typeFile {
		return nil, Node{}, ErrNotFound
	}
	return &fileReader{ctx: ctx, c: c, st: st, ids: n.Chunks, size: n.Size}, exportNode(n), nil
}

// Versions returns the stored entries of path, newest first: its entry in
// the latest checkpoint and every put and delete of it in the journal
// after it. A path with none is ErrNotFound.
func (c *Client) Versions(ctx context.Context, areaID, path string) ([]Version, error) {
	path, err := cleanTarget(path)
	if err != nil {
		return nil, err
	}
	st, err := c.area(ctx, areaID, false)
	if err != nil {
		return nil, err
	}
	fid := st.keys.FileID(path)
	var vs []Version // ascending
	err = scanHistory(ctx, st, func(c0 uint64, base *tree) error {
		vs = vs[:0]
		if e, ok := base.nodes[path]; ok {
			vs = append(vs, Version{VersionID: e.node.VersionID, Seq: c0, Time: base.time, Size: e.node.Size, Writer: putWriter(e.plain)})
		}
		return nil
	}, func(rec *wireRecord) error {
		for i := range rec.Entries {
			if rec.Entries[i].FileID != fid {
				continue
			}
			v, err := entryVersion(st.keys, &rec.Entries[i])
			if err != nil {
				return fmt.Errorf("%w: %w", ErrUnavailable, err)
			}
			v.Seq, v.Time = rec.Seq, rec.Time
			vs = append(vs, v)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(vs) == 0 {
		return nil, ErrNotFound
	}
	slices.Reverse(vs)
	return vs, nil
}

// entryVersion opens a journal entry into its Version (without seq and
// time). Like a replay, it verifies that the sealed path belongs to the
// entry's file id.
func entryVersion(k *areacrypt.Keys, e *wireEntry) (Version, error) {
	plain, err := k.OpenEntry(e.FileID, e.NewVersionID, e.Payload)
	if err != nil {
		return Version{}, errPayload
	}
	switch e.Kind {
	case kindPut:
		n, err := decodePut(k, e.FileID, e.NewVersionID, plain)
		if err != nil {
			return Version{}, err
		}
		return Version{VersionID: e.NewVersionID, Size: n.Size, Writer: putWriter(plain)}, nil
	case kindDelete:
		var p deletePayload
		if err := json.Unmarshal(plain, &p); err != nil {
			return Version{}, errPayload
		}
		if _, err := openPath(k, e.FileID, p.Path); err != nil {
			return Version{}, err
		}
		return Version{VersionID: e.NewVersionID, Writer: p.Writer, Deleted: true}, nil
	}
	return Version{}, errPayload
}

// putWriter returns the writer a put payload names ("" when it does not
// decode; the payload was checked when it was applied).
func putWriter(plain []byte) string {
	var p struct {
		Writer string `json:"writer"`
	}
	_ = json.Unmarshal(plain, &p)
	return p.Writer
}

// --- restore ---

// restoreKind says what a restore entry does.
type restoreKind int

const (
	restoreParent restoreKind = iota // creates a missing parent directory
	restorePut                       // writes a node at its restored path
	restoreDelete                    // deletes a path that did not exist then
)

// restoreOp is one entry of a restore and what it does; node is the put's
// node at its destination (zero for a delete).
type restoreOp struct {
	kind  restoreKind
	entry wireEntry
	node  Node
}

// RestoreAt restores the file or directory tree at path as it was at seq.
//
// With to == "" it restores in place: every node of then that differs now
// is put back, against the current head (a path that does not exist now
// must still not exist), and every path below path that exists now but did
// not then is deleted. With to set, the state is written under to, which
// must not exist (ErrExists). A non-directory where a parent of the
// destination should be is ErrExists too. Either way the puts reuse the
// old chunks after a missing check (content no longer stored is
// ErrUnavailable, before any append), carry the writer and new version
// ids, and go in records of at most 1000 entries, puts first (parents
// before children), then deletes (children before their directories), so
// an interrupted restore never loses a file.
//
// A file put that another writer's change refuses is stored as a conflict
// copy of the restored content and named in ConflictPaths. A refused
// directory put or delete is left to the other writer's change.
func (c *Client) RestoreAt(ctx context.Context, areaID string, seq uint64, path, to, writer string) (RestoreResult, error) {
	path, err := CleanPath(path)
	if err != nil {
		return RestoreResult{}, err
	}
	if to != "" {
		if to, err = cleanTarget(to); err != nil {
			return RestoreResult{}, err
		}
	}
	st, err := c.area(ctx, areaID, true)
	if err != nil {
		return RestoreResult{}, err
	}
	old, err := treeAtSeq(ctx, st, seq)
	if err != nil {
		return RestoreResult{}, err
	}
	nodes, err := restoreSources(old, path)
	if err != nil {
		return RestoreResult{}, err
	}
	up := &upload{c: c, st: st, seen: map[string]bool{}}
	if err := up.vouch(ctx, nodes); err != nil {
		return RestoreResult{}, err
	}
	if err := st.refresh(ctx); err != nil { // the heads the puts replace
		return RestoreResult{}, err
	}
	var ops []restoreOp
	if to == "" {
		ops, err = c.restoreInPlace(ctx, st, nodes, path, writer)
	} else {
		ops, err = c.restoreCopy(ctx, st, nodes, path, to, writer)
	}
	if err != nil {
		return RestoreResult{}, err
	}
	return c.commitRestore(ctx, st, up, ops, writer)
}

// restoreSources returns the nodes of old that a restore of path takes,
// sorted by path: path itself (not the implicit root) and everything below
// it. A path old does not hold is ErrNotFound.
func restoreSources(old *tree, path string) ([]Node, error) {
	n, ok := old.lookup(path)
	if !ok {
		return nil, ErrNotFound
	}
	var nodes []Node
	if path != "/" {
		nodes = append(nodes, n)
	}
	if n.Type == typeDir {
		nodes = append(nodes, old.below(path, 0)...)
	}
	return nodes, nil
}

// vouch runs the missing check over the chunks of nodes: every one must
// still be stored (else ErrUnavailable), and the check refreshes them
// against garbage collection like a writer's own upload.
func (u *upload) vouch(ctx context.Context, nodes []Node) error {
	for _, n := range nodes {
		for _, id := range n.Chunks {
			if !u.seen[id] {
				u.seen[id] = true
				u.done = append(u.done, id)
			}
		}
	}
	if len(u.done) == 0 {
		return nil
	}
	at := u.c.now()
	missing, err := u.missing(ctx, u.done)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: the content of this state is no longer stored", ErrUnavailable)
	}
	u.checkedAt = at
	return nil
}

// sameNode reports whether a node now is the restored node already: the
// same type, mode and owner and, but for a directory, the same content and
// attributes.
func sameNode(now, then Node) bool {
	if now.Type != then.Type || !sameMode(now.Mode, then.Mode) || !sameID(now.UID, then.UID) || !sameID(now.GID, then.GID) {
		return false
	}
	if now.Type == typeDir {
		return true
	}
	return now.Size == then.Size && now.Exec == then.Exec && now.Target == then.Target &&
		now.MTime.Equal(then.MTime) && slices.Equal(now.Chunks, then.Chunks)
}

// sameMode reports whether two optional modes are equal.
func sameMode(a, b *uint32) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// sameID reports whether two optional owner ids are equal.
func sameID(a, b *int) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// restoreInPlace builds the entries restoring nodes (the state of path
// then) over the current tree: the missing parents of path, a put of every
// node that differs now against its current head, and a delete of every
// path below path that exists now but not then.
func (c *Client) restoreInPlace(ctx context.Context, st *areaState, nodes []Node, path, writer string) ([]restoreOp, error) {
	var parents []string
	heads := map[string]Node{} // the current node of every restored path that exists now
	var gone []Node            // what exists now below path but did not then
	if err := st.view(ctx, func(t *tree) (err error) {
		parents, gone, err = restoreInPlaceScan(t, nodes, path, heads)
		return err
	}); err != nil {
		return nil, err
	}
	ops, err := parentOps(st, parents, c.now(), writer)
	if err != nil {
		return nil, err
	}
	if ops, err = appendRestorePuts(st, ops, nodes, heads, writer); err != nil {
		return nil, err
	}
	sort.Slice(gone, func(i, j int) bool { return gone[i].Path > gone[j].Path }) // children first
	for _, n := range gone {
		e, err := newDelete(st.keys, n.Path, n.VersionID, writer)
		if err != nil {
			return nil, err
		}
		ops = append(ops, restoreOp{kind: restoreDelete, entry: e})
	}
	return ops, nil
}

// restoreInPlaceScan reads, in the current tree t, the missing parents of
// path, the current node of every restored path that exists now (into
// heads) and what exists now below path but not in nodes (gone).
func restoreInPlaceScan(t *tree, nodes []Node, path string, heads map[string]Node) (parents []string, gone []Node, err error) {
	if parents, err = t.missingParents(path); err != nil {
		return nil, nil, err
	}
	then := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		then[n.Path] = true
		if cur, ok := t.lookup(n.Path); ok {
			heads[n.Path] = cur
		}
	}
	for _, cur := range t.below(path, 0) {
		if !then[cur.Path] {
			gone = append(gone, cur)
		}
	}
	return parents, gone, nil
}

// appendRestorePuts appends to ops a put of every node that differs from
// its current head (heads), against that head.
func appendRestorePuts(st *areaState, ops []restoreOp, nodes []Node, heads map[string]Node, writer string) ([]restoreOp, error) {
	for _, n := range nodes {
		cur, exists := heads[n.Path]
		if exists && sameNode(cur, n) {
			continue
		}
		op, err := restorePutOp(st, n, n.Path, cur.VersionID, writer)
		if err != nil {
			return nil, err
		}
		ops = append(ops, op)
	}
	return ops, nil
}

// restoreCopy builds the entries writing nodes (the state of path then)
// under to: the missing parents of to (and to itself for the root, which
// has no node), then a put of every node at its new path.
func (c *Client) restoreCopy(ctx context.Context, st *areaState, nodes []Node, path, to, writer string) ([]restoreOp, error) {
	var parents []string
	if err := st.view(ctx, func(t *tree) (err error) {
		if _, ok := t.lookup(to); ok {
			return ErrExists
		}
		parents, err = t.missingParents(to)
		return err
	}); err != nil {
		return nil, err
	}
	rel := len(path)
	if path == "/" {
		parents, rel = append(parents, to), 0
	}
	ops, err := parentOps(st, parents, c.now(), writer)
	if err != nil {
		return nil, err
	}
	for _, n := range nodes { // sorted by path: parents first
		op, err := restorePutOp(st, n, to+n.Path[rel:], "", writer)
		if err != nil {
			return nil, err
		}
		ops = append(ops, op)
	}
	return ops, nil
}

func parentOps(st *areaState, parents []string, now time.Time, writer string) ([]restoreOp, error) {
	entries, err := dirPuts(st, parents, now, writer)
	if err != nil {
		return nil, err
	}
	ops := make([]restoreOp, len(entries))
	for i, e := range entries {
		ops[i] = restoreOp{kind: restoreParent, entry: e}
	}
	return ops, nil
}

// restorePutOp builds the put of the old node n at dest against base: the
// same content and attributes (its chunks reused), a new version id.
func restorePutOp(st *areaState, n Node, dest, base, writer string) (restoreOp, error) {
	m := exportNode(n)
	m.Path = dest
	m.FileID, m.VersionID = st.keys.FileID(dest), areacrypt.NewVersionID()
	e, _, err := newPut(st.keys, &m, base, writer)
	if err != nil {
		return restoreOp{}, err
	}
	return restoreOp{kind: restorePut, entry: e, node: m}, nil
}

// commitRestore appends ops in records within the listener's limits. When
// an append is refused, the refused entries leave it and the rest is
// appended again; a refused put of a file (or symlink) is stored as a
// conflict copy once every record is in.
func (c *Client) commitRestore(ctx context.Context, st *areaState, up *upload, ops []restoreOp, writer string) (RestoreResult, error) {
	defer func() { _ = st.refresh(ctx) }() // best effort; the subscription catches up too
	var res RestoreResult
	var lost []Node
	for _, b := range splitEntries(opEntries(ops)) {
		batch := ops[:len(b)]
		ops = ops[len(b):]
		refused, err := appendRestoreBatch(ctx, st, up, batch, &res)
		lost = append(lost, refused...)
		if err != nil {
			return res, err
		}
	}
	for _, n := range lost {
		r, err := c.writeConflictCopy(ctx, st, up, n, writer)
		if err != nil {
			return res, err
		}
		res.ConflictPaths = append(res.ConflictPaths, r.ConflictPath)
	}
	return res, nil
}

// appendRestoreBatch appends one record's batch, dropping the entries an
// append refuses and appending the rest again until the batch is in (or
// empty). It returns the refused puts of files and symlinks.
func appendRestoreBatch(ctx context.Context, st *areaState, up *upload, batch []restoreOp, res *RestoreResult) (lost []Node, err error) {
	for len(batch) > 0 {
		if err := up.fresh(ctx); err != nil {
			return lost, err
		}
		conflicts, err := st.appendOnce(ctx, opEntries(batch))
		if err == nil {
			res.count(batch)
			return lost, nil
		}
		if !errors.Is(err, errConflict) {
			return lost, err
		}
		var refused []Node
		if batch, refused, err = dropRefused(batch, conflicts); err != nil {
			return lost, err
		}
		lost = append(lost, refused...)
	}
	return lost, nil
}

func opEntries(ops []restoreOp) []wireEntry {
	out := make([]wireEntry, len(ops))
	for i := range ops {
		out[i] = ops[i].entry
	}
	return out
}

// count adds the puts and deletes of an appended batch.
func (r *RestoreResult) count(batch []restoreOp) {
	for i := range batch {
		switch batch[i].kind {
		case restorePut:
			r.Restored++
		case restoreDelete:
			r.Deleted++
		}
	}
}

// dropRefused removes the entries an append refused from batch and returns
// the refused puts of files and symlinks, which become conflict copies. A
// refusal that names none of the batch's entries is ErrStale.
func dropRefused(batch []restoreOp, conflicts []wireConflict) (kept []restoreOp, lost []Node, err error) {
	refused := map[string]bool{}
	for _, cf := range conflicts {
		refused[cf.FileID] = true
	}
	for _, op := range batch {
		switch {
		case !refused[op.entry.FileID]:
			kept = append(kept, op)
		case op.kind == restorePut && op.node.Type != typeDir:
			lost = append(lost, op.node)
		}
	}
	if len(kept) == len(batch) {
		return nil, nil, ErrStale
	}
	return kept, lost, nil
}
