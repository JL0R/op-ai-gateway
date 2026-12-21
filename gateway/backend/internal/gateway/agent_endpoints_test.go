// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"strings"
	"testing"
	"time"
)

type agentEndpointEnv struct {
	moduleOffEnv
	dir *portal.MemoryDirectory
}

// newAgentEndpointEnv is a workload server owned by the owner, with both the
// workload and the agents module on and a bearer token (secret "own-secret",
// gateway:use) for the owner.
func newAgentEndpointEnv(t *testing.T) agentEndpointEnv {
	t.Helper()
	return newAgentEndpointEnvWith(t, nil)
}

// newAgentEndpointEnvWith is newAgentEndpointEnv with extra service deps.
func newAgentEndpointEnvWith(t *testing.T, adjust func(*portal.ServiceDeps)) agentEndpointEnv {
	t.Helper()
	settings := portal.NewMemorySystemSettings()
	srv, dir := newAuthTestServerWithDeps(t, nil, func(d *portal.ServiceDeps) {
		d.SystemSettings = settings
		d.SettingsVolatile = true
		if adjust != nil {
			adjust(d)
		}
	})
	env := agentEndpointEnv{moduleOffEnv: moduleOffEnv{rolesEndpointEnv: newRolesEndpointEnvOn(t, srv, dir), settings: settings}, dir: dir}
	seedWorkloadServer(t, env.moduleOffEnv, "srv_wl", []string{routing.ServerRoleWorkload})
	setWorkloadSwitch(t, settings, true)
	setAgentsSwitch(t, settings, true)
	now := time.Now().UTC()
	if err := dir.CreatePlainToken(context.Background(), store.TokenRecord{
		ID: "tok_agent_owner", UserID: "usr_owner", Name: "owner", Status: store.TokenStatusActive,
		Scopes: `["gateway:use"]`, CreatedAt: now, UpdatedAt: now, AgentAccess: "all",
	}, "own-secret"); err != nil {
		t.Fatal(err)
	}
	return env
}

func agentBody(mutate func(map[string]any)) string {
	m := map[string]any{"slug": "codex", "name": "Codex", "server_id": "srv_wl", "image": endpointContainerImage, "memory_mb": 256}
	if mutate != nil {
		mutate(m)
	}
	raw, _ := json.Marshal(m)
	return string(raw)
}

func TestPortalAgentTemplateRoutes(t *testing.T) {
	env := newAgentEndpointEnv(t)
	do := func(method, path, body string) (int, string, []byte) {
		rec := doJSON(t, env.srv, env.owner, method, path, body)
		code := ""
		if rec.Code >= 400 {
			code = errorCode(t, rec)
		}
		return rec.Code, code, rec.Body.Bytes()
	}
	const base = "/api/portal/agents"

	for body, want := range map[string]string{
		agentBody(func(m map[string]any) { m["slug"] = "X" }):                        "agents.slug_invalid",
		agentBody(func(m map[string]any) { m["repo_url"] = "http://git.example/r" }): "agents.repo_url_invalid",
		agentBody(func(m map[string]any) { m["repo_hosts"] = []string{"a b"} }):      "agents.repo_hosts_invalid",
		agentBody(func(m map[string]any) { m["max_sessions"] = 201 }):                "agents.max_sessions_invalid",
		agentBody(func(m map[string]any) { m["approval_wait_seconds"] = 59 }):        "agents.timeout_invalid",
		agentBody(func(m map[string]any) { m["approval"] = "never" }):                "agents.approval_invalid",
		agentBody(func(m map[string]any) { m["image"] = "nginx:1" }):                 "container.image_digest_required",
		agentBody(func(m map[string]any) { m["server_id"] = "srv_missing" }):         "server.not_found",
		agentBody(func(m map[string]any) { m["personal"] = true }):                   "agents.own_not_allowed",
	} {
		if code, ec, _ := do(http.MethodPost, base, body); ec != want {
			t.Fatalf("%s = %d %q, want %s", body, code, ec, want)
		}
	}
	if code, _, _ := do(http.MethodPost, base, `{`); code != http.StatusBadRequest {
		t.Fatalf("bad json = %d", code)
	}

	code, _, raw := do(http.MethodPost, base, agentBody(nil))
	if code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, raw)
	}
	var dto portal.AgentTemplateDTO
	if err := json.Unmarshal(raw, &dto); err != nil || !strings.HasPrefix(dto.ID, "agt_") || dto.MaxSessions != 10 || dto.Container == nil {
		t.Fatalf("dto = %+v %v", dto, err)
	}
	if _, ec, _ := do(http.MethodPost, base, agentBody(nil)); ec != "agents.slug_taken" {
		t.Fatalf("duplicate slug = %q", ec)
	}

	item := base + "/" + dto.ID
	for _, p := range []string{base, item, base + "?usable=1"} {
		if code, _, raw := do(http.MethodGet, p, ""); code != http.StatusOK || !strings.Contains(string(raw), dto.ID) {
			t.Fatalf("GET %s = %d %s", p, code, raw)
		}
	}
	if code, _, raw := do(http.MethodPatch, item, `{"name":"Renamed","max_sessions":3}`); code != http.StatusOK ||
		!strings.Contains(string(raw), `"name":"Renamed"`) || !strings.Contains(string(raw), `"slug":"codex"`) || !strings.Contains(string(raw), `"max_sessions":3`) {
		t.Fatalf("patch = %d %s", code, raw)
	}
	if _, ec, _ := do(http.MethodPatch, item, `{"max_sessions":0,"approval":"x"}`); ec != "agents.approval_invalid" {
		t.Fatalf("patch invalid = %q", ec)
	}
	rgPath := item + "/resource-groups"
	if code, ec, _ := do(http.MethodPut, rgPath, `{"resource_group_ids":["rgrp_missing"]}`); code != http.StatusNotFound || ec != "resource_group.not_found" {
		t.Fatalf("link unknown group = %d %q", code, ec)
	}
	if code, _, _ := do(http.MethodPut, rgPath, `{"resource_group_ids":[]}`); code != http.StatusOK {
		t.Fatalf("link none = %d", code)
	}
	if code, _, _ := do(http.MethodGet, rgPath, ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET resource-groups = %d", code)
	}
	if rec := doJSON(t, env.srv, env.owner, http.MethodGet, item+"/nope", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown sub-route = %d", rec.Code)
	}

	// A user without the workload right neither sees, reads, changes nor deletes it.
	for method, body := range map[string]string{http.MethodGet: "", http.MethodPatch: `{"name":"x"}`, http.MethodDelete: ""} {
		rec := doJSON(t, env.srv, env.stranger, method, item, body)
		if rec.Code != http.StatusNotFound || errorCode(t, rec) != "agents.not_found" {
			t.Fatalf("stranger %s = %d %s", method, rec.Code, rec.Body.String())
		}
	}
	if rec := doJSON(t, env.srv, env.stranger, http.MethodGet, base, ""); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), dto.ID) {
		t.Fatalf("stranger list = %d %s", rec.Code, rec.Body.String())
	}

	if code, _, _ := do(http.MethodDelete, item, ""); code != http.StatusNoContent {
		t.Fatalf("delete = %d", code)
	}
	if code, ec, _ := do(http.MethodGet, item, ""); code != http.StatusNotFound || ec != "agents.not_found" {
		t.Fatalf("get after delete = %d %q", code, ec)
	}
	if code, _, _ := do(http.MethodPut, base, ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT collection = %d", code)
	}
}

func TestPortalAgentTemplateRoutesBearer(t *testing.T) {
	env := newAgentEndpointEnv(t)
	call := func(method, path, body, secret string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		return rec
	}
	if rec := call(http.MethodGet, "/api/portal/agents", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no credentials = %d", rec.Code)
	}
	if rec := call(http.MethodGet, "/api/portal/agents", "", "wrong-secret"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer = %d", rec.Code)
	}
	rec := call(http.MethodPost, "/api/portal/agents", agentBody(nil), "own-secret")
	if rec.Code != http.StatusCreated {
		t.Fatalf("bearer create = %d %s", rec.Code, rec.Body.String())
	}
	if rec = call(http.MethodGet, "/api/portal/agents?usable=1", "", "own-secret"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"slug":"codex"`) {
		t.Fatalf("bearer usable = %d %s", rec.Code, rec.Body.String())
	}
}

func TestPortalAgentTemplateRoutesModuleOff(t *testing.T) {
	env := newAgentEndpointEnv(t)
	setAgentsSwitch(t, env.settings, false)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/portal/agents", ""},
		{http.MethodGet, "/api/portal/agents?usable=1", ""},
		{http.MethodPost, "/api/portal/agents", agentBody(nil)},
		{http.MethodGet, "/api/portal/agents/agt_x", ""},
		{http.MethodPatch, "/api/portal/agents/agt_x", `{}`},
		{http.MethodDelete, "/api/portal/agents/agt_x", ""},
		{http.MethodPut, "/api/portal/agents/agt_x/resource-groups", `{"resource_group_ids":[]}`},
	} {
		rec := doJSON(t, env.srv, env.owner, c.method, c.path, c.body)
		if rec.Code != http.StatusConflict || errorCode(t, rec) != "agents.module_disabled" {
			t.Fatalf("%s %s = %d %s", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
	// The probe still answers.
	rec := doJSON(t, env.srv, env.owner, http.MethodGet, "/api/portal/agents/enabled", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("probe = %d", rec.Code)
	}
}

func TestPortalTokenAgentSettingsRoutes(t *testing.T) {
	env := newAgentEndpointEnv(t)
	post := func(body string) *httptest.ResponseRecorder {
		return doJSON(t, env.srv, env.owner, http.MethodPost, "/api/portal/tokens", body)
	}
	for body, want := range map[string]string{
		`{"name":"a","scopes":["gateway:use"],"agent_access":"bogus"}`:                                   "token.agent_access_invalid",
		`{"name":"b","scopes":["gateway:use"],"vault_entry_ids":["vlt_missing"]}`:                        "vault.entry_not_usable",
		`{"name":"c","scopes":["gateway:use"],"agent_access":"selected","agent_template_ids":["agt_x"]}`: "agents.template_not_usable",
	} {
		if rec := post(body); rec.Code != http.StatusBadRequest || errorCode(t, rec) != want {
			t.Fatalf("%s = %d %s, want %s", body, rec.Code, rec.Body.String(), want)
		}
	}
	rec := post(`{"name":"d","scopes":["gateway:use"],"agent_access":"all"}`)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"agent_access":"all"`) ||
		!strings.Contains(rec.Body.String(), `"agent_template_ids":[]`) || !strings.Contains(rec.Body.String(), `"vault_entry_ids":[]`) {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Token struct {
			ID string `json:"id"`
		} `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if rec := doJSON(t, env.srv, env.owner, http.MethodPatch, "/api/portal/tokens/"+created.Token.ID, `{"vault_entry_ids":["vlt_missing"]}`); rec.Code != http.StatusBadRequest || errorCode(t, rec) != "vault.entry_not_usable" {
		t.Fatalf("patch = %d %s", rec.Code, rec.Body.String())
	}

	// The picker lists the usable entries; the module guard answers first.
	if rec := doJSON(t, env.srv, env.owner, http.MethodGet, "/api/portal/me/vault-entries", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Fatalf("vault entries = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(t, env.srv, env.owner, http.MethodPost, "/api/portal/me/vault-entries", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST vault entries = %d", rec.Code)
	}
	setAgentsSwitch(t, env.settings, false)
	if rec := doJSON(t, env.srv, env.owner, http.MethodGet, "/api/portal/me/vault-entries", ""); rec.Code != http.StatusConflict || errorCode(t, rec) != "agents.module_disabled" {
		t.Fatalf("vault entries module off = %d %s", rec.Code, rec.Body.String())
	}
}
