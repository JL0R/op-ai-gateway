// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import "testing"

func TestCleanSuggestionStripsFences(t *testing.T) {
	d := chatSuggestDraft{}
	for raw, want := range map[string]string{
		"```\nfoo\n```":      "foo",
		"```text\nfoo\n":     "foo",
		"foo\n```":           "foo",
		"```\n```":           "",
		"```go\nüber\n```\n": "über",
	} {
		if got := cleanSuggestion(raw, d, false); got != want {
			t.Errorf("cleanSuggestion(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestCleanSuggestionCutsAtFirstNewline(t *testing.T) {
	if got := cleanSuggestion("a b  \nsecond\nthird", chatSuggestDraft{}, false); got != "a b" {
		t.Fatalf("got %q", got)
	}
}

func TestCleanSuggestionCutsSuffixTail(t *testing.T) {
	d := chatSuggestDraft{Prefix: "say", Suffix: " world"}
	if got := cleanSuggestion("hello world", d, false); got != "hello" {
		t.Fatalf("got %q", got)
	}
	if got := cleanSuggestion(" world", d, false); got != "" {
		t.Fatalf("only the suffix: got %q", got)
	}
	d = chatSuggestDraft{Prefix: "say", Suffix: "\nnext line"}
	if got := cleanSuggestion("hello next line", d, false); got != "hello next line" {
		t.Fatalf("later suffix lines must not cut: got %q", got)
	}
}

func TestCleanSuggestionDropsRestatedLineStart(t *testing.T) {
	for _, c := range []struct{ raw, prefix, want string }{
		{"Ich möchte gern", "Ich möchte ", "gern"},
		{"Ich möchte gern", "Ich mö", "chte gern"},
		{"gern gehen", "Ich möchte ", "gern gehen"},
		{"al + 1", "total", "al + 1"},
		{"Ich möchte", "Ich möchte", ""},
	} {
		got := cleanSuggestion(c.raw, chatSuggestDraft{Prefix: c.prefix}, true)
		if got != c.want {
			t.Errorf("chat %q after %q = %q, want %q", c.raw, c.prefix, got, c.want)
		}
	}
	// FIM answers are not rewritten.
	if got := cleanSuggestion("Ich möchte gern", chatSuggestDraft{Prefix: "Ich möchte "}, false); got != "Ich möchte gern" {
		t.Fatalf("fim got %q", got)
	}
}

func TestCleanSuggestionStripsWrappingQuotes(t *testing.T) {
	if got := cleanSuggestion("\"and more\"", chatSuggestDraft{Prefix: "x"}, true); got != "and more" {
		t.Fatalf("got %q", got)
	}
	if got := cleanSuggestion("\"unbalanced", chatSuggestDraft{Prefix: "x"}, true); got != "\"unbalanced" {
		t.Fatalf("got %q", got)
	}
}

func TestCleanSuggestionDropsAssistantPreamble(t *testing.T) {
	for _, raw := range []string{
		"Sure! Here is the rest: and more",
		"Certainly: and more",
		"Here is the continuation: and more",
		"Hier ist die Fortsetzung: und mehr",
		"Gerne! und mehr",
	} {
		if got := cleanSuggestion(raw, chatSuggestDraft{Prefix: "x"}, true); got != "" {
			t.Errorf("cleanSuggestion(%q) = %q, want empty", raw, got)
		}
	}
	if got := cleanSuggestion("Surely and more", chatSuggestDraft{Prefix: "x"}, true); got != "Surely and more" {
		t.Fatalf("got %q", got)
	}
}

func TestCleanSuggestionEmptyWhenOnlyWhitespace(t *testing.T) {
	for _, raw := range []string{"", " \n\t ", "\n"} {
		if got := cleanSuggestion(raw, chatSuggestDraft{}, false); got != "" {
			t.Errorf("cleanSuggestion(%q) = %q", raw, got)
		}
	}
}

func TestCleanSuggestionKeepsLeadingSpace(t *testing.T) {
	if got := cleanSuggestion(" to go", chatSuggestDraft{Prefix: "I want"}, false); got != " to go" {
		t.Fatalf("got %q", got)
	}
}
