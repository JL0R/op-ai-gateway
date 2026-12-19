// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"reflect"
	"slices"
	"sync"
	"time"
)

// The list cache (spec §16.7). A container server's tools are listed from the
// container and kept per server: a request reads the cache and never lists the
// server for itself, so a cold start does not empty the list and an idle
// on_demand server is not started by every client that lists.
//
//   - A successful list is shown for ListTTL (10 min) and is not refreshed
//     while it is that fresh.
//   - A stale or missing list is refreshed by the next request, at most once
//     per ColdListEvery (10 min) per on_demand server, since a list can
//     cold-start the container (an always-on, pinned container only keeps a
//     30 s floor between attempts). A request never waits for the refresh of a
//     server that has a last known list: that list is served, also while the
//     refresh runs. A failed refresh leaves the server without tools until a
//     later one succeeds.
//   - A server never reached contributes no tools. Only a tools/list (and a
//     call to that very server) waits for first lists, once for all of them
//     with one overall deadline of remoteListWait, the refreshes running
//     concurrently; initialize, ping and calls to other servers never wait.
//   - A change of the server (NotifyChanged, e.g. enabling it) makes one
//     refresh due regardless of the throttle; for a server without identity
//     the gateway runs it at once.
//   - A per_user server lists from the instance of the user whose request
//     found the list due (the template instance); every user sees that list.
//     A service never starts it.

// listEntry is one server's cached list. running is non-nil while a refresh
// runs and is closed when it ends. alwaysOn is what the last route said about
// the container (pinned: listing cannot cold-start it).
type listEntry struct {
	tools     []Tool
	fetched   time.Time
	attempted time.Time
	due       bool
	alwaysOn  bool
	running   chan struct{}
}

type listCache struct {
	mu      sync.Mutex
	entries map[string]*listEntry
}

func newListCache() *listCache { return &listCache{entries: map[string]*listEntry{}} }

// entryLocked returns the entry of serverID, creating it. The caller holds mu.
func (c *listCache) entryLocked(serverID string) *listEntry {
	e := c.entries[serverID]
	if e == nil {
		e = &listEntry{}
		c.entries[serverID] = e
	}
	return e
}

// tools is the list to show for serverID at now: the last successful list
// while it is fresher than ttl, or while a refresh of it is running.
func (c *listCache) tools(serverID string, now time.Time, ttl time.Duration) []Tool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[serverID]
	if e == nil || e.fetched.IsZero() {
		return nil
	}
	if now.Sub(e.fetched) < ttl || e.running != nil {
		return slices.Clone(e.tools)
	}
	return nil
}

// known reports whether serverID was ever listed.
func (c *listCache) known(serverID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[serverID]
	return e != nil && !e.fetched.IsZero()
}

// setAlwaysOn records whether serverID's container runs regardless of
// requests.
func (c *listCache) setAlwaysOn(serverID string, on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entryLocked(serverID).alwaysOn = on
}

// markDue makes one refresh of serverID due regardless of the throttle.
func (c *listCache) markDue(serverID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entryLocked(serverID).due = true
}

// maybeRefresh starts a refresh of srv's list as p when the cached list is
// stale (or a change made one due) and the throttle allows it, and returns the
// channel of the refresh in flight; nil when none runs.
func (r *remote) maybeRefresh(ctx context.Context, p Principal, srv routing.McpServer, cs mcpconf.ContainerSettings) chan struct{} {
	now := r.g.now()
	c := r.lists
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entryLocked(srv.ID)
	if e.running != nil {
		return e.running
	}
	if !e.due {
		if !e.fetched.IsZero() && now.Sub(e.fetched) < r.o.ListTTL {
			return nil
		}
		every := r.o.ColdListEvery
		if e.alwaysOn {
			every = pinnedListRetry
		}
		if !e.attempted.IsZero() && now.Sub(e.attempted) < every {
			return nil
		}
	}
	if !canList(p, cs) {
		return nil
	}
	previous := listAttempt{at: e.attempted, due: e.due}
	e.attempted, e.due, e.running = now, false, make(chan struct{})
	go r.refresh(context.WithoutCancel(ctx), p, srv, cs, e, previous)
	return e.running
}

// listAttempt is the throttle state a refresh replaced, given back when the
// refresh never reached the router.
type listAttempt struct {
	at  time.Time
	due bool
}

// refresh lists srv as p and stores the result. A list that never reached the
// router (a refusal, missing credentials) gives the throttle and a due mark
// back. A changed list is announced to the open listen streams.
func (r *remote) refresh(ctx context.Context, p Principal, srv routing.McpServer, cs mcpconf.ContainerSettings, e *listEntry, previous listAttempt) {
	ctx, cancel := context.WithTimeout(ctx, remoteListTimeout)
	defer cancel()
	tools, contacted, err := r.list(ctx, p, srv, cs)
	c := r.lists
	c.mu.Lock()
	changed := false
	switch {
	case err == nil:
		changed = e.fetched.IsZero() || !reflect.DeepEqual(e.tools, tools)
		e.tools, e.fetched = tools, r.g.now()
	case !contacted:
		e.attempted = previous.at
		e.due = e.due || previous.due
	}
	close(e.running)
	e.running = nil
	c.mu.Unlock()
	if err != nil {
		r.g.logger().WarnContext(ctx, "mcp: listing a container server's tools failed", "code", "mcp.tools_unavailable", "server_id", srv.ID, "error", err)
	}
	if changed {
		go r.g.fanOut(Change{ServerIDs: []string{srv.ID}})
	}
}

// changed handles a change of the servers ids: one refresh of each becomes
// due, and an enabled container server without identity is listed at once
// (one that needs a principal is listed by the next request).
func (r *remote) changed(ids []string) {
	for _, id := range ids {
		r.lists.markDue(id)
	}
	if r.o.Lookup == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
		defer cancel()
		for _, id := range ids {
			srv, err := r.o.Lookup(ctx, id)
			if err != nil || !srv.Enabled || srv.Kind != mcpconf.KindContainer {
				continue
			}
			cs, err := containerSettings(srv)
			if err != nil || cs.Identity != mcpconf.IdentityNone {
				continue
			}
			r.maybeRefresh(ctx, Principal{}, srv, cs)
		}
	}()
}
