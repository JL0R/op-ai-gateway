// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The list cache (MCP Gateway §14.5). A container server's tools, prompts, resources
// and resource templates are listed from the container together, in one
// refresh, and kept per server under the same rules: a request reads the cache and never lists the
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
//   - A prompt, resource or template list that cannot be made (the container
//     does not offer the feature, or the call fails) keeps the previous one
//     and never fails the refresh; only the tool list decides success.
//   - A server never reached contributes no tools. Only the list calls
//     (tools, prompts, resources, resource templates) and a call to that very
//     server (tools/call, prompts/get, resources/read, completion/complete)
//     wait for first lists, once for all of them
//     with one overall deadline of remoteListWait, the refreshes running
//     concurrently; initialize, ping and calls to other servers never wait.
//   - A change of the server (NotifyChanged, e.g. enabling it) makes one
//     refresh due regardless of the throttle; for a server without identity
//     the gateway runs it at once.
//   - A per_user server lists from the instance of the user whose request
//     found the list due (the template instance); every user sees that tool
//     list. A service never starts it.
//   - Only the tool list is shared like that. The prompts, resources and
//     resource templates of a per_user or jwt server can be the principal's
//     own data (a user's repositories, mails, files), so they are kept per
//     server and principal (featureKey), each entry under the same rules: a
//     refresh as p fills p's entry along with the tools, and a request that
//     wants those lists (prompts/list, resources/list,
//     resources/templates/list, or a get, read or complete on the server)
//     refreshes p's own entry when it is due. Until it is known, p is shown
//     the capabilities the template instance advertised and empty lists.

// remoteLists is what one refresh of a container server brings: its tools and,
// where it offers them, its prompts, resources and resource templates (in the
// SDK's form, under the container's own names and URIs; the aggregate
// endpoint prefixes them per request, never in the cache).
type remoteLists struct {
	tools     []Tool
	prompts   []*mcp.Prompt
	resources []*mcp.Resource
	templates []*mcp.ResourceTemplate
	// completions: the container offers completions (true when it does not say).
	completions bool
	// offersPrompts and offersResources: the container advertises prompts or
	// resources (true when it does not say). They decide the capabilities a
	// principal sees before its own per-principal lists are known.
	offersPrompts   bool
	offersResources bool
}

func (l remoteLists) clone() remoteLists {
	return remoteLists{
		tools: slices.Clone(l.tools), prompts: slices.Clone(l.prompts),
		resources: slices.Clone(l.resources), templates: slices.Clone(l.templates),
		completions: l.completions, offersPrompts: l.offersPrompts, offersResources: l.offersResources,
	}
}

// features is l with its tools, capabilities and flags dropped: what a
// per-principal entry keeps.
func (l remoteLists) features() remoteLists {
	return remoteLists{prompts: l.prompts, resources: l.resources, templates: l.templates}
}

// withoutFeatures is l with its prompts, resources and templates dropped: what
// the shared entry of a per_user or jwt server keeps.
func (l remoteLists) withoutFeatures() remoteLists {
	l.prompts, l.resources, l.templates = nil, nil, nil
	return l
}

// perPrincipalFeatures reports whether a server's prompt, resource and
// template lists are kept per principal: a per_user server lists from the
// user's own instance and a jwt server knows who asks, so either may list
// each principal's own data.
func perPrincipalFeatures(cs mcpconf.ContainerSettings) bool {
	return cs.Identity == mcpconf.IdentityPerUser || cs.Identity == mcpconf.IdentityJWT
}

// featureKey is the cache key of srv's prompt, resource and template lists
// as p sees them: the server's own entry where they are the same for
// everyone, the server and the principal for a per_user or jwt server.
func featureKey(p Principal, srv routing.McpServer, cs mcpconf.ContainerSettings) string {
	if !perPrincipalFeatures(cs) {
		return srv.ID
	}
	return srv.ID + "|" + p.Key()
}

// listEntry is one server's cached list. running is non-nil while a refresh
// runs and is closed when it ends. alwaysOn is what the last route said about
// the container (pinned: listing cannot cold-start it).
type listEntry struct {
	lists     remoteLists
	fetched   time.Time
	attempted time.Time
	due       bool
	// tried: a refresh reached the router once (whatever its result).
	tried    bool
	alwaysOn bool
	running  chan struct{}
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

// lists is the lists to show for serverID at now: the last successful ones
// while they are fresher than ttl, or while a refresh of them is running.
func (c *listCache) lists(serverID string, now time.Time, ttl time.Duration) remoteLists {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[serverID]
	if e == nil || e.fetched.IsZero() {
		return remoteLists{}
	}
	if now.Sub(e.fetched) < ttl || e.running != nil {
		return e.lists.clone()
	}
	return remoteLists{}
}

// tools is the tool list of lists.
func (c *listCache) tools(serverID string, now time.Time, ttl time.Duration) []Tool {
	return c.lists(serverID, now, ttl).tools
}

// known reports whether serverID was ever listed.
func (c *listCache) known(serverID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[serverID]
	return e != nil && !e.fetched.IsZero()
}

// settled reports whether a refresh of serverID ever reached the router, so
// that its capabilities are no longer a guess.
func (c *listCache) settled(serverID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[serverID]
	return e != nil && (e.tried || !e.fetched.IsZero())
}

// setAlwaysOn records whether serverID's container runs regardless of
// requests.
func (c *listCache) setAlwaysOn(serverID string, on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entryLocked(serverID).alwaysOn = on
}

// markDue makes one refresh of serverID due regardless of the throttle, for
// its shared entry and every per-principal one.
func (c *listCache) markDue(serverID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entryLocked(serverID).due = true
	for key, e := range c.entries {
		if strings.HasPrefix(key, serverID+"|") {
			e.due = true
		}
	}
}

// pending is the refresh of key in flight, nil when none runs.
func (c *listCache) pending(key string) chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[key]; e != nil {
		return e.running
	}
	return nil
}

// maybeRefresh starts a refresh of srv's lists as p when the cached tool list
// is stale (or a change made one due) and the throttle allows it. features
// says the request wants p's prompt, resource and template lists: for a
// per_user or jwt server their per-principal entry is then refreshed as p
// when it is due, even while the tool list is fresh. A refresh as p always
// fills p's own entry too, when no other refresh of it runs. Callers that
// wait find the refreshes in flight with listCache.pending.
func (r *remote) maybeRefresh(ctx context.Context, p Principal, srv routing.McpServer, cs mcpconf.ContainerSettings, features bool) {
	if !canList(p, cs) {
		return
	}
	now := r.g.now()
	c := r.lists
	c.mu.Lock()
	defer c.mu.Unlock()
	shared := c.entryLocked(srv.ID)
	var own *listEntry
	if perPrincipalFeatures(cs) {
		own = c.entryLocked(featureKey(p, srv, cs))
	}
	sharedDue := r.dueLocked(shared, now, shared.alwaysOn)
	ownDue := features && own != nil && r.dueLocked(own, now, shared.alwaysOn) && mayOfferFeatures(shared)
	if !sharedDue && !ownDue {
		return
	}
	job := &refreshJob{done: make(chan struct{}), perPrincipal: own != nil}
	claim := func(e *listEntry) listAttempt {
		previous := listAttempt{at: e.attempted, due: e.due}
		e.attempted, e.due, e.running = now, false, job.done
		return previous
	}
	if sharedDue {
		job.shared, job.prevShared = shared, claim(shared)
	}
	if own != nil && own.running == nil {
		job.own, job.prevOwn = own, claim(own)
	}
	go r.refresh(context.WithoutCancel(ctx), p, srv, cs, job)
}

// dueLocked reports whether e may be refreshed at now: no refresh of it runs,
// and a change made one due, or its list is stale and the throttle allows a
// new attempt (ColdListEvery, or pinnedListRetry for an always-on container).
// The caller holds the cache lock.
func (r *remote) dueLocked(e *listEntry, now time.Time, alwaysOn bool) bool {
	if e.running != nil {
		return false
	}
	if e.due {
		return true
	}
	if !e.fetched.IsZero() && now.Sub(e.fetched) < r.o.ListTTL {
		return false
	}
	every := r.o.ColdListEvery
	if alwaysOn {
		every = pinnedListRetry
	}
	return e.attempted.IsZero() || now.Sub(e.attempted) >= every
}

// mayOfferFeatures reports whether a server whose shared entry is e may offer
// prompts or resources: it was never listed, or its container advertised one
// of them.
func mayOfferFeatures(e *listEntry) bool {
	return e.fetched.IsZero() || e.lists.offersPrompts || e.lists.offersResources
}

// refreshJob is one refresh: the shared entry and the principal's own entry
// it claimed (either may be nil), the throttle state each replaced, and the
// channel closed when it ends. perPrincipal says the server keeps its
// prompts, resources and templates per principal.
type refreshJob struct {
	shared, own         *listEntry
	prevShared, prevOwn listAttempt
	perPrincipal        bool
	done                chan struct{}
}

// listAttempt is the throttle state a refresh replaced, given back when the
// refresh never reached the router.
type listAttempt struct {
	at  time.Time
	due bool
}

// refresh lists srv as p and stores the result in the entries job claimed: the
// tools (and, for a server without identity, everything) in the shared entry,
// the prompts, resources and templates of a per_user or jwt server in p's own
// entry. A list that never reached the router (a refusal, missing
// credentials) gives the throttle and a due mark back. A changed tool list is
// announced to the open listen streams.
func (r *remote) refresh(ctx context.Context, p Principal, srv routing.McpServer, cs mcpconf.ContainerSettings, job *refreshJob) {
	ctx, cancel := context.WithTimeout(ctx, remoteListTimeout)
	defer cancel()
	c := r.lists
	c.mu.Lock()
	var previous remoteLists
	switch {
	case job.own != nil:
		previous = job.own.lists
	case !job.perPrincipal:
		previous = job.shared.lists
	}
	c.mu.Unlock()
	lists, contacted, err := r.list(ctx, p, srv, cs, previous)
	now := r.g.now()
	c.mu.Lock()
	changed := false
	settle := func(e *listEntry, prev listAttempt, stored remoteLists) {
		e.tried = e.tried || contacted
		switch {
		case err == nil:
			e.lists, e.fetched = stored, now
		case !contacted:
			e.attempted = prev.at
			e.due = e.due || prev.due
		}
		e.running = nil
	}
	if e := job.shared; e != nil {
		stored := lists
		if job.perPrincipal {
			stored = lists.withoutFeatures()
		}
		changed = err == nil && (e.fetched.IsZero() || !reflect.DeepEqual(e.lists.tools, lists.tools))
		settle(e, job.prevShared, stored)
	}
	if e := job.own; e != nil {
		settle(e, job.prevOwn, lists.features())
	}
	close(job.done)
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
			r.maybeRefresh(ctx, Principal{}, srv, cs, false)
		}
	}()
}
