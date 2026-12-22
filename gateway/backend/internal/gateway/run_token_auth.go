// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"log/slog"
	"net/http"
	"net/netip"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"path"
	"strings"
	"sync"
	"time"
)

// reasonRunTokenAddressMismatch is the reason the log records when a run token
// was presented from an address its workload server's agent does not connect
// from (spec 5.2).
const reasonRunTokenAddressMismatch = "run_token_address_mismatch"

// runTokenPathPrefixes are the only places a run token (opagt_...) resolves:
// the inference routes, the MCP endpoints, the vault endpoints and the git and
// HTTP brokers. Everywhere else it is an unknown bearer. A prefix ending in a
// slash matches that subtree; "/mcp" matches itself and /mcp/<slug>.
var runTokenPathPrefixes = []string{"/v1/", "/mcp", "/vault/v1/", "/git/", "/broker/"}

// runTokenPathAllowed reports whether a run token may authenticate a request
// for urlPath. The path is cleaned first, so no spelling of a forbidden route
// (dot segments, doubled slashes) reaches an allowed prefix.
func runTokenPathAllowed(urlPath string) bool {
	if !strings.HasPrefix(urlPath, "/") {
		return false
	}
	clean := path.Clean(urlPath)
	for _, p := range runTokenPathPrefixes {
		switch {
		case p == "/mcp":
			if clean == p || strings.HasPrefix(clean, p+"/") {
				return true
			}
		case strings.HasPrefix(clean, p):
			return true
		}
	}
	return false
}

// resolveRunBearer is the one place a run token is resolved: every route that
// accepts one (authenticateCredential, the /mcp bearer, the realtime recheck)
// passes through it, and no other bearer lookup knows run tokens, so a route
// that does not call it cannot accept one. handled says the header carried a
// run token; err is then auth.ErrBearerRefused for every refusal (the caller
// answers it exactly like an unknown bearer) or a failed read, which the
// callers also treat as a refusal. Nothing is cached: the principal, the
// session and the module are read again on every call.
//
// Order matters for what a refusal reveals: the path gate comes before any
// read, so a run token on a forbidden route costs what an unknown bearer
// costs, and the address binding comes last, after the token is known good.
func (s *Server) resolveRunBearer(ctx context.Context, r *http.Request, header string) (tok auth.Token, handled bool, err error) {
	tok, _, handled, err = s.resolveRunBearerContext(ctx, r, header)
	return tok, handled, err
}

// resolveRunBearerContext is resolveRunBearer that also returns the RunContext
// of the session, for the routes that act on the session itself (the vault
// release). The context is the zero value unless handled and err is nil.
func (s *Server) resolveRunBearerContext(ctx context.Context, r *http.Request, header string) (tok auth.Token, rc portal.RunContext, handled bool, err error) {
	secret, ok := auth.ExtractBearerSecret(header)
	if !ok || !strings.HasPrefix(secret, portal.RunTokenPrefix) {
		return auth.Token{}, portal.RunContext{}, false, nil
	}
	if r == nil || r.URL == nil || !runTokenPathAllowed(r.URL.Path) || s.Portal == nil {
		return auth.Token{}, portal.RunContext{}, true, auth.ErrBearerRefused
	}
	tok, rc, err = s.Portal.ResolveRunToken(ctx, secret)
	if err != nil {
		return auth.Token{}, portal.RunContext{}, true, err
	}
	if !s.runTokenAllowed(r, rc) {
		return auth.Token{}, portal.RunContext{}, true, auth.ErrBearerRefused
	}
	return tok, rc, true, nil
}

// runTokenAllowed applies the address binding of spec 5.2: with the template's
// bind_run_token_address on, a run token is accepted only from an address its
// workload server's ServerAgent connects from (its current stream connection
// and any seen in the last 10 minutes), the client address being resolved like
// the access log's, trusted proxies included. A request from anywhere else is
// logged with the reason run_token_address_mismatch (never the token) and
// refused. With the switch off, any address is fine.
func (s *Server) runTokenAllowed(r *http.Request, rc portal.RunContext) bool {
	if !rc.BindAddress {
		return true
	}
	if ip, err := netip.ParseAddr(clientIP(r, s.trustedProxyHops)); err == nil {
		ip = ip.Unmap()
		for _, a := range s.AgentStreams.RecentAddrs(rc.ServerID) {
			if a == ip {
				return true
			}
		}
	}
	runTokenMismatchLog.log(r.Context(), rc.SessionID, r.URL.Path)
	return false
}

// runTokenMismatchLog throttles the address-mismatch log line to one per
// session per minute, so a leaked token replayed in a loop cannot evict the
// log ring. The line carries the session id, the path and the reason only.
var runTokenMismatchLog = &mismatchLogThrottle{last: map[string]time.Time{}}

type mismatchLogThrottle struct {
	mu   sync.Mutex
	last map[string]time.Time
}

const (
	mismatchLogEvery = time.Minute
	mismatchLogMax   = 1024
)

func (t *mismatchLogThrottle) log(ctx context.Context, sessionID, urlPath string) {
	now := time.Now()
	t.mu.Lock()
	if at, ok := t.last[sessionID]; ok && now.Sub(at) < mismatchLogEvery {
		t.mu.Unlock()
		return
	}
	if len(t.last) >= mismatchLogMax {
		for k, at := range t.last {
			if now.Sub(at) >= mismatchLogEvery {
				delete(t.last, k)
			}
		}
		if len(t.last) >= mismatchLogMax {
			clear(t.last)
		}
	}
	t.last[sessionID] = now
	t.mu.Unlock()
	slog.WarnContext(ctx, "run token refused", "reason", reasonRunTokenAddressMismatch, "session_id", sessionID, "path", urlPath)
}
