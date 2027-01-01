// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"net/http"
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
}

// writeWorkloadImageError never includes request values in the message.
func writeWorkloadImageError(w http.ResponseWriter, err error) {
	writeMappedError(w, err, workloadImageErrRows, http.StatusInternalServerError, codeWorkloadImagesFailed, "workload image request failed")
}

// requireWorkloadImageAccess is the catalog's gate: gateway:use, then the
// workload module, then the storage module.
func (s *Server) requireWorkloadImageAccess(w http.ResponseWriter, r *http.Request) (token auth.Token, ok bool) {
	token, ok = s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireWorkloadModule(w, r) || !s.requireStorageModule(w, r) {
		return token, false
	}
	return token, requireMethod(w, r, http.MethodGet)
}

// handlePortalWorkloadImages backs GET /api/portal/workload-images: the
// images of the storage servers the caller may read, as {data: [...]}.
func (s *Server) handlePortalWorkloadImages(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWorkloadImageAccess(w, r)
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

// handlePortalWorkloadImageItem backs GET /api/portal/workload-images/{name}:
// one image with its versions.
func (s *Server) handlePortalWorkloadImageItem(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWorkloadImageAccess(w, r)
	if !ok {
		return
	}
	name := strings.TrimPrefix(r.URL.Path, pathPortalWorkloadImages+"/")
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
