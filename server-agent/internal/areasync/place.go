// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"errors"
	"io/fs"
	"op-ai-server-agent/internal/areaclient"
	"path/filepath"
	"time"
)

// Placing remote content never overwrites a local write. Whatever is at a
// path the remote version takes is first renamed aside (an atomic rename
// keeps the inode, so a writer holding it open keeps writing to it), then
// the staged version is renamed in without replacing anything (renameat2
// RENAME_NOREPLACE on Linux, renameatx_np RENAME_EXCL on macOS; elsewhere
// an absence check and a rename, which leaves a short window). If the path
// was recreated meanwhile, that is moved aside too. At the end of the pass,
// after a short settle, every moved-aside file is compared with what the
// apply decided over: unchanged, it goes; changed or unknown, it is kept as
// a conflict copy (or, for a remote delete, put back), never deleted.

// asideSettle is the wait before moved-aside files are judged, so a write
// already under way on one lands first.
var asideSettle = 50 * time.Millisecond

// maxPlaceAttempts bounds the placements of one path that keeps being
// recreated locally.
const maxPlaceAttempts = 5

var (
	// errNoReplaceUnsupported is a platform or file system without an
	// atomic no-replace rename.
	errNoReplaceUnsupported = errors.New("areasync: no atomic no-replace rename")
	// errBusy is a path the workload keeps recreating while it is placed.
	errBusy = errors.New("areasync: the path keeps changing")
)

// aside is a local file moved out of the way of a remote version.
type aside struct {
	old string // its moved-aside name (os.Root name)
	p   string // the area path it was at
	// snap is what the apply saw there when it decided the local side could
	// go; nil when it appeared during the apply.
	snap *localNode
	// restore is a remote delete: a changed file goes back to p.
	restore bool
	// putBack is a placement that failed: the file goes back to p whatever
	// its state, while p is free; when p was taken meanwhile it is settled
	// like any other aside (removed when unchanged, else a conflict copy).
	putBack bool
}

// setAside renames whatever is at rel (the area path p) to a moved-aside
// name and records it for settleAsides. Nothing there is not an error.
func (c *Copy) setAside(p, rel string, snap *localNode, restore bool) error {
	old := asideName(rel)
	err := c.work.Rename(rel, old)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	c.markDirty(filepath.Dir(rel))
	c.asides = append(c.asides, aside{old: old, p: p, snap: snap, restore: restore})
	if testHookAside != nil {
		testHookAside(p)
	}
	return nil
}

// testHookAside, set by tests, runs right after a local file was moved
// aside.
var testHookAside func(p string)

// settleAsides judges the files moved aside during the pass, then removes
// the remotely deleted directories that only held such files.
func (c *Copy) settleAsides() {
	if len(c.asides) > 0 {
		time.Sleep(asideSettle)
		for _, a := range c.asides {
			c.settleAside(a)
		}
		c.asides = nil
	}
	for _, p := range c.rmdirLater { // deepest first
		rel, _ := hostRel(p)
		if fi, err := c.work.Lstat(rel); err == nil && fi.IsDir() && c.work.Remove(rel) == nil {
			c.markDirty(filepath.Dir(rel))
		}
	}
	c.rmdirLater = nil
}

func (c *Copy) settleAside(a aside) {
	n, err := c.localRel(a.old)
	if err != nil || n == nil && !c.spec.ReadOnly {
		return // gone, or unreadable: left for the sweep at the next Open
	}
	rel, _ := hostRel(a.p)
	if a.putBack && c.placeNoReplace(a.old, rel) == nil {
		return
	}
	if c.spec.ReadOnly || n != nil && a.snap != nil && sameLocal(n, a.snap, c.keepModes()) {
		c.unlockDir(parentOf(a.p))
		if err := c.work.Remove(a.old); err != nil {
			_ = c.removeAllRel(a.old)
		}
		return
	}
	if a.restore && c.placeNoReplace(a.old, rel) == nil {
		return
	}
	if inGit(a.p) {
		c.dropGit()
		if err := c.work.Remove(a.old); err != nil {
			_ = c.removeAllRel(a.old)
		}
		return
	}
	c.keepAsConflict(a.old, a.p)
}

// keepAsConflict places the moved-aside old as the first free conflict copy
// of p. If none can be placed it stays where it is (the next Open turns it
// into a conflict copy) and the path counts as skipped.
func (c *Copy) keepAsConflict(old, p string) {
	for range maxPlaceAttempts {
		name, err := c.freeConflictName(p)
		if err != nil {
			break
		}
		to, _ := hostRel(name)
		err = c.placeNoReplace(old, to)
		if err == nil {
			c.opConflicts = append(c.opConflicts, name)
			return
		}
		if !errors.Is(err, fs.ErrExist) {
			break
		}
	}
	c.skip(p)
}

// localRel describes what is at the os.Root name rel (nil when nothing a
// copy can hold is there; not-exist is nil, nil).
func (c *Copy) localRel(rel string) (*localNode, error) {
	fi, err := c.work.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	target := ""
	if fi.Mode()&fs.ModeSymlink != 0 {
		if target, err = c.work.Readlink(rel); err != nil {
			return nil, err
		}
	}
	return nodeOf(fi, target), nil
}

// sameLocal reports whether n is still exactly snap. A directory never is:
// what is below it may have changed. The mode and owner count only for a
// KeepModes copy (meta).
func sameLocal(n, snap *localNode, meta bool) bool {
	if n.Type != snap.Type || n.Type == areaclient.TypeDir {
		return false
	}
	a, b := *n, *snap
	if !meta {
		a.Mode, a.Owner, a.HasOwner = 0, Owner{}, false
		b.Mode, b.Owner, b.HasOwner = 0, Owner{}, false
	}
	return a == b
}

// replace puts the staged tmp (or, with tmp "", a new directory) at rel,
// the area path p. Whatever is there is moved aside first: the local l the
// apply decided over, or anything that appeared since. A directory in the
// way goes only when it is empty; otherwise it becomes a conflict copy (a
// read-only copy keeps nothing of its own). A directory that appeared where
// a directory goes is simply taken. When the placement fails, what was
// moved aside goes back -- unless its name was taken meanwhile: then it is
// settled like any moved-aside file, so an unchanged one (the indexed base,
// which the area's history holds) is removed and a changed one becomes a
// conflict copy.
func (c *Copy) replace(p, rel string, l *localNode, tmp string) error {
	if l != nil && l.Type == areaclient.TypeDir {
		if err := c.clearLocalDir(p, rel, l); err != nil {
			return err
		}
		l = nil
	}
	if testHookBeforePlace != nil {
		testHookBeforePlace(p, tmp)
	}
	mine := len(c.asides)
	err := c.placeAside(p, rel, l, tmp)
	if err != nil {
		for i := mine; i < len(c.asides); i++ {
			c.asides[i].putBack = true
		}
	}
	return err
}

// clearLocalDir removes the local directory l at rel, the area path p, when
// it is empty (or gone); otherwise a read-only copy removes it with its
// entries and a writable one moves it aside.
func (c *Copy) clearLocalDir(p, rel string, l *localNode) error {
	err := c.work.Remove(rel)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if c.spec.ReadOnly {
		return c.removeAllRel(rel)
	}
	return c.moveAside(p, l)
}

// testHookBeforePlace, set by tests, runs before a staged version (tmp, ""
// for a directory) is placed at p.
var testHookBeforePlace func(p, tmp string)

func (c *Copy) placeAside(p, rel string, l *localNode, tmp string) error {
	snap := l
	for range maxPlaceAttempts {
		if tmp == "" && c.isDirRel(rel) {
			return nil // a directory appeared: it is the one wanted
		}
		if err := c.setAside(p, rel, snap, false); err != nil {
			return err
		}
		snap = nil // anything at rel from now on appeared during the apply
		if err := c.placeOnce(rel, tmp); !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return errBusy
}

// isDirRel reports whether a directory is at rel.
func (c *Copy) isDirRel(rel string) bool {
	fi, err := c.work.Lstat(rel)
	return err == nil && fi.IsDir()
}

// placeOnce puts the staged tmp (or, with tmp "", a new directory) at rel
// without replacing anything there: that is fs.ErrExist.
func (c *Copy) placeOnce(rel, tmp string) error {
	if tmp != "" {
		return c.placeNoReplace(tmp, rel)
	}
	err := c.work.Mkdir(rel, 0o755)
	if err == nil {
		c.own(rel)
		c.markDirty(filepath.Dir(rel))
	}
	return err
}

// placeNoReplace renames from to to (os.Root names) without replacing an
// existing to: that is fs.ErrExist.
func (c *Copy) placeNoReplace(from, to string) error {
	dir := filepath.Dir(to)
	if noReplaceSupported && filepath.Dir(from) == dir {
		d, err := openDir(c.work, dir)
		if err != nil {
			return err
		}
		err = renameNoReplace(d, filepath.Base(from), filepath.Base(to))
		_ = d.Close()
		if !errors.Is(err, errNoReplaceUnsupported) {
			if err == nil {
				c.markDirty(dir)
			}
			return err
		}
	}
	if _, err := c.work.Lstat(to); err == nil {
		return fs.ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := c.work.Rename(from, to); err != nil {
		return err
	}
	c.markDirty(dir)
	return nil
}

// markDirty records a directory (os.Root name) whose entries changed, for
// syncDirs.
func (c *Copy) markDirty(dir string) {
	if c.dirty == nil {
		c.dirty = map[string]bool{}
	}
	c.dirty[dir] = true
}

// syncDirs flushes the directories the pass changed, so the renames are
// durable before the index records them. A platform that cannot sync a
// directory (Windows) is skipped.
func (c *Copy) syncDirs() {
	for dir := range c.dirty {
		if d, err := openDir(c.work, dir); err == nil {
			_ = d.Sync()
			_ = d.Close()
		}
	}
	c.dirty = nil
}

// saveIndexLocked makes the pass's renames durable, then writes the index.
func (c *Copy) saveIndexLocked() error {
	c.syncDirs()
	return local(saveIndex(c.base, c.spec.AreaID, c.index))
}

// --- crash leftovers ---

// sweepLeftovers clears what a crash left in the working tree: staging
// files are removed, moved-aside files (possibly the only copy of a local
// edit) become conflict copies of the name they carry, or of "recovered"
// in their directory (a read-only copy removes them). Ignored directories
// are not searched: the engine never writes there.
func (c *Copy) sweepLeftovers() {
	ign := c.ign.Load()
	var leftovers []string
	_ = walkTree(c.work, ".", func(name string, d fs.DirEntry) bool {
		base := d.Name()
		if _, ok := asideOrigin(base); ok || isStagingName(base) {
			leftovers = append(leftovers, name)
			return false
		}
		return d.IsDir() && !ign.match("/"+name, true)
	}, nil)
	defer c.relockDirs()
	for _, name := range leftovers {
		c.sweepLeftover(name)
	}
}

// sweepLeftover clears one crash leftover, the tree name name.
func (c *Copy) sweepLeftover(name string) {
	rel, dir := filepath.FromSlash(name), parentOf("/"+name)
	c.unlockDir(dir)
	orig, isAside := asideOrigin(filepath.Base(rel))
	if !isAside || c.spec.ReadOnly {
		if n, err := c.localRel(rel); err == nil && (isAside || n == nil || n.Type != areaclient.TypeDir) {
			_ = c.removeAllRel(rel)
		}
		return
	}
	p := joinPath(dir, orig)
	if _, ok := hostRel(p); orig == "" || !ok {
		p = joinPath(dir, "recovered")
	}
	c.keepAsConflict(rel, p)
}
