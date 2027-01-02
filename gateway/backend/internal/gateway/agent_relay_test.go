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
	"op-ai-gateway/internal/acphub"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strings"
	"sync"
	"testing"
	"time"
)

const stubBootID = "0123456789abcdef0123456789abcdef"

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
	// calls counts every request the stub answered.
	calls int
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
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	w.Header().Set("X-OP-Agent-Boot-Id", stubBootID)
	if r.Header.Get("Authorization") != "Bearer "+containerProxyRouterToken {
		stubRouterRefusal(w, http.StatusUnauthorized, "router.unauthorized", "")
		return
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/last-stderr"):
		if strings.Contains(r.URL.Path, "/u/gone/") {
			stubRouterRefusal(w, http.StatusNotFound, "container.not_found", "instance_not_found")
			return
		}
		_, _ = w.Write([]byte(`{"text":"oops","truncated":false,"live":true}`))
	case strings.HasSuffix(r.URL.Path, "/mask"):
		if strings.Contains(r.URL.Path, "/u/gone/") {
			stubRouterRefusal(w, http.StatusNotFound, "container.not_found", "instance_not_found")
			return
		}
		_, _ = w.Write([]byte(`{"masked":1}`))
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
		_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: op-mcp-stdio\r\nX-OP-Agent-Boot-Id: " + stubBootID + "\r\n\r\n")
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
	conn, _, err := agentRelay{s: s}.Dial(ctx, "ctr_agent", key, acphub.InstanceSpec{Env: env, Areas: "W10="})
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
	if hs[0].Get("X-OP-Instance-Areas") != "" || hs[1].Get("X-OP-Instance-Areas") != "W10=" {
		t.Fatalf("areas on first %q, on the retry %q", hs[0].Get("X-OP-Instance-Areas"), hs[1].Get("X-OP-Instance-Areas"))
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
	if _, _, err := (agentRelay{s: s}).Dial(context.Background(), "ctr_agent", "k", acphub.InstanceSpec{}); !errors.Is(err, ErrAgentUnsupported) {
		t.Fatalf("Dial = %v, want ErrAgentUnsupported", err)
	}
	fake.edit(func(f *fakeContainerPortal) {
		f.routeErr = &portal.ContainerUnavailableError{Reason: portal.ContainerUnavailableAgentOffline}
	})
	_, _, err := agentRelay{s: s}.Dial(context.Background(), "ctr_agent", "k", acphub.InstanceSpec{})
	var un *ErrAgentUnavailable
	if !errors.As(err, &un) || un.Reason != "agent_offline" {
		t.Fatalf("Dial = %v, want unavailable agent_offline", err)
	}
	if _, _, err := (agentRelay{s: s}).Dial(context.Background(), "ctr_mcp", "k", acphub.InstanceSpec{}); err == nil || errors.As(err, &un) {
		t.Fatalf("a non-agent definition = %v, want a plain refusal", err)
	}
}

// A router 503 is ErrAgentUnavailable with the router's reason.
func TestAgentRelayDial503PassesTheReason(t *testing.T) {
	s, _, stub := newAgentRelayEnv(t)
	stub.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		stubRouterRefusal(w, http.StatusServiceUnavailable, "container.unavailable", "start_timeout")
	})
	_, _, err := agentRelay{s: s}.Dial(context.Background(), "ctr_agent", "k", acphub.InstanceSpec{Env: map[string]string{"A": "b"}})
	var un *ErrAgentUnavailable
	if !errors.As(err, &un) || un.Reason != "start_timeout" {
		t.Fatalf("Dial = %v, want unavailable start_timeout", err)
	}
}

// TestAgentRelayStopInstance404IsSuccess: DELETE /c/<id>/u/<key> is 204 on
// success; an instance the router no longer knows (404, instance_not_found)
// is stopped already; a 503 is unavailable; a 404 for an unknown container
// is no confirmed stop.
func TestAgentRelayStopInstance404IsSuccess(t *testing.T) {
	s, _, stub := newAgentRelayEnv(t)
	relay := agentRelay{s: s}
	ctx := context.Background()
	if res, err := relay.StopInstance(ctx, "ctr_agent", "abc123"); err != nil || res != acphub.StopRemoved {
		t.Fatalf("204: %v, %v", res, err)
	}
	stub.mu.Lock()
	stub.deleteStatus, stub.deleteReason = http.StatusNotFound, "instance_not_found"
	stub.mu.Unlock()
	if res, err := relay.StopInstance(ctx, "ctr_agent", "abc123"); err != nil || res != acphub.StopNotFound {
		t.Fatalf("404: %v, %v", res, err)
	}
	stub.mu.Lock()
	stub.deleteStatus, stub.deleteReason = http.StatusServiceUnavailable, "start_timeout"
	deletes := stub.deletes
	stub.mu.Unlock()
	var un *ErrAgentUnavailable
	if res, err := relay.StopInstance(ctx, "ctr_agent", "abc123"); !errors.As(err, &un) || un.Reason != "start_timeout" || res != acphub.StopUnknown {
		t.Fatalf("503 = %v, %v", res, err)
	}
	if len(deletes) < 2 || deletes[0] != "/c/ctr_agent/u/abc123" {
		t.Fatalf("deletes = %v", deletes)
	}
	stub.mu.Lock()
	stub.deleteStatus, stub.deleteReason = http.StatusServiceUnavailable, "final_push_failed"
	stub.mu.Unlock()
	if _, err := relay.StopInstance(ctx, "ctr_agent", "abc123"); !errors.As(err, &un) || un.Reason != "final_push_failed" {
		t.Fatalf("503 final_push_failed = %v", err)
	}
	stub.mu.Lock()
	stub.deleteStatus, stub.deleteReason = http.StatusNotFound, ""
	stub.mu.Unlock()
	if _, err := relay.StopInstance(ctx, "ctr_agent", "abc123"); !errors.Is(err, mcpgw.ErrContainerNotFound) {
		t.Fatalf("404 for an unknown container = %v, want ErrContainerNotFound", err)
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

func (f *agentRouterStub) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// TestAgentRelayDialReturnsBootID: the boot id of the 101 comes back.
func TestAgentRelayDialReturnsBootID(t *testing.T) {
	s, _, _ := newAgentRelayEnv(t)
	conn, boot, err := agentRelay{s: s}.Dial(context.Background(), "ctr_agent", "k", acphub.InstanceSpec{Env: map[string]string{"A": "b"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	_ = conn.Close()
	if boot != stubBootID {
		t.Fatalf("boot id = %q", boot)
	}
}

func enableAgentFeatures(s *Server, features ...string) {
	s.AgentFeatures = newAgentFeaturesRegistry()
	s.AgentFeatures.Set("srv_wl", features)
}

// TestAgentRelayLastStderrNeedsFeature: a server without instance_last_stderr
// is ErrRelayUnsupported, with no request to the router.
func TestAgentRelayLastStderrNeedsFeature(t *testing.T) {
	s, _, stub := newAgentRelayEnv(t)
	enableAgentFeatures(s, "workload_agent")
	if _, err := (agentRelay{s: s}).LastStderr(context.Background(), "ctr_agent", "k"); !errors.Is(err, acphub.ErrRelayUnsupported) {
		t.Fatalf("LastStderr = %v, want ErrRelayUnsupported", err)
	}
	if n := stub.callCount(); n != 0 {
		t.Fatalf("router calls = %d, want 0", n)
	}
}

func TestAgentRelayLastStderrMapsErrors(t *testing.T) {
	s, fake, stub := newAgentRelayEnv(t)
	enableAgentFeatures(s, "instance_last_stderr")
	relay := agentRelay{s: s}
	ctx := context.Background()

	tail, err := relay.LastStderr(ctx, "ctr_agent", "k")
	if err != nil || tail != (acphub.Tail{Text: "oops", BootID: stubBootID, Live: true}) {
		t.Fatalf("200 = %+v %v", tail, err)
	}
	if tail, err = relay.LastStderr(ctx, "ctr_agent", "gone"); !errors.Is(err, acphub.ErrInstanceGone) || tail.BootID != stubBootID {
		t.Fatalf("404 = %+v %v, want ErrInstanceGone with the boot id", tail, err)
	}
	// The agent is not connected: the route lookup fails.
	fake.edit(func(f *fakeContainerPortal) {
		f.routeErr = &portal.ContainerUnavailableError{Reason: portal.ContainerUnavailableAgentOffline}
	})
	if _, err = relay.LastStderr(ctx, "ctr_agent", "k"); !errors.Is(err, acphub.ErrRouterUnreachable) {
		t.Fatalf("offline = %v, want ErrRouterUnreachable", err)
	}
	fake.edit(func(f *fakeContainerPortal) { f.routeErr = nil })
	// A router 503.
	stub.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		stubRouterRefusal(w, http.StatusServiceUnavailable, "container.unavailable", "start_timeout")
	})
	if _, err = relay.LastStderr(ctx, "ctr_agent", "k"); !errors.Is(err, acphub.ErrRouterUnreachable) {
		t.Fatalf("503 = %v, want ErrRouterUnreachable", err)
	}
	// No answer at all.
	stub.srv.Close()
	if _, err = relay.LastStderr(ctx, "ctr_agent", "k"); !errors.Is(err, acphub.ErrRouterUnreachable) {
		t.Fatalf("refused = %v, want ErrRouterUnreachable", err)
	}
}

// TestAgentRelayMaskNeedsFeature: a server without instance_mask is
// portal.ErrMaskUnsupported, with no request to the router.
func TestAgentRelayMaskNeedsFeature(t *testing.T) {
	s, _, stub := newAgentRelayEnv(t)
	enableAgentFeatures(s, "instance_last_stderr")
	_, err := agentRelay{s: s}.MaskInstance(context.Background(), "ctr_agent", "k", []mcpgw.MaskValue{{Name: "a", Value: "bbbbbbbb"}})
	if !errors.Is(err, portal.ErrMaskUnsupported) {
		t.Fatalf("MaskInstance = %v, want ErrMaskUnsupported", err)
	}
	if n := stub.callCount(); n != 0 {
		t.Fatalf("router calls = %d, want 0", n)
	}
}

func TestAgentRelayMaskInstanceMapsErrors(t *testing.T) {
	s, _, stub := newAgentRelayEnv(t)
	enableAgentFeatures(s, "instance_mask")
	relay := agentRelay{s: s}
	ctx := context.Background()
	vals := []mcpgw.MaskValue{{Name: "a", Value: "bbbbbbbb"}}
	if n, err := relay.MaskInstance(ctx, "ctr_agent", "k", vals); err != nil || n != 1 {
		t.Fatalf("200 = %d, %v", n, err)
	}
	if _, err := relay.MaskInstance(ctx, "ctr_agent", "gone", vals); !errors.Is(err, acphub.ErrInstanceGone) {
		t.Fatalf("404 = %v, want ErrInstanceGone", err)
	}
	stub.srv.Close()
	if _, err := relay.MaskInstance(ctx, "ctr_agent", "k", vals); !errors.Is(err, acphub.ErrRouterUnreachable) {
		t.Fatalf("refused = %v, want ErrRouterUnreachable", err)
	}
}

// TestAsAgentErrorAreaLeased: the router's 503 area_leased is the hub's
// ErrStateAreaLeased and still an ErrAgentUnavailable with its reason; any
// other 503 is only the latter.
func TestAsAgentErrorAreaLeased(t *testing.T) {
	err := asAgentError(&mcpgw.UnavailableError{Reason: "area_leased"})
	var un *ErrAgentUnavailable
	if !errors.Is(err, acphub.ErrStateAreaLeased) || !errors.As(err, &un) || un.Reason != "area_leased" {
		t.Fatalf("area_leased = %v", err)
	}
	err = asAgentError(&mcpgw.UnavailableError{Reason: "sync_failed"})
	if errors.Is(err, acphub.ErrStateAreaLeased) || !errors.As(err, &un) || un.Reason != "sync_failed" {
		t.Fatalf("sync_failed = %v", err)
	}
}
