// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// notifyTimeout bounds one fan-out: the directory re-reads and the writes of
// the notifications onto the listen streams.
const notifyTimeout = 10 * time.Second

// listener is one open 2026-07-28 subscriptions/listen stream: its session,
// the principal, and the ids of the servers its endpoint reached when it was
// last resolved.
type listener struct {
	session   *mcp.ServerSession
	principal Principal
	slug      string
	serverIDs []string
}

// listenRegistry holds the open listen streams. In stateless mode each stream
// is its own HTTP request with its own *mcp.Server and *mcp.ServerSession, so
// a session's NotifyToolListChanged reaches exactly that stream.
type listenRegistry struct {
	mu      sync.Mutex
	streams map[*listener]struct{}
}

func newListenRegistry() *listenRegistry {
	return &listenRegistry{streams: map[*listener]struct{}{}}
}

func (r *listenRegistry) add(l *listener) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.streams[l] = struct{}{}
}

func (r *listenRegistry) remove(l *listener) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.streams, l)
}

func (r *listenRegistry) size() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.streams)
}

func (r *listenRegistry) snapshot() []*listener {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*listener, 0, len(r.streams))
	for l := range r.streams {
		out = append(out, l)
	}
	return out
}

// listenMiddleware registers the session of a subscriptions/listen request for
// as long as the SDK's handler runs (it parks until the stream ends). Only
// 2026-07-28 clients send that method; initialize-era clients get no live list
// changes (they see changes on their next tools/list).
func (g *Gateway) listenMiddleware(scope *requestScope) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			session, ok := req.GetSession().(*mcp.ServerSession)
			if method != "subscriptions/listen" || !ok {
				return next(ctx, method, req)
			}
			l := &listener{session: session, principal: scope.principal, slug: scope.slug, serverIDs: serverIDs(scope.servers)}
			g.listens.add(l)
			defer g.listens.remove(l)
			return next(ctx, method, req)
		}
	}
}

// NotifyChanged signals tools/list_changed to the open listen streams the
// change affects, asynchronously (it never blocks the caller on a slow
// stream). A stream is affected when the change is for all, names its token,
// or names a server in its effective set before or after the change (the set
// is re-read, so a newly linked server counts). A change of container servers
// also makes one refresh of their tool lists due (remote_cache.go).
func (g *Gateway) NotifyChanged(c Change) {
	if g.remote != nil && len(c.ServerIDs) > 0 {
		g.remote.changed(c.ServerIDs)
	}
	go g.fanOut(c)
}

// fanOut is NotifyChanged's synchronous body.
func (g *Gateway) fanOut(c Change) {
	ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
	defer cancel()
	for _, l := range g.listens.snapshot() {
		if !g.affected(ctx, l, c) {
			continue
		}
		if err := l.session.NotifyToolListChanged(ctx, nil); err != nil {
			g.logger().DebugContext(ctx, "mcp: tools/list_changed not delivered", "error", err, "principal", l.principal)
		}
	}
}

// affected decides whether c concerns l, re-reading l's effective set when a
// server change could add to it. A directory error counts as affected: a
// spurious list change only costs the client one tools/list.
func (g *Gateway) affected(ctx context.Context, l *listener, c Change) bool {
	switch {
	case c.All:
		return true
	case slices.Contains(c.TokenIDs, l.principal.Token.ID):
		g.refresh(ctx, l)
		return true
	case len(c.ServerIDs) == 0:
		return false
	}
	before := g.serverIDsOf(l)
	if intersects(before, c.ServerIDs) {
		g.refresh(ctx, l)
		return true
	}
	if !g.refresh(ctx, l) {
		return true
	}
	return intersects(g.serverIDsOf(l), c.ServerIDs)
}

// refresh re-reads l's effective set (narrowed to its slug on a single-server
// endpoint) and reports whether that worked.
func (g *Gateway) refresh(ctx context.Context, l *listener) bool {
	servers, err := g.effectiveServers(ctx, l.principal)
	if err != nil {
		g.logger().WarnContext(ctx, "mcp: re-reading a listen stream's effective set failed", "error", err, "principal", l.principal)
		return false
	}
	ids := make([]string, 0, len(servers))
	for _, s := range servers {
		if l.slug == "" || s.Slug == l.slug {
			ids = append(ids, s.ID)
		}
	}
	g.listens.mu.Lock()
	l.serverIDs = ids
	g.listens.mu.Unlock()
	return true
}

func (g *Gateway) serverIDsOf(l *listener) []string {
	g.listens.mu.Lock()
	defer g.listens.mu.Unlock()
	return slices.Clone(l.serverIDs)
}

func intersects(a, b []string) bool {
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}
