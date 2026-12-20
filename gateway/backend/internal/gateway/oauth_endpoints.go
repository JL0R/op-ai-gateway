// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"errors"
	"html"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/portal"
)

// The OAuth authorization, token and revocation endpoints of the MCP
// authorization server (mcp-gateway.md §17.4 and §17.5). They are unauthenticated: the
// authorization request hands the browser on to the portal's consent page
// (which shows the login first when there is no session), and the token
// endpoint authenticates by the code and its PKCE verifier or by the refresh
// token, for public clients only.
const (
	pathOAuthAuthorize = "/oauth/authorize"
	pathOAuthToken     = "/oauth/token"
	pathOAuthRevoke    = "/oauth/revoke"
	// pathOAuthConsent is the portal route of the consent page. The portal shows
	// its normal login (password plus TOTP when enrolled) in place on any route
	// while there is no session and stays on the route afterwards, so this one
	// redirect is the login with return.
	pathOAuthConsent = "/portal/oauth/consent"
	oauthFormMaxBody = 64 << 10
)

// oauthAuthorizeParams are the authorization request parameters; each may be
// given at most once (RFC 6749 3.1).
var oauthAuthorizeParams = []string{"client_id", "redirect_uri", "response_type", "scope", "state", "code_challenge", "code_challenge_method", "resource"}

// oauthTokenParams are the token and revocation endpoint form fields read.
var oauthTokenParams = []string{"grant_type", "code", "redirect_uri", "client_id", "code_verifier", "refresh_token", "resource", "scope", "token", "token_type_hint"}

// writeOAuthPage answers an authorization request that must not go back to
// the client automatically with a small static page. The message is a fixed
// string, escaped anyway; nothing of the request is echoed. A non-empty
// returnURL (the client's registered redirect URI carrying the error) becomes
// a link the user has to click: the gateway never navigates on its own to a
// redirect URI before the user has seen the consent page, since anyone can
// register a client (RFC 9700 4.11.2).
func writeOAuthPage(w http.ResponseWriter, status int, message, returnURL string) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set(headerCacheControl, cacheControlNoStore)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	h.Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(status)
	link := ""
	if returnURL != "" {
		link = "<p><a href=\"" + html.EscapeString(returnURL) + "\" rel=\"noreferrer\">Return to the application</a></p>"
	}
	_, _ = w.Write([]byte("<!doctype html><html><head><meta charset=\"utf-8\"><title>Authorization failed</title></head><body><h1>Authorization failed</h1><p>" +
		html.EscapeString(message) + "</p>" + link + "</body></html>"))
}

// duplicateParam reports whether any of names occurs more than once in v.
func duplicateParam(v url.Values, names []string) bool {
	for _, n := range names {
		if len(v[n]) > 1 {
			return true
		}
	}
	return false
}

// handleOAuthAuthorize backs GET /oauth/authorize (no HEAD). A valid request is held by
// the portal and the browser goes to the consent page (302). A refused one is
// a 400 page; once the client and redirect_uri are known to match, the page
// carries a "Return to the application" link to the redirect URI with error,
// state and iss, which the user follows by clicking (no automatic redirect
// before consent, RFC 9700 4.11.2). Without a public base URL it answers 409.
func (s *Server) handleOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	if !s.oauthModuleOn(w, r, oauthGatePage) {
		return
	}
	// HEAD is refused too: the request has side effects (it holds a pending
	// request, counts the limit and may fetch a client document), which a HEAD
	// must not have.
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
		return
	}
	if s.Portal == nil {
		writeOAuthPage(w, http.StatusNotFound, "OAuth is not available.", "")
		return
	}
	q := r.URL.Query()
	if duplicateParam(q, oauthAuthorizeParams) {
		writeOAuthPage(w, http.StatusBadRequest, "The authorization request repeats a parameter.", "")
		return
	}
	id, err := s.Portal.BeginOAuthAuthorization(r.Context(), portal.OAuthAuthorizeQuery{
		ClientID: q.Get("client_id"), RedirectURI: q.Get("redirect_uri"), ResponseType: q.Get("response_type"),
		Scope: q.Get("scope"), State: q.Get("state"), CodeChallenge: q.Get("code_challenge"),
		CodeChallengeMethod: q.Get("code_challenge_method"), Resource: q.Get("resource"),
		IP: clientIP(r, s.trustedProxyHops),
	})
	var oe *portal.OAuthError
	switch {
	case err == nil:
		w.Header().Set(headerCacheControl, cacheControlNoStore)
		http.Redirect(w, r, pathOAuthConsent+"?"+url.Values{"request": {id}}.Encode(), http.StatusFound)
	case errors.As(err, &oe):
		// A refused request is shown, not redirected; when the redirect URI is
		// known the page links back to the application with the error.
		writeOAuthPage(w, http.StatusBadRequest, "The application's authorization request is not valid: "+oe.Description+".", oe.RedirectURL())
	case errors.Is(err, portal.ErrMcpPublicURLRequired):
		writeOAuthError(w, http.StatusConflict, "mcp.public_url_required", "set OP_AI_GATEWAY_PUBLIC_URL to the gateway's public address before using OAuth")
	case errors.Is(err, portal.ErrOAuthRateLimited):
		writeOAuthPage(w, http.StatusTooManyRequests, "Too many authorization requests from this address; try again later.", "")
	default:
		slog.ErrorContext(r.Context(), "oauth: authorization request failed", "error", err)
		writeOAuthPage(w, http.StatusInternalServerError, "The authorization request could not be handled.", "")
	}
}

// readOAuthForm reads a form-encoded POST body (at most 64 KiB) of the token
// or revocation endpoint. It answers the error itself and reports false.
func readOAuthForm(w http.ResponseWriter, r *http.Request) (url.Values, bool) {
	if oauthPreflight(w, r, "POST, OPTIONS") {
		return nil, false
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, OPTIONS")
		writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
		return nil, false
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/x-www-form-urlencoded" {
		writeOAuthError(w, http.StatusBadRequest, portal.OAuthErrInvalidRequest, "the body must be application/x-www-form-urlencoded")
		return nil, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, oauthFormMaxBody)
	if err := r.ParseForm(); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeBodyTooLarge(w)
			return nil, false
		}
		writeOAuthError(w, http.StatusBadRequest, portal.OAuthErrInvalidRequest, "the form body cannot be parsed")
		return nil, false
	}
	if duplicateParam(r.PostForm, oauthTokenParams) {
		writeOAuthError(w, http.StatusBadRequest, portal.OAuthErrInvalidRequest, "a parameter is repeated")
		return nil, false
	}
	return r.PostForm, true
}

// writeOAuthTokenError answers a token or revocation endpoint error.
func writeOAuthTokenError(w http.ResponseWriter, r *http.Request, err error) {
	var oe *portal.OAuthError
	switch {
	case errors.As(err, &oe):
		status := http.StatusBadRequest
		if oe.Code == portal.OAuthErrInvalidClient {
			status = http.StatusUnauthorized
		}
		writeOAuthError(w, status, oe.Code, oe.Description)
	case errors.Is(err, portal.ErrMcpPublicURLRequired):
		writeOAuthError(w, http.StatusConflict, "mcp.public_url_required", "set OP_AI_GATEWAY_PUBLIC_URL to the gateway's public address before using OAuth")
	default:
		slog.ErrorContext(r.Context(), "oauth: token request failed", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "the token request could not be handled")
	}
}

// handleOAuthToken backs POST /oauth/token: the authorization_code and
// refresh_token grants. It answers the RFC 6749 token response or error JSON,
// never cached.
func (s *Server) handleOAuthToken(w http.ResponseWriter, r *http.Request) {
	if !s.oauthModuleOn(w, r, oauthGateRFC) {
		return
	}
	form, ok := readOAuthForm(w, r)
	if !ok {
		return
	}
	if s.Portal == nil {
		writeOAuthError(w, http.StatusNotFound, portal.OAuthErrInvalidRequest, "OAuth is not available")
		return
	}
	req := portal.OAuthTokenRequest{
		GrantType: form.Get("grant_type"), Code: form.Get("code"), RedirectURI: form.Get("redirect_uri"),
		ClientID: form.Get("client_id"), CodeVerifier: form.Get("code_verifier"), RefreshToken: form.Get("refresh_token"),
		Resource: form.Get("resource"), Scope: form.Get("scope"),
	}
	var resp portal.OAuthTokenResponse
	var err error
	switch req.GrantType {
	case "authorization_code":
		resp, err = s.Portal.ExchangeOAuthCode(r.Context(), req)
	case "refresh_token":
		resp, err = s.Portal.RefreshOAuthToken(r.Context(), req)
	case "":
		writeOAuthError(w, http.StatusBadRequest, portal.OAuthErrInvalidRequest, "grant_type is required")
		return
	default:
		writeOAuthError(w, http.StatusBadRequest, portal.OAuthErrUnsupportedGrantType, "grant_type must be authorization_code or refresh_token")
		return
	}
	if err != nil {
		writeOAuthTokenError(w, r, err)
		return
	}
	writeOAuthCORS(w)
	w.Header().Set(headerCacheControl, cacheControlNoStore)
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, http.StatusOK, resp)
}

// handleOAuthRevoke backs POST /oauth/revoke (RFC 7009): it answers 200 for any
// token, known or not; only a request without a token is refused. A token
// issued to another client than the client_id given stays valid.
// token_type_hint is accepted and not needed.
func (s *Server) handleOAuthRevoke(w http.ResponseWriter, r *http.Request) {
	form, ok := readOAuthForm(w, r)
	if !ok {
		return
	}
	if s.Portal == nil {
		writeOAuthError(w, http.StatusNotFound, portal.OAuthErrInvalidRequest, "OAuth is not available")
		return
	}
	token := form.Get("token")
	if token == "" {
		writeOAuthError(w, http.StatusBadRequest, portal.OAuthErrInvalidRequest, "token is required")
		return
	}
	if err := s.Portal.RevokeOAuthToken(r.Context(), token, form.Get("client_id")); err != nil {
		writeOAuthTokenError(w, r, err)
		return
	}
	writeOAuthCORS(w)
	w.Header().Set(headerCacheControl, cacheControlNoStore)
	w.WriteHeader(http.StatusOK)
}
