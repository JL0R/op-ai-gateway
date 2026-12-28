// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"io"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/files"
	"op-ai-gateway/internal/portal"
)

// fileService is the file tools' Backend: it shows the roots of the calling
// user's chat (or of an external /mcp client, which has none), creates an area
// on a first write, and hands out the area client acting as that user.
type fileService struct {
	s *Server
	// fs replaces the area client; tests only.
	fs files.FS
}

var _ files.Backend = (*fileService)(nil)

// chatFor is the chat the roots of a call belong to: the chat of a chat run
// (carried in ctx), the chat of an agent session for its run token, "" for an
// external /mcp client. An agent session of another user, or one that is gone,
// is not found.
func (f *fileService) chatFor(ctx context.Context, p mcpgw.Principal, chatID string) (string, error) {
	if chatID != "" || p.Token.AgentSessionID == "" {
		return chatID, nil
	}
	if f.s.Routes == nil {
		return "", areas.ErrNotFound
	}
	sess, err := f.s.Routes.AgentSessionByID(ctx, p.Token.AgentSessionID)
	if isStoreNotFound(err) || (err == nil && sess.UserID != p.Token.UserID) {
		return "", areas.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return sess.ChatID, nil
}

// areaRoots is the portal's roots of the call. A principal without a user (a
// service key) has none: it reaches no area.
func (f *fileService) areaRoots(ctx context.Context, p mcpgw.Principal, chatID string) ([]portal.AreaRoot, error) {
	if p.Token.UserID == "" {
		return nil, areas.ErrNotFound
	}
	chatID, err := f.chatFor(ctx, p, chatID)
	if err != nil {
		return nil, err
	}
	roots, err := f.s.Portal.FileRoots(ctx, p.Token.UserID, chatID)
	return roots, mapFileError(err)
}

// mapFileError turns the portal's refusals into the tool errors the model
// sees; any other error is returned unchanged.
func mapFileError(err error) error {
	switch {
	case errors.Is(err, portal.ErrFilesModuleDisabled), errors.Is(err, portal.ErrStorageModuleDisabled):
		return files.Refuse("files.module_disabled", "the files module is switched off")
	case errors.Is(err, portal.ErrFilesNoStorageServer):
		return files.Refuse("files.no_storage_server", noStorageServerMsg(err))
	case errors.Is(err, portal.ErrFilesNotFound):
		return areas.ErrNotFound
	}
	return err
}

func toFileRoots(in []portal.AreaRoot) []files.Root {
	out := make([]files.Root, len(in))
	for i, r := range in {
		out[i] = files.Root{Path: r.Path, AreaID: r.AreaID, Writable: r.Writable}
	}
	return out
}

// Roots implements files.Backend.
func (f *fileService) Roots(ctx context.Context, p mcpgw.Principal, chatID string) ([]files.Root, error) {
	roots, err := f.areaRoots(ctx, p, chatID)
	if err != nil {
		return nil, err
	}
	return toFileRoots(roots), nil
}

// EnsureArea implements files.Backend. The roots are computed again for the
// call, so the scope of root.Path is the caller's own, never taken from the
// model. Its callers ask only for a root that had no area: the area may have
// just been created, and its storage server learns the grant only once its
// agent fetched the transfer document again, so EnsureArea waits (bounded)
// until the storage server serves the area.
func (f *fileService) EnsureArea(ctx context.Context, p mcpgw.Principal, chatID string, root files.Root) (string, error) {
	roots, err := f.areaRoots(ctx, p, chatID)
	if err != nil {
		return "", err
	}
	for _, r := range roots {
		if r.Path != root.Path {
			continue
		}
		if !r.Writable {
			return "", areas.ErrReadOnly
		}
		ownerKind, ownerID := portal.AreaOwnerUser, p.Token.UserID
		if r.OwnerKind != "" {
			ownerKind, ownerID = r.OwnerKind, r.OwnerID
		}
		caller := portal.AreaCaller{UserID: p.Token.UserID}
		area, err := f.s.Portal.EnsureArea(ctx, caller, ownerKind, ownerID, r.Scope, r.ScopeRef)
		if err != nil {
			return "", mapFileError(err)
		}
		if err := (callerFS{inner: f.inner(), caller: caller}).AwaitArea(ctx, area.ID); err != nil {
			return "", err
		}
		return area.ID, nil
	}
	return "", areas.ErrNotFound
}

// splitPath resolves p against the roots of userID in chatID ("" outside a
// chat) and returns the root and the path inside it; the panel's file routes
// use it.
func (f *fileService) splitPath(ctx context.Context, userID, chatID, p string) (files.Root, string, error) {
	roots, err := f.s.Portal.FileRoots(ctx, userID, chatID)
	if err != nil {
		return files.Root{}, "", mapFileError(err)
	}
	return files.Split(toFileRoots(roots), p)
}

// FS implements files.Backend: the area client acting as the principal's user.
// A principal without a user acts as a caller that resolves nothing.
func (f *fileService) FS(_ context.Context, p mcpgw.Principal) files.FS {
	return callerFS{inner: f.inner(), caller: portal.AreaCaller{UserID: p.Token.UserID}}
}

// inner is the file system behind the service: the test replacement, else
// the area client, else none (nil, never a nil *areas.Client).
func (f *fileService) inner() files.FS {
	switch {
	case f.fs != nil:
		return f.fs
	case f.s.Areas != nil:
		return f.s.Areas
	}
	return nil
}

// areaAwaiter is a file system that can wait until the storage server serves
// a just-created area (the area client's AwaitArea). It stays outside
// files.FS: a file system without it does not wait.
type areaAwaiter interface {
	AwaitArea(ctx context.Context, areaID string) error
}

var _ areaAwaiter = (*areas.Client)(nil)

// callerFS puts its caller into the ctx of every call, so the area client
// resolves each operation for that caller. It keeps no ctx of its own.
type callerFS struct {
	inner  files.FS
	caller portal.AreaCaller
}

var (
	_ files.FS    = callerFS{}
	_ areaAwaiter = callerFS{}
)

func (c callerFS) with(ctx context.Context) context.Context { return withAreaCaller(ctx, c.caller) }

func (c callerFS) Stat(ctx context.Context, areaID, path string) (areas.Node, error) {
	return c.inner.Stat(c.with(ctx), areaID, path)
}

func (c callerFS) List(ctx context.Context, areaID, dir string, depth int) ([]areas.Node, error) {
	return c.inner.List(c.with(ctx), areaID, dir, depth)
}

func (c callerFS) ReadRange(ctx context.Context, areaID, path string, off, n int64) ([]byte, areas.Node, error) {
	return c.inner.ReadRange(c.with(ctx), areaID, path, off, n)
}

func (c callerFS) Open(ctx context.Context, areaID, path string) (io.ReadCloser, areas.Node, error) {
	return c.inner.Open(c.with(ctx), areaID, path)
}

func (c callerFS) Write(ctx context.Context, areaID, path string, r io.Reader, o areas.WriteOptions) (areas.WriteResult, error) {
	return c.inner.Write(c.with(ctx), areaID, path, r, o)
}

func (c callerFS) Mkdir(ctx context.Context, areaID, path, writer string) (areas.Node, error) {
	return c.inner.Mkdir(c.with(ctx), areaID, path, writer)
}

func (c callerFS) Move(ctx context.Context, areaID, from, to, writer string) (areas.Node, error) {
	return c.inner.Move(c.with(ctx), areaID, from, to, writer)
}

func (c callerFS) Delete(ctx context.Context, areaID, path, baseVersion, writer string) error {
	return c.inner.Delete(c.with(ctx), areaID, path, baseVersion, writer)
}

// AwaitArea waits, as the caller, until the storage server serves areaID; a
// file system without the wait returns at once.
func (c callerFS) AwaitArea(ctx context.Context, areaID string) error {
	a, ok := c.inner.(areaAwaiter)
	if !ok {
		return nil
	}
	return a.AwaitArea(c.with(ctx), areaID)
}
