// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"net/http"
	"op-ai-gateway/internal/apierror"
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
