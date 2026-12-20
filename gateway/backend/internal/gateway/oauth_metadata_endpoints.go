// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/portal"
	"strings"
)

// The public OAuth discovery and registration endpoints of the MCP authorization
// server (mcp-gateway.md §17.1 and §17.2). They are unauthenticated by design and CORS-open,
// because browser-based MCP clients read them cross-origin.
const (
	pathOAuthProtectedResource     = "/.well-known/oauth-protected-resource"
	pathOAuthProtectedResourceMcp  = pathOAuthProtectedResource + "/mcp/"
	pathOAuthAuthorizationServer   = "/.well-known/oauth-authorization-server"
	pathOAuthRegister              = "/oauth/register"
	oauthRegisterMaxBody           = 64 << 10
	oauthMetadataCacheControl      = "max-age=60"
	oauthMetadataMethods           = "GET, HEAD, OPTIONS"
	headerCacheControl             = "Cache-Control"
	cacheControlNoStore            = "no-store"
	messageOAuthInvalidRegisterReq = "the registration request is not valid JSON client metadata"
)

// defaultTrustedProxyHops is OP_AI_GATEWAY_TRUSTED_PROXY_HOPS' default: the
// bundled nginx only.
const defaultTrustedProxyHops = 1

// clientIP is the address a request came from, for rate limiting. A peer that
// is not loopback, private or link-local is the client itself (the header is
// then only a claim). Behind the bundled nginx (a private peer) the client is the
// X-Forwarded-For entry hops positions from the right: every trusted proxy
// appended the address it saw, so the entries to the right of that one are the
// trusted hops and the ones to its left are client-controlled. With fewer
// entries than hops it is the leftmost entry; an unparsable entry or no header
// falls back to the peer. hops counts every reverse proxy that appends to the
// header, the bundled nginx included: 1 for it alone (docker-compose), one more
// per proxy in front of it (the Certificates-page edge proxy, an operator's own
// proxy), 2 in the shipped Kubernetes manifests (Ingress, then op-gateway-web).
func clientIP(r *http.Request, hops int) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, perr := netip.ParseAddr(host)
	if perr != nil {
		return host
	}
	peer = peer.Unmap()
	if !(peer.IsLoopback() || peer.IsPrivate() || peer.IsLinkLocalUnicast()) {
		return peer.String()
	}
	if hops < 1 {
		hops = defaultTrustedProxyHops
	}
	var entries []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		for _, e := range strings.Split(v, ",") {
			if e = strings.TrimSpace(e); e != "" {
				entries = append(entries, e)
			}
		}
	}
	if len(entries) == 0 {
		return peer.String()
	}
	idx := len(entries) - hops
	if idx < 0 {
		idx = 0
	}
	if ip, err := netip.ParseAddr(entries[idx]); err == nil {
		return ip.Unmap().String()
	}
	return peer.String()
}

func writeOAuthCORS(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
}

// oauthGateStyle is how a route of the authorization server answers while the
// MCP module is off: the body each route uses for its own errors.
type oauthGateStyle int

const (
	oauthGateMetadata oauthGateStyle = iota // discovery: the /mcp 404 body
	oauthGateRFC                            // register and token: the RFC error body
	oauthGatePage                           // authorize: the static page
	oauthGatePortal                         // the consent routes: 409 mcp.module_disabled
)

// oauthModuleOn gates the authorization server on the MCP module switch, the
// read /mcp itself uses: while the module is off discovery, registration, the
// authorization request, consent and token issuance (both grants) answer as
// /mcp does (404; the portal consent routes 409 mcp.module_disabled, as every
// portal MCP route), before anything is read, counted, fetched or stored. A
// failed read fails closed (500). Revocation, the connected applications and
// Disconnect are not gated, so a user can still cut a connection; the grants
// survive and work again once the module is back on. It answers itself and
// reports false when the request must stop.
func (s *Server) oauthModuleOn(w http.ResponseWriter, r *http.Request, style oauthGateStyle) bool {
	var on bool
	var err error
	if s.mcpDirectory != nil {
		on, err = s.mcpDirectory.McpModuleEnabled(r.Context())
	}
	if err == nil && on {
		return true
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "oauth: reading the MCP module switch failed", "error", err)
	}
	writeOAuthGateClosed(w, style, err != nil)
	return false
}

// writeOAuthGateClosed answers a request the module gate stopped, in the
// route's own error style: failed is a failed read of the switch (500), else
// the module is off.
func writeOAuthGateClosed(w http.ResponseWriter, style oauthGateStyle, failed bool) {
	switch style {
	case oauthGatePage:
		writeOAuthPageGateClosed(w, failed)
	case oauthGateRFC:
		writeOAuthRFCGateClosed(w, failed)
	case oauthGatePortal:
		writeOAuthPortalGateClosed(w, failed)
	default:
		writeOAuthMetadataGateClosed(w, failed)
	}
}

func writeOAuthPageGateClosed(w http.ResponseWriter, failed bool) {
	if failed {
		writeOAuthPage(w, http.StatusInternalServerError, "The authorization request could not be handled.", "")
		return
	}
	writeOAuthPage(w, http.StatusNotFound, "OAuth is not available.", "")
}

func writeOAuthRFCGateClosed(w http.ResponseWriter, failed bool) {
	if failed {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "the request could not be handled")
		return
	}
	writeOAuthError(w, http.StatusNotFound, "mcp.not_found", "not found")
}

func writeOAuthPortalGateClosed(w http.ResponseWriter, failed bool) {
	if failed {
		writeJSON(w, http.StatusInternalServerError, apierror.Response("mcp.internal_error", "internal error", ""))
		return
	}
	writeJSON(w, http.StatusConflict, apierror.Response(codeMcpModuleDisabled, msgMcpModuleDisabled, ""))
}

func writeOAuthMetadataGateClosed(w http.ResponseWriter, failed bool) {
	writeOAuthCORS(w)
	if failed {
		writeJSON(w, http.StatusInternalServerError, apierror.Response("mcp.internal_error", "internal error", ""))
		return
	}
	writeMCPNotFound(w)
}

// oauthPreflight answers a CORS preflight; it reports whether it did.
func oauthPreflight(w http.ResponseWriter, r *http.Request, methods string) bool {
	if r.Method != http.MethodOptions {
		return false
	}
	writeOAuthCORS(w)
	w.Header().Set("Access-Control-Allow-Methods", methods)
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, MCP-Protocol-Version")
	w.Header().Set("Access-Control-Max-Age", "600")
	w.WriteHeader(http.StatusNoContent)
	return true
}

func writeOAuthMetadataError(w http.ResponseWriter, err error) {
	writeOAuthCORS(w)
	writeMappedError(w, err, nil, http.StatusInternalServerError, codeMcpRequestFailed, msgMcpRequestFailed)
}

func (s *Server) writeOAuthMetadata(w http.ResponseWriter, doc any) {
	writeOAuthCORS(w)
	w.Header().Set(headerCacheControl, oauthMetadataCacheControl)
	writeJSON(w, http.StatusOK, doc)
}

// handleOAuthProtectedResource backs GET /.well-known/oauth-protected-resource
// (the /mcp endpoint) and GET /.well-known/oauth-protected-resource/mcp/<slug>.
func (s *Server) handleOAuthProtectedResource(w http.ResponseWriter, r *http.Request) {
	if !s.oauthModuleOn(w, r, oauthGateMetadata) {
		return
	}
	if oauthPreflight(w, r, oauthMetadataMethods) {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", oauthMetadataMethods)
		writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
		return
	}
	slug := ""
	// RFC 9728 inserts the resource's path after the well-known prefix, so the
	// metadata of <base>/mcp is also served at .../oauth-protected-resource/mcp.
	if r.URL.Path != pathOAuthProtectedResource && r.URL.Path != pathOAuthProtectedResourceMcp[:len(pathOAuthProtectedResourceMcp)-1] {
		slug = strings.TrimPrefix(r.URL.Path, pathOAuthProtectedResourceMcp)
		if slug == "" || strings.Contains(slug, "/") || !strings.HasPrefix(r.URL.Path, pathOAuthProtectedResourceMcp) {
			writeOAuthMetadataError(w, portal.ErrMcpServerNotFound)
			return
		}
	}
	doc, err := s.Portal.OAuthProtectedResource(r.Context(), slug)
	if err != nil {
		writeOAuthMetadataError(w, err)
		return
	}
	s.writeOAuthMetadata(w, doc)
}

// handleOAuthAuthorizationServer backs GET /.well-known/oauth-authorization-server.
func (s *Server) handleOAuthAuthorizationServer(w http.ResponseWriter, r *http.Request) {
	if !s.oauthModuleOn(w, r, oauthGateMetadata) {
		return
	}
	if oauthPreflight(w, r, oauthMetadataMethods) {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", oauthMetadataMethods)
		writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
		return
	}
	doc, err := s.Portal.OAuthAuthorizationServer(r.Context())
	if err != nil {
		writeOAuthMetadataError(w, err)
		return
	}
	s.writeOAuthMetadata(w, doc)
}

// writeOAuthError is the RFC 6749 / 7591 error body.
func writeOAuthError(w http.ResponseWriter, status int, code, description string) {
	writeOAuthCORS(w)
	w.Header().Set(headerCacheControl, cacheControlNoStore)
	writeJSON(w, status, map[string]string{"error": code, "error_description": description})
}

// handleOAuthRegister backs POST /oauth/register: dynamic client registration
// (RFC 7591) for public clients. It answers 201 with the client metadata.
func (s *Server) handleOAuthRegister(w http.ResponseWriter, r *http.Request) {
	if !s.oauthModuleOn(w, r, oauthGateRFC) {
		return
	}
	if oauthPreflight(w, r, "POST, OPTIONS") {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, OPTIONS")
		writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
		return
	}
	var req portal.OAuthRegisterRequest
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, oauthRegisterMaxBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeBodyTooLarge(w)
			return
		}
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", messageOAuthInvalidRegisterReq)
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", messageOAuthInvalidRegisterReq)
		return
	}
	dto, err := s.Portal.RegisterOAuthClient(r.Context(), req, clientIP(r, s.trustedProxyHops))
	switch {
	case err == nil:
		writeOAuthCORS(w)
		w.Header().Set(headerCacheControl, cacheControlNoStore)
		writeJSON(w, http.StatusCreated, dto)
	case errors.Is(err, portal.ErrOAuthInvalidRedirectURI):
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "a redirect URI must be https, a loopback http address or a private-use scheme, at most 20 of them")
	case errors.Is(err, portal.ErrOAuthInvalidClientMetadata):
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "only public clients with the authorization_code and refresh_token grants and the mcp scope are supported")
	case errors.Is(err, portal.ErrOAuthRateLimited):
		writeOAuthError(w, http.StatusTooManyRequests, "oauth.rate_limited", "too many client registrations from this address; try again later")
	case errors.Is(err, portal.ErrMcpPublicURLRequired):
		writeOAuthError(w, http.StatusConflict, "mcp.public_url_required", "set OP_AI_GATEWAY_PUBLIC_URL to the gateway's public address before using OAuth")
	default:
		slog.ErrorContext(r.Context(), "oauth: client registration failed", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "the client could not be registered")
	}
}
