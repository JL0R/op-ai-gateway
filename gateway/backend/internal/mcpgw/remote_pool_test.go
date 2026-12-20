// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/mcpconf"
	"slices"
	"strings"
	"testing"
	"time"
)

// waitFor polls cond until it holds or 5 s pass.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// waitListed waits until serverID's tools were listed once.
func waitListed(t *testing.T, g *Gateway, serverID string) {
	t.Helper()
	waitFor(t, serverID+" listed", func() bool { return g.remote.lists.known(serverID) })
}

// waitIdle waits until no list refresh runs.
func waitIdle(t *testing.T, g *Gateway) {
	t.Helper()
	waitFor(t, "no list refresh running", func() bool {
		c := g.remote.lists
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, e := range c.entries {
			if e.running != nil {
				return false
			}
		}
		return true
	})
}

func (e *remoteEnv) setTarget(target RouterTarget) {
	e.access.mu.Lock()
	defer e.access.mu.Unlock()
	e.access.target = target
}

// callAsync runs an in-process call of name as token and delivers its result.
func (e *remoteEnv) callAsync(token, name string) <-chan Result {
	done := make(chan Result, 1)
	go func() {
		res, err := e.g.CallTool(context.Background(), e.principals[token], EndpointChat, name, json.RawMessage(`{}`))
		if err != nil {
			res = Result{IsError: true, Content: []Content{{Type: "text", Text: err.Error()}}}
		}
		done <- res
	}()
	return done
}

func awaitResult(t *testing.T, done <-chan Result) Result {
	t.Helper()
	select {
	case res := <-done:
		return res
	case <-time.After(10 * time.Second):
		t.Fatal("the call did not finish")
		return Result{}
	}
}

// TestPoolSweepSparesCallInFlight: a call that runs longer than SessionIdle
// keeps its session through the idle sweep; once it ended, the idle session
// is closed.
func TestPoolSweepSparesCallInFlight(t *testing.T) {
	e := newRemoteEnv(t, `{}`, nil, "echo", "slow")
	_ = e.listInProcess(t, "tokA")
	done := e.callAsync("tokA", "files_slow")
	e.router.waitSlowStarted(t)
	busy := e.pooled("srv_c")
	e.clock.advance(defaultSessionIdle + time.Minute)
	e.g.remote.pool.sweep()
	if n := e.g.remote.pool.aliveCount(); n != 1 {
		t.Fatalf("live sessions after the sweep = %d, want the busy one", n)
	}
	if draining, closed := e.sessionState(busy); draining || closed {
		t.Fatalf("busy session draining=%v closed=%v after the sweep", draining, closed)
	}
	e.router.releaseSlow()
	if res := awaitResult(t, done); res.IsError || resultTextOf(res) != "slow:ok" {
		t.Fatalf("long call = %v %q", res.IsError, resultTextOf(res))
	}
	e.clock.advance(defaultSessionIdle + time.Minute)
	e.g.remote.pool.sweep()
	if n := e.g.remote.pool.aliveCount(); n != 0 {
		t.Fatalf("live sessions after an idle sweep = %d, want 0", n)
	}
}

// TestTargetChangeDrainsOldSession: a new route (another agent, transport or
// token) sends new calls to a new session while the call in flight on the
// old one finishes there; the old session is closed (DELETE, which would end
// a stateful server's calls) only after that call.
func TestTargetChangeDrainsOldSession(t *testing.T) {
	e := newRemoteEnv(t, `{}`, nil, "echo", "slow")
	e.router.makeStateful()
	_ = e.listInProcess(t, "tokA")
	done := e.callAsync("tokA", "files_slow")
	e.router.waitSlowStarted(t)
	old := e.pooled("srv_c")

	second := newFakeRouter(t, "echo", "slow")
	e.setTarget(RouterTarget{BaseURL: second.srv.URL, Token: routerToken, Client: second.srv.Client()})
	if res := e.callInProcess(t, "tokA", "files_echo"); res.IsError || resultTextOf(res) != "echo:ok" {
		t.Fatalf("call after the change = %v %q", res.IsError, resultTextOf(res))
	}
	if n := second.count("tools/call"); n != 1 {
		t.Fatalf("new router saw %d tools/call, want 1", n)
	}
	if draining, closed := e.sessionState(old); !draining || closed {
		t.Fatalf("old session draining=%v closed=%v with a call in flight", draining, closed)
	}
	if n := e.router.countMethod(http.MethodDelete); n != 0 {
		t.Fatalf("the old session was closed with a call in flight (%d DELETE)", n)
	}
	e.router.releaseSlow()
	if res := awaitResult(t, done); res.IsError || resultTextOf(res) != "slow:ok" {
		t.Fatalf("call in flight across the change = %v %q", res.IsError, resultTextOf(res))
	}
	if n := e.router.count("tools/call"); n != 1 {
		t.Fatalf("old router saw %d tools/call, want only the slow one", n)
	}
	waitFor(t, "the drained session's close", func() bool {
		_, closed := e.sessionState(old)
		return closed && e.router.countMethod(http.MethodDelete) == 1
	})
}

// pooled is the current pooled session of key.
func (e *remoteEnv) pooled(key string) *pooledSession {
	p := e.g.remote.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if sl := p.slots[key]; sl != nil {
		return sl.cur
	}
	return nil
}

func (e *remoteEnv) sessionState(s *pooledSession) (draining, closed bool) {
	p := e.g.remote.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	return s.draining, s.closed
}

// TestPoolLockHonoursContext: a caller waiting for a slot another caller is
// opening gives up with its context; a closed pool refuses.
func TestPoolLockHonoursContext(t *testing.T) {
	p := newSessionPool(time.Now, time.Minute)
	sl, err := p.lockSlot(context.Background(), "k")
	if err != nil {
		t.Fatalf("lockSlot: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := p.lockSlot(ctx, "k"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second lockSlot = %v, want the context's deadline", err)
	}
	sl.unlock()
	p.close()
	if _, err := p.lockSlot(context.Background(), "k"); !errors.Is(err, errPoolClosed) {
		t.Fatalf("lockSlot after close = %v", err)
	}
}

// TestKnownListServedWithoutWaiting: a stale list is served at once while
// its refresh runs (here: never answers), over HTTP and in process.
func TestKnownListServedWithoutWaiting(t *testing.T) {
	e := newRemoteEnv(t, `{}`, nil, "echo")
	_ = e.listInProcess(t, "tokA")
	e.clock.advance(11 * time.Minute)
	before := len(e.router.requests())
	release := e.router.blockAll(t)

	start := time.Now()
	if got := e.listInProcess(t, "tokA"); !slices.Equal(got, []string{"files_echo"}) {
		t.Fatalf("in-process list while refreshing = %v", got)
	}
	cs := e.connect(t, "tokB", "/mcp", protoModern, nil, nil)
	if got := listNames(t, cs); !slices.Equal(got, []string{"files_echo"}) {
		t.Fatalf("tools/list while refreshing = %v", got)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("lists waited %v for a refresh", elapsed)
	}
	waitFor(t, "the background refresh", func() bool { return len(e.router.requests()) > before })
	release()
	waitIdle(t, e.g)
}

// TestFirstListsWaitOnceOverall: servers without any list are refreshed
// concurrently under one overall deadline, not one deadline per server.
func TestFirstListsWaitOnceOverall(t *testing.T) {
	e := newRemoteEnv(t, `{}`, nil, "echo")
	docs := containerServer(`{}`)
	docs.ID, docs.Slug, docs.Name = "srv_d", "docs", "docs"
	e.dir.set("tokA", e.srv, docs)
	const wait = 1500 * time.Millisecond
	e.g.remote.listWait = wait
	e.router.blockAll(t)

	start := time.Now()
	if got := e.listInProcess(t, "tokA"); len(got) != 0 {
		t.Fatalf("list = %v, want none", got)
	}
	elapsed := time.Since(start)
	if elapsed < wait*9/10 || elapsed > wait+wait/2 {
		t.Fatalf("list took %v, want about one wait of %v", elapsed, wait)
	}
	if n := len(e.router.requests()); n < 2 {
		t.Fatalf("router saw %d requests; the two refreshes did not run together", n)
	}
}

// TestOtherRequestsDoNotWaitOnLists: initialize, ping and a call to another
// server never wait for a container server's first list.
func TestOtherRequestsDoNotWaitOnLists(t *testing.T) {
	e := newRemoteEnv(t, `{}`, nil, "echo")
	e.dir.set("tokA", e.srv, server("srv_b", "tools"))
	e.g.remote.listWait = 5 * time.Second
	e.router.blockAll(t)

	start := time.Now()
	// An initialize-era client: initialize and ping exist there.
	cs := e.connect(t, "tokA", "/mcp", protoOld, nil, nil)
	if err := cs.Ping(context.Background(), nil); err != nil {
		t.Fatalf("ping: %v", err)
	}
	if res, _ := callText(t, cs, "tools_x"); res.IsError {
		t.Fatal("builtin call over HTTP failed")
	}
	if res := e.callInProcess(t, "tokA", "tools_x"); res.IsError {
		t.Fatalf("builtin call in process = %+v", res)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("requests waited %v on a container list", elapsed)
	}
}

// TestPinnedListRetry: a pinned (always-on) container is retried after a
// failed list within 30 s, since listing cannot cold-start it; an on_demand
// one keeps the 10 min throttle (TestListCacheKeepsLastKnownTools).
func TestPinnedListRetry(t *testing.T) {
	e := newRemoteEnv(t, `{}`, nil, "echo")
	e.setTarget(RouterTarget{BaseURL: e.router.srv.URL, Token: routerToken, Client: e.router.srv.Client(), AlwaysOn: true})
	e.router.setInject(func(*http.Request, string) (int, string, string) {
		return http.StatusServiceUnavailable, "container.unavailable", "start_timeout"
	})
	_ = e.listInProcess(t, "tokA")
	waitIdle(t, e.g)
	attempted := len(e.router.requests())
	if attempted == 0 {
		t.Fatal("no first attempt")
	}
	e.clock.advance(pinnedListRetry - time.Second)
	_ = e.listInProcess(t, "tokA")
	waitIdle(t, e.g)
	if n := len(e.router.requests()); n != attempted {
		t.Fatalf("retried within %v (%d -> %d)", pinnedListRetry, attempted, n)
	}
	e.router.setInject(nil)
	e.clock.advance(2 * time.Second)
	if got := e.listInProcess(t, "tokA"); !slices.Equal(got, []string{"files_echo"}) {
		t.Fatalf("list after the pinned retry = %v", got)
	}
}

// TestDueSurvivesUncontactedRefresh: a change makes a refresh due; when the
// request that found it due could not reach the router (missing
// credentials), the next request still refreshes.
func TestDueSurvivesUncontactedRefresh(t *testing.T) {
	e := newRemoteEnv(t, perUserSettings, nil, "echo")
	_ = e.listInProcess(t, "tokA")
	if n := e.router.count("tools/list"); n != 1 {
		t.Fatalf("tools/list = %d", n)
	}
	e.g.NotifyChanged(Change{ServerIDs: []string{"srv_c"}})
	e.ienv.setMissing(true)
	_ = e.listInProcess(t, "tokA")
	waitIdle(t, e.g)
	if n := e.router.count("tools/list"); n != 1 {
		t.Fatalf("tools/list without credentials = %d", n)
	}
	e.ienv.setMissing(false)
	_ = e.listInProcess(t, "tokB")
	waitIdle(t, e.g)
	if n := e.router.count("tools/list"); n != 2 {
		t.Fatalf("tools/list after the change = %d, want the due refresh", n)
	}
}

// TestSessionMissingReopensOnce: a restarted container that forgot an
// initialize-era session answers 404; the gateway opens a new session and
// repeats the call once.
func TestSessionMissingReopensOnce(t *testing.T) {
	e := newRemoteEnv(t, `{}`, nil, "echo")
	e.router.makeStateful()
	if got := e.listInProcess(t, "tokA"); !slices.Equal(got, []string{"files_echo"}) {
		t.Fatalf("list = %v", got)
	}
	if n := e.router.count("initialize"); n != 1 {
		t.Fatalf("initialize = %d", n)
	}
	e.router.restart()
	if res := e.callInProcess(t, "tokA", "files_echo"); res.IsError || resultTextOf(res) != "echo:ok" {
		t.Fatalf("call after the restart = %v %q", res.IsError, resultTextOf(res))
	}
	if n := e.router.count("initialize"); n != 2 {
		t.Fatalf("initialize after the restart = %d, want 2", n)
	}
	if n := e.router.count("tools/call"); n != 2 {
		t.Fatalf("tools/call = %d, want the forgotten one and its repeat", n)
	}
}

// TestJWTSessionsPerPrincipal: identity jwt pools one session per principal
// (its JWT is fixed per session); a second call of the same principal reuses
// its session.
func TestJWTSessionsPerPrincipal(t *testing.T) {
	e := newRemoteEnv(t, `{"identity":"`+mcpconf.IdentityJWT+`"}`, nil, "echo")
	_ = e.listInProcess(t, "tokA")
	for _, tok := range []string{"tokA", "tokB", "tokA"} {
		if res := e.callInProcess(t, tok, "files_echo"); res.IsError {
			t.Fatalf("%s call = %+v", tok, res)
		}
	}
	if n := e.g.remote.pool.aliveCount(); n != 2 {
		t.Fatalf("live sessions = %d, want one per principal", n)
	}
	seen := map[string]bool{}
	for _, r := range e.router.requests() {
		if r.rpc == "tools/call" {
			seen[r.header.Get(mcpAuthHeader)] = true
		}
	}
	if !seen["Bearer jwt.user:u1.srv_c"] || !seen["Bearer jwt.user:u2.srv_c"] || len(seen) != 2 {
		t.Fatalf("JWTs on calls = %v", seen)
	}
}

// TestDialFailureIsAgentOffline: an agent that cannot be reached is the tool
// error container_unavailable: agent_offline.
func TestDialFailureIsAgentOffline(t *testing.T) {
	e := newRemoteEnv(t, `{}`, nil, "echo")
	_ = e.listInProcess(t, "tokA")
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	e.setTarget(RouterTarget{BaseURL: gone.URL, Token: routerToken, Client: &http.Client{Transport: &http.Transport{}}})
	res := e.callInProcess(t, "tokA", "files_echo")
	if !res.IsError || res.ErrorCode != codeContainerUnavailable || !strings.Contains(resultTextOf(res), "agent_offline") {
		t.Fatalf("result = %+v", res)
	}
}
