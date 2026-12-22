// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"strconv"
	"strings"
)

const (
	pathPortalMyVault   = "/api/portal/me/vault"
	pathPortalVault     = "/api/portal/vault"
	pathVaultEntries    = "/vault/v1/entries/"
	codeVaultFailed     = "vault.request_failed"
	codeVaultNotFound   = "vault.not_found"
	msgVaultNotFound    = "vault entry not found"
	scopeSystemVault    = "system"
	allowVaultCollect   = "GET, POST"
	allowVaultItem      = "GET, PATCH, DELETE"
	maxVaultPathSegment = 2
)

// vaultErrRows are the vault rows. Messages never quote a request value. The
// module guard, ErrAgentNotFound's cousins and ErrPrincipalForbidden come from
// sharedErrorMap; the template and resource group rows are listed here.
var vaultErrRows = []errRow{
	{err: portal.ErrVaultNotFound, status: http.StatusNotFound, code: codeVaultNotFound, msg: msgVaultNotFound},
	{err: portal.ErrVaultKeyRequired, status: http.StatusConflict, code: "vault.key_required", msg: "the gateway has no encryption key configured, so vault entries cannot be stored"},
	{err: portal.ErrVaultNameInvalid, status: http.StatusBadRequest, code: "vault.name_invalid", msg: "the name must be 1 to 64 lowercase letters, digits, hyphens or underscores, starting with a letter"},
	{err: portal.ErrVaultNameTaken, status: http.StatusConflict, code: "vault.name_taken", msg: "a vault entry with this name already exists"},
	{err: portal.ErrVaultKindInvalid, status: http.StatusBadRequest, code: "vault.kind_invalid", msg: "kind must be git, http or secret"},
	{err: portal.ErrVaultHostInvalid, status: http.StatusBadRequest, code: "vault.host_invalid", msg: "a git entry needs an exact host name and an optional owner/ or owner/repo path prefix"},
	{err: portal.ErrVaultBaseURLInvalid, status: http.StatusBadRequest, code: "vault.base_url_invalid", msg: "the base URL must be https without credentials, query or fragment"},
	{err: portal.ErrVaultFieldInvalid, status: http.StatusBadRequest, code: "vault.field_invalid", msg: "a username, header name or header prefix is not allowed"},
	{err: portal.ErrVaultReleaseEnvInvalid, status: http.StatusBadRequest, code: "vault.release_env_invalid", msg: "release_env must be an upper-case variable name that is not reserved or in the OP_ namespace"},
	{err: portal.ErrVaultReleaseRequired, status: http.StatusBadRequest, code: "vault.release_required", msg: "a secret entry and a release_env need release_allowed"},
	{err: portal.ErrVaultPrivateAdminOnly, status: http.StatusForbidden, code: "vault.private_address_admin_only", msg: "only a system admin may target a private address"},
	{err: portal.ErrVaultValueTooLarge, status: http.StatusBadRequest, code: "vault.value_too_large", msg: "the value is larger than 16 KiB"},
	{err: portal.ErrVaultValueRequired, status: http.StatusBadRequest, code: "vault.value_required", msg: "a vault entry needs a non-empty value"},
	{err: portal.ErrVaultMaskFailed, status: http.StatusServiceUnavailable, code: "vault.mask_failed", msg: "the value could not be masked in the agent instance's log, so it was not released"},
	{err: portal.ErrAgentNotFound, status: http.StatusNotFound, code: codeAgentNotFound, msg: msgAgentNotFound},
	{err: portal.ErrResourceGroupNotFound, status: http.StatusNotFound, code: portal.CodeResourceGroupNotFound, msg: msgResourceGroupNotFound},
}

// writeVaultError never includes request values or vault values in the message.
func writeVaultError(w http.ResponseWriter, err error) {
	writeMappedError(w, err, vaultErrRows, http.StatusInternalServerError, codeVaultFailed, "vault request failed")
}

// vaultPortalToken is the gate of the portal vault routes: the personal routes
// need a gateway:use session, the shared routes the system scope, and both the
// agents module (the vault is part of it): 409 agents.module_disabled while off.
func (s *Server) vaultPortalToken(w http.ResponseWriter, r *http.Request, shared bool) (auth.Token, bool) {
	scope := scopeGatewayUse
	if shared {
		scope = scopeSystemVault
	}
	token, ok := s.requireWebScope(w, r, scope)
	if !ok || !s.requireAgentsModule(w, r) {
		return auth.Token{}, false
	}
	return token, true
}

func (s *Server) handlePortalMyVault(w http.ResponseWriter, r *http.Request) {
	s.handleVaultCollection(w, r, false)
}

func (s *Server) handlePortalSharedVault(w http.ResponseWriter, r *http.Request) {
	s.handleVaultCollection(w, r, true)
}

func (s *Server) handlePortalMyVaultItem(w http.ResponseWriter, r *http.Request) {
	s.handleVaultItemRoute(w, r, false, pathPortalMyVault+"/")
}

func (s *Server) handlePortalSharedVaultItem(w http.ResponseWriter, r *http.Request) {
	s.handleVaultItemRoute(w, r, true, pathPortalVault+"/")
}

// handleVaultCollection backs GET and POST on the vault collection.
func (s *Server) handleVaultCollection(w http.ResponseWriter, r *http.Request, shared bool) {
	token, ok := s.vaultPortalToken(w, r, shared)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := s.Portal.ListVaultEntries(r.Context(), token, shared)
		if err != nil {
			writeVaultError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, list)
	case http.MethodPost:
		var in portal.VaultEntryInput
		if !decodeSecretBearingBody(w, r, &in) {
			return
		}
		dto, err := s.Portal.CreateVaultEntry(r.Context(), token, shared, in)
		if err != nil {
			writeVaultError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, dto)
	default:
		w.Header().Set("Allow", allowVaultCollect)
		writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
	}
}

// handleVaultItemRoute backs <base>{id} (GET, PATCH, DELETE) and its /agents
// (PUT), /log (GET) and, on the shared routes, /resource-groups (PUT) children.
func (s *Server) handleVaultItemRoute(w http.ResponseWriter, r *http.Request, shared bool, base string) {
	token, ok := s.vaultPortalToken(w, r, shared)
	if !ok {
		return
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, base), "/"), "/")
	if len(parts) == 0 || len(parts) > maxVaultPathSegment || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	id := parts[0]
	switch {
	case len(parts) == 1:
		s.handleVaultEntry(w, r, token, shared, id)
	case parts[1] == "agents":
		s.handleVaultAgents(w, r, token, shared, id)
	case parts[1] == "log":
		s.handleVaultLog(w, r, token, shared, id)
	case parts[1] == "resource-groups" && shared:
		s.handleVaultResourceGroups(w, r, token, id)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleVaultEntry(w http.ResponseWriter, r *http.Request, token auth.Token, shared bool, id string) {
	switch r.Method {
	case http.MethodGet:
		dto, err := s.Portal.GetVaultEntry(r.Context(), token, shared, id)
		if err != nil {
			writeVaultError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case http.MethodPatch:
		// A partial body over the stored settings: only the keys sent change,
		// and the value stays unless the body carries one.
		cur, err := s.Portal.GetVaultEntry(r.Context(), token, shared, id)
		if err != nil {
			writeVaultError(w, err)
			return
		}
		in := cur.Input()
		if !decodeSecretBearingBody(w, r, &in) {
			return
		}
		dto, err := s.Portal.UpdateVaultEntry(r.Context(), token, shared, id, in)
		if err != nil {
			writeVaultError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case http.MethodDelete:
		if err := s.Portal.DeleteVaultEntry(r.Context(), token, shared, id); err != nil {
			writeVaultError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", allowVaultItem)
		writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
	}
}

// handleVaultAgents backs PUT <base>{id}/agents: {agent_template_ids}.
func (s *Server) handleVaultAgents(w http.ResponseWriter, r *http.Request, token auth.Token, shared bool, id string) {
	if !requireMethod(w, r, http.MethodPut) {
		return
	}
	var body struct {
		AgentTemplateIDs []string `json:"agent_template_ids"`
	}
	if !decodeSecretBearingBody(w, r, &body) {
		return
	}
	dto, err := s.Portal.SetVaultEntryAgents(r.Context(), token, shared, id, body.AgentTemplateIDs)
	if err != nil {
		writeVaultError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handleVaultResourceGroups backs PUT /api/portal/vault/{id}/resource-groups:
// {resource_group_ids}.
func (s *Server) handleVaultResourceGroups(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	if !requireMethod(w, r, http.MethodPut) {
		return
	}
	var body struct {
		ResourceGroupIDs []string `json:"resource_group_ids"`
	}
	if !decodeSecretBearingBody(w, r, &body) {
		return
	}
	dto, err := s.Portal.SetVaultEntryResourceGroups(r.Context(), token, id, body.ResourceGroupIDs)
	if err != nil {
		writeVaultError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handleVaultLog backs GET <base>{id}/log?limit= (default 100, most 500).
func (s *Server) handleVaultLog(w http.ResponseWriter, r *http.Request, token auth.Token, shared bool, id string) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	rows, err := s.Portal.VaultEntryLog(r.Context(), token, shared, id, limit)
	if err != nil {
		writeVaultError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

// handleVaultRelease backs GET /vault/v1/entries/{name}: the value of a
// released entry of the calling session. Only a run token (opagt_...) is
// accepted: the bearer must resolve as one, with its session context; a portal
// session cookie, a normal API token and a missing credential are all the same
// 401, and nothing here reads a cookie. Every other failure of the lookup is
// the one 404 vault.not_found.
func (s *Server) handleVaultRelease(w http.ResponseWriter, r *http.Request) {
	_, rc, handled, err := s.resolveRunBearerContext(r.Context(), r, r.Header.Get("Authorization"))
	if !handled || err != nil {
		writeJSON(w, http.StatusUnauthorized, apierror.Response("auth.invalid_token", "invalid bearer token", ""))
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	name := strings.TrimPrefix(r.URL.Path, pathVaultEntries)
	dto, err := s.Portal.ReleaseOnDemand(r.Context(), rc, name)
	if err != nil {
		writeVaultError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}
