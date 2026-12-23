// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	suggestOpenFence  = regexp.MustCompile("^\\s*```[^\\n]*\\n")
	suggestLoneFence  = regexp.MustCompile("^[ \\t]*```\\s*$")
	suggestCloseFence = regexp.MustCompile("\\n[ \\t]*```\\s*$")

	// suggestPreamble matches a reply phrase ahead of the answer, such as
	// "Sure! ..." or "Hier ist die Fortsetzung: ...".
	//
	// A bare "sure", "certainly" or "gerne" counts only when "!", ":" or ","
	// follows within three characters, so a draft-like "gerne machen!" stays.
	// "here is", "here's" and "hier ist" need the colon or exclamation mark
	// within 80 characters.
	suggestPreamble = regexp.MustCompile(`(?i)^\s*((sure|certainly|gerne)\b.{0,3}?[!:,]|(here is|here's|hier ist)\b[^:!\n]{0,80}[:!])`)

	// suggestReply matches an answer that opens as a reply to the draft instead
	// of continuing it ("I'm sorry ...", "I can't ...", "Es tut mir leid ...").
	suggestReply = regexp.MustCompile(`(?i)^\s*(i['’]m sorry|i am sorry|i can['’]t|i cannot|i can help|as an ai|es tut mir leid|ich kann (dir|ihnen) nicht)`)

	// suggestQuotePairs are the quote characters a chat model wraps its answer
	// in: open and close, which are equal for the straight ones.
	suggestQuotePairs = [][2]rune{{'"', '"'}, {'\'', '\''}, {'„', '“'}, {'“', '”'}, {'«', '»'}}
)

// stripWrappingQuotes unwraps an answer enclosed in one quote pair whose
// interior holds no further quote of that kind, judged on the text without
// surrounding whitespace. A lone quote character yields "".
func stripWrappingQuotes(text string) string {
	t := []rune(strings.TrimSpace(text))
	if len(t) == 1 {
		for _, q := range suggestQuotePairs {
			if t[0] == q[0] || t[0] == q[1] {
				return ""
			}
		}
		return text
	}
	if len(t) < 2 {
		return text
	}
	for _, q := range suggestQuotePairs {
		if t[0] != q[0] || t[len(t)-1] != q[1] {
			continue
		}
		inner := t[1 : len(t)-1]
		if slices.ContainsFunc(inner, func(r rune) bool { return r == q[0] || r == q[1] }) {
			return text
		}
		return string(inner)
	}
	return text
}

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
	if chat && (suggestPreamble.MatchString(text) || suggestReply.MatchString(text)) {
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
	if chat {
		text = stripWrappingQuotes(text)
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
	if chat {
		text = separateFromDraft(text, d.Prefix)
	}
	return text
}

// separateFromDraft prepends one space when the answer would otherwise be glued
// to the draft's last word: both sides touch with a non-space rune. A letter
// followed by a lowercase letter is taken as a word continuation ("hist" +
// "ory"), so a lowercase word right after a complete word stays glued (known
// limitation).
func separateFromDraft(text, prefix string) string {
	last, _ := utf8.DecodeLastRuneInString(prefix)
	first, _ := utf8.DecodeRuneInString(text)
	if prefix == "" || unicode.IsSpace(last) || unicode.IsSpace(first) {
		return text
	}
	if unicode.IsLetter(last) && unicode.IsLower(first) {
		return text
	}
	return " " + text
}
