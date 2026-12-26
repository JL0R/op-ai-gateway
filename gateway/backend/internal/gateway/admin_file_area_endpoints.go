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

// adminFileAreaPatchRequest is the body of the area PATCH: the quota and/or the
// retention bands, merged into the stored settings. An absent field leaves its
// setting unchanged; a null retention band resets it to its default (a null
// quota is absent). A body that changes nothing is an invalid quota, not "0 =
// unlimited".
type adminFileAreaPatchRequest struct {
	QuotaBytes *int64 `json:"quota_bytes"`
	portal.FileAreaRetention
}

// retentionBand returns the patch of the retention band key in the raw body:
// absent leaves the band, null or a value sets it.
func retentionBand(keys map[string]json.RawMessage, key string, v *int64) portal.RetentionBandPatch {
	_, set := keys[key]
	return portal.RetentionBandPatch{Set: set, Seconds: v}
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

// handleAdminFileAreaItem backs /api/admin/files/areas/{id}: PATCH ({"quota_bytes",
// "retention_all_seconds", "retention_hourly_seconds", "retention_daily_seconds"}),
// and the workload volume routes below it (admin_file_area_volumes.go):
// GET {id}/snapshots, POST {id}/restore and POST {id}/break-lease.
// Everything is checked before anything is stored, and it is stored at once.
func (s *Server) handleAdminFileAreaItem(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, "admin")
	if !ok {
		return
	}
	id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, pathAdminFilesAreas+"/"), "/")
	if id == "" || strings.Contains(action, "/") {
		writeJSON(w, http.StatusNotFound, apierror.Response("files.not_found", "file area not found", ""))
		return
	}
	switch action {
	case "":
	case "snapshots":
		s.handleAdminVolumeSnapshots(w, r, token, id)
		return
	case "restore":
		s.handleAdminVolumeRestore(w, r, token, id)
		return
	case "break-lease":
		s.handleAdminVolumeBreakLease(w, r, token, id)
		return
	default:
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
	patch := portal.FileAreaPatch{
		QuotaBytes:    req.QuotaBytes,
		AllSeconds:    retentionBand(keys, "retention_all_seconds", req.AllSeconds),
		HourlySeconds: retentionBand(keys, "retention_hourly_seconds", req.HourlySeconds),
		DailySeconds:  retentionBand(keys, "retention_daily_seconds", req.DailySeconds),
	}
	if err := s.Portal.PatchFileArea(r.Context(), token, id, patch); err != nil {
		writeFilesError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
