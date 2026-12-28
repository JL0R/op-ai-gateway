// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"strings"
	"testing"
)

func TestFileNameOf(t *testing.T) {
	for _, tc := range []struct {
		c    Content
		want string
	}{
		{Content{URI: "https://x/a/report.pdf"}, "report.pdf"},
		{Content{URI: "https://x/a/report.pdf?v=1#top", MimeType: "application/pdf"}, "report.pdf"},
		{Content{URI: "op://x/", MimeType: "audio/wav"}, "file.wav"},
		{Content{URI: "../..", MimeType: ""}, "file"},
		{Content{URI: "a\\b\"c", MimeType: ""}, "file"},
		{Content{MimeType: "application/x-nonsense-type"}, "file"},
		{Content{URI: "https://x/download?id=5", Name: "report.pdf"}, "report.pdf"},
		{Content{URI: "https://x/a/r.pdf", Name: "../evil"}, "r.pdf"},
		{Content{URI: "https://x/a/r.pdf", Name: "invoice\u202efdp.exe"}, "r.pdf"},
		{Content{URI: "https://x/a/inv%E2%80%AEfdp.exe", MimeType: "application/pdf"}, "file.pdf"},
		{Content{URI: "https://x/a/%C2%85x.pdf", MimeType: "application/pdf"}, "file.pdf"},
		{Content{URI: "https://x/a/%FFx.pdf", MimeType: "application/pdf"}, "file.pdf"},
	} {
		if got := FileName(tc.c); got != tc.want {
			t.Errorf("FileName(%+v) = %q, want %q", tc.c, got, tc.want)
		}
	}
}

func TestValidFileName(t *testing.T) {
	for name, want := range map[string]bool{
		"report.pdf":             true,
		"Größe.pdf":              true,
		"a b (1).tar.gz":         true,
		strings.Repeat("a", 255): true,
		strings.Repeat("a", 256): false,
		"":                       false,
		".":                      false,
		"..":                     false,
		"a/b":                    false,
		`a\b`:                    false,
		`a"b`:                    false,
		"a\tb":                   false,
		"a\x7fb":                 false,
		"a\u0085b":               false,
		"a\xffb":                 false,
		"invoice\u202efdp.exe":   false, // RLO
		"a\u2066b\u2069":         false, // LRI ... PDI
		"a\u200eb":               false, // LRM
		"a\u200fb":               false, // RLM
		"a\u200bb":               false, // zero-width space
		"a\ufeffb":               false, // zero-width no-break space
		"a\u2028b":               false,
		"a\u2029b":               false,
	} {
		if got := ValidFileName(name); got != want {
			t.Errorf("ValidFileName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestFileMediaType(t *testing.T) {
	for raw, want := range map[string]string{
		"application/pdf":         "application/pdf",
		"Text/CSV; charset=utf-8": "text/csv",
		"":                        "application/octet-stream",
		"pdf":                     "application/octet-stream",
		"*/*":                     "application/octet-stream",
		"image/*":                 "application/octet-stream",
	} {
		if got := FileMediaType(raw); got != want {
			t.Errorf("FileMediaType(%q) = %q, want %q", raw, got, want)
		}
	}
}
