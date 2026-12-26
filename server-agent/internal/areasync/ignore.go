// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"bufio"
	"bytes"
	"path"
	"strings"
)

// ignoreFile is the per-area ignore file, read from the root of the working
// tree (it is an ordinary area file and syncs like any other).
const ignoreFile = ".opignore"

// maxIgnoreFile bounds what is read of .opignore.
const maxIgnoreFile = 256 << 10

// defaultIgnores keep build outputs and caches local, and the half-finished clone the
// agent image makes beside a repository before it moves it into place (.opclone-*). They come first, so a
// "!" line in .opignore can bring one back.
var defaultIgnores = []string{"node_modules/", ".venv/", "target/", "dist/", "__pycache__/", ".cache/", ".opclone-*/"}

// ignoreRule is one line of an ignore file: its pattern split at "/", whether
// it only matches directories, whether it is anchored at the area root and
// whether it re-includes (a "!" line).
type ignoreRule struct {
	segs     []string
	dirOnly  bool
	anchored bool
	negate   bool
}

// ignorer matches area paths against a gitignore subset: "#" comments, "!"
// negation, a leading "/" (or any "/" before the last character) anchors the
// pattern at the area root, a trailing "/" matches directories only, and "*",
// "?" and "**" glob as in git. The last matching rule wins. A path below an
// ignored directory is ignored too, whatever later rules say (as in git, a
// file cannot be re-included when its directory is excluded).
type ignorer struct {
	rules []ignoreRule
	// exact are paths ignored as they are (Spec.Exclude), whatever the
	// rules say.
	exact map[string]bool
}

// newIgnorer combines the defaults with the lines of an .opignore file and
// the exact paths of exclude.
func newIgnorer(opignore []byte, exclude []string) *ignorer {
	return newIgnorerWith(opignore, exclude, true)
}

// newIgnorerWith is newIgnorer with the defaults only when defaults is set
// (a workload volume syncs every file its container writes).
func newIgnorerWith(opignore []byte, exclude []string, defaults bool) *ignorer {
	ig := &ignorer{}
	for _, p := range exclude {
		if ig.exact == nil {
			ig.exact = map[string]bool{}
		}
		ig.exact[p] = true
	}
	if defaults {
		for _, l := range defaultIgnores {
			ig.add(l)
		}
	}
	sc := bufio.NewScanner(bytes.NewReader(opignore))
	sc.Buffer(make([]byte, 0, 4096), maxIgnoreFile)
	for sc.Scan() {
		ig.add(sc.Text())
	}
	return ig
}

func (ig *ignorer) add(line string) {
	line = strings.TrimSuffix(line, "\r")
	line = strings.TrimRight(line, " \t")
	if line == "" || strings.HasPrefix(line, "#") {
		return
	}
	var r ignoreRule
	if strings.HasPrefix(line, "!") {
		r.negate, line = true, line[1:]
	}
	line = strings.TrimPrefix(line, `\`) // "\#" and "\!" escape a leading character
	if strings.HasSuffix(line, "/") {
		r.dirOnly, line = true, strings.TrimRight(line, "/")
	}
	if strings.Contains(line, "/") {
		r.anchored, line = true, strings.TrimLeft(line, "/")
	}
	if line == "" {
		return
	}
	r.segs = strings.Split(line, "/")
	ig.rules = append(ig.rules, r)
}

// match reports whether the clean area path p ("/a/b") itself is ignored by
// the rules, without looking at its parents.
func (ig *ignorer) match(p string, isDir bool) bool {
	if ig.exact[p] {
		return true
	}
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	ignored := false
	for i := range ig.rules {
		r := &ig.rules[i]
		if r.dirOnly && !isDir {
			continue
		}
		var ok bool
		if r.anchored {
			ok = globSegs(r.segs, segs)
		} else {
			ok = globSegs(r.segs, segs[len(segs)-1:])
		}
		if ok {
			ignored = !r.negate
		}
	}
	return ignored
}

// ignored reports whether p is ignored, itself or through an ignored parent
// directory.
func (ig *ignorer) ignored(p string, isDir bool) bool {
	for _, d := range ancestors(p) {
		if ig.match(d, true) {
			return true
		}
	}
	return ig.match(p, isDir)
}

// globSegs matches path segments against pattern segments; a "**" segment
// matches any number of segments (zero included).
func globSegs(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			return globAnySegs(pat[1:], segs)
		}
		if len(segs) == 0 {
			return false
		}
		if ok, err := path.Match(pat[0], segs[0]); err != nil || !ok {
			return false
		}
		pat, segs = pat[1:], segs[1:]
	}
	return len(segs) == 0
}

// globAnySegs matches segs against a "**" segment followed by rest: rest
// matches segs with any number of leading segments dropped.
func globAnySegs(rest, segs []string) bool {
	if len(rest) == 0 {
		return len(segs) > 0 // a trailing "**" matches everything below
	}
	for i := 0; i <= len(segs); i++ {
		if globSegs(rest, segs[i:]) {
			return true
		}
	}
	return false
}
