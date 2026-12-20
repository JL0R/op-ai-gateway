// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	routerToken     = "router-secret"
	testContainerID = "ctr1"
)

// routerReq is one request the fake router saw, as the gateway sent it.
type routerReq struct {
	method string
	path   string
	rpc    string
	header http.Header
	status int
}

// fakeRouter stands in for the agent's workload router in front of an SDK
// server: it checks the router token, records every request, answers the
// router's own errors (marked with X-OP-Router-Error) and creates a per-user
// instance only from a request that carries the environment header.
type fakeRouter struct {
	srv      *httptest.Server
	server   *mcp.Server
	stateful bool
	mu       sync.Mutex
	mcp      http.Handler
	reqs     []routerReq
	envs     map[string]map[string]string
	inject   func(r *http.Request, rpc string) (status int, code, reason string)
	// The tool "slow" signals slowStarted and answers once slowGate closes.
	slowStarted chan struct{}
	slowGate    chan struct{}
	// onComplete answers completion/complete (nil: no values).
	onComplete func(*mcp.CompleteParams) []string
	// pick, when set, chooses the MCP handler of a request from the request
	// and the environment of its per-user instance (nil for the shared
	// instance), so instances or JWT subjects can offer different lists.
	pick func(r *http.Request, env map[string]string) http.Handler
}

func (f *fakeRouter) completion(_ context.Context, req *mcp.CompleteRequest) (*mcp.CompleteResult, error) {
	f.mu.Lock()
	fn := f.onComplete
	f.mu.Unlock()
	res := &mcp.CompleteResult{}
	if fn != nil {
		res.Completion.Values = fn(req.Params)
	}
	if res.Completion.Values == nil {
		res.Completion.Values = []string{}
	}
	return res, nil
}

func newFakeRouter(t *testing.T, tools ...string) *fakeRouter {
	return newFakeRouterMode(t, false, tools...)
}

// newFakeRouterMode is newFakeRouter with a stateful (session-id) SDK
// handler when stateful is set; restart then forgets every session.
func newFakeRouterMode(t *testing.T, stateful bool, tools ...string) *fakeRouter {
	t.Helper()
	f := &fakeRouter{envs: map[string]map[string]string{}, stateful: stateful, slowStarted: make(chan struct{}, 8), slowGate: make(chan struct{})}
	f.server = mcp.NewServer(&mcp.Implementation{Name: "fake-container", Version: "1"}, &mcp.ServerOptions{CompletionHandler: f.completion})
	for _, name := range tools {
		f.server.AddTool(&mcp.Tool{Name: name, Description: "remote " + name, InputSchema: json.RawMessage(`{"type":"object"}`)},
			func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				if name == "slow" {
					f.slowStarted <- struct{}{}
					select {
					case <-f.slowGate:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: name + ":ok"}}}, nil
			})
	}
	f.restart()
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	t.Cleanup(f.releaseSlow)
	return f
}

// restart replaces the SDK handler, as a restarted container would: a
// stateful handler forgets its sessions.
func (f *fakeRouter) restart() {
	f.mu.Lock()
	stateless := !f.stateful
	f.mu.Unlock()
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return f.server },
		&mcp.StreamableHTTPOptions{Stateless: stateless, DisableLocalhostProtection: true})
	f.mu.Lock()
	f.mcp = h
	f.mu.Unlock()
}

// makeStateful turns f into a stateful server whose clients hold
// initialize-era sessions (a session id): server/discover is refused, so the
// client falls back to initialize.
func (f *fakeRouter) makeStateful() {
	f.mu.Lock()
	f.stateful = true
	f.mu.Unlock()
	f.restart()
	f.setInject(func(_ *http.Request, rpc string) (int, string, string) {
		if rpc == "server/discover" {
			return http.StatusNotFound, "container.not_found", ""
		}
		return 0, "", ""
	})
}

// countMethod is the number of requests with HTTP method m.
func (f *fakeRouter) countMethod(m string) int {
	n := 0
	for _, r := range f.requests() {
		if r.method == m {
			n++
		}
	}
	return n
}

// releaseSlow lets every "slow" call answer (idempotent).
func (f *fakeRouter) releaseSlow() {
	f.mu.Lock()
	defer f.mu.Unlock()
	select {
	case <-f.slowGate:
	default:
		close(f.slowGate)
	}
}

// waitSlowStarted waits until a "slow" call runs in the container.
func (f *fakeRouter) waitSlowStarted(t *testing.T) {
	t.Helper()
	select {
	case <-f.slowStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the slow call never reached the container")
	}
}

// blockAll makes every request wait until the returned release runs (also
// at cleanup).
func (f *fakeRouter) blockAll(t *testing.T) (release func()) {
	t.Helper()
	gate := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	f.setInject(func(r *http.Request, _ string) (int, string, string) {
		select {
		case <-gate:
		case <-r.Context().Done():
		}
		return 0, "", ""
	})
	return release
}

// routerAnswer writes one of the router's own answers.
func routerAnswer(w http.ResponseWriter, status int, code, reason string) {
	body := map[string]string{"code": code}
	if reason != "" {
		body["reason"] = reason
	}
	w.Header().Set(routerErrorHeader, "1")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (f *fakeRouter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	var probe struct {
		Method string `json:"method"`
	}
	_ = json.Unmarshal(body, &probe)
	// Recorded on arrival, so a count taken once the client has its answer
	// (or while the request blocks) includes it.
	f.mu.Lock()
	i := len(f.reqs)
	f.reqs = append(f.reqs, routerReq{method: r.Method, path: r.URL.Path, rpc: probe.Method, header: r.Header.Clone()})
	f.mu.Unlock()
	status := f.serve(w, r, probe.Method)
	f.mu.Lock()
	f.reqs[i].status = status
	f.mu.Unlock()
}

// serve answers r and returns the router's own status, 0 when the SDK server
// answered.
func (f *fakeRouter) serve(w http.ResponseWriter, r *http.Request, rpc string) int {
	if r.Header.Get("Authorization") != "Bearer "+routerToken {
		routerAnswer(w, http.StatusUnauthorized, "router.unauthorized", "")
		return http.StatusUnauthorized
	}
	f.mu.Lock()
	inject := f.inject
	f.mu.Unlock()
	if inject != nil {
		if st, code, reason := inject(r, rpc); st != 0 {
			routerAnswer(w, st, code, reason)
			return st
		}
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/c/"+testContainerID)
	if !ok {
		routerAnswer(w, http.StatusNotFound, "container.not_found", "")
		return http.StatusNotFound
	}
	var instEnv map[string]string
	if p, isInst := strings.CutPrefix(rest, "/u/"); isInst {
		key, tail, _ := strings.Cut(p, "/")
		f.mu.Lock()
		stored, exists := f.envs[key]
		f.mu.Unlock()
		instEnv = stored
		if !exists {
			h := r.Header.Get(instanceEnvHeader)
			if h == "" {
				routerAnswer(w, http.StatusConflict, "instance_env_required", "")
				return http.StatusConflict
			}
			raw, _ := base64.StdEncoding.DecodeString(h)
			var env map[string]string
			_ = json.Unmarshal(raw, &env)
			f.mu.Lock()
			f.envs[key] = env
			f.mu.Unlock()
			instEnv = env
		}
		rest = "/" + tail
	}
	if rest != "/mcp" {
		routerAnswer(w, http.StatusNotFound, "container.not_found", "")
		return http.StatusNotFound
	}
	f.mu.Lock()
	h, pick := f.mcp, f.pick
	f.mu.Unlock()
	if pick != nil {
		h = pick(r, instEnv)
	}
	h.ServeHTTP(w, r)
	return 0
}

func (f *fakeRouter) setInject(fn func(r *http.Request, rpc string) (int, string, string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inject = fn
}

func (f *fakeRouter) requests() []routerReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reqs)
}

func (f *fakeRouter) count(rpc string) int {
	n := 0
	for _, r := range f.requests() {
		if r.rpc == rpc {
			n++
		}
	}
	return n
}

// fakeRouterAccess resolves every container to the fake router.
type fakeRouterAccess struct {
	mu     sync.Mutex
	target RouterTarget
	err    error
}

func (a *fakeRouterAccess) Route(_ context.Context, containerID string) (RouterTarget, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err != nil {
		return RouterTarget{}, a.err
	}
	t := a.target
	t.BaseURL += "/c/" + containerID
	return t, nil
}

func (a *fakeRouterAccess) setErr(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.err = err
}

// fakeMinter mints "jwt.<principal key>.<server id>".
type fakeMinter struct{}

func (fakeMinter) MintMcpJWT(_ context.Context, p Principal, srv routing.McpServer) (string, error) {
	return "jwt." + p.Key() + "." + srv.ID, nil
}

// fakeInstanceEnv builds a per-user environment, or ErrCredentialsMissing.
type fakeInstanceEnv struct {
	mu      sync.Mutex
	version int
	missing bool
}

func (f *fakeInstanceEnv) McpInstanceEnv(_ context.Context, user auth.Token, _ routing.McpServer) (map[string]string, int, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.missing {
		return nil, 0, "", ErrCredentialsMissing
	}
	return map[string]string{"OP_USER_ID": user.UserID, "API_KEY": "k-" + user.UserID}, f.version, "hash-" + user.UserID, nil
}

func (f *fakeInstanceEnv) setMissing(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.missing = v
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func containerServer(settings string) routing.McpServer {
	return routing.McpServer{
		ID: "srv_c", Slug: "files", Name: "files", Kind: mcpconf.KindContainer, Enabled: true,
		ContainerID: testContainerID, Settings: json.RawMessage(settings),
	}
}

type remoteEnv struct {
	*testEnv
	router *fakeRouter
	access *fakeRouterAccess
	ienv   *fakeInstanceEnv
	clock  *fakeClock
	srv    routing.McpServer
}

// newRemoteEnv serves one container server "files" (container ctr1) with
// settings to tokA (user u1), tokB (user u2) and tokS (service svc1), behind a
// fake router whose container offers tools.
func newRemoteEnv(t *testing.T, settings string, mutate func(*RemoteOptions), tools ...string) *remoteEnv {
	t.Helper()
	router := newFakeRouter(t, tools...)
	access := &fakeRouterAccess{target: RouterTarget{BaseURL: router.srv.URL, Token: routerToken, Client: router.srv.Client()}}
	ienv := &fakeInstanceEnv{version: 1}
	clock := &fakeClock{t: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)}
	srv := containerServer(settings)
	e := newTestEnv(t, func(o *Options) {
		o.Now = clock.now
		o.Remote = &RemoteOptions{Router: access, Minter: fakeMinter{}, Env: ienv}
		if mutate != nil {
			mutate(o.Remote)
		}
	})
	e.g.remote.stoppingPause = time.Millisecond
	e.principals["tokS"] = Principal{Token: auth.Token{ID: "tokS", Kind: "service", ServiceID: "svc1", Active: true, McpAccess: auth.McpAccessAll}, Bearer: "secret-s"}
	for _, tok := range []string{"tokA", "tokB", "tokS"} {
		e.dir.set(tok, srv)
	}
	return &remoteEnv{testEnv: e, router: router, access: access, ienv: ienv, clock: clock, srv: srv}
}

func (e *remoteEnv) listInProcess(t *testing.T, token string) []string {
	t.Helper()
	tools, err := e.g.ListTools(context.Background(), e.principals[token], []string{AllServers})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	return namedToolNames(tools)
}

func (e *remoteEnv) callInProcess(t *testing.T, token, name string) Result {
	t.Helper()
	res, err := e.g.CallTool(context.Background(), e.principals[token], EndpointChat, name, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	return res
}

func (e *remoteEnv) lastRecord(t *testing.T) routing.McpToolCall {
	t.Helper()
	rows := e.calls.all()
	if len(rows) == 0 {
		t.Fatal("no call record")
	}
	return rows[len(rows)-1]
}

// TestRemoteHTTPSendsRouterTokenAndJWT: every request to the router carries
// the router token as its Authorization and, for identity jwt only, the
// per-server JWT in X-OP-MCP-Authorization; the client's own bearer never
// appears in any header (anti-goal).
func TestRemoteHTTPSendsRouterTokenAndJWT(t *testing.T) {
	for _, identity := range []string{mcpconf.IdentityJWT, mcpconf.IdentityNone} {
		t.Run(identity, func(t *testing.T) {
			e := newRemoteEnv(t, `{"identity":"`+identity+`"}`, nil, "echo")
			cs := e.connect(t, "tokA", "/mcp", protoModern, nil, nil)
			if got := listNames(t, cs); !slices.Equal(got, []string{"files_echo"}) {
				t.Fatalf("tools/list = %v", got)
			}
			res, text := callText(t, cs, "files_echo")
			if res.IsError || text != "echo:ok" {
				t.Fatalf("call = %v %q", res.IsError, text)
			}
			reqs := e.router.requests()
			if len(reqs) == 0 || e.router.count("tools/call") != 1 {
				t.Fatalf("router saw %d requests, %d tools/call", len(reqs), e.router.count("tools/call"))
			}
			for _, r := range reqs {
				if got := r.header.Get("Authorization"); got != "Bearer "+routerToken {
					t.Errorf("%s %s: Authorization = %q", r.rpc, r.path, got)
				}
				jwt := r.header.Get(mcpAuthHeader)
				if identity == mcpconf.IdentityJWT && jwt != "Bearer jwt.user:u1.srv_c" {
					t.Errorf("%s: %s = %q", r.rpc, mcpAuthHeader, jwt)
				}
				if identity != mcpconf.IdentityJWT && jwt != "" {
					t.Errorf("%s: %s sent for identity %s", r.rpc, mcpAuthHeader, identity)
				}
				if r.header.Get(instanceEnvHeader) != "" {
					t.Errorf("%s: instance env sent to a shared instance", r.rpc)
				}
				if !strings.HasPrefix(r.path, "/c/"+testContainerID+"/mcp") {
					t.Errorf("path = %q", r.path)
				}
				for name, values := range r.header {
					for _, v := range values {
						if strings.Contains(v, "secret-a") {
							t.Errorf("client bearer forwarded in %s", name)
						}
					}
				}
			}
			if rec := e.lastRecord(t); rec.Outcome != OutcomeOK || rec.ServerID != "srv_c" || rec.Tool != "echo" {
				t.Fatalf("record = %+v", rec)
			}
		})
	}
}

// TestListCacheKeepsLastKnownTools: a successful list is kept for 10 minutes
// without asking the server again, so a router that answers 503 meanwhile
// does not empty the list; afterwards a list attempt (which could cold-start
// an on_demand server) is made at most once per 10 minutes, and a server that
// was never reached contributes no tools.
func TestListCacheKeepsLastKnownTools(t *testing.T) {
	unavailable := func(*http.Request, string) (int, string, string) {
		return http.StatusServiceUnavailable, "container.unavailable", "start_timeout"
	}
	t.Run("last known list", func(t *testing.T) {
		e := newRemoteEnv(t, `{}`, nil, "echo")
		if got := e.listInProcess(t, "tokA"); !slices.Equal(got, []string{"files_echo"}) {
			t.Fatalf("first list = %v", got)
		}
		if n := e.router.count("tools/list"); n != 1 {
			t.Fatalf("tools/list sent %d times", n)
		}
		e.router.setInject(unavailable)
		before := len(e.router.requests())
		e.clock.advance(5 * time.Minute)
		if got := e.listInProcess(t, "tokB"); !slices.Equal(got, []string{"files_echo"}) {
			t.Fatalf("list while the router fails = %v", got)
		}
		if n := len(e.router.requests()); n != before {
			t.Fatalf("a fresh list asked the router (%d -> %d requests)", before, n)
		}
		e.clock.advance(5*time.Minute + time.Second)
		// The stale list starts a refresh in the background (and is served
		// while it runs, see TestKnownListServedWithoutWaiting); the failed
		// refresh leaves the server without tools.
		_ = e.listInProcess(t, "tokA")
		waitIdle(t, e.g)
		attempted := len(e.router.requests())
		if attempted == before {
			t.Fatal("no list attempt after the cache expired")
		}
		if got := e.listInProcess(t, "tokA"); len(got) != 0 {
			t.Fatalf("list after 10 min of failures = %v, want none", got)
		}
		e.clock.advance(time.Minute)
		if got := e.listInProcess(t, "tokA"); len(got) != 0 {
			t.Fatalf("list = %v", got)
		}
		if n := len(e.router.requests()); n != attempted {
			t.Fatalf("second attempt within 10 min (%d -> %d requests)", attempted, n)
		}
		e.router.setInject(nil)
		e.clock.advance(10 * time.Minute)
		if got := e.listInProcess(t, "tokA"); !slices.Equal(got, []string{"files_echo"}) {
			t.Fatalf("list once the server is back = %v", got)
		}
	})
	t.Run("never reached", func(t *testing.T) {
		e := newRemoteEnv(t, `{}`, nil, "echo")
		e.router.setInject(unavailable)
		if got := e.listInProcess(t, "tokA"); len(got) != 0 {
			t.Fatalf("list = %v, want none", got)
		}
		attempted := len(e.router.requests())
		if attempted == 0 {
			t.Fatal("no list attempt for a server never reached")
		}
		e.clock.advance(9 * time.Minute)
		_ = e.listInProcess(t, "tokB")
		if n := len(e.router.requests()); n != attempted {
			t.Fatalf("cold list repeated within 10 min (%d -> %d)", attempted, n)
		}
		e.clock.advance(time.Minute)
		_ = e.listInProcess(t, "tokB")
		if n := len(e.router.requests()); n == attempted {
			t.Fatal("no new attempt after 10 min")
		}
	})
}

// TestContainerUnavailableReasons maps the router's answers and the gateway's
// own route refusals to tool errors.
func TestContainerUnavailableReasons(t *testing.T) {
	answer := func(status int, code, reason string) func(*http.Request, string) (int, string, string) {
		return func(_ *http.Request, rpc string) (int, string, string) {
			if rpc != "tools/call" {
				return 0, "", ""
			}
			return status, code, reason
		}
	}
	rows := []struct {
		name      string
		inject    func(*http.Request, string) (int, string, string)
		routeErr  error
		wantText  string
		wantCalls int
		outcome   string
	}{
		{name: "start timeout", inject: answer(http.StatusServiceUnavailable, "container.unavailable", "start_timeout"), wantText: "container_unavailable: start_timeout", wantCalls: 1, outcome: OutcomeToolError},
		{name: "instance limit", inject: answer(http.StatusServiceUnavailable, "container.unavailable", "instance_limit"), wantText: "container_unavailable: instance_limit", wantCalls: 1, outcome: OutcomeToolError},
		{name: "instance stopping throughout", inject: answer(http.StatusServiceUnavailable, "container.unavailable", "instance_stopping"), wantText: "container_unavailable: instance_stopping", wantCalls: 1 + stoppingRetries, outcome: OutcomeToolError},
		{name: "unsafe reason", inject: answer(http.StatusServiceUnavailable, "container.unavailable", "Bad Reason!"), wantText: "container_unavailable", wantCalls: 1, outcome: OutcomeToolError},
		{name: "router token mismatch", inject: answer(http.StatusUnauthorized, "router.unauthorized", ""), wantText: "container_unavailable: agent_offline", wantCalls: 1, outcome: OutcomeToolError},
		{name: "container not found", inject: answer(http.StatusNotFound, "container.not_found", ""), wantText: "container_unavailable: not_found", wantCalls: 1, outcome: OutcomeToolError},
		{name: "stdio only", inject: answer(http.StatusBadRequest, "router.stdio_only", ""), wantText: "upstream_error", wantCalls: 1, outcome: OutcomeUpstreamError},
		{name: "route refused", routeErr: &UnavailableError{Reason: "force_stopped"}, wantText: "container_unavailable: force_stopped", outcome: OutcomeToolError},
		{name: "route failed", routeErr: errors.New("store down"), wantText: "upstream_error", outcome: OutcomeUpstreamError},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			e := newRemoteEnv(t, `{}`, nil, "echo")
			if got := e.listInProcess(t, "tokA"); !slices.Equal(got, []string{"files_echo"}) {
				t.Fatalf("list = %v", got)
			}
			e.router.setInject(row.inject)
			e.access.setErr(row.routeErr)
			res := e.callInProcess(t, "tokA", "files_echo")
			if !res.IsError || resultTextOf(res) != row.wantText {
				t.Fatalf("result = %v %q, want %q", res.IsError, resultTextOf(res), row.wantText)
			}
			if n := e.router.count("tools/call"); n != row.wantCalls {
				t.Fatalf("tools/call sent %d times, want %d", n, row.wantCalls)
			}
			if rec := e.lastRecord(t); rec.Outcome != row.outcome {
				t.Fatalf("outcome = %q, want %q", rec.Outcome, row.outcome)
			}
		})
	}
	t.Run("unavailable while the session opens", func(t *testing.T) {
		e := newRemoteEnv(t, `{}`, nil, "echo")
		_ = e.listInProcess(t, "tokA")
		// Past the session idle time (the pooled session is closed) but
		// inside the list TTL (the tools are still listed).
		e.clock.advance(6 * time.Minute)
		e.router.setInject(func(*http.Request, string) (int, string, string) {
			return http.StatusServiceUnavailable, "container.unavailable", "start_timeout"
		})
		res := e.callInProcess(t, "tokA", "files_echo")
		if !res.IsError || resultTextOf(res) != "container_unavailable: start_timeout" {
			t.Fatalf("result = %v %q", res.IsError, resultTextOf(res))
		}
		if e.router.count("tools/call") != 0 {
			t.Fatal("tools/call sent although the session could not be opened")
		}
	})
	t.Run("instance stopping once is retried", func(t *testing.T) {
		e := newRemoteEnv(t, `{}`, nil, "echo")
		_ = e.listInProcess(t, "tokA")
		var once sync.Once
		e.router.setInject(func(_ *http.Request, rpc string) (int, string, string) {
			hit := false
			if rpc == "tools/call" {
				once.Do(func() { hit = true })
			}
			if hit {
				return http.StatusServiceUnavailable, "container.unavailable", "instance_stopping"
			}
			return 0, "", ""
		})
		res := e.callInProcess(t, "tokA", "files_echo")
		if res.IsError || resultTextOf(res) != "echo:ok" {
			t.Fatalf("result = %v %q", res.IsError, resultTextOf(res))
		}
	})
}

// TestRemoteToolNamesOutsideCharsetSkipped: a remote tool whose name breaks
// the spec's rule is left out and logged.
func TestRemoteToolNamesOutsideCharsetSkipped(t *testing.T) {
	e := newRemoteEnv(t, `{}`, nil, "good", "bad name")
	if got := e.listInProcess(t, "tokA"); !slices.Equal(got, []string{"files_good"}) {
		t.Fatalf("list = %v", got)
	}
	if !strings.Contains(e.logs.String(), "mcp.tool_name_too_long") {
		t.Fatalf("no omission logged:\n%s", e.logs.String())
	}
}

// TestEnableTriggersOneList: a change for an enabled container server makes
// the gateway list its tools once, without any client asking.
func TestEnableTriggersOneList(t *testing.T) {
	var lookups sync.Map
	e := newRemoteEnv(t, `{}`, func(o *RemoteOptions) {
		o.Lookup = func(_ context.Context, id string) (routing.McpServer, error) {
			v, ok := lookups.Load(id)
			if !ok {
				return routing.McpServer{}, errors.New("not found")
			}
			return v.(routing.McpServer), nil
		}
	}, "echo")
	lookups.Store("srv_c", e.srv)
	disabled := containerServer(`{}`)
	disabled.ID, disabled.Enabled = "srv_off", false
	lookups.Store("srv_off", disabled)

	e.g.NotifyChanged(Change{ServerIDs: []string{"srv_off", "srv_unknown", "srv_c"}})
	// The lookups run in order: once srv_c's list is stored and no refresh
	// runs, the lookups of srv_off and srv_unknown before it are over too.
	waitListed(t, e.g, "srv_c")
	waitIdle(t, e.g)
	if n := e.router.count("tools/list"); n != 1 {
		t.Fatalf("tools/list sent %d times, want 1", n)
	}
	before := len(e.router.requests())
	if got := e.listInProcess(t, "tokA"); !slices.Equal(got, []string{"files_echo"}) {
		t.Fatalf("list = %v", got)
	}
	if n := len(e.router.requests()); n != before {
		t.Fatalf("the list after enable asked the router again (%d -> %d)", before, n)
	}
}
