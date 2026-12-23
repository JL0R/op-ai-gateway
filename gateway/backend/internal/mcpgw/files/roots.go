// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package files

import (
	"context"
	"io"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/mcpgw"
	"path"
	"strings"
)

// Root is one tree the model sees, such as /me or /project/<name>: the path it
// shows under, the area behind it and whether the caller may change it. The
// model never sees the area id. AreaID is "" until the first write creates the
// area; a root without an area reads as empty.
type Root struct {
	Path     string
	AreaID   string
	Writable bool
}

// Backend resolves the roots of a call and the file system behind them. The
// gateway implements it; every method runs as the caller.
type Backend interface {
	// Roots are the roots visible to p in the chat chatID ("" outside a chat).
	Roots(ctx context.Context, p mcpgw.Principal, chatID string) ([]Root, error)
	// EnsureArea returns the area id of root, creating the area when it has none.
	EnsureArea(ctx context.Context, p mcpgw.Principal, chatID string, root Root) (string, error)
	// FS is the area client acting as p.
	FS(ctx context.Context, p mcpgw.Principal) FS
}

// FS is the part of the area client the tools use; *areas.Client satisfies it.
type FS interface {
	Stat(ctx context.Context, areaID, path string) (areas.Node, error)
	List(ctx context.Context, areaID, dir string, depth int) ([]areas.Node, error)
	ReadRange(ctx context.Context, areaID, path string, off, n int64) ([]byte, areas.Node, error)
	Open(ctx context.Context, areaID, path string) (io.ReadCloser, areas.Node, error)
	Write(ctx context.Context, areaID, path string, r io.Reader, o areas.WriteOptions) (areas.WriteResult, error)
	Mkdir(ctx context.Context, areaID, path, writer string) (areas.Node, error)
	Move(ctx context.Context, areaID, from, to, writer string) (areas.Node, error)
	Delete(ctx context.Context, areaID, path, baseVersion, writer string) error
}

var _ FS = (*areas.Client)(nil)

// Error codes of the tools that no area operation produces.
const (
	codeNotFound    = "files.not_found"
	codeInvalidPath = "files.invalid_path"
	codeReadOnly    = "files.read_only"
	codeExists      = "files.exists"
	codeStale       = "files.stale"
	codeTooLarge    = "files.too_large"
	codeEditNoMatch = "files.edit_no_match"
	codeEditAmbig   = "files.edit_ambiguous"
	codeBinary      = "files.binary"
	codeInvalidPat  = "files.invalid_pattern"
	codeCrossRoot   = "files.cross_root"
	codeInvalidArgs = "invalid_arguments"
)

// PathError is a path the tools refuse; Code is the tool error code.
type PathError struct{ Code string }

func (e *PathError) Error() string { return e.Code }

// Split finds the root p lies in, the one with the longest matching path, and
// the path inside it ("/" for the root itself). "/" and a path outside every
// root are files.not_found; a path that is not absolute or has an empty, "."
// or ".." segment is files.invalid_path.
func Split(roots []Root, p string) (Root, string, error) {
	if p == "/" {
		return Root{}, "", &PathError{Code: codeNotFound}
	}
	if _, err := areas.CleanPath(p); err != nil {
		return Root{}, "", &PathError{Code: codeInvalidPath}
	}
	best := -1
	for i, r := range roots {
		if p != r.Path && !strings.HasPrefix(p, r.Path+"/") {
			continue
		}
		if best < 0 || len(r.Path) > len(roots[best].Path) {
			best = i
		}
	}
	if best < 0 {
		return Root{}, "", &PathError{Code: codeNotFound}
	}
	inner := strings.TrimPrefix(p, roots[best].Path)
	if inner == "" {
		inner = "/"
	}
	return roots[best], inner, nil
}

// outer is the path the model sees for the inner path of a root.
func (r Root) outer(inner string) string {
	if inner == "/" {
		return r.Path
	}
	return path.Join(r.Path, inner)
}
