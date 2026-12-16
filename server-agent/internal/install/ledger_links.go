// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"op-ai-server-agent/internal/fsx"
	"os"
	"path/filepath"
	"strings"
)

// linkKey names one store entry from the ledger's side: the install dir whose
// store holds it (keyed like every ledger path), its SHA-256 and its mode.
// Store entries are per install root, so only records below the same install
// dir can link the same entry: a binary and a model of the same bytes, or a
// native and a WSL file, never share one.
type linkKey struct {
	dir  string
	sum  string
	exec bool
}

// linkPath is one recorded Linked path: the file's absolute path and the
// install dir it must lie below through real directories to count.
type linkPath struct {
	abs string
	dir string
}

// linkKeyOf is the store entry key of the native record r's file f.
func (l *Ledger) linkKeyOf(r Record, f RecordFile) linkKey {
	return linkKey{dir: l.key(filepath.Clean(l.nativeDir(r.Kind))), sum: f.SHA256, exec: f.Executable}
}

// storeEntryPath is the absolute path of the store entry of the native record
// kind's file f (blobs.go, entryRel).
func (l *Ledger) storeEntryPath(kind string, f RecordFile) string {
	return filepath.Join(l.nativeDir(kind), filepath.FromSlash(entryRel(f.SHA256, f.Executable)))
}

// buildLinks indexes the recorded Linked paths of the native records of sets
// by store entry. A WSL record is never linked (validateFiles). The sets come
// in order of precedence (committed, pending, dormant, dormant pending): a
// record whose place an earlier record of another job already claims is
// skipped, and a path is listed once. A dormant record may share its place
// with a live one (a failed linked install kept dormant, then installed
// again: Begin ignores dormant records), and the one directory entry there
// must count once for the live record, not once more for the dormant one,
// or a single foreign link would balance the count.
func (l *Ledger) buildLinks(sets ...[]Record) map[linkKey][]linkPath {
	out := map[linkKey][]linkPath{}
	claimed := map[string]string{} // place key -> job id
	seen := map[string]struct{}{}  // path key
	for _, set := range sets {
		for _, r := range set {
			dir := l.nativeDir(r.Kind)
			if r.Target != "" || dir == "" || !l.claimPlace(claimed, r) {
				continue
			}
			l.addLinked(out, seen, r, dir)
		}
	}
	return out
}

// claimPlace claims r's place for r's job and reports whether r may count:
// the place is free or already r's job's.
func (l *Ledger) claimPlace(claimed map[string]string, r Record) bool {
	pk := l.placeKey(r)
	if job, ok := claimed[pk]; ok {
		return job == r.JobID
	}
	claimed[pk] = r.JobID
	return true
}

// addLinked adds the Linked paths of the native record r (install dir dir)
// to out, each path once (seen).
func (l *Ledger) addLinked(out map[linkKey][]linkPath, seen map[string]struct{}, r Record, dir string) {
	for _, f := range r.Files {
		if !f.Linked {
			continue
		}
		abs := filepath.Join(r.Path, filepath.FromSlash(f.RelPath))
		if _, dup := seen[l.key(abs)]; dup {
			continue
		}
		seen[l.key(abs)] = struct{}{}
		k := l.linkKeyOf(r, f)
		out[k] = append(out[k], linkPath{abs: abs, dir: dir})
	}
}

// checkLinks is the link rule (ADR-157) for the recorded file abs (f) of the
// native record r, after its size and SHA-256 were checked. A file of one
// link passes. A file of more than one link passes only when it is recorded
// Linked, it is the inode of its store entry, and its link count is exactly
// 1 (the entry; plus 1 while the store's temporary adopt link is the inode,
// storeTempLink) plus the number of recorded Linked paths of the same entry
// (committed, pending and dormant records below the same install dir, this
// one included, each reached through real directories) that are this inode
// now. Each path counts once, and a record at a place another job's record
// earlier in the order committed, pending, dormant, dormant pending already
// holds counts not at all (buildLinks). Any other link is a hard link the agent did not make:
// ErrInstalledExtraLink.
//
// Counting the recorded paths that link the inode now, rather than every
// recorded path, keeps a sibling install or delete in flight (its record
// already or still lists a path that is not linked at that moment) from
// refusing this package. The link count is read again after counting; when
// it moved meanwhile (a sibling linked or unlinked), the count is taken once
// more, and a count that keeps moving fails the check as a changed file, so
// a sibling's link change cannot make one foreign link pass.
func (l *Ledger) checkLinks(r Record, abs string, f RecordFile) error {
	fi, n, err := linkState(abs)
	if err != nil {
		return ErrInstalledFileChanged
	}
	if n <= 1 {
		return nil
	}
	if !f.Linked || r.Target != "" {
		return ErrInstalledExtraLink
	}
	for range 2 {
		if ei, err := os.Lstat(l.storeEntryPath(r.Kind, f)); err != nil || !os.SameFile(ei, fi) {
			return ErrInstalledExtraLink
		}
		want := 1 + l.storeTempLink(r.Kind, fi) + l.linkedNow(l.linkKeyOf(r, f), fi)
		again, n2, err := linkState(abs)
		if err != nil || !os.SameFile(again, fi) {
			return ErrInstalledFileChanged
		}
		if n2 == n {
			return linkVerdict(n, want)
		}
		n = n2
		if n <= 1 {
			return nil
		}
	}
	return ErrInstalledFileChanged
}

// linkVerdict compares a stable link count with the links accounted for.
func linkVerdict(n, want uint64) error {
	if n != want {
		return ErrInstalledExtraLink
	}
	return nil
}

// linkState returns the Lstat of the regular file abs and its link count.
func linkState(abs string) (os.FileInfo, uint64, error) {
	fi, err := os.Lstat(abs)
	if err != nil {
		return nil, 0, err
	}
	if !fi.Mode().IsRegular() {
		return nil, 0, ErrInstalledFileChanged
	}
	n, err := linkCountOfPath(abs, fi)
	return fi, n, err
}

// storeTempLink is 1 when the store's temporary adopt link (adoptTemp) of
// kind's install dir is the file fi, 0 otherwise. Adopt holds it for the
// moment between linking a present entry and renaming it over a package
// file, so a check of a sibling package in that moment must count it as the
// store's own; a leftover of a stop is removed at the installer's start.
func (l *Ledger) storeTempLink(kind string, fi os.FileInfo) uint64 {
	ti, err := os.Lstat(filepath.Join(l.nativeDir(kind), filepath.FromSlash(adoptTemp)))
	if err == nil && ti.Mode().IsRegular() && os.SameFile(ti, fi) {
		return 1
	}
	return 0
}

// linkedNow counts the recorded Linked paths of entry k that are the file fi
// now and lie below their install dir through real directories only: a
// symlinked parent would let a recorded path name another package's
// directory entry and be counted for it twice. The paths are read under the
// lock and stat'ed outside it.
func (l *Ledger) linkedNow(k linkKey, fi os.FileInfo) uint64 {
	l.mu.Lock()
	paths := append([]linkPath(nil), l.links[k]...)
	l.mu.Unlock()
	var n uint64
	for _, p := range paths {
		pi, err := os.Lstat(p.abs)
		if err != nil || !pi.Mode().IsRegular() || !os.SameFile(pi, fi) {
			continue
		}
		if l.realParents(p) {
			n++
		}
	}
	return n
}

// realParents reports whether every directory from p's install dir down to
// p's parent is a real directory (checkPackageDirsIn).
func (l *Ledger) realParents(p linkPath) bool {
	dir := filepath.Clean(p.dir)
	if !pathStrictlyWithin(p.abs, dir, l.fold) {
		return false
	}
	// ASCII folding keeps byte lengths, so the remainder is a plain slice.
	rel := strings.TrimLeft(p.abs[len(dir):], string(filepath.Separator))
	return checkPackageDirsIn(dir, filepath.Dir(rel)) == nil
}

// linkCountOfPath returns the link count of the regular file abs that Lstat
// returned fi for: from fi where it carries one (Unix), otherwise from the
// opened file after checking it is the same file (Windows).
func linkCountOfPath(abs string, fi os.FileInfo) (uint64, error) {
	if n, ok := fsx.LinkCountOf(fi); ok {
		return n, nil
	}
	f, err := os.Open(abs)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !os.SameFile(st, fi) {
		return 0, ErrInstalledFileChanged
	}
	return fsx.LinkCount(f)
}
