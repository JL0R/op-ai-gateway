// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"strings"
	"testing"
)

func TestPrefixAndSplit(t *testing.T) {
	got, ok := PrefixName("websearch", "web_search")
	if !ok || got != "websearch_web_search" {
		t.Fatalf("PrefixName = %q, %v; want websearch_web_search, true", got, ok)
	}
	slug, tool, ok := SplitName("websearch_web_search")
	if !ok || slug != "websearch" || tool != "web_search" {
		t.Fatalf("SplitName = %q, %q, %v; want websearch, web_search, true", slug, tool, ok)
	}

	// 4 + 1 + 124 = 129 characters: one over the spec's limit.
	if got, ok := PrefixName("abcd", strings.Repeat("t", 124)); ok {
		t.Fatalf("PrefixName of a 129-character result = %q, true; want false", got)
	}
	// Exactly 128 characters is allowed.
	if _, ok := PrefixName("abcd", strings.Repeat("t", 123)); !ok {
		t.Fatal("PrefixName of a 128-character result = false; want true")
	}
	if got, ok := PrefixName("websearch", "a b"); ok {
		t.Fatalf("PrefixName with a space = %q, true; want false", got)
	}
	if _, ok := PrefixName("websearch", "fetch.v2-x"); !ok {
		t.Fatal("PrefixName with dot and dash = false; want true")
	}
	// A slug that SplitName could not invert is refused.
	if _, ok := PrefixName("web_search", "x"); ok {
		t.Fatal("PrefixName with an underscore in the slug = true; want false")
	}
	if _, ok := PrefixName("", "x"); ok {
		t.Fatal("PrefixName with an empty slug = true; want false")
	}
	if _, ok := PrefixName("ws", ""); ok {
		t.Fatal("PrefixName with an empty tool = true; want false")
	}

	for _, bad := range []string{"", "noprefix", "_tool", "slug_"} {
		if s, tl, ok := SplitName(bad); ok {
			t.Fatalf("SplitName(%q) = %q, %q, true; want false", bad, s, tl)
		}
	}
}

func TestTruncateUTF8KeepsCharacters(t *testing.T) {
	s := strings.Repeat("a", 63) + "ü" // "ü" is 2 bytes: 65 bytes in all
	if got := truncateUTF8(s, 64); got != strings.Repeat("a", 63) {
		t.Fatalf("truncateUTF8 = %q; want the 63 a's without half a character", got)
	}
	if got := truncateUTF8("short", 64); got != "short" {
		t.Fatalf("truncateUTF8 of a short string = %q", got)
	}
}
