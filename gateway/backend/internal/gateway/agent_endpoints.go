// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"slices"
	"strings"
)

const (
	pathPortalAgents    = "/api/portal/agents"
	codeAgentFailed     = "agents.request_failed"
	codeAgentNotFound   = "agents.not_found"
	msgAgentNotFound    = "agent template not found"
	msgAgentOwnRefused  = "personal agent templates need the own-agents right and a server that allows them"
	msgAgentSlugInvalid = "the slug must be 2 to 63 lowercase letters, digits or hyphens"
)

// agentTemplateErrRows are the agent template rows; the container validation
// rows (the template creates a container definition) and the module guard come
// along from workloadContainerErrRows and sharedErrorMap.
var agentTemplateErrRows = slices.Concat([]errRow{
	{err: portal.ErrAgentNotFound, status: http.StatusNotFound, code: codeAgentNotFound, msg: msgAgentNotFound},
	{err: portal.ErrAgentOwnNotAllowed, status: http.StatusForbidden, code: "agents.own_not_allowed", msg: msgAgentOwnRefused},
	{err: portal.ErrAgentPersonalNotLinkable, status: http.StatusBadRequest, code: "agents.personal_not_linkable", msg: "a personal agent template is visible to its creator only and cannot be provisioned into resource groups"},
	{err: portal.ErrAgentSlugInvalid, status: http.StatusBadRequest, code: "agents.slug_invalid", msg: msgAgentSlugInvalid},
	{err: portal.ErrAgentSlugTaken, status: http.StatusConflict, code: "agents.slug_taken", msg: "an agent template with this slug already exists"},
	{err: portal.ErrAgentRepoURLInvalid, status: http.StatusBadRequest, code: "agents.repo_url_invalid", msg: "the repository URL must be https without a port, credentials, query or fragment"},
	{err: portal.ErrAgentRepoHostsInvalid, status: http.StatusBadRequest, code: "agents.repo_hosts_invalid", msg: "repo_hosts must be at most 50 exact host names without scheme, port or path"},
	{err: portal.ErrAgentMaxSessionsInvalid, status: http.StatusBadRequest, code: "agents.max_sessions_invalid", msg: "max_sessions must be between 1 and 200"},
	{err: portal.ErrAgentTimeoutInvalid, status: http.StatusBadRequest, code: "agents.timeout_invalid", msg: "a timeout is out of range (approval_wait_seconds 60 to 3500)"},
	{err: portal.ErrAgentApprovalInvalid, status: http.StatusBadRequest, code: "agents.approval_invalid", msg: "approval must be agent or auto_reject"},
	{err: portal.ErrAgentSyncInvalid, status: http.StatusBadRequest, code: "agents.sync_invalid", msg: "sync_mode must be auto, live, interval or start_end, sync_interval_seconds 5..86400, workspace_uid/gid non-negative and state_dir an absolute path"},
	{err: portal.ErrAgentFieldInvalid, status: http.StatusBadRequest, code: "agents.field_invalid", msg: "a name, description, ref, mode or model is too long or has control characters, or the ref begins with \"-\""},
}, workloadContainerErrRows)

// writeAgentError never includes request values in the message.
func writeAgentError(w http.ResponseWriter, err error) {
	writeMappedError(w, err, agentTemplateErrRows, http.StatusInternalServerError, codeAgentFailed, "agent request failed")
}

// handlePortalAgents backs GET and POST /api/portal/agents. GET lists the
// templates the caller manages; GET ?usable=1 lists those it may start (the
// chat picker).
func (s *Server) handlePortalAgents(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireAgentsModule(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		var (
			list []portal.AgentTemplateDTO
			err  error
		)
		if r.URL.Query().Get("usable") == "1" {
			list, err = s.Portal.UsableAgentTemplates(r.Context(), token)
		} else {
			list, err = s.Portal.AgentTemplatesForManager(r.Context(), token)
		}
		if err != nil {
			writeAgentError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, list)
	case http.MethodPost:
		var in portal.AgentTemplateInput
		if !decodeSecretBearingBody(w, r, &in) {
			return
		}
		dto, err := s.Portal.CreateAgentTemplate(r.Context(), token, in)
		if err != nil {
			writeAgentError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, dto)
	default:
		w.Header().Set("Allow", "GET, POST")
		writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
	}
}

// handlePortalAgentItem backs /api/portal/agents/{id} (GET, PATCH, DELETE) and
// /api/portal/agents/{id}/resource-groups (PUT). The module guard answers
// before any lookup.
func (s *Server) handlePortalAgentItem(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireAgentsModule(w, r) {
		return
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, pathPortalAgents+"/"), "/"), "/")
	if len(parts) == 0 || len(parts) > 2 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	id := parts[0]
	switch {
	case len(parts) == 1:
		s.handlePortalAgent(w, r, token, id)
	case parts[1] == "resource-groups":
		s.handleAgentResourceGroups(w, r, token, id)
	case parts[1] == "tasks": // by slug
		s.handleAgentTask(w, r, token, id)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handlePortalAgent(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	switch r.Method {
	case http.MethodGet:
		dto, err := s.Portal.GetAgentTemplate(r.Context(), token, id)
		if err != nil {
			writeAgentError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case http.MethodPatch:
		// A partial body over the stored values: only the keys sent change.
		cur, err := s.Portal.GetAgentTemplate(r.Context(), token, id)
		if err != nil {
			writeAgentError(w, err)
			return
		}
		in := cur.Input()
		if !decodeSecretBearingBody(w, r, &in) {
			return
		}
		dto, err := s.Portal.UpdateAgentTemplate(r.Context(), token, id, in)
		if err != nil {
			writeAgentError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case http.MethodDelete:
		if err := s.Portal.DeleteAgentTemplate(r.Context(), token, id); err != nil {
			writeAgentError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "GET, PATCH, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
	}
}

// handleAgentResourceGroups backs PUT /api/portal/agents/{id}/resource-groups:
// {resource_group_ids}.
func (s *Server) handleAgentResourceGroups(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	if !requireMethod(w, r, http.MethodPut) {
		return
	}
	var body struct {
		ResourceGroupIDs []string `json:"resource_group_ids"`
	}
	if !decodeSecretBearingBody(w, r, &body) {
		return
	}
	dto, err := s.Portal.SetAgentTemplateResourceGroups(r.Context(), token, id, body.ResourceGroupIDs)
	if err != nil {
		writeAgentError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handlePortalMyVaultEntries backs GET /api/portal/me/vault-entries: the vault
// entries the caller may select for a token's agent sessions, as references
// (never a value). The module guard answers first.
func (s *Server) handlePortalMyVaultEntries(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireAgentsModule(w, r) {
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	data, err := s.Portal.MyVaultEntries(r.Context(), token)
	if err != nil {
		writeAgentError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

// handlePortalMyAgentServers backs GET /api/portal/me/agent-servers: the
// workload servers a personal agent template can be created on (id and name).
// The module guard answers first; a caller without the own-agents right gets an
// empty list.
func (s *Server) handlePortalMyAgentServers(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireAgentsModule(w, r) {
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	data, err := s.Portal.MyAgentServers(r.Context(), token)
	if err != nil {
		writeAgentError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}
