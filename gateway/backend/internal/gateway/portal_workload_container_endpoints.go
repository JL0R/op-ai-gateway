// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"io"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"strconv"
	"strings"
	"time"
)

const (
	pathPortalWorkloadContainers = "/api/portal/workload-containers"
	codeWorkloadContainerFailed  = "container.request_failed"
)

// workloadContainerErrRows are the container validation and lookup rows; the
// module guard and portal.ErrServerNotFound live in sharedErrorMap.
var workloadContainerErrRows = []errRow{
	{err: portal.ErrContainerImageDigestRequired, status: http.StatusBadRequest, code: "container.image_digest_required", msg: "the image must be pinned by a sha256 digest (name@sha256:<64 hex digits>)"},
	{err: portal.ErrContainerImageReferenceInvalid, status: http.StatusBadRequest, code: "container.image_reference_invalid", msg: "a catalog image must be op-images.invalid/<name>@sha256:<64 hex digits>, without a tag"},
	{err: portal.ErrContainerSlugInvalid, status: http.StatusBadRequest, code: "container.slug_invalid", msg: "the slug must be 2 to 63 lowercase letters, digits or hyphens and start with a letter or digit"},
	{err: portal.ErrContainerSlugTaken, status: http.StatusBadRequest, code: "container.slug_taken", msg: "a container with this slug already exists"},
	{err: portal.ErrContainerPortRequiredForOnDemand, status: http.StatusBadRequest, code: "container.port_required_for_on_demand", msg: "an on-demand container needs a port"},
	{err: portal.ErrContainerMemoryRequired, status: http.StatusBadRequest, code: "container.memory_required", msg: "memory_mb must be at least 16"},
	{err: portal.ErrContainerModeInvalid, status: http.StatusBadRequest, code: "container.mode_invalid", msg: "mode must be on_demand, pinned or manual"},
	{err: portal.ErrContainerEnvInvalid, status: http.StatusBadRequest, code: "container.env_invalid", msg: "environment and secret names must match [A-Za-z_][A-Za-z0-9_]* and a secret name may not also be a plain environment key; names starting with OP_ are reserved on mcp definitions"},
	{err: portal.ErrContainerPortInvalid, status: http.StatusBadRequest, code: "container.port_invalid", msg: "the port must be between 1 and 65535"},
	{err: portal.ErrContainerCPUInvalid, status: http.StatusBadRequest, code: "container.cpu_invalid", msg: "cpu_millis must be at least 1"},
	{err: portal.ErrContainerIsolationInvalid, status: http.StatusBadRequest, code: "container.isolation_invalid", msg: "isolation must be empty, container or vm"},
	{err: portal.ErrContainerTimeoutInvalid, status: http.StatusBadRequest, code: "container.timeout_invalid", msg: "timeouts must not be negative and the startup timeout is at most 3600 seconds"},
	{err: portal.ErrContainerHealthPathInvalid, status: http.StatusBadRequest, code: "container.health_path_invalid", msg: "the health path must start with a slash"},
	{err: portal.ErrContainerRegistryAuthInvalid, status: http.StatusBadRequest, code: "container.registry_auth_invalid", msg: `registry_auth must be "" or a JSON object with a non-empty username and password`},
	{err: portal.ErrContainerActionInvalid, status: http.StatusBadRequest, code: "container.action_invalid", msg: "action must be start, stop or reset"},
	{err: portal.ErrContainerDocumentTooLarge, status: http.StatusBadRequest, code: "container.document_too_large", msg: "a value is too large (a secret at most 64 KiB, an environment value 32 KiB, all arguments together 32 KiB, the registry credential 16 KiB) or the server's workload document would exceed 768 KiB"},
	{err: portal.ErrContainerDaysInvalid, status: http.StatusBadRequest, code: "container.days_invalid", msg: "days must be a whole number between 1 and 90"},
	{err: portal.ErrWorkloadVolumeInvalid, status: http.StatusBadRequest, code: "workload.volume_invalid", msg: "a volume needs a name of 1 to 63 lowercase letters, digits, underscores or hyphens (unique in the container), an absolute clean mount path that is not / and not below /proc, /sys or /dev and does not nest in another volume's, a sync interval of 10 to 86400 seconds and a pre_snapshot command of at most 64 arguments (16 KiB together, no control characters but tab and newline); at most 16 volumes, none on an agent definition"},
	{err: portal.ErrWorkloadVolumesUnavailable, status: http.StatusConflict, code: "workload.volumes_unavailable", msg: "volumes need the files and storage modules, a server whose agent declares workload_volumes (a workload areas directory, not Windows) and a default storage server whose agent declares area_exclusive"},
	{err: portal.ErrContainerNotFound, status: http.StatusNotFound, code: codeContainerNotFound, msg: msgContainerNotFound},
	{err: portal.ErrResourceGroupNotFound, status: http.StatusNotFound, code: portal.CodeResourceGroupNotFound, msg: msgResourceGroupNotFound},
}

// writeWorkloadContainerError never includes request values in the message.
func writeWorkloadContainerError(w http.ResponseWriter, err error) {
	writeMappedError(w, err, workloadContainerErrRows, http.StatusInternalServerError, codeWorkloadContainerFailed, "container request failed")
}

// handlePortalWorkloadContainers backs GET and POST /api/portal/workload-containers.
func (s *Server) handlePortalWorkloadContainers(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireWorkloadModule(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := s.Portal.ListWorkloadContainers(r.Context(), token)
		if err != nil {
			writeWorkloadContainerError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, list)
	case http.MethodPost:
		var req portal.WorkloadContainerRequest
		if !decodeSecretBearingBody(w, r, &req) {
			return
		}
		dto, err := s.Portal.CreateWorkloadContainer(r.Context(), token, req)
		if err != nil {
			writeWorkloadContainerError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, dto)
	default:
		w.Header().Set("Allow", "GET, POST")
		writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
	}
}

// handlePortalWorkloadContainerItem backs /api/portal/workload-containers/{id}
// (GET, PUT, DELETE), .../secrets (PUT), .../resource-groups (PUT), .../logs
// and .../energy (GET) and .../start|stop|reset (POST). The module guard
// answers before any lookup.
func (s *Server) handlePortalWorkloadContainerItem(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireWorkloadModule(w, r) {
		return
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, pathPortalWorkloadContainers+"/"), "/"), "/")
	if len(parts) == 0 || len(parts) > 2 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	id := parts[0]
	if len(parts) == 1 {
		s.handlePortalWorkloadContainer(w, r, token, id)
		return
	}
	switch parts[1] {
	case "secrets":
		s.handleWorkloadContainerSecrets(w, r, token, id)
	case "resource-groups":
		s.handleWorkloadContainerResourceGroups(w, r, token, id)
	case "logs":
		s.handleWorkloadContainerLogs(w, r, token, id)
	case "energy":
		s.handleWorkloadContainerEnergy(w, r, token, id)
	case "start", "stop", "reset":
		s.handleWorkloadContainerAdminState(w, r, token, id, parts[1])
	default:
		http.NotFound(w, r)
	}
}

// handleWorkloadContainerSecrets backs PUT
// /api/portal/workload-containers/{id}/secrets: {set, clear}.
func (s *Server) handleWorkloadContainerSecrets(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	if !requireMethod(w, r, http.MethodPut) {
		return
	}
	var body struct {
		Set   map[string]string `json:"set"`
		Clear []string          `json:"clear"`
	}
	if !decodeSecretBearingBody(w, r, &body) {
		return
	}
	dto, err := s.Portal.SetWorkloadContainerSecrets(r.Context(), token, id, body.Set, body.Clear)
	if err != nil {
		writeWorkloadContainerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handleWorkloadContainerResourceGroups backs PUT
// /api/portal/workload-containers/{id}/resource-groups: {resource_group_ids}.
func (s *Server) handleWorkloadContainerResourceGroups(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	if !requireMethod(w, r, http.MethodPut) {
		return
	}
	var body struct {
		ResourceGroupIDs []string `json:"resource_group_ids"`
	}
	if !decodeSecretBearingBody(w, r, &body) {
		return
	}
	dto, err := s.Portal.SetWorkloadContainerResourceGroups(r.Context(), token, id, body.ResourceGroupIDs)
	if err != nil {
		writeWorkloadContainerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handleWorkloadContainerAdminState backs POST
// /api/portal/workload-containers/{id}/start|stop|reset.
func (s *Server) handleWorkloadContainerAdminState(w http.ResponseWriter, r *http.Request, token auth.Token, id, action string) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	dto, err := s.Portal.SetWorkloadContainerAdminState(r.Context(), token, id, action)
	if err != nil {
		writeWorkloadContainerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handleWorkloadContainerEnergy backs GET
// /api/portal/workload-containers/{id}/energy?days=N: the container's energy
// per UTC day over the last N days (1..90, default 30) and its rolling 24 h
// and 30 d sums (portal.WorkloadContainerEnergyDTO). A days value that is not
// a whole number in range is 400 container.days_invalid; the container right
// gates the read like every other container endpoint (404 without it).
func (s *Server) handleWorkloadContainerEnergy(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	days := portal.DefaultContainerEnergyDays
	if q := r.URL.Query(); q.Has("days") {
		n, err := strconv.Atoi(q.Get("days"))
		if err != nil {
			writeWorkloadContainerError(w, portal.ErrContainerDaysInvalid)
			return
		}
		days = n
	}
	dto, err := s.Portal.WorkloadContainerEnergy(r.Context(), token, id, days)
	if err != nil {
		writeWorkloadContainerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// workloadLogStatusEventDTO is the SSE `status` payload: streaming,
// unsupported or offline.
type workloadLogStatusEventDTO struct {
	State string `json:"state"`
}

// handleWorkloadContainerLogs streams GET
// /api/portal/workload-containers/{id}/logs over SSE: a `status` event, then a
// `log` event per agent flush (the retained scrollback first, then live
// output). The gate is the container right (404 without it, nothing leaked)
// and is checked before any stream byte; subscribing is what starts the
// agent's stream and the deferred unsubscribe is the stop command.
func (s *Server) handleWorkloadContainerLogs(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	c, err := s.Portal.AuthorizeWorkloadContainer(r.Context(), token, id)
	if err != nil {
		writeWorkloadContainerError(w, err)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, apierror.Response("usage.stream_unsupported", "streaming unsupported", ""))
		return
	}
	sub, unsub, ok := s.WorkloadLogs.subscribe(c.ServerID, c.ID)
	if !ok {
		writeJSON(w, http.StatusServiceUnavailable, apierror.Response("container.logs_too_many", "too many containers are being streamed for this server", ""))
		return
	}
	defer unsub()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})

	state := s.workloadLogState(c.ServerID)
	if !writePerfEvent(w, flusher, "status", workloadLogStatusEventDTO{State: state}) {
		return
	}
	statusTicker := time.NewTicker(runtimeLogStatusInterval)
	defer statusTicker.Stop()
	heartbeat := time.NewTicker(25 * time.Second)
	defer heartbeat.Stop()
	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sub.resync:
			// Too far behind to keep a gap-free history: end the stream so the
			// browser's reconnect re-snapshots.
			return
		case batch := <-sub.ch:
			if !writePerfEvent(w, flusher, "log", workloadBatchOf(sub.take(batch))) {
				return
			}
		case <-statusTicker.C:
			if next := s.workloadLogState(c.ServerID); next != state {
				state = next
				if !writePerfEvent(w, flusher, "status", workloadLogStatusEventDTO{State: state}) {
					return
				}
			}
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handlePortalWorkloadContainer(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	switch r.Method {
	case http.MethodGet:
		list, err := s.Portal.ListWorkloadContainers(r.Context(), token)
		if err != nil {
			writeWorkloadContainerError(w, err)
			return
		}
		for _, dto := range list {
			if dto.ID == id {
				writeJSON(w, http.StatusOK, dto)
				return
			}
		}
		writeWorkloadContainerError(w, portal.ErrContainerNotFound)
	case http.MethodPut:
		var req portal.WorkloadContainerRequest
		if !decodeSecretBearingBody(w, r, &req) {
			return
		}
		dto, err := s.Portal.UpdateWorkloadContainer(r.Context(), token, id, req)
		if err != nil {
			writeWorkloadContainerError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case http.MethodDelete:
		if err := s.Portal.DeleteWorkloadContainer(r.Context(), token, id); err != nil {
			writeWorkloadContainerError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "GET, PUT, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
	}
}
