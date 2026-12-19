// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import "strings"

// maxToolNameLen is the spec's limit on a tool name.
const maxToolNameLen = 128

// PrefixName is the aggregate endpoint's name of tool on the server slug,
// "<slug>_<tool>". It reports false when the result would exceed 128
// characters or leave the spec's set [A-Za-z0-9_.-], and when SplitName could
// not invert it (an empty part, or an underscore in the slug; portal slugs
// never carry one).
func PrefixName(slug, tool string) (string, bool) {
	if slug == "" || tool == "" || strings.Contains(slug, "_") {
		return "", false
	}
	name := slug + "_" + tool
	if !validToolName(name) {
		return "", false
	}
	return name, true
}

// SplitName splits an aggregate tool name at the first underscore. It reports
// false when there is none or either side is empty.
func SplitName(name string) (slug, tool string, ok bool) {
	slug, tool, found := strings.Cut(name, "_")
	if !found || slug == "" || tool == "" {
		return "", "", false
	}
	return slug, tool, true
}

// validToolName reports whether name keeps to the spec's tool name rule.
func validToolName(name string) bool {
	if name == "" || len(name) > maxToolNameLen {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '.', c == '-':
		default:
			return false
		}
	}
	return true
}
