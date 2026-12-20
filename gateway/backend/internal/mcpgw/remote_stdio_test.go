// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeStdioRouter answers GET /c/<id>[/u/<key>]/stdio with the op-mcp-stdio
// upgrade like the agent's relay and runs a fresh SDK server (a fresh
// process) on every relay it opens.
type fakeStdioRouter struct {
	srv         *httptest.Server
	mu          sync.Mutex
	opens       int
	initializes int
	conns       []net.Conn
	headers     []http.Header
	envSeen     map[string]bool
	arrived     chan struct{}
}

func newFakeStdioRouter(t *testing.T) *fakeStdioRouter {
	t.Helper()
	f := &fakeStdioRouter{envSeen: map[string]bool{}, arrived: make(chan struct{}, 2)}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(func() {
		f.mu.Lock()
		for _, c := range f.conns {
			_ = c.Close()
		}
		f.mu.Unlock()
		f.srv.Close()
	})
	return f
}

func (f *fakeStdioRouter) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.headers = append(f.headers, r.Header.Clone())
	f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+routerToken {
		routerAnswer(w, http.StatusUnauthorized, "router.unauthorized", "")
		return
	}
	rest, _ := strings.CutPrefix(r.URL.Path, "/c/"+testContainerID)
	if p, isInst := strings.CutPrefix(rest, "/u/"); isInst {
		key, tail, _ := strings.Cut(p, "/")
		f.mu.Lock()
		seen := f.envSeen[key]
		if !seen && r.Header.Get(instanceEnvHeader) != "" {
			f.envSeen[key], seen = true, true
		}
		f.mu.Unlock()
		if !seen {
			routerAnswer(w, http.StatusConflict, "instance_env_required", "")
			return
		}
		rest = "/" + tail
	}
	if rest != "/stdio" {
		routerAnswer(w, http.StatusBadRequest, "router.stdio_only", "")
		return
	}
	if r.Method != http.MethodGet || !strings.EqualFold(r.Header.Get("Upgrade"), "op-mcp-stdio") ||
		!strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade") {
		routerAnswer(w, http.StatusBadRequest, "router.upgrade_required", "")
		return
	}
	if r.ProtoMajor != 1 {
		routerAnswer(w, http.StatusHTTPVersionNotSupported, "router.http1_required", "")
		return
	}
	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: op-mcp-stdio\r\n\r\n")
	_ = brw.Flush()
	f.mu.Lock()
	f.opens++
	f.conns = append(f.conns, conn)
	f.mu.Unlock()
	server := f.process()
	_, _ = server.Connect(context.Background(), &mcp.IOTransport{Reader: readCloser{Reader: brw.Reader, Closer: conn}, Writer: conn}, nil)
}

type readCloser struct {
	*bufio.Reader
	io.Closer
}

// process is one fresh stdio server: "echo" answers at once, "slow" waits
// until two calls are in flight together (proof of multiplexing).
func (f *fakeStdioRouter) process() *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "fake-stdio", Version: "1"}, nil)
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "initialize" {
				f.mu.Lock()
				f.initializes++
				f.mu.Unlock()
			}
			return next(ctx, method, req)
		}
	})
	schema := json.RawMessage(`{"type":"object"}`)
	server.AddTool(&mcp.Tool{Name: "echo", InputSchema: schema}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "echo:ok"}}}, nil
	})
	server.AddTool(&mcp.Tool{Name: "slow", InputSchema: schema}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		f.arrived <- struct{}{}
		deadline := time.After(5 * time.Second)
		for {
			if len(f.arrived) == 2 {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "slow:ok"}}}, nil
			}
			select {
			case <-deadline:
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "not concurrent"}}}, nil
			case <-time.After(5 * time.Millisecond):
			}
		}
	})
	return server
}

func (f *fakeStdioRouter) counts() (opens, initializes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opens, f.initializes
}

func newStdioEnv(t *testing.T, settings string) (*remoteEnv, *fakeStdioRouter) {
	t.Helper()
	e := newRemoteEnv(t, settings, nil)
	f := newFakeStdioRouter(t)
	e.access.mu.Lock()
	e.access.target = RouterTarget{BaseURL: f.srv.URL, Token: routerToken, Client: f.srv.Client()}
	e.access.mu.Unlock()
	return e, f
}

// waitSessionsDead waits until no pooled session of the gateway is alive.
func waitSessionsDead(t *testing.T, g *Gateway) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if g.remote.pool.aliveCount() == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the pooled session did not notice the broken relay")
}

// TestStdioRelayTransportSession: the gateway opens one relay per stdio
// instance with the op-mcp-stdio upgrade, initializes once, and multiplexes
// concurrent calls over that session by JSON-RPC id. After the relay breaks,
// the next call opens a new relay (a fresh process) and initializes again.
func TestStdioRelayTransportSession(t *testing.T) {
	e, f := newStdioEnv(t, `{"transport":"stdio"}`)
	if got := e.listInProcess(t, "tokA"); !slices.Equal(got, []string{"files_echo", "files_slow"}) {
		t.Fatalf("list = %v", got)
	}
	var wg sync.WaitGroup
	results := make([]Result, 2)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = e.callInProcess(t, "tokA", "files_slow")
		}()
	}
	wg.Wait()
	for i, res := range results {
		if res.IsError || resultTextOf(res) != "slow:ok" {
			t.Fatalf("call %d = %v %q", i, res.IsError, resultTextOf(res))
		}
	}
	if opens, inits := f.counts(); opens != 1 || inits != 1 {
		t.Fatalf("relays opened %d, initializes %d; want 1 and 1", opens, inits)
	}
	f.mu.Lock()
	for _, h := range f.headers {
		if h.Get("Authorization") != "Bearer "+routerToken || h.Get(instanceEnvHeader) != "" || h.Get(mcpAuthHeader) != "" {
			t.Errorf("relay headers = %v", h)
		}
		for name, values := range h {
			for _, v := range values {
				if strings.Contains(v, "secret-a") {
					t.Errorf("client bearer forwarded to the relay in %s", name)
				}
			}
		}
	}
	_ = f.conns[0].Close()
	f.mu.Unlock()

	waitSessionsDead(t, e.g)
	if res := e.callInProcess(t, "tokA", "files_echo"); res.IsError || resultTextOf(res) != "echo:ok" {
		t.Fatalf("call after the break = %v %q", res.IsError, resultTextOf(res))
	}
	if opens, inits := f.counts(); opens != 2 || inits != 2 {
		t.Fatalf("after the break: relays %d, initializes %d; want 2 and 2", opens, inits)
	}
}

// TestStdioRelayPerUserEnvRetry: a per-user stdio relay goes to
// /c/<id>/u/<key>/stdio and sends the environment only after the router's
// 409 instance_env_required.
func TestStdioRelayPerUserEnvRetry(t *testing.T) {
	e, f := newStdioEnv(t, `{"transport":"stdio","identity":"per_user"}`)
	if got := e.listInProcess(t, "tokA"); !slices.Equal(got, []string{"files_echo", "files_slow"}) {
		t.Fatalf("list = %v", got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.headers) != 2 || f.headers[0].Get(instanceEnvHeader) != "" || f.headers[1].Get(instanceEnvHeader) == "" {
		t.Fatalf("relay requests = %d, env on first %q", len(f.headers), f.headers[0].Get(instanceEnvHeader))
	}
	if !f.envSeen[InstanceKey(testContainerID, "u1", 1, "hash-u1")] {
		t.Fatal("instance key path not used")
	}
}
