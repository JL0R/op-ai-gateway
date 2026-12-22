// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strings"
	"sync"
	"testing"
	"time"
)

// agentRouterStub is the agent's workload router for one agent container: the
// stdio relay answers 409 instance_env_required until the environment came,
// then upgrades and echoes every line; DELETE answers like the real router.
type agentRouterStub struct {
	srv *httptest.Server
	mu  sync.Mutex
	// headers are the relay requests' headers, in order.
	headers []http.Header
	// deleteStatus and deleteReason are the answer of a DELETE (204 by default).
	deleteStatus int
	deleteReason string
	deletes      []string
}

func stubRouterRefusal(w http.ResponseWriter, status int, code, reason string) {
	body := map[string]string{"code": code}
	if reason != "" {
		body["reason"] = reason
	}
	w.Header().Set("X-OP-Router-Error", "1")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func newAgentRouterStub(t *testing.T) *agentRouterStub {
	t.Helper()
	f := &agentRouterStub{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *agentRouterStub) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+containerProxyRouterToken {
		stubRouterRefusal(w, http.StatusUnauthorized, "router.unauthorized", "")
		return
	}
	switch {
	case r.Method == http.MethodDelete:
		f.mu.Lock()
		f.deletes = append(f.deletes, r.URL.Path)
		status, reason := f.deleteStatus, f.deleteReason
		f.mu.Unlock()
		switch status {
		case 0, http.StatusNoContent:
			w.WriteHeader(http.StatusNoContent)
		case http.StatusNotFound:
			stubRouterRefusal(w, status, "container.not_found", reason)
		default:
			stubRouterRefusal(w, status, "container.unavailable", reason)
		}
	case strings.HasSuffix(r.URL.Path, "/stdio"):
		f.mu.Lock()
		f.headers = append(f.headers, r.Header.Clone())
		f.mu.Unlock()
		if r.Header.Get("X-OP-Instance-Env") == "" {
			stubRouterRefusal(w, http.StatusConflict, "instance_env_required", "")
			return
		}
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: op-mcp-stdio\r\n\r\n")
		_ = brw.Flush()
		sc := bufio.NewScanner(brw.Reader)
		for sc.Scan() {
			_, _ = conn.Write([]byte("echo:" + sc.Text() + "\n"))
		}
	default:
		stubRouterRefusal(w, http.StatusBadRequest, "router.stdio_only", "")
	}
}

// newAgentRelayEnv is a server whose portal routes ctr_agent to stub, over
// plain HTTP on loopback.
func newAgentRelayEnv(t *testing.T) (*Server, *fakeContainerPortal, *agentRouterStub) {
	t.Helper()
	stub := newAgentRouterStub(t)
	fake := &fakeContainerPortal{route: portal.ContainerRouterTarget{BaseURL: stub.srv.URL, Token: containerProxyRouterToken}}
	s := &Server{
		Portal: fake,
		Routes: fakeMcpRoutes{containers: map[string]routing.WorkloadContainer{
			"ctr_agent": {ID: "ctr_agent", Slug: "coder", ServerID: "srv_wl", WorkloadType: routing.WorkloadTypeAgent, StartupTimeoutSeconds: 30, Mode: routing.WorkloadModeOnDemand},
			"ctr_mcp":   {ID: "ctr_mcp", ServerID: "srv_wl", WorkloadType: routing.WorkloadTypeMcp},
		}},
		containerRouter: newContainerRouterClient(nil),
	}
	return s, fake, stub
}

// TestAgentRelayDialSendsInstanceEnvAfter409: the first attempt is answered
// 409 instance_env_required, the retry carries the base64 JSON environment
// and gets the 101; the raw connection then carries bytes both ways.
func TestAgentRelayDialSendsInstanceEnvAfter409(t *testing.T) {
	s, _, stub := newAgentRelayEnv(t)
	key := AgentInstanceKey("ctr_agent", "usr_a", "ags_1")
	env := map[string]string{"OP_SESSION_ID": "ags_1", "OP_GIT_URL": "https://example.com/r.git"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := agentRelay{s: s}.Dial(ctx, "ctr_agent", key, env)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	stub.mu.Lock()
	hs := stub.headers
	stub.mu.Unlock()
	if len(hs) != 2 || hs[0].Get("X-OP-Instance-Env") != "" || hs[1].Get("X-OP-Instance-Env") == "" {
		t.Fatalf("relay requests = %d, env on first %q", len(hs), hs[0].Get("X-OP-Instance-Env"))
	}
	raw, err := base64.StdEncoding.DecodeString(hs[1].Get("X-OP-Instance-Env"))
	var got map[string]string
	if err != nil || json.Unmarshal(raw, &got) != nil || got["OP_SESSION_ID"] != "ags_1" || got["OP_GIT_URL"] != env["OP_GIT_URL"] {
		t.Fatalf("env header decodes to %v, %v", got, err)
	}
	if hs[1].Get("Upgrade") != "op-mcp-stdio" || hs[1].Get("Authorization") != "Bearer "+containerProxyRouterToken {
		t.Fatalf("relay headers = %v", hs[1])
	}
	if _, err := conn.Write([]byte("hello\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || line != "echo:hello\n" {
		t.Fatalf("read = %q, %v", line, err)
	}
}

// TestAgentRelayDialUnsupportedAgent: an agent without workload_agent is
// ErrAgentUnsupported (the portal's route check); other reasons pass through.
func TestAgentRelayDialUnsupportedAgent(t *testing.T) {
	s, fake, _ := newAgentRelayEnv(t)
	fake.edit(func(f *fakeContainerPortal) {
		f.routeErr = &portal.ContainerUnavailableError{Reason: portal.ContainerUnavailableAgentUnsupported}
	})
	if _, err := (agentRelay{s: s}).Dial(context.Background(), "ctr_agent", "k", nil); !errors.Is(err, ErrAgentUnsupported) {
		t.Fatalf("Dial = %v, want ErrAgentUnsupported", err)
	}
	fake.edit(func(f *fakeContainerPortal) {
		f.routeErr = &portal.ContainerUnavailableError{Reason: portal.ContainerUnavailableAgentOffline}
	})
	_, err := agentRelay{s: s}.Dial(context.Background(), "ctr_agent", "k", nil)
	var un *ErrAgentUnavailable
	if !errors.As(err, &un) || un.Reason != "agent_offline" {
		t.Fatalf("Dial = %v, want unavailable agent_offline", err)
	}
	if _, err := (agentRelay{s: s}).Dial(context.Background(), "ctr_mcp", "k", nil); err == nil || errors.As(err, &un) {
		t.Fatalf("a non-agent definition = %v, want a plain refusal", err)
	}
}

// A router 503 is ErrAgentUnavailable with the router's reason.
func TestAgentRelayDial503PassesTheReason(t *testing.T) {
	s, _, stub := newAgentRelayEnv(t)
	stub.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		stubRouterRefusal(w, http.StatusServiceUnavailable, "container.unavailable", "start_timeout")
	})
	_, err := agentRelay{s: s}.Dial(context.Background(), "ctr_agent", "k", map[string]string{"A": "b"})
	var un *ErrAgentUnavailable
	if !errors.As(err, &un) || un.Reason != "start_timeout" {
		t.Fatalf("Dial = %v, want unavailable start_timeout", err)
	}
}

// TestAgentRelayStopInstance404IsSuccess: DELETE /c/<id>/u/<key> is 204 on
// success; an instance the router no longer knows (404, instance_not_found)
// is stopped already; a 503 is unavailable.
func TestAgentRelayStopInstance404IsSuccess(t *testing.T) {
	s, _, stub := newAgentRelayEnv(t)
	relay := agentRelay{s: s}
	ctx := context.Background()
	if err := relay.StopInstance(ctx, "ctr_agent", "abc123"); err != nil {
		t.Fatalf("204: %v", err)
	}
	stub.mu.Lock()
	stub.deleteStatus, stub.deleteReason = http.StatusNotFound, "instance_not_found"
	stub.mu.Unlock()
	if err := relay.StopInstance(ctx, "ctr_agent", "abc123"); err != nil {
		t.Fatalf("404: %v", err)
	}
	stub.mu.Lock()
	stub.deleteStatus, stub.deleteReason = http.StatusServiceUnavailable, "start_timeout"
	deletes := stub.deletes
	stub.mu.Unlock()
	var un *ErrAgentUnavailable
	if err := relay.StopInstance(ctx, "ctr_agent", "abc123"); !errors.As(err, &un) || un.Reason != "start_timeout" {
		t.Fatalf("503 = %v", err)
	}
	if len(deletes) < 2 || deletes[0] != "/c/ctr_agent/u/abc123" {
		t.Fatalf("deletes = %v", deletes)
	}
}

func TestAgentInstanceKey(t *testing.T) {
	a := AgentInstanceKey("ctr_a", "usr_a", "ags_1")
	if len(a) != 24 || a != mcpgw.SessionInstanceKey("ctr_a", "usr_a", "ags_1") {
		t.Fatalf("key = %q", a)
	}
	if a == AgentInstanceKey("ctr_a", "usr_a", "ags_2") || a == AgentInstanceKey("ctr_a", "usr_b", "ags_1") || a == AgentInstanceKey("ctr_b", "usr_a", "ags_1") {
		t.Fatal("a session, a user or a container shares a key with another")
	}
}
