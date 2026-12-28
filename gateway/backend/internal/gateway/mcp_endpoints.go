// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/websearch"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"time"
)

const (
	// mcpSourceHeaderName marks a request the built-in MCP image tools make on
	// the loopback. With the internal secret it sets the usage row's session
	// source to "mcp" (session_extract.go), which takes the row out of the
	// compare chain, so only requests that are MCP tool calls may carry it. It
	// is removed from every request without the secret.
	mcpSourceHeaderName = "X-OP-MCP-Source"
	// mcpRecheckEvery is how often an open /mcp request re-resolves its token,
	// the module switch and its effective server set.
	mcpRecheckEvery = 60 * time.Second
	// mcpStreamIdleTimeout bounds one blocked write to the client; the 30 s main
	// write deadline is lifted for /mcp and re-armed per write with this.
	mcpStreamIdleTimeout = 5 * time.Minute

	mcpPath = "/mcp"
)

// newMCPGateway builds the MCP core over the portal and the routing store,
// with container servers when remote is set. It is nil without a portal, which
// leaves /mcp answering 404. The server info (and the client info towards
// container servers) carries websearch.DefaultVersion, the stand-in the
// gateway uses wherever it names its own version, since it carries no build
// version. keep, when set, keeps an agent session's binary tool results in its
// chat (Server.keepAgentToolFile).
func newMCPGateway(dir mcpgw.Directory, calls mcpgw.CallStore, builtins map[string]mcpgw.Builtin, bodyLimit int64, now func() time.Time, remote *mcpgw.RemoteOptions, approval mcpgw.ApprovalFunc, keep mcpgw.KeepFileFunc) *mcpgw.Gateway {
	if dir == nil || calls == nil {
		return nil
	}
	g, err := mcpgw.New(mcpgw.Options{
		Directory:           dir,
		Calls:               calls,
		Builtins:            builtins,
		Version:             websearch.DefaultVersion,
		MaxRequestBodyBytes: bodyLimit,
		Now:                 now,
		Settings:            mcpServerSettings,
		Remote:              remote,
		Approval:            approval,
		KeepFile:            keep,
	})
	if err != nil {
		slog.Error("mcp: building the gateway failed", "error", err)
		return nil
	}
	return g
}

// mcpServerSettings is a server's calls-per-minute limit and approval setting
// as the core's Options.Settings wants them; a document that does not parse
// leaves the core's default.
func mcpServerSettings(srv routing.McpServer) (int, string) {
	v, err := mcpconf.ParseSettings(srv.Kind, srv.Settings)
	if err != nil {
		return 0, ""
	}
	switch s := v.(type) {
	case mcpconf.WebSearchSettings:
		return s.CallsPerMinute, s.Approval
	case mcpconf.ImagesSettings:
		return s.CallsPerMinute, s.Approval
	case mcpconf.FilesSettings:
		return s.CallsPerMinute, s.Approval
	case mcpconf.ContainerSettings:
		return s.CallsPerMinute, s.Approval
	}
	return 0, ""
}

// NotifyMcpChanged tells the open 2026-07-28 listen streams that the tool list
// of the servers or tokens in c changed (the portal's change hook).
func (s *Server) NotifyMcpChanged(c portal.McpChange) {
	if s.mcp == nil {
		return
	}
	s.mcp.NotifyChanged(mcpgw.Change{ServerIDs: c.ServerIDs, TokenIDs: c.TokenIDs, All: c.All})
}

func writeMCPNotFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, apierror.Response("mcp.not_found", "MCP server not found", ""))
}

// handleMCP serves /mcp and /mcp/<slug> on the public listener: module switch
// (404), bearer-only authentication (401), scope (403), mcp_access (403), then
// the core under lifted write deadlines and a periodic re-check.
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.mcp == nil || s.mcpDirectory == nil {
		writeMCPNotFound(w)
		return
	}
	enabled, err := s.mcpDirectory.McpModuleEnabled(ctx)
	switch {
	case err != nil:
		slog.ErrorContext(ctx, "mcp: reading the module switch failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, apierror.Response("mcp.internal_error", "internal error", ""))
		return
	case !enabled:
		writeMCPNotFound(w)
		return
	}
	header := r.Header.Get("Authorization")
	slug := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, mcpPath), "/")
	token, oauth, err := s.resolveMCPBearer(ctx, r, header, slug, false)
	switch {
	case errors.Is(err, auth.ErrBearerRefused):
		s.writeMCPUnauthorized(w, slug)
		return
	case err != nil:
		slog.ErrorContext(ctx, "mcp: resolving an OAuth token failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, apierror.Response("mcp.internal_error", "internal error", ""))
		return
	}
	if !hasAnyScope(token, containerProxyScopes) {
		writeJSON(w, http.StatusForbidden, apierror.Response("auth.insufficient_scope", "insufficient scope", ""))
		return
	}
	if token.EffectiveMcpAccess() == auth.McpAccessNone {
		writeJSON(w, http.StatusForbidden, apierror.Response("mcp.access_none", "this token has no MCP access", ""))
		return
	}

	liftInferenceDeadlines(w)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go s.recheckMCPStream(ctx, r, token, header, slug, cancel)

	p := mcpgw.Principal{Token: token, Bearer: header}
	if oauth.GrantID != "" {
		// An OAuth access token acts as its parent token; it is never handed on
		// (the principal's bearer is only forwarded for service tokens).
		p.Bearer, p.OAuthClientID, p.OAuthGrantID = "", oauth.ClientID, oauth.GrantID
	}
	ctx = mcpgw.WithPrincipal(ctx, p)
	// An agent session's run token is a call inside the session's chat. When the
	// chat cannot be established (session gone, another user's, unreadable) the
	// call proceeds without one, as an external client's does: its binary
	// results then reach it inline instead of as chat references.
	chatID, err := s.agentSessionChat(ctx, token)
	switch {
	case err == nil && chatID != "":
		ctx = mcpgw.WithChatID(ctx, chatID)
	case err != nil && !errors.Is(err, areas.ErrNotFound):
		slog.DebugContext(ctx, "mcp: the agent session's chat could not be looked up; the call runs outside it",
			"agent_session_id", token.AgentSessionID, "error", err)
	}
	r = r.WithContext(ctx)
	s.mcp.Handler().ServeHTTP(newMCPDeadlineWriter(w, mcpStreamIdleTimeout), r)
}

// recheckMCPStream re-checks an open /mcp request every mcpRecheckInterval:
// the bearer must still resolve to the admitted token with a usable scope and
// MCP access, the module must be on, and the effective server set must still
// hold: /mcp/<slug> ends when the slug left it, /mcp ends when it became empty
// and is told tools/list_changed when it merely changed (an /mcp stream whose
// set was empty from the start stays open and is told when it fills). Any failure, a read error
// included, ends the request (fail closed; a client reconnects). It returns
// when ctx ends.
func (s *Server) recheckMCPStream(ctx context.Context, r *http.Request, admitted auth.Token, header, slug string, end func()) {
	every := s.mcpRecheckInterval
	if every <= 0 {
		every = mcpRecheckEvery
	}
	known, haveKnown := s.initialMCPSet(ctx, admitted, slug)
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		token, set, reason := s.mcpStreamCheck(ctx, r, admitted, header, slug, haveKnown && len(known) > 0)
		if ctx.Err() != nil {
			return
		}
		if reason != "" {
			slog.InfoContext(ctx, "mcp stream closed", "reason", reason, "token_id", admitted.ID)
			end()
			return
		}
		if slug == "" {
			s.notifyMCPSetChanged(token, known, haveKnown, set)
			known, haveKnown = set, true
		}
	}
}

// initialMCPSet is the effective set an /mcp stream starts from (have is false
// when it cannot be read); a /mcp/<slug> stream tracks no set.
func (s *Server) initialMCPSet(ctx context.Context, admitted auth.Token, slug string) (set []mcpEntry, have bool) {
	if slug != "" {
		return nil, false
	}
	set, err := s.mcpEffectiveSet(ctx, admitted)
	if err != nil {
		return nil, false
	}
	return set, true
}

// mcpStreamCheck is one re-check of an open /mcp request: the freshly resolved
// token, its effective set, and the reason the request must end ("" while it
// may stay open). wasNonEmpty says the /mcp stream's last known set had
// servers.
func (s *Server) mcpStreamCheck(ctx context.Context, r *http.Request, admitted auth.Token, header, slug string, wasNonEmpty bool) (auth.Token, []mcpEntry, string) {
	token, reason := s.mcpRefusal(ctx, r, admitted, header, slug)
	if reason != "" {
		return token, nil, reason
	}
	set, err := s.mcpEffectiveSet(ctx, token)
	if err != nil {
		return token, nil, "grant_check_failed"
	}
	return token, set, mcpSetRefusal(slug, set, wasNonEmpty)
}

// notifyMCPSetChanged tells an /mcp stream tools/list_changed when its
// effective set differs from the last known one.
func (s *Server) notifyMCPSetChanged(token auth.Token, known []mcpEntry, haveKnown bool, set []mcpEntry) {
	if haveKnown && !slices.Equal(known, set) {
		s.mcp.NotifyChanged(mcpgw.Change{TokenIDs: []string{token.ID}})
	}
}

// mcpRefusal is "" while the credential and the module still allow the stream,
// else the reason it must end; it returns the freshly resolved token.
func (s *Server) mcpRefusal(ctx context.Context, r *http.Request, admitted auth.Token, header, slug string) (auth.Token, string) {
	token, _, err := s.resolveMCPBearer(ctx, r, header, slug, true)
	switch {
	case errors.Is(err, auth.ErrBearerRefused):
		return auth.Token{}, "token_revoked"
	case err != nil:
		return auth.Token{}, "grant_check_failed"
	}
	if token.ID != admitted.ID || !hasAnyScope(token, containerProxyScopes) {
		return auth.Token{}, "token_revoked"
	}
	if token.EffectiveMcpAccess() == auth.McpAccessNone {
		return auth.Token{}, "access_none"
	}
	switch on, err := s.mcpDirectory.McpModuleEnabled(ctx); {
	case err != nil:
		return auth.Token{}, "module_check_failed"
	case !on:
		return auth.Token{}, "module_disabled"
	}
	return token, ""
}

// resolveMCPBearer resolves the Authorization header of a /mcp request: an
// OAuth access token (opmcp_at_) through the portal for the request's resource,
// a run token (opagt_) as its parent token, anything else as an API token (recheck: without recording the use, telling a
// refusal from a failed read). A credential that does not authenticate is
// auth.ErrBearerRefused. This is the only place an OAuth access token is
// resolved: on every other route it is an unknown bearer.
func (s *Server) resolveMCPBearer(ctx context.Context, r *http.Request, header, slug string, recheck bool) (auth.Token, portal.OAuthContext, error) {
	if secret, ok := auth.ExtractBearerSecret(header); ok && strings.HasPrefix(secret, portal.OAuthAccessTokenPrefix) {
		resource, ok := s.mcpResource(slug)
		if !ok || s.Portal == nil {
			return auth.Token{}, portal.OAuthContext{}, auth.ErrBearerRefused
		}
		return s.Portal.ResolveOAuthAccessToken(ctx, secret, resource)
	}
	if s.Tokens == nil {
		return auth.Token{}, portal.OAuthContext{}, auth.ErrBearerRefused
	}
	// A run token acts as its parent token on /mcp*; resolveRunBearer reads
	// everything live (so a re-check ends the stream as soon as the session or
	// the parent is gone) and applies the address binding.
	if token, handled, err := s.resolveRunBearer(ctx, r, header); handled {
		return token, portal.OAuthContext{}, err
	}
	if rechecker, ok := s.Tokens.(auth.BearerRechecker); ok && recheck {
		token, err := rechecker.RecheckBearer(ctx, header)
		return token, portal.OAuthContext{}, err
	}
	token, ok := s.Tokens.LookupBearer(header)
	if !ok {
		return auth.Token{}, portal.OAuthContext{}, auth.ErrBearerRefused
	}
	return token, portal.OAuthContext{}, nil
}

// mcpResource is the canonical resource URI of a request to /mcp (slug "") or
// /mcp/<slug> under the configured public base URL; false without one.
func (s *Server) mcpResource(slug string) (string, bool) {
	base, ok := mcpconf.PublicBaseURL(s.PublicURL)
	if !ok {
		return "", false
	}
	if slug == "" {
		return base + mcpPath, true
	}
	return base + mcpPath + "/" + slug, true
}

// mcpHeaderSlug reports whether slug may be written into a header value: the
// slug alphabet only (2 to 32 lowercase letters, digits or hyphens).
func mcpHeaderSlug(slug string) bool {
	if len(slug) < 2 || len(slug) > 32 {
		return false
	}
	for _, r := range slug {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

// writeMCPUnauthorized answers 401 on /mcp*. With a public base URL the
// challenge names the RFC 9728 protected-resource metadata (per server for
// /mcp/<slug>) and the mcp scope, which starts an MCP client's OAuth login;
// without one the OAuth endpoints answer 409, so it keeps the plain realm.
func (s *Server) writeMCPUnauthorized(w http.ResponseWriter, slug string) {
	challenge := `Bearer realm="op-ai-gateway"`
	if base, ok := mcpconf.PublicBaseURL(s.PublicURL); ok {
		meta := base + pathOAuthProtectedResource
		if slug != "" && mcpHeaderSlug(slug) {
			meta += mcpPath + "/" + slug
		}
		challenge = `Bearer resource_metadata="` + meta + `", scope="mcp"`
	}
	w.Header().Set("WWW-Authenticate", challenge)
	writeJSON(w, http.StatusUnauthorized, apierror.Response("auth.invalid_token", "invalid bearer token", ""))
}

// mcpEntry is one enabled server of a principal's effective set.
type mcpEntry struct{ ID, Slug string }

// mcpSetRefusal checks the effective set against the endpoint: a slug
// endpoint needs its slug in the set; the aggregate endpoint ends when its set
// became empty (hadServers: the last known set was not). An aggregate stream
// whose set was already empty (mcp_access all before the first grant) stays
// open, so it hears tools/list_changed when its first server is linked.
func mcpSetRefusal(slug string, set []mcpEntry, hadServers bool) string {
	switch {
	case slug != "" && !slices.ContainsFunc(set, func(e mcpEntry) bool { return e.Slug == slug }):
		return "grant_revoked"
	case slug == "" && len(set) == 0 && hadServers:
		return "grant_revoked"
	}
	return ""
}

// mcpEffectiveSet is token's enabled effective servers, sorted by id.
func (s *Server) mcpEffectiveSet(ctx context.Context, token auth.Token) ([]mcpEntry, error) {
	servers, err := s.mcpDirectory.McpEffectiveServers(ctx, token, false)
	if err != nil {
		return nil, err
	}
	out := make([]mcpEntry, 0, len(servers))
	for _, srv := range servers {
		if srv.Enabled {
			out = append(out, mcpEntry{ID: srv.ID, Slug: srv.Slug})
		}
	}
	slices.SortFunc(out, func(a, b mcpEntry) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// mcpDeadlineWriter re-arms the write deadline before every write and flush, so
// a stream with a stalled reader ends after the idle timeout while an idle but
// healthy stream is not cut by a deadline set earlier.
type mcpDeadlineWriter struct {
	http.ResponseWriter
	rc   *http.ResponseController
	idle time.Duration
}

func newMCPDeadlineWriter(w http.ResponseWriter, idle time.Duration) *mcpDeadlineWriter {
	return &mcpDeadlineWriter{ResponseWriter: w, rc: http.NewResponseController(w), idle: idle}
}

func (w *mcpDeadlineWriter) arm() { _ = w.rc.SetWriteDeadline(time.Now().Add(w.idle)) }

func (w *mcpDeadlineWriter) Write(b []byte) (int, error) {
	w.arm()
	return w.ResponseWriter.Write(b)
}

func (w *mcpDeadlineWriter) Flush() {
	w.arm()
	_ = w.rc.Flush()
}

func (w *mcpDeadlineWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
