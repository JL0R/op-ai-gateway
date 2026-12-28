// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package files is the built-in file server of the MCP gateway (kind
// builtin_files): list, stat, read, search, write, edit, mkdir, move and
// delete over the encrypted file areas of the caller's chat. The model sees
// roots such as /me or /project/<name>, never an area id; every operation runs
// as the caller through the Backend the gateway provides. A write never
// replaces an existing file silently: it needs the version the model last saw,
// and a lost race ends as a conflict copy the result names.
package files

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/filesrc"
	"op-ai-gateway/internal/routing"
	"strings"
)

// Server is the built-in file server; it implements mcpgw.Builtin.
type Server struct {
	b Backend
	o Options
}

var _ mcpgw.Builtin = (*Server)(nil)

// Options are what the server takes beyond its Backend.
type Options struct {
	// Files resolves the source of a write (a chat reference, an area path
	// or a data: URL) as the caller reads it. Nil refuses every source.
	Files filesrc.Resolver
}

// New builds the server over b with o.
func New(b Backend, o Options) *Server { return &Server{b: b, o: o} }

// Tools is the static tool list: it needs no area and no root.
func (*Server) Tools(context.Context, mcpgw.Principal, routing.McpServer) ([]mcpgw.Tool, error) {
	return toolList(), nil
}

// call is one tool call: the caller, the roots of the call and the file system
// acting as the caller.
type call struct {
	ctx    context.Context
	s      *Server
	p      mcpgw.Principal
	chatID string
	roots  []Root
	fs     FS
}

// Call runs tool. A failure of the file system with a files.* code is a tool
// error carrying that code; any other failure is returned as an upstream error.
func (s *Server) Call(ctx context.Context, p mcpgw.Principal, _ routing.McpServer, tool string, args json.RawMessage) (mcpgw.Result, error) {
	h, ok := handlers[tool]
	if !ok {
		return mcpgw.ToolError("unknown_tool", ""), nil
	}
	chatID := mcpgw.ChatIDFrom(ctx)
	c := &call{ctx: ctx, s: s, p: p, chatID: chatID}
	roots, err := s.b.Roots(ctx, p, chatID)
	if err != nil {
		return c.fail(err)
	}
	c.roots, c.fs = roots, s.b.FS(ctx, p)
	res, err := h(c, args)
	if err != nil {
		return c.fail(err)
	}
	return res, nil
}

// handlers maps a tool name to its implementation.
var handlers = map[string]func(*call, json.RawMessage) (mcpgw.Result, error){
	"list":   (*call).list,
	"stat":   (*call).stat,
	"read":   (*call).read,
	"search": (*call).search,
	"write":  (*call).write,
	"edit":   (*call).edit,
	"mkdir":  (*call).mkdir,
	"move":   (*call).move,
	"delete": (*call).delete,
}

// toolError is a failure that is a tool error with its own message.
type toolError struct{ code, detail string }

func (e *toolError) Error() string { return e.code + ": " + e.detail }

func fail(code, detail string) error { return &toolError{code: code, detail: detail} }

// Refuse is the error a Backend returns to end the call as a tool error with
// code (a files.* code the gateway maps from the portal) and detail.
func Refuse(code, detail string) error { return fail(code, detail) }

// RefusedDetail is the code and the detail of an error made by Refuse.
func RefusedDetail(err error) (code, detail string, ok bool) {
	var te *toolError
	if errors.As(err, &te) {
		return te.code, te.detail, true
	}
	return "", "", false
}

// ErrEditAmbiguous and ErrEditNoMatch are the edit tool's refusals as errors
// the gateway maps to a status; the tool itself answers them as tool errors.
var (
	ErrEditAmbiguous error = &PathError{Code: codeEditAmbig}
	ErrEditNoMatch   error = &PathError{Code: codeEditNoMatch}
)

// hints say what to do about a code.
var hints = map[string]string{
	codeNotFound:                "no such file or directory (a root without files yet is empty)",
	codeInvalidPath:             "use an absolute path of a visible root, with no empty, . or .. segment",
	codeReadOnly:                "this root cannot be changed by you",
	codeStale:                   "the file changed since the version you passed; read or stat it again",
	"files.quota_exceeded":      "the storage quota of this root is used up",
	"files.too_large":           "the content is too large for this tool",
	"files.leased":              "this root has one writer at a time and another one holds it; try again later",
	"files.storage_unavailable": "the storage server is not reachable right now; try again later",
}

// fail turns err into the call's answer: a toolError and a files.* code become
// a tool error, anything else an upstream failure.
func (c *call) fail(err error) (mcpgw.Result, error) {
	var te *toolError
	if errors.As(err, &te) {
		return mcpgw.ToolError(te.code, te.detail), nil
	}
	var pe *PathError
	if errors.As(err, &pe) {
		return mcpgw.ToolError(pe.Code, hints[pe.Code]), nil
	}
	if code := areas.Code(err); code != "" {
		return mcpgw.ToolError(code, hints[code]), nil
	}
	return mcpgw.Result{}, err
}

// writer is the name recorded in entries and named in a conflict copy: the
// display name for a portal session principal (the session auth sets it to the
// user's display name), otherwise the user id (the service key for a service).
// A token's name, a bearer token's or a portal chat run-as token's, is its own
// label, not a person, so it does not count.
func (c *call) writer() string {
	t := c.p.Token
	if t.ID == "" && t.Name != "" {
		return t.Name
	}
	if t.UserID != "" {
		return t.UserID
	}
	return c.p.Key()
}

// decode unmarshals the tool arguments into v; an empty body is an empty object.
func decode(args json.RawMessage, v any) error {
	if len(strings.TrimSpace(string(args))) == 0 || strings.TrimSpace(string(args)) == "null" {
		args = json.RawMessage("{}")
	}
	if err := json.Unmarshal(args, v); err != nil {
		return fail(codeInvalidArgs, "the arguments do not match the tool's input schema")
	}
	return nil
}

// ok is a successful result: v as JSON text, and as the structured value.
func ok(v any) (mcpgw.Result, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return mcpgw.Result{}, err
	}
	return mcpgw.Result{Content: []mcpgw.Content{{Type: "text", Text: string(raw)}}, Structured: v}, nil
}

// normPath trims one trailing "/" a model likes to add to a directory.
func normPath(p string) string {
	if len(p) > 1 {
		p = strings.TrimSuffix(p, "/")
	}
	return p
}

// resolve finds the root of p and the inner path.
func (c *call) resolve(p string) (Root, string, error) {
	return Split(c.roots, normPath(p))
}

// ReadTarget resolves p to the root and inner path of a file to read, as the
// read tool does: a path outside the roots, a root itself and a root without an
// area yet are files.not_found, a malformed path files.invalid_path. Other
// readers of area files (the tools' file sources) use it so that a path the
// caller cannot read answers exactly as the read tool would.
func ReadTarget(roots []Root, p string) (Root, string, error) {
	root, inner, err := Split(roots, normPath(p))
	if err != nil {
		return Root{}, "", err
	}
	if root.AreaID == "" || inner == "/" {
		return Root{}, "", fail(codeNotFound, "no such file; use list for a directory")
	}
	return root, inner, nil
}

// writeTarget is resolve for a change: the root must be writable. A root without
// an area gets one when create is set (a write or mkdir); otherwise there is
// nothing to change and the path is not found.
func (c *call) writeTarget(p string, create bool) (Root, string, string, error) {
	root, inner, err := c.resolve(p)
	if err != nil {
		return Root{}, "", "", err
	}
	if !root.Writable {
		return Root{}, "", "", &PathError{Code: codeReadOnly}
	}
	area := root.AreaID
	if area == "" && !create {
		return Root{}, "", "", &PathError{Code: codeNotFound}
	}
	if area == "" {
		if area, err = c.s.b.EnsureArea(c.ctx, c.p, c.chatID, root); err != nil {
			return Root{}, "", "", err
		}
	}
	return root, inner, area, nil
}
