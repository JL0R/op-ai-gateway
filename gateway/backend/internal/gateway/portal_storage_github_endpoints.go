// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
)

// handlePortalStorageGitHub backs the GitHub routes of one storage server;
// rest is the path after .../github. Every route is behind the manage gate
// (checked by the portal service).
func (s *Server) handlePortalStorageGitHub(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string, rest []string) {
	switch {
	case len(rest) == 1 && rest[0] == "sources":
		s.handleStorageGitHubSources(w, r, token, serverID)
	case len(rest) == 2 && rest[0] == "sources" && rest[1] != "":
		s.handleStorageGitHubSource(w, r, token, serverID, rest[1])
	case len(rest) == 1 && rest[0] == "listings":
		s.handleStorageGitHubListingCreate(w, r, token, serverID)
	case len(rest) == 2 && rest[0] == "listings" && rest[1] != "":
		s.handleStorageGitHubListingGet(w, r, token, serverID, rest[1])
	case len(rest) == 1 && rest[0] == "imports":
		s.handleStorageGitHubImportCreate(w, r, token, serverID)
	default:
		http.NotFound(w, r)
	}
}

// handleStorageGitHubSources serves GET and POST .../github/sources.
func (s *Server) handleStorageGitHubSources(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string) {
	switch r.Method {
	case http.MethodGet:
		list, err := s.Portal.GitHubSources(r.Context(), token, serverID)
		if err != nil {
			writePortalStorageError(w, err, codeStorageGitHubFailed)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": list})
	case http.MethodPost:
		var req portal.GitHubSourceRequest
		if !decodeStorageHFJSON(w, r, &req) {
			return
		}
		dto, err := s.Portal.CreateGitHubSource(r.Context(), token, serverID, req)
		if err != nil {
			writePortalStorageError(w, err, codeStorageGitHubFailed)
			return
		}
		writeJSON(w, http.StatusCreated, dto)
	default:
		writeMethodsNotAllowed(w, http.MethodGet+", "+http.MethodPost)
	}
}

// handleStorageGitHubSource serves PUT and DELETE .../github/sources/{sid}.
func (s *Server) handleStorageGitHubSource(w http.ResponseWriter, r *http.Request, token auth.Token, serverID, sourceID string) {
	switch r.Method {
	case http.MethodPut:
		var req portal.GitHubSourceRequest
		if !decodeStorageHFJSON(w, r, &req) {
			return
		}
		dto, err := s.Portal.UpdateGitHubSource(r.Context(), token, serverID, sourceID, req)
		if err != nil {
			writePortalStorageError(w, err, codeStorageGitHubFailed)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case http.MethodDelete:
		if err := s.Portal.DeleteGitHubSource(r.Context(), token, serverID, sourceID); err != nil {
			writePortalStorageError(w, err, codeStorageGitHubFailed)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeMethodsNotAllowed(w, http.MethodPut+", "+http.MethodDelete)
	}
}

// handleStorageGitHubListingCreate serves POST .../github/listings.
func (s *Server) handleStorageGitHubListingCreate(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req portal.GitHubListingRequest
	if !decodeStorageHFJSON(w, r, &req) {
		return
	}
	dto, err := s.Portal.RequestGitHubListing(r.Context(), token, serverID, req)
	if err != nil {
		writePortalStorageError(w, err, codeStorageGitHubFailed)
		return
	}
	writeJSON(w, http.StatusCreated, dto)
}

// handleStorageGitHubListingGet serves GET .../github/listings/{rid}.
func (s *Server) handleStorageGitHubListingGet(w http.ResponseWriter, r *http.Request, token auth.Token, serverID, rid string) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	dto, err := s.Portal.GitHubListing(r.Context(), token, serverID, rid)
	if err != nil {
		writePortalStorageError(w, err, codeStorageGitHubFailed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, dto)
}

// handleStorageGitHubImportCreate serves POST .../github/imports: one job per
// chosen asset.
func (s *Server) handleStorageGitHubImportCreate(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req portal.GitHubImportRequest
	if !decodeStorageHFJSON(w, r, &req) {
		return
	}
	jobs, err := s.Portal.CreateGitHubImport(r.Context(), token, serverID, req)
	if err != nil {
		writePortalStorageError(w, err, codeStorageGitHubFailed)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"data": jobs})
}

// writeMethodsNotAllowed answers 405 with the allowed methods.
func writeMethodsNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
}
