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
		// A URI that names only a host names no file.
		{Content{URI: "https://example.com", MimeType: "text/html"}, "file.html"},
		{Content{URI: "https://example.com/", MimeType: "text/html; charset=utf-8"}, "file.html"},
		// The common types take their usual extension, not the first of the
		// platform's list (.jfif, .ehtml, ...).
		{Content{MimeType: "image/jpeg"}, "file.jpg"},
		{Content{MimeType: "text/plain"}, "file.txt"},
		{Content{MimeType: "audio/mpeg"}, "file.mp3"},
		{Content{MimeType: "audio/mp4"}, "file.m4a"},
		{Content{MimeType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document"}, "file.docx"},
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

func TestAreaFileType(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	docx := []byte("PK\x03\x04\x14\x00\x06\x00word/document.xml")
	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{"pic.png", png, "image/png"},
		{"a.bin", []byte{0x00, 0x01, 0x02, 0xfe}, "application/octet-stream"},
		{"notes.txt", []byte("hello"), "text/plain"},
		{"t.csv", []byte("a,b\n1,2\n"), "text/csv"},
		{"README.MD", []byte("# x"), "text/markdown"},
		{"r.docx", docx, "application/vnd.openxmlformats-officedocument.wordprocessingml.document"},
		{"r.zip", docx, "application/zip"},
		// An extension never makes a file an image or audio.
		{"fake.png", []byte("not an image at all"), "text/plain"},
		{"fake.mp3", []byte("not audio either"), "text/plain"},
		{"fake.wav", []byte{0x01, 0x01, 0x01, 0x01}, "application/octet-stream"},
		{"empty.csv", nil, "text/csv"},
	} {
		if got := AreaFileType(tc.name, tc.data); got != tc.want {
			t.Errorf("AreaFileType(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestOneLine(t *testing.T) {
	if got := OneLine("saved: /me/a\nb\tc\u0085d\x7f.png"); got != "saved: /me/abcd.png" {
		t.Fatalf("OneLine = %q", got)
	}
}
