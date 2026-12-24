// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"strings"
)

const pathPortalChatGroups = "/api/portal/chat-groups"

// chatGroupNameRequest is the body of the create and rename calls.
type chatGroupNameRequest struct {
	Name string `json:"name"`
	// ProjectID, on create only, makes the group a group of that file project
	// (the caller must write in it); empty is a personal group.
	ProjectID string `json:"project_id"`
}

// chatGroupChatsRequest is the body of the member-replace call.
type chatGroupChatsRequest struct {
	ChatIDs []string `json:"chat_ids"`
}

// decodeChatGroupBody reads a small JSON body into dst; it answers the 400 or 413
// itself and reports whether the caller may go on.
func decodeChatGroupBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	raw, ok := readRawJSON(w, r)
	if !ok {
		return false
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, err.Error(), ""))
		return false
	}
	return true
}

// handlePortalChatGroups serves the chat-group collection: GET lists the caller's
// groups with their chats (with ?project_id= a project's groups), POST creates one
// ({"name"}, plus "project_id" for a project group). Both need gateway:use and the
// files module.
func (s *Server) handlePortalChatGroups(w http.ResponseWriter, r *http.Request) {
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
		var groups []portal.ChatGroupDTO
		var err error
		if projectID := r.URL.Query().Get("project_id"); projectID != "" {
			groups, err = s.Portal.ListProjectChatGroups(r.Context(), token.UserID, projectID)
		} else {
			groups, err = s.Portal.ListChatGroups(r.Context(), token.UserID)
		}
		if err != nil {
			writeFilesError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": groups})
		return
	}
	var req chatGroupNameRequest
	if !decodeChatGroupBody(w, r, &req) {
		return
	}
	ownerKind, ownerID := portal.AreaOwnerUser, token.UserID
	if req.ProjectID != "" {
		ownerKind, ownerID = portal.AreaOwnerProject, req.ProjectID
	}
	dto, err := s.Portal.CreateChatGroup(r.Context(), token.UserID, ownerKind, ownerID, req.Name)
	if err != nil {
		writeFilesError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, dto)
}

// handlePortalChatGroupItem serves /api/portal/chat-groups/{id} (PATCH, DELETE) and
// /api/portal/chat-groups/{id}/chats (PUT). Any other path is a 404. A group of
// another user answers exactly like an unknown id (404 chat_groups.not_found).
func (s *Server) handlePortalChatGroupItem(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, pathPortalChatGroups+"/"), "/")
	switch {
	case len(parts) == 1 && parts[0] != "":
		s.handlePortalChatGroup(w, r, token, parts[0])
	case len(parts) == 2 && parts[0] != "" && parts[1] == "chats":
		s.handlePortalChatGroupChats(w, r, token, parts[0])
	default:
		writeJSON(w, http.StatusNotFound, apierror.Response("chat_groups.not_found", "chat group not found", ""))
	}
}

func (s *Server) handlePortalChatGroup(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	if r.Method != http.MethodPatch && r.Method != http.MethodDelete {
		writeMethodNotAllowed(w, http.MethodPatch+", "+http.MethodDelete)
		return
	}
	if !s.requireFilesModule(w, r) {
		return
	}
	if r.Method == http.MethodDelete {
		if err := s.Portal.DeleteChatGroup(r.Context(), token.UserID, id); err != nil {
			writeFilesError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var req chatGroupNameRequest
	if !decodeChatGroupBody(w, r, &req) {
		return
	}
	dto, err := s.Portal.RenameChatGroup(r.Context(), token.UserID, id, req.Name)
	if err != nil {
		writeFilesError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handlePortalChatGroupChats (PUT .../chats) replaces the group's chats with
// {"chat_ids": [...]}.
func (s *Server) handlePortalChatGroupChats(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	if r.Method != http.MethodPut {
		writeMethodNotAllowed(w, http.MethodPut)
		return
	}
	if !s.requireFilesModule(w, r) {
		return
	}
	var req chatGroupChatsRequest
	if !decodeChatGroupBody(w, r, &req) {
		return
	}
	if err := s.Portal.SetChatGroupChats(r.Context(), token.UserID, id, req.ChatIDs); err != nil {
		writeFilesError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
