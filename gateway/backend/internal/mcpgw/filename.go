// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"mime"
	"net/url"
	"path"
	"strings"
)

// FileName is the name a binary content part is kept under when a chat stores
// it as a file: the last path segment of its URI when that is a clean base name,
// else "file" plus the first extension the media type maps to, else "file".
// MCP content carries no name of its own, so the URI is the only hint; anything
// that could act as a path ("..", separators, control characters) is not used.
func FileName(c Content) string {
	if c.URI != "" {
		p := c.URI
		if u, err := url.Parse(c.URI); err == nil && u.Path != "" {
			p = u.Path
		}
		base := path.Base(strings.TrimRight(p, "/"))
		if cleanBaseName(base) {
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

func cleanBaseName(name string) bool {
	if name == "" || name == "." || name == ".." || name == "/" || len(name) > 255 {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' || r == '"' {
			return false
		}
	}
	return true
}
