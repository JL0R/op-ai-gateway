// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Path limits of an area. A path names a file inside the area only: it is
// never joined to a host path, so these rules keep names portable and
// unambiguous rather than guard a filesystem.
const (
	maxSegment = 255
	maxPath    = 4096
)

// CleanPath validates an area path and returns it unchanged. A path is
// absolute and "/"-separated, valid UTF-8 without NUL or other control
// characters, has no ".", ".." or empty segment and no trailing "/" (the
// root "/" itself is valid), keeps each segment within 255 bytes and the
// whole within 4096. Names are case-sensitive and kept byte-exact: nothing
// is normalized, so "/A.txt" and "/a.txt" are two files. Any violation is
// ErrInvalidPath.
func CleanPath(p string) (string, error) {
	if p == "/" {
		return p, nil
	}
	if len(p) < 2 || p[0] != '/' || len(p) > maxPath || !utf8.ValidString(p) {
		return "", ErrInvalidPath
	}
	for _, r := range p {
		if unicode.IsControl(r) {
			return "", ErrInvalidPath
		}
	}
	for seg := range strings.SplitSeq(p[1:], "/") {
		if seg == "" || seg == "." || seg == ".." || len(seg) > maxSegment {
			return "", ErrInvalidPath
		}
	}
	return p, nil
}

// cleanTarget is CleanPath for a path that names an entry, so the root is
// refused.
func cleanTarget(p string) (string, error) {
	p, err := CleanPath(p)
	if err == nil && p == "/" {
		return "", ErrInvalidPath
	}
	return p, err
}

// parentOf returns the parent directory of a clean path ("/" for a top
// level name and for the root).
func parentOf(p string) string {
	i := strings.LastIndexByte(p, '/')
	if i <= 0 {
		return "/"
	}
	return p[:i]
}

// baseOf returns the last segment of a clean path.
func baseOf(p string) string { return p[strings.LastIndexByte(p, '/')+1:] }

// joinPath joins a clean directory and a name.
func joinPath(dir, name string) string {
	if dir == "/" {
		return "/" + name
	}
	return dir + "/" + name
}

// within reports whether p is dir itself or lies below it.
func within(p, dir string) bool {
	return p == dir || dir == "/" || strings.HasPrefix(p, dir+"/")
}

// ancestors returns the directories above a clean path, outermost first,
// without the root.
func ancestors(p string) []string {
	var out []string
	for d := parentOf(p); d != "/"; d = parentOf(d) {
		out = append(out, d)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}
