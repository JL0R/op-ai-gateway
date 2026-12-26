// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Case-insensitive hosts. The area is case-sensitive: /A.txt and /a.txt are
// two paths. A working tree on a file system that folds case (APFS by
// default, NTFS) can hold only one of them; placing the second would land
// on the first, and the next scan, seeing one real name, would push the
// other as deleted. So on such a host each remote apply keeps a case-folded
// view of the placed paths (Copy.folded, from the index): a remote path
// whose folded spelling, or that of a directory above it, already belongs to
// a placed path spelled differently is a case twin. It is skipped (CodeEntrySkipped): never materialized,
// never indexed, so never pushed as a delete. The first spelling placed
// keeps its place (within one pass the first in byte order); when it goes
// remotely, the next pull places the other one.
//
// A local entry that has no base is never taken as the base of a remote
// path spelled differently either: when one is found where a remote path
// goes, its real name is read from its directory, and a different spelling
// skips the remote path (the local one is pushed under its own name). That
// check also covers what strings.ToLower does not fold (full Unicode case
// folding, the Unicode normalization APFS ignores) whenever the other
// spelling is on disk; the folded map alone does not.

// probeFoldsCase reports whether the file system of the working tree folds
// case: a probe file under a staging name (swept like any staging leftover
// if a crash leaves it) is looked up under its upper-case spelling. A probe
// that fails is taken as folding: a twin skipped needlessly loses nothing,
// a twin placed on a folding host deletes one.
func probeFoldsCase(work *os.Root) bool {
	name := stagingName(".")
	f, err := work.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return true
	}
	_ = f.Close()
	defer func() { _ = work.Remove(name) }()
	_, err = work.Lstat(strings.ToUpper(name))
	return !errors.Is(err, fs.ErrNotExist)
}

// foldKey is the case-folded spelling of a clean path (each segment lower
// case: '/' folds to itself).
func foldKey(p string) string { return strings.ToLower(p) }

// caseTwin reports whether the remote path p must be skipped on a
// case-folding host: p or a directory above it is spelled differently from
// a placed path of the same folded spelling, or from a local entry that is
// there without a base.
func (c *Copy) caseTwin(p string) bool {
	if !c.foldsCase {
		return false
	}
	if c.folded == nil {
		c.folded = make(map[string]string, len(c.index))
		for q := range c.index {
			c.noteFolded(q)
		}
	}
	for _, q := range append(ancestors(p), p) {
		if f, ok := c.folded[foldKey(q)]; ok {
			if f != q {
				return true
			}
			continue // placed under this very spelling
		}
		exists, asIs := c.spelledAsIs(q)
		switch {
		case !exists:
			return false // nothing below it exists either
		case !asIs:
			return true
		}
	}
	return false
}

// spelledAsIs reports whether something is at the path q in the working
// tree and whether its directory holds it under exactly that name. A
// directory that cannot be read counts as a different spelling.
func (c *Copy) spelledAsIs(q string) (exists, asIs bool) {
	rel, _ := hostRel(q)
	if _, err := c.work.Lstat(rel); errors.Is(err, fs.ErrNotExist) {
		return false, false
	}
	d, err := openDir(c.work, filepath.Dir(rel))
	if err != nil {
		return true, false
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	return true, err == nil && slices.Contains(names, filepath.Base(rel))
}

// noteFolded records the placed path p in the folded view of the pass (the
// first spelling in byte order wins when the index holds two).
func (c *Copy) noteFolded(p string) {
	if c.folded == nil {
		return
	}
	k := foldKey(p)
	if f, ok := c.folded[k]; !ok || p < f {
		c.folded[k] = p
	}
}

// unindex drops p from the index and from the folded view of the pass.
func (c *Copy) unindex(p string) {
	delete(c.index, p)
	if c.folded != nil {
		if k := foldKey(p); c.folded[k] == p {
			delete(c.folded, k)
		}
	}
}

// skipTwin skips the case twin p (see skip) and remembers it for
// pruneTwins.
func (c *Copy) skipTwin(p string) {
	if c.twins == nil {
		c.twins = map[string]bool{}
	}
	c.twins[p] = true
	c.skip(p)
}

// pruneTwins forgets the skipped case twins the area no longer holds, so a
// twin stops counting as skipped once it is gone remotely, and those placed
// since.
func (c *Copy) pruneTwins() {
	for p := range c.twins {
		_, inTree := c.tree.Nodes[p]
		if !inTree {
			delete(c.skippedPaths, p)
		}
		if !inTree || !c.skippedPaths[p] {
			delete(c.twins, p)
		}
	}
}
