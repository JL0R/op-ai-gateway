// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/portal"
	"slices"
	"strings"
)

const pathAdminFilesAreas = "/api/admin/files/areas"

// adminFileAreaPatchRequest is the body of the area PATCH: the quota and/or the
// retention. The three retention fields are set together: once any of them is
// in the body, an absent or null one is that band's default. A body with neither
// a quota nor a retention field is an invalid quota, not "0 = unlimited".
type adminFileAreaPatchRequest struct {
	QuotaBytes *int64 `json:"quota_bytes"`
	portal.FileAreaRetention
}

// retentionKeys are the JSON names of the retention fields.
var retentionKeys = []string{"retention_all_seconds", "retention_hourly_seconds", "retention_daily_seconds"}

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

// handleAdminFileAreaItem backs PATCH /api/admin/files/areas/{id} ({"quota_bytes",
// "retention_all_seconds", "retention_hourly_seconds", "retention_daily_seconds"}).
// Both parts are checked before either is stored.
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
	var req adminFileAreaPatchRequest
	var keys map[string]json.RawMessage
	raw, ok := readRawJSON(w, r)
	if !ok {
		return
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, err.Error(), ""))
		return
	}
	_ = json.Unmarshal(raw, &keys) // raw is a JSON object: it decoded into req
	hasRetention := slices.ContainsFunc(retentionKeys, func(k string) bool { _, ok := keys[k]; return ok })
	if (req.QuotaBytes == nil && !hasRetention) || (req.QuotaBytes != nil && *req.QuotaBytes < 0) {
		writeFilesError(w, portal.ErrFilesQuotaInvalid)
		return
	}
	if hasRetention {
		if err := s.Portal.SetFileAreaRetention(r.Context(), token, id, req.FileAreaRetention); err != nil {
			writeFilesError(w, err)
			return
		}
	}
	if req.QuotaBytes != nil {
		if err := s.Portal.SetFileAreaQuota(r.Context(), token, id, *req.QuotaBytes); err != nil {
			writeFilesError(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
