// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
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
// leaves /mcp answering 404.
func newMCPGateway(dir mcpgw.Directory, calls mcpgw.CallStore, builtins map[string]mcpgw.Builtin, bodyLimit int64, now func() time.Time, remote *mcpgw.RemoteOptions) *mcpgw.Gateway {
	if dir == nil || calls == nil {
		return nil
	}
	g, err := mcpgw.New(mcpgw.Options{
		Directory:           dir,
		Calls:               calls,
		Builtins:            builtins,
		MaxRequestBodyBytes: bodyLimit,
		Now:                 now,
		Settings:            mcpServerSettings,
		Remote:              remote,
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
	var token auth.Token
	ok := false
	if s.Tokens != nil {
		token, ok = s.Tokens.LookupBearer(header)
	}
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="op-ai-gateway"`)
		writeJSON(w, http.StatusUnauthorized, apierror.Response("auth.invalid_token", "invalid bearer token", ""))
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
	slug := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, mcpPath), "/")
	go s.recheckMCPStream(ctx, token, header, slug, cancel)

	r = r.WithContext(mcpgw.WithPrincipal(ctx, mcpgw.Principal{Token: token, Bearer: header}))
	s.mcp.Handler().ServeHTTP(newMCPDeadlineWriter(w, mcpStreamIdleTimeout), r)
}

// recheckMCPStream re-checks an open /mcp request every mcpRecheckInterval:
// the bearer must still resolve to the admitted token with a usable scope and
// MCP access, the module must be on, and the effective server set must still
// hold: /mcp/<slug> ends when the slug left it, /mcp ends when it is empty and
// is told tools/list_changed when it merely changed. Any failure, a read error
// included, ends the request (fail closed; a client reconnects). It returns
// when ctx ends.
func (s *Server) recheckMCPStream(ctx context.Context, admitted auth.Token, header, slug string, end func()) {
	every := s.mcpRecheckInterval
	if every <= 0 {
		every = mcpRecheckEvery
	}
	var known []mcpEntry
	haveKnown := false
	if slug == "" {
		if set, err := s.mcpEffectiveSet(ctx, admitted); err == nil {
			known, haveKnown = set, true
		}
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		token, reason := s.mcpRefusal(ctx, admitted, header)
		var set []mcpEntry
		if reason == "" {
			var err error
			if set, err = s.mcpEffectiveSet(ctx, token); err != nil {
				reason = "grant_check_failed"
			} else {
				reason = mcpSetRefusal(slug, set)
			}
		}
		if ctx.Err() != nil {
			return
		}
		if reason != "" {
			slog.InfoContext(ctx, "mcp stream closed", "reason", reason, "token_id", admitted.ID)
			end()
			return
		}
		if slug == "" {
			if haveKnown && !slices.Equal(known, set) {
				s.mcp.NotifyChanged(mcpgw.Change{TokenIDs: []string{token.ID}})
			}
			known, haveKnown = set, true
		}
	}
}

// mcpRefusal is "" while the credential and the module still allow the stream,
// else the reason it must end; it returns the freshly resolved token.
func (s *Server) mcpRefusal(ctx context.Context, admitted auth.Token, header string) (auth.Token, string) {
	if s.Tokens == nil {
		return auth.Token{}, "token_revoked"
	}
	var token auth.Token
	if rechecker, ok := s.Tokens.(auth.BearerRechecker); ok {
		var err error
		token, err = rechecker.RecheckBearer(ctx, header)
		switch {
		case errors.Is(err, auth.ErrBearerRefused):
			return auth.Token{}, "token_revoked"
		case err != nil:
			return auth.Token{}, "grant_check_failed"
		}
	} else {
		var ok bool
		if token, ok = s.Tokens.LookupBearer(header); !ok {
			return auth.Token{}, "token_revoked"
		}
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

// mcpEntry is one enabled server of a principal's effective set.
type mcpEntry struct{ ID, Slug string }

// mcpSetRefusal checks the effective set against the endpoint: a slug
// endpoint needs its slug in the set, the aggregate endpoint a non-empty set.
func mcpSetRefusal(slug string, set []mcpEntry) string {
	switch {
	case slug != "" && !slices.ContainsFunc(set, func(e mcpEntry) bool { return e.Slug == slug }):
		return "grant_revoked"
	case slug == "" && len(set) == 0:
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
