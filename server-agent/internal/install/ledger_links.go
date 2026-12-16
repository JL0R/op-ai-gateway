// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"op-ai-server-agent/internal/fsx"
	"os"
	"path/filepath"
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
// by store entry. A WSL record is never linked (validateFiles).
func (l *Ledger) buildLinks(sets ...[]Record) map[linkKey][]string {
	out := map[linkKey][]string{}
	for _, set := range sets {
		for _, r := range set {
			if r.Target != "" || l.nativeDir(r.Kind) == "" {
				continue
			}
			for _, f := range r.Files {
				if f.Linked {
					k := l.linkKeyOf(r, f)
					out[k] = append(out[k], filepath.Join(r.Path, filepath.FromSlash(f.RelPath)))
				}
			}
		}
	}
	return out
}

// checkLinks is the link rule (ADR-157) for the recorded file abs (f) of the
// native record r, after its size and SHA-256 were checked. A file of one
// link passes. A file of more than one link passes only when it is recorded
// Linked, it is the inode of its store entry, and its link count is exactly
// 1 (the entry; plus 1 while the store's temporary adopt link is the inode,
// storeTempLink) plus the number of recorded Linked paths of the same entry
// (committed and pending records below the same install dir, this one
// included) that are this inode now. Any other link, a hard link the ledger
// does not record, makes the package fail as an unexpected file.
//
// Counting the recorded paths that link the inode now, rather than every
// recorded path, keeps a sibling install or delete in flight (its record
// already or still lists a path that is not linked at that moment) from
// refusing this package, and changes nothing about foreign links: every link
// counted is a distinct recorded path.
func (l *Ledger) checkLinks(r Record, abs string, f RecordFile) error {
	fi, err := os.Lstat(abs)
	if err != nil || !fi.Mode().IsRegular() {
		return ErrInstalledFileChanged
	}
	n, err := linkCountOfPath(abs, fi)
	if err != nil {
		return ErrInstalledFileChanged
	}
	if n <= 1 {
		return nil
	}
	if !f.Linked || r.Target != "" {
		return ErrInstalledUnexpectedFile
	}
	if ei, err := os.Lstat(l.storeEntryPath(r.Kind, f)); err != nil || !os.SameFile(ei, fi) {
		return ErrInstalledUnexpectedFile
	}
	if n != 1+l.storeTempLink(r.Kind, fi)+l.linkedNow(l.linkKeyOf(r, f), fi) {
		return ErrInstalledUnexpectedFile
	}
	return nil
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
// now. The paths are read under the lock and stat'ed outside it.
func (l *Ledger) linkedNow(k linkKey, fi os.FileInfo) uint64 {
	l.mu.Lock()
	paths := append([]string(nil), l.links[k]...)
	l.mu.Unlock()
	var n uint64
	for _, p := range paths {
		if pi, err := os.Lstat(p); err == nil && pi.Mode().IsRegular() && os.SameFile(pi, fi) {
			n++
		}
	}
	return n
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
