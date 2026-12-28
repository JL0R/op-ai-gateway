// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bufio"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/files"
	"op-ai-gateway/internal/portal"
	"path"
	"strconv"
	"strings"
	"time"
)

const (
	pathPortalFilesAreas = "/api/portal/files/areas"

	// codeFilesFailed is the uncategorized fallback of the file-area endpoints: a
	// store failure.
	codeFilesFailed = "files.request_failed"
)

// writeFilesError maps a portal files or chat-group error; every mapped sentinel
// lives in sharedErrorMap, so only the fallback is local.
func writeFilesError(w http.ResponseWriter, err error) {
	writeMappedError(w, err, nil, http.StatusInternalServerError, codeFilesFailed, "files request failed")
}

func writeMethodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
}

// handlePortalFilesAreas backs GET /api/portal/files/areas: the caller's live file
// areas with their usage. The area list reads only the caller's own rows.
func (s *Server) handlePortalFilesAreas(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w, http.MethodGet)
		return
	}
	if !s.requireFilesModule(w, r) {
		return
	}
	data, err := s.Portal.ListMyAreas(r.Context(), token.UserID)
	if err != nil {
		writeFilesError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

const pathPortalFiles = "/api/portal/files/"

// panelFS is what the panel's file routes need of the area client: the file
// tools' operations plus the history of an area.
type panelFS interface {
	files.FS
	Seq(areaID string) (uint64, bool)
	Snapshots(ctx context.Context, areaID string) ([]areas.Snapshot, error)
	ListAt(ctx context.Context, areaID string, seq uint64, dir string, depth int) ([]areas.Node, error)
	OpenAt(ctx context.Context, areaID string, seq uint64, path string) (io.ReadCloser, areas.Node, error)
	Versions(ctx context.Context, areaID, path string) ([]areas.Version, error)
	RestoreAt(ctx context.Context, areaID string, seq uint64, path, to, writer string) (areas.RestoreResult, error)
}

var _ panelFS = (*areas.Client)(nil)

// registerPortalFileRoutes serves the chat file panel's API. Every route needs
// gateway:use and the files module, and runs every area operation as the
// session user.
func (s *Server) registerPortalFileRoutes() {
	route := func(name, method string, h func(*filePanelCall)) {
		s.mux.HandleFunc(pathPortalFiles+name, func(w http.ResponseWriter, r *http.Request) {
			c, ok := s.openFilePanelCall(w, r, method)
			if ok {
				h(c)
			}
		})
	}
	route("roots", http.MethodGet, (*filePanelCall).roots)
	route("list", http.MethodGet, (*filePanelCall).list)
	route("stat", http.MethodGet, (*filePanelCall).stat)
	route("snapshots", http.MethodGet, (*filePanelCall).snapshots)
	route("versions", http.MethodGet, (*filePanelCall).versions)
	route("mkdir", http.MethodPost, (*filePanelCall).mkdir)
	route("move", http.MethodPost, (*filePanelCall).move)
	route("delete", http.MethodPost, (*filePanelCall).remove)
	route("restore", http.MethodPost, (*filePanelCall).restore)
	s.mux.HandleFunc(pathPortalFiles+"content", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodPut {
			if _, ok := s.requireWebScope(w, r, scopeGatewayUse); ok {
				writeMethodNotAllowed(w, http.MethodGet+", "+http.MethodPut)
			}
			return
		}
		c, ok := s.openFilePanelCall(w, r, r.Method)
		if !ok {
			return
		}
		if r.Method == http.MethodGet {
			c.content()
		} else {
			c.putContent()
		}
	})
}

// filePanelCall is one authenticated panel request: the session user, the
// chat the paths are resolved in, and the file system acting as that user.
type filePanelCall struct {
	s      *Server
	w      http.ResponseWriter
	r      *http.Request
	token  auth.Token
	ctx    context.Context
	chatID string
	body   map[string]any
	fs     panelFS
}

func (s *Server) openFilePanelCall(w http.ResponseWriter, r *http.Request, method string) (*filePanelCall, bool) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return nil, false
	}
	if r.Method != method {
		writeMethodNotAllowed(w, method)
		return nil, false
	}
	if !s.requireFilesModule(w, r) {
		return nil, false
	}
	c := &filePanelCall{s: s, w: w, r: r, token: token}
	c.ctx = withAreaCaller(r.Context(), portal.AreaCaller{UserID: token.UserID})
	switch {
	case s.filePanel != nil:
		c.fs = s.filePanel
	case s.Areas != nil:
		c.fs = s.Areas
	default:
		c.fail(areas.ErrUnavailable)
		return nil, false
	}
	if r.Method == http.MethodPost {
		c.body = map[string]any{}
		if !decodeChatGroupBody(w, r, &c.body) {
			return nil, false
		}
		c.chatID = c.str("chat_id")
	} else {
		c.chatID = r.URL.Query().Get("chat_id")
	}
	return c, true
}

// str is a string field of a POST body, "" when absent or not a string.
func (c *filePanelCall) str(key string) string {
	v, _ := c.body[key].(string)
	return v
}

// arg is a query parameter of a GET or PUT, a body field of a POST.
func (c *filePanelCall) arg(key string) string {
	if c.body != nil {
		return c.str(key)
	}
	return c.r.URL.Query().Get(key)
}

// seq is the optional history state selector; ok is false when it was
// malformed (the error is written).
func (c *filePanelCall) seq() (seq uint64, has, ok bool) {
	raw := c.r.URL.Query().Get("seq")
	if c.body != nil {
		if f, isNum := c.body["seq"].(float64); isNum {
			if f < 0 || f != float64(uint64(f)) {
				c.invalid("seq must be a whole number of 0 or more")
				return 0, false, false
			}
			return uint64(f), true, true
		}
		return 0, false, true
	}
	if raw == "" {
		return 0, false, true
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		c.invalid("seq must be a whole number of 0 or more")
		return 0, false, false
	}
	return n, true, true
}

func (c *filePanelCall) invalid(msg string) {
	writeJSON(c.w, http.StatusBadRequest, apierror.Response("files.invalid_request", msg, ""))
}

// fail answers err: the area client's and the file tools' refusals with their
// mapped statuses (a files.Refuse with its own code and detail), everything
// else as the generic files failure.
func (c *filePanelCall) fail(err error) {
	var pe *files.PathError
	if errors.As(err, &pe) && !errors.Is(err, files.ErrEditAmbiguous) && !errors.Is(err, files.ErrEditNoMatch) {
		switch pe.Code {
		case "files.not_found":
			err = areas.ErrNotFound
		case "files.invalid_path":
			err = areas.ErrInvalidPath
		default:
			writeJSON(c.w, http.StatusBadRequest, apierror.Response(pe.Code, "the request is not valid", ""))
			return
		}
	}
	if code, detail, ok := files.RefusedDetail(err); ok {
		writeJSON(c.w, http.StatusConflict, apierror.Response(code, detail, ""))
		return
	}
	writeFilesError(c.w, err)
}

// resolve splits p against the roots of the session user in the call's chat.
func (c *filePanelCall) resolve(p string) (files.Root, string, bool) {
	root, inner, err := (&fileService{s: c.s}).splitPath(c.ctx, c.token.UserID, c.chatID, p)
	if err != nil {
		c.fail(err)
		return files.Root{}, "", false
	}
	return root, inner, true
}

// resolveWritable is resolve for a change: a root the user may not change is
// files.read_only, before anything is read from the request.
func (c *filePanelCall) resolveWritable(p string) (files.Root, string, bool) {
	root, inner, ok := c.resolve(p)
	if !ok {
		return root, "", false
	}
	if !root.Writable {
		c.fail(areas.ErrReadOnly)
		return root, "", false
	}
	return root, inner, true
}

// ensure is the area of root, created by the first change (which waits until
// the storage server serves the new area, see fileService.EnsureArea).
func (c *filePanelCall) ensure(root files.Root) (string, bool) {
	if root.AreaID != "" {
		return root.AreaID, true
	}
	id, err := (&fileService{s: c.s, fs: c.fs}).EnsureArea(c.ctx, mcpgw.Principal{Token: c.token}, c.chatID, root)
	if err != nil {
		c.fail(mapFileError(err))
		return "", false
	}
	return id, true
}

// writer is the name recorded for a change: the session's display name, else
// the user id.
func (c *filePanelCall) writer() string {
	if c.token.ID == "" && c.token.Name != "" {
		return c.token.Name
	}
	return c.token.UserID
}

// outerPath is the root-prefixed path of the inner path of a root.
func outerPath(root files.Root, inner string) string {
	if inner == "/" || inner == "" {
		return root.Path
	}
	return path.Join(root.Path, inner)
}

type nodeDTO struct {
	Path    string `json:"path"`
	Type    string `json:"type"`
	Size    int64  `json:"size"`
	MTime   string `json:"mtime"`
	Exec    bool   `json:"exec"`
	Version string `json:"version"`
}

func toNodeDTO(root files.Root, n areas.Node) nodeDTO {
	return nodeDTO{Path: outerPath(root, n.Path), Type: n.Type, Size: n.Size, MTime: n.MTime.UTC().Format(time.RFC3339Nano), Exec: n.Exec, Version: n.VersionID}
}

func (c *filePanelCall) roots() {
	roots, err := c.s.Portal.FileRoots(c.ctx, c.token.UserID, c.chatID)
	if err != nil {
		c.fail(mapFileError(err))
		return
	}
	// Seq is the root's journal seq (0 for a root without an area yet): the
	// panel polls the roots and lists a root's open folders again when its
	// seq moved. It is read from the cached tree without a request, so the
	// poll costs the storage servers nothing; a root with no current cached
	// tree (never listed, evicted, or its subscription gone silent) has none,
	// and the panel's next listing loads or refreshes it.
	type rootDTO struct {
		Path     string  `json:"path"`
		Writable bool    `json:"writable"`
		Scope    string  `json:"scope"`
		Seq      *uint64 `json:"seq,omitempty"`
	}
	out := make([]rootDTO, len(roots))
	for i, r := range roots {
		out[i] = rootDTO{Path: r.Path, Writable: r.Writable, Scope: r.Scope}
		var seq uint64
		if r.AreaID != "" {
			var ok bool
			if seq, ok = c.fs.Seq(r.AreaID); !ok {
				continue
			}
		}
		out[i].Seq = &seq
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"data": out})
}

func (c *filePanelCall) list() {
	root, inner, ok := c.resolve(c.arg("path"))
	if !ok {
		return
	}
	depth := 1
	if raw := c.arg("depth"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			c.invalid("depth must be a whole number of 1 or more")
			return
		}
		depth = n
	}
	seq, hasSeq, ok := c.seq()
	if !ok {
		return
	}
	out := []nodeDTO{}
	if root.AreaID != "" {
		var nodes []areas.Node
		var err error
		if hasSeq {
			nodes, err = c.fs.ListAt(c.ctx, root.AreaID, seq, inner, depth)
		} else {
			nodes, err = c.fs.List(c.ctx, root.AreaID, inner, depth)
		}
		if err != nil {
			c.fail(err)
			return
		}
		for _, n := range nodes {
			out = append(out, toNodeDTO(root, n))
		}
	} else if inner != "/" {
		c.fail(areas.ErrNotFound)
		return
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"data": out})
}

func (c *filePanelCall) stat() {
	root, inner, ok := c.resolve(c.arg("path"))
	if !ok {
		return
	}
	if root.AreaID == "" {
		c.fail(areas.ErrNotFound)
		return
	}
	n, err := c.fs.Stat(c.ctx, root.AreaID, inner)
	if err != nil {
		c.fail(err)
		return
	}
	writeJSON(c.w, http.StatusOK, toNodeDTO(root, n))
}

// inlineAllowed says whether a browser may show the sniffed type in place: plain text and
// images. Anything that can carry script (html, xml, svg) is an attachment.
func inlineAllowed(sniffed string) bool {
	return sniffed == "text/plain" || strings.HasPrefix(sniffed, "text/plain;") ||
		(strings.HasPrefix(sniffed, "image/") && !strings.Contains(sniffed, "svg"))
}

// looksLikeSVG is true for a file that may be SVG: a browser runs script in an
// SVG shown in place, though the sniffer reports it as text.
func looksLikeSVG(name string, head []byte) bool {
	return strings.EqualFold(path.Ext(name), ".svg") || strings.Contains(strings.ToLower(string(head)), "<svg")
}

func (c *filePanelCall) content() {
	root, inner, ok := c.resolve(c.arg("path"))
	if !ok {
		return
	}
	if root.AreaID == "" {
		c.fail(areas.ErrNotFound)
		return
	}
	seq, hasSeq, ok := c.seq()
	if !ok {
		return
	}
	var rc io.ReadCloser
	var n areas.Node
	var err error
	if hasSeq {
		rc, n, err = c.fs.OpenAt(c.ctx, root.AreaID, seq, inner)
	} else {
		rc, n, err = c.fs.Open(c.ctx, root.AreaID, inner)
	}
	if err != nil {
		c.fail(err)
		return
	}
	defer func() { _ = rc.Close() }()
	br := bufio.NewReaderSize(rc, 512)
	head, _ := br.Peek(512)
	sniffed := http.DetectContentType(head)
	ctype := sniffed
	if strings.HasPrefix(sniffed, "text/") {
		ctype = "text/plain; charset=utf-8"
	}
	disposition := "attachment"
	if c.r.URL.Query().Get("inline") == "1" && inlineAllowed(sniffed) && !looksLikeSVG(inner, head) {
		disposition = "inline"
	}
	if disposition == "attachment" {
		if v := mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(inner)}); v != "" {
			disposition = v
		}
	}
	h := c.w.Header()
	h.Set("Content-Type", ctype)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox")
	h.Set("Content-Disposition", disposition)
	if n.Size > 0 {
		h.Set("Content-Length", strconv.FormatInt(n.Size, 10))
	}
	c.w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(c.w, br)
}

func (c *filePanelCall) putContent() {
	root, inner, ok := c.resolveWritable(c.arg("path"))
	if !ok {
		return
	}
	areaID, ok := c.ensure(root)
	if !ok {
		return
	}
	res, err := c.fs.Write(c.ctx, areaID, inner, c.r.Body, areas.WriteOptions{BaseVersion: c.r.URL.Query().Get("base_version"), Writer: c.writer()})
	if err != nil {
		c.fail(err)
		return
	}
	conflict := ""
	if res.ConflictPath != "" {
		conflict = outerPath(root, res.ConflictPath)
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"node": toNodeDTO(root, res.Node), "conflict_path": conflict})
}

func (c *filePanelCall) mkdir() {
	root, inner, ok := c.resolveWritable(c.str("path"))
	if !ok {
		return
	}
	areaID, ok := c.ensure(root)
	if !ok {
		return
	}
	n, err := c.fs.Mkdir(c.ctx, areaID, inner, c.writer())
	if err != nil {
		c.fail(err)
		return
	}
	writeJSON(c.w, http.StatusOK, toNodeDTO(root, n))
}

// sameRoot resolves the second path of a move or restore and refuses another
// root.
func (c *filePanelCall) sameRoot(root files.Root, p string) (string, bool) {
	to, inner, ok := c.resolve(p)
	if !ok {
		return "", false
	}
	if to.Path != root.Path {
		writeJSON(c.w, http.StatusBadRequest, apierror.Response("files.cross_root", "the destination must be in the same root", ""))
		return "", false
	}
	return inner, true
}

func (c *filePanelCall) move() {
	root, from, ok := c.resolveWritable(c.str("from"))
	if !ok {
		return
	}
	to, ok := c.sameRoot(root, c.str("to"))
	if !ok {
		return
	}
	if root.AreaID == "" {
		c.fail(areas.ErrNotFound)
		return
	}
	n, err := c.fs.Move(c.ctx, root.AreaID, from, to, c.writer())
	if err != nil {
		c.fail(err)
		return
	}
	writeJSON(c.w, http.StatusOK, toNodeDTO(root, n))
}

func (c *filePanelCall) remove() {
	root, inner, ok := c.resolveWritable(c.str("path"))
	if !ok {
		return
	}
	if root.AreaID == "" {
		c.fail(areas.ErrNotFound)
		return
	}
	if err := c.fs.Delete(c.ctx, root.AreaID, inner, c.str("base_version"), c.writer()); err != nil {
		c.fail(err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

func (c *filePanelCall) snapshots() {
	root, _, ok := c.resolve(c.arg("root"))
	if !ok {
		return
	}
	type snapDTO struct {
		Seq  uint64 `json:"seq"`
		Time string `json:"time"`
	}
	out := []snapDTO{}
	if root.AreaID != "" {
		snaps, err := c.fs.Snapshots(c.ctx, root.AreaID)
		if err != nil {
			c.fail(err)
			return
		}
		for _, sn := range snaps {
			out = append(out, snapDTO{Seq: sn.Seq, Time: sn.Time.UTC().Format(time.RFC3339Nano)})
		}
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"data": out})
}

func (c *filePanelCall) versions() {
	root, inner, ok := c.resolve(c.arg("path"))
	if !ok {
		return
	}
	type versionDTO struct {
		Version string `json:"version"`
		Seq     uint64 `json:"seq"`
		Time    string `json:"time"`
		Size    int64  `json:"size"`
		Writer  string `json:"writer"`
		Deleted bool   `json:"deleted"`
	}
	out := []versionDTO{}
	if root.AreaID != "" {
		vs, err := c.fs.Versions(c.ctx, root.AreaID, inner)
		if err != nil {
			c.fail(err)
			return
		}
		for _, v := range vs {
			out = append(out, versionDTO{Version: v.VersionID, Seq: v.Seq, Time: v.Time.UTC().Format(time.RFC3339Nano), Size: v.Size, Writer: v.Writer, Deleted: v.Deleted})
		}
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"data": out})
}

func (c *filePanelCall) restore() {
	root, inner, ok := c.resolveWritable(c.str("path"))
	if !ok {
		return
	}
	seq, hasSeq, ok := c.seq()
	if !ok {
		return
	}
	if !hasSeq {
		c.invalid("seq is required")
		return
	}
	to := ""
	if p := c.str("to"); p != "" {
		if to, ok = c.sameRoot(root, p); !ok {
			return
		}
	}
	if root.AreaID == "" {
		c.fail(areas.ErrNotFound)
		return
	}
	res, err := c.fs.RestoreAt(c.ctx, root.AreaID, seq, inner, to, c.writer())
	if err != nil {
		c.fail(err)
		return
	}
	conflicts := make([]string, len(res.ConflictPaths))
	for i, p := range res.ConflictPaths {
		conflicts[i] = outerPath(root, p)
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"restored": res.Restored, "deleted": res.Deleted, "conflict_paths": conflicts})
}
