// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package files

import (
	"context"
	"io"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/mcpgw"
)

// Create writes r as a new file at p as p's caller, the way the write tool
// writes one without an expected version: p resolves against the roots of
// chatID ("" outside a chat), the root must be writable (a root without an
// area gets one), an existing path is files.exists and the entry names the
// writer as the tools name it. It never overwrites: the area write carries an
// empty base version, so when a file appears at p between the check and the
// commit, the area client stores the bytes as a conflict copy next to it
// (areas.WriteResult.ConflictPath) and the other file stays as it is. It
// returns the path written, as the tools show it: p, or the conflict copy's
// path when the write lost such a race. The save_to of the tools
// that produce a file goes through it, so a save is refused exactly as a
// write is; ToolErrorOf turns a refusal into the tools' answer.
func Create(ctx context.Context, b Backend, caller mcpgw.Principal, chatID, p string, r io.Reader) (string, error) {
	roots, err := b.Roots(ctx, caller, chatID)
	if err != nil {
		return "", err
	}
	c := &call{ctx: ctx, s: &Server{b: b}, p: caller, chatID: chatID, roots: roots, fs: b.FS(ctx, caller)}
	root, inner, area, err := c.writeTarget(p, true)
	if err != nil {
		return "", err
	}
	if inner == "/" {
		return "", &PathError{Code: codeInvalidPath}
	}
	if _, err := c.fs.Stat(ctx, area, inner); err == nil {
		return "", fail(codeExists, root.outer(inner)+" already exists; a save never overwrites, choose a new path")
	} else if areas.Code(err) != codeNotFound {
		return "", err
	}
	res, err := c.fs.Write(ctx, area, inner, r, areas.WriteOptions{BaseVersion: "", Writer: c.writer()})
	if err != nil {
		return "", err
	}
	return root.outer(res.Node.Path), nil
}

// ToolErrorOf is the tool error the file tools answer err with: a refusal
// (Refuse), a path the tools refuse and an area error with a files.* code. Any
// other error is no refusal (false): the caller treats it as an upstream
// failure.
func ToolErrorOf(err error) (mcpgw.Result, bool) {
	if err == nil {
		return mcpgw.Result{}, false
	}
	res, upstream := (&call{}).fail(err)
	if upstream != nil {
		return mcpgw.Result{}, false
	}
	return res, true
}
