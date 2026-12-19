// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/mcpgw/websearch"
	"op-ai-gateway/internal/portal"
	"strconv"
	"strings"
)

const (
	pathPortalMcpServers  = "/api/portal/mcp-servers"
	codeMcpModuleDisabled = "mcp.module_disabled"
	msgMcpModuleDisabled  = "the MCP module is switched off in the system settings"
	codeMcpRequestFailed  = "mcp.request_failed"
	msgMcpRequestFailed   = "MCP request failed"
	codeMcpLimitInvalid   = "mcp.limit_invalid"
)

// requireMcpModule answers 409 mcp.module_disabled and returns false while the MCP
// module is off (or its switch cannot be read: fail closed). Portal MCP routes call
// it right after the scope check.
func (s *Server) requireMcpModule(w http.ResponseWriter, r *http.Request) bool {
	// The 500 fallback is defensive: RequireMcpModule only returns the sentinel.
	if err := s.Portal.RequireMcpModule(r.Context()); err != nil {
		writeMappedError(w, err, nil, http.StatusInternalServerError, "mcp.module_check_failed", msgMcpRequestFailed)
		return false
	}
	return true
}

// writeMcpError never includes request values in the message; the portal
// sentinels and the settings errors come from sharedErrorMap.
func writeMcpError(w http.ResponseWriter, err error) {
	writeMappedError(w, err, []errRow{
		{err: portal.ErrResourceGroupNotFound, status: http.StatusNotFound, code: portal.CodeResourceGroupNotFound, msg: msgResourceGroupNotFound},
		{err: portal.ErrContainerNotFound, status: http.StatusNotFound, code: codeContainerNotFound, msg: msgContainerNotFound},
		{err: capture.ErrKeyRequired, status: http.StatusBadRequest, code: "mcp.secret_key_required", msg: "an encryption key is required to store a secret setting on a disk-backed store"},
		{err: errMcpTestUnavailable, status: http.StatusServiceUnavailable, code: "mcp.test_unavailable", msg: "the web search test is not available"},
		{err: portal.ErrMcpCredentialsConflict, status: http.StatusConflict, code: "mcp.credentials_conflict", msg: "the credentials were changed concurrently; retry"},
	}, http.StatusInternalServerError, codeMcpRequestFailed, msgMcpRequestFailed)
}

// handlePortalMcpModuleEnabled backs GET /api/portal/mcp/enabled: the module switch
// for the portal shell (any signed-in user). It answers while the module is off; a
// read error answers false (fail closed). It also tells whether the caller may open
// the MCP servers page (can_manage_mcp_servers).
func (s *Server) handlePortalMcpModuleEnabled(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	enabled, err := s.Portal.McpModuleEnabled(r.Context())
	if err != nil {
		enabled = false
	}
	// can_manage_mcp_servers is true when the server list answers the caller (admin,
	// or the workload right on a workload server); false while the module is off.
	canManage := false
	if enabled {
		if ok, cerr := s.Portal.CanManageMcpServers(r.Context(), token); cerr == nil {
			canManage = ok
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": enabled, "can_manage_mcp_servers": canManage})
}

// handlePortalMyMcpServers backs GET /api/portal/me/mcp-servers: the servers the
// caller is granted, as references (the token picker and the chat picker).
func (s *Server) handlePortalMyMcpServers(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireMcpModule(w, r) {
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	data, err := s.Portal.MyMcpServers(r.Context(), token)
	if err != nil {
		writeMcpError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

// handlePortalMcpServers backs GET and POST /api/portal/mcp-servers.
func (s *Server) handlePortalMcpServers(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireMcpModule(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := s.Portal.ListMcpServers(r.Context(), token)
		if err != nil {
			writeMcpError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, list)
	case http.MethodPost:
		var req portal.McpServerRequest
		if !decodeSecretBearingBody(w, r, &req) {
			return
		}
		dto, err := s.Portal.CreateMcpServer(r.Context(), token, req)
		if err != nil {
			writeMcpError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, dto)
	default:
		w.Header().Set("Allow", "GET, POST")
		writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
	}
}

// handlePortalMcpServerItem backs /api/portal/mcp-servers/{id} (GET, PATCH,
// DELETE), .../resource-groups (PUT), .../calls (GET) and .../test (POST). The module guard
// answers before any lookup.
func (s *Server) handlePortalMcpServerItem(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireMcpModule(w, r) {
		return
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, pathPortalMcpServers+"/"), "/"), "/")
	if len(parts) == 0 || len(parts) > 2 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	id := parts[0]
	if len(parts) == 1 {
		s.handlePortalMcpServer(w, r, token, id)
		return
	}
	switch parts[1] {
	case "resource-groups":
		s.handleMcpServerResourceGroups(w, r, token, id)
	case "calls":
		s.handleMcpServerCalls(w, r, token, id)
	case "test":
		s.handleMcpServerTest(w, r, token, id)
	default:
		http.NotFound(w, r)
	}
}

// handlePortalMcpServer backs GET, PATCH and DELETE /api/portal/mcp-servers/{id}.
func (s *Server) handlePortalMcpServer(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	switch r.Method {
	case http.MethodGet:
		dto, err := s.Portal.GetMcpServer(r.Context(), token, id)
		if err != nil {
			writeMcpError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case http.MethodPatch:
		var req portal.McpServerRequest
		if !decodeSecretBearingBody(w, r, &req) {
			return
		}
		dto, err := s.Portal.UpdateMcpServer(r.Context(), token, id, req)
		if err != nil {
			writeMcpError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case http.MethodDelete:
		if err := s.Portal.DeleteMcpServer(r.Context(), token, id); err != nil {
			writeMcpError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "GET, PATCH, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
	}
}

// handleMcpServerResourceGroups backs PUT /api/portal/mcp-servers/{id}/resource-groups:
// {resource_group_ids}. It answers the server as it stands afterwards.
func (s *Server) handleMcpServerResourceGroups(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	if !requireMethod(w, r, http.MethodPut) {
		return
	}
	var body struct {
		ResourceGroupIDs []string `json:"resource_group_ids"`
	}
	if !decodeSecretBearingBody(w, r, &body) {
		return
	}
	if err := s.Portal.SetMcpServerResourceGroups(r.Context(), token, id, body.ResourceGroupIDs); err != nil {
		writeMcpError(w, err)
		return
	}
	dto, err := s.Portal.GetMcpServer(r.Context(), token, id)
	if err != nil {
		writeMcpError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handleMcpServerCalls backs GET /api/portal/mcp-servers/{id}/calls?limit=: the
// newest calls of the server (default 50, at most 200).
func (s *Server) handleMcpServerCalls(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	limit := 0
	if q := r.URL.Query(); q.Has("limit") {
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n < 1 {
			writeJSON(w, http.StatusBadRequest, apierror.Response(codeMcpLimitInvalid, "limit must be a positive whole number", ""))
			return
		}
		limit = n
	}
	calls, err := s.Portal.McpServerCalls(r.Context(), token, id, limit)
	if err != nil {
		writeMcpError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": calls})
}

// handlePortalResourceGroupMcpServers backs PUT
// /api/portal/resource-groups/{id}/mcp-servers: replaces the set of MCP servers
// linked into the group (the group-side twin of PUT
// /api/portal/mcp-servers/{id}/resource-groups, keyed on "mcp_server_ids").
func (s *Server) handlePortalResourceGroupMcpServers(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	if !requireMethod(w, r, http.MethodPut) {
		return
	}
	var body struct {
		McpServerIDs []string `json:"mcp_server_ids"`
	}
	if !decodeSecretBearingBody(w, r, &body) {
		return
	}
	if err := s.Portal.SetResourceGroupMcpServers(r.Context(), token, id, body.McpServerIDs); err != nil {
		writePortalResourceGroupError(w, err, codeResourceGroupUpdateFailed)
		return
	}
	dto, err := s.Portal.GetResourceGroup(r.Context(), token, id)
	if err != nil {
		writePortalResourceGroupError(w, err, codeResourceGroupUpdateFailed)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handlePortalResourceGroupMcpServerCandidates backs GET
// /api/portal/resource-groups/{id}/mcp-server-candidates.
func (s *Server) handlePortalResourceGroupMcpServerCandidates(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	data, err := s.Portal.ResourceGroupMcpServerCandidates(r.Context(), token, id)
	if err != nil {
		writePortalResourceGroupError(w, err, "resource_group.mcp_server_candidates_failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

// handleMcpServerTest backs POST /api/portal/mcp-servers/{id}/test: one test
// search against the provider of a web search instance, with the stored settings
// or, when the body {"settings": {...}} carries the unsaved form values, those
// (secret keys as for PATCH). It answers 200 {"ok":true} or 200
// {"ok":false,"error_code":"provider_..."}: a failed test is information and
// does not block saving. The settings live in memory for the call; the answer
// never carries a provider body.
func (s *Server) handleMcpServerTest(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var body struct {
		Settings json.RawMessage `json:"settings"`
	}
	if r.ContentLength != 0 && !decodeSecretBearingBody(w, r, &body) {
		return
	}
	set, err := s.Portal.McpWebSearchSettingsForTest(r.Context(), token, id, body.Settings)
	if err != nil {
		writeMcpError(w, err)
		return
	}
	if s.mcpSearchTest == nil {
		writeMcpError(w, errMcpTestUnavailable)
		return
	}
	if err := s.mcpSearchTest(r.Context(), set); err != nil {
		slog.WarnContext(r.Context(), "mcp web search test failed", "server_id", id, "code", websearch.ErrorCode(err))
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error_code": websearch.ErrorCode(err)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

var errMcpTestUnavailable = errors.New("mcp web search test is not wired")
