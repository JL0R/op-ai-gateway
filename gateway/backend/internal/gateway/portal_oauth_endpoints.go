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

// The portal side of the MCP OAuth flow (mcp-gateway.md §17.4 and §17.7): the consent page's
// request and decision, the user's connected applications and the connections
// of one token. The consent routes need a portal session (an API token is
// refused by the service); every state change needs the X-OP-CSRF header, as
// authenticateWeb enforces for a cookie session.
const (
	pathPortalOAuthRequests = "/api/portal/oauth/requests/"
	pathPortalMyOAuthGrants = "/api/portal/me/oauth-grants"
)

// portalOAuthErrRows maps the OAuth portal errors.
var portalOAuthErrRows = []errRow{
	{err: portal.ErrOAuthRequestNotFound, status: http.StatusNotFound, code: "oauth.request_not_found", msg: "the authorization request is unknown, expired or already decided"},
	{err: portal.ErrOAuthParentTokenInvalid, status: http.StatusBadRequest, code: "oauth.parent_token_invalid", msg: "choose one of your active tokens with gateway:use and MCP access"},
	{err: portal.ErrOAuthGrantNotFound, status: http.StatusNotFound, code: "oauth.grant_not_found", msg: "connected application not found"},
	{err: portal.ErrTokenNotFound, status: http.StatusNotFound, code: portal.CodeTokenNotFound, msg: msgTokenNotFound},
	{err: portal.ErrPrincipalForbidden, status: http.StatusForbidden, code: portal.CodePrincipalForbidden, msg: "only a signed-in user can do this in the portal"},
}

func writePortalOAuthError(w http.ResponseWriter, err error) {
	writeMappedError(w, err, portalOAuthErrRows, http.StatusInternalServerError, "oauth.request_failed", "the OAuth request failed")
}

// oauthDecisionRequest is the body of POST .../decision.
type oauthDecisionRequest struct {
	Allow         bool   `json:"allow"`
	ParentTokenID string `json:"parent_token_id"`
}

// handlePortalOAuthRequest backs GET /api/portal/oauth/requests/{id} (the
// consent page's data) and POST /api/portal/oauth/requests/{id}/decision
// (answers {"redirect_url"}, where the browser goes next).
func (s *Server) handlePortalOAuthRequest(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	if !s.oauthModuleOn(w, r, oauthGatePortal) {
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, pathPortalOAuthRequests), "/")
	id := parts[0]
	switch {
	case len(parts) == 1 && id != "":
		s.handlePortalOAuthConsentRequest(w, r, token, id)
	case len(parts) == 2 && id != "" && parts[1] == "decision":
		s.handlePortalOAuthDecision(w, r, token, id)
	default:
		writeJSON(w, http.StatusNotFound, apierror.Response("oauth.request_not_found", "the authorization request is unknown, expired or already decided", ""))
	}
}

// handlePortalOAuthConsentRequest backs GET /api/portal/oauth/requests/{id}.
func (s *Server) handlePortalOAuthConsentRequest(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	dto, err := s.Portal.OAuthConsentRequest(r.Context(), token, id)
	if err != nil {
		writePortalOAuthError(w, err)
		return
	}
	w.Header().Set(headerCacheControl, cacheControlNoStore)
	writeJSON(w, http.StatusOK, dto)
}

// handlePortalOAuthDecision backs POST /api/portal/oauth/requests/{id}/decision.
func (s *Server) handlePortalOAuthDecision(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	raw, ok := readRawJSON(w, r)
	if !ok {
		return
	}
	var req oauthDecisionRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, "the body must be {\"allow\": bool, \"parent_token_id\": string}", ""))
		return
	}
	redirect, err := s.Portal.DecideOAuthConsent(r.Context(), token, id, req.Allow, req.ParentTokenID)
	if err != nil {
		writePortalOAuthError(w, err)
		return
	}
	w.Header().Set(headerCacheControl, cacheControlNoStore)
	writeJSON(w, http.StatusOK, map[string]string{"redirect_url": redirect})
}

// handlePortalMyOAuthGrants backs GET /api/portal/me/oauth-grants (the
// connected applications) and DELETE /api/portal/me/oauth-grants/{id}
// (Disconnect, 204).
func (s *Server) handlePortalMyOAuthGrants(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	id, hasID := strings.CutPrefix(r.URL.Path, pathPortalMyOAuthGrants+"/")
	if !hasID {
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		grants, err := s.Portal.MyOAuthGrants(r.Context(), token)
		if err != nil {
			writePortalOAuthError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": grants})
		return
	}
	if id == "" || strings.Contains(id, "/") {
		writeJSON(w, http.StatusNotFound, apierror.Response("oauth.grant_not_found", "connected application not found", ""))
		return
	}
	if !requireMethod(w, r, http.MethodDelete) {
		return
	}
	if err := s.Portal.DeleteMyOAuthGrant(r.Context(), token, id); err != nil {
		writePortalOAuthError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handlePortalTokenOAuthGrants backs GET /api/portal/tokens/{id}/oauth-grants:
// the OAuth connections inheriting from one of the caller's tokens.
func (s *Server) handlePortalTokenOAuthGrants(w http.ResponseWriter, r *http.Request, id string) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !requireMethod(w, r, http.MethodGet) {
		return
	}
	grants, err := s.Portal.TokenOAuthGrants(r.Context(), token, id)
	if err != nil {
		writePortalOAuthError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": grants})
}
