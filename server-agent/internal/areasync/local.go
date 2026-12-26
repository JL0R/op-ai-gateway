// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"errors"
	"io"
	"io/fs"
	"op-ai-server-agent/internal/areaclient"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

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

// --- the engine's own names in the working tree ---

// Staging files ("<tempPrefix><16 hex><tempSuffix>") hold remote content
// before it is placed; moved-aside files ("<asidePrefix><16 hex>[-<name>]
// <tempSuffix>") hold what was at a path while the remote version took it,
// until the end of the pass decides whether it was local work. Only these
// exact patterns are the engine's: any other name is a user file.
const (
	tempPrefix  = ".opsync-"
	asidePrefix = ".opsync-old-"
	tempSuffix  = ".tmp"
	nameHexLen  = 16
)

// stagingName is a fresh staging name in the directory of rel.
func stagingName(rel string) string {
	return filepath.Join(filepath.Dir(rel), tempPrefix+randomHex()+tempSuffix)
}

// asideName is a fresh moved-aside name for rel in its directory; it keeps
// rel's name when that fits in a segment, so a crash can be recovered as a
// conflict copy of the right file.
func asideName(rel string) string {
	name := asidePrefix + randomHex() + "-" + filepath.Base(rel) + tempSuffix
	if len(name) > maxSegment {
		name = asidePrefix + randomHex() + tempSuffix
	}
	return filepath.Join(filepath.Dir(rel), name)
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// isStagingName reports whether name is exactly a staging name.
func isStagingName(name string) bool {
	return len(name) == len(tempPrefix)+nameHexLen+len(tempSuffix) &&
		strings.HasPrefix(name, tempPrefix) && strings.HasSuffix(name, tempSuffix) &&
		isHex(name[len(tempPrefix):len(tempPrefix)+nameHexLen])
}

// asideOrigin reports whether name is exactly a moved-aside name, and the
// original name it carries ("" when it carries none).
func asideOrigin(name string) (orig string, ok bool) {
	rest, ok := strings.CutPrefix(name, asidePrefix)
	if !ok || len(rest) < nameHexLen || !isHex(rest[:nameHexLen]) {
		return "", false
	}
	rest, ok = strings.CutSuffix(rest[nameHexLen:], tempSuffix)
	switch {
	case !ok:
		return "", false
	case rest == "":
		return "", true
	case rest[0] == '-' && len(rest) > 1:
		return rest[1:], true
	}
	return "", false
}

// isTempName reports whether name is one of the engine's own names.
func isTempName(name string) bool {
	_, aside := asideOrigin(name)
	return aside || isStagingName(name)
}

// --- reading the working tree without blocking or following links ---

// Opens through the os.Root never block on a FIFO (O_NONBLOCK). They may
// follow a final link that stays inside the root (os.Root does, whatever
// O_NOFOLLOW says), so openDir and openRegular compare the opened file with
// the Lstat taken just before: an entry swapped for a link or anything else
// in between is errChanged, never read or changed through.

// openDir opens the directory rel, which must still be the directory an
// Lstat sees there.
func openDir(root *os.Root, rel string) (*os.File, error) {
	lfi, err := root.Lstat(rel)
	if err != nil {
		return nil, err
	}
	if !lfi.IsDir() {
		return nil, errChanged
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|dirOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	if ffi, err := f.Stat(); err != nil || !ffi.IsDir() || !sameInode(lfi, ffi) {
		_ = f.Close()
		return nil, errChanged
	}
	return f, nil
}

// ChmodDir sets the mode of the directory rel (slash-separated) of root
// through an open descriptor of it, so a link swapped in cannot redirect
// the change.
func ChmodDir(root *os.Root, rel string, mode os.FileMode) error {
	return chmodDir(root, filepath.FromSlash(rel), mode)
}

// chmodDir sets the mode of the directory rel through an open descriptor of
// it, so a link swapped in cannot redirect the change.
func chmodDir(root *os.Root, rel string, mode os.FileMode) error {
	d, err := openDir(root, rel)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Chmod(mode)
}

// walkTree visits the entries below the directory dir ("." for the root,
// slash-separated) depth first in name order. fn gets each entry's
// slash-separated name and says whether to descend into it (a directory).
// Directories are opened with openDir, so a link or a FIFO swapped in
// cannot lead the walk elsewhere or hang it. A directory that cannot be
// read is passed to unreadable (one that is gone is skipped); the root
// failing is the returned error.
func walkTree(root *os.Root, dir string, fn func(name string, d fs.DirEntry) bool, unreadable func(name string)) error {
	f, err := openDir(root, filepath.FromSlash(dir))
	var ents []fs.DirEntry
	if err == nil {
		ents, err = f.ReadDir(-1)
		_ = f.Close()
	}
	if err != nil {
		if dir == "." {
			return err
		}
		if !errors.Is(err, fs.ErrNotExist) && unreadable != nil {
			unreadable(dir)
		}
		return nil
	}
	slices.SortFunc(ents, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	for _, e := range ents {
		name := e.Name()
		if dir != "." {
			name = dir + "/" + name
		}
		if fn(name, e) && e.IsDir() {
			_ = walkTree(root, name, fn, unreadable)
		}
	}
	return nil
}

// openRegular opens the regular file rel for reading, without blocking and
// only if it still is the regular file an Lstat sees there. Anything else
// (a link, a FIFO, a device, nothing, a swap in between) is errChanged.
func openRegular(root *os.Root, rel string) (*os.File, error) {
	lfi, err := root.Lstat(rel)
	if err != nil || !lfi.Mode().IsRegular() {
		return nil, errChanged
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|fileOpenFlags, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errChanged
		}
		return nil, local(err)
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() || !sameInode(lfi, fi) {
		_ = f.Close()
		return nil, errChanged
	}
	return f, nil
}

// readSmallFile reads the regular file rel when it holds at most limit
// bytes. ok is false when it is absent; err is set when it is there but not
// usable (not a regular file, too large, unreadable).
func readSmallFile(root *os.Root, rel string, limit int64) (data []byte, ok bool, err error) {
	if _, err := root.Lstat(rel); errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	f, err := openRegular(root, rel)
	if err != nil {
		return nil, true, err
	}
	defer f.Close()
	data, err = io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = errTooLong
	}
	return data, true, err
}

// errTooLong is a file over the size the engine reads.
var errTooLong = errors.New("areasync: file too large to read")

// removeAllRel removes rel with everything below it, making directories
// writable first (a read-only copy's are 0555).
func (c *Copy) removeAllRel(rel string) error {
	_ = chmodDir(c.work, rel, 0o755)
	_ = walkTree(c.work, filepath.ToSlash(rel), func(name string, d fs.DirEntry) bool {
		if d.IsDir() {
			_ = chmodDir(c.work, filepath.FromSlash(name), 0o755)
			return true
		}
		return false
	}, nil)
	return c.work.RemoveAll(rel)
}
