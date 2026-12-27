// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// maxSymlinks bounds the links followed in one ScopedJoin (Linux uses 40).
const maxSymlinks = 40

// ErrEscape reports a name or symlink target that would leave the root.
var ErrEscape = errors.New("opguest: path escapes the root")

// ScopedJoin maps name to a path below root, resolving symlinks as if root
// were "/": an absolute link target restarts at root, a relative one at the
// link's directory. Every component but the last is resolved, so the result
// names the entry itself (a tar entry replaces a symlink, it does not write
// through it). A ".." above root, in name or in any link target, is refused
// with ErrEscape rather than clamped.
func ScopedJoin(root, name string) (string, error) {
	w := scopedWalk{root: root, name: name, pending: splitPath(name)}
	for len(w.pending) > 0 {
		c := w.pending[0]
		w.pending = w.pending[1:]
		var err error
		switch {
		case c == "..":
			err = w.up()
		case len(w.pending) == 0:
			// The last component is the entry itself: never followed.
			w.resolved = append(w.resolved, c)
		default:
			err = w.descend(c)
		}
		if err != nil {
			return "", err
		}
	}
	return filepath.Join(root, filepath.Join(w.resolved...)), nil
}

// scopedWalk is the state of one ScopedJoin: the components still to
// resolve, the ones resolved below root, and the links followed so far.
type scopedWalk struct {
	root, name string
	pending    []string
	resolved   []string
	links      int
}

// up steps to the parent of the resolved path; a ".." above root is
// ErrEscape.
func (w *scopedWalk) up() error {
	if len(w.resolved) == 0 {
		return fmt.Errorf("%w: %q", ErrEscape, w.name)
	}
	w.resolved = w.resolved[:len(w.resolved)-1]
	return nil
}

// descend resolves the non-last component c: a symlink is replaced by its
// target's components (restarting at root for an absolute target), any
// other entry, or a missing one, is taken as it is.
func (w *scopedWalk) descend(c string) error {
	p := filepath.Join(w.root, filepath.Join(w.resolved...), c)
	fi, err := os.Lstat(p)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		// A missing component is created by the caller; a non-dir one
		// makes the caller's mkdir or create fail.
		w.resolved = append(w.resolved, c)
		return nil
	}
	if w.links++; w.links > maxSymlinks {
		return fmt.Errorf("opguest: too many symlinks in %q", w.name)
	}
	target, err := os.Readlink(p)
	if err != nil {
		return err
	}
	target = filepath.ToSlash(target)
	if strings.HasPrefix(target, "/") {
		w.resolved = w.resolved[:0]
	}
	w.pending = append(splitPath(target), w.pending...)
	return nil
}

// splitPath splits a slash path into its components, dropping empty and "."
// ones.
func splitPath(p string) []string {
	var out []string
	for _, c := range strings.Split(p, "/") {
		if c != "" && c != "." {
			out = append(out, c)
		}
	}
	return out
}
