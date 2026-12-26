// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The conflict-copy name is the gateway client's (internal/areas,
// conflictName), byte for byte, so a copy made here and one made by a chat
// tool look alike and never collide in format.
const (
	maxSegment          = 255
	maxPath             = 4096
	maxWriterInName     = 64
	maxConflictAttempts = 100
	conflictTimeLayout  = "2006-01-02 150405"
)

// conflictName returns the n-th conflict name of path for writer at now:
// "<stem> (conflict <writer> <YYYY-MM-DD HHMMSS> UTC)<ext>", with " <n>"
// before the extension from n = 2 on. ext is the last ".ext" of the name; a
// name starting with its only dot has none. The writer has "/" and control
// characters replaced with "_" and is cut to 64 bytes; the stem (then the
// extension) is shortened so the name stays within one 255-byte segment and
// the whole path within 4096 bytes. A directory too deep to leave room for
// the suffix yields a path CleanPath refuses; the caller checks.
func conflictName(path, writer string, now time.Time, n int) string {
	dir, name := parentOf(path), baseOf(path)
	stem, ext := name, ""
	if i := strings.LastIndexByte(name, '.'); i > 0 {
		stem, ext = name[:i], name[i:]
	}
	suffix := " (conflict " + sanitizeWriter(writer) + " " + now.UTC().Format(conflictTimeLayout) + " UTC)"
	if n > 1 {
		suffix += " " + strconv.Itoa(n)
	}
	prefix := len(dir) + 1 // dir + "/"
	if dir == "/" {
		prefix = 1
	}
	seg := len(stem) + len(suffix) + len(ext)
	if over := max(seg-maxSegment, prefix+seg-maxPath); over > 0 {
		cut := min(over, len(stem))
		stem = cutUTF8(stem, len(stem)-cut)
		if over -= cut; over > 0 {
			ext = cutUTF8(ext, len(ext)-over) // "" when even that is not enough
		}
	}
	return joinPath(dir, stem+suffix+ext)
}

func sanitizeWriter(w string) string {
	w = strings.Map(func(r rune) rune {
		if r == '/' || r == utf8.RuneError || unicode.IsControl(r) {
			return '_'
		}
		return r
	}, w)
	if w == "" {
		w = "unknown"
	}
	return cutUTF8(w, maxWriterInName)
}

// cutUTF8 shortens s to at most n bytes without splitting a character.
func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 0 {
		return ""
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// parentOf returns the parent directory of a clean path ("/" for a top
// level name).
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

// within reports whether p lies strictly below dir.
func within(p, dir string) bool {
	return strings.HasPrefix(p, dir+"/")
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

// inGit reports whether p lies inside a git directory (any ".git" segment
// above it). A conflict copy there would corrupt the repository, so it is
// dropped instead.
func inGit(p string) bool {
	return strings.Contains(p, "/.git/")
}
