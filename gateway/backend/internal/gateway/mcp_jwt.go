// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpjwt"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"sync"
	"time"
)

const (
	pathJWKS                 = "/.well-known/jwks.json"
	pathPortalMcpSigningKeys = "/api/portal/mcp-signing-keys"

	// mcpJWTLifetime is the validity of a minted token (exp = iat + 300 s) and
	// mcpJWTRefreshMargin how long before exp a cached token is replaced.
	mcpJWTLifetime      = 300 * time.Second
	mcpJWTRefreshMargin = 60 * time.Second
	// mcpJWTCacheMax is the most entries the token cache holds: at the cap the
	// expired entries are dropped first, then arbitrary ones.
	mcpJWTCacheMax = 1024
)

// mcpJWTSource is what the minter reads from the portal: the active signing key
// and the identity claims of a user.
type mcpJWTSource interface {
	CurrentMcpSigningKey(ctx context.Context) (mcpjwt.Key, error)
	McpUserIdentity(ctx context.Context, userID string) (portal.McpUserIdentityDTO, error)
}

type mcpJWTCacheKey struct {
	principal, tokenID, clientID, serverID string
}

type mcpJWTCacheEntry struct {
	token string
	exp   time.Time
}

// mcpMinter mints the per-server ES256 JWTs (MCP Gateway §14.4) and caches them per
// (principal, token, OAuth client, server): every input that changes a claim
// except iat, exp and jti, until 60 s before expiry.
type mcpMinter struct {
	src       mcpJWTSource
	publicURL string
	now       func() time.Time

	mu    sync.Mutex
	cache map[mcpJWTCacheKey]mcpJWTCacheEntry
	// gen counts forget calls: a mint that read the signing key before one does
	// not store its token, which may carry a deleted key.
	gen uint64
}

func newMcpMinter(src mcpJWTSource, publicURL string, now func() time.Time) *mcpMinter {
	if now == nil {
		now = time.Now
	}
	return &mcpMinter{src: src, publicURL: publicURL, now: now, cache: map[mcpJWTCacheKey]mcpJWTCacheEntry{}}
}

// MintMcpJWT returns a JWT for the principal calling the container server srv.
// It is ErrMcpPublicURLRequired while the public base URL is not configured.
func (m *mcpMinter) MintMcpJWT(ctx context.Context, p mcpgw.Principal, srv routing.McpServer) (string, error) {
	base, ok := mcpconf.PublicBaseURL(m.publicURL)
	if !ok {
		return "", portal.ErrMcpPublicURLRequired
	}
	key := mcpJWTCacheKey{p.Key(), p.Token.ID, p.OAuthClientID, srv.ID}
	now := m.now()
	m.mu.Lock()
	if e, hit := m.cache[key]; hit && now.Before(e.exp.Add(-mcpJWTRefreshMargin)) {
		m.mu.Unlock()
		return e.token, nil
	}
	gen := m.gen
	m.mu.Unlock()

	signing, err := m.src.CurrentMcpSigningKey(ctx)
	if err != nil {
		return "", err
	}
	jti := make([]byte, 16)
	if _, err := rand.Read(jti); err != nil {
		return "", err
	}
	c := mcpjwt.Claims{
		Iss: base, Aud: base + "/mcp/" + srv.Slug, Project: p.Token.ProjectID, TokenID: p.Token.ID,
		ClientID: p.OAuthClientID, Iat: now.Unix(), Exp: now.Add(mcpJWTLifetime).Unix(), Jti: hex.EncodeToString(jti),
	}
	if p.Token.IsService() {
		c.Sub = "service:" + p.Token.ServiceID
	} else {
		c.Sub = p.Token.UserID
		id, err := m.src.McpUserIdentity(ctx, p.Token.UserID)
		if err != nil {
			return "", err
		}
		c.Email, c.Name, c.Groups = id.Email, id.Name, id.Groups
	}
	token, err := mcpjwt.Sign(signing, c)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	if gen == m.gen {
		if _, present := m.cache[key]; !present && len(m.cache) >= mcpJWTCacheMax {
			m.evictLocked(now)
		}
		m.cache[key] = mcpJWTCacheEntry{token: token, exp: time.Unix(c.Exp, 0)}
	}
	m.mu.Unlock()
	return token, nil
}

// forget drops every cached token. "Rotate now" calls it: the rotation deletes
// the keys it replaces, so a token one of them signed no longer verifies, and
// the next call must be signed by the new key.
func (m *mcpMinter) forget() {
	m.mu.Lock()
	clear(m.cache)
	m.gen++
	m.mu.Unlock()
}

// evictLocked makes room for one entry: expired (or about to be replaced)
// entries go first, then arbitrary ones until the cache is below its cap.
func (m *mcpMinter) evictLocked(now time.Time) {
	for k, e := range m.cache {
		if !now.Before(e.exp.Add(-mcpJWTRefreshMargin)) {
			delete(m.cache, k)
		}
	}
	for k := range m.cache {
		if len(m.cache) < mcpJWTCacheMax {
			return
		}
		delete(m.cache, k)
	}
}

// handleJWKS backs GET /.well-known/jwks.json: the public keys the container
// MCP servers verify the gateway's JWTs with. It is public and unauthenticated.
func (s *Server) handleJWKS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.Portal == nil {
		http.NotFound(w, r)
		return
	}
	doc, err := s.Portal.McpJWKS(r.Context())
	if err != nil {
		slog.ErrorContext(r.Context(), "mcp: reading the JWKS failed", "error", err)
		http.Error(w, "jwks unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "max-age=300")
	_, _ = w.Write(doc)
}

// handlePortalMcpSigningKeys backs GET /api/portal/mcp-signing-keys (admin): the
// keys with their state, never key material.
func (s *Server) handlePortalMcpSigningKeys(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireMcpModule(w, r) {
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	data, err := s.Portal.ListMcpSigningKeys(r.Context(), token)
	if err != nil {
		writeMcpError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

// handlePortalMcpSigningKeysRotate backs POST /api/portal/mcp-signing-keys/rotate
// (admin): "rotate now". It answers 204. Unless the caller was refused, the
// minter's token cache is dropped, even on an error: a rotation that fails
// after storing the new key has still deleted the old ones, and re-minting
// after a rotation that did not happen costs only a signature.
func (s *Server) handlePortalMcpSigningKeysRotate(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok || !s.requireMcpModule(w, r) {
		return
	}
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	err := s.Portal.RotateMcpSigningKey(r.Context(), token)
	if s.mcpMinter != nil && !errors.Is(err, portal.ErrPrincipalForbidden) {
		s.mcpMinter.forget()
	}
	if err != nil {
		writeMcpError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
