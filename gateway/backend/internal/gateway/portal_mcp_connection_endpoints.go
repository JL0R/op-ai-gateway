// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"net/http"
	"strings"
)

const pathPortalMyMcpConnections = "/api/portal/me/mcp-connections"

// handlePortalMyMcpConnections backs GET /api/portal/me/mcp-connections: the
// per_user MCP servers granted to the caller with their credential fields and
// which of them hold a value (never the value).
func (s *Server) handlePortalMyMcpConnections(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireMcpModule(w, r) {
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	data, err := s.Portal.MyMcpConnections(r.Context(), token)
	if err != nil {
		writeMcpError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

// handlePortalMyMcpConnection backs PUT /api/portal/me/mcp-connections/{server_id}
// with {"values": {name: string|null}}: null keeps a value, "" clears it, any
// other string is sealed. The body is secret-bearing, so its decode error is not
// echoed. The answer carries the set flags only.
func (s *Server) handlePortalMyMcpConnection(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireMcpModule(w, r) {
		return
	}
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, pathPortalMyMcpConnections+"/"), "/")
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	if !requireMethod(w, r, http.MethodPut) {
		return
	}
	var body struct {
		Values map[string]*string `json:"values"`
	}
	if !decodeSecretBearingBody(w, r, &body) {
		return
	}
	dto, err := s.Portal.SetMyMcpCredentials(r.Context(), token, id, body.Values)
	if err != nil {
		writeMcpError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}
