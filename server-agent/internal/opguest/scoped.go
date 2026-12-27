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
	pending := splitPath(name)
	var resolved []string
	links := 0
	for len(pending) > 0 {
		c := pending[0]
		pending = pending[1:]
		if c == ".." {
			if len(resolved) == 0 {
				return "", fmt.Errorf("%w: %q", ErrEscape, name)
			}
			resolved = resolved[:len(resolved)-1]
			continue
		}
		if len(pending) == 0 {
			resolved = append(resolved, c)
			break
		}
		p := filepath.Join(root, filepath.Join(resolved...), c)
		fi, err := os.Lstat(p)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			// A missing component is created by the caller; a non-dir one
			// makes the caller's mkdir or create fail.
			resolved = append(resolved, c)
			continue
		}
		if links++; links > maxSymlinks {
			return "", fmt.Errorf("opguest: too many symlinks in %q", name)
		}
		target, err := os.Readlink(p)
		if err != nil {
			return "", err
		}
		target = filepath.ToSlash(target)
		if strings.HasPrefix(target, "/") {
			resolved = resolved[:0]
		}
		pending = append(splitPath(target), pending...)
	}
	return filepath.Join(root, filepath.Join(resolved...)), nil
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
