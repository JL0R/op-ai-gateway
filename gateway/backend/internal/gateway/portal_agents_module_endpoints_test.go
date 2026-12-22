// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func setAgentsSwitch(t *testing.T, settings portal.SystemSettingsStore, on bool) {
	t.Helper()
	val := "false"
	if on {
		val = "true"
	}
	if err := settings.SetSystemSetting(context.Background(), "agents_enabled", val, time.Time{}); err != nil {
		t.Fatal(err)
	}
}

func TestAgentsModuleProbe(t *testing.T) {
	for _, c := range []struct{ agents, workload, want bool }{
		{false, false, false}, {true, false, false}, {false, true, false}, {true, true, true},
	} {
		env := newModuleOffEnv(t, false, false)
		setAgentsSwitch(t, env.settings, c.agents)
		setWorkloadSwitch(t, env.settings, c.workload)
		var got struct {
			Enabled  bool `json:"enabled"`
			OwnRight bool `json:"can_create_own_agents"`
		}
		// Any signed-in user may ask, the module on or off.
		doGroupReq(t, env.srv, env.stranger, http.MethodGet, "/api/portal/agents/enabled", nil, http.StatusOK, &got)
		if got.Enabled != c.want || got.OwnRight {
			t.Fatalf("agents=%v workload=%v: probe = %+v, want enabled %v and no own-agents right", c.agents, c.workload, got, c.want)
		}
	}
	env := newModuleOffEnv(t, false, false)
	doGroupReq(t, env.srv, env.stranger, http.MethodPost, "/api/portal/agents/enabled", nil, http.StatusMethodNotAllowed, nil)
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/portal/agents/enabled", strings.NewReader("")))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated probe = %d, want 401", rec.Code)
	}
}

func TestAgentsModuleProbeReadErrorFailsClosed(t *testing.T) {
	fail := &atomic.Bool{}
	srv, dir := newAuthTestServerWithDeps(t, nil, func(d *portal.ServiceDeps) {
		d.SystemSettings = failingSettings{portal.NewMemorySystemSettings(), fail}
	})
	env := newRolesEndpointEnvOn(t, srv, dir)
	fail.Store(true)
	var got struct {
		Enabled bool `json:"enabled"`
	}
	doGroupReq(t, srv, env.stranger, http.MethodGet, "/api/portal/agents/enabled", nil, http.StatusOK, &got)
	if got.Enabled {
		t.Fatal("probe enabled on a read error, want fail closed")
	}
}

func TestRequireAgentsModuleAnswers409(t *testing.T) {
	env := newModuleOffEnv(t, false, false)
	guarded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !env.srv.requireAgentsModule(w, r) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	call := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		guarded.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", strings.NewReader("")))
		return rec
	}
	rec := call()
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"agents.module_disabled"`) {
		t.Fatalf("module off = %d %s, want 409 agents.module_disabled", rec.Code, rec.Body.String())
	}
	setAgentsSwitch(t, env.settings, true)
	if rec := call(); rec.Code != http.StatusConflict {
		t.Fatalf("agents on, workload off = %d, want 409", rec.Code)
	}
	setWorkloadSwitch(t, env.settings, true)
	if rec := call(); rec.Code != http.StatusNoContent {
		t.Fatalf("module on = %d, want 204", rec.Code)
	}
}

func TestServerUserAgentsAllowedEndpoint(t *testing.T) {
	env := newModuleOffEnv(t, false, false)
	seedWorkloadServer(t, env, "srv_wl", []string{routing.ServerRoleWorkload})
	const path = "/api/portal/servers/srv_wl/user-agents"
	call := func(c *http.Cookie, method, p, body string) (int, string) {
		rec := doJSON(t, env.srv, c, method, p, body)
		if rec.Code >= 400 {
			return rec.Code, errorCode(t, rec)
		}
		return rec.Code, ""
	}
	if code, ec := call(env.owner, http.MethodPut, path, `{"allowed":true}`); code != http.StatusConflict || ec != "workload.module_disabled" {
		t.Fatalf("module off = %d %q", code, ec)
	}
	setWorkloadSwitch(t, env.settings, true)
	rec := doJSON(t, env.srv, env.owner, http.MethodPut, path, `{"allowed":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}
	var dto portal.ServerDTO
	decodeRolesBody(t, rec, &dto)
	if dto.Workload == nil || !dto.Workload.UserAgentsAllowed {
		t.Fatalf("workload = %+v", dto.Workload)
	}
	if code, _ := call(env.owner, http.MethodPut, path, `{`); code != http.StatusBadRequest {
		t.Fatalf("bad json = %d", code)
	}
	if code, _ := call(env.owner, http.MethodGet, path, ``); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", code)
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
		if code, ec := call(c.cookie, http.MethodPut, "/api/portal/servers/"+c.id+"/user-agents", `{"allowed":false}`); code != http.StatusNotFound || ec != "server.not_found" {
			t.Fatalf("%s PUT = %d %q, want 404 server.not_found", name, code, ec)
		}
	}
}

func TestGroupManagerRequestCarriesOwnAgentsRight(t *testing.T) {
	r := groupManagerRequest{CanCreateOwnAgents: true}
	if !r.perms().CanCreateOwnAgents {
		t.Fatal("perms() dropped can_create_own_agents")
	}
}
