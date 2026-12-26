// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"slices"
	"strings"
)

const (
	pathPortalFileProjects       = "/api/portal/file-projects"
	pathPortalFileProjectInvites = "/api/portal/file-project-invites/accept"

	// codeFileProjectsFailed is the uncategorized fallback of the project endpoints.
	codeFileProjectsFailed = "file_projects.request_failed"
)

// fileProjectUpdateRequest is the body of PATCH /{id}: a new name, a new
// placement server ("" clears it), or both. A field left out is not touched.
type fileProjectUpdateRequest struct {
	Name            *string `json:"name"`
	StorageServerID *string `json:"storage_server_id"`
}

type fileProjectMemberRequest struct {
	UserID string `json:"user_id"`
	Role   string `json:"role"`
}

type fileProjectRoleRequest struct {
	Role string `json:"role"`
}

type fileProjectInviteRequest struct {
	Email string `json:"email"`
	Role  string `json:"role"`
}

type fileProjectAcceptRequest struct {
	Token string `json:"token"`
}

// writeFileProjectsError maps a portal project error; every mapped sentinel is
// in sharedErrorMap, so only the fallback is local.
func writeFileProjectsError(w http.ResponseWriter, err error) {
	writeMappedError(w, err, nil, http.StatusInternalServerError, codeFileProjectsFailed, "file project request failed")
}

func fileProjectNotFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, apierror.Response("file_projects.not_found", "file project not found", ""))
}

// handlePortalFileProjects serves the collection: GET lists the caller's
// projects, POST creates one ({"name"}). Needs gateway:use and the files module.
func (s *Server) handlePortalFileProjects(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodGet+", "+http.MethodPost)
		return
	}
	if !s.requireFilesModule(w, r) {
		return
	}
	if r.Method == http.MethodGet {
		data, err := s.Portal.ListFileProjects(r.Context(), token.UserID)
		if err != nil {
			writeFileProjectsError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": data})
		return
	}
	var req chatGroupNameRequest
	if !decodeChatGroupBody(w, r, &req) {
		return
	}
	dto, err := s.Portal.CreateFileProject(r.Context(), token.UserID, req.Name)
	if err != nil {
		writeFileProjectsError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, dto)
}

// handlePortalFileProjectItem routes everything under /api/portal/file-projects/.
// A project of which the caller is no member answers exactly like an unknown id.
func (s *Server) handlePortalFileProjectItem(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, pathPortalFileProjects+"/"), "/"), "/")
	if parts[0] == "" {
		fileProjectNotFound(w)
		return
	}
	var allow string
	var handle func(*fileProjectCall)
	switch {
	case len(parts) == 1:
		allow, handle = http.MethodGet+", "+http.MethodPatch+", "+http.MethodDelete, (*fileProjectCall).project
	case len(parts) == 2 && parts[1] == "areas":
		allow, handle = http.MethodGet, (*fileProjectCall).areas
	case len(parts) == 2 && parts[1] == "storage-servers":
		allow, handle = http.MethodGet, (*fileProjectCall).storageServers
	case len(parts) == 2 && parts[1] == "candidates":
		allow, handle = http.MethodGet, (*fileProjectCall).candidates
	case len(parts) == 2 && parts[1] == "members":
		allow, handle = http.MethodPost, (*fileProjectCall).addMember
	case len(parts) == 3 && parts[1] == "members" && parts[2] != "":
		allow, handle = http.MethodPatch+", "+http.MethodDelete, (*fileProjectCall).member
	case len(parts) == 2 && parts[1] == "invites":
		allow, handle = http.MethodGet+", "+http.MethodPost, (*fileProjectCall).invites
	case len(parts) == 3 && parts[1] == "invites" && parts[2] != "":
		allow, handle = http.MethodDelete, (*fileProjectCall).revokeInvite
	default:
		fileProjectNotFound(w)
		return
	}
	if !slices.Contains(strings.Split(allow, ", "), r.Method) {
		writeMethodNotAllowed(w, allow)
		return
	}
	if !s.requireFilesModule(w, r) {
		return
	}
	handle(&fileProjectCall{s: s, w: w, r: r, token: token, parts: parts})
}

// fileProjectCall is one authenticated project request; parts is the path below
// the collection: the project id first.
type fileProjectCall struct {
	s     *Server
	w     http.ResponseWriter
	r     *http.Request
	token auth.Token
	parts []string
}

func (c *fileProjectCall) fail(err error) { writeFileProjectsError(c.w, err) }

func (c *fileProjectCall) storageServers() {
	data, err := c.s.Portal.FileProjectStorageServers(c.r.Context(), c.token.UserID, c.parts[0])
	if err != nil {
		c.fail(err)
		return
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"data": data})
}

func (c *fileProjectCall) project() {
	ctx, uid, id := c.r.Context(), c.token.UserID, c.parts[0]
	switch c.r.Method {
	case http.MethodGet:
		dto, err := c.s.Portal.GetFileProject(ctx, uid, id)
		if err != nil {
			c.fail(err)
			return
		}
		writeJSON(c.w, http.StatusOK, dto)
	case http.MethodDelete:
		if err := c.s.Portal.DeleteFileProject(ctx, uid, id); err != nil {
			c.fail(err)
			return
		}
		c.w.WriteHeader(http.StatusNoContent)
	default:
		c.update()
	}
}

// update is PATCH /{id}: rename and/or placement, owner only. The placement
// applies to areas created afterwards.
func (c *fileProjectCall) update() {
	var req fileProjectUpdateRequest
	if !decodeChatGroupBody(c.w, c.r, &req) {
		return
	}
	if req.Name == nil && req.StorageServerID == nil {
		writeJSON(c.w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, "name or storage_server_id is required", ""))
		return
	}
	ctx, uid, id := c.r.Context(), c.token.UserID, c.parts[0]
	var dto any
	var err error
	if req.StorageServerID != nil {
		dto, err = c.s.Portal.SetFileProjectStorageServer(ctx, uid, id, strings.TrimSpace(*req.StorageServerID))
		if err != nil {
			c.fail(err)
			return
		}
	}
	if req.Name != nil {
		dto, err = c.s.Portal.RenameFileProject(ctx, uid, id, *req.Name)
		if err != nil {
			c.fail(err)
			return
		}
	}
	writeJSON(c.w, http.StatusOK, dto)
}

// areas is GET /{id}/areas: the project's existing areas with usage and quota,
// for every member.
func (c *fileProjectCall) areas() {
	data, err := c.s.Portal.FileProjectAreas(c.r.Context(), c.token.UserID, c.parts[0])
	if err != nil {
		c.fail(err)
		return
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"data": data})
}

func (c *fileProjectCall) candidates() {
	data, err := c.s.Portal.FileProjectCandidates(c.r.Context(), c.token.UserID, c.parts[0], c.r.URL.Query().Get("q"))
	if err != nil {
		c.fail(err)
		return
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"data": data})
}

func (c *fileProjectCall) addMember() {
	var req fileProjectMemberRequest
	if !decodeChatGroupBody(c.w, c.r, &req) {
		return
	}
	dto, err := c.s.Portal.AddFileProjectMember(c.r.Context(), c.token.UserID, c.parts[0], req.UserID, req.Role)
	if err != nil {
		c.fail(err)
		return
	}
	writeJSON(c.w, http.StatusCreated, dto)
}

// member is PATCH (role) or DELETE (remove, or leave when it is the caller).
func (c *fileProjectCall) member() {
	ctx, uid, id, memberID := c.r.Context(), c.token.UserID, c.parts[0], c.parts[2]
	if c.r.Method == http.MethodDelete {
		if err := c.s.Portal.RemoveFileProjectMember(ctx, uid, id, memberID); err != nil {
			c.fail(err)
			return
		}
		c.w.WriteHeader(http.StatusNoContent)
		return
	}
	var req fileProjectRoleRequest
	if !decodeChatGroupBody(c.w, c.r, &req) {
		return
	}
	dto, err := c.s.Portal.SetFileProjectMemberRole(ctx, uid, id, memberID, req.Role)
	if err != nil {
		c.fail(err)
		return
	}
	writeJSON(c.w, http.StatusOK, dto)
}

func (c *fileProjectCall) invites() {
	ctx, uid, id := c.r.Context(), c.token.UserID, c.parts[0]
	if c.r.Method == http.MethodGet {
		data, err := c.s.Portal.ListFileProjectInvites(ctx, uid, id)
		if err != nil {
			c.fail(err)
			return
		}
		writeJSON(c.w, http.StatusOK, map[string]any{"data": data})
		return
	}
	var req fileProjectInviteRequest
	if !decodeChatGroupBody(c.w, c.r, &req) {
		return
	}
	dto, err := c.s.Portal.InviteToFileProject(ctx, uid, id, req.Email, req.Role)
	if err != nil {
		c.fail(err)
		return
	}
	writeJSON(c.w, http.StatusAccepted, dto)
}

func (c *fileProjectCall) revokeInvite() {
	if err := c.s.Portal.RevokeFileProjectInvite(c.r.Context(), c.token.UserID, c.parts[0], c.parts[2]); err != nil {
		c.fail(err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// handlePortalFileProjectInviteAccept serves POST /api/portal/file-project-invites/accept
// ({"token"}): the caller joins the project the token was mailed for.
func (s *Server) handlePortalFileProjectInviteAccept(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodPost)
		return
	}
	if !s.requireFilesModule(w, r) {
		return
	}
	var req fileProjectAcceptRequest
	if !decodeChatGroupBody(w, r, &req) {
		return
	}
	dto, err := s.Portal.AcceptFileProjectInvite(r.Context(), token.UserID, req.Token)
	if err != nil {
		writeFileProjectsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}
