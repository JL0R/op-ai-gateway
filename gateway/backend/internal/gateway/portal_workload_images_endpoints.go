// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"net/http"
	"net/url"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"strings"
	"time"
)

const (
	pathPortalWorkloadImages = "/api/portal/workload-images"
	// pathPortalWorkloadImageChoices is the picker's own route, beside the
	// catalog: under it, "choices" would shadow an image of that name.
	pathPortalWorkloadImageChoices = "/api/portal/workload-image-choices"
	// pathPortalWorkloadImageImports is the reference image import's own
	// route, beside the catalog for the same reason: GET is its state, POST
	// imports now.
	pathPortalWorkloadImageImports = "/api/portal/workload-image-imports"
	// pathPortalWorkloadImageProblems is the problems list's own route,
	// beside the catalog for the same reason: GET is the list, POST
	// …/{key}/retry and …/{key}/dismiss its actions.
	pathPortalWorkloadImageProblems = "/api/portal/workload-image-problems"
	codeWorkloadImagesFailed        = "workload_image.request_failed"
)

// workloadImageErrRows are the catalog's lookup rows; the module guards live
// in sharedErrorMap.
var workloadImageErrRows = []errRow{
	{err: portal.ErrWorkloadImageNotFound, status: http.StatusNotFound, code: "workload_image.not_found", msg: "workload image not found"},
	{err: portal.ErrWorkloadImageRolloutInvalid, status: http.StatusBadRequest, code: "workload_image.rollout_invalid", msgFn: func(err error) string {
		return strings.TrimPrefix(err.Error(), portal.ErrWorkloadImageRolloutInvalid.Error()+": ")
	}},
	{err: portal.ErrWorkloadImageSwitchInvalid, status: http.StatusBadRequest, code: "workload_image.switch_invalid", msgFn: func(err error) string {
		return strings.TrimPrefix(err.Error(), portal.ErrWorkloadImageSwitchInvalid.Error()+": ")
	}},
	{err: portal.ErrWorkloadImageSwitchNotFound, status: http.StatusNotFound, code: "workload_image.switch_not_found", msg: "workload image switch not found"},
	{err: portal.ErrWorkloadImageSwitchNotWaiting, status: http.StatusConflict, code: "workload_image.switch_not_waiting", msg: "the switch is not waiting for its definition to be idle"},
	{err: portal.ErrWorkloadImageSwitchNotReady, status: http.StatusConflict, code: portal.ImageReasonNotReadyOnServer, msg: "the switch's image is not ready on the definition's server yet"},
	{err: portal.ErrWorkloadImageRollbackNotLatest, status: http.StatusConflict, code: "workload_image.rollback_not_latest", msg: "only a definition's latest applied switch that is still in effect can be rolled back"},
	{err: portal.ErrContainerNotFound, status: http.StatusNotFound, code: codeContainerNotFound, msg: msgContainerNotFound},
	{err: portal.ErrReferenceManifestMissing, status: http.StatusConflict, code: "workload_image.no_reference_build", msg: "the gateway has not read a reference image build yet"},
	{err: portal.ErrReferenceNoStorageServer, status: http.StatusConflict, code: portal.ImageReasonNoStorageServer, msg: "no storage server takes the reference images; mark one as the image storage server"},
	{err: portal.ErrReferenceStorageImagesUnsupported, status: http.StatusConflict, code: portal.ImageReasonStorageImagesUnsupported, msg: "the image storage server's ServerAgent cannot store images; upgrade it"},
	{err: portal.ErrStorageManageForbidden, status: http.StatusForbidden, code: "storage.manage_forbidden", msg: "importing needs the manage right on an image storage server"},
	{err: portal.ErrWorkloadImageProblemNotFound, status: http.StatusNotFound, code: "workload_image.problem_not_found", msg: "workload image problem not found"},
	{err: portal.ErrWorkloadImageProblemNoAction, status: http.StatusConflict, code: "workload_image.problem_action_unavailable", msg: "the problem does not offer this action"},
	{err: portal.ErrWorkloadImageProblemRetryRefused, status: http.StatusConflict, code: "workload_image.retry_refused", msgFn: func(err error) string {
		return strings.TrimPrefix(err.Error(), portal.ErrWorkloadImageProblemRetryRefused.Error()+": ")
	}},
}

// maxWorkloadImageRolloutBodyBytes bounds a rollout request (32 server ids).
const maxWorkloadImageRolloutBodyBytes = 16 << 10

// maxWorkloadImageSwitchBodyBytes bounds a switch request (64 definition
// ids, an image name and a version).
const maxWorkloadImageSwitchBodyBytes = 16 << 10

// workloadImageSwitchesSegment is the path segment of the switch routes
// under pathPortalWorkloadImages. Only a POST to it is the switch route; a
// GET is the image detail, so an image named "switches" stays readable.
const workloadImageSwitchesSegment = "switches"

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
// (one image with its versions and their matrix), POST
// /api/portal/workload-images/{name}/versions/{version}/rollouts, the
// switch routes: POST …/switches and POST …/switches/{id}/rollback|force.
func (s *Server) handlePortalWorkloadImageItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, pathPortalWorkloadImages+"/")
	parts := strings.Split(rest, "/")
	switch {
	case len(parts) == 4 && parts[0] != "" && parts[1] == "versions" && parts[2] != "" && parts[3] == "rollouts":
		s.handlePortalWorkloadImageRollout(w, r, parts[0], parts[2])
		return
	case rest == workloadImageSwitchesSegment && r.Method == http.MethodPost:
		s.handlePortalWorkloadImageSwitches(w, r)
		return
	case len(parts) == 3 && parts[0] == workloadImageSwitchesSegment && parts[1] != "" && (parts[2] == "rollback" || parts[2] == "force"):
		s.handlePortalWorkloadImageSwitchAction(w, r, parts[1], parts[2])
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

// handlePortalWorkloadImageChoices backs GET
// /api/portal/workload-image-choices: the images and ready versions the
// definition editors' picker offers, as {data: [...]}. It needs gateway:use
// and the workload module, no storage right.
func (s *Server) handlePortalWorkloadImageChoices(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireWorkloadModule(w, r) || !requireMethod(w, r, http.MethodGet) {
		return
	}
	list, err := s.Portal.WorkloadImageChoices(r.Context(), token)
	if err != nil {
		writeWorkloadImageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": list})
}

// handlePortalWorkloadImageSwitches backs POST
// /api/portal/workload-images/switches with {definition_ids, name,
// to_version}: the per-definition preview, or with ?confirm=1 the recorded
// switches, as {data: [...]}.
func (s *Server) handlePortalWorkloadImageSwitches(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWorkloadImageAccess(w, r, http.MethodPost)
	if !ok {
		return
	}
	raw, ok := readRawJSONLimit(w, r, maxWorkloadImageSwitchBodyBytes)
	if !ok {
		return
	}
	var req portal.ImageSwitchRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, "the switch request is not a valid JSON object", ""))
		return
	}
	var (
		data any
		err  error
	)
	if r.URL.Query().Get("confirm") == "1" {
		data, err = s.Portal.ApplyWorkloadImageSwitch(r.Context(), token, req)
	} else {
		data, err = s.Portal.PreviewWorkloadImageSwitch(r.Context(), token, req)
	}
	if err != nil {
		writeWorkloadImageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

// handlePortalWorkloadImageSwitchAction backs POST
// /api/portal/workload-images/switches/{id}/rollback (back to the image the
// switch left) and …/force (apply a switch waiting for idle now); the answer
// is the switch the action recorded or applied.
func (s *Server) handlePortalWorkloadImageSwitchAction(w http.ResponseWriter, r *http.Request, id, action string) {
	token, ok := s.requireWorkloadImageAccess(w, r, http.MethodPost)
	if !ok {
		return
	}
	var (
		dto portal.WorkloadImageSwitchDTO
		err error
	)
	if action == "rollback" {
		dto, err = s.Portal.RollbackWorkloadImageSwitch(r.Context(), token, id)
	} else {
		dto, err = s.Portal.ForceWorkloadImageSwitch(r.Context(), token, id)
	}
	if err != nil {
		writeWorkloadImageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handlePortalWorkloadImageImports backs GET
// /api/portal/workload-image-imports (the state of the reference image
// import) and POST (import the build now onto the image storage servers the
// caller manages: the uploads are planned at once and streamed in the
// background under the rollout loop's context, 202).
func (s *Server) handlePortalWorkloadImageImports(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireWorkloadModule(w, r) || !s.requireStorageModule(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		dto, err := s.Portal.WorkloadImageImports(r.Context(), token)
		if err != nil {
			writeWorkloadImageError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case http.MethodPost:
		if err := s.Portal.RequestReferenceImageImport(r.Context(), token); err != nil {
			writeWorkloadImageError(w, err)
			return
		}
		s.startManualReferenceImageImport(time.Now().UTC())
		w.WriteHeader(http.StatusAccepted)
	default:
		writeMethodNotAllowed(w, "GET, POST")
	}
}

// handlePortalWorkloadImageProblems backs GET
// /api/portal/workload-image-problems: the open problems of the workload
// images the caller sees, as {data: [...]}.
func (s *Server) handlePortalWorkloadImageProblems(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWorkloadImageAccess(w, r, http.MethodGet)
	if !ok {
		return
	}
	list, err := s.Portal.WorkloadImageProblems(r.Context(), token)
	if err != nil {
		writeWorkloadImageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": list})
}

// handlePortalWorkloadImageProblemAction backs POST
// /api/portal/workload-image-problems/{key}/retry and …/{key}/dismiss (204).
// The key holds "|" and arrives path-escaped; it is unescaped from the raw
// path. A retry of an import failure streams the uploads it planned, like
// "import now".
func (s *Server) handlePortalWorkloadImageProblemAction(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWorkloadImageAccess(w, r, http.MethodPost)
	if !ok {
		return
	}
	rest := strings.TrimPrefix(r.URL.EscapedPath(), pathPortalWorkloadImageProblems+"/")
	escaped, action, found := strings.Cut(rest, "/")
	key, err := url.PathUnescape(escaped)
	if !found || err != nil || key == "" || (action != "retry" && action != "dismiss") {
		http.NotFound(w, r)
		return
	}
	if action == "dismiss" {
		err = s.Portal.DismissWorkloadImageProblem(r.Context(), token, key)
	} else {
		err = s.Portal.RetryWorkloadImageProblem(r.Context(), token, key)
	}
	if err != nil {
		writeWorkloadImageError(w, err)
		return
	}
	if action == "retry" && strings.HasPrefix(key, portal.ProblemKindImportFailed+"|") {
		s.startManualReferenceImageImport(time.Now().UTC())
	}
	w.WriteHeader(http.StatusNoContent)
}
