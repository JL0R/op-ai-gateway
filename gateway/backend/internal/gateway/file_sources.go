// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/files"
	"op-ai-gateway/internal/mcpgw/filesrc"
	"op-ai-gateway/internal/portal"
	"path"
	"strings"
)

// fileSources is the built-in tools' filesrc.Resolver: a chat reference is a
// blob of the call's chat (portal ChatBlobForChat), an area path is read
// through the file service exactly as the files tools read it (the same roots,
// the same refusals, the area client acting as the caller), and a data: URL is
// decoded in place. Every refusal of the files tools reaches the caller as the
// same error (a files.* code), so a tool that maps it answers as they do.
type fileSources struct {
	files *fileService
}

var (
	_ filesrc.Resolver = (*fileSources)(nil)
	_ filesrc.Saver    = (*fileSources)(nil)
)

// Resolve implements filesrc.Resolver. The returned Data is read-only: a chat
// blob of the plain (RAM) fallback aliases the store's memory.
func (r *fileSources) Resolve(ctx context.Context, p mcpgw.Principal, ref string, limit int64) (filesrc.File, error) {
	ref = strings.TrimSpace(ref)
	switch {
	case filesrc.IsChatRef(ref):
		return r.chatFile(ctx, p, ref, limit)
	case filesrc.IsAreaPath(ref):
		return r.areaFile(ctx, p, ref, limit)
	case filesrc.IsDataURL(ref):
		return filesrc.FromDataURL(ref, limit)
	}
	return filesrc.File{}, fmt.Errorf("%w: a file is a chat file reference (blob_...), a file-area path or a base64 data: URL", filesrc.ErrInvalid)
}

// chatFile reads blob id of the call's chat as p. Outside a chat it is
// ErrNotInChat; a blob p may not read in this chat -- one of another chat of
// the same user included -- is files.not_found, the answer for an unknown id.
func (r *fileSources) chatFile(ctx context.Context, p mcpgw.Principal, id string, limit int64) (filesrc.File, error) {
	chatID := mcpgw.ChatIDFrom(ctx)
	if chatID == "" {
		return filesrc.File{}, filesrc.ErrNotInChat
	}
	if r.files.s.Portal == nil {
		return filesrc.File{}, areas.ErrNotFound
	}
	data, mediaType, err := r.files.s.Portal.ChatBlobForChat(ctx, p.Token, chatID, id)
	if errors.Is(err, portal.ErrChatBlobNotFound) {
		return filesrc.File{}, areas.ErrNotFound
	}
	if err != nil {
		return filesrc.File{}, err
	}
	if int64(len(data)) > limit {
		return filesrc.File{}, filesrc.ErrTooLarge
	}
	mt := mcpgw.FileMediaType(mediaType)
	// A blob row keeps no name; the type's extension is all there is.
	return filesrc.File{Data: data, MimeType: mt, Name: mcpgw.FileName(mcpgw.Content{MimeType: mt})}, nil
}

// areaFile reads the area file at ref as p, with the roots of the call's chat
// ("" outside one), never further than limit+1 bytes. The media type is
// sniffed from the content, as the bytes are all that is known about them.
func (r *fileSources) areaFile(ctx context.Context, p mcpgw.Principal, ref string, limit int64) (filesrc.File, error) {
	roots, err := r.files.Roots(ctx, p, mcpgw.ChatIDFrom(ctx))
	if err != nil {
		return filesrc.File{}, err
	}
	root, inner, err := files.ReadTarget(roots, ref)
	if err != nil {
		return filesrc.File{}, err
	}
	rc, node, err := r.files.FS(ctx, p).Open(ctx, root.AreaID, inner)
	if err != nil {
		return filesrc.File{}, err
	}
	defer func() { _ = rc.Close() }()
	// Only a file is a source; a directory answers as the read tool does.
	if node.Type != "file" {
		return filesrc.File{}, areas.ErrNotFound
	}
	if node.Size > limit {
		return filesrc.File{}, filesrc.ErrTooLarge
	}
	// The node's size may be stale; the read itself stops one byte past the
	// limit (clamped, so a limit of MaxInt64 does not wrap to a negative bound).
	bound := max(limit, 0)
	if bound < math.MaxInt64 {
		bound++
	}
	data, err := io.ReadAll(io.LimitReader(rc, bound))
	if err != nil {
		return filesrc.File{}, err
	}
	if int64(len(data)) > limit {
		return filesrc.File{}, filesrc.ErrTooLarge
	}
	name := path.Base(inner)
	return filesrc.File{Data: data, MimeType: areaFileType(name, data), Name: name}, nil
}

// Save implements filesrc.Saver: f goes to path as a new file, written as the
// files tools write one (files.Create: the same roots, the same refusals, the
// writer named alike, never an overwrite; a lost race returns the conflict
// copy's path). The path is taken as given, as the write tool takes it. Under the files rules p first needs
// an effective, enabled builtin_files server; a directory error never allows.
// A file over the chat blob cap is files.too_large.
func (r *fileSources) Save(ctx context.Context, p mcpgw.Principal, policy, path string, f filesrc.File) (string, error) {
	if policy != mcpconf.SaveToAreaRights {
		if err := r.filesGranted(ctx, p); err != nil {
			return "", err
		}
	}
	if int64(len(f.Data)) > portal.DefaultMaxChatBlobBytes {
		return "", files.Refuse("files.too_large", fmt.Sprintf("the file is larger than %d bytes, the most a save writes", portal.DefaultMaxChatBlobBytes))
	}
	return files.Create(ctx, r.files, p, mcpgw.ChatIDFrom(ctx), path, bytes.NewReader(f.Data))
}

// filesGranted is nil when p has an effective, enabled builtin_files server,
// else the files.not_granted refusal; without an MCP directory no files server
// is known.
func (r *fileSources) filesGranted(ctx context.Context, p mcpgw.Principal) error {
	notGranted := files.Refuse("files.not_granted", "saving needs access to a files server")
	dir := r.files.s.mcpDirectory
	if dir == nil {
		return notGranted
	}
	servers, err := dir.McpEffectiveServers(ctx, p.Token, p.FullGrant)
	if err != nil {
		return err
	}
	for _, srv := range servers {
		if srv.Enabled && srv.Kind == mcpconf.KindFiles {
			return nil
		}
	}
	return notGranted
}

// genericSniffedTypes are the sniffed types that say little about a file: an
// office document sniffs as a zip, a CSV or Markdown file as plain text.
var genericSniffedTypes = map[string]bool{
	"application/octet-stream": true,
	"application/zip":          true,
	"text/plain":               true,
}

// extensionTypes are the types of common document extensions the platform's
// MIME tables may lack (Go's built-in table has none of them), so the answer
// does not depend on the host.
var extensionTypes = map[string]string{
	".csv":  "text/csv",
	".md":   "text/markdown",
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".odt":  "application/vnd.oasis.opendocument.text",
	".ods":  "application/vnd.oasis.opendocument.spreadsheet",
	".odp":  "application/vnd.oasis.opendocument.presentation",
}

// areaFileType is the media type of an area file: the sniffed type, normalised
// (mcpgw.FileMediaType); when that is generic, the type the name's extension
// gives, if any. An extension never makes a file an image or audio, nor any
// type the chat serves inline (portal.InlineChatBlobType): those types are
// trusted to be what they say, and every one a tool takes is recognised by
// sniffing, so a .png or .mp3 that does not sniff as one stays what it sniffs
// as.
func areaFileType(name string, data []byte) string {
	sniffed := "application/octet-stream"
	if len(data) > 0 {
		sniffed = mcpgw.FileMediaType(http.DetectContentType(data[:min(len(data), 512)]))
	}
	if !genericSniffedTypes[sniffed] {
		return sniffed
	}
	ext := strings.ToLower(path.Ext(name))
	byExt, ok := extensionTypes[ext]
	if !ok {
		byExt = mime.TypeByExtension(ext)
	}
	if byExt == "" {
		return sniffed
	}
	if mt := mcpgw.FileMediaType(byExt); mt != "application/octet-stream" && !mediaLikeType(mt) {
		return mt
	}
	return sniffed
}

// mediaLikeType reports a type an extension must not assign: an image or audio
// type, or one the chat serves inline.
func mediaLikeType(mt string) bool {
	return strings.HasPrefix(mt, "image/") || strings.HasPrefix(mt, "audio/") || portal.InlineChatBlobType(mt)
}
