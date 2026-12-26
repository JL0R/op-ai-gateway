// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"bufio"
	"bytes"
	"path"
	"strings"
)

// maxGitConfigRead bounds the .git/config the engine reads.
const maxGitConfigRead = 64 << 10

// repoGCEnabled reports whether a git repository at repos/<name> in the working copy
// has a config without gc.auto = 0. Only the config of a repository the workload
// container set up is looked at; a config that is absent, not a regular file, too large or
// unreadable is not reported. It reads through the safe regular-file helpers, so a link
// or FIFO planted at .git/config is never followed or blocked on.
func (c *Copy) repoGCEnabled() bool {
	var names []string
	f, err := openDir(c.work, "repos")
	if err != nil {
		return false
	}
	ents, err := f.ReadDir(-1)
	_ = f.Close()
	if err != nil {
		return false
	}
	for _, e := range ents {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	for _, name := range names {
		data, ok, err := readSmallFile(c.work, path.Join("repos", name, ".git", "config"), maxGitConfigRead)
		if !ok || err != nil {
			continue
		}
		if !gcAutoDisabled(data) {
			return true
		}
	}
	return false
}

// gcAutoDisabled reports whether the git config document sets gc.auto to 0 (the last
// assignment wins, as in git).
func gcAutoDisabled(data []byte) bool {
	disabled := false
	inGC := false
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			// The rest of a header line is an assignment of its section:
			// [gc] auto = 0 on one line.
			if inGC, line = configSectionHeader(line, "gc"); line == "" {
				continue
			}
		}
		if !inGC {
			continue
		}
		if v, ok := configAssignment(line, "auto"); ok {
			disabled = v == "0"
		}
	}
	return disabled
}

// configSectionHeader reads the section header line: whether it opens
// section and the rest of the line after the header ("" for none, and for
// a header that does not close, which opens no section).
func configSectionHeader(line, section string) (in bool, rest string) {
	end := strings.IndexByte(line, ']')
	if end < 0 {
		return false, ""
	}
	return strings.EqualFold(strings.TrimSpace(line[1:end]), section), strings.TrimSpace(line[end+1:])
}

// configAssignment returns the value line assigns to key (matched
// case-insensitively); ok is false for a line that assigns no key, or
// another one.
func configAssignment(line, key string) (string, bool) {
	k, v, ok := splitConfigKV(line)
	if !ok || !strings.EqualFold(k, key) {
		return "", false
	}
	return v, true
}

func splitConfigKV(line string) (key, value string, ok bool) {
	k, v, found := strings.Cut(line, "=")
	if !found {
		return "", "", false
	}
	return strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"`), true
}
