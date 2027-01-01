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

const (
	pathPortalWorkloadImages = "/api/portal/workload-images"
	codeWorkloadImagesFailed = "workload_image.request_failed"
)

// workloadImageErrRows are the catalog's lookup rows; the module guards live
// in sharedErrorMap.
var workloadImageErrRows = []errRow{
	{err: portal.ErrWorkloadImageNotFound, status: http.StatusNotFound, code: "workload_image.not_found", msg: "workload image not found"},
	{err: portal.ErrWorkloadImageRolloutInvalid, status: http.StatusBadRequest, code: "workload_image.rollout_invalid", msgFn: func(err error) string {
		return strings.TrimPrefix(err.Error(), portal.ErrWorkloadImageRolloutInvalid.Error()+": ")
	}},
}

// maxWorkloadImageRolloutBodyBytes bounds a rollout request (32 server ids).
const maxWorkloadImageRolloutBodyBytes = 16 << 10

// writeWorkloadImageError never includes request values in the message.
func writeWorkloadImageError(w http.ResponseWriter, err error) {
	writeMappedError(w, err, workloadImageErrRows, http.StatusInternalServerError, codeWorkloadImagesFailed, "workload image request failed")
}

// requireWorkloadImageAccess is the catalog's gate: gateway:use, then the
// workload module, then the storage module, then the method.
func (s *Server) requireWorkloadImageAccess(w http.ResponseWriter, r *http.Request, method string) (token auth.Token, ok bool) {
	token, ok = s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireWorkloadModule(w, r) || !s.requireStorageModule(w, r) {
		return token, false
	}
	return token, requireMethod(w, r, method)
}

// handlePortalWorkloadImages backs GET /api/portal/workload-images: the
// images of the storage servers the caller may read, as {data: [...]}.
func (s *Server) handlePortalWorkloadImages(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWorkloadImageAccess(w, r, http.MethodGet)
	if !ok {
		return
	}
	list, err := s.Portal.WorkloadImages(r.Context(), token)
	if err != nil {
		writeWorkloadImageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": list})
}

// handlePortalWorkloadImageItem backs GET /api/portal/workload-images/{name}
// (one image with its versions and their matrix) and POST
// /api/portal/workload-images/{name}/versions/{version}/rollouts.
func (s *Server) handlePortalWorkloadImageItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, pathPortalWorkloadImages+"/")
	if parts := strings.Split(rest, "/"); len(parts) == 4 && parts[0] != "" && parts[1] == "versions" && parts[2] != "" && parts[3] == "rollouts" {
		s.handlePortalWorkloadImageRollout(w, r, parts[0], parts[2])
		return
	}
	token, ok := s.requireWorkloadImageAccess(w, r, http.MethodGet)
	if !ok {
		return
	}
	name := rest
	if name == "" || strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	dto, err := s.Portal.WorkloadImage(r.Context(), token, name)
	if err != nil {
		writeWorkloadImageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handlePortalWorkloadImageRollout backs POST
// /api/portal/workload-images/{name}/versions/{version}/rollouts with
// {server_ids}: the per-server preview with predicted refusals, or with
// ?confirm=1 the queued copies, as {data: [...]}.
func (s *Server) handlePortalWorkloadImageRollout(w http.ResponseWriter, r *http.Request, name, version string) {
	token, ok := s.requireWorkloadImageAccess(w, r, http.MethodPost)
	if !ok {
		return
	}
	raw, ok := readRawJSONLimit(w, r, maxWorkloadImageRolloutBodyBytes)
	if !ok {
		return
	}
	var req portal.ImageRolloutRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, "the rollout request is not a valid JSON object", ""))
		return
	}
	confirm := r.URL.Query().Get("confirm") == "1"
	rows, err := s.Portal.WorkloadImageRollout(r.Context(), token, name, version, req, confirm)
	if err != nil {
		writeWorkloadImageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": rows})
}
