// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/portal"
	"strings"
)

const pathAdminFilesAreas = "/api/admin/files/areas"

// adminFileAreaQuotaRequest is the body of the quota PATCH. A missing field is an
// invalid quota, not "0 = unlimited".
type adminFileAreaQuotaRequest struct {
	QuotaBytes *int64 `json:"quota_bytes"`
}

// handleAdminFileAreas backs GET /api/admin/files/areas: every area, soft-deleted
// ones included, with owners, servers and sizes only. It needs the admin scope and is
// deliberately not gated on the files module, so an admin can still see (and clean up)
// areas while files are switched off.
func (s *Server) handleAdminFileAreas(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, "admin")
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w, http.MethodGet)
		return
	}
	data, err := s.Portal.ListFileAreasAdmin(r.Context(), token)
	if err != nil {
		writeFilesError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

// handleAdminFileAreaItem backs PATCH /api/admin/files/areas/{id} ({"quota_bytes"}).
func (s *Server) handleAdminFileAreaItem(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, "admin")
	if !ok {
		return
	}
	id := strings.TrimPrefix(r.URL.Path, pathAdminFilesAreas+"/")
	if id == "" || strings.Contains(id, "/") {
		writeJSON(w, http.StatusNotFound, apierror.Response("files.not_found", "file area not found", ""))
		return
	}
	if r.Method != http.MethodPatch {
		writeMethodNotAllowed(w, http.MethodPatch)
		return
	}
	var req adminFileAreaQuotaRequest
	raw, ok := readRawJSON(w, r)
	if !ok {
		return
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, err.Error(), ""))
		return
	}
	if req.QuotaBytes == nil {
		writeFilesError(w, portal.ErrFilesQuotaInvalid)
		return
	}
	if err := s.Portal.SetFileAreaQuota(r.Context(), token, id, *req.QuotaBytes); err != nil {
		writeFilesError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
