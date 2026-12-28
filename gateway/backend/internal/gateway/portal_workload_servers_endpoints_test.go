// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"net/http"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
	"time"
)

// seedWorkloadServer adds a workload-role server linked to the env's admin group.
func seedWorkloadServer(t *testing.T, env moduleOffEnv, id string, roles []string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	if err := env.srv.Routes.CreateAIServer(ctx, routing.AIServer{
		ID: id, Name: id, Domain: id + ".example.test", Status: routing.ServerStatusActive,
		Roles: roles, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.srv.Routes.SetServerAdminGroup(ctx, id, env.adminGroupID); err != nil {
		t.Fatal(err)
	}
}

// waitPortalPolicySideEffects registers a cleanup that waits for the
// background access-policy reconciles a request started (the kinds, role and
// router-port writes start one), so none outlives the test.
func waitPortalPolicySideEffects(t *testing.T, srv *Server) {
	t.Helper()
	if p, ok := srv.Portal.(*portal.Service); ok {
		t.Cleanup(p.WaitPolicySideEffects)
	}
}

func TestWorkloadServersListEndpoint(t *testing.T) {
	env := newModuleOffEnv(t, false, false)
	seedWorkloadServer(t, env, "srv_wl", []string{routing.ServerRoleWorkload})

	if got := env.code(t, http.MethodGet, "/api/portal/workload-servers", http.StatusConflict); got != "workload.module_disabled" {
		t.Fatalf("module off code = %q", got)
	}
	setWorkloadSwitch(t, env.settings, true)
	var list portal.ServerListResponse
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/workload-servers", nil, http.StatusOK, &list)
	if len(list.Data) != 1 || list.Data[0].ID != "srv_wl" || list.Data[0].Workload == nil {
		t.Fatalf("list = %+v, want only srv_wl with a workload block", list.Data)
	}
	var none portal.ServerListResponse
	doGroupReq(t, env.srv, env.aiMgr, http.MethodGet, "/api/portal/workload-servers", nil, http.StatusOK, &none)
	if len(none.Data) != 0 {
		t.Fatalf("AI-only co-manager sees %v", none.Data)
	}
	if rec := doJSON(t, env.srv, env.owner, http.MethodPost, "/api/portal/workload-servers", `{}`); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d, want 405", rec.Code)
	}
}

func TestServerWorkloadKindsEndpointPut(t *testing.T) {
	env := newModuleOffEnv(t, false, false)
	waitPortalPolicySideEffects(t, env.srv)
	seedWorkloadServer(t, env, "srv_wl", []string{routing.ServerRoleWorkload})
	put := func(c *http.Cookie, id, body string) (int, string) {
		rec := doJSON(t, env.srv, c, http.MethodPut, "/api/portal/servers/"+id+"/workload-kinds", body)
		if rec.Code == http.StatusOK {
			return rec.Code, ""
		}
		return rec.Code, errorCode(t, rec)
	}
	if code, ec := put(env.owner, "srv_wl", `{"kinds":[{"kind":"docker"}]}`); code != http.StatusConflict || ec != "workload.module_disabled" {
		t.Fatalf("module off = %d %q", code, ec)
	}
	setWorkloadSwitch(t, env.settings, true)

	rec := doJSON(t, env.srv, env.owner, http.MethodPut, "/api/portal/servers/srv_wl/workload-kinds", `{"kinds":[{"kind":"vm","hypervisor":"qemu"},{"kind":"docker"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}
	var dto portal.ServerDTO
	decodeRolesBody(t, rec, &dto)
	if dto.Workload == nil || len(dto.Workload.Kinds) != 2 || dto.Workload.Kinds[0].Kind != "docker" || dto.Workload.Kinds[1].Hypervisor != "qemu" {
		t.Fatalf("workload = %+v", dto.Workload)
	}
	for body, want := range map[string]string{
		`{"kinds":[{"kind":"vm"}]}`:                         "workload.hypervisor_required",
		`{"kinds":[{"kind":"lxc"}]}`:                        "workload.kind_unknown",
		`{"kinds":[{"kind":"vm","hypervisor":"xen"}]}`:      "workload.hypervisor_unknown",
		`{"kinds":[{"kind":"docker","hypervisor":"qemu"}]}`: "workload.hypervisor_unexpected",
	} {
		if code, ec := put(env.owner, "srv_wl", body); code != http.StatusBadRequest || ec != want {
			t.Fatalf("%s = %d %q, want 400 %s", body, code, ec, want)
		}
	}
	if code, _ := put(env.owner, "srv_wl", `{`); code != http.StatusBadRequest {
		t.Fatalf("bad json = %d", code)
	}
	// Not found: unknown id, a server without the role, a caller without the workload side.
	for name, c := range map[string]struct {
		cookie *http.Cookie
		id     string
	}{
		"unknown":  {env.owner, "srv_missing"},
		"no role":  {env.owner, env.aiServer},
		"ai-only":  {env.aiMgr, "srv_wl"},
		"stranger": {env.stranger, "srv_wl"},
	} {
		if code, _ := put(c.cookie, c.id, `{"kinds":[{"kind":"docker"}]}`); code != http.StatusNotFound {
			t.Fatalf("%s = %d, want 404", name, code)
		}
	}
	if rec := doJSON(t, env.srv, env.owner, http.MethodGet, "/api/portal/servers/srv_wl/workload-kinds", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d, want 405", rec.Code)
	}
}

func TestServerWorkloadRouterEndpoints(t *testing.T) {
	// A cipher, so the router token can be sealed on rotation.
	cipher, err := capture.New(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	settings := portal.NewMemorySystemSettings()
	srv, dir := newAuthTestServerWithDeps(t, nil, func(d *portal.ServiceDeps) { d.SystemSettings = settings; d.Cipher = cipher })
	waitPortalPolicySideEffects(t, srv)
	env := moduleOffEnv{rolesEndpointEnv: newRolesEndpointEnvOn(t, srv, dir), settings: settings}
	env.set(t, false, false)
	seedWorkloadServer(t, env, "srv_wl", []string{routing.ServerRoleWorkload})
	const base = "/api/portal/servers/srv_wl/workload-router"
	call := func(c *http.Cookie, method, path, body string) (int, string) {
		rec := doJSON(t, env.srv, c, method, path, body)
		if rec.Code >= 400 {
			return rec.Code, errorCode(t, rec)
		}
		return rec.Code, ""
	}
	if code, ec := call(env.owner, http.MethodPut, base, `{"port":9001}`); code != http.StatusConflict || ec != "workload.module_disabled" {
		t.Fatalf("module off PUT = %d %q", code, ec)
	}
	if code, ec := call(env.owner, http.MethodPost, base+"/rotate", ``); code != http.StatusConflict || ec != "workload.module_disabled" {
		t.Fatalf("module off rotate = %d %q", code, ec)
	}
	setWorkloadSwitch(t, env.settings, true)

	rec := doJSON(t, env.srv, env.owner, http.MethodPut, base, `{"port":9001}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}
	var dto portal.ServerDTO
	decodeRolesBody(t, rec, &dto)
	if dto.Workload == nil || dto.Workload.RouterPort != 9001 {
		t.Fatalf("workload = %+v", dto.Workload)
	}
	for _, body := range []string{`{"port":22}`, `{"port":1023}`, `{"port":65536}`, `{"port":-1}`} {
		if code, ec := call(env.owner, http.MethodPut, base, body); code != http.StatusBadRequest || ec != "server.workload_router_port_invalid" {
			t.Fatalf("%s = %d %q", body, code, ec)
		}
	}
	if code, _ := call(env.owner, http.MethodPut, base, `{`); code != http.StatusBadRequest {
		t.Fatalf("bad json = %d", code)
	}
	if code, _ := call(env.owner, http.MethodPost, base+"/rotate", ``); code != http.StatusNoContent {
		t.Fatalf("rotate = %d", code)
	}
	if code, _ := call(env.owner, http.MethodGet, base, ``); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", code)
	}
	if code, _ := call(env.owner, http.MethodGet, base+"/rotate", ``); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET rotate = %d", code)
	}
	for name, c := range map[string]struct {
		cookie *http.Cookie
		id     string
	}{
		"unknown":  {env.owner, "srv_missing"},
		"no role":  {env.owner, env.aiServer},
		"ai-only":  {env.aiMgr, "srv_wl"},
		"stranger": {env.stranger, "srv_wl"},
	} {
		p := "/api/portal/servers/" + c.id + "/workload-router"
		if code, _ := call(c.cookie, http.MethodPut, p, `{"port":9002}`); code != http.StatusNotFound {
			t.Fatalf("%s PUT = %d, want 404", name, code)
		}
		if code, _ := call(c.cookie, http.MethodPost, p+"/rotate", ``); code != http.StatusNotFound {
			t.Fatalf("%s rotate = %d, want 404", name, code)
		}
	}
}

func TestPortalServerWorkloadIsolationEndpoint(t *testing.T) {
	env := newModuleOffEnv(t, false, false)
	seedWorkloadServer(t, env, "srv_wl", []string{routing.ServerRoleWorkload})
	const path = "/api/portal/servers/srv_wl/workload-isolation"
	call := func(c *http.Cookie, method, p, body string) (int, string) {
		rec := doJSON(t, env.srv, c, method, p, body)
		if rec.Code >= 400 {
			return rec.Code, errorCode(t, rec)
		}
		return rec.Code, ""
	}
	if code, ec := call(env.owner, http.MethodPut, path, `{"isolation":"vm"}`); code != http.StatusConflict || ec != "workload.module_disabled" {
		t.Fatalf("module off = %d %q", code, ec)
	}
	setWorkloadSwitch(t, env.settings, true)
	rec := doJSON(t, env.srv, env.owner, http.MethodPut, path, `{"isolation":"vm"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}
	var dto portal.ServerDTO
	decodeRolesBody(t, rec, &dto)
	if dto.ID != "srv_wl" || dto.Workload == nil || dto.Workload.IsolationPolicy != "vm" {
		t.Fatalf("workload = %+v", dto.Workload)
	}
	if code, ec := call(env.owner, http.MethodGet, path, ``); code != http.StatusMethodNotAllowed || ec != "request.method_not_allowed" {
		t.Fatalf("GET = %d %q", code, ec)
	}
	if code, _ := call(env.owner, http.MethodPut, path, `{`); code != http.StatusBadRequest {
		t.Fatalf("bad json = %d", code)
	}
	for _, body := range []string{`{"isolation":"kata"}`, `{"isolation":"VM"}`, `{}`} {
		if code, ec := call(env.owner, http.MethodPut, path, body); code != http.StatusBadRequest || ec != "workload.isolation_invalid" {
			t.Fatalf("%s = %d %q, want 400 workload.isolation_invalid", body, code, ec)
		}
	}
	for name, c := range map[string]struct {
		cookie *http.Cookie
		id     string
	}{
		"unknown":  {env.owner, "srv_missing"},
		"no role":  {env.owner, env.aiServer},
		"ai-only":  {env.aiMgr, "srv_wl"},
		"stranger": {env.stranger, "srv_wl"},
	} {
		if code, ec := call(c.cookie, http.MethodPut, "/api/portal/servers/"+c.id+"/workload-isolation", `{"isolation":"container"}`); code != http.StatusNotFound || ec != "server.not_found" {
			t.Fatalf("%s PUT = %d %q, want 404 server.not_found", name, code, ec)
		}
	}
}
