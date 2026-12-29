// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

// FileName is the name a binary content part is kept under when a chat stores
// it as a file: its Name when that is a clean base name (ValidFileName), else
// the last path segment of its URI when that is one, else "file" plus the
// media type's extension (the usual one for a common type, else the first the
// platform maps it to), else "file". MCP content carries no name of its own on
// the wire, so for any server but a built-in that sets Name the URI is the
// only hint; a URI that names only a host names no file, and anything that
// could act as a path ("..", separators, control characters) or disguise one
// (bidi and other format characters) is not used.
func FileName(c Content) string {
	if ValidFileName(c.Name) {
		return c.Name
	}
	if base := uriBaseName(c.URI); ValidFileName(base) {
		return base
	}
	if c.MimeType == "" {
		return "file"
	}
	if ext := typeExtension(FileMediaType(c.MimeType)); ext != "" {
		return "file" + ext
	}
	return "file"
}

// uriBaseName is the last segment of the path of uri, or of uri itself when it
// does not parse; "" for a URI without a path (https://example.com).
func uriBaseName(uri string) string {
	if uri == "" {
		return ""
	}
	p := uri
	if u, err := url.Parse(uri); err == nil {
		p = u.Path
		if u.Opaque != "" {
			p = u.Opaque
		}
	}
	p = strings.TrimRight(p, "/")
	if p == "" {
		return ""
	}
	return path.Base(p)
}

// commonFileTypes are the extensions and types of common files, the first
// extension of a type its usual one. FileName names a file by them and
// AreaFileType types a file by them, so the answer does not depend on the
// host's MIME tables (Go's built-in table lacks the office types, and the
// platform's first extension of a type may be an odd one, .jfif for a JPEG).
var commonFileTypes = []struct{ ext, mimeType string }{
	{".pdf", "application/pdf"},
	{".txt", "text/plain"},
	{".html", "text/html"},
	{".htm", "text/html"},
	{".css", "text/css"},
	{".csv", "text/csv"},
	{".md", "text/markdown"},
	{".json", "application/json"},
	{".xml", "application/xml"},
	{".zip", "application/zip"},
	{".gz", "application/gzip"},
	{".png", "image/png"},
	{".jpg", "image/jpeg"},
	{".jpeg", "image/jpeg"},
	{".gif", "image/gif"},
	{".webp", "image/webp"},
	{".svg", "image/svg+xml"},
	{".wav", "audio/wav"},
	{".mp3", "audio/mpeg"},
	{".m4a", "audio/mp4"},
	{".ogg", "audio/ogg"},
	{".webm", "audio/webm"},
	{".docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document"},
	{".xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
	{".pptx", "application/vnd.openxmlformats-officedocument.presentationml.presentation"},
	{".odt", "application/vnd.oasis.opendocument.text"},
	{".ods", "application/vnd.oasis.opendocument.spreadsheet"},
	{".odp", "application/vnd.oasis.opendocument.presentation"},
}

// typeExtension is the extension a file of mimeType is named with: the usual
// one of a common type, else the platform's first, else "".
func typeExtension(mimeType string) string {
	for _, t := range commonFileTypes {
		if t.mimeType == mimeType {
			return t.ext
		}
	}
	if exts, err := mime.ExtensionsByType(mimeType); err == nil && len(exts) > 0 {
		return exts[0]
	}
	return ""
}

// extensionType is the media type a file name's extension gives: a common
// type's, else the platform's, else "".
func extensionType(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if ext == "" {
		return ""
	}
	for _, t := range commonFileTypes {
		if t.ext == ext {
			return t.mimeType
		}
	}
	return mime.TypeByExtension(ext)
}

// octetStream is the media type of bytes nothing more is known about.
const octetStream = "application/octet-stream"

// genericSniffedTypes are the sniffed types that say little about a file: an
// office document sniffs as a zip, a CSV or Markdown file as plain text.
var genericSniffedTypes = map[string]bool{
	octetStream:       true,
	"application/zip": true,
	"text/plain":      true,
}

// AreaFileType is the media type of a file-area file: the type its content
// sniffs as, normalised (FileMediaType); when that is generic (plain text, a
// zip, octet-stream), the type the name's extension gives, if any. An
// extension never makes a file an image or audio (every type the chat serves
// inline is one of those): those types are trusted to be what they say, and
// every one a tool takes is recognised by sniffing, so a .png or .mp3 that does
// not sniff as one stays what it sniffs as. The files read tool and the file
// sources of the other built-ins both type an area file by it.
func AreaFileType(name string, data []byte) string {
	sniffed := octetStream
	if len(data) > 0 {
		sniffed = FileMediaType(http.DetectContentType(data[:min(len(data), 512)]))
	}
	if !genericSniffedTypes[sniffed] {
		return sniffed
	}
	byExt := extensionType(name)
	if byExt == "" {
		return sniffed
	}
	if mt := FileMediaType(byExt); mt != octetStream && !strings.HasPrefix(mt, "image/") && !strings.HasPrefix(mt, "audio/") {
		return mt
	}
	return sniffed
}

// FileMediaType is the media type a binary content part is kept under: the
// lower-case type/subtype without parameters (a "text/csv; charset=utf-8" would
// break a data url), or application/octet-stream when it is not a concrete type.
func FileMediaType(raw string) string {
	mt, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return octetStream
	}
	typ, sub, ok := strings.Cut(mt, "/")
	if !ok || typ == "" || sub == "" || strings.ContainsAny(mt, "*") || strings.Contains(sub, "/") {
		return octetStream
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

// OneLine keeps a result line on one line: control characters, tab and line
// feed included, are removed. The built-ins that report a save (web_fetch, the
// image tools) pass each line through it, as a path or a refusal detail may
// carry one.
func OneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return -1
		}
		return r
	}, s)
}
