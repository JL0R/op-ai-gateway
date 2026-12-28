// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"mime"
	"net/url"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

// FileName is the name a binary content part is kept under when a chat stores
// it as a file: its Name when that is a clean base name (ValidFileName), else
// the last path segment of its URI when that is one, else "file" plus the
// first extension the media type maps to, else "file". MCP content carries no
// name of its own on the wire, so for any server but a built-in that sets Name
// the URI is the only hint; anything that could act as a path ("..",
// separators, control characters) or disguise one (bidi and other format
// characters) is not used.
func FileName(c Content) string {
	if ValidFileName(c.Name) {
		return c.Name
	}
	if c.URI != "" {
		p := c.URI
		if u, err := url.Parse(c.URI); err == nil && u.Path != "" {
			p = u.Path
		}
		base := path.Base(strings.TrimRight(p, "/"))
		if ValidFileName(base) {
			return base
		}
	}
	if exts, err := mime.ExtensionsByType(c.MimeType); err == nil && len(exts) > 0 {
		return "file" + exts[0]
	}
	return "file"
}

// FileMediaType is the media type a binary content part is kept under: the
// lower-case type/subtype without parameters (a "text/csv; charset=utf-8" would
// break a data url), or application/octet-stream when it is not a concrete type.
func FileMediaType(raw string) string {
	const fallback = "application/octet-stream"
	mt, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return fallback
	}
	typ, sub, ok := strings.Cut(mt, "/")
	if !ok || typ == "" || sub == "" || strings.ContainsAny(mt, "*") || strings.Contains(sub, "/") {
		return fallback
	}
	return mt
}

// ValidFileName reports a name that is safe to keep and show as a file's base
// name: valid UTF-8 of 1 to 255 bytes, not "." or "..", and without a path
// separator (/ or \), a double quote (the reference line quotes the name), a
// C0 or C1 control character, DEL, a Unicode format character (category Cf:
// bidi overrides and isolates, LRM/RLM, zero-width characters, ...) or a line
// or paragraph separator (U+2028, U+2029).
func ValidFileName(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > 255 || !utf8.ValidString(name) {
		return false
	}
	for _, r := range name {
		switch {
		case r < 0x20, r >= 0x7f && r <= 0x9f, r == '/', r == '\\', r == '"',
			r == '\u2028', r == '\u2029', unicode.Is(unicode.Cf, r):
			return false
		}
	}
	return true
}
