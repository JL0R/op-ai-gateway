// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"context"
	"errors"
	"op-ai-gateway/internal/areacrypt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// maxWriterInName bounds the writer's part of a conflict name.
	maxWriterInName = 64
	// maxConflictAttempts bounds the names tried for one conflict copy.
	maxConflictAttempts = 100
	conflictTimeLayout  = "2006-01-02 150405"
)

// conflictName returns the n-th conflict name of path for writer at now:
// "<stem> (conflict <writer> <YYYY-MM-DD HHMMSS> UTC)<ext>", with " <n>"
// before the extension from n = 2 on. ext is the last ".ext" of the name; a
// name starting with its only dot has none. The writer has "/" and control
// characters replaced with "_" and is cut to 64 bytes; the stem (then the
// extension) is shortened so the name stays within one 255-byte segment
// and the whole path within 4096 bytes. A directory too deep to leave room
// for the suffix yields a path CleanPath refuses; the caller checks.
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

// writeConflictCopy stores n, which lost its race for n.Path, under the
// first free conflict name in the same directory.
func (c *Client) writeConflictCopy(ctx context.Context, st *areaState, up *upload, n Node, writer string) (WriteResult, error) {
	orig := n.Path
	now := c.now()
	if err := st.refresh(ctx); err != nil {
		return WriteResult{}, err
	}
	next := 1
	for range maxConflictAttempts {
		var parents []string
		if err := st.view(ctx, func(t *tree) (err error) {
			for ; ; next++ {
				n.Path = conflictName(orig, writer, now, next)
				if _, taken := t.lookup(n.Path); !taken {
					break
				}
			}
			parents, err = t.missingParents(n.Path)
			return err
		}); err != nil {
			return WriteResult{}, err
		}
		if _, err := cleanTarget(n.Path); err != nil {
			return WriteResult{}, err // no conflict name fits below this directory
		}
		n.FileID, n.VersionID = st.keys.FileID(n.Path), areacrypt.NewVersionID()
		entries, err := dirPuts(st, parents, c.now(), writer)
		if err != nil {
			return WriteResult{}, err
		}
		put, _, err := newPut(st.keys, &n, "", writer)
		if err != nil {
			return WriteResult{}, err
		}
		entries = append(entries, put)
		if err := up.fresh(ctx); err != nil {
			return WriteResult{}, err
		}
		conflicts, err := st.appendOnce(ctx, entries)
		switch {
		case err == nil:
			_ = st.refresh(ctx)
			return WriteResult{Node: n, ConflictPath: n.Path}, nil
		case !errors.Is(err, errConflict):
			return WriteResult{}, err
		}
		if hasConflict(conflicts, n.FileID) {
			next++ // the name was taken meanwhile
		}
		if err := st.refresh(ctx); err != nil {
			return WriteResult{}, err
		}
	}
	return WriteResult{}, ErrStale
}
