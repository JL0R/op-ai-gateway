// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"regexp"
	"strings"
	"unicode"
)

var (
	suggestOpenFence  = regexp.MustCompile("^\\s*```[^\\n]*\\n")
	suggestLoneFence  = regexp.MustCompile("^[ \\t]*```\\s*$")
	suggestCloseFence = regexp.MustCompile("\\n[ \\t]*```\\s*$")

	// suggestPreamble matches a reply phrase ahead of the answer, such as
	// "Sure! ..." or "Hier ist die Fortsetzung: ...".
	suggestPreamble = regexp.MustCompile(`(?i)^\s*(sure|certainly|here is|here's|hier ist|gerne)\b[^:!\n]{0,80}[:!]`)
)

// isSuggestBoundary reports a token boundary: whitespace, punctuation or symbol.
func isSuggestBoundary(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r)
}

// dropRestatedLineStart removes the longest tail of the draft's last line that
// the answer restates, when that tail begins at a token boundary. Chat models
// tend to repeat the draft instead of continuing it. Port of
// dropRestatedLineStart in vscode-extension/src/completions/postprocess.ts.
func dropRestatedLineStart(text, prefix string) string {
	line := []rune(strings.TrimLeftFunc(prefix[strings.LastIndex(prefix, "\n")+1:], unicode.IsSpace))
	body := strings.TrimLeftFunc(text, unicode.IsSpace)
	for i := range line {
		if i > 0 && !isSuggestBoundary(line[i-1]) {
			continue
		}
		s := string(line[i:])
		if strings.TrimSpace(s) != "" && strings.HasPrefix(body, s) {
			return body[len(s):]
		}
	}
	return text
}

// lastSuggestTextLine is the last prefix line that has text, "" when none.
func lastSuggestTextLine(prefix string) string {
	lines := strings.Split(prefix, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			return lines[i]
		}
	}
	return ""
}

// cleanSuggestion turns a model answer into the single line to offer as ghost
// text, "" when nothing useful is left. chat marks an answer from a chat
// model, which may reply instead of continue and may restate the draft. The
// leading space is kept: it separates the suggestion from the draft. Port of
// cleanCompletion in vscode-extension/src/completions/postprocess.ts, single
// line mode.
func cleanSuggestion(raw string, d chatSuggestDraft, chat bool) string {
	text := raw
	if chat && suggestPreamble.MatchString(text) {
		return ""
	}
	if suggestOpenFence.MatchString(text) {
		text = suggestOpenFence.ReplaceAllString(text, "")
		text = suggestLoneFence.ReplaceAllString(text, "")
	}
	text = strings.TrimRightFunc(suggestCloseFence.ReplaceAllString(text, ""), unicode.IsSpace)
	if chat {
		text = dropRestatedLineStart(text, d.Prefix)
	}
	if nl := strings.IndexByte(text, '\n'); nl >= 0 {
		text = strings.TrimRightFunc(text[:nl], unicode.IsSpace)
	}
	if n := len(text); n >= 2 && text[0] == '"' && text[n-1] == '"' {
		text = text[1 : n-1]
	}
	if last := lastSuggestTextLine(d.Prefix); last != "" && strings.TrimSpace(text) == strings.TrimSpace(last) {
		return ""
	}
	rest := strings.TrimSuffix(strings.SplitN(d.Suffix, "\n", 2)[0], "\r")
	if strings.TrimSpace(rest) != "" {
		text = strings.TrimSuffix(text, rest)
	}
	text = strings.TrimRightFunc(text, unicode.IsSpace)
	if strings.TrimSpace(text) == "" {
		return ""
	}
	return text
}
