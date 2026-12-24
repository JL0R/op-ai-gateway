// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"op-ai-server-agent/internal/areaclient"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

const (
	// fetchPage is the number of chunks fetched (and held) at a time while a
	// remote file is written out: at most 16 MiB.
	fetchPage = 4
	// maxLoadAttempts bounds the tree reloads when compaction keeps passing
	// the read.
	maxLoadAttempts = 5
	// tempPrefix and tempSuffix name the engine's staging files inside the
	// working tree; the scan never pushes them.
	tempPrefix = ".opsync-"
	tempSuffix = ".tmp"
)

var (
	// errGap is a record that does not follow the tree's seq.
	errGap = errors.New("areasync: journal record out of sequence")
	// errBadRecord is a record the area keys do not vouch for; the tree it
	// was applied to is dropped.
	errBadRecord = errors.New("areasync: journal record does not open")
	// errBlocked is a remote path below a symlink or a file in the working
	// tree; nothing is written through it.
	errBlocked = errors.New("areasync: a symlink or file is in the way")
	// errNoConflictName is a conflict with no free conflict name left.
	errNoConflictName = errors.New("areasync: no free conflict name")
	// execTracked is whether the host keeps an exec bit worth comparing.
	execTracked = runtime.GOOS != "windows"
)

// Pull brings the working tree up to the area's head: remote puts and
// deletes are applied, and a path changed on both sides keeps the remote
// version under its name while the local one becomes a conflict copy (pushed
// by the next Push).
func (c *Copy) Pull(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.begin(); err != nil {
		return err
	}
	err := c.pullLocked(ctx)
	c.finish(err, func(s *State) {
		if err == nil {
			s.LastPull = c.now()
		}
	})
	return err
}

func (c *Copy) pullLocked(ctx context.Context) error {
	if err := c.refreshTree(ctx); err != nil {
		return err
	}
	c.loadIgnorer()
	err := c.applyRemote(ctx, c.remoteChanged())
	if serr := saveIndex(c.base, c.spec.AreaID, c.index); err == nil {
		err = local(serr)
	}
	return err
}

// onRecord applies a record from the journal subscription. A record that
// does not follow the tree (a gap) reloads the tree from the latest
// checkpoint first.
func (c *Copy) onRecord(ctx context.Context, rec areaclient.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tree != nil && rec.Seq <= c.tree.Seq {
		return nil // already applied
	}
	if err := c.begin(); err != nil {
		return err
	}
	var err error
	if c.tree != nil && rec.Seq == c.tree.Seq+1 {
		if err = c.applyRecord(c.tree, rec); err != nil {
			c.tree = nil
		}
	} else {
		c.tree = nil // a gap: reload from the latest checkpoint
	}
	if c.tree == nil {
		err = c.refreshTree(ctx)
	}
	if err == nil {
		c.loadIgnorer()
		err = c.applyRemote(ctx, c.remoteChanged())
		if serr := saveIndex(c.base, c.spec.AreaID, c.index); err == nil {
			err = local(serr)
		}
	}
	c.finish(err, func(s *State) {
		if err == nil {
			s.LastPull = c.now()
		}
	})
	return err
}

// treeSeq is the seq the remote tree is at (0 before the first load).
func (c *Copy) treeSeq() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tree == nil {
		return 0
	}
	return c.tree.Seq
}

// --- the remote tree ---

// refreshTree brings c.tree to the journal head: the records after it, or a
// reload from the latest checkpoint when there is no tree yet, the journal
// was compacted past it, or a record did not follow or did not open.
func (c *Copy) refreshTree(ctx context.Context) error {
	if c.tree != nil {
		err := c.readInto(ctx, c.tree)
		if err == nil {
			return nil
		}
		if !errors.Is(err, areaclient.ErrTruncated) && !errors.Is(err, errGap) &&
			!errors.Is(err, areaclient.ErrGap) && !errors.Is(err, errBadRecord) {
			return err // a failed read leaves the tree whole
		}
		c.tree = nil
	}
	for range maxLoadAttempts {
		t, err := c.loadTree(ctx)
		if errors.Is(err, areaclient.ErrTruncated) {
			continue
		}
		if err != nil {
			return err
		}
		c.tree = t
		return nil
	}
	return fmt.Errorf("%w: journal keeps moving past the checkpoint", areaclient.ErrUnavailable)
}

// loadTree builds the tree from the latest checkpoint and the journal after
// it.
func (c *Copy) loadTree(ctx context.Context) (*areaclient.Tree, error) {
	t := areaclient.NewTree(c.spec.Keys)
	var cp areaclient.Checkpoint
	err := c.do(ctx, func(cl *areaclient.Client) (err error) {
		cp, err = cl.LatestCheckpoint(ctx)
		return err
	})
	switch {
	case errors.Is(err, areaclient.ErrNoCheckpoint):
	case err != nil:
		return nil, err
	default:
		if err := t.LoadCheckpoint(cp); err != nil {
			return nil, fmt.Errorf("%w: %w", areaclient.ErrUnavailable, err)
		}
	}
	if err := c.readInto(ctx, t); err != nil {
		return nil, err
	}
	return t, nil
}

// readInto applies the journal after t.Seq up to the head.
func (c *Copy) readInto(ctx context.Context, t *areaclient.Tree) error {
	for {
		var page areaclient.Page
		err := c.do(ctx, func(cl *areaclient.Client) (err error) {
			page, err = cl.Read(ctx, t.Seq+1)
			return err
		})
		if err != nil {
			return err
		}
		if page.HeadSeq < t.Seq {
			return fmt.Errorf("%w: the area's checkpoint is ahead of its journal", areaclient.ErrUnavailable)
		}
		for _, rec := range page.Records {
			if err := c.applyRecord(t, rec); err != nil {
				return err
			}
		}
		if len(page.Records) == 0 || t.Seq >= page.HeadSeq {
			return nil
		}
	}
}

// applyRecord applies rec to t entry by entry. An entry the area keys do not
// vouch for fails the record (errBadRecord; the caller drops the tree). An
// entry that opens but does not decode, such as a put of a path that fails
// the area path rules, is skipped and counted, so one bad writer cannot
// stop the copy.
func (c *Copy) applyRecord(t *areaclient.Tree, rec areaclient.Record) error {
	if rec.Seq != t.Seq+1 {
		return errGap
	}
	for _, e := range rec.Entries {
		if _, err := c.spec.Keys.OpenEntry(e.FileID, e.NewVersionID, e.Payload); err != nil {
			return errBadRecord
		}
		t.Seq = rec.Seq - 1
		err := t.Apply(areaclient.Record{Seq: rec.Seq, Time: rec.Time, Entries: []areaclient.Entry{e}})
		switch {
		case errors.Is(err, areaclient.ErrPayload):
			c.badEntries++
			c.report(CodeEntrySkipped)
		case err != nil:
			return err
		}
	}
	t.Seq, t.Time = rec.Seq, rec.Time
	return nil
}

// remoteChanged returns the paths whose remote head differs from their
// base, sorted.
func (c *Copy) remoteChanged() []string {
	var out []string
	for p, n := range c.tree.Nodes {
		if b, ok := c.index[p]; !ok || b.VersionID != n.VersionID {
			out = append(out, p)
		}
	}
	for p := range c.index {
		if _, ok := c.tree.Nodes[p]; !ok {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func (c *Copy) isRemoteChanged(p string) bool {
	n, inTree := c.tree.Nodes[p]
	b, inIndex := c.index[p]
	return inTree != inIndex || inTree && n.VersionID != b.VersionID
}

// --- applying remote changes ---

// applyRemote applies the remote state of paths to the working tree:
// deletes first (deepest first), then puts (parents first). A path that
// cannot be materialized is skipped and counted; a storage failure ends the
// pass.
func (c *Copy) applyRemote(ctx context.Context, paths []string) error {
	defer c.relockDirs()
	var dels, puts []string
	for _, p := range paths {
		if _, ok := c.tree.Nodes[p]; ok {
			puts = append(puts, p)
		} else {
			dels = append(dels, p)
		}
	}
	slices.Reverse(dels) // sorted ascending: reversed, children come first
	ign := c.ign.Load()
	for _, p := range dels {
		if ign.ignored(p, c.index[p].Type == areaclient.TypeDir) {
			delete(c.index, p) // the local output stays; it is no longer synced
			continue
		}
		c.applyDelete(p)
	}
	for _, p := range puts {
		if ign.ignored(p, c.tree.Nodes[p].Type == areaclient.TypeDir) {
			continue
		}
		if err := c.applyPut(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

// applyDelete applies the remote delete of p. A local file changed since
// its base is kept and pushed back as a new file; an unchanged one goes. A
// directory goes only when it is empty (whatever is left in it is local
// work or ignored output).
func (c *Copy) applyDelete(p string) {
	b := c.index[p]
	delete(c.index, p)
	delete(c.skippedPaths, p)
	rel, ok := hostRel(p)
	if !ok {
		return
	}
	l, blocked, err := c.localAt(p)
	if err != nil || blocked || l == nil {
		return
	}
	if !c.spec.ReadOnly && localChanged(l, &b) {
		return // kept; the next push brings it back
	}
	c.unlockDir(parentOf(p))
	if err := c.work.Remove(rel); err != nil && l.Type != areaclient.TypeDir {
		c.report(codeFor(local(err)))
	}
}

// applyPut applies the remote node at p. A local path that changed since
// its base (or was created locally) and differs from the remote node is
// moved aside as a conflict copy first.
func (c *Copy) applyPut(ctx context.Context, p string) error {
	r := c.tree.Nodes[p]
	if _, ok := hostRel(p); !ok {
		c.skip(p)
		return nil
	}
	l, blocked, err := c.localAt(p)
	if err != nil || blocked {
		c.skip(p)
		return nil
	}
	if l != nil {
		if l.Type == areaclient.TypeDir && r.Type == areaclient.TypeDir {
			c.adopt(p, r, l)
			c.lockDir(p)
			delete(c.skippedPaths, p)
			return nil
		}
		b, hasBase := c.index[p]
		if !c.spec.ReadOnly && (!hasBase || localChanged(l, &b)) {
			if c.sameContent(p, l, r) {
				c.adopt(p, r, l)
				delete(c.skippedPaths, p)
				return nil
			}
			if err := c.moveAside(p, l); err != nil {
				c.skip(p)
				return nil
			}
			l = nil
		}
	}
	return c.materialize(ctx, p, r, l)
}

// moveAside moves the local p out of the way of the incoming version: it
// becomes the first free conflict copy, or, inside a .git directory, it is
// dropped (a conflict copy there would corrupt the repository).
func (c *Copy) moveAside(p string, l *localNode) error {
	rel, _ := hostRel(p)
	if inGit(p) {
		c.report(CodeGitConflictDropped)
		c.unlockDir(parentOf(p))
		if l.Type == areaclient.TypeDir {
			return c.work.RemoveAll(rel)
		}
		return c.work.Remove(rel)
	}
	name, err := c.freeConflictName(p)
	if err != nil {
		return err
	}
	to, _ := hostRel(name)
	if err := c.work.Rename(rel, to); err != nil {
		return err
	}
	c.opConflicts = append(c.opConflicts, name)
	return nil
}

// freeConflictName returns the first conflict name of p that neither the
// area, the index nor the working tree holds.
func (c *Copy) freeConflictName(p string) (string, error) {
	now := c.now()
	for n := 1; n <= maxConflictAttempts; n++ {
		name := conflictName(p, c.spec.Writer, now, n)
		rel, ok := hostRel(name)
		if areaclient.CleanPath(name) != nil || !ok {
			return "", errNoConflictName
		}
		if _, taken := c.tree.Nodes[name]; taken {
			continue
		}
		if _, taken := c.index[name]; taken {
			continue
		}
		if _, err := c.work.Lstat(rel); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		return name, nil
	}
	return "", errNoConflictName
}

// sameContent reports whether the local l already is the remote r (both
// sides made the same change): the same link target, or a file of the same
// chunks.
func (c *Copy) sameContent(p string, l *localNode, r areaclient.Node) bool {
	switch {
	case l.Type != r.Type:
		return false
	case l.Type == areaclient.TypeSymlink:
		return l.Target == r.Target
	case l.Type == areaclient.TypeFile && l.Size == r.Size && (!execTracked || l.Exec == r.Exec):
		ids, _, err := c.chunkLocal(p, l, nil)
		return err == nil && slices.Equal(ids, r.Chunks)
	}
	return false
}

// adopt records r as the base of p, with the local node l that matches it.
func (c *Copy) adopt(p string, r areaclient.Node, l *localNode) {
	c.index[p] = indexEntry{
		Type: r.Type, FileID: r.FileID, VersionID: r.VersionID, Size: l.Size, MTimeNS: l.MTimeNS,
		Exec: l.Exec, Target: r.Target, Chunks: r.Chunks,
	}
}

// materialize writes the remote node r at p, replacing the local l (nil
// when there is none). Files and symlinks are staged next to their place
// and renamed into it.
func (c *Copy) materialize(ctx context.Context, p string, r areaclient.Node, l *localNode) error {
	rel, _ := hostRel(p)
	if err := c.mkdirParents(p); err != nil {
		c.skip(p)
		return nil
	}
	c.unlockDir(parentOf(p))
	if l != nil && l.Type == areaclient.TypeDir {
		// A directory where a file or link goes: it must be empty, else what
		// is left in it is kept as a conflict copy (a read-only copy keeps
		// nothing of its own).
		if err := c.work.Remove(rel); err != nil {
			if c.spec.ReadOnly {
				err = c.removeAllRO(p)
			} else {
				err = c.moveAside(p, l)
			}
			if err != nil {
				c.skip(p)
				return nil
			}
		}
		l = nil
	}
	var fi os.FileInfo
	var err error
	switch r.Type {
	case areaclient.TypeDir:
		if l != nil {
			_ = c.work.Remove(rel)
		}
		if err = c.work.Mkdir(rel, 0o755); err == nil {
			c.lockDir(p)
			fi, err = c.work.Lstat(rel)
		}
	case areaclient.TypeSymlink:
		fi, err = c.placeSymlink(rel, r.Target)
	default:
		fi, err = c.placeFile(ctx, rel, r)
		if isStorage(err) {
			return err
		}
	}
	if err != nil {
		c.skip(p)
		return nil
	}
	n := nodeOf(fi, r.Target)
	c.adopt(p, r, n)
	delete(c.skippedPaths, p)
	return nil
}

// isStorage reports whether err is a storage failure (it ends the pass)
// rather than a local one (the path is skipped).
func isStorage(err error) bool {
	var le *localError
	return err != nil && !errors.As(err, &le)
}

// placeFile fetches r's chunks into a staging file next to rel and renames
// it into place. It returns the staged file's info (size, mtime) for the
// index.
func (c *Copy) placeFile(ctx context.Context, rel string, r areaclient.Node) (os.FileInfo, error) {
	tmp := tempName(rel)
	f, err := c.work.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, local(err)
	}
	fi, err := c.writeFile(ctx, f, tmp, r)
	if err == nil {
		err = local(c.work.Rename(tmp, rel))
	}
	if err != nil {
		_ = c.work.Remove(tmp)
		return nil, err
	}
	return fi, nil
}

// writeFile writes r's content to the open staging file f (at tmp), sets its
// mode and mtime and closes it.
func (c *Copy) writeFile(ctx context.Context, f *os.File, tmp string, r areaclient.Node) (os.FileInfo, error) {
	written, err := c.fetchInto(ctx, f, r.Chunks)
	if err == nil && written != r.Size {
		err = fmt.Errorf("%w: file size does not match its chunks", areaclient.ErrUnavailable)
	}
	if err == nil {
		err = local(f.Chmod(c.fileMode(r.Exec)))
	}
	if err == nil {
		err = local(f.Sync())
	}
	if cerr := f.Close(); err == nil {
		err = local(cerr)
	}
	if err != nil {
		return nil, err
	}
	if !r.MTime.IsZero() {
		if err := c.work.Chtimes(tmp, time.Time{}, r.MTime); err != nil {
			return nil, local(err)
		}
	}
	fi, err := c.work.Lstat(tmp)
	return fi, local(err)
}

// fetchInto writes the chunks ids to w, a page at a time.
func (c *Copy) fetchInto(ctx context.Context, w io.Writer, ids []string) (int64, error) {
	var written int64
	for len(ids) > 0 {
		page := ids[:min(fetchPage, len(ids))]
		ids = ids[len(page):]
		var data [][]byte
		err := c.do(ctx, func(cl *areaclient.Client) (err error) {
			data, err = cl.GetBatch(ctx, page)
			return err
		})
		if err != nil {
			return written, err
		}
		for _, d := range data {
			n, err := w.Write(d)
			written += int64(n)
			if err != nil {
				return written, local(err)
			}
		}
	}
	return written, nil
}

// placeSymlink creates a link to target next to rel and renames it into
// place. The link is never followed.
func (c *Copy) placeSymlink(rel, target string) (os.FileInfo, error) {
	tmp := tempName(rel)
	if err := c.work.Symlink(target, tmp); err != nil {
		return nil, local(err)
	}
	fi, err := c.work.Lstat(tmp)
	if err == nil {
		err = c.work.Rename(tmp, rel)
	}
	if err != nil {
		_ = c.work.Remove(tmp)
		return nil, local(err)
	}
	return fi, nil
}

func (c *Copy) fileMode(exec bool) os.FileMode {
	switch {
	case c.spec.ReadOnly && exec:
		return 0o555
	case c.spec.ReadOnly:
		return 0o444
	case exec:
		return 0o755
	}
	return 0o644
}

// mkdirParents makes sure every ancestor of p is a real directory, creating
// the missing ones. A symlink or a file on the way is errBlocked: nothing is
// ever written through a link.
func (c *Copy) mkdirParents(p string) error {
	for _, d := range ancestors(p) {
		rel, _ := hostRel(d)
		fi, err := c.work.Lstat(rel)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			c.unlockDir(parentOf(d))
			if err := c.work.Mkdir(rel, 0o755); err != nil {
				return err
			}
			c.lockDir(d)
		case err != nil:
			return err
		case !fi.IsDir():
			return errBlocked
		}
	}
	return nil
}

// unlockDir makes the directory d of a read-only copy writable for the rest
// of the pass (relockDirs restores it). The working tree's root is never
// locked.
func (c *Copy) unlockDir(d string) {
	if !c.spec.ReadOnly || d == "/" || c.unlocked[d] {
		return
	}
	rel, _ := hostRel(d)
	if fi, err := c.work.Lstat(rel); err != nil || !fi.IsDir() {
		return
	}
	if c.unlocked == nil {
		c.unlocked = map[string]bool{}
	}
	if c.work.Chmod(rel, 0o755) == nil {
		c.unlocked[d] = true
	}
}

// lockDir marks the directory d of a read-only copy for relockDirs.
func (c *Copy) lockDir(d string) {
	if !c.spec.ReadOnly {
		return
	}
	if c.unlocked == nil {
		c.unlocked = map[string]bool{}
	}
	if _, ok := c.unlocked[d]; !ok {
		c.unlocked[d] = false // locked at the end, not made writable yet
	}
}

// relockDirs gives the directories of a read-only copy that a pass touched
// mode 0555 again.
func (c *Copy) relockDirs() {
	for d := range c.unlocked {
		rel, _ := hostRel(d)
		if fi, err := c.work.Lstat(rel); err == nil && fi.IsDir() {
			_ = c.work.Chmod(rel, 0o555)
		}
	}
	c.unlocked = nil
}

// --- local nodes ---

// localNode is what the working tree holds at a path.
type localNode struct {
	Type          string
	Size, MTimeNS int64
	Exec          bool
	Target        string
}

// nodeOf describes fi (from an Lstat); nil for a type the area cannot hold
// (a device, a socket, a pipe).
func nodeOf(fi os.FileInfo, target string) *localNode {
	m := fi.Mode()
	switch {
	case m.IsRegular():
		return &localNode{
			Type: areaclient.TypeFile, Size: fi.Size(), MTimeNS: fi.ModTime().UnixNano(),
			Exec: m.Perm()&0o111 != 0,
		}
	case m.IsDir():
		return &localNode{Type: areaclient.TypeDir}
	case m&fs.ModeSymlink != 0:
		return &localNode{Type: areaclient.TypeSymlink, Target: target}
	}
	return nil
}

// localAt returns the local node at p (nil when there is none). blocked is
// set when an ancestor of p is not a real directory.
func (c *Copy) localAt(p string) (n *localNode, blocked bool, err error) {
	for _, d := range ancestors(p) {
		rel, _ := hostRel(d)
		fi, err := c.work.Lstat(rel)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		if !fi.IsDir() {
			return nil, true, nil
		}
	}
	rel, _ := hostRel(p)
	fi, err := c.work.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	target := ""
	if fi.Mode()&fs.ModeSymlink != 0 {
		if target, err = c.work.Readlink(rel); err != nil {
			return nil, false, err
		}
	}
	n = nodeOf(fi, target)
	return n, n == nil, nil
}

// localChanged reports whether the local l differs from its base b (either
// may be nil). A directory's own metadata is not tracked.
func localChanged(l *localNode, b *indexEntry) bool {
	switch {
	case l == nil || b == nil:
		return (l == nil) != (b == nil)
	case l.Type != b.Type:
		return true
	case l.Type == areaclient.TypeFile:
		return l.Size != b.Size || l.MTimeNS != b.MTimeNS || execTracked && l.Exec != b.Exec
	case l.Type == areaclient.TypeSymlink:
		return l.Target != b.Target
	}
	return false
}

// hostRel turns a clean area path into the os.Root name of the working
// tree. ok is false for a path the host cannot hold as named: one the area
// rules refuse, one that is not local on this OS (a drive letter, a
// backslash, a reserved name on Windows) and the engine's own staging names.
func hostRel(p string) (string, bool) {
	if areaclient.CleanPath(p) != nil || isTempName(baseOf(p)) {
		return "", false
	}
	rel := p[1:]
	if filepath.Separator != '/' && strings.ContainsAny(rel, `\:`) {
		return "", false
	}
	rel = filepath.FromSlash(rel)
	if !filepath.IsLocal(rel) {
		return "", false
	}
	return rel, true
}

// tempName is a fresh staging name in the directory of rel.
func tempName(rel string) string {
	return filepath.Join(filepath.Dir(rel), tempPrefix+randomHex()+tempSuffix)
}

func isTempName(name string) bool {
	return strings.HasPrefix(name, tempPrefix) && strings.HasSuffix(name, tempSuffix)
}

// removeAllRO removes the directory p of a read-only copy with everything
// below it, making its directories writable first.
func (c *Copy) removeAllRO(p string) error {
	rel, _ := hostRel(p)
	_ = fs.WalkDir(c.work.FS(), filepath.ToSlash(rel), func(name string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = c.work.Chmod(filepath.FromSlash(name), 0o755)
		}
		return nil
	})
	return c.work.RemoveAll(rel)
}
