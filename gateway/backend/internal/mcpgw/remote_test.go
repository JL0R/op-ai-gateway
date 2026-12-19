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
	srv    *httptest.Server
	mcp    http.Handler
	mu     sync.Mutex
	reqs   []routerReq
	envs   map[string]map[string]string
	inject func(r *http.Request, rpc string) (status int, code, reason string)
}

func newFakeRouter(t *testing.T, tools ...string) *fakeRouter {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "fake-container", Version: "1"}, nil)
	for _, name := range tools {
		server.AddTool(&mcp.Tool{Name: name, Description: "remote " + name, InputSchema: json.RawMessage(`{"type":"object"}`)},
			func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: name + ":ok"}}}, nil
			})
	}
	f := &fakeRouter{envs: map[string]map[string]string{}}
	f.mcp = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, DisableLocalhostProtection: true})
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	return f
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
	status := f.serve(w, r, probe.Method)
	f.mu.Lock()
	f.reqs = append(f.reqs, routerReq{path: r.URL.Path, rpc: probe.Method, header: r.Header.Clone(), status: status})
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
	if p, isInst := strings.CutPrefix(rest, "/u/"); isInst {
		key, tail, _ := strings.Cut(p, "/")
		f.mu.Lock()
		_, exists := f.envs[key]
		f.mu.Unlock()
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
		}
		rest = "/" + tail
	}
	if rest != "/mcp" {
		routerAnswer(w, http.StatusNotFound, "container.not_found", "")
		return http.StatusNotFound
	}
	f.mcp.ServeHTTP(w, r)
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

func resultText(r Result) string {
	var b strings.Builder
	for _, c := range r.Content {
		b.WriteString(c.Text)
	}
	return b.String()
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
		if got := e.listInProcess(t, "tokA"); len(got) != 0 {
			t.Fatalf("list after 10 min of failures = %v, want none", got)
		}
		attempted := len(e.router.requests())
		if attempted == before {
			t.Fatal("no list attempt after the cache expired")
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
		{name: "instance stopping twice", inject: answer(http.StatusServiceUnavailable, "container.unavailable", "instance_stopping"), wantText: "container_unavailable: instance_stopping", wantCalls: 2, outcome: OutcomeToolError},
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
			if !res.IsError || resultText(res) != row.wantText {
				t.Fatalf("result = %v %q, want %q", res.IsError, resultText(res), row.wantText)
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
		if !res.IsError || resultText(res) != "container_unavailable: start_timeout" {
			t.Fatalf("result = %v %q", res.IsError, resultText(res))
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
		if res.IsError || resultText(res) != "echo:ok" {
			t.Fatalf("result = %v %q", res.IsError, resultText(res))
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

	e.g.NotifyChanged(Change{ServerIDs: []string{"srv_c", "srv_off", "srv_unknown"}})
	deadline := time.Now().Add(5 * time.Second)
	for e.router.count("tools/list") == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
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
