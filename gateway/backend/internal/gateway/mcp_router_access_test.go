// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"testing"
)

// fakeMcpRoutes serves workload container definitions by id.
type fakeMcpRoutes struct {
	routing.Store
	containers map[string]routing.WorkloadContainer
	servers    map[string]routing.McpServer // by container id
}

func (f fakeMcpRoutes) McpServerByContainer(_ context.Context, containerID string) (routing.McpServer, error) {
	srv, ok := f.servers[containerID]
	if !ok {
		return routing.McpServer{}, store.ErrNotFound
	}
	return srv, nil
}

func (f fakeMcpRoutes) WorkloadContainer(_ context.Context, id string) (routing.WorkloadContainer, error) {
	c, ok := f.containers[id]
	if !ok {
		return routing.WorkloadContainer{}, store.ErrNotFound
	}
	return c, nil
}

// fakeMcpEnvPortal answers McpInstanceEnv with a fixed error.
type fakeMcpEnvPortal struct {
	portal.API
	err error
}

func (f fakeMcpEnvPortal) McpInstanceEnv(context.Context, auth.Token, routing.McpServer) (map[string]string, int, string, error) {
	if f.err != nil {
		return nil, 0, "", f.err
	}
	return map[string]string{"OP_USER_ID": "usr_a"}, 3, "hash", nil
}

// newMcpRouterAccessEnv is a server whose portal routes every container to an
// HTTP/2-capable TLS router, with one stdio MCP definition (no port) and one
// generic definition.
func newMcpRouterAccessEnv(t *testing.T) (*Server, *fakeContainerPortal, *httptest.Server, chan int) {
	t.Helper()
	protos := make(chan int, 4)
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protos <- r.ProtoMajor
		_, _ = io.WriteString(w, r.URL.Path+" "+r.Header.Get("Authorization"))
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	t.Cleanup(upstream.Close)
	port := 8080
	fake := &fakeContainerPortal{
		route: portal.ContainerRouterTarget{BaseURL: upstream.URL, TLS: true, ServerName: "example.com", Token: containerProxyRouterToken},
	}
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstream.Certificate().Raw}))
	s := &Server{
		Portal: fake,
		Routes: fakeMcpRoutes{containers: map[string]routing.WorkloadContainer{
			"ctr_mcp":     {ID: "ctr_mcp", Slug: "mcp-one", ServerID: "srv_wl", WorkloadType: routing.WorkloadTypeMcp, StartupTimeoutSeconds: 30, Mode: routing.WorkloadModeOnDemand},
			"ctr_generic": {ID: "ctr_generic", Slug: "app-two", ServerID: "srv_wl", Port: &port, WorkloadType: routing.WorkloadTypeGeneric},
		}, servers: map[string]routing.McpServer{}},
		containerRouter: newContainerRouterClient(func(context.Context) (string, error) { return ca, nil }),
	}
	return s, fake, upstream, protos
}

// TestMcpRouterAccessResolvesTheContainerRouter: a container MCP server is
// reached at <router>/c/<container id> with the router token, over the
// container router transport (the agent's leaf verified, HTTP/1.1 even when
// the router offers HTTP/2, since the stdio relay is an upgrade), the same
// transport on every route so pooled sessions stay valid, the container URL's
// header budget, and always-on for a pinned container.
func TestMcpRouterAccessResolvesTheContainerRouter(t *testing.T) {
	s, _, upstream, protos := newMcpRouterAccessEnv(t)
	access := mcpRouterAccess{s: s}
	target, err := access.Route(context.Background(), "ctr_mcp")
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if target.BaseURL != upstream.URL+"/c/ctr_mcp" || target.Token != containerProxyRouterToken || target.Client == nil {
		t.Fatalf("target = %+v", target)
	}
	resp, err := target.Client.Get(target.BaseURL + "/stdio")
	if err != nil {
		t.Fatalf("GET through the target client: %v", err)
	}
	_ = resp.Body.Close()
	if p := <-protos; p != 1 {
		t.Fatalf("the router client spoke HTTP/%d, want HTTP/1.1", p)
	}
	again, err := access.Route(context.Background(), "ctr_mcp")
	if err != nil || again.Client.Transport != target.Client.Transport {
		t.Fatalf("second Route: transport %p vs %p, err %v", again.Client.Transport, target.Client.Transport, err)
	}
	if target.StartBudget != s.containerHeaderBudget(routing.WorkloadContainer{StartupTimeoutSeconds: 30}) || target.AlwaysOn {
		t.Fatalf("budget %v, always on %v", target.StartBudget, target.AlwaysOn)
	}
	s.Routes.(fakeMcpRoutes).containers["ctr_pinned"] = routing.WorkloadContainer{ID: "ctr_pinned", ServerID: "srv_wl", WorkloadType: routing.WorkloadTypeMcp, Mode: routing.WorkloadModePinned}
	if pinned, err := access.Route(context.Background(), "ctr_pinned"); err != nil || !pinned.AlwaysOn {
		t.Fatalf("pinned route: %+v %v", pinned, err)
	}
}

// TestMcpRouterAccessPerUserIsNeverAlwaysOn: a per_user definition runs no
// container of its own (the agent's protected() is false for it), so even
// under force_running listing it can cold-start the lister's instance and
// must keep the on-demand list cadence; a shared server under force_running
// stays always-on.
func TestMcpRouterAccessPerUserIsNeverAlwaysOn(t *testing.T) {
	s, _, _, _ := newMcpRouterAccessEnv(t)
	routes := s.Routes.(fakeMcpRoutes)
	for id, identity := range map[string]string{"ctr_forced_shared": "none", "ctr_forced_per_user": "per_user"} {
		routes.containers[id] = routing.WorkloadContainer{ID: id, ServerID: "srv_wl", WorkloadType: routing.WorkloadTypeMcp, Mode: routing.WorkloadModeManual, AdminState: routing.WorkloadAdminForceRunning}
		routes.servers[id] = routing.McpServer{ID: "mcp_" + id, Kind: "container", ContainerID: id, Settings: json.RawMessage(`{"identity":"` + identity + `"}`)}
	}
	access := mcpRouterAccess{s: s}
	if shared, err := access.Route(context.Background(), "ctr_forced_shared"); err != nil || !shared.AlwaysOn {
		t.Fatalf("force-running shared route: %+v %v", shared, err)
	}
	if perUser, err := access.Route(context.Background(), "ctr_forced_per_user"); err != nil || perUser.AlwaysOn {
		t.Fatalf("force-running per_user route: always on %v, err %v", perUser.AlwaysOn, err)
	}
}

// TestMcpRouterAccessRefusals maps the gateway's own refusals to the
// unavailable reasons of the tool error and passes other failures on.
func TestMcpRouterAccessRefusals(t *testing.T) {
	rows := []struct {
		name        string
		container   string
		edit        func(*fakeContainerPortal)
		wantReason  string
		wantPlain   bool
		wantRouteOK bool
	}{
		{name: "workload module off", container: "ctr_mcp", edit: func(f *fakeContainerPortal) { f.moduleOff = true }, wantReason: "module_disabled"},
		{name: "unknown container", container: "ctr_gone", wantReason: "not_found"},
		{name: "generic definition", container: "ctr_generic", wantPlain: true},
		{name: "force stopped", container: "ctr_mcp", edit: func(f *fakeContainerPortal) {
			f.routeErr = &portal.ContainerUnavailableError{Reason: portal.ContainerUnavailableForceStopped}
		}, wantReason: "force_stopped"},
		{name: "agent offline", container: "ctr_mcp", edit: func(f *fakeContainerPortal) {
			f.routeErr = &portal.ContainerUnavailableError{Reason: portal.ContainerUnavailableAgentOffline}
		}, wantReason: "agent_offline"},
		{name: "store error", container: "ctr_mcp", edit: func(f *fakeContainerPortal) { f.routeErr = errors.New("store down") }, wantPlain: true},
		{name: "unusable base url", container: "ctr_mcp", edit: func(f *fakeContainerPortal) { f.route.BaseURL = "::bad" }, wantReason: "agent_offline"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			s, fake, _, _ := newMcpRouterAccessEnv(t)
			if row.edit != nil {
				fake.edit(row.edit)
			}
			_, err := mcpRouterAccess{s: s}.Route(context.Background(), row.container)
			var un *mcpgw.UnavailableError
			switch {
			case row.wantPlain:
				if err == nil || errors.As(err, &un) {
					t.Fatalf("err = %v, want a plain error", err)
				}
			case !errors.As(err, &un) || un.Reason != row.wantReason:
				t.Fatalf("err = %v, want unavailable %q", err, row.wantReason)
			}
		})
	}
}

// TestMcpInstanceEnvMapsCredentialsMissing: the portal's missing-credential
// error reaches the MCP core as mcpgw.ErrCredentialsMissing; the environment
// passes through.
func TestMcpInstanceEnvMapsCredentialsMissing(t *testing.T) {
	user := auth.Token{ID: "tok", UserID: "usr_a"}
	_, _, _, err := mcpInstanceEnv{p: fakeMcpEnvPortal{err: portal.ErrMcpCredentialsMissing}}.McpInstanceEnv(context.Background(), user, routing.McpServer{})
	if !errors.Is(err, mcpgw.ErrCredentialsMissing) {
		t.Fatalf("err = %v", err)
	}
	env, version, hash, err := mcpInstanceEnv{p: fakeMcpEnvPortal{}}.McpInstanceEnv(context.Background(), user, routing.McpServer{})
	if err != nil || env["OP_USER_ID"] != "usr_a" || version != 3 || hash != "hash" {
		t.Fatalf("env = %v %d %q %v", env, version, hash, err)
	}
}

// TestNewWiresTheMcpMinterWithThePublicURL: the minter signs with the public
// URL the server got, the same value main hands the portal (SetMcpPublicURL),
// so iss/aud and the containers' OP_GATEWAY_ISSUER/AUDIENCE agree.
func TestNewWiresTheMcpMinterWithThePublicURL(t *testing.T) {
	routes := routing.NewMemoryStore()
	svc := portal.NewService(portal.ServiceDeps{Routes: routes})
	s := New(ServerDeps{Routes: routes, Portal: svc, PublicURL: "https://gw.example"})
	if s.mcp == nil || s.mcpMinter == nil {
		t.Fatal("the MCP gateway or its minter is not wired")
	}
	if s.mcpMinter.publicURL != "https://gw.example" {
		t.Fatalf("minter public URL = %q", s.mcpMinter.publicURL)
	}
}
