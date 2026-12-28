// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package filesrc is what the built-in tools take a file from: a chat reference
// (blob_…, a file kept in the caller's chat), a file-area path (/me/…, as the
// files tools show it) or a base64 data: URL. The gateway implements Resolver
// over the portal's chat blobs and the file areas; this package holds the
// contract, the reference kinds and the data: URL decoding every caller shares,
// and the Saver contract that writes a tool's result back into a file area.
package filesrc

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"op-ai-gateway/internal/mcpgw"
	"strings"
)

// File is the content of one source: its bytes, its normalised media type
// (mcpgw.FileMediaType) and the name it goes by. Data is read-only: it may
// alias the source's own memory (a chat blob of the plain RAM fallback), so a
// caller that needs to change the bytes copies them first.
type File struct {
	Data     []byte
	MimeType string
	Name     string
}

// Resolver turns a source reference into its content as p reads it. limit
// bounds the bytes read: a larger source is ErrTooLarge and is never loaded
// beyond limit+1 bytes. A chat reference resolves only inside its own chat
// (mcpgw.ChatIDFrom), outside any chat it is ErrNotInChat; a reference p may
// not read, a blob of another chat included, is the files tools' not-found
// (files.not_found), never a hint that it exists elsewhere. A reference of no
// known kind is ErrInvalid. The File's Data must not be modified (see File).
//
// policy is the calling server's save_to setting (mcpconf.SaveToOf), which
// governs its file-area access in both directions: under the files rules
// (mcpconf.SaveToFilesRules, and any policy that is not
// mcpconf.SaveToAreaRights) a file-area path also needs p's effective,
// enabled builtin_files server, else it is refused as files.not_granted, the
// check Saver.Save makes; under the area rights the area's read right
// suffices. A chat reference and a data: URL are no area access and are never
// gated by it.
type Resolver interface {
	Resolve(ctx context.Context, p mcpgw.Principal, policy, ref string, limit int64) (File, error)
}

// Saver writes a tool result into the file area: the save_to of the tools that
// produce a file (web_fetch, generate_image, edit_image). The gateway
// implements it over the file areas.
type Saver interface {
	// Save writes f to path, never overwriting; policy is the calling
	// server's SaveTo setting (mcpconf.SaveToOf). Under the files rules
	// (mcpconf.SaveToFilesRules, and any policy that is not
	// mcpconf.SaveToAreaRights) p needs an effective, enabled builtin_files
	// server, else the save is refused as files.not_granted; under the area
	// rights only the area's write right counts. path is a file-area path as
	// the files tools show it, resolved with the roots of the call's chat
	// (mcpgw.ChatIDFrom); the refusals are the write tool's own (files.exists,
	// files.read_only, files.invalid_path, files.not_found, ...), and a file
	// larger than the chat blob cap is files.too_large. saved is the path the
	// file was written to.
	Save(ctx context.Context, p mcpgw.Principal, policy, path string, f File) (saved string, err error)
	// AreaAccess is the grant check Save makes first under policy: nil when
	// policy lets p reach a file area at all (always under the area rights),
	// else the files.not_granted refusal. A tool whose save follows billed
	// work (generate_image, edit_image) asks it before that work, so a save
	// that cannot happen bills nothing.
	AreaAccess(ctx context.Context, p mcpgw.Principal, policy string) error
}

// CodeUnavailable is the error code of a built-in asked for a file source or a
// save on a gateway that wires no file backend (no Resolver or Saver): the
// code the files tools answer when the files module is off, as the file area
// is just as unreachable.
const CodeUnavailable = "files.module_disabled"

// The refusals a caller maps to tool errors. ErrInvalid is wrapped with what is
// wrong; match it with errors.Is.
var (
	ErrNotInChat = errors.New("a chat reference only works inside its chat")
	ErrTooLarge  = errors.New("the file is larger than this tool accepts")
	ErrInvalid   = errors.New("the file source is not valid")
)

// chatRefPrefix starts a chat blob id, the reference a stored tool file goes by.
const chatRefPrefix = "blob_"

// IsChatRef reports a chat reference: a blob id of the caller's chat.
func IsChatRef(ref string) bool { return strings.HasPrefix(ref, chatRefPrefix) }

// IsAreaPath reports a file-area path: an absolute path as the files tools show it.
func IsAreaPath(ref string) bool { return strings.HasPrefix(ref, "/") }

// IsDataURL reports a data: URL; its scheme is case-insensitive.
func IsDataURL(ref string) bool {
	return len(ref) >= len("data:") && strings.EqualFold(ref[:len("data:")], "data:")
}

// FromDataURL decodes a base64 data: URL of any media type. The type is
// normalised (mcpgw.FileMediaType; none is application/octet-stream) and the
// name is "file" plus the type's extension. A URL that is not base64 is
// ErrInvalid; a payload above limit is ErrTooLarge, refused from its encoded
// length before anything is decoded when it is clearly larger.
func FromDataURL(ref string, limit int64) (File, error) {
	if !IsDataURL(ref) {
		return File{}, fmt.Errorf("%w: not a data: URL", ErrInvalid)
	}
	head, payload, ok := strings.Cut(ref[len("data:"):], ",")
	if !ok {
		return File{}, fmt.Errorf("%w: the data: URL is malformed", ErrInvalid)
	}
	label, ok := cutSuffixFold(strings.TrimSpace(head), ";base64")
	if !ok {
		return File{}, fmt.Errorf("%w: a data: URL must be base64", ErrInvalid)
	}
	// StdEncoding.DecodedLen counts every started quad as three bytes: it
	// overestimates padded input by up to two bytes and never exceeds what
	// unpadded input decodes to. The two bytes of slack keep a padded payload at
	// the limit from being refused here; the exact check follows the decode.
	if int64(base64.StdEncoding.DecodedLen(len(payload))) > limit+2 {
		return File{}, ErrTooLarge
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		if data, err = base64.RawStdEncoding.DecodeString(payload); err != nil {
			return File{}, fmt.Errorf("%w: the data: URL is not valid base64", ErrInvalid)
		}
	}
	if int64(len(data)) > limit {
		return File{}, ErrTooLarge
	}
	mt := mcpgw.FileMediaType(label)
	return File{Data: data, MimeType: mt, Name: mcpgw.FileName(mcpgw.Content{MimeType: mt})}, nil
}

// cutSuffixFold is strings.CutSuffix ignoring ASCII case.
func cutSuffixFold(s, suffix string) (string, bool) {
	if len(s) < len(suffix) || !strings.EqualFold(s[len(s)-len(suffix):], suffix) {
		return s, false
	}
	return s[:len(s)-len(suffix)], true
}
